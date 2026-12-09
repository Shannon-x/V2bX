package xray

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"io"
	"math/big"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/InazumaV/V2bX/api/panel"
	"github.com/xtls/reality"
	xnet "github.com/xtls/xray-core/common/net"
	coreConf "github.com/xtls/xray-core/infra/conf"
	xreality "github.com/xtls/xray-core/transport/internet/reality"
)

// countingTarget is a TLS 1.3 site for one name that counts its connections.
type countingTarget struct {
	addr  string
	conns atomic.Int32
}

func startCountingTarget(t *testing.T, name string) *countingTarget {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: name},
		DNSNames:     []string{name},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}},
		MinVersion:   tls.VersionTLS13,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	tg := &countingTarget{addr: ln.Addr().String()}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			tg.conns.Add(1)
			go func() {
				defer c.Close()
				c.SetDeadline(time.Now().Add(2 * time.Second))
				io.Copy(io.Discard, c)
			}()
		}
	}()
	return tg
}

// With extra names, a real Xray REALITY server whose Dest is the SNI router
// serves clients on every accepted name, and each name's handshake is mirrored
// from its own target only.
func TestSNIRouterServesEachNameFromItsOwnTarget(t *testing.T) {
	mainT := startCountingTarget(t, "new.test")
	oldT := startCountingTarget(t, "old.test")
	routes, names, err := realityRoutes("new.test", mainT.addr, "443",
		[]panel.RealityExtraName{{ServerName: "OLD.test", Dest: oldT.addr}})
	if err != nil {
		t.Fatal(err)
	}
	local, err := startSNIRouter("test-each-name", routes, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stopSNIRouter("test-each-name") })

	priv, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	dest, _ := json.Marshal(local)
	msg, err := (&coreConf.REALITYConfig{
		Dest:        dest,
		ServerNames: names,
		PrivateKey:  base64.RawURLEncoding.EncodeToString(priv.Bytes()),
		ShortIds:    []string{realityCompatShortID},
	}).Build()
	if err != nil {
		t.Fatal(err)
	}
	serverCfg := msg.(*xreality.Config).GetREALITYConfig()
	for _, n := range []string{"new.test", "old.test"} {
		for _, suffix := range []string{" 0", " 1", " 2"} {
			reality.GlobalPostHandshakeRecordsLens.Store(serverCfg.Dest+" "+n+suffix, []int{})
		}
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				c.SetDeadline(time.Now().Add(10 * time.Second))
				sc, err := xreality.Server(c, serverCfg)
				if err != nil {
					return
				}
				buf := make([]byte, 4)
				if _, err := io.ReadFull(sc, buf); err != nil || string(buf) != "ping" {
					return
				}
				sc.Write([]byte("pong"))
				io.Copy(io.Discard, sc)
			}()
		}
	}()
	pub := base64.RawURLEncoding.EncodeToString(priv.PublicKey().Bytes())

	for _, tc := range []struct {
		sni        string
		want, idle *countingTarget
	}{{"new.test", mainT, oldT}, {"old.test", oldT, mainT}} {
		before, idleBefore := tc.want.conns.Load(), tc.idle.conns.Load()
		cmsg, err := (&coreConf.REALITYConfig{
			Fingerprint: "chrome",
			ServerName:  tc.sni,
			PublicKey:   pub,
			ShortId:     realityCompatShortID,
		}).Build()
		if err != nil {
			t.Fatal(err)
		}
		raw, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		raw.SetDeadline(time.Now().Add(20 * time.Second))
		host, port, _ := net.SplitHostPort(ln.Addr().String())
		p, _ := xnet.PortFromString(port)
		c, err := xreality.UClient(raw, cmsg.(*xreality.Config), context.Background(),
			xnet.TCPDestination(xnet.ParseAddress(host), p))
		if err != nil {
			t.Fatalf("%s: handshake: %v", tc.sni, err)
		}
		if err := realityCompatPing(c); err != nil {
			t.Fatalf("%s: %v", tc.sni, err)
		}
		raw.Close()
		if tc.want.conns.Load() == before {
			t.Fatalf("%s: its own target was not used", tc.sni)
		}
		if tc.idle.conns.Load() != idleBefore {
			t.Fatalf("%s: the other target was dialed", tc.sni)
		}
	}
}

