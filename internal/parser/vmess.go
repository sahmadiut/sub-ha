package parser

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// flexInt handles VMess JSON fields like port and aid that may be encoded as either strings or integers.
type flexInt int

func (f *flexInt) UnmarshalJSON(data []byte) error {
	s := strings.TrimSpace(string(data))
	if s == "" || s == "null" || s == `""` {
		*f = 0
		return nil
	}
	if strings.HasPrefix(s, `"`) && strings.HasSuffix(s, `"`) {
		unquoted, err := strconv.Unquote(s)
		if err != nil {
			return err
		}
		if strings.TrimSpace(unquoted) == "" {
			*f = 0
			return nil
		}
		v, err := strconv.Atoi(strings.TrimSpace(unquoted))
		if err != nil {
			return err
		}
		*f = flexInt(v)
		return nil
	}
	var v int
	if err := json.Unmarshal(data, &v); err != nil {
		return err
	}
	*f = flexInt(v)
	return nil
}

type vmessPayload struct {
	V             string  `json:"v"`
	PS            string  `json:"ps"`
	Add           string  `json:"add"`
	Port          flexInt `json:"port"`
	ID            string  `json:"id"`
	Aid           flexInt `json:"aid"`
	Scy           string  `json:"scy"`
	Net           string  `json:"net"`
	Type          string  `json:"type"`
	Host          string  `json:"host"`
	Path          string  `json:"path"`
	TLS           string  `json:"tls"`
	SNI           string  `json:"sni"`
	ALPN          string  `json:"alpn"`
	FP            string  `json:"fp"`
	AllowInsecure any     `json:"allowInsecure"`
}

func parseVMess(raw string, index int) (Node, error) {
	encoded := strings.TrimSpace(raw[len("vmess://"):])
	if encoded == "" {
		return Node{}, fmt.Errorf("empty vmess payload")
	}

	decoded, err := decodeBase64Flexible(encoded)
	if err != nil {
		return Node{}, fmt.Errorf("vmess decode: %w", err)
	}

	var p vmessPayload
	if err := json.Unmarshal(decoded, &p); err != nil {
		return Node{}, fmt.Errorf("vmess json: %w", err)
	}

	host := strings.TrimSpace(p.Add)
	if host == "" {
		return Node{}, fmt.Errorf("vmess payload missing add (address)")
	}
	port := int(p.Port)
	if port < 1 || port > 65535 {
		return Node{}, fmt.Errorf("vmess payload invalid port %d", port)
	}
	id := strings.TrimSpace(p.ID)
	if id == "" {
		return Node{}, fmt.Errorf("vmess payload missing id (UUID)")
	}

	scy := strings.TrimSpace(p.Scy)
	if scy == "" {
		scy = "auto"
	}

	security := "none"
	if strings.EqualFold(strings.TrimSpace(p.TLS), "tls") {
		security = "tls"
	}

	sni := strings.TrimSpace(p.SNI)
	if sni == "" && security == "tls" {
		if p.Host != "" {
			sni = strings.TrimSpace(p.Host)
		} else {
			sni = host
		}
	}

	allowInsecure := false
	switch v := p.AllowInsecure.(type) {
	case bool:
		allowInsecure = v
	case float64:
		allowInsecure = v != 0
	case string:
		allowInsecure = isTruthy(v)
	}

	tag := makeTag(index, "vmess", p.PS)

	netType := strings.ToLower(strings.TrimSpace(p.Net))
	serviceName := ""
	if netType == "grpc" {
		serviceName = strings.TrimSpace(p.Path)
	}

	stream := buildStreamSettings(streamParams{
		Network:       netType,
		Security:      security,
		ServerName:    sni,
		Fingerprint:   strings.TrimSpace(p.FP),
		ALPN:          splitCSV(p.ALPN),
		AllowInsecure: allowInsecure,
		Host:          strings.TrimSpace(p.Host),
		Path:          p.Path,
		HeaderType:    strings.TrimSpace(p.Type),
		ServiceName:   serviceName,
		GRPCMode:      strings.TrimSpace(p.Type),
	})

	outbound := map[string]any{
		"tag":      tag,
		"protocol": "vmess",
		"settings": map[string]any{
			"vnext": []map[string]any{
				{
					"address": host,
					"port":    port,
					"users": []map[string]any{
						{
							"id":       id,
							"alterId":  int(p.Aid),
							"security": scy,
						},
					},
				},
			},
		},
		"streamSettings": stream,
	}

	return Node{
		Tag:      tag,
		Name:     strings.TrimSpace(p.PS),
		Protocol: "vmess",
		Address:  host,
		Port:     port,
		RawURI:   raw,
		Outbound: outbound,
	}, nil
}
