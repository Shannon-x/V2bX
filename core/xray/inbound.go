package xray

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"encoding/json"
	"strconv"

	"github.com/InazumaV/V2bX/api/panel"
	"github.com/InazumaV/V2bX/conf"
	"github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/core"
	coreConf "github.com/xtls/xray-core/infra/conf"
)

// BuildInbound build Inbound config for different protocol
func buildInbound(option *conf.Options, nodeInfo *panel.NodeInfo, tag string) (*core.InboundHandlerConfig, error) {
	in := &coreConf.InboundDetourConfig{}
	var err error
	var network string
	switch nodeInfo.Type {
	case "vmess", "vless":
		err = buildV2ray(option, nodeInfo, in)
		network = nodeInfo.VAllss.Network
	case "trojan":
		err = buildTrojan(option, nodeInfo, in)
		if nodeInfo.Trojan.Network != "" {
			network = nodeInfo.Trojan.Network
		} else {
			network = "tcp"
		}
	case "shadowsocks":
		err = buildShadowsocks(option, nodeInfo, in)
		network = "tcp"
	case "hysteria2":
		err = buildHysteria2(option, nodeInfo, in)
		network = "hysteria"
	case "anytls":
		err = buildAnyTLS(nodeInfo, in)
		network = anyTLSNetwork(nodeInfo.AnyTls)
	default:
		return nil, fmt.Errorf("unsupported node type: %s, Only support: V2ray, Trojan, Shadowsocks, Hysteria2, AnyTLS", nodeInfo.Type)
	}
	if err != nil {
		return nil, err
	}
	// Set network protocol
	// Set server port
	in.PortList = &coreConf.PortList{
		Range: []coreConf.PortRange{
			{
				From: uint32(nodeInfo.Common.ServerPort),
				To:   uint32(nodeInfo.Common.ServerPort),
			}},
	}
	// Set Listen IP address
	ipAddress := net.ParseAddress(option.ListenIP)
	in.ListenOn = &coreConf.Address{Address: ipAddress}
	// Set SniffingConfig
	in.SniffingConfig = buildSniffingConfig(option.XrayOptions)
	// Ensure StreamSetting is initialized before accessing sub-fields
	if in.StreamSetting == nil {
		t := coreConf.TransportProtocol(network)
		in.StreamSetting = &coreConf.StreamConfig{Network: &t}
	}

	// Some transport options arrive in the panel's network_settings instead
	// of the local config file (v2node compat).
	var networkSettings json.RawMessage
	switch nodeInfo.Type {
	case "vmess", "vless":
		if nodeInfo.VAllss != nil {
			networkSettings = nodeInfo.VAllss.NetworkSettings
		}
	case "trojan":
		if nodeInfo.Trojan != nil {
			networkSettings = nodeInfo.Trojan.NetworkSettings
		}
	case "anytls":
		if nodeInfo.AnyTls != nil {
			networkSettings = nodeInfo.AnyTls.NetworkSettings
		}
	}

	// Determine ProxyProtocol: from panel NetworkSettings (v2node compat) OR local config
	enableProxyProtocol := option.XrayOptions.EnableProxyProtocol
	if !enableProxyProtocol && len(networkSettings) > 0 {
		var ppConfig struct {
			AcceptProxyProtocol bool `json:"acceptProxyProtocol"`
		}
		if json.Unmarshal(networkSettings, &ppConfig) == nil && ppConfig.AcceptProxyProtocol {
			enableProxyProtocol = true
		}
	}

	switch network {
	case "tcp":
		if in.StreamSetting.TCPSettings != nil {
			in.StreamSetting.TCPSettings.AcceptProxyProtocol = enableProxyProtocol
		} else {
			tcpSetting := &coreConf.TCPConfig{
				AcceptProxyProtocol: enableProxyProtocol,
			}
			in.StreamSetting.TCPSettings = tcpSetting
		}
	case "ws":
		if in.StreamSetting.WSSettings != nil {
			in.StreamSetting.WSSettings.AcceptProxyProtocol = enableProxyProtocol
		} else {
			in.StreamSetting.WSSettings = &coreConf.WebSocketConfig{
				AcceptProxyProtocol: enableProxyProtocol,
			}
		}
	default:
		socketConfig := &coreConf.SocketConfig{
			AcceptProxyProtocol: enableProxyProtocol,
			TFO:                 option.XrayOptions.EnableTFO,
		}
		in.StreamSetting.SocketSettings = socketConfig
	}

	// Also set SocketSettings for universal ProxyProtocol support (v2node compat)
	if enableProxyProtocol {
		if in.StreamSetting.SocketSettings == nil {
			in.StreamSetting.SocketSettings = &coreConf.SocketConfig{}
		}
		in.StreamSetting.SocketSettings.AcceptProxyProtocol = true
	}

	// Real client IP behind a trusted CDN (e.g. Cloudflare): xray's
	// ws/httpupgrade/xhttp/grpc listeners replace the connection source with
	// the first X-Forwarded-For entry, but only for requests carrying one of
	// these header names (sockopt.trustedXForwardedFor). Without this,
	// device limiting and panel online-IP reporting see the CDN edge IP.
	// Defaults on for HTTP-based transports so it works without any config.
	if trustedXFF := resolveTrustedXFF(option, networkSettings, network); len(trustedXFF) > 0 {
		if in.StreamSetting.SocketSettings == nil {
			in.StreamSetting.SocketSettings = &coreConf.SocketConfig{}
		}
		in.StreamSetting.SocketSettings.TrustedXForwardedFor = trustedXFF
	}

	// Set TLS or Reality settings
	switch nodeInfo.Security {
	case panel.Tls:
		// Normal tls
		if option.CertConfig == nil {
			return nil, errors.New("the CertConfig is not vail")
		}
		switch option.CertConfig.CertMode {
		case "none", "":
			break // disable
		default:
			in.StreamSetting.Security = "tls"
			in.StreamSetting.TLSSettings = &coreConf.TLSConfig{
				Certs: []*coreConf.TLSCertConfig{
					{
						CertFile:     option.CertConfig.CertFile,
						KeyFile:      option.CertConfig.KeyFile,
						OcspStapling: 3600,
					},
				},
				RejectUnknownSNI: option.CertConfig.RejectUnknownSni,
			}
			if nodeInfo.Type == "hysteria2" || nodeInfo.Type == "tuic" {
				alpnList := &coreConf.StringList{"h3"}
				in.StreamSetting.TLSSettings.ALPN = alpnList
			}
		}
	case panel.Reality:
		// Reality
		in.StreamSetting.Security = "reality"
		v := nodeInfo.VAllss
		// Xray 26.7.11 changed an empty minClientVer from "no minimum" to
		// 26.3.27. Keep V2bX compatible with older Reality clients, matching
		// v2node, while still honoring an explicitly configured minimum.
		minClientVer := v.RealityConfig.MinClientVer
		if minClientVer == "" {
			minClientVer = "0.0.1"
		}
		dest := v.TlsSettings.Dest
		if dest == "" {
			dest = v.TlsSettings.ServerName
		}
		xver := v.TlsSettings.Xver
		if xver == 0 {
			xver = v.RealityConfig.Xver
		}
		destAddr := fmt.Sprintf("%s:%s", dest, v.TlsSettings.ServerPort)
		serverNames := []string{v.TlsSettings.ServerName}
		if len(v.TlsSettings.ExtraNames) > 0 {
			// Temporary migration aid: Xray REALITY has a single Dest, so a
			// local SNI router stands in as Dest and sends each accepted name
			// to its own destination; any other name is closed undialed.
			routes, names, err := realityRoutes(v.TlsSettings.ServerName, destAddr,
				v.TlsSettings.ServerPort, v.TlsSettings.ExtraNames)
			if err != nil {
				return nil, err
			}
			local, err := startSNIRouter(tag, routes, xver != 0)
			if err != nil {
				return nil, fmt.Errorf("start reality sni router error: %s", err)
			}
			destAddr = local
			serverNames = names
		}
		d, err := json.Marshal(destAddr)
		if err != nil {
			return nil, fmt.Errorf("marshal reality dest error: %s", err)
		}
		mtd, _ := time.ParseDuration(v.RealityConfig.MaxTimeDiff)
		in.StreamSetting.REALITYSettings = &coreConf.REALITYConfig{
			Dest:         d,
			Xver:         xver,
			Show:         false,
			ServerNames:  serverNames,
			PrivateKey:   v.TlsSettings.PrivateKey,
			MinClientVer: minClientVer,
			MaxClientVer: v.RealityConfig.MaxClientVer,
			MaxTimeDiff:  uint64(mtd.Microseconds()),
			ShortIds:     []string{v.TlsSettings.ShortId},
			Mldsa65Seed:  v.TlsSettings.Mldsa65Seed,
		}
	default:
		break
	}
	in.Tag = tag
	return in.Build()
}

