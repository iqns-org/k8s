package frontdoor

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func testServer(t *testing.T, mutate func(*Config)) *Server {
	t.Helper()
	cfg := Config{
		Domain:    "acme.quadra.iq",
		BrandName: "Acme",
		Caption:   "Control plane for the mesh",
		Color:     "#0f766e",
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
	for _, want := range []string{"Acme", "Control plane for the mesh", "Locked"} {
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
	if !strings.Contains(rec.Body.String(), "Unlocked") {
		t.Errorf("expected unlocked page, got:\n%s", rec.Body.String())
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
	if !strings.Contains(rec.Body.String(), "Locked") {
		t.Errorf("expected locked page for non-mesh client, got:\n%s", rec.Body.String())
	}
}

func TestInvalidColorRejected(t *testing.T) {
	_, err := NewServer(Config{Domain: "x.example", Color: "not-a-color"}, nil)
	if err == nil {
		t.Fatal("expected error for invalid color, got nil")
	}
}
