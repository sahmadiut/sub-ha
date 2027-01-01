package parser

import (
	"fmt"
	"net/url"
	"strings"
)

func parseVLESS(raw string, index int) (Node, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return Node{}, fmt.Errorf("invalid vless URI: %w", err)
	}

	uuid := strings.TrimSpace(u.User.Username())
	if uuid == "" {
		return Node{}, fmt.Errorf("vless URI missing user UUID")
	}

	host := u.Hostname()
	if host == "" {
		return Node{}, fmt.Errorf("vless URI missing host")
	}
	port, err := parsePort(u.Port())
	if err != nil {
		return Node{}, fmt.Errorf("vless URI: %w", err)
	}

	q := u.Query()
	encryption := strings.TrimSpace(q.Get("encryption"))
	if encryption == "" {
		encryption = "none"
	}

	security := strings.TrimSpace(q.Get("security"))
	if security == "" {
		security = "none"
	}
	if strings.EqualFold(security, "reality") && strings.TrimSpace(q.Get("pbk")) == "" {
		return Node{}, fmt.Errorf("vless reality URI missing pbk (publicKey)")
	}

	sni := strings.TrimSpace(q.Get("sni"))
	if sni == "" {
		sni = strings.TrimSpace(q.Get("peer"))
	}
	if sni == "" && strings.EqualFold(security, "tls") {
		sni = host
	}

	netType := strings.TrimSpace(q.Get("type"))
	if netType == "" {
		netType = strings.TrimSpace(q.Get("net"))
	}

	remark := u.Fragment
	tag := makeTag(index, "vless", remark)

	userObj := map[string]any{
		"id":         uuid,
		"encryption": encryption,
	}
	if flow := strings.TrimSpace(q.Get("flow")); flow != "" {
		userObj["flow"] = flow
	}

	stream := buildStreamSettings(streamParams{
		Network:       netType,
		Security:      security,
		ServerName:    sni,
		Fingerprint:   strings.TrimSpace(q.Get("fp")),
		ALPN:          splitCSV(q.Get("alpn")),
		AllowInsecure: isTruthy(q.Get("allowInsecure")) || isTruthy(q.Get("insecure")),
		PublicKey:     strings.TrimSpace(q.Get("pbk")),
		ShortID:       strings.TrimSpace(q.Get("sid")),
		SpiderX:       strings.TrimSpace(q.Get("spx")),
		Host:          strings.TrimSpace(q.Get("host")),
		Path:          q.Get("path"),
		HeaderType:    strings.TrimSpace(q.Get("headerType")),
		ServiceName:   strings.TrimSpace(q.Get("serviceName")),
		GRPCMode:      strings.TrimSpace(q.Get("mode")),
		Authority:     strings.TrimSpace(q.Get("authority")),
		XHTTPMode:     strings.TrimSpace(q.Get("mode")),
	})

	outbound := map[string]any{
		"tag":      tag,
		"protocol": "vless",
		"settings": map[string]any{
			"vnext": []map[string]any{
				{
					"address": host,
					"port":    port,
					"users":   []map[string]any{userObj},
				},
			},
		},
		"streamSettings": stream,
	}

	return Node{
		Tag:      tag,
		Name:     remark,
		Protocol: "vless",
		Address:  host,
		Port:     port,
		RawURI:   raw,
		Outbound: outbound,
	}, nil
}
