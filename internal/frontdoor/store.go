package frontdoor

import (
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
)

// Store keeps one Server per live Frontdoor, keyed by domain, refreshed from
// cluster events by the edge binary's config-sync loop. Exact-domain matches
// win; wildcard domains (*.example.com) act as suffix fallbacks (longest
// match wins).
//
// The store is Kubernetes-agnostic: callers map CRs to Config values and call
// Apply/Remove. Membership policy (TrustedCIDRs) is owned by the store and
// injected into every server it builds, so interim CIDR fallback stays
// consistent across frontdoors until WireGuard peer identity lands.
type Store struct {
	mu          sync.RWMutex
	byDomain    map[string]*Server // lower-cased domain -> server
	ownerDomain map[string]string  // "namespace/name" -> lower-cased domain
	trusted     []*net.IPNet
	logger      *slog.Logger
}

// NewStore builds an empty store. trusted is the interim mesh-membership
// signal shared by all served frontdoors.
func NewStore(trusted []*net.IPNet, logger *slog.Logger) *Store {
	if logger == nil {
		logger = slog.Default()
	}
	return &Store{
		byDomain:    map[string]*Server{},
		ownerDomain: map[string]string{},
		trusted:     trusted,
		logger:      logger,
	}
}

// Apply installs (or replaces) the server for a frontdoor. ownerKey is the
// stable "namespace/name" identifier used for later removal; domain drives
// routing. Config.TrustedCIDRs is overridden by the store's policy.
func (s *Store) Apply(ownerKey, domain string, cfg Config) error {
	cfg.TrustedCIDRs = s.trusted
	srv, err := NewServer(cfg, s.logger)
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

// Domains returns the currently served domains (diagnostics/logging).
func (s *Store) Domains() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]string, 0, len(s.byDomain))
	for dom := range s.byDomain {
		out = append(out, dom)
	}
	return out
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

// Handler routes requests to the right frontdoor server by Host header.
// Unknown hosts get 404; /healthz is always available for probes.
func (s *Store) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		srv, ok := s.Get(r.Host)
		if !ok {
			http.NotFound(w, r)
			return
		}
		srv.handleHome(w, r)
	})
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	return mux
}