// isHTTPTransport reports whether the network carries an HTTP handshake whose
// headers a CDN can populate — the only transports where reading
// X-Forwarded-For is meaningful.
func isHTTPTransport(network string) bool {
	switch network {
	case "ws", "websocket", "httpupgrade", "splithttp", "xhttp", "grpc", "gun":
		return true
	default:
		return false
	}
}

// resolveTrustedXFF decides the trusted-header list for an inbound. Priority:
// explicit local option, then the panel's network_settings sockopt, then —
// for HTTP-based transports unless DisableCDNRealIP is set — an automatic
// ["CF-Connecting-IP"] default so real client IPs work behind Cloudflare with
// zero configuration.
func resolveTrustedXFF(option *conf.Options, networkSettings json.RawMessage, network string) []string {
	if option.XrayOptions != nil && len(option.XrayOptions.TrustedXForwardedFor) > 0 {
		return option.XrayOptions.TrustedXForwardedFor
	}
	if xff := panelSockoptXFF(networkSettings); len(xff) > 0 {
		return xff
	}
	if option.XrayOptions != nil && !option.XrayOptions.DisableCDNRealIP && isHTTPTransport(network) {
		return []string{"CF-Connecting-IP"}
	}
	return nil
}

func panelSockoptXFF(networkSettings json.RawMessage) []string {
	if len(networkSettings) == 0 {
		return nil
	}
	var s struct {
		Sockopt struct {
			TrustedXForwardedFor []string `json:"trustedXForwardedFor"`
		} `json:"sockopt"`
	}
	if err := json.Unmarshal(networkSettings, &s); err != nil {
		return nil
	}
	return s.Sockopt.TrustedXForwardedFor
}

