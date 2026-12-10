package xray

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/InazumaV/V2bX/conf"
	"github.com/xtls/xray-core/app/proxyman"
	"github.com/xtls/xray-core/core"
	coreConf "github.com/xtls/xray-core/infra/conf"
	"github.com/xtls/xray-core/transport/internet"
	"google.golang.org/protobuf/proto"
)

// senderDomainStrategy returns the strategy the Freedom handler will actually
// use: Xray-core v26.9.30+ reads it only from streamSettings.sockopt.
func senderDomainStrategy(t *testing.T, ohc *core.OutboundHandlerConfig) internet.DomainStrategy {
	t.Helper()
	if ohc.SenderSettings == nil {
		return internet.DomainStrategy_AS_IS
	}
	msg, err := ohc.SenderSettings.GetInstance()
	if err != nil {
		t.Fatal(err)
	}
	sender := msg.(*proxyman.SenderConfig)
	if sender.StreamSettings == nil || sender.StreamSettings.SocketSettings == nil {
		return internet.DomainStrategy_AS_IS
	}
	return sender.StreamSettings.SocketSettings.DomainStrategy
}

func TestBuildOutboundPutsDNSTypeInSockopt(t *testing.T) {
	cases := []struct {
		name      string
		enableDNS bool
		dnsType   string
		want      internet.DomainStrategy
	}{
		{"dns off keeps AsIs", false, "UseIPv4", internet.DomainStrategy_AS_IS},
		{"dns on with DNSType", true, "UseIPv4", internet.DomainStrategy_USE_IP4},
		{"dns on defaults to UseIP", true, "", internet.DomainStrategy_USE_IP},
		{"dns on with AsIs", true, "AsIs", internet.DomainStrategy_AS_IS},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ohc, err := buildOutbound(&conf.Options{
				XrayOptions: &conf.XrayOptions{EnableDNS: c.enableDNS, DNSType: c.dnsType},
			}, "node")
			if err != nil {
				t.Fatal(err)
			}
			if got := senderDomainStrategy(t, ohc); got != c.want {
				t.Fatalf("domain strategy = %v, want %v", got, c.want)
			}
		})
	}
}

func buildMigratedOutbound(t *testing.T, raw string) *core.OutboundHandlerConfig {
	t.Helper()
	c := &coreConf.OutboundDetourConfig{}
	if err := json.Unmarshal([]byte(raw), c); err != nil {
		t.Fatal(err)
	}
	migrateLegacyFreedomDomainStrategy(c)
	ohc, err := c.Build()
	if err != nil {
		t.Fatal(err)
	}
	return ohc
}

func TestLegacyFreedomDomainStrategyIsMigrated(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want internet.DomainStrategy
	}{
		{"settings.domainStrategy",
			`{"protocol":"freedom","settings":{"domainStrategy":"UseIPv4v6"}}`,
			internet.DomainStrategy_USE_IP46},
		{"settings.targetStrategy wins over domainStrategy",
			`{"protocol":"freedom","settings":{"targetStrategy":"ForceIPv6","domainStrategy":"UseIPv4"}}`,
			internet.DomainStrategy_FORCE_IP6},
		{"direct alias",
			`{"protocol":"Direct","settings":{"domainStrategy":"UseIPv6"}}`,
			internet.DomainStrategy_USE_IP6},
		{"explicit sockopt wins",
			`{"protocol":"freedom","settings":{"domainStrategy":"UseIPv6"},"streamSettings":{"sockopt":{"domainStrategy":"UseIPv4","mark":255}}}`,
			internet.DomainStrategy_USE_IP4},
		{"AsIs stays AsIs",
			`{"protocol":"freedom","settings":{"domainStrategy":"AsIs"}}`,
			internet.DomainStrategy_AS_IS},
		{"no settings",
			`{"protocol":"freedom"}`,
			internet.DomainStrategy_AS_IS},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := senderDomainStrategy(t, buildMigratedOutbound(t, c.raw)); got != c.want {
				t.Fatalf("domain strategy = %v, want %v", got, c.want)
			}
		})
	}
}

