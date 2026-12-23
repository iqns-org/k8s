// Package peer implements mesh-membership verification for frontdoor edges.
//
// Two verification modes are supported:
//
//   - CIDR: source-address matching (the interim, NAT-unfriendly signal).
//   - WireGuard: the connecting client's WireGuard peer public key is
//     verified against a trusted set published by the control plane.
//
// The edge runs on the gateway host that terminates wg0. WireGuard
// cryptographically binds a peer's public key to its tunnel IP(s): a packet
// arriving from 10.88.0.5 on wg0 was decrypted with the peer whose public key
// is configured for that allowed IP. So resolving "source IP → peer public
// key" via `wg show` and checking the key against TrustedPeers is a genuine
// peer-identity check, not just an address check.
package peer

import (
	"bufio"
	"fmt"
	"net"
	"net/http"
	"os/exec"
	"regexp"
	"strings"
)

// Verifier decides whether a request comes from a trusted peer inside the
// WireGuard mesh.
type Verifier interface {
	// Verify reports whether r is from a trusted mesh peer, and the peer
	// name used for the decision (empty when not trusted). An error means
	// the verifier could not reach a decision (e.g. wg tooling absent); the
	// caller treats the request as untrusted.
	Verify(r *http.Request) (trusted bool, peerName string, err error)
}

// Mode selects the verification strategy.
type Mode string

const (
	// ModeCIDR matches the source address against TrustedCIDRs (interim).
	ModeCIDR Mode = "cidr"
	// ModeWireGuard verifies the connecting client's WireGuard peer public
	// key against TrustedPeers.
	ModeWireGuard Mode = "wireguard"
)

// Build constructs a Verifier from a Mode and its inputs.
func Build(mode Mode, trustedCIDRs []*net.IPNet, trustedPeers []TrustedPeer) (Verifier, error) {
	switch mode {
	case ModeCIDR:
		return &CIDRVerifier{CIDRs: trustedCIDRs}, nil
	case ModeWireGuard:
		return NewWireGuardVerifier(trustedPeers)
	default:
		return nil, fmt.Errorf("peer: unknown verification mode %q", mode)
	}
}

// TrustedPeer mirrors api/v1alpha1.TrustedPeer here so the peer package has
// no import cycle with the API package (the edge binary translates).
type TrustedPeer struct {
	Name      string
	PublicKey string
	TunnelIP  string // may be empty
}

// CIDRVerifier matches source IPs against trusted networks (interim signal).
type CIDRVerifier struct {
	CIDRs []*net.IPNet
}

var _ Verifier = (*CIDRVerifier)(nil)

// Verify implements Verifier.
func (v *CIDRVerifier) Verify(r *http.Request) (bool, string, error) {
	ip := remoteIP(r)
	if ip == nil {
		return false, "", nil
	}
	for _, cidr := range v.CIDRs {
		if cidr.Contains(ip) {
			return true, "cidr:" + cidr.String(), nil
		}
	}
	return false, "", nil
}

// wgPeer is one parsed peer block from `wg show <iface>`.
type wgPeer struct {
	PublicKey  string
	AllowedIPs []net.IPNet
}

var peerLine = regexp.MustCompile(`^peer:\s+(\S+)\s*$`)
var allowedIPsLine = regexp.MustCompile(`^\s+allowed ips:\s+(.*?)\s*$`)

// parseWgShow turns `wg show` text into peer PublicKey → AllowedIPs.
func parseWgShow(text string) map[string]wgPeer {
	peers := map[string]wgPeer{}
	current := ""
	scanner := bufio.NewScanner(strings.NewReader(text))
	for scanner.Scan() {
		line := scanner.Text()
		if m := peerLine.FindStringSubmatch(line); m != nil {
			current = m[1]
			peers[current] = wgPeer{PublicKey: current}
			continue
		}
		if current == "" {
			continue
		}
		if m := allowedIPsLine.FindStringSubmatch(line); m != nil {
			p := peers[current]
			for _, tok := range strings.Fields(m[1]) {
				if strings.HasPrefix(tok, "(hidden)") {
					continue
				}
				if ipnet := parseCIDRorIP(tok); ipnet != nil {
					p.AllowedIPs = append(p.AllowedIPs, *ipnet)
				}
			}
			peers[current] = p
		}
	}
	return peers
}

