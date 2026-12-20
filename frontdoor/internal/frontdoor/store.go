package frontdoor

import (
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"

	"quadra.iq/k8s/frontdoor/internal/peer"
)

// StoreOptions configures a Store at construction time.
type StoreOptions struct {
	// TrustedCIDRs is the interim mesh-membership signal shared by all
	// served frontdoors.
	TrustedCIDRs []*net.IPNet
	// SpeedtestPublic opens the speed-test suite to non-mesh clients.
	SpeedtestPublic bool
	// SpeedtestMaxUploadBytes caps upload bodies (0 => package default).
	SpeedtestMaxUploadBytes int64
	// PeerVerification selects the mesh-membership mode shared by all
	// served frontdoors ("cidr" or "wireguard").
	PeerVerification string
	// TrustedPeers are the WireGuard peers trusted when PeerVerification is
	// wireguard.
	TrustedPeers []peer.TrustedPeer
	// Logger for server construction failures.
	Logger *slog.Logger
}

// Store keeps one Server per live Frontdoor, keyed by domain, refreshed from
// cluster events by the edge binary's config-sync loop. Exact-domain matches
// win; wildcard domains (*.example.com) act as suffix fallbacks (longest
// match wins).
//
// The store is Kubernetes-agnostic: callers map CRs to Config values and call
// Apply/Remove. Policy knobs (membership CIDRs, speed-test gating) are owned
// by the store and injected into every server it builds, so they stay
// consistent across frontdoors.
type Store struct {
	mu          sync.RWMutex
	byDomain    map[string]*Server // lower-cased domain -> server
	ownerDomain map[string]string  // "namespace/name" -> lower-cased domain
	opts        StoreOptions
}

// NewStore builds a store from options.
func NewStore(opts StoreOptions) *Store {
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	return &Store{
		byDomain:    map[string]*Server{},
		ownerDomain: map[string]string{},
		opts:        opts,
	}
}

// Apply installs (or replaces) the server for a frontdoor. ownerKey is the
// stable "namespace/name" identifier used for later removal; domain drives
// routing. Policy knobs from the store override anything in cfg.
func (s *Store) Apply(ownerKey, domain string, cfg Config) error {
	cfg.TrustedCIDRs = s.opts.TrustedCIDRs
	cfg.PeerVerification = s.opts.PeerVerification
	cfg.TrustedPeers = s.opts.TrustedPeers
	cfg.SpeedtestPublic = s.opts.SpeedtestPublic
	cfg.SpeedtestMaxUploadBytes = s.opts.SpeedtestMaxUploadBytes

	srv, err := NewServer(cfg, s.opts.Logger)
	if err != nil {
		return fmt.Errorf("building server for %s: %w", ownerKey, err)
	}

	dom := NormalizeHost(domain)
	s.mu.Lock()
	defer s.mu.Unlock()

	// If this owner moved domains, drop the stale index entry.
	if old, ok := s.ownerDomain[ownerKey]; ok && old != dom {
		delete(s.byDomain, old)
	}
	s.byDomain[dom] = srv
	s.ownerDomain[ownerKey] = dom
	return nil
}

// Remove drops the server registered under ownerKey ("namespace/name").
func (s *Store) Remove(ownerKey string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if dom, ok := s.ownerDomain[ownerKey]; ok {
		delete(s.byDomain, dom)
		delete(s.ownerDomain, ownerKey)
	}
}

// Domains returns the currently served domains (diagnostics/logging and the
// heartbeat reporter's work list).
func (s *Store) Domains() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]string, 0, len(s.byDomain))
	for dom := range s.byDomain {
		out = append(out, dom)
	}
	return out
}

// OwnerByDomain returns the "namespace/name" owner key for a served domain.
func (s *Store) OwnerByDomain(domain string) (string, bool) {
	dom := NormalizeHost(domain)
	s.mu.RLock()
	defer s.mu.RUnlock()
	for key, d := range s.ownerDomain {
		if d == dom {
			return key, true
		}
	}
	return "", false
}

// Get resolves the server for an HTTP Host header value.
func (s *Store) Get(host string) (*Server, bool) {
	host = NormalizeHost(host)
	s.mu.RLock()
	defer s.mu.RUnlock()

	if srv, ok := s.byDomain[host]; ok {
		return srv, true
	}

	// Wildcard fallback: longest "*.suffix" match.
	var bestSrv *Server
	bestLen := 0
	for dom, srv := range s.byDomain {
		if !strings.HasPrefix(dom, "*.") {
			continue
		}
		suffix := dom[1:] // ".example.com"
		if strings.HasSuffix(host, suffix) && len(dom) > bestLen {
			bestSrv, bestLen = srv, len(dom)
		}
	}
	return bestSrv, bestSrv != nil
}

// NormalizeHost strips the port and lower-cases a Host header value.
func NormalizeHost(host string) string {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return strings.ToLower(strings.TrimSpace(host))
}

// Handler routes requests by Host header to the matched frontdoor's full
// route table (home pages, /heartbeat, /speedtest…). Unknown hosts get 404;
// /healthz is served globally for probes without a domain.
func (s *Store) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			w.WriteHeader(http.StatusOK)
			return
		}
		srv, ok := s.Get(r.Host)
		if !ok {
			http.NotFound(w, r)
			return
		}
		srv.Handler().ServeHTTP(w, r)
	})
}
