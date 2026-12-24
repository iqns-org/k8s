package frontdoor

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func testStore(t *testing.T) *Store {
	t.Helper()
	return NewStore(StoreOptions{})
}

func seedStore(t *testing.T, s *Store, key, domain, brand string) {
	t.Helper()
	if err := s.Apply(key, domain, Config{Domain: domain, BrandName: brand}); err != nil {
		t.Fatalf("Apply(%s): %v", key, err)
	}
}

func TestStoreRoutesByExactHost(t *testing.T) {
	s := testStore(t)
	seedStore(t, s, "quadra/mesh-gateway", "arrakis.quadra.cafe", "Quadra Mesh")
	seedStore(t, s, "acme/main", "acme.quadra.iq", "Acme")

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "http://arrakis.quadra.cafe:8080/", nil)
	s.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{"Quadra Mesh", lockedMarker} {
		if !contains(body, want) {
			t.Errorf("response missing %q", want)
		}
	}
	if contains(body, "Acme") {
		t.Error("cross-tenant leakage: Acme content served for arrakis host")
	}
}

func TestStoreUnknownHostIs404(t *testing.T) {
	s := testStore(t)
	seedStore(t, s, "quadra/mesh-gateway", "arrakis.quadra.cafe", "Quadra Mesh")

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "http://nowhere.example/", nil)
	s.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404", rec.Code)
	}
}

func TestStoreWildcardFallback(t *testing.T) {
	s := testStore(t)
	seedStore(t, s, "acme/wild", "*.acme.quadra.iq", "Acme Wild")

	cases := map[string]bool{
		"foo.acme.quadra.iq":      true,
		"deep.foo.acme.quadra.iq": true,
		"acme.quadra.iq":          false, // bare apex of the wildcard base is not matched by *.base
		"acme.quadra.iq.evil.net": false,
	}
	for host, wantOK := range cases {
		_, ok := s.Get(host)
		if ok != wantOK {
			t.Errorf("Get(%q) ok = %v, want %v", host, ok, wantOK)
		}
	}
}

func TestStoreReplaceAndRemove(t *testing.T) {
	s := testStore(t)
	seedStore(t, s, "quadra/old", "old.quadra.cafe", "Old")
	seedStore(t, s, "quadra/new", "new.quadra.cafe", "New")

	// Owner moves domains: old index entry must disappear.
	if err := s.Apply("quadra/mover", "before.quadra.cafe", Config{Domain: "before.quadra.cafe", BrandName: "Before"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Apply("quadra/mover", "after.quadra.cafe", Config{Domain: "after.quadra.cafe", BrandName: "After"}); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.Get("before.quadra.cafe"); ok {
		t.Error("stale domain still routed after owner moved")
	}
	if _, ok := s.Get("after.quadra.cafe"); !ok {
		t.Error("new domain not routed after owner move")
	}

	s.Remove("quadra/old")
	if _, ok := s.Get("old.quadra.cafe"); ok {
		t.Error("removed frontdoor still routed")
	}
	if _, ok := s.Get("new.quadra.cafe"); !ok {
		t.Error("unrelated frontdoor lost")
	}

	// Removing an unknown key is a no-op.
	s.Remove("quadra/never-existed")
}

func TestStoreHealthzAlwaysAvailable(t *testing.T) {
	s := testStore(t)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "http://anything/healthz", nil)
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("healthz status = %d, want 200", rec.Code)
	}
}

func TestStoreOwnerByDomain(t *testing.T) {
	s := testStore(t)
	seedStore(t, s, "quadra/mesh-gateway", "arrakis.quadra.cafe", "Quadra Mesh")
	seedStore(t, s, "edge/portal", "portal.quadra.cafe", "Portal")

	// Case- and port-insensitive lookup.
	key, ok := s.OwnerByDomain("ARRAKIS.quadra.cafe:8443")
	if !ok || key != "quadra/mesh-gateway" {
		t.Errorf("OwnerByDomain = (%q, %v), want (quadra/mesh-gateway, true)", key, ok)
	}
	if _, ok := s.OwnerByDomain("nowhere.example"); ok {
		t.Error("unexpected match for unknown domain")
	}

	s.Remove("quadra/mesh-gateway")
	if _, ok := s.OwnerByDomain("arrakis.quadra.cafe"); ok {
		t.Error("owner mapping survived removal")
	}
	if _, ok := s.OwnerByDomain("portal.quadra.cafe"); !ok {
		t.Error("unrelated owner lost")
	}
}

func TestStoreDelegatesOperationalRoutes(t *testing.T) {
	s := testStore(t)
	seedStore(t, s, "quadra/mesh-gateway", "arrakis.quadra.cafe", "Quadra Mesh")

	// /heartbeat must reach the matched server's route table in store mode.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "http://arrakis.quadra.cafe/heartbeat", nil)
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("heartbeat via store = %d, want 200", rec.Code)
	}

	// Unknown host still 404s even on operational paths.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "http://nowhere.example/heartbeat", nil)
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Errorf("unknown-host heartbeat = %d, want 404", rec.Code)
	}
}

func TestStoreInjectsPolicyIntoServers(t *testing.T) {
	// Regression: NewStore once dropped everything but Logger, so policy
	// knobs (membership CIDRs, speed-test gating) never reached servers.
	trustedNetwork := &net.IPNet{IP: net.IPv4(192, 0, 2, 0), Mask: net.CIDRMask(24, 32)}
	s := NewStore(StoreOptions{
		TrustedCIDRs:    []*net.IPNet{trustedNetwork},
		SpeedtestPublic: false,
		Logger:          nil,
	})
	seedStore(t, s, "quadra/mesh-gateway", "arrakis.quadra.cafe", "Quadra Mesh")

	srv, ok := s.Get("arrakis.quadra.cafe")
	if !ok {
		t.Fatal("domain not routed")
	}
	if len(srv.cfg.TrustedCIDRs) != 1 {
		t.Errorf("server TrustedCIDRs = %v, want the store's policy injected", srv.cfg.TrustedCIDRs)
	}

	// A client inside the trusted CIDR reaches the speed-test gate.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "http://arrakis.quadra.cafe/speedtest/ping", nil)
	req.RemoteAddr = "192.0.2.55:40000"
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("trusted-client ping via store = %d, want 200", rec.Code)
	}

	// An outsider stays gated.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "http://arrakis.quadra.cafe/speedtest/ping", nil)
	req.RemoteAddr = "203.0.113.9:40000"
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Errorf("outsider ping via store = %d, want 403", rec.Code)
	}
}

func contains(haystack, needle string) bool {
	return strings.Contains(haystack, needle)
}