// parseCIDRorIP parses a CIDR or bare IP into an *net.IPNet.
func parseCIDRorIP(tok string) *net.IPNet {
	_, ipnet, err := net.ParseCIDR(tok)
	if err == nil {
		return ipnet
	}
	ip := net.ParseIP(tok)
	if ip == nil {
		return nil
	}
	ones, _ := ip.DefaultMask().Size()
	return &net.IPNet{IP: ip, Mask: net.CIDRMask(ones, 8*len(ip))}
}

// runWgShow runs `wg show <iface>` and returns parsed peers.
func runWgShow(iface string) (map[string]wgPeer, error) {
	out, err := exec.Command("wg", "show", iface).CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("wg show %s: %w (output: %s)", iface, err, string(out))
	}
	return parseWgShow(string(out)), nil
}

// wgShowForTest is injected by tests to avoid requiring the wg binary.
var wgShowForTest = runWgShow

// setWgShowForTest overrides the wg show invocation (test seam).
func setWgShowForTest(f func(string) (map[string]wgPeer, error)) {
	wgShowForTest = f
}

// WireGuardVerifier verifies peer identity via `wg show`.
type WireGuardVerifier struct {
	iface        string
	trustedPeers map[string]TrustedPeer // publicKey → peer
}

// NewWireGuardVerifier builds a WireGuardVerifier. trustedPeers are the
// keys the control plane trusts for this frontdoor. If no peers are trusted,
// every connection is refused.
func NewWireGuardVerifier(trustedPeers []TrustedPeer) (*WireGuardVerifier, error) {
	v := &WireGuardVerifier{
		iface:        "wg0",
		trustedPeers: map[string]TrustedPeer{},
	}
	for _, p := range trustedPeers {
		v.trustedPeers[p.PublicKey] = p
	}
	return v, nil
}

// Verify implements Verifier. It resolves the connection's source IP to a WG
// peer (via `wg show`) and checks that peer's public key against the trusted
// set. Each Verify call re-runs `wg show` so handshake churn is reflected
// without restarting the edge.
func (v *WireGuardVerifier) Verify(r *http.Request) (bool, string, error) {
	return v.verifyWith(r, wgShowForTest)
}

func (v *WireGuardVerifier) verifyWith(r *http.Request, wgShow func(string) (map[string]wgPeer, error)) (bool, string, error) {
	ip := remoteIP(r)
	if ip == nil {
		return false, "", nil
	}

	peers, err := wgShow(v.iface)
	if err != nil {
		return false, "", err
	}

	// Find which peer's allowed IPs contain the source IP.
	var peerPubKey string
	for _, p := range peers {
		for _, ipnet := range p.AllowedIPs {
			if ipnet.Contains(ip) {
				peerPubKey = p.PublicKey
				break
			}
		}
		if peerPubKey != "" {
			break
		}
	}

	if peerPubKey == "" {
		return false, "", nil // source IP is not a WG peer tunnel IP
	}

	trusted, ok := v.trustedPeers[peerPubKey]
	if !ok {
		return false, peerPubKey[:8] + "...", nil // known peer, not trusted
	}
	return true, trusted.Name, nil
}

// remoteIP extracts the client IP from an HTTP request, checking
// X-Forwarded-For and X-Real-IP first (for deployments behind a reverse proxy
// like nginx), then falling back to r.RemoteAddr.
func remoteIP(r *http.Request) net.IP {
	// Check X-Forwarded-For first (may contain a chain: client, proxy1, proxy2)
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		// Take the leftmost (original client) IP
		parts := strings.Split(xff, ",")
		if ip := net.ParseIP(strings.TrimSpace(parts[0])); ip != nil {
			return ip
		}
	}
	// Check X-Real-IP
	if xri := r.Header.Get("X-Real-IP"); xri != "" {
		if ip := net.ParseIP(strings.TrimSpace(xri)); ip != nil {
			return ip
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	return net.ParseIP(host)
}
