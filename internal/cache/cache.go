package cache

import (
	"container/list"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/sub-ha/sub-ha/internal/config"
)

const (
	// MaxEntryBodyBytes caps individual cached subscription payloads in memory.
	MaxEntryBodyBytes = 8 * 1024 * 1024
)

// Entry holds a cached 200 OK subscription response in memory.
type Entry struct {
	Key        string
	StatusCode int
	Headers    http.Header
	Body       []byte
	StoredAt   time.Time
}

// Stats summarizes emergency cache usage for /status telemetry.
type Stats struct {
	Enabled    bool  `json:"enabled"`
	Entries    int   `json:"entries"`
	MaxEntries int   `json:"max_entries"`
	Hits       int64 `json:"hits"`
	Stores     int64 `json:"stores"`
	Evictions  int64 `json:"evictions"`
}

// Cache is a thread-safe, in-memory, LRU-bounded stale-if-error cache
// restricted strictly to subscription GET responses.
type Cache struct {
	cfg     config.EmergencyCacheConfig
	headers map[string]struct{}
	now     func() time.Time

	mu        sync.Mutex
	ll        *list.List
	items     map[string]*list.Element
	hits      int64
	stores    int64
	evictions int64
}

// New creates a new in-memory emergency subscription cache.
func New(cfg config.EmergencyCacheConfig) *Cache {
	hdrs := make(map[string]struct{}, len(cfg.SubscriptionHeaders))
	for _, h := range cfg.SubscriptionHeaders {
		h = strings.ToLower(strings.TrimSpace(h))
		if h != "" {
			hdrs[h] = struct{}{}
		}
	}
	return &Cache{
		cfg:     cfg,
		headers: hdrs,
		now:     time.Now,
		ll:      list.New(),
		items:   make(map[string]*list.Element),
	}
}

// WithClock overrides the clock function for deterministic expiration tests.
func (c *Cache) WithClock(fn func() time.Time) *Cache {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = fn
	return c
}

// Enabled reports whether Tier 3 emergency caching is active.
func (c *Cache) Enabled() bool {
	return c != nil && c.cfg.Enabled
}

// MatchesPrefix reports whether path matches any configured subscription path prefix.
func (c *Cache) MatchesPrefix(path string) bool {
	if !c.Enabled() {
		return false
	}
	for _, p := range c.cfg.PathPrefixes {
		if strings.HasPrefix(path, p) {
			return true
		}
	}
	return false
}

// HasSubscriptionHeader reports whether respHeaders contains any configured subscription header.
func (c *Cache) HasSubscriptionHeader(respHeaders http.Header) bool {
	if !c.Enabled() || !c.cfg.ShouldDetectSubscriptionHeaders() || respHeaders == nil {
		return false
	}
	for k := range respHeaders {
		if _, ok := c.headers[strings.ToLower(k)]; ok {
			return true
		}
	}
	return false
}

// IsEligible reports whether a request/response pair may be stored in the Tier 3 cache.
// Strictly limits caching to GET requests that match a configured subscription prefix
// OR return a recognized subscription response header.
func (c *Cache) IsEligible(req *http.Request, statusCode int, respHeaders http.Header) bool {
	if !c.Enabled() || req == nil || req.Method != http.MethodGet || statusCode != http.StatusOK {
		return false
	}
	return c.MatchesPrefix(req.URL.Path) || c.HasSubscriptionHeader(respHeaders)
}

// BuildKey generates a cache key from path, canonicalized query parameters, and
// (when vary_user_agent is enabled) the normalized client User-Agent family.
func (c *Cache) BuildKey(req *http.Request) string {
	var b strings.Builder
	b.WriteString(req.URL.Path)
	if q := req.URL.Query().Encode(); q != "" {
		b.WriteByte('?')
		b.WriteString(q)
	}
	if c.cfg.ShouldVaryUserAgent() {
		b.WriteString("|ua=")
		b.WriteString(NormalizeUserAgent(req.Header.Get("User-Agent")))
	}
	return b.String()
}