func buildV2ray(config *conf.Options, nodeInfo *panel.NodeInfo, inbound *coreConf.InboundDetourConfig) error {
	v := nodeInfo.VAllss
	if nodeInfo.Type == "vless" {
		//Set vless
		inbound.Protocol = "vless"
		if config.XrayOptions.EnableFallback {
			// Xray 不允许 VLESS Encryption 和回落同时使用；以前这里会悄悄改成 decryption none，
			// 客户端按加密连接全部失败却看不到原因，所以直接报错让节点停在启动阶段
			if v.UsesVlessEncryption() {
				return fmt.Errorf("vless node uses encryption %q, which cannot be combined with EnableFallback; disable fallback for this node or remove encryption in the panel", v.Encryption)
			}
			// Set fallback
			fallbackConfigs, err := buildVlessFallbacks(config.XrayOptions.FallBackConfigs)
			if err != nil {
				return err
			}
			s, err := json.Marshal(&coreConf.VLessInboundConfig{
				Decryption: "none",
				Fallbacks:  fallbackConfigs,
			})
			if err != nil {
				return fmt.Errorf("marshal vless fallback config error: %s", err)
			}
			inbound.Settings = (*json.RawMessage)(&s)
		} else {
			var err error
			decryption := "none"
			if nodeInfo.VAllss.Encryption != "" {
				switch nodeInfo.VAllss.Encryption {
				case "mlkem768x25519plus":
					encSettings := nodeInfo.VAllss.EncryptionSettings
					parts := []string{
						"mlkem768x25519plus",
						encSettings.Mode,
						encSettings.Ticket,
					}
					if encSettings.ServerPadding != "" {
						parts = append(parts, encSettings.ServerPadding)
					}
					parts = append(parts, encSettings.PrivateKey)
					decryption = strings.Join(parts, ".")
				default:
					return fmt.Errorf("vless decryption method %s is not support", nodeInfo.VAllss.Encryption)
				}
			}
			s, err := json.Marshal(&coreConf.VLessInboundConfig{
				Decryption: decryption,
			})
			if err != nil {
				return fmt.Errorf("marshal vless config error: %s", err)
			}
			inbound.Settings = (*json.RawMessage)(&s)
		}
	} else {
		// Set vmess
		inbound.Protocol = "vmess"
		var err error
		s, err := json.Marshal(&coreConf.VMessInboundConfig{})
		if err != nil {
			return fmt.Errorf("marshal vmess settings error: %s", err)
		}
		inbound.Settings = (*json.RawMessage)(&s)
	}
	if len(v.NetworkSettings) == 0 {
		return nil
	}

	t := coreConf.TransportProtocol(v.Network)
	inbound.StreamSetting = &coreConf.StreamConfig{Network: &t}
	switch v.Network {
	case "tcp":
		err := json.Unmarshal(v.NetworkSettings, &inbound.StreamSetting.TCPSettings)
		if err != nil {
			return fmt.Errorf("unmarshal tcp settings error: %s", err)
		}
	case "ws":
		err := json.Unmarshal(v.NetworkSettings, &inbound.StreamSetting.WSSettings)
		if err != nil {
			return fmt.Errorf("unmarshal ws settings error: %s", err)
		}
	case "grpc":
		err := json.Unmarshal(v.NetworkSettings, &inbound.StreamSetting.GRPCSettings)
		if err != nil {
			return fmt.Errorf("unmarshal grpc settings error: %s", err)
		}
	case "httpupgrade":
		err := json.Unmarshal(v.NetworkSettings, &inbound.StreamSetting.HTTPUPGRADESettings)
		if err != nil {
			return fmt.Errorf("unmarshal httpupgrade settings error: %s", err)
		}
	case "splithttp", "xhttp":
		err := json.Unmarshal(v.NetworkSettings, &inbound.StreamSetting.SplitHTTPSettings)
		if err != nil {
			return fmt.Errorf("unmarshal xhttp settings error: %s", err)
		}
	default:
		return errors.New("the network type is not vail")
	}
	return nil
}

