package frontdoor

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeLaneVerifier stands in for the WG identity chain so authz decisions can
// be tested without a live wg0 / wg binary on the test host.
type fakeLaneVerifier struct {
	trusted bool
	name    string
}

func (f fakeLaneVerifier) Verify(*http.Request) (bool, string, error) {
	return f.trusted, f.name, nil
}

func writeLanesFile(t *testing.T, v any) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "lanes.json")
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal lanes: %v", err)
	}
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatalf("write lanes: %v", err)
	}
	return p
}

func laneTestServer(t *testing.T, entries []LaneEntry, redirect, peerName string, trusted bool) *Server {
	t.Helper()
	cfg := Config{
		Domain:           "trainways.quadra.cafe",
		RedirectURL:      redirect,
		LanesPath:        writeLanesFile(t, map[string]any{"version": 1, "peers": entries}),
		PeerVerification: "cidr",
		TrustedCIDRs:     []*net.IPNet{{IP: net.ParseIP("10.88.0.0"), Mask: net.CIDRMask(24, 32)}},
	}
	s, err := NewServer(cfg, nil)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	s.peerVerifier = fakeLaneVerifier{trusted: trusted, name: peerName}
	return s
}

const (
	laneKeyJace   = "aEZr2NoFOhfc3+PQ6tFWCh2cB9x4yYpA2GhAAOIOGUM="
	laneTenantOwn = "trainways"
)

func TestLaneAllowRedirectsToInMeshURL(t *testing.T) {
	s := laneTestServer(t,
		[]LaneEntry{{Name: "trainways/jace", PublicKey: laneKeyJace, Namespaces: []string{laneTenantOwn}}},
		"https://quadra.lan", "trainways/jace", true)
	rec := get(t, s, "10.88.0.31:9999")
	if rec.Code != http.StatusFound {
		t.Fatalf("want 302, got %d", rec.Code)
	}
	if got := rec.Header().Get("Location"); got != "https://quadra.lan" {
		t.Fatalf("Location = %q", got)
	}
}

func TestLaneDenyWrongTenantLocked(t *testing.T) {
	s := laneTestServer(t,
		[]LaneEntry{{Name: "trainways/jace", PublicKey: laneKeyJace, Namespaces: []string{"kinkfish"}}},
		"https://quadra.lan", "trainways/jace", true)
	rec := get(t, s, "10.88.0.31:9999")
	if rec.Code != http.StatusOK {
		t.Fatalf("want 200 locked, got %d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, lockedMarker) {
		t.Fatalf("wrong-lane request did not render the locked page")
	}
}

func TestLaneWildcardAdminAllowed(t *testing.T) {
	s := laneTestServer(t,
		[]LaneEntry{{Name: "control-plane", PublicKey: "K9kDrv2+DA5/NwwYOAFq1wv3UR1WRnQPyiMF2+1qsUc=",
			Namespaces: []string{"*"}, Internal: true}},
		"https://quadra.lan", "control-plane", true)
	rec := get(t, s, "10.88.0.1:9999")
	if rec.Code != http.StatusFound {
		t.Fatalf("admin wildcard want 302, got %d", rec.Code)
	}
}

func TestLaneUndeclaredPeerDenied(t *testing.T) {
	s := laneTestServer(t,
		[]LaneEntry{{Name: "trainways/jace", PublicKey: laneKeyJace, Namespaces: []string{laneTenantOwn}}},
		"https://quadra.lan", "someone/undeclared", true)
	rec := get(t, s, "10.88.0.99:9999")
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), unlockedMarker) {
		t.Fatalf("undeclared trusted peer must see locked page")
	}
}

func TestLoadLanesAcceptsBareArray(t *testing.T) {
	p := writeLanesFile(t, []LaneEntry{{Name: "a/b", PublicKey: laneKeyJace, Namespaces: []string{"a"}}})
	entries, found, err := loadLanes(p)
	if err != nil || !found || len(entries) != 1 {
		t.Fatalf("bare array: found=%v err=%v n=%d", found, err, len(entries))
	}
}

func TestLoadLanesMissingIsLegacyNotFatal(t *testing.T) {
	entries, found, err := loadLanes(filepath.Join(t.TempDir(), "nope.json"))
	if err != nil || found || entries != nil {
		t.Fatalf("missing lanes must be legacy fallback: found=%v err=%v", found, err)
	}
	cfg := Config{Domain: "trainways.quadra.cafe", RedirectURL: "https://quadra.lan",
		LanesPath:        filepath.Join(t.TempDir(), "nope.json"),
		PeerVerification: "cidr",
		TrustedCIDRs:     []*net.IPNet{{IP: net.ParseIP("10.88.0.0"), Mask: net.CIDRMask(24, 32)}}}
	s, err := NewServer(cfg, nil)
	if err != nil {
		t.Fatalf("NewServer with absent lanes: %v", err)
	}
	if s.lanesActive {
		t.Fatalf("absent lane map must not activate identity-chain authz")
	}
}

