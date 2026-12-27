package frontdoor

import (
	"bytes"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

func testServer(t *testing.T, mutate func(*Config)) *Server {
	t.Helper()
	cfg := Config{
		Domain:      "acme.quadra.iq",
		BrandName:   "Acme",
		Caption:     "Control plane for the mesh",
		AccentColor: "#0f766e",
	}
	if mutate != nil {
		mutate(&cfg)
	}
	s, err := NewServer(cfg, nil)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	return s
}

// Page-state markers. Contract since 575cf56 ("only use label/caption - no
// hardcoded locked text"): the pages carry NO "Locked"/"Unlocked" wording —
// they distinguish state by the card border color: accent = locked (outside
// mesh), highlight = unlocked (in-mesh). Tests anchor on those markers; the
// behavioral properties (branding, no cross-tenant leakage, redirect only
// for trusted clients) are asserted unchanged.
const (
	lockedMarker   = "border-top: 4px solid var(--accent)"
	unlockedMarker = "border-top: 4px solid var(--highlight)"
)

func get(t *testing.T, s *Server, remoteAddr string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = remoteAddr
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	return rec
}

func TestLockedPageShowsBranding(t *testing.T) {
	rec := get(t, testServer(t, nil), "203.0.113.10:54321")

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{"Acme", "Control plane for the mesh", lockedMarker, `href="/ui/"`} {
		if !strings.Contains(body, want) {
			t.Errorf("locked page missing %q", want)
		}
	}
}

func TestBrandNameFallsBackToDomain(t *testing.T) {
	s := testServer(t, func(c *Config) { c.BrandName = "" })
	rec := get(t, s, "203.0.113.10:54321")

	if !strings.Contains(rec.Body.String(), "acme.quadra.iq") {
		t.Errorf("expected domain fallback in page, got:\n%s", rec.Body.String())
	}
}

func TestMeshClientRedirectsToInMeshURL(t *testing.T) {
	s := testServer(t, func(c *Config) {
		c.RedirectURL = "https://console.acme.internal"
		_, network, err := net.ParseCIDR("203.0.113.0/24")
		if err != nil {
			t.Fatal(err)
		}
		c.TrustedCIDRs = append(c.TrustedCIDRs, network)
	})

	rec := get(t, s, "203.0.113.42:54321")

	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want 302", rec.Code)
	}
	if got := rec.Header().Get("Location"); got != "https://console.acme.internal" {
		t.Errorf("Location = %q, want https://console.acme.internal", got)
	}
}

func TestMeshClientWithoutRedirectGetsUnlockedPage(t *testing.T) {
	s := testServer(t, func(c *Config) {
		_, network, err := net.ParseCIDR("198.51.100.0/24")
		if err != nil {
			t.Fatal(err)
		}
		c.TrustedCIDRs = append(c.TrustedCIDRs, network)
	})

	rec := get(t, s, "198.51.100.7:1234")

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{unlockedMarker, `href="/ui/"`, "Open the UX SPA"} {
		if !strings.Contains(body, want) {
			t.Errorf("unlocked page missing %q:\n%s", want, body)
		}
	}
}

func TestOutsideMeshSeesLockedEvenWithRedirectConfigured(t *testing.T) {
	s := testServer(t, func(c *Config) {
		c.RedirectURL = "https://console.acme.internal"
		_, network, err := net.ParseCIDR("203.0.113.0/24")
		if err != nil {
			t.Fatal(err)
		}
		c.TrustedCIDRs = append(c.TrustedCIDRs, network)
	})

	rec := get(t, s, "192.0.2.55:999")

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), lockedMarker) {
		t.Errorf("expected locked page for non-mesh client, got:\n%s", rec.Body.String())
	}
}

func TestInvalidColorRejected(t *testing.T) {
	_, err := NewServer(Config{Domain: "x.example", AccentColor: "not-a-color"}, nil)
	if err == nil {
		t.Fatal("expected error for invalid color, got nil")
	}
}

// --- heartbeat & speed test -------------------------------------------------

func doReq(t *testing.T, s *Server, method, target, remoteAddr string, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	req := httptest.NewRequest(method, target, rdr)
	req.RemoteAddr = remoteAddr
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	return rec
}

func TestHeartbeatEndpointJSON(t *testing.T) {
	s := testServer(t, func(c *Config) { c.Domain = "arrakis.quadra.cafe" })
	rec := doReq(t, s, http.MethodGet, "/heartbeat", "203.0.113.10:1234", nil)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	var payload map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decoding heartbeat JSON: %v", err)
	}
	if payload["status"] != "ok" || payload["domain"] != "arrakis.quadra.cafe" {
		t.Errorf("heartbeat payload = %v", payload)
	}
	if sv, _ := payload["version"].(string); sv == "" {
		t.Error("heartbeat missing version")
	}
}

