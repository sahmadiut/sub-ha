package parser

import (
	"fmt"
	"net"
	"net/url"
	"strings"
)

func parseShadowsocks(raw string, index int) (Node, error) {
	body := raw[len("ss://"):]

	var remark string
	if hashIdx := strings.IndexByte(body, '#'); hashIdx >= 0 {
		remark = body[hashIdx+1:]
		body = body[:hashIdx]
	}

	// Strip optional query string (e.g., plugin=...)
	if qIdx := strings.IndexByte(body, '?'); qIdx >= 0 {
		body = body[:qIdx]
	}

	var method, password, hostPort string

	if atIdx := strings.LastIndexByte(body, '@'); atIdx >= 0 {
		// SIP002 format: <base64(method:password)>@host:port or method:password@host:port
		userPart := body[:atIdx]
		hostPort = body[atIdx+1:]

		if unescaped, err := url.PathUnescape(userPart); err == nil {
			userPart = unescaped
		}

		if strings.Contains(userPart, ":") {
			method, password, _ = strings.Cut(userPart, ":")
		} else {
			decoded, err := decodeBase64Flexible(userPart)
			if err != nil {
				return Node{}, fmt.Errorf("ss SIP002 userinfo decode: %w", err)
			}
			var ok bool
			method, password, ok = strings.Cut(string(decoded), ":")
			if !ok {
				return Node{}, fmt.Errorf("ss userinfo missing method:password separator")
			}
		}
	} else {
		// Legacy format: ss://<base64(method:password@host:port)>
		decoded, err := decodeBase64Flexible(body)
		if err != nil {
			return Node{}, fmt.Errorf("ss legacy decode: %w", err)
		}
		decodedStr := string(decoded)
		lastAt := strings.LastIndexByte(decodedStr, '@')
		if lastAt < 0 {
			return Node{}, fmt.Errorf("ss legacy payload missing '@'")
		}
		userPart := decodedStr[:lastAt]
		hostPort = decodedStr[lastAt+1:]

		var ok bool
		method, password, ok = strings.Cut(userPart, ":")
		if !ok {
			return Node{}, fmt.Errorf("ss legacy payload missing method:password separator")
		}
	}

	method = strings.TrimSpace(method)
	if method == "" || password == "" {
		return Node{}, fmt.Errorf("ss URI missing cipher method or password")
	}

	host, portStr, err := net.SplitHostPort(strings.TrimSpace(hostPort))
	if err != nil {
		return Node{}, fmt.Errorf("ss URI invalid host:port %q: %w", hostPort, err)
	}
	port, err := parsePort(portStr)
	if err != nil {
		return Node{}, fmt.Errorf("ss URI: %w", err)
	}

	tag := makeTag(index, "ss", remark)

	outbound := map[string]any{
		"tag":      tag,
		"protocol": "shadowsocks",
		"settings": map[string]any{
			"servers": []map[string]any{
				{
					"address":  host,
					"port":     port,
					"method":   method,
					"password": password,
				},
			},
		},
	}

	return Node{
		Tag:      tag,
		Name:     remark,
		Protocol: "shadowsocks",
		Address:  host,
		Port:     port,
		RawURI:   raw,
		Outbound: outbound,
	}, nil
}
