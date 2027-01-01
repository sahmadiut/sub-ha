package cache

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/sub-ha/sub-ha/internal/config"
)

func TestSubscriptionOnlyEligibilityAndUAKeying(t *testing.T) {
	cfg := config.DefaultConfig().EmergencyCache
	c := New(cfg)

	// 1. Prefix-matched subscription GET for V2RayNG vs Clash stored separately
	reqV2 := httptest.NewRequest(http.MethodGet, "https://sub.example.com/sub/token123?b=2&a=1", nil)
	reqV2.Header.Set("User-Agent", "v2rayNG/1.8.23")
	if !c.Store(reqV2, http.StatusOK, http.Header{"Content-Type": {"text/plain"}}, []byte("vless-payload")) {
		t.Fatal("expected /sub/ GET to be stored")
	}

	reqClash := httptest.NewRequest(http.MethodGet, "https://sub.example.com/sub/token123?a=1&b=2", nil)
	reqClash.Header.Set("User-Agent", "Clash.Meta/1.18.0")
	if !c.Store(reqClash, http.StatusOK, http.Header{"Content-Type": {"text/yaml"}}, []byte("proxies:\n  - name: clash")) {
		t.Fatal("expected Clash /sub/ GET to be stored")
	}

	// Lookup with different v2rayNG version and reordered query params hits v2rayng entry
	reqV2Lookup := httptest.NewRequest(http.MethodGet, "https://sub.example.com/sub/token123?a=1&b=2", nil)
	reqV2Lookup.Header.Set("User-Agent", "v2rayNG/1.9.1")
	gotV2, ok := c.Get(reqV2Lookup)
	if !ok || string(gotV2.Body) != "vless-payload" {
		t.Fatalf("expected v2rayng payload, got ok=%t body=%q", ok, string(gotV2.Body))
	}

	gotClash, ok := c.Get(reqClash)
	if !ok || string(gotClash.Body) != "proxies:\n  - name: clash" {
		t.Fatalf("expected clash payload, got ok=%t", ok)
	}

	// 2. Non-prefix path WITH subscription-userinfo header IS eligible
	reqHdr := httptest.NewRequest(http.MethodGet, "https://sub.example.com/u/abc", nil)
	subHdr := http.Header{"Subscription-Userinfo": {"upload=0; download=1024; total=1048576"}}
	if !c.Store(reqHdr, http.StatusOK, subHdr, []byte("header-detected-sub")) {
		t.Fatal("expected response with subscription-userinfo header to be cached")
	}
	if _, ok := c.Get(reqHdr); !ok {
		t.Fatal("expected header-detected subscription to be retrievable")
	}

	// 3. General API / script route WITHOUT subscription headers MUST NOT be cached
	reqAPI := httptest.NewRequest(http.MethodGet, "https://sub.example.com/api/v1/users", nil)
	if c.Store(reqAPI, http.StatusOK, http.Header{"Content-Type": {"application/json"}}, []byte(`{"ok":true}`)) {
		t.Fatal("general API route must never be cached")
	}

	// 4. POST requests MUST NOT be cached even under /sub/
	reqPost := httptest.NewRequest(http.MethodPost, "https://sub.example.com/sub/webhook", nil)
	if c.Store(reqPost, http.StatusOK, subHdr, []byte("ok")) {
		t.Fatal("POST request must never be cached")
	}
}

func TestLRUEvictionAndMaxAge(t *testing.T) {
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	cfg := config.DefaultConfig().EmergencyCache
	cfg.MaxEntries = 2
	cfg.MaxAge = config.Duration{Duration: 10 * time.Minute}

	c := New(cfg).WithClock(func() time.Time { return now })

	r1 := httptest.NewRequest(http.MethodGet, "https://sub.example.com/sub/1", nil)
	r2 := httptest.NewRequest(http.MethodGet, "https://sub.example.com/sub/2", nil)
	r3 := httptest.NewRequest(http.MethodGet, "https://sub.example.com/sub/3", nil)

	c.Store(r1, http.StatusOK, http.Header{}, []byte("1"))
	c.Store(r2, http.StatusOK, http.Header{}, []byte("2"))
	c.Store(r3, http.StatusOK, http.Header{}, []byte("3")) // evicts r1

	if _, ok := c.Get(r1); ok {
		t.Fatal("expected r1 to be evicted by LRU")
	}
	if _, ok := c.Get(r2); !ok {
		t.Fatal("expected r2 to remain cached")
	}

	// Expire entries past max_age
	now = now.Add(11 * time.Minute)
	if _, ok := c.Get(r2); ok {
		t.Fatal("expected r2 to expire after max_age")
	}
	if st := c.Stats(); st.Evictions != 1 {
		t.Errorf("expected 1 eviction, got %d", st.Evictions)
	}
}
