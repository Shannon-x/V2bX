package dispatcher

import (
	"context"
	"testing"
	"time"

	"github.com/xtls/xray-core/common/buf"
	xnet "github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/transport"
)

func within(t *testing.T, what string, fn func() error) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- fn() }()
	select {
	case err := <-done:
		return err
	case <-time.After(3 * time.Second):
		t.Fatalf("%s still blocked after 3 s", what)
		return nil
	}
}

// Trojan, Shadowsocks, VMess and AnyTLS inbounds get their link from Dispatch.
// When the panel removes the user, a download in progress has to stop, not
// only the upload: both ends of the link must find it closed.
func TestRemovedUserLinkIsCutBothWays(t *testing.T) {
	const tag = "removal-dispatch"
	outboundLinks := make(chan *transport.Link, 1)
	d, ctx, _, _ := legacyMuxBench(t, tag, "trojan")
	d.ohm = &fakeOutboundManager{handler: &fakeOutbound{withCtx: func(_ context.Context, link *transport.Link) {
		outboundLinks <- link
	}}}
	inbound, err := d.Dispatch(ctx, xnet.TCPDestination(xnet.DomainAddress("example.com"), 80))
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	var outbound *transport.Link
	select {
	case outbound = <-outboundLinks:
	case <-time.After(3 * time.Second):
		t.Fatal("the outbound never got the link")
	}

	// A download is running.
	if err := outbound.Writer.WriteMultiBuffer(chunk("first part")); err != nil {
		t.Fatal(err)
	}
	mb, err := inbound.Reader.ReadMultiBuffer()
	if err != nil || mb.String() != "first part" {
		t.Fatalf("inbound read %q, %v before the removal", mb.String(), err)
	}
	buf.ReleaseMulti(mb)

	// The panel removes the user (what Xray.DelUsers does).
	removed := 0
	d.LinkManagers.Range(func(_, v any) bool {
		v.(*LinkManager).CloseAll()
		removed++
		return true
	})
	if removed != 1 {
		t.Fatalf("%d link managers, want 1", removed)
	}

	if err := within(t, "the inbound's read of the download", func() error {
		_, err := inbound.Reader.ReadMultiBuffer()
		return err
	}); err == nil {
		t.Error("the inbound can still read the download after the user was removed")
	}
	if err := outbound.Writer.WriteMultiBuffer(chunk("second part")); err == nil {
		t.Error("the outbound can still send the download after the user was removed")
	}
	if err := within(t, "the outbound's read of the upload", func() error {
		_, err := outbound.Reader.ReadMultiBuffer()
		return err
	}); err == nil {
		t.Error("the outbound can still read the upload after the user was removed")
	}
	if err := inbound.Writer.WriteMultiBuffer(chunk("more upload")); err == nil {
		t.Error("the inbound can still send the upload after the user was removed")
	}
}