func buildTrojan(config *conf.Options, nodeInfo *panel.NodeInfo, inbound *coreConf.InboundDetourConfig) error {
	inbound.Protocol = "trojan"
	v := nodeInfo.Trojan
	if config.XrayOptions.EnableFallback {
		// Set fallback
		fallbackConfigs, err := buildTrojanFallbacks(config.XrayOptions.FallBackConfigs)
		if err != nil {
			return err
		}
		s, err := json.Marshal(&coreConf.TrojanServerConfig{
			Fallbacks: fallbackConfigs,
		})
		inbound.Settings = (*json.RawMessage)(&s)
		if err != nil {
			return fmt.Errorf("marshal trojan fallback config error: %s", err)
		}
	} else {
		s := []byte("{}")
		inbound.Settings = (*json.RawMessage)(&s)
	}
	network := v.Network
	if network == "" {
		network = "tcp"
	}
	t := coreConf.TransportProtocol(network)
	inbound.StreamSetting = &coreConf.StreamConfig{Network: &t}
	if len(v.NetworkSettings) == 0 {
		return nil
	}
	switch network {
	case "tcp":
		err := json.Unmarshal(v.NetworkSettings, &inbound.StreamSetting.TCPSettings)
		if err != nil {
			return fmt.Errorf("unmarshal tcp settings error: %s", err)
		}
	case "ws":
		err := json.Unmarshal(v.NetworkSettings, &inbound.StreamSetting.WSSettings)
		if err != nil {
			return fmt.Errorf("unmarshal ws settings error: %s", err)
		}
	case "grpc":
		err := json.Unmarshal(v.NetworkSettings, &inbound.StreamSetting.GRPCSettings)
		if err != nil {
			return fmt.Errorf("unmarshal grpc settings error: %s", err)
		}
	default:
		return errors.New("the network type is not vail")
	}
	return nil
}