// A name outside the list, or bytes that are not a ClientHello, are closed
// without dialing any target; a PROXY header from xver reaches the target
// unchanged ahead of the hello.
func TestSNIRouterClosesUnknownNamesAndKeepsProxyHeader(t *testing.T) {
	recv := make(chan []byte, 4)
	tln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tln.Close() })
	go func() {
		for {
			c, err := tln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				c.SetDeadline(time.Now().Add(2 * time.Second))
				b, _ := io.ReadAll(c)
				recv <- b
			}()
		}
	}()
	routes, _, err := realityRoutes("new.test", tln.Addr().String(), "443", nil)
	if err != nil {
		t.Fatal(err)
	}
	local, err := startSNIRouter("test-unknown", routes, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stopSNIRouter("test-unknown") })

	hello := func(name string) []byte {
		var buf bytes.Buffer
		cl := tls.Client(writeOnly{&buf}, &tls.Config{ServerName: name, InsecureSkipVerify: true})
		cl.SetDeadline(time.Now().Add(100 * time.Millisecond))
		_ = cl.Handshake()
		return buf.Bytes()
	}
	v2 := append(append([]byte{}, proxyV2Sig...), 0x21, 0x11, 0, 12,
		127, 0, 0, 1, 127, 0, 0, 2, 0x30, 0x39, 0x01, 0xbb)

	send := func(payload []byte) {
		c, err := net.Dial("tcp", local)
		if err != nil {
			t.Fatal(err)
		}
		c.Write(payload)
		c.(*net.TCPConn).CloseWrite()
		c.SetReadDeadline(time.Now().Add(3 * time.Second))
		io.Copy(io.Discard, c)
		c.Close()
	}
	for _, probe := range [][]byte{
		append(append([]byte{}, v2...), hello("cdn.example")...),
		append(append([]byte{}, v2...), []byte("GET / HTTP/1.1\r\nHost: new.test\r\n\r\n")...),
		hello("new.test"), // no PROXY header although xver is set
	} {
		send(probe)
	}
	select {
	case b := <-recv:
		t.Fatalf("target was dialed for a refused probe: %q", b)
	case <-time.After(200 * time.Millisecond):
	}

	good := append(append([]byte{}, v2...), hello("NEW.test")...)
	send(good)
	select {
	case b := <-recv:
		if !bytes.Equal(b, good) {
			t.Fatalf("target got %d bytes, want the %d sent", len(b), len(good))
		}
	case <-time.After(3 * time.Second):
		t.Fatal("accepted name did not reach its target")
	}
}

type writeOnly struct{ w io.Writer }

func (c writeOnly) Read([]byte) (int, error)         { return 0, io.EOF }
func (c writeOnly) Write(p []byte) (int, error)      { return c.w.Write(p) }
func (c writeOnly) Close() error                     { return nil }
func (c writeOnly) LocalAddr() net.Addr              { return &net.TCPAddr{} }
func (c writeOnly) RemoteAddr() net.Addr             { return &net.TCPAddr{} }
func (c writeOnly) SetDeadline(time.Time) error      { return nil }
func (c writeOnly) SetReadDeadline(time.Time) error  { return nil }
func (c writeOnly) SetWriteDeadline(time.Time) error { return nil }

func TestRealityRoutesValidation(t *testing.T) {
	ok := []panel.RealityExtraName{{ServerName: "a.test", Dest: "a.test"}, {ServerName: "b.test", Dest: "10.0.0.1:8443"}}
	routes, names, err := realityRoutes("m.test", "m.test:443", "443", ok)
	if err != nil {
		t.Fatal(err)
	}
	if routes["a.test"] != "a.test:443" || routes["b.test"] != "10.0.0.1:8443" || len(names) != 3 {
		t.Fatalf("routes %v names %v", routes, names)
	}
	for _, bad := range [][]panel.RealityExtraName{
		{{ServerName: "M.test", Dest: "x.test"}},
		{{ServerName: "a.test", Dest: "x.test"}, {ServerName: "A.TEST", Dest: "y.test"}},
		{{ServerName: "", Dest: "x.test"}},
		{{ServerName: "a.test", Dest: ""}},
		{{ServerName: "a.test", Dest: "x.test:0"}},
		{{ServerName: "1.2.3.4", Dest: "x.test"}},
	} {
		if _, _, err := realityRoutes("m.test", "m.test:443", "443", bad); err == nil {
			t.Fatalf("accepted %v", bad)
		}
	}
	many := make([]panel.RealityExtraName, maxRealityExtraNames+1)
	for i := range many {
		many[i] = panel.RealityExtraName{ServerName: string(rune('a'+i)) + ".test", Dest: "x.test"}
	}
	if _, _, err := realityRoutes("m.test", "m.test:443", "443", many); err == nil {
		t.Fatal("accepted too many names")
	}
}
