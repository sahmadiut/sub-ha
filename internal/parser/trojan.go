package parser

import (
	"fmt"
	"net/url"
	"strings"
)

func parseTrojan(raw string, index int) (Node, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return Node{}, fmt.Errorf("invalid trojan URI: %w", err)
	}

	password := u.User.Username()
	if password == "" {
		return Node{}, fmt.Errorf("trojan URI missing password")
	}

	host := u.Hostname()
	if host == "" {
		return Node{}, fmt.Errorf("trojan URI missing host")
	}
	port, err := parsePort(u.Port())
	if err != nil {
		return Node{}, fmt.Errorf("trojan URI: %w", err)
	}

	q := u.Query()
	security := strings.TrimSpace(q.Get("security"))
	if security == "" {
		security = "tls"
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
	tag := makeTag(index, "trojan", remark)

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
		"protocol": "trojan",
		"settings": map[string]any{
			"servers": []map[string]any{
				{
					"address":  host,
					"port":     port,
					"password": password,
				},
			},
		},
		"streamSettings": stream,
	}

	return Node{
		Tag:      tag,
		Name:     remark,
		Protocol: "trojan",
		Address:  host,
		Port:     port,
		RawURI:   raw,
		Outbound: outbound,
	}, nil
}
