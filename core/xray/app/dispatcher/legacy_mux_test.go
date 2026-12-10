package dispatcher

import (
	"context"
	"encoding/binary"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/InazumaV/V2bX/api/panel"
	"github.com/InazumaV/V2bX/common/counter"
	"github.com/InazumaV/V2bX/common/format"
	"github.com/InazumaV/V2bX/conf"
	"github.com/InazumaV/V2bX/limiter"
	"github.com/xtls/xray-core/common"
	"github.com/xtls/xray-core/common/buf"
	xnet "github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/common/protocol"
	"github.com/xtls/xray-core/common/session"
	"github.com/xtls/xray-core/proxy/vless/multiplex"
	"github.com/xtls/xray-core/transport"
	"github.com/xtls/xray-core/transport/pipe"
)

var muxCoolDest = xnet.TCPDestination(xnet.DomainAddress("v1.mux.cool"), 9527)

func inboundCtx(name string) context.Context {
	return session.ContextWithInbound(context.Background(), &session.Inbound{Name: name})
}

func TestIsLegacyMuxCarrier(t *testing.T) {
	withAttributes := session.ContextWithContent(inboundCtx("trojan"), &session.Content{Attributes: map[string]string{"k": "v"}})
	for _, tt := range []struct {
		name string
		ctx  context.Context
		dest xnet.Destination
		want bool
	}{
		{"trojan", inboundCtx("trojan"), muxCoolDest, true},
		{"shadowsocks", inboundCtx("shadowsocks"), muxCoolDest, true},
		{"shadowsocks 2022", inboundCtx("shadowsocks-2022-multi"), muxCoolDest, true},
		{"any port", inboundCtx("trojan"), xnet.TCPDestination(xnet.DomainAddress("v1.mux.cool"), 443), true},
		// VLESS and VMess take Mux.Cool by command inside the inbound; what
		// reaches the dispatcher from them is a sub-connection.
		{"vless", inboundCtx("vless"), muxCoolDest, false},
		{"vmess", inboundCtx("vmess"), muxCoolDest, false},
		{"other inbound", inboundCtx("anytls"), muxCoolDest, false},
		{"no inbound", context.Background(), muxCoolDest, false},
		{"udp", inboundCtx("trojan"), xnet.UDPDestination(xnet.DomainAddress("v1.mux.cool"), 9527), false},
		{"other host", inboundCtx("trojan"), xnet.TCPDestination(xnet.DomainAddress("example.com"), 9527), false},
		{"session with attributes", withAttributes, muxCoolDest, false},
	} {
		if got := isLegacyMuxCarrier(tt.ctx, tt.dest); got != tt.want {
			t.Errorf("%s: isLegacyMuxCarrier = %v, want %v", tt.name, got, tt.want)
		}
	}
}

// muxOpen is the frame an old client sends to open a sub-connection, with the
// first bytes of the request in it.
func muxOpen(t *testing.T, id uint16, target xnet.Destination, payload string) buf.MultiBuffer {
	t.Helper()
	b := buf.New()
	meta := multiplex.FrameMetadata{Target: target, SessionID: id, SessionStatus: multiplex.SessionStatusNew, Option: multiplex.OptionData}
	if err := meta.WriteTo(b); err != nil {
		t.Fatal(err)
	}
	binary.BigEndian.PutUint16(b.Extend(2), uint16(len(payload)))
	b.Write([]byte(payload))
	return buf.MultiBuffer{b}
}

