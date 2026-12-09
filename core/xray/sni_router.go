package xray

import (
	"bufio"
	"bytes"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/InazumaV/V2bX/api/panel"
	log "github.com/sirupsen/logrus"
)

// Temporary migration aid for changing a REALITY target. Xray REALITY takes a
// list of server names but a single Dest. When the panel sends extra_names,
// the inbound's Dest becomes a loopback listener that reads the ClientHello
// Xray forwards, picks the destination configured for its SNI and relays the
// connection there byte for byte. A name outside the list is closed without
// dialing anything, so a shared CDN can be a destination without being
// borrowed by strangers.

const (
	maxRealityExtraNames = 16
	sniRouterReadTimeout = 10 * time.Second
	sniRouterDialTimeout = 5 * time.Second
	sniRouterMaxPreface  = 64 << 10
	sniRouterMaxConns    = 4096
)

// realityRoutes returns lowercased name -> host:port for the main name and each
// extra name, and the names Xray should accept.
func realityRoutes(mainName, mainDest, serverPort string, extras []panel.RealityExtraName) (map[string]string, []string, error) {
	if len(extras) > maxRealityExtraNames {
		return nil, nil, fmt.Errorf("reality extra_names: at most %d names", maxRealityExtraNames)
	}
	routes := map[string]string{strings.ToLower(mainName): mainDest}
	names := []string{mainName}
	for _, e := range extras {
		name := strings.ToLower(strings.TrimSpace(e.ServerName))
		if !validRealityName(name) {
			return nil, nil, fmt.Errorf("reality extra_names: invalid server_name %q", e.ServerName)
		}
		if _, dup := routes[name]; dup {
			return nil, nil, fmt.Errorf("reality extra_names: duplicate server_name %q", e.ServerName)
		}
		dest, err := realityExtraDest(e.Dest, serverPort)
		if err != nil {
			return nil, nil, fmt.Errorf("reality extra_names: %s: %w", e.ServerName, err)
		}
		routes[name] = dest
		names = append(names, name)
	}
	return routes, names, nil
}

func validRealityName(name string) bool {
	if name == "" || len(name) > 253 || net.ParseIP(name) != nil {
		return false
	}
	for _, label := range strings.Split(name, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, c := range label {
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
				return false
			}
		}
	}
	return true
}

func realityExtraDest(dest, serverPort string) (string, error) {
	dest = strings.TrimSpace(dest)
	if dest == "" {
		return "", errors.New("empty dest")
	}
	host, port, err := net.SplitHostPort(dest)
	if err != nil {
		host, port = strings.Trim(dest, "[]"), serverPort
	}
	p, err := strconv.Atoi(port)
	if err != nil || p <= 0 || p > 65535 {
		return "", fmt.Errorf("invalid dest port in %q", dest)
	}
	if net.ParseIP(host) == nil && !validRealityName(strings.ToLower(host)) {
		return "", fmt.Errorf("invalid dest host in %q", dest)
	}
	return net.JoinHostPort(host, strconv.Itoa(p)), nil
}

type sniRouter struct {
	ln     net.Listener
	routes map[string]string
	xver   bool
	slots  chan struct{}
	wg     sync.WaitGroup
}

var (
	sniRoutersMu sync.Mutex
	sniRouters   = map[string]*sniRouter{}
)

// startSNIRouter starts the router for a node tag, replacing (and closing) any
// router left from an earlier configuration of the same tag, and returns the
// loopback address to use as Dest.
func startSNIRouter(tag string, routes map[string]string, xver bool) (string, error) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	r := &sniRouter{ln: ln, routes: routes, xver: xver, slots: make(chan struct{}, sniRouterMaxConns)}
	sniRoutersMu.Lock()
	old := sniRouters[tag]
	sniRouters[tag] = r
	sniRoutersMu.Unlock()
	if old != nil {
		old.close()
	}
	go r.serve()
	log.WithField("tag", tag).Infof("reality: %d names routed by SNI via %s", len(routes), ln.Addr())
	return ln.Addr().String(), nil
}

// stopSNIRouter closes the router of a node tag, if any. Connections already
// relayed keep running until either side closes.
func stopSNIRouter(tag string) {
	sniRoutersMu.Lock()
	r := sniRouters[tag]
	delete(sniRouters, tag)
	sniRoutersMu.Unlock()
	if r != nil {
		r.close()
	}
}

func (r *sniRouter) close() { _ = r.ln.Close() }

