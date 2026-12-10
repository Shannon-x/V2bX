package xray

import (
	"fmt"
	"strings"

	"encoding/json"

	conf2 "github.com/InazumaV/V2bX/conf"
	log "github.com/sirupsen/logrus"
	"github.com/xtls/xray-core/core"
	"github.com/xtls/xray-core/infra/conf"
)

// BuildOutbound build freedom outbund config for addoutbound
func buildOutbound(config *conf2.Options, tag string) (*core.OutboundHandlerConfig, error) {
	outboundDetourConfig := &conf.OutboundDetourConfig{}
	outboundDetourConfig.Protocol = "freedom"
	outboundDetourConfig.Tag = tag

	// Build Send IP address
	if config.SendIP != "" {
		outboundDetourConfig.SendThrough = &config.SendIP
	}

	// Freedom resolves domains according to streamSettings.sockopt.domainStrategy.
	// The Freedom "settings.domainStrategy" field is deprecated in Xray-core:
	// it is still migrated automatically, with a warning on every build, and
	// is due to be removed.
	if config.XrayOptions.EnableDNS {
		domainStrategy := config.XrayOptions.DNSType
		if domainStrategy == "" {
			domainStrategy = "UseIP"
		}
		setSockoptDomainStrategy(outboundDetourConfig, domainStrategy)
	}
	return outboundDetourConfig.Build()
}

// buildCustomOutbound builds an outbound from raw JSON config provided by the panel's
// default_out route action_value. The tag is overridden to match the node tag so that
// traffic for this node is routed through the custom outbound.
func buildCustomOutbound(rawJSON string, tag string) (*core.OutboundHandlerConfig, error) {
	outboundDetourConfig := &conf.OutboundDetourConfig{}
	if err := json.Unmarshal([]byte(rawJSON), outboundDetourConfig); err != nil {
		return nil, fmt.Errorf("unmarshal custom outbound config error: %s", err)
	}
	// Override tag to match the node tag
	outboundDetourConfig.Tag = tag
	migrateLegacyOutbound(outboundDetourConfig)
	return outboundDetourConfig.Build()
}

// migrateLegacyOutbound rewrites, in memory, outbound settings that current
// Xray-core no longer reads, so that files and panel settings written for
// older versions keep working. Call it on every outbound that comes from
// custom_outbound.json or from the panel, before Build().
func migrateLegacyOutbound(c *conf.OutboundDetourConfig) {
	migrateLegacyFreedomDomainStrategy(c)
	migrateLegacyNestedOutbound(c)
}

// legacyNestedOutboundKey names, per outbound protocol, the array that used to
// hold the remote server in the nested settings format.
var legacyNestedOutboundKey = map[string]string{
	"socks":       "servers",
	"http":        "servers",
	"shadowsocks": "servers",
	"trojan":      "servers",
	"vmess":       "vnext",
	"vless":       "vnext",
}

// migrateLegacyNestedOutbound turns the nested outbound format
//
//	{"protocol": "socks", "settings": {"servers": [{"address": "127.0.0.1", "port": 40000,
//	                                                "users": [{"user": "u", "pass": "p"}]}]}}
//
// into the flat one
//
//	{"protocol": "socks", "settings": {"address": "127.0.0.1", "port": 40000, "user": "u", "pass": "p"}}
//
// Xray-core removed the nested format on 2026-11-28 (5780f0d) and now fails
// such an outbound with "settings.servers ... has been removed". The nested
// form is what example/custom_outbound.json showed and what most panel
// outbounds were written in. Left alone, custom_outbound.json would stop the
// node at startup, and a panel outbound would be skipped, so the traffic
// routed to it would leave through the default outbound instead.
//
// The result is what the removed Xray code built from the same input: one
// server with at most one user (exactly one for VMess and VLESS), and flat
// fields winning when "address" is already set at the top level. Anything
// else, such as several servers, is left for Build() to reject, as before.
func migrateLegacyNestedOutbound(c *conf.OutboundDetourConfig) {
	if c == nil || c.Settings == nil {
		return
	}
	protocol := strings.ToLower(c.Protocol)
	nestedKey, ok := legacyNestedOutboundKey[protocol]
	if !ok {
		return
	}
	var settings map[string]json.RawMessage
	if err := json.Unmarshal(*c.Settings, &settings); err != nil {
		// Leave the error to Build(), which reports it with full context.
		return
	}
	rawNested, ok := getKeyFold(settings, nestedKey)
	if !ok {
		return
	}
	// A flat "address" made the removed Xray code ignore the nested entry.
	if address, ok := getKeyFold(settings, "address"); !ok || strings.TrimSpace(string(address)) == "null" {
		var servers []map[string]json.RawMessage
		if err := json.Unmarshal(rawNested, &servers); err != nil || len(servers) != 1 {
			return
		}
		server := servers[0]
		var users []map[string]json.RawMessage
		if rawUsers, ok := getKeyFold(server, "users"); ok {
			if err := json.Unmarshal(rawUsers, &users); err != nil || len(users) > 1 {
				return
			}
			deleteKeyFold(server, "users")
		}
		if nestedKey == "vnext" && len(users) != 1 {
			return
		}
		for key, value := range server {
			setKeyFold(settings, key, value)
		}
		for _, user := range users {
			for key, value := range user {
				setKeyFold(settings, key, value)
			}
		}
	}
	deleteKeyFold(settings, nestedKey)
	flat, err := json.Marshal(settings)
	if err != nil {
		return
	}
	raw := json.RawMessage(flat)
	c.Settings = &raw
	log.WithFields(log.Fields{
		"tag":      c.Tag,
		"protocol": protocol,
	}).Infof("Outbound settings use the removed nested %q format; read as the flat format. Move its fields directly into \"settings\" when you next edit it.", nestedKey)
}