// Store saves a 200 OK subscription response in memory if it is eligible and within size limits.
func (c *Cache) Store(req *http.Request, statusCode int, respHeaders http.Header, body []byte) bool {
	if !c.IsEligible(req, statusCode, respHeaders) {
		return false
	}
	if len(body) == 0 || len(body) > MaxEntryBodyBytes {
		return false
	}

	key := c.BuildKey(req)
	bodyCopy := make([]byte, len(body))
	copy(bodyCopy, body)

	entry := &Entry{
		Key:        key,
		StatusCode: statusCode,
		Headers:    respHeaders.Clone(),
		Body:       bodyCopy,
		StoredAt:   c.now(),
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if elem, exists := c.items[key]; exists {
		elem.Value = entry
		c.ll.MoveToFront(elem)
		c.stores++
		return true
	}

	elem := c.ll.PushFront(entry)
	c.items[key] = elem
	c.stores++

	maxEntries := c.cfg.MaxEntries
	if maxEntries < 1 {
		maxEntries = 10000
	}
	for c.ll.Len() > maxEntries {
		oldest := c.ll.Back()
		if oldest == nil {
			break
		}
		c.ll.Remove(oldest)
		delete(c.items, oldest.Value.(*Entry).Key)
		c.evictions++
	}
	return true
}

// Get retrieves a non-expired cached subscription entry for req during a 100% upstream blackout.
// Only GET requests can ever hit the cache.
func (c *Cache) Get(req *http.Request) (*Entry, bool) {
	if !c.Enabled() || req == nil || req.Method != http.MethodGet {
		return nil, false
	}

	key := c.BuildKey(req)
	now := c.now()

	c.mu.Lock()
	defer c.mu.Unlock()

	elem, ok := c.items[key]
	if !ok {
		return nil, false
	}
	entry := elem.Value.(*Entry)
	if c.cfg.MaxAge.Duration > 0 && now.Sub(entry.StoredAt) > c.cfg.MaxAge.Duration {
		c.ll.Remove(elem)
		delete(c.items, key)
		return nil, false
	}

	c.ll.MoveToFront(elem)
	c.hits++

	// Return a safe shallow copy with cloned headers so callers cannot mutate cache state.
	return &Entry{
		Key:        entry.Key,
		StatusCode: entry.StatusCode,
		Headers:    entry.Headers.Clone(),
		Body:       entry.Body,
		StoredAt:   entry.StoredAt,
	}, true
}

// Stats returns a snapshot of cache counters.
func (c *Cache) Stats() Stats {
	if c == nil {
		return Stats{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return Stats{
		Enabled:    c.cfg.Enabled,
		Entries:    c.ll.Len(),
		MaxEntries: c.cfg.MaxEntries,
		Hits:       c.hits,
		Stores:     c.stores,
		Evictions:  c.evictions,
	}
}

var knownClientFamilies = []struct {
	needle string
	family string
}{
	{"clash-verge", "clash"},
	{"clash.meta", "clash"},
	{"mihomo", "clash"},
	{"clash", "clash"},
	{"sing-box", "sing-box"},
	{"singbox", "sing-box"},
	{"sfa/", "sing-box"},
	{"sfi/", "sing-box"},
	{"hiddify", "hiddify"},
	{"v2rayng", "v2rayng"},
	{"v2rayn", "v2rayn"},
	{"shadowrocket", "shadowrocket"},
	{"streisand", "streisand"},
	{"v2box", "v2box"},
	{"nekobox", "nekobox"},
	{"nekoray", "nekoray"},
	{"karing", "karing"},
	{"loon", "loon"},
	{"quantumult", "quantumult"},
	{"surge", "surge"},
	{"stash", "stash"},
	{"foxray", "foxray"},
	{"fair", "fair"},
	{"happ", "happ"},
}

// NormalizeUserAgent maps common V2Ray/proxy client User-Agent strings to a
// canonical client family so format-specific subscriptions are cached separately
// without unbounded key cardinality across minor app versions.
func NormalizeUserAgent(ua string) string {
	lower := strings.ToLower(strings.TrimSpace(ua))
	if lower == "" {
		return "default"
	}
	for _, k := range knownClientFamilies {
		if strings.Contains(lower, k.needle) {
			return k.family
		}
	}
	// Fallback to the primary product token before '/' or whitespace.
	token := lower
	if idx := strings.IndexAny(token, "/ \t"); idx > 0 {
		token = token[:idx]
	}
	if len(token) > 32 {
		token = token[:32]
	}
	if token == "" {
		return "default"
	}
	return token
}