func buildShadowsocks(config *conf.Options, nodeInfo *panel.NodeInfo, inbound *coreConf.InboundDetourConfig) error {
	inbound.Protocol = "shadowsocks"
	s := nodeInfo.Shadowsocks
	settings := &coreConf.ShadowsocksServerConfig{
		Cipher: s.Cipher,
	}
	// Xray needs at least one static user, so add a random placeholder that no
	// client knows. Real users arrive later through AddUsers.
	cipher := s.Cipher
	var randomPasswd string
	if s.ServerKey != "" {
		// Shadowsocks 2022 multi-user: Xray-core v26.9.30+ rejects any user
		// key that is not exactly the cipher's key length ("bad key"), which
		// used to stop the whole inbound from starting. Generate raw key
		// bytes of the right size and base64 them, as the panel does.
		p := make([]byte, ss2022KeyLength(s.Cipher))
		if _, err := rand.Read(p); err != nil {
			return fmt.Errorf("generate random password error: %s", err)
		}
		settings.Password = s.ServerKey
		randomPasswd = base64.StdEncoding.EncodeToString(p)
		cipher = ""
	} else {
		p := make([]byte, 32)
		if _, err := rand.Read(p); err != nil {
			return fmt.Errorf("generate random password error: %s", err)
		}
		randomPasswd = hex.EncodeToString(p)
	}
	defaultSSuser := &coreConf.ShadowsocksUserConfig{
		Cipher:   cipher,
		Password: randomPasswd,
	}
	settings.Users = append(settings.Users, defaultSSuser)
	settings.NetworkList = &coreConf.NetworkList{"tcp", "udp"}
	// IVCheck has been removed from xray-core
	t := coreConf.TransportProtocol("tcp")
	inbound.StreamSetting = &coreConf.StreamConfig{Network: &t}
	sets, err := json.Marshal(settings)
	inbound.Settings = (*json.RawMessage)(&sets)
	if err != nil {
		return fmt.Errorf("marshal shadowsocks settings error: %s", err)
	}
	return nil
}

func buildVlessFallbacks(fallbackConfigs []conf.FallBackConfigForXray) ([]*coreConf.VLessInboundFallback, error) {
	if fallbackConfigs == nil {
		return nil, fmt.Errorf("you must provide FallBackConfigs")
	}
	vlessFallBacks := make([]*coreConf.VLessInboundFallback, len(fallbackConfigs))
	for i, c := range fallbackConfigs {
		if c.Dest == "" {
			return nil, fmt.Errorf("dest is required for fallback fialed")
		}
		var dest json.RawMessage
		dest, err := json.Marshal(c.Dest)
		if err != nil {
			return nil, fmt.Errorf("marshal dest %s config fialed: %s", dest, err)
		}
		vlessFallBacks[i] = &coreConf.VLessInboundFallback{
			Name: c.SNI,
			Alpn: c.Alpn,
			Path: c.Path,
			Dest: dest,
			Xver: c.ProxyProtocolVer,
		}
	}
	return vlessFallBacks, nil
}

