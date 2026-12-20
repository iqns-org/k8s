package peer

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// fakeWgShow returns canned peers for tests.
func fakeWgShow(iface string) (map[string]wgPeer, error) {
	if iface != "wg0" {
		return nil, nil
	}
	_, macNet, _ := net.ParseCIDR("10.88.0.1/32")
	_, dropletNet, _ := net.ParseCIDR("10.88.0.2/32")
	_, badNet, _ := net.ParseCIDR("10.88.0.99/32")
	return map[string]wgPeer{
		"Ad9/ES/kKsSt1b2oC7k4UTE5H8IvZ53GZDKDlO1yZz8=": {
			PublicKey:  "Ad9/ES/kKsSt1b2oC7k4UTE5H8IvZ53GZDKDlO1yZz8=",
			AllowedIPs: []net.IPNet{*macNet},
		},
		"FPlOITvf+6zq/fcYuiKbgqecNbFg3gzNUAWzXdGx+k4=": {
			PublicKey:  "FPlOITvf+6zq/fcYuiKbgqecNbFg3gzNUAWzXdGx+k4=",
			AllowedIPs: []net.IPNet{*dropletNet},
		},
		"untrustedpeer000000000000000000000000000000000=": {
			PublicKey:  "untrustedpeer000000000000000000000000000000000=",
			AllowedIPs: []net.IPNet{*badNet},
		},
	}, nil
}

func reqFrom(ip string) *http.Request {
	req := httptest.NewRequest(http.MethodGet, "http://example.com/", nil)
	req.RemoteAddr = ip + ":54321"
	return req
}

func TestCIDRVerifierTrusted(t *testing.T) {
	_, cidr, _ := net.ParseCIDR("203.0.113.0/24")
	v := &CIDRVerifier{CIDRs: []*net.IPNet{cidr}}
	trusted, peer, err := v.Verify(reqFrom("203.0.113.42"))
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if !trusted {
		t.Error("expected trusted")
	}
	if peer == "" {
		t.Error("expected peer name")
	}
}

func TestCIDRVerifierUntrusted(t *testing.T) {
	_, cidr, _ := net.ParseCIDR("203.0.113.0/24")
	v := &CIDRVerifier{CIDRs: []*net.IPNet{cidr}}
	trusted, _, err := v.Verify(reqFrom("192.0.2.55"))
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if trusted {
		t.Error("expected untrusted")
	}
}

func TestWireGuardVerifierTrustedPeer(t *testing.T) {
	setWgShowForTest(fakeWgShow)
	defer setWgShowForTest(runWgShow)

	v, err := NewWireGuardVerifier([]TrustedPeer{
		{Name: "mac00", PublicKey: "Ad9/ES/kKsSt1b2oC7k4UTE5H8IvZ53GZDKDlO1yZz8="},
	})
	if err != nil {
		t.Fatalf("NewWireGuardVerifier: %v", err)
	}

	trusted, peerName, err := v.Verify(reqFrom("10.88.0.1"))
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if !trusted {
		t.Error("expected trusted peer")
	}
	if peerName != "mac00" {
		t.Errorf("peerName = %q, want mac00", peerName)
	}
}

func TestWireGuardVerifierKnownButUntrusted(t *testing.T) {
	setWgShowForTest(fakeWgShow)
	defer setWgShowForTest(runWgShow)

	v, err := NewWireGuardVerifier([]TrustedPeer{
		{Name: "mac00", PublicKey: "Ad9/ES/kKsSt1b2oC7k4UTE5H8IvZ53GZDKDlO1yZz8="},
	})
	if err != nil {
		t.Fatalf("NewWireGuardVerifier: %v", err)
	}

	trusted, peerName, err := v.Verify(reqFrom("10.88.0.2"))
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if trusted {
		t.Error("expected untrusted known peer")
	}
	if peerName == "" {
		t.Error("expected peer name even when untrusted")
	}
	if !strings.HasPrefix(peerName, "FPlOIT") {
		t.Errorf("peerName = %q, want FPlOIT... prefix", peerName)
	}
}

func TestWireGuardVerifierUnknownSourceIP(t *testing.T) {
	setWgShowForTest(fakeWgShow)
	defer setWgShowForTest(runWgShow)

	v, err := NewWireGuardVerifier([]TrustedPeer{
		{Name: "mac00", PublicKey: "Ad9/ES/kKsSt1b2oC7k4UTE5H8IvZ53GZDKDlO1yZz8="},
	})
	if err != nil {
		t.Fatalf("NewWireGuardVerifier: %v", err)
	}

	trusted, _, err := v.Verify(reqFrom("192.0.2.55"))
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if trusted {
		t.Error("expected untrusted for unknown source IP")
	}
}

func TestWireGuardVerifierWgShowError(t *testing.T) {
	setWgShowForTest(func(iface string) (map[string]wgPeer, error) {
		return nil, nil // nil peers, no error → unknown source
	})
	defer setWgShowForTest(runWgShow)

	v, err := NewWireGuardVerifier([]TrustedPeer{
		{Name: "mac00", PublicKey: "Ad9/ES/kKsSt1b2oC7k4UTE5H8IvZ53GZDKDlO1yZz8="},
	})
	if err != nil {
		t.Fatalf("NewWireGuardVerifier: %v", err)
	}

	// With nil peers map (not an error), no peer matches → untrusted.
	trusted, _, err := v.Verify(reqFrom("10.88.0.1"))
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if trusted {
		t.Error("expected untrusted when wg returns no peers")
	}
}

func TestWireGuardVerifierEmptyTrustedSet(t *testing.T) {
	setWgShowForTest(fakeWgShow)
	defer setWgShowForTest(runWgShow)

	v, err := NewWireGuardVerifier(nil)
	if err != nil {
		t.Fatalf("NewWireGuardVerifier: %v", err)
	}

	trusted, _, err := v.Verify(reqFrom("10.88.0.1"))
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if trusted {
		t.Error("expected untrusted with empty trusted set")
	}
}

func TestBuildUnknownMode(t *testing.T) {
	_, err := Build("bogus", nil, nil)
	if err == nil {
		t.Error("expected error for unknown mode")
	}
}
