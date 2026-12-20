package frontdoor

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func testStore(t *testing.T) *Store {
	t.Helper()
	return NewStore(nil, nil)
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
	for _, want := range []string{"Quadra Mesh", "Locked"} {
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

func contains(haystack, needle string) bool {
	return strings.Contains(haystack, needle)
}