func buildTrojanFallbacks(fallbackConfigs []conf.FallBackConfigForXray) ([]*coreConf.TrojanInboundFallback, error) {
	if fallbackConfigs == nil {
		return nil, fmt.Errorf("you must provide FallBackConfigs")
	}

	trojanFallBacks := make([]*coreConf.TrojanInboundFallback, len(fallbackConfigs))
	for i, c := range fallbackConfigs {

		if c.Dest == "" {
			return nil, fmt.Errorf("dest is required for fallback fialed")
		}

		var dest json.RawMessage
		dest, err := json.Marshal(c.Dest)
		if err != nil {
			return nil, fmt.Errorf("marshal dest %s config fialed: %s", dest, err)
		}
		trojanFallBacks[i] = &coreConf.TrojanInboundFallback{
			Name: c.SNI,
			Alpn: c.Alpn,
			Path: c.Path,
			Dest: dest,
			Xver: c.ProxyProtocolVer,
		}
	}
	return trojanFallBacks, nil
}

// anyTLSNetwork returns the transport an AnyTLS node runs on. The panel may
// leave network empty (plain AnyTLS over TLS), which means tcp.
func anyTLSNetwork(v *panel.AnyTlsNode) string {
	if v == nil || v.Network == "" {
		return "tcp"
	}
	return v.Network
}

// buildAnyTLS builds the Xray AnyTLS inbound, mirroring v2node's buildAnyTLS:
// settings only carry the panel's paddingScheme (one line per entry, joined
// with "\n" inside xray-core); users are injected later through AddUsers.
// The transport defaults to tcp but the panel may select ws / grpc /
// httpupgrade / xhttp via network + network_settings. TLS itself is applied by
// buildInbound from nodeInfo.Security (the panel always marks anytls as tls).
func buildAnyTLS(nodeInfo *panel.NodeInfo, inbound *coreConf.InboundDetourConfig) error {
	inbound.Protocol = "anytls"
	v := nodeInfo.AnyTls
	if v == nil {
		return fmt.Errorf("anytls config is missing")
	}
	settings := &coreConf.AnyTLSServerConfig{
		PaddingScheme: v.PaddingScheme,
	}
	network := anyTLSNetwork(v)
	t := coreConf.TransportProtocol(network)
	inbound.StreamSetting = &coreConf.StreamConfig{Network: &t}
	if len(v.NetworkSettings) > 0 {
		switch network {
		case "tcp":
			if err := json.Unmarshal(v.NetworkSettings, &inbound.StreamSetting.TCPSettings); err != nil {
				return fmt.Errorf("unmarshal tcp settings error: %s", err)
			}
		case "ws":
			if err := json.Unmarshal(v.NetworkSettings, &inbound.StreamSetting.WSSettings); err != nil {
				return fmt.Errorf("unmarshal ws settings error: %s", err)
			}
		case "grpc":
			if err := json.Unmarshal(v.NetworkSettings, &inbound.StreamSetting.GRPCSettings); err != nil {
				return fmt.Errorf("unmarshal grpc settings error: %s", err)
			}
		case "httpupgrade":
			if err := json.Unmarshal(v.NetworkSettings, &inbound.StreamSetting.HTTPUPGRADESettings); err != nil {
				return fmt.Errorf("unmarshal httpupgrade settings error: %s", err)
			}
		case "splithttp", "xhttp":
			if err := json.Unmarshal(v.NetworkSettings, &inbound.StreamSetting.SplitHTTPSettings); err != nil {
				return fmt.Errorf("unmarshal xhttp settings error: %s", err)
			}
		default:
			return errors.New("the network type is not vail")
		}
	}
	sets, err := json.Marshal(settings)
	if err != nil {
		return fmt.Errorf("marshal anytls settings error: %s", err)
	}
	inbound.Settings = (*json.RawMessage)(&sets)
	return nil
}

