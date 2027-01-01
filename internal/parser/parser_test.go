package parser

import (
	"encoding/base64"
	"strings"
	"testing"
)

func TestParseVLESSReality(t *testing.T) {
	uri := "vless://11111111-1111-1111-1111-111111111111@203.0.113.10:443?encryption=none&flow=xtls-rprx-vision&security=reality&sni=www.cloudflare.com&fp=chrome&pbk=PUBKEY123&sid=ab12&spx=%2F&type=tcp#DE-Reality"
	node, err := ParseURI(uri, 1)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if node.Protocol != "vless" || node.Address != "203.0.113.10" || node.Port != 443 {
		t.Fatalf("unexpected node metadata: %+v", node)
	}
	if node.Tag != "xray-01-de-reality" {
		t.Errorf("unexpected tag: %s", node.Tag)
	}
	ss := node.Outbound["streamSettings"].(map[string]any)
	if ss["security"] != "reality" || ss["network"] != "tcp" {
		t.Errorf("unexpected streamSettings: %+v", ss)
	}
	rs := ss["realitySettings"].(map[string]any)
	if rs["publicKey"] != "PUBKEY123" || rs["shortId"] != "ab12" || rs["serverName"] != "www.cloudflare.com" {
		t.Errorf("unexpected realitySettings: %+v", rs)
	}
}

func TestParseVLESSXHTTPAndWS(t *testing.T) {
	wsURI := "vless://22222222-2222-2222-2222-222222222222@cdn.example.net:443?security=tls&type=ws&host=cdn.example.net&path=%2Fws-sub&alpn=http%2F1.1#WS-Node"
	wsNode, err := ParseURI(wsURI, 2)
	if err != nil {
		t.Fatalf("ws parse failed: %v", err)
	}
	wsSS := wsNode.Outbound["streamSettings"].(map[string]any)
	if wsSS["network"] != "ws" {
		t.Errorf("expected ws network, got %v", wsSS["network"])
	}
	wsCfg := wsSS["wsSettings"].(map[string]any)
	if wsCfg["path"] != "/ws-sub" {
		t.Errorf("unexpected ws path: %v", wsCfg["path"])
	}

	xhttpURI := "vless://22222222-2222-2222-2222-222222222222@edge.example.net:443?security=tls&type=splithttp&host=edge.example.net&path=%2Fx&mode=auto#XHTTP-Node"
	xNode, err := ParseURI(xhttpURI, 3)
	if err != nil {
		t.Fatalf("xhttp parse failed: %v", err)
	}
	xSS := xNode.Outbound["streamSettings"].(map[string]any)
	if xSS["network"] != "xhttp" {
		t.Errorf("expected splithttp normalized to xhttp, got %v", xSS["network"])
	}
}

func TestParseVMessStringAndNumericPort(t *testing.T) {
	jsonPayload := `{"v":"2","ps":"NL-WS","add":"198.51.100.5","port":"443","id":"33333333-3333-3333-3333-333333333333","aid":"0","scy":"auto","net":"ws","type":"none","host":"nl.example.com","path":"/vm","tls":"tls","sni":"nl.example.com"}`
	uri := "vmess://" + base64.StdEncoding.EncodeToString([]byte(jsonPayload))

	node, err := ParseURI(uri, 1)
	if err != nil {
		t.Fatalf("vmess parse failed: %v", err)
	}
	if node.Protocol != "vmess" || node.Port != 443 || node.Address != "198.51.100.5" {
		t.Fatalf("unexpected vmess node: %+v", node)
	}

	numPayload := `{"v":"2","ps":"NL-NUM","add":"198.51.100.6","port":8443,"id":"33333333-3333-3333-3333-333333333333","aid":0,"net":"grpc","path":"my-grpc","tls":"tls"}`
	uri2 := "vmess://" + base64.RawStdEncoding.EncodeToString([]byte(numPayload))
	node2, err := ParseURI(uri2, 2)
	if err != nil {
		t.Fatalf("vmess numeric port parse failed: %v", err)
	}
	if node2.Port != 8443 {
		t.Errorf("expected port 8443, got %d", node2.Port)
	}
}

func TestParseTrojanGRPC(t *testing.T) {
	uri := "trojan://super-secret@203.0.113.20:443?sni=tr.example.org&type=grpc&serviceName=tr-svc&mode=multi#TR-GRPC"
	node, err := ParseURI(uri, 4)
	if err != nil {
		t.Fatalf("trojan parse failed: %v", err)
	}
	if node.Protocol != "trojan" || node.Port != 443 {
		t.Fatalf("unexpected trojan node: %+v", node)
	}
	ss := node.Outbound["streamSettings"].(map[string]any)
	if ss["security"] != "tls" || ss["network"] != "grpc" {
		t.Errorf("expected default tls + grpc, got %+v", ss)
	}
	grpcCfg := ss["grpcSettings"].(map[string]any)
	if grpcCfg["serviceName"] != "tr-svc" || grpcCfg["multiMode"] != true {
		t.Errorf("unexpected grpcSettings: %+v", grpcCfg)
	}
}

func TestParseShadowsocksSIP002AndLegacy(t *testing.T) {
	// SIP002
	userInfo := base64.RawURLEncoding.EncodeToString([]byte("aes-256-gcm:my-pass:with-colon"))
	sipURI := "ss://" + userInfo + "@203.0.113.30:8388#SS-SIP002"
	node, err := ParseURI(sipURI, 5)
	if err != nil {
		t.Fatalf("ss SIP002 failed: %v", err)
	}
	servers := node.Outbound["settings"].(map[string]any)["servers"].([]map[string]any)
	if servers[0]["method"] != "aes-256-gcm" || servers[0]["password"] != "my-pass:with-colon" {
		t.Errorf("unexpected ss server credentials: %+v", servers[0])
	}

	// Legacy full base64
	legacyPayload := base64.StdEncoding.EncodeToString([]byte("chacha20-ietf-poly1305:legacy-pass@203.0.113.31:9001"))
	legacyURI := "ss://" + legacyPayload + "#SS-Legacy"
	node2, err := ParseURI(legacyURI, 6)
	if err != nil {
		t.Fatalf("ss legacy failed: %v", err)
	}
	if node2.Address != "203.0.113.31" || node2.Port != 9001 {
		t.Errorf("unexpected ss legacy node: %+v", node2)
	}
}

func TestParseReaderSkipsCommentsAndCollectsErrors(t *testing.T) {
	content := strings.Join([]string{
		"# Comment line",
		"",
		"trojan://pass1@203.0.113.1:443#Same",
		"not-a-valid-uri://foo",
		"trojan://pass2@203.0.113.2:443#Same",
		"vless://11111111-1111-1111-1111-111111111111@203.0.113.3:443?security=reality#MissingPBK",
	}, "\n")

	nodes, errs := ParseReader(strings.NewReader(content))
	if len(nodes) != 2 {
		t.Fatalf("expected 2 valid nodes, got %d", len(nodes))
	}
	if len(errs) != 2 {
		t.Fatalf("expected 2 parse errors, got %d (%+v)", len(errs), errs)
	}
	if nodes[0].Tag == nodes[1].Tag {
		t.Errorf("expected unique tags, both got %q", nodes[0].Tag)
	}
}
