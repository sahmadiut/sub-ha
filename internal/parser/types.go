package parser

import (
	"bufio"
	"encoding/base64"
	"fmt"
	"io"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
)

// Node represents a single parsed V2Ray share URI converted into an Xray outbound.
type Node struct {
	Tag      string         `json:"tag"`
	Name     string         `json:"name"`
	Protocol string         `json:"protocol"`
	Address  string         `json:"address"`
	Port     int            `json:"port"`
	RawURI   string         `json:"-"`
	Outbound map[string]any `json:"outbound"`
}

// ParseError captures a non-fatal parse failure for a single line in configs.txt.
type ParseError struct {
	Line int    `json:"line"`
	URI  string `json:"uri"`
	Err  error  `json:"-"`
}

func (e ParseError) Error() string {
	return fmt.Sprintf("line %d: %v", e.Line, e.Err)
}

// ParseFile reads a configs.txt file and returns all valid parsed Nodes plus any per-line ParseErrors.
func ParseFile(path string) ([]Node, []ParseError, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, fmt.Errorf("open configs file: %w", err)
	}
	defer f.Close()

	nodes, parseErrs := ParseReader(f)
	return nodes, parseErrs, nil
}

// ParseReader parses newline-delimited V2Ray share URIs, skipping blank lines and '#' comments.
func ParseReader(r io.Reader) ([]Node, []ParseError) {
	var (
		nodes     []Node
		parseErrs []ParseError
		seenTags  = make(map[string]int)
	)

	scanner := bufio.NewScanner(r)
	// Allow long share links (e.g., large VMess JSON or custom headers).
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)

	lineNum := 0
	for scanner.Scan() {
		lineNum++
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}

		node, err := ParseURI(line, len(nodes)+1)
		if err != nil {
			parseErrs = append(parseErrs, ParseError{
				Line: lineNum,
				URI:  redactURI(line),
				Err:  err,
			})
			continue
		}

		// Guarantee unique outbound tags across the entire Xray config.
		baseTag := node.Tag
		if count, exists := seenTags[baseTag]; exists {
			seenTags[baseTag] = count + 1
			node.Tag = fmt.Sprintf("%s-%d", baseTag, count+1)
			node.Outbound["tag"] = node.Tag
		} else {
			seenTags[baseTag] = 1
		}

		nodes = append(nodes, node)
	}

	if err := scanner.Err(); err != nil {
		parseErrs = append(parseErrs, ParseError{
			Line: lineNum,
			Err:  fmt.Errorf("read error: %w", err),
		})
	}

	return nodes, parseErrs
}

// ParseURI parses a single vless://, vmess://, trojan://, or ss:// share URI.
func ParseURI(raw string, index int) (Node, error) {
	raw = strings.TrimSpace(raw)
	lower := strings.ToLower(raw)

	switch {
	case strings.HasPrefix(lower, "vless://"):
		return parseVLESS(raw, index)
	case strings.HasPrefix(lower, "vmess://"):
		return parseVMess(raw, index)
	case strings.HasPrefix(lower, "trojan://"):
		return parseTrojan(raw, index)
	case strings.HasPrefix(lower, "ss://"):
		return parseShadowsocks(raw, index)
	default:
		return Node{}, fmt.Errorf("unsupported URI scheme")
	}
}

var nonTagChars = regexp.MustCompile(`[^a-zA-Z0-9_-]+`)

func makeTag(index int, protocol, remark string) string {
	clean := strings.TrimSpace(remark)
	if decoded, err := url.QueryUnescape(clean); err == nil {
		clean = decoded
	}
	clean = nonTagChars.ReplaceAllString(clean, "-")
	clean = strings.Trim(clean, "-_")
	if len(clean) > 24 {
		clean = strings.TrimRight(clean[:24], "-_")
	}
	if clean == "" {
		return fmt.Sprintf("xray-%02d-%s", index, protocol)
	}
	return fmt.Sprintf("xray-%02d-%s", index, strings.ToLower(clean))
}

func decodeBase64Flexible(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	// Strip whitespace/newlines that occasionally appear in pasted links.
	s = strings.Map(func(r rune) rune {
		if r == '\r' || r == '\n' || r == ' ' || r == '\t' {
			return -1
		}
		return r
	}, s)

	encodings := []*base64.Encoding{
		base64.StdEncoding,
		base64.RawStdEncoding,
		base64.URLEncoding,
		base64.RawURLEncoding,
	}
	for _, enc := range encodings {
		if out, err := enc.DecodeString(s); err == nil {
			return out, nil
		}
	}
	return nil, fmt.Errorf("invalid base64 payload")
}