func buildHysteria2(option *conf.Options, nodeInfo *panel.NodeInfo, inbound *coreConf.InboundDetourConfig) error {
	inbound.Protocol = "hysteria"
	s := nodeInfo.Hysteria2
	if s == nil {
		return fmt.Errorf("hysteria2 config is missing")
	}
	settings := &coreConf.HysteriaServerConfig{
		Version: 2,
	}

	t := coreConf.TransportProtocol("hysteria")
	up := coreConf.Bandwidth(strconv.Itoa(s.UpMbps) + "mbps")
	down := coreConf.Bandwidth(strconv.Itoa(s.DownMbps) + "mbps")
	inbound.StreamSetting = &coreConf.StreamConfig{Network: &t}
	hysteriasetting := &coreConf.HysteriaConfig{
		Version: 2,
	}
	var finalmask *coreConf.FinalMask
	if !s.Ignore_Client_Bandwidth && (s.UpMbps > 0 || s.DownMbps > 0) {
		finalmask = &coreConf.FinalMask{
			QuicParams: &coreConf.QuicParamsConfig{
				Congestion: "force-brutal",
				BrutalUp:   up,
				BrutalDown: down,
			},
		}
	}
	if s.ObfsType != "" && s.ObfsPassword != "" {
		// W4.4 / audit #7: build the obfs settings via json.Marshal instead
		// of fmt.Sprintf, otherwise a panel-controlled password containing
		// `"`, `\`, or `"}{"...` would inject arbitrary JSON fields into the
		// xray config (or break parsing entirely → DoS).
		obfsSettings, mErr := json.Marshal(map[string]string{"password": s.ObfsPassword})
		if mErr != nil {
			return fmt.Errorf("marshal obfs settings error: %s", mErr)
		}
		rawobfsJSON := json.RawMessage(obfsSettings)
		udp := []coreConf.Mask{
			{
				Type:     s.ObfsType,
				Settings: &rawobfsJSON,
			},
		}
		if finalmask == nil {
			finalmask = &coreConf.FinalMask{}
		}
		finalmask.Udp = udp
	}
	// Local QUIC tuning (receive windows / idle timeout / stream cap). Only
	// the fields the operator set are copied; zero keeps xray's default, so
	// an empty section is indistinguishable from no section at all.
	if option != nil && option.XrayOptions != nil && !option.XrayOptions.Hysteria2QuicParams.IsZero() {
		q := option.XrayOptions.Hysteria2QuicParams
		if finalmask == nil {
			finalmask = &coreConf.FinalMask{}
		}
		if finalmask.QuicParams == nil {
			finalmask.QuicParams = &coreConf.QuicParamsConfig{}
		}
		qp := finalmask.QuicParams
		qp.InitStreamReceiveWindow = q.InitStreamReceiveWindow
		qp.MaxStreamReceiveWindow = q.MaxStreamReceiveWindow
		qp.InitConnectionReceiveWindow = q.InitConnectionReceiveWindow
		qp.MaxConnectionReceiveWindow = q.MaxConnectionReceiveWindow
		qp.MaxIdleTimeout = q.MaxIdleTimeout
		qp.KeepAlivePeriod = q.KeepAlivePeriod
		qp.MaxIncomingStreams = q.MaxIncomingStreams
		qp.DisablePathMTUDiscovery = q.DisablePathMTUDiscovery
	}
	inbound.StreamSetting.FinalMask = finalmask
	sets, err := json.Marshal(settings)
	inbound.Settings = (*json.RawMessage)(&sets)
	inbound.StreamSetting.HysteriaSettings = hysteriasetting
	if err != nil {
		return fmt.Errorf("marshal hysteria2 settings error: %s", err)
	}
	return nil
}

// buildSniffingConfig returns the inbound sniffing settings. HTTP Host and
// TLS SNI always rewrite the target so domain routing rules apply to TCP.
// EnableQuicSniffing adds "quic": xray then reads the SNI from a client's
// QUIC Initial and rewrites the UDP target too, so QUIC traffic (HTTP/3 to
// ChatGPT, Google and so on) follows the same domain rules instead of
// falling through to the IP-only rules.
func buildSniffingConfig(opt *conf.XrayOptions) *coreConf.SniffingConfig {
	sniffing := &coreConf.SniffingConfig{
		Enabled:      true,
		DestOverride: coreConf.StringList{"http", "tls"},
	}
	if opt == nil {
		return sniffing
	}
	if opt.DisableSniffing {
		sniffing.Enabled = false
	}
	if opt.EnableQuicSniffing {
		sniffing.DestOverride = append(sniffing.DestOverride, "quic")
	}
	return sniffing
}