func TestLegacyFreedomMigrationKeepsOtherSockopt(t *testing.T) {
	ohc := buildMigratedOutbound(t,
		`{"protocol":"freedom","settings":{"domainStrategy":"UseIPv6"},"streamSettings":{"sockopt":{"mark":255}}}`)
	msg, err := ohc.SenderSettings.GetInstance()
	if err != nil {
		t.Fatal(err)
	}
	so := msg.(*proxyman.SenderConfig).StreamSettings.SocketSettings
	if so.DomainStrategy != internet.DomainStrategy_USE_IP6 || so.Mark != 255 {
		t.Fatalf("sockopt = strategy %v mark %d, want USE_IP6 and 255", so.DomainStrategy, so.Mark)
	}
}

// The legacy field is removed from settings, so Xray no longer logs its
// deprecation warning, while the other Freedom settings are kept.
func TestLegacyFreedomMigrationStripsDeprecatedField(t *testing.T) {
	c := &coreConf.OutboundDetourConfig{}
	raw := `{"protocol":"freedom","settings":{"DomainStrategy":"UseIPv4","userLevel":3}}`
	if err := json.Unmarshal([]byte(raw), c); err != nil {
		t.Fatal(err)
	}
	migrateLegacyFreedomDomainStrategy(c)
	var settings map[string]any
	if err := json.Unmarshal(*c.Settings, &settings); err != nil {
		t.Fatal(err)
	}
	if _, ok := settings["DomainStrategy"]; ok || len(settings) != 1 || settings["userLevel"] != float64(3) {
		t.Fatalf("settings after migration = %v, want only userLevel 3", settings)
	}
	if c.StreamSetting.SocketSettings.DomainStrategy != "UseIPv4" {
		t.Fatalf("sockopt.domainStrategy = %q, want UseIPv4", c.StreamSetting.SocketSettings.DomainStrategy)
	}
}

func TestLegacyFreedomMigrationKeepsInvalidStrategyError(t *testing.T) {
	c := &coreConf.OutboundDetourConfig{}
	if err := json.Unmarshal([]byte(`{"protocol":"freedom","settings":{"domainStrategy":"UseIPv5"}}`), c); err != nil {
		t.Fatal(err)
	}
	migrateLegacyFreedomDomainStrategy(c)
	if _, err := c.Build(); err == nil {
		t.Fatal("invalid domain strategy was accepted")
	}
}

func TestLegacyFreedomMigrationIgnoresOtherProtocols(t *testing.T) {
	c := &coreConf.OutboundDetourConfig{}
	raw := `{"protocol":"socks","settings":{"domainStrategy":"UseIPv4","servers":[{"address":"127.0.0.1","port":1080}]}}`
	if err := json.Unmarshal([]byte(raw), c); err != nil {
		t.Fatal(err)
	}
	migrateLegacyFreedomDomainStrategy(c)
	if c.StreamSetting != nil {
		t.Fatalf("non-freedom outbound got streamSettings: %+v", c.StreamSetting)
	}
}

func TestBuildCustomOutboundMigratesLegacyFreedom(t *testing.T) {
	ohc, err := buildCustomOutbound(`{"tag":"x","protocol":"freedom","settings":{"domainStrategy":"UseIPv4"}}`, "node-tag")
	if err != nil {
		t.Fatal(err)
	}
	if ohc.Tag != "node-tag" {
		t.Fatalf("tag = %q, want node-tag", ohc.Tag)
	}
	if got := senderDomainStrategy(t, ohc); got != internet.DomainStrategy_USE_IP4 {
		t.Fatalf("domain strategy = %v, want USE_IP4", got)
	}
}

// scriptCustomOutbound extracts the custom_outbound.json heredoc a script writes.
func scriptCustomOutbound(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	const start = "cat <<'EOF' > /etc/V2bX/custom_outbound.json\n"
	s := string(data)
	i := strings.Index(s, start)
	if i < 0 {
		t.Fatalf("%s: custom_outbound.json heredoc not found", path)
	}
	body := s[i+len(start):]
	end := strings.Index(body, "\nEOF\n")
	if end < 0 {
		t.Fatalf("%s: heredoc end not found", path)
	}
	return body[:end]
}