func parsePort(portStr string) (int, error) {
	p, err := strconv.Atoi(strings.TrimSpace(portStr))
	if err != nil || p < 1 || p > 65535 {
		return 0, fmt.Errorf("invalid port %q", portStr)
	}
	return p, nil
}

func isTruthy(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func splitCSV(v string) []string {
	if strings.TrimSpace(v) == "" {
		return nil
	}
	parts := strings.Split(v, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func redactURI(uri string) string {
	if len(uri) <= 32 {
		return uri
	}
	return uri[:24] + "..."
}

// buildStreamSettings constructs Xray streamSettings for vless, vmess, and trojan.
type streamParams struct {
	Network       string
	Security      string
	ServerName    string
	Fingerprint   string
	ALPN          []string
	AllowInsecure bool
	PublicKey     string
	ShortID       string
	SpiderX       string
	Host          string
	Path          string
	HeaderType    string
	ServiceName   string
	GRPCMode      string
	Authority     string
	XHTTPMode     string
}

func buildStreamSettings(p streamParams) map[string]any {
	netType := strings.ToLower(strings.TrimSpace(p.Network))
	switch netType {
	case "", "raw":
		netType = "tcp"
	case "splithttp":
		netType = "xhttp"
	}

	sec := strings.ToLower(strings.TrimSpace(p.Security))
	if sec == "" {
		sec = "none"
	}

	ss := map[string]any{
		"network":  netType,
		"security": sec,
	}

	switch sec {
	case "tls":
		tlsCfg := map[string]any{}
		if p.ServerName != "" {
			tlsCfg["serverName"] = p.ServerName
		}
		if p.Fingerprint != "" {
			tlsCfg["fingerprint"] = p.Fingerprint
		}
		if len(p.ALPN) > 0 {
			tlsCfg["alpn"] = p.ALPN
		}
		if p.AllowInsecure {
			tlsCfg["allowInsecure"] = true
		}
		ss["tlsSettings"] = tlsCfg

	case "reality":
		realityCfg := map[string]any{
			"publicKey": p.PublicKey,
		}
		if p.ServerName != "" {
			realityCfg["serverName"] = p.ServerName
		}
		if p.Fingerprint != "" {
			realityCfg["fingerprint"] = p.Fingerprint
		} else {
			realityCfg["fingerprint"] = "chrome"
		}
		if p.ShortID != "" {
			realityCfg["shortId"] = p.ShortID
		}
		if p.SpiderX != "" {
			realityCfg["spiderX"] = p.SpiderX
		}
		ss["realitySettings"] = realityCfg
	}

	switch netType {
	case "tcp":
		if strings.EqualFold(p.HeaderType, "http") {
			path := p.Path
			if path == "" {
				path = "/"
			}
			req := map[string]any{
				"path": []string{path},
			}
			if p.Host != "" {
				req["headers"] = map[string]any{
					"Host": splitCSV(p.Host),
				}
			}
			ss["tcpSettings"] = map[string]any{
				"header": map[string]any{
					"type":    "http",
					"request": req,
				},
			}
		}

	case "ws":
		wsCfg := map[string]any{}
		if p.Path != "" {
			wsCfg["path"] = p.Path
		} else {
			wsCfg["path"] = "/"
		}
		if p.Host != "" {
			wsCfg["headers"] = map[string]any{
				"Host": p.Host,
			}
		}
		ss["wsSettings"] = wsCfg

	case "grpc":
		grpcCfg := map[string]any{}
		if p.ServiceName != "" {
			grpcCfg["serviceName"] = p.ServiceName
		}
		if strings.EqualFold(p.GRPCMode, "multi") {
			grpcCfg["multiMode"] = true
		}
		if p.Authority != "" {
			grpcCfg["authority"] = p.Authority
		}
		ss["grpcSettings"] = grpcCfg

	case "httpupgrade":
		huCfg := map[string]any{}
		if p.Path != "" {
			huCfg["path"] = p.Path
		} else {
			huCfg["path"] = "/"
		}
		if p.Host != "" {
			huCfg["host"] = p.Host
		}
		ss["httpupgradeSettings"] = huCfg

	case "xhttp":
		xCfg := map[string]any{}
		if p.Path != "" {
			xCfg["path"] = p.Path
		} else {
			xCfg["path"] = "/"
		}
		if p.Host != "" {
			xCfg["host"] = p.Host
		}
		if p.XHTTPMode != "" {
			xCfg["mode"] = p.XHTTPMode
		}
		ss["xhttpSettings"] = xCfg
	}

	return ss
}