func (r *sniRouter) serve() {
	for {
		c, err := r.ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			time.Sleep(50 * time.Millisecond)
			continue
		}
		select {
		case r.slots <- struct{}{}:
		default:
			_ = c.Close()
			continue
		}
		go func() {
			defer func() { <-r.slots }()
			r.handle(c)
		}()
	}
}

func (r *sniRouter) handle(c net.Conn) {
	defer c.Close()
	_ = c.SetReadDeadline(time.Now().Add(sniRouterReadTimeout))
	rec := &recordingReader{r: c}
	br := bufio.NewReaderSize(rec, 4096)
	if r.xver {
		if err := skipProxyHeader(br); err != nil {
			return
		}
	}
	name, err := clientHelloName(br)
	if err != nil {
		return
	}
	dest, ok := r.routes[strings.ToLower(name)]
	if !ok {
		return
	}
	up, err := net.DialTimeout("tcp", dest, sniRouterDialTimeout)
	if err != nil {
		return
	}
	defer up.Close()
	if t, ok := up.(*net.TCPConn); ok {
		_ = t.SetNoDelay(true)
	}
	if _, err := up.Write(rec.buf.Bytes()); err != nil {
		return
	}
	rec.buf = bytes.Buffer{}
	_ = c.SetReadDeadline(time.Time{})
	relay(c, up)
}

// recordingReader keeps every byte it reads so they can be replayed to the
// chosen destination exactly as received.
type recordingReader struct {
	r   io.Reader
	buf bytes.Buffer
}

func (r *recordingReader) Read(p []byte) (int, error) {
	if r.buf.Len() >= sniRouterMaxPreface {
		return 0, errors.New("preface too long")
	}
	n, err := r.r.Read(p)
	r.buf.Write(p[:n])
	return n, err
}

var proxyV2Sig = []byte("\r\n\r\n\x00\r\nQUIT\n")

// skipProxyHeader consumes the PROXY protocol v1 or v2 header Xray writes when
// xver is set; the bytes stay recorded and reach the destination unchanged.
func skipProxyHeader(br *bufio.Reader) error {
	head, err := br.Peek(6)
	if err != nil {
		return err
	}
	if string(head) == "PROXY " {
		line, err := br.ReadSlice('\n')
		if err != nil || len(line) > 107 {
			return errors.New("bad proxy v1 header")
		}
		return nil
	}
	fixed, err := br.Peek(16)
	if err != nil || !bytes.Equal(fixed[:12], proxyV2Sig) {
		return errors.New("bad proxy header")
	}
	_, err = br.Discard(16 + int(binary.BigEndian.Uint16(fixed[14:16])))
	return err
}

// clientHelloName reads one ClientHello through crypto/tls and returns its SNI.
// The handshake is abandoned as soon as the hello is parsed; nothing is
// written back to the client.
func clientHelloName(r io.Reader) (string, error) {
	var name string
	got := errors.New("hello read")
	conn := tls.Server(readOnlyConn{r: r}, &tls.Config{
		GetConfigForClient: func(h *tls.ClientHelloInfo) (*tls.Config, error) {
			name = h.ServerName
			return nil, got
		},
	})
	err := conn.Handshake()
	if name == "" {
		if err == nil {
			err = errors.New("no server name")
		}
		return "", err
	}
	return name, nil
}

type readOnlyConn struct {
	net.Conn
	r io.Reader
}

func (c readOnlyConn) Read(p []byte) (int, error)       { return c.r.Read(p) }
func (c readOnlyConn) Write(p []byte) (int, error)      { return len(p), nil }
func (c readOnlyConn) Close() error                     { return nil }
func (c readOnlyConn) SetDeadline(time.Time) error      { return nil }
func (c readOnlyConn) SetReadDeadline(time.Time) error  { return nil }
func (c readOnlyConn) SetWriteDeadline(time.Time) error { return nil }
func (c readOnlyConn) LocalAddr() net.Addr              { return &net.TCPAddr{} }
func (c readOnlyConn) RemoteAddr() net.Addr             { return &net.TCPAddr{} }

func relay(a, b net.Conn) {
	done := make(chan struct{}, 2)
	pipe := func(dst, src net.Conn) {
		_, _ = io.Copy(dst, src)
		if t, ok := dst.(*net.TCPConn); ok {
			_ = t.CloseWrite()
		} else {
			_ = dst.Close()
		}
		done <- struct{}{}
	}
	go pipe(b, a)
	go pipe(a, b)
	<-done
	// Give the other direction a bounded time to drain after one side ended.
	_ = a.SetDeadline(time.Now().Add(300 * time.Second))
	_ = b.SetDeadline(time.Now().Add(300 * time.Second))
	<-done
}