func TestSpeedtestGatedForOutsiders(t *testing.T) {
	s := testServer(t, nil) // no trusted CIDRs, not public
	requests := []struct{ method, target string }{
		{http.MethodGet, "/speedtest"},
		{http.MethodGet, "/speedtest/ping"},
		{http.MethodGet, "/speedtest/download?bytes=1024"},
		{http.MethodPost, "/speedtest/upload"},
	}
	for _, rq := range requests {
		rec := doReq(t, s, rq.method, rq.target, "203.0.113.10:1234", []byte("x"))
		if rec.Code != http.StatusForbidden {
			t.Errorf("%s %s = %d, want 403", rq.method, rq.target, rec.Code)
		}
	}
}

func TestSpeedtestAllowedForMeshClients(t *testing.T) {
	s := testServer(t, func(c *Config) {
		network := &net.IPNet{IP: net.IPv4(203, 0, 113, 0), Mask: net.CIDRMask(24, 32)}
		c.TrustedCIDRs = append(c.TrustedCIDRs, network)
	})
	const inside = "203.0.113.5:5555"

	ping := doReq(t, s, http.MethodGet, "/speedtest/ping", inside, nil)
	if ping.Code != http.StatusOK {
		t.Fatalf("ping = %d, want 200", ping.Code)
	}
	var pj map[string]any
	_ = json.Unmarshal(ping.Body.Bytes(), &pj)
	if pj["pong"] != true {
		t.Errorf("ping payload = %v", pj)
	}

	dl := doReq(t, s, http.MethodGet, "/speedtest/download?bytes=2048", inside, nil)
	if dl.Code != http.StatusOK {
		t.Fatalf("download = %d, want 200", dl.Code)
	}
	if got := dl.Header().Get("Content-Length"); got != "2048" {
		t.Errorf("Content-Length = %q, want 2048", got)
	}
	if dl.Body.Len() != 2048 {
		t.Errorf("download body = %d bytes, want 2048", dl.Body.Len())
	}
	if ct := dl.Header().Get("Content-Type"); ct != "application/octet-stream" {
		t.Errorf("Content-Type = %q", ct)
	}

	up := doReq(t, s, http.MethodPost, "/speedtest/upload", inside, bytes.Repeat([]byte("x"), 5000))
	if up.Code != http.StatusOK {
		t.Fatalf("upload = %d, want 200", up.Code)
	}
	var uj map[string]any
	if err := json.Unmarshal(up.Body.Bytes(), &uj); err != nil {
		t.Fatalf("decoding upload JSON: %v", err)
	}
	if uj["bytes"].(float64) != 5000 {
		t.Errorf("upload bytes = %v, want 5000", uj["bytes"])
	}
	if mbps, _ := uj["mbit_per_sec"].(float64); mbps <= 0 {
		t.Errorf("mbit_per_sec = %v, want > 0", uj["mbit_per_sec"])
	}
}

func TestSpeedtestPublicFlagOpensGate(t *testing.T) {
	s := testServer(t, func(c *Config) { c.SpeedtestPublic = true })
	rec := doReq(t, s, http.MethodGet, "/speedtest/ping", "203.0.113.10:1234", nil)
	if rec.Code != http.StatusOK {
		t.Errorf("public ping = %d, want 200", rec.Code)
	}
}

func TestSpeedtestUploadCapEnforced(t *testing.T) {
	s := testServer(t, func(c *Config) {
		c.SpeedtestPublic = true
		c.SpeedtestMaxUploadBytes = 1024
	})
	rec := doReq(t, s, http.MethodPost, "/speedtest/upload", "203.0.113.10:1234",
		bytes.Repeat([]byte("x"), 2048))
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("over-cap upload = %d, want 413", rec.Code)
	}
}

func TestSpeedtestPageRenders(t *testing.T) {
	s := testServer(t, func(c *Config) { c.SpeedtestPublic = true })
	rec := doReq(t, s, http.MethodGet, "/speedtest", "203.0.113.10:1234", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{"Acme", "speed test", "fetch('/speedtest/ping'"} {
		if !strings.Contains(body, want) {
			t.Errorf("speedtest page missing %q", want)
		}
	}
}

func TestResolveDownloadBytes(t *testing.T) {
	tests := []struct {
		raw  string
		want int64
	}{
		{"", speedtestDefaultDownloadBytes},
		{"123", 123},
		{"0", speedtestDefaultDownloadBytes},
		{"-5", speedtestDefaultDownloadBytes},
		{"abc", speedtestDefaultDownloadBytes},
		{strconv.FormatInt(speedtestMaxDownloadBytes+1, 10), speedtestMaxDownloadBytes},
	}
	for _, tt := range tests {
		if got := resolveDownloadBytes(tt.raw); got != tt.want {
			t.Errorf("resolveDownloadBytes(%q) = %d, want %d", tt.raw, got, tt.want)
		}
	}
}