// The route "final" rule sends all traffic to IPv4_out, so its strategy must
// really reach the Freedom handler, both for files written by the current
// scripts and for files left on disk by older ones.
func TestCustomOutboundTemplatesKeepIPFamily(t *testing.T) {
	legacy := `[
  {"tag": "IPv4_out", "protocol": "freedom", "settings": {"domainStrategy": "UseIPv4v6"}},
  {"tag": "IPv6_out", "protocol": "freedom", "settings": {"domainStrategy": "UseIPv6"}},
  {"tag": "socks5-warp", "protocol": "socks", "settings": {"servers": [{"address": "127.0.0.1", "port": 40000}]}},
  {"protocol": "blackhole", "tag": "block"}
]`
	exampleData, err := os.ReadFile("../../example/custom_outbound.json")
	if err != nil {
		t.Fatal(err)
	}
	sources := map[string]string{
		"initconfig.sh":       scriptCustomOutbound(t, "../../V2bX-script-master/initconfig.sh"),
		"V2bX.sh":             scriptCustomOutbound(t, "../../V2bX-script-master/V2bX.sh"),
		"legacy file on disk": legacy,
		"example":             string(exampleData),
	}
	want := map[string]internet.DomainStrategy{
		"IPv4_out": internet.DomainStrategy_USE_IP46,
		"IPv6_out": internet.DomainStrategy_USE_IP6,
	}
	for name, raw := range sources {
		t.Run(name, func(t *testing.T) {
			var outs []coreConf.OutboundDetourConfig
			if err := json.Unmarshal([]byte(raw), &outs); err != nil {
				t.Fatal(err)
			}
			seen := 0
			for i := range outs {
				c := &outs[i]
				migrateLegacyOutbound(c)
				ohc, err := c.Build()
				if err != nil {
					t.Fatalf("%s: %v", c.Tag, err)
				}
				w, ok := want[c.Tag]
				if !ok {
					continue
				}
				if name == "example" && c.Tag == "IPv4_out" {
					// The example's IPv4_out has no strategy on purpose.
					w = internet.DomainStrategy_AS_IS
				}
				seen++
				if got := senderDomainStrategy(t, ohc); got != w {
					t.Fatalf("%s: domain strategy = %v, want %v", c.Tag, got, w)
				}
			}
			if seen != len(want) {
				t.Fatalf("checked %d of %d expected outbounds", seen, len(want))
			}
		})
	}
}

// proxySettings returns the protocol settings an outbound was built with.
func proxySettings(t *testing.T, ohc *core.OutboundHandlerConfig) proto.Message {
	t.Helper()
	msg, err := ohc.ProxySettings.GetInstance()
	if err != nil {
		t.Fatal(err)
	}
	return msg
}

func buildRawOutbound(t *testing.T, raw string, migrate bool) (*core.OutboundHandlerConfig, error) {
	t.Helper()
	c := &coreConf.OutboundDetourConfig{}
	if err := json.Unmarshal([]byte(raw), c); err != nil {
		t.Fatal(err)
	}
	if migrate {
		migrateLegacyOutbound(c)
	}
	return c.Build()
}

const (
	testOutboundUUID = "b831381d-6324-4d53-ad4f-8cda48b30811"
	testVLESSEnc     = `"encryption":"none"`
)

