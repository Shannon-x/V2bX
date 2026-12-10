package dispatcher

import (
	"context"
	"io"
	"sync"
	"sync/atomic"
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
	"github.com/xtls/xray-core/common/serial"
	"github.com/xtls/xray-core/common/session"
	"github.com/xtls/xray-core/features/outbound"
	"github.com/xtls/xray-core/features/stats"
	"github.com/xtls/xray-core/transport"
)

// fakeNativeReader stands in for xray-core's Mux.Cool sub-connection reader
// (proxy/vless/multiplex.inboundFlow): it reads with its own timeout, can be
// interrupted, and credits the uplink to the counter it is given.
type fakeNativeReader struct {
	mu          sync.Mutex
	data        []buf.MultiBuffer
	counter     stats.Counter
	bound       int
	interrupted atomic.Int32
}

func (r *fakeNativeReader) SetUplinkCounter(c stats.Counter) {
	r.mu.Lock()
	r.counter = c
	r.bound++
	r.mu.Unlock()
}

func (r *fakeNativeReader) ReadMultiBuffer() (buf.MultiBuffer, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.data) == 0 {
		return nil, io.EOF
	}
	mb := r.data[0]
	r.data = r.data[1:]
	if r.counter != nil {
		r.counter.Add(int64(mb.Len()))
	}
	return mb, nil
}

func (r *fakeNativeReader) ReadMultiBufferTimeout(time.Duration) (buf.MultiBuffer, error) {
	return r.ReadMultiBuffer()
}

func (r *fakeNativeReader) Interrupt() { r.interrupted.Add(1) }

// plainReader is an ordinary link reader: no timeout, no counter of its own.
type plainReader struct{ data []buf.MultiBuffer }

func (r *plainReader) ReadMultiBuffer() (buf.MultiBuffer, error) {
	if len(r.data) == 0 {
		return nil, io.EOF
	}
	mb := r.data[0]
	r.data = r.data[1:]
	return mb, nil
}

type interruptibleWriter struct {
	closed      atomic.Int32
	interrupted atomic.Int32
}

func (w *interruptibleWriter) WriteMultiBuffer(mb buf.MultiBuffer) error {
	buf.ReleaseMulti(mb)
	return nil
}
func (w *interruptibleWriter) Close() error { w.closed.Add(1); return nil }
func (w *interruptibleWriter) Interrupt()   { w.interrupted.Add(1) }

// fakeOutbound is the default outbound: it hands the link to fn, the way
// xray's outbound handler hands it to a proxy.
type fakeOutbound struct {
	fn func(link *transport.Link)
	// withCtx, when set, is called instead of fn and also gets the context
	// the dispatcher routed with.
	withCtx func(ctx context.Context, link *transport.Link)
}

func (*fakeOutbound) Start() error                         { return nil }
func (*fakeOutbound) Close() error                         { return nil }
func (*fakeOutbound) Tag() string                          { return "out" }
func (*fakeOutbound) SenderSettings() *serial.TypedMessage { return nil }
func (*fakeOutbound) ProxySettings() *serial.TypedMessage  { return nil }
func (h *fakeOutbound) Dispatch(ctx context.Context, link *transport.Link) {
	if h.withCtx != nil {
		h.withCtx(ctx, link)
		return
	}
	h.fn(link)
}

type fakeOutboundManager struct{ handler outbound.Handler }

func (*fakeOutboundManager) Type() interface{}                     { return outbound.ManagerType() }
func (*fakeOutboundManager) Start() error                          { return nil }
func (*fakeOutboundManager) Close() error                          { return nil }
func (m *fakeOutboundManager) GetHandler(string) outbound.Handler  { return nil }
func (m *fakeOutboundManager) GetDefaultHandler() outbound.Handler { return m.handler }
func (*fakeOutboundManager) AddHandler(context.Context, outbound.Handler) error {
	return nil
}
func (*fakeOutboundManager) RemoveHandler(context.Context, string) error { return nil }
func (*fakeOutboundManager) ListHandlers(context.Context) []outbound.Handler {
	return nil
}

func chunk(s string) buf.MultiBuffer {
	b := buf.New()
	b.Write([]byte(s))
	return buf.MultiBuffer{b}
}

// dispatchForUser runs DispatchLink for one user of a fresh node tag and
// returns the dispatcher and that user's traffic counters.
func dispatchForUser(t *testing.T, tag string, link *transport.Link, fn func(*transport.Link)) (*DefaultDispatcher, *counter.TrafficStorage, string) {
	t.Helper()
	const uuid = "b831381d-6324-4d53-ad4f-8cda48b30811"
	limiter.AddLimiter("vless", tag, &conf.LimitConfig{}, []panel.UserInfo{{Id: 1, Uuid: uuid}}, map[int]int{})
	t.Cleanup(func() { limiter.DeleteLimiter(tag) })
	email := format.UserTag(tag, uuid)

	d := &DefaultDispatcher{ohm: &fakeOutboundManager{handler: &fakeOutbound{fn: fn}}}
	ctx := session.ContextWithInbound(context.Background(), &session.Inbound{
		Tag:    tag,
		Source: xnet.TCPDestination(xnet.LocalHostIP, 12345),
		User:   &protocol.MemoryUser{Email: email},
	})
	if err := d.DispatchLink(ctx, xnet.TCPDestination(xnet.DomainAddress("example.com"), 80), link); err != nil {
		t.Fatalf("DispatchLink: %v", err)
	}
	v, ok := d.Counter.Load(tag)
	if !ok {
		t.Fatal("no traffic counter for the node tag")
	}
	return d, v.(*counter.TrafficCounter).GetCounter(email), email
}