// readMuxData reads frames from the carrier until every wanted session has
// delivered data, and returns the data by session.
func readMuxData(t *testing.T, carrier buf.Reader, want int) map[uint16]string {
	t.Helper()
	reader := &buf.BufferedReader{Reader: carrier}
	got := map[uint16]string{}
	for len(got) < want {
		var meta multiplex.FrameMetadata
		if err := meta.Unmarshal(reader, false); err != nil {
			t.Fatalf("read frame from the carrier: %v (have %v)", err, got)
		}
		if !meta.Option.Has(multiplex.OptionData) {
			continue
		}
		var size [2]byte
		if _, err := io.ReadFull(reader, size[:]); err != nil {
			t.Fatal(err)
		}
		data := make([]byte, binary.BigEndian.Uint16(size[:]))
		if _, err := io.ReadFull(reader, data); err != nil {
			t.Fatal(err)
		}
		got[meta.SessionID] += string(data)
	}
	return got
}

type seenTargets struct {
	sync.Mutex
	targets []string
	uplink  map[string]string
}

// echoOutbound answers every request with "re:" plus what it was sent, and
// records where the dispatcher was sending it.
func (s *seenTargets) echoOutbound(ctx context.Context, link *transport.Link) {
	outbounds := session.OutboundsFromContext(ctx)
	target := outbounds[len(outbounds)-1].Target.String()
	mb, err := link.Reader.ReadMultiBuffer()
	if err != nil {
		return
	}
	request := mb.String()
	buf.ReleaseMulti(mb)
	s.Lock()
	s.targets = append(s.targets, target)
	s.uplink[target] = request
	s.Unlock()
	reply := buf.New()
	reply.Write([]byte("re:" + request))
	link.Writer.WriteMultiBuffer(buf.MultiBuffer{reply})
	common.Close(link.Writer)
}

func legacyMuxBench(t *testing.T, tag, inboundName string) (*DefaultDispatcher, context.Context, *seenTargets, func() *counter.TrafficStorage) {
	t.Helper()
	const uuid = "b831381d-6324-4d53-ad4f-8cda48b30811"
	limiter.AddLimiter(inboundName, tag, &conf.LimitConfig{}, []panel.UserInfo{{Id: 1, Uuid: uuid}}, map[int]int{})
	t.Cleanup(func() { limiter.DeleteLimiter(tag) })
	email := format.UserTag(tag, uuid)
	seen := &seenTargets{uplink: map[string]string{}}
	d := &DefaultDispatcher{ohm: &fakeOutboundManager{handler: &fakeOutbound{withCtx: seen.echoOutbound}}}
	ctx, cancel := context.WithCancel(session.ContextWithInbound(context.Background(), &session.Inbound{
		Tag:    tag,
		Name:   inboundName,
		Source: xnet.TCPDestination(xnet.LocalHostIP, 12345),
		User:   &protocol.MemoryUser{Email: email},
	}))
	t.Cleanup(cancel)
	return d, ctx, seen, func() *counter.TrafficStorage {
		v, ok := d.Counter.Load(tag)
		if !ok {
			t.Fatal("no traffic counter for the node tag")
		}
		return v.(*counter.TrafficCounter).GetCounter(email)
	}
}

// An old Xray client with Mux on reaches a Trojan node: the request for
// v1.mux.cool is a carrier. Its sub-connections go where they ask and are
// billed to the user; the carrier itself is neither dialed nor billed.
func TestLegacyMuxCarrierOverTrojan(t *testing.T) {
	d, ctx, seen, traffic := legacyMuxBench(t, "legacy-mux-trojan", "trojan")
	link, err := d.Dispatch(ctx, muxCoolDest)
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	first := xnet.TCPDestination(xnet.DomainAddress("example.com"), 80)
	// A sub-connection that itself asks for v1.mux.cool is an ordinary
	// request, as it always was: carriers do not nest.
	second := muxCoolDest
	if err := link.Writer.WriteMultiBuffer(muxOpen(t, 1, first, "ping")); err != nil {
		t.Fatal(err)
	}
	if err := link.Writer.WriteMultiBuffer(muxOpen(t, 2, second, "nested?")); err != nil {
		t.Fatal(err)
	}

	done := make(chan map[uint16]string, 1)
	go func() { done <- readMuxData(t, link.Reader, 2) }()
	var got map[uint16]string
	select {
	case got = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("no answer through the carrier within 5 s")
	}
	if got[1] != "re:ping" || got[2] != "re:nested?" {
		t.Fatalf("answers = %v, want re:ping and re:nested?", got)
	}

	seen.Lock()
	defer seen.Unlock()
	if len(seen.targets) != 2 || seen.uplink[first.String()] != "ping" || seen.uplink[second.String()] != "nested?" {
		t.Fatalf("outbound saw %v with %v, want one request each for %v and %v", seen.targets, seen.uplink, first, second)
	}
	ts := traffic()
	if up, down := ts.UpCounter.Load(), ts.DownCounter.Load(); up != int64(len("ping")+len("nested?")) || down != int64(len("re:ping")+len("re:nested?")) {
		t.Fatalf("billed up %d / down %d, want %d / %d (payload only, no carrier framing)",
			up, down, len("ping")+len("nested?"), len("re:ping")+len("re:nested?"))
	}
}