// Xray-core reads settings with encoding/json, which matches keys without
// regard to case. The helpers below do the same, so that "Servers" or
// "ADDRESS" is treated as Xray-core would have treated it.

func getKeyFold(m map[string]json.RawMessage, key string) (json.RawMessage, bool) {
	if v, ok := m[key]; ok {
		return v, true
	}
	for k, v := range m {
		if strings.EqualFold(k, key) {
			return v, true
		}
	}
	return nil, false
}

func deleteKeyFold(m map[string]json.RawMessage, key string) {
	for k := range m {
		if strings.EqualFold(k, key) {
			delete(m, k)
		}
	}
}

func setKeyFold(m map[string]json.RawMessage, key string, value json.RawMessage) {
	deleteKeyFold(m, key)
	m[key] = value
}

// migrateLegacyFreedomDomainStrategy moves a Freedom outbound's legacy
// "settings.domainStrategy" / "settings.targetStrategy" into
// "streamSettings.sockopt.domainStrategy" and drops it from settings.
//
// Older configs, including the custom_outbound.json written by earlier install
// scripts (its IPv4_out is the target of the route "final" rule), use:
//
//	{"protocol": "freedom", "settings": {"domainStrategy": "UseIPv4v6"}}
//
// Xray-core still migrates this itself, but logs a deprecation warning every
// time the outbound is built and says the field will be removed. Once it is
// removed, such files would silently fall back to AsIs (system resolver, no
// Xray DNS, no IPv4/IPv6 preference). Doing the move here keeps existing files
// working without edits. An explicit sockopt.domainStrategy wins.
func migrateLegacyFreedomDomainStrategy(c *conf.OutboundDetourConfig) {
	if c == nil || c.Settings == nil {
		return
	}
	switch strings.ToLower(c.Protocol) {
	case "freedom", "direct":
	default:
		return
	}
	var settings map[string]json.RawMessage
	if err := json.Unmarshal(*c.Settings, &settings); err != nil {
		// Leave the error to Build(), which reports it with full context.
		return
	}
	var domainStrategy, targetStrategy string
	found := false
	for key, raw := range settings {
		var dst *string
		switch strings.ToLower(key) {
		case "domainstrategy":
			dst = &domainStrategy
		case "targetstrategy":
			dst = &targetStrategy
		default:
			continue
		}
		if err := json.Unmarshal(raw, dst); err != nil {
			return
		}
		delete(settings, key)
		found = true
	}
	if !found {
		return
	}
	strategy := targetStrategy
	if strategy == "" {
		strategy = domainStrategy
	}
	cleaned, err := json.Marshal(settings)
	if err != nil {
		return
	}
	raw := json.RawMessage(cleaned)
	c.Settings = &raw
	if strategy == "" || strings.EqualFold(strategy, "AsIs") {
		return
	}
	if c.StreamSetting != nil && c.StreamSetting.SocketSettings != nil &&
		c.StreamSetting.SocketSettings.DomainStrategy != "" {
		return
	}
	setSockoptDomainStrategy(c, strategy)
	log.WithFields(log.Fields{
		"tag":      c.Tag,
		"strategy": strategy,
	}).Debug("Moved Freedom settings.domainStrategy to streamSettings.sockopt.domainStrategy")
}

func setSockoptDomainStrategy(c *conf.OutboundDetourConfig, strategy string) {
	if c.StreamSetting == nil {
		c.StreamSetting = &conf.StreamConfig{}
	}
	if c.StreamSetting.SocketSettings == nil {
		c.StreamSetting.SocketSettings = &conf.SocketConfig{}
	}
	c.StreamSetting.SocketSettings.DomainStrategy = strategy
}