// A Mux.Cool sub-connection's reader reaches the outbound as it is, so the
// outbound can interrupt it, and its uplink is billed to the user, once.
func TestDispatchLinkKeepsNativeReader(t *testing.T) {
	reader := &fakeNativeReader{data: []buf.MultiBuffer{chunk("hello "), chunk("native reader")}}
	writer := &interruptibleWriter{}
	var read int32
	_, ts, _ := dispatchForUser(t, "native", &transport.Link{Reader: reader, Writer: writer},
		func(link *transport.Link) {
			if link.Reader != buf.Reader(reader) {
				t.Errorf("outbound got %T, want the native reader itself", link.Reader)
			}
			for {
				mb, err := link.Reader.ReadMultiBuffer()
				if err != nil {
					break
				}
				read += mb.Len()
				buf.ReleaseMulti(mb)
			}
			// What xray's outbound handler does when the proxy fails.
			common.Interrupt(link.Writer)
			common.Interrupt(link.Reader)
		})
	if read != 19 {
		t.Fatalf("outbound read %d bytes, want 19", read)
	}
	if reader.bound != 1 {
		t.Fatalf("SetUplinkCounter called %d times, want 1", reader.bound)
	}
	if got := ts.UpCounter.Load(); got != 19 {
		t.Fatalf("billed upload = %d, want 19 (double counting if 38)", got)
	}
	if reader.interrupted.Load() != 1 {
		t.Fatalf("native reader interrupted %d times, want 1", reader.interrupted.Load())
	}
	if writer.interrupted.Load() != 1 || writer.closed.Load() != 0 {
		t.Fatalf("writer interrupted %d / closed %d times, want 1 / 0",
			writer.interrupted.Load(), writer.closed.Load())
	}
}

// With sniffing on, the reader sits behind cachedReader; an interrupt has to
// get through that as well, whatever the reader's type.
func TestCachedReaderInterruptReachesReader(t *testing.T) {
	reader := &fakeNativeReader{}
	(&cachedReader{reader: reader}).Interrupt()
	if reader.interrupted.Load() != 1 {
		t.Fatalf("reader interrupted %d times, want 1", reader.interrupted.Load())
	}
}

// Ordinary readers are still wrapped and billed by V2bX's own CounterReader.
func TestDispatchLinkStillCountsPlainReader(t *testing.T) {
	reader := &plainReader{data: []buf.MultiBuffer{chunk("hello "), chunk("plain reader")}}
	_, ts, _ := dispatchForUser(t, "plain", &transport.Link{Reader: reader, Writer: &interruptibleWriter{}},
		func(link *transport.Link) {
			if _, ok := link.Reader.(*CounterReader); !ok {
				t.Errorf("outbound got %T, want *CounterReader", link.Reader)
			}
			for {
				mb, err := link.Reader.ReadMultiBuffer()
				if err != nil {
					break
				}
				buf.ReleaseMulti(mb)
			}
			common.Close(link.Writer)
		})
	if got := ts.UpCounter.Load(); got != 18 {
		t.Fatalf("billed upload = %d, want 18", got)
	}
}

// A link that ends with an interrupt instead of a close must leave the user's
// LinkManager too; it used to stay there until the user was removed.
func TestInterruptedLinkLeavesLinkManager(t *testing.T) {
	for _, end := range []string{"close", "interrupt"} {
		t.Run(end, func(t *testing.T) {
			writer := &interruptibleWriter{}
			d, _, email := dispatchForUser(t, "lm-"+end, &transport.Link{Reader: &plainReader{}, Writer: writer},
				func(link *transport.Link) {
					if end == "close" {
						common.Close(link.Writer)
					} else {
						common.Interrupt(link.Writer)
					}
					common.Interrupt(link.Reader)
				})
			v, ok := d.LinkManagers.Load(email)
			if !ok {
				t.Fatal("no LinkManager for the user")
			}
			lm := v.(*LinkManager)
			lm.mu.RLock()
			left := len(lm.links)
			lm.mu.RUnlock()
			if left != 0 {
				t.Fatalf("%d link(s) still tracked after the link ended", left)
			}
		})
	}
}

func TestManagedWriterInterrupt(t *testing.T) {
	underlying := &interruptibleWriter{}
	manager := &LinkManager{links: make(map[*ManagedWriter]buf.Reader)}
	writer := newManagedWriter(underlying, manager)
	manager.AddLink(writer, nil)

	var wg sync.WaitGroup
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if i%2 == 0 {
				writer.Interrupt()
			} else {
				_ = writer.Close()
			}
		}(i)
	}
	wg.Wait()

	if n := underlying.interrupted.Load() + underlying.closed.Load(); n != 1 {
		t.Fatalf("underlying writer ended %d times, want exactly 1", n)
	}
	if len(manager.links) != 0 {
		t.Fatal("writer should be removed from the manager")
	}
	if err := writer.WriteMultiBuffer(nil); err != io.ErrClosedPipe {
		t.Fatalf("write after interrupt = %v, want %v", err, io.ErrClosedPipe)
	}

	// An interrupt on a fresh writer reaches the writer underneath as an
	// interrupt, not as a clean close.
	underlying = &interruptibleWriter{}
	newManagedWriter(underlying, nil).Interrupt()
	if underlying.interrupted.Load() != 1 || underlying.closed.Load() != 0 {
		t.Fatalf("interrupted %d / closed %d, want 1 / 0", underlying.interrupted.Load(), underlying.closed.Load())
	}
}