func TestLoadLanesMalformedRejected(t *testing.T) {
	p := writeLanesFile(t, map[string]any{"version": 1, "peers": []LaneEntry{{Name: "x/y"}}})
	_, _, err := loadLanes(p)
	if err == nil {
		t.Fatalf("entry missing publicKey/namespaces must fail loudly")
	}
}

// TestProxyModeServesInternalTerminus: with ProxyUpstream armed, an allowed
// request is reverse-proxied (browser stays on the public LE origin) even
// when RedirectURL is also set — proxy supersedes redirect.
func TestProxyModeServesInternalTerminus(t *testing.T) {
	var gotHost, gotXFH string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHost = r.Host
		gotXFH = r.Header.Get("X-Forwarded-Host")
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("internal-body"))
	}))
	defer upstream.Close()

	cfg := Config{
		Domain:           "trainways.quadra.cafe",
		RedirectURL:      "https://quadra.lan", // must be superseded by the proxy
		LanesPath:        writeLanesFile(t, map[string]any{"version": 1, "peers": []LaneEntry{{Name: "trainways/jace", PublicKey: laneKeyJace, Namespaces: []string{laneTenantOwn}}}}),
		PeerVerification: "cidr",
		TrustedCIDRs:     []*net.IPNet{{IP: net.ParseIP("10.88.0.0"), Mask: net.CIDRMask(24, 32)}},
		ProxyUpstream:    upstream.URL,
		ProxyHost:        "trainways.quadra.lan",
	}
	s, err := NewServer(cfg, nil)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	s.peerVerifier = fakeLaneVerifier{trusted: true, name: "trainways/jace"}

	rec := get(t, s, "10.88.0.31:9999")
	if rec.Code != http.StatusOK {
		t.Fatalf("want 200 proxied, got %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "internal-body") {
		t.Fatalf("upstream body not carried through: %q", rec.Body.String())
	}
	if gotHost != "trainways.quadra.lan" {
		t.Fatalf("upstream Host = %q, want internal vhost name", gotHost)
	}
	if gotXFH != "example.com" {
		t.Fatalf("X-Forwarded-Host = %q, want public origin", gotXFH)
	}
}

func TestProxyUpstreamMustBeHTTP(t *testing.T) {
	cfg := Config{Domain: "trainways.quadra.cafe", ProxyUpstream: "https://10.88.0.1"}
	if _, err := NewServer(cfg, nil); err == nil {
		t.Fatal("non-http upstream must be rejected (tunnel posture is explicit)")
	}
}

// TestProxyModeCarriesSPAPath: an allowed public *.cafe request for /ui/
// is proxied on the same path to the internal *.lan terminus, so both
// horizons converge on the UX SPA (Host stays the internal vhost, the
// public origin rides X-Forwarded-Host).
func TestProxyModeCarriesSPAPath(t *testing.T) {
	var gotPath, gotHost, gotXFH string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotHost, gotXFH = r.URL.Path, r.Host, r.Header.Get("X-Forwarded-Host")
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("ux-spa-shell"))
	}))
	defer upstream.Close()

	cfg := Config{
		Domain:           "trainways.quadra.cafe",
		LanesPath:        writeLanesFile(t, map[string]any{"version": 1, "peers": []LaneEntry{{Name: "trainways/jace", PublicKey: laneKeyJace, Namespaces: []string{laneTenantOwn}}}}),
		PeerVerification: "cidr",
		TrustedCIDRs:     []*net.IPNet{{IP: net.ParseIP("10.88.0.0"), Mask: net.CIDRMask(24, 32)}},
		ProxyUpstream:    upstream.URL,
		ProxyHost:        "trainways.quadra.lan",
	}
	s, err := NewServer(cfg, nil)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	s.peerVerifier = fakeLaneVerifier{trusted: true, name: "trainways/jace"}

	req := httptest.NewRequest(http.MethodGet, "/ui/", nil)
	req.Host = "trainways.quadra.cafe"
	req.RemoteAddr = "10.88.0.31:9999"
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("want 200 proxied /ui/, got %d", rec.Code)
	}
	if gotPath != "/ui/" {
		t.Fatalf("upstream path = %q, want /ui/", gotPath)
	}
	if gotHost != "trainways.quadra.lan" {
		t.Fatalf("upstream Host = %q, want internal vhost", gotHost)
	}
	if gotXFH != "trainways.quadra.cafe" {
		t.Fatalf("X-Forwarded-Host = %q, want public origin", gotXFH)
	}
	if !strings.Contains(rec.Body.String(), "ux-spa-shell") {
		t.Fatalf("SPA body not carried through: %q", rec.Body.String())
	}
}