// The same through DispatchLink, which returns once the carrier is closed.
func TestLegacyMuxCarrierOverDispatchLink(t *testing.T) {
	d, ctx, seen, traffic := legacyMuxBench(t, "legacy-mux-ss", "shadowsocks")
	uplinkReader, uplinkWriter := pipe.New(pipe.WithoutSizeLimit())
	downlinkReader, downlinkWriter := pipe.New(pipe.WithoutSizeLimit())
	returned := make(chan error, 1)
	go func() {
		returned <- d.DispatchLink(ctx, muxCoolDest, &transport.Link{Reader: uplinkReader, Writer: downlinkWriter})
	}()
	target := xnet.TCPDestination(xnet.DomainAddress("example.com"), 80)
	if err := uplinkWriter.WriteMultiBuffer(muxOpen(t, 1, target, "ping")); err != nil {
		t.Fatal(err)
	}
	done := make(chan map[uint16]string, 1)
	go func() { done <- readMuxData(t, downlinkReader, 1) }()
	select {
	case got := <-done:
		if got[1] != "re:ping" {
			t.Fatalf("answer = %q, want re:ping", got[1])
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no answer through the carrier within 5 s")
	}
	select {
	case err := <-returned:
		t.Fatalf("DispatchLink returned %v while the carrier was open", err)
	default:
	}
	uplinkWriter.Close() // the client hangs up
	select {
	case err := <-returned:
		if err != nil {
			t.Fatalf("DispatchLink = %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("DispatchLink did not return after the carrier closed")
	}
	seen.Lock()
	defer seen.Unlock()
	if len(seen.targets) != 1 || seen.targets[0] != target.String() {
		t.Fatalf("outbound saw %v, want only %v", seen.targets, target)
	}
	if ts := traffic(); ts.UpCounter.Load() != 4 || ts.DownCounter.Load() != 7 {
		t.Fatalf("billed up %d / down %d, want 4 / 7", ts.UpCounter.Load(), ts.DownCounter.Load())
	}
}

// From a VLESS inbound the same destination is not a carrier: Xray handles
// Mux.Cool inside that inbound, so this is a request like any other.
func TestMuxAddressFromVLESSIsOrdinary(t *testing.T) {
	d, ctx, seen, _ := legacyMuxBench(t, "legacy-mux-vless", "vless")
	reader := &plainReader{data: []buf.MultiBuffer{chunk("plain")}}
	if err := d.DispatchLink(ctx, muxCoolDest, &transport.Link{Reader: reader, Writer: &interruptibleWriter{}}); err != nil {
		t.Fatalf("DispatchLink: %v", err)
	}
	seen.Lock()
	defer seen.Unlock()
	if len(seen.targets) != 1 || seen.targets[0] != muxCoolDest.String() || seen.uplink[muxCoolDest.String()] != "plain" {
		t.Fatalf("outbound saw %v with %v, want the request passed on as it is", seen.targets, seen.uplink)
	}
}