// Outbounds written in the nested format that Xray-core removed on 2026-11-28
// must build to exactly what the same outbound in the flat format builds to.
// Each nested case is first shown to be rejected by Xray-core on its own, so
// the test fails if the pinned Xray-core ever accepts the format again and the
// migration becomes dead code.
func TestLegacyNestedOutboundIsFlattened(t *testing.T) {
	cases := []struct {
		name   string
		nested string
		flat   string
	}{
		{"socks without auth (example/custom_outbound.json before this change)",
			`{"protocol":"socks","settings":{"servers":[{"address":"127.0.0.1","port":40000}]}}`,
			`{"protocol":"socks","settings":{"address":"127.0.0.1","port":40000}}`},
		{"socks with a user",
			`{"protocol":"socks","settings":{"servers":[{"address":"proxy.example.com","port":1080,"users":[{"user":"u","pass":"p","level":1,"email":"a@b"}]}]}}`,
			`{"protocol":"socks","settings":{"address":"proxy.example.com","port":1080,"user":"u","pass":"p","level":1,"email":"a@b"}}`},
		{"socks with an empty users list",
			`{"protocol":"socks","settings":{"servers":[{"address":"127.0.0.1","port":1080,"users":[]}]}}`,
			`{"protocol":"socks","settings":{"address":"127.0.0.1","port":1080}}`},
		{"http with a user and headers",
			`{"protocol":"http","settings":{"headers":{"X-A":"1"},"servers":[{"address":"10.0.0.1","port":3128,"users":[{"user":"u","pass":"p"}]}]}}`,
			`{"protocol":"http","settings":{"headers":{"X-A":"1"},"address":"10.0.0.1","port":3128,"user":"u","pass":"p"}}`},
		{"shadowsocks",
			`{"protocol":"shadowsocks","settings":{"servers":[{"address":"1.2.3.4","port":8388,"method":"aes-256-gcm","password":"pw","level":2,"email":"s@s"}]}}`,
			`{"protocol":"shadowsocks","settings":{"address":"1.2.3.4","port":8388,"method":"aes-256-gcm","password":"pw","level":2,"email":"s@s"}}`},
		{"shadowsocks 2022",
			`{"protocol":"shadowsocks","settings":{"servers":[{"address":"1.2.3.4","port":8388,"method":"2022-blake3-aes-128-gcm","password":"MDEyMzQ1Njc4OWFiY2RlZg=="}]}}`,
			`{"protocol":"shadowsocks","settings":{"address":"1.2.3.4","port":8388,"method":"2022-blake3-aes-128-gcm","password":"MDEyMzQ1Njc4OWFiY2RlZg=="}}`},
		{"trojan",
			`{"protocol":"trojan","settings":{"servers":[{"address":"t.example.com","port":443,"password":"pw","email":"t@t"}]},"streamSettings":{"security":"tls"}}`,
			`{"protocol":"trojan","settings":{"address":"t.example.com","port":443,"password":"pw","email":"t@t"},"streamSettings":{"security":"tls"}}`},
		{"vmess",
			`{"protocol":"vmess","settings":{"vnext":[{"address":"v.example.com","port":443,"users":[{"id":"` + testOutboundUUID + `","security":"aes-128-gcm","level":1,"email":"v@v"}]}]}}`,
			`{"protocol":"vmess","settings":{"address":"v.example.com","port":443,"id":"` + testOutboundUUID + `","security":"aes-128-gcm","level":1,"email":"v@v"}}`},
		{"vless with flow",
			`{"protocol":"vless","settings":{"vnext":[{"address":"v.example.com","port":443,"users":[{"id":"` + testOutboundUUID + `","flow":"xtls-rprx-vision",` + testVLESSEnc + `,"level":1,"email":"v@v"}]}]},"streamSettings":{"security":"tls"}}`,
			`{"protocol":"vless","settings":{"address":"v.example.com","port":443,"id":"` + testOutboundUUID + `","flow":"xtls-rprx-vision",` + testVLESSEnc + `,"level":1,"email":"v@v"},"streamSettings":{"security":"tls"}}`},
		{"keys in another letter case",
			`{"protocol":"SOCKS","settings":{"Servers":[{"Address":"127.0.0.1","Port":40000,"Users":[{"User":"u","Pass":"p"}]}]}}`,
			`{"protocol":"socks","settings":{"address":"127.0.0.1","port":40000,"user":"u","pass":"p"}}`},
		{"flat address wins over the nested entry",
			`{"protocol":"socks","settings":{"address":"10.0.0.1","port":1,"servers":[{"address":"10.0.0.2","port":2}]}}`,
			`{"protocol":"socks","settings":{"address":"10.0.0.1","port":1}}`},
		{"nested values win over stray flat fields when there is no flat address",
			`{"protocol":"socks","settings":{"port":1,"user":"stray","servers":[{"address":"10.0.0.2","port":2,"users":[{"user":"u","pass":"p"}]}]}}`,
			`{"protocol":"socks","settings":{"address":"10.0.0.2","port":2,"user":"u","pass":"p"}}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := buildRawOutbound(t, c.nested, false); err == nil {
				t.Fatal("Xray-core accepts the nested format again; the migration may no longer be needed")
			}
			got, err := buildRawOutbound(t, c.nested, true)
			if err != nil {
				t.Fatalf("nested outbound rejected after migration: %v", err)
			}
			want, err := buildRawOutbound(t, c.flat, false)
			if err != nil {
				t.Fatalf("flat reference outbound rejected: %v", err)
			}
			if g, w := proxySettings(t, got), proxySettings(t, want); !proto.Equal(g, w) {
				t.Fatalf("migrated outbound differs from the flat one\n got: %v\nwant: %v", g, w)
			}
		})
	}
}

// Shapes the removed Xray code rejected too (several servers, several users,
// VMess or VLESS without a user) are not guessed at: the settings stay as
// they were and Build() still fails.
func TestLegacyNestedOutboundLeavesUnsupportedShapes(t *testing.T) {
	cases := []struct {
		name string
		raw  string
	}{
		{"two servers",
			`{"protocol":"socks","settings":{"servers":[{"address":"10.0.0.1","port":1},{"address":"10.0.0.2","port":2}]}}`},
		{"no server",
			`{"protocol":"socks","settings":{"servers":[]}}`},
		{"null servers",
			`{"protocol":"socks","settings":{"servers":null}}`},
		{"two users",
			`{"protocol":"socks","settings":{"servers":[{"address":"10.0.0.1","port":1,"users":[{"user":"a","pass":"a"},{"user":"b","pass":"b"}]}]}}`},
		{"vless without a user",
			`{"protocol":"vless","settings":{"vnext":[{"address":"127.0.0.1","port":443}]}}`},
		{"vmess with two users",
			`{"protocol":"vmess","settings":{"vnext":[{"address":"127.0.0.1","port":443,"users":[{"id":"` + testOutboundUUID + `"},{"id":"` + testOutboundUUID + `"}]}]}}`},
		{"servers is not a list",
			`{"protocol":"socks","settings":{"servers":{"address":"10.0.0.1","port":1}}}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			conf := &coreConf.OutboundDetourConfig{}
			if err := json.Unmarshal([]byte(c.raw), conf); err != nil {
				t.Fatal(err)
			}
			before := string(*conf.Settings)
			migrateLegacyOutbound(conf)
			if after := string(*conf.Settings); after != before {
				t.Fatalf("settings were rewritten:\n before: %s\n  after: %s", before, after)
			}
			if _, err := conf.Build(); err == nil {
				t.Fatal("unsupported nested outbound was accepted")
			}
		})
	}
}

