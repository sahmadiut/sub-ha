package xray

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/sub-ha/sub-ha/internal/parser"
)

// PoolNode describes a single Xray outbound exposed via its dedicated local SOCKS5 port.
type PoolNode struct {
	Tag        string `json:"tag"`
	Name       string `json:"name"`
	Protocol   string `json:"protocol"`
	Address    string `json:"address"`
	RemotePort int    `json:"remote_port"`
	SocksAddr  string `json:"socks_addr"`
	SocksPort  int    `json:"socks_port"`
	InboundTag string `json:"inbound_tag"`
}

// GeneratedConfig holds the unified single-process Xray JSON and its local SOCKS5 mapping.
type GeneratedConfig struct {
	JSON     []byte
	Nodes    []PoolNode
	BasePort int
}

// GenerateConfig builds a single Xray-core JSON configuration exposing N local
// SOCKS5 inbounds (127.0.0.1:basePort..basePort+N-1) mapped 1-to-1 via routing
// rules to the N parsed outbounds.
func GenerateConfig(nodes []parser.Node, basePort int) (*GeneratedConfig, error) {
	if len(nodes) == 0 {
		return nil, fmt.Errorf("cannot generate xray config with zero nodes")
	}
	if basePort < 1024 || basePort+len(nodes)-1 > 65535 {
		return nil, fmt.Errorf("port range %d..%d out of valid bounds", basePort, basePort+len(nodes)-1)
	}

	inbounds := make([]map[string]any, 0, len(nodes))
	outbounds := make([]map[string]any, 0, len(nodes)+2)
	rules := make([]map[string]any, 0, len(nodes))
	poolNodes := make([]PoolNode, 0, len(nodes))

	for i, n := range nodes {
		port := basePort + i
		inboundTag := fmt.Sprintf("in-%03d", i+1)

		inbounds = append(inbounds, map[string]any{
			"tag":      inboundTag,
			"listen":   "127.0.0.1",
			"port":     port,
			"protocol": "socks",
			"settings": map[string]any{
				"auth": "noauth",
				"udp":  false,
			},
		})

		outbounds = append(outbounds, n.Outbound)

		rules = append(rules, map[string]any{
			"type":        "field",
			"inboundTag":  []string{inboundTag},
			"outboundTag": n.Tag,
		})

		poolNodes = append(poolNodes, PoolNode{
			Tag:        n.Tag,
			Name:       n.Name,
			Protocol:   n.Protocol,
			Address:    n.Address,
			RemotePort: n.Port,
			SocksAddr:  fmt.Sprintf("127.0.0.1:%d", port),
			SocksPort:  port,
			InboundTag: inboundTag,
		})
	}

	// Trailing fallback outbounds for clean Xray routing hygiene.
	outbounds = append(outbounds,
		map[string]any{"tag": "direct", "protocol": "freedom"},
		map[string]any{"tag": "block", "protocol": "blackhole"},
	)

	doc := map[string]any{
		"log": map[string]any{
			"loglevel": "warning",
		},
		"inbounds":  inbounds,
		"outbounds": outbounds,
		"routing": map[string]any{
			"domainStrategy": "AsIs",
			"rules":          rules,
		},
	}

	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal xray config: %w", err)
	}

	return &GeneratedConfig{
		JSON:     raw,
		Nodes:    poolNodes,
		BasePort: basePort,
	}, nil
}

// WriteConfigFile atomically writes the generated Xray JSON file to disk.
func WriteConfigFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create xray config dir %q: %w", dir, err)
	}

	tmp, err := os.CreateTemp(dir, ".xray-config-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp xray config: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp xray config: %w", err)
	}
	if err := tmp.Chmod(0o640); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp xray config: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp xray config: %w", err)
	}

	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("rename temp xray config to %q: %w", path, err)
	}
	cleanup = false
	return nil
}