// Protocols without a nested format, and settings already in the flat format,
// are not touched at all (not even re-encoded).
func TestLegacyNestedOutboundIgnoresFlatAndOtherProtocols(t *testing.T) {
	for _, raw := range []string{
		`{"protocol":"socks","settings":{"address":"127.0.0.1","port":40000}}`,
		`{"protocol":"freedom","settings":{"servers":[{"address":"127.0.0.1","port":1}]}}`,
		`{"protocol":"dns","settings":{"servers":[{"address":"127.0.0.1","port":1}]}}`,
		`{"protocol":"blackhole"}`,
	} {
		conf := &coreConf.OutboundDetourConfig{}
		if err := json.Unmarshal([]byte(raw), conf); err != nil {
			t.Fatal(err)
		}
		var before string
		if conf.Settings != nil {
			before = string(*conf.Settings)
		}
		migrateLegacyNestedOutbound(conf)
		var after string
		if conf.Settings != nil {
			after = string(*conf.Settings)
		}
		if after != before {
			t.Fatalf("%s: settings changed to %s", raw, after)
		}
	}
}

// The panel's default_out and per-route outbounds go through
// buildCustomOutbound / AddNodeCustomOutbounds; both must take the nested form.
func TestBuildCustomOutboundAcceptsLegacyNested(t *testing.T) {
	ohc, err := buildCustomOutbound(
		`{"tag":"x","protocol":"socks","settings":{"servers":[{"address":"127.0.0.1","port":40000,"users":[{"user":"u","pass":"p"}]}]}}`,
		"node-tag")
	if err != nil {
		t.Fatal(err)
	}
	if ohc.Tag != "node-tag" {
		t.Fatalf("tag = %q, want node-tag", ohc.Tag)
	}
	want, err := buildRawOutbound(t, `{"protocol":"socks","settings":{"address":"127.0.0.1","port":40000,"user":"u","pass":"p"}}`, false)
	if err != nil {
		t.Fatal(err)
	}
	if g, w := proxySettings(t, ohc), proxySettings(t, want); !proto.Equal(g, w) {
		t.Fatalf("got %v, want %v", g, w)
	}
}
