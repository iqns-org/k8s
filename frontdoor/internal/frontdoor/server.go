// Package frontdoor implements the edge container that runs on a cloud VPS
// gateway. It serves two home pages for its Frontdoor domain:
//
//   - locked:   rendered for clients outside the WireGuard mesh (branding
//     only, with a hint that joining the mesh unlocks access),
//   - unlocked: rendered for trusted in-mesh clients; redirects them to the
//     configured in-mesh URL when one is set.
//
// It also exposes operational endpoints: /heartbeat (probed by the
// controller) and a gated /speedtest suite (ping/download/upload) for
// measuring client throughput to the gateway.
package frontdoor

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"quadra.iq/k8s/frontdoor/internal/heartbeat"
	"quadra.iq/k8s/frontdoor/internal/peer"
)

// shutdownTimeout bounds graceful shutdown of the HTTP server.
const shutdownTimeout = 10 * time.Second

// Speed-test sizing defaults.
const (
	speedtestDefaultDownloadBytes = 10 << 20 // 10 MiB
	speedtestMaxDownloadBytes     = 100 << 20
	speedtestDefaultUploadCap     = 32 << 20 // 32 MiB request cap
	downloadBlockSize             = 64 << 10 // random block repeated for streams
)

// downloadBlock is generated once per process and reused for every download.
var (
	downloadOnce       sync.Once
	downloadBlock      []byte
	downloadBlockError error
)

func getDownloadBlock() ([]byte, error) {
	downloadOnce.Do(func() {
		downloadBlock = make([]byte, downloadBlockSize)
		if _, err := rand.Read(downloadBlock); err != nil {
			downloadBlockError = err
			// Fall back to zeros: still valid bytes, just compressible.
			downloadBlock = make([]byte, downloadBlockSize)
		}
	})
	return downloadBlock, downloadBlockError
}

// Config holds everything the edge container needs to serve one Frontdoor.
// In production this is delivered by ingress-wg-controller (the frontdoor
// joins the mesh and watches its Frontdoor objects); for local development
// it is fed from CLI flags.
type Config struct {
	// Domain is the public hostname served by this edge.
	Domain string

	// Branding fields passed through to the pages.
	BrandName string
	Caption   string
	LogoURL   string

	// Colors (all CSS hex values). Accent is the primary brand color.
	// Bg, Border, Highlight, Text allow full per-tenant theming.
	AccentColor    string
	BgColor        string
	BorderColor    string
	HighlightColor string
	TextColor      string

	// RedirectURL, when set, receives trusted in-mesh clients instead of
	// rendering the unlocked page. Superseded by ProxyUpstream when both
	// are set (proxy mode keeps the browser on the public door).
	RedirectURL string

	// ProxyUpstream, when set (an http:// URL dialable over the wg tunnel,
	// e.g. http://10.88.0.1), makes allowed requests REVERSE-PROXIED to the
	// internal terminus instead of 302-redirected: the end user only ever
	// sees the public *.quadra.cafe origin with its Let's Encrypt cert — no
	// fleet-CA trust needed on client devices. The hop rides inside wg0
	// (wire-encrypted), hence plain http upstream is the chosen posture.
	ProxyUpstream string

	// ProxyHost is the Host header sent upstream (the tenant's internal
	// name, e.g. trainways.quadra.lan) so the internal nginx picks the right
	// vhost even though we dial a tunnel IP. Defaults to the upstream URL's
	// host.
	ProxyHost string

	// LaneTenant is the tenant namespace this door serves, used for per-lane
	// authorization when LanesPath is set. Empty → derived from Domain's first
	// label.
	LaneTenant string

	// LanesPath points at the lane map JSON ({version, peers:[{name, publicKey,
	// tunnelIP, namespaces, internal}]}). When present and readable it becomes
	// BOTH the wireguard trust set and the per-door authz table — the identity
	// chain: WG-decrypted pubkey → lane → door. Absent → legacy CIDR-only unlock.
	LanesPath string

	// TrustedCIDRs are source networks treated as in-mesh. This is an
	// interim membership signal until WireGuard peer identity verification
	// lands (see isMeshClient).
	TrustedCIDRs []*net.IPNet

	// PeerVerification selects how the edge decides mesh membership
	// ("cidr" or "wireguard").
	PeerVerification string

	// TrustedPeers are the WireGuard peers trusted when
	// PeerVerification=wireguard.
	TrustedPeers []peer.TrustedPeer

	// SpeedtestPublic opens the speed-test endpoints to non-mesh clients.
	// Default false: the suite is part of the unlocked (in-mesh) experience.
	SpeedtestPublic bool

	// SpeedtestMaxUploadBytes caps upload request bodies (default 32 MiB).
	// +optional handled via 0 => default.
	SpeedtestMaxUploadBytes int64
}

type pageData struct {
	Domain         string
	BrandName      string
	Caption        string
	LogoURL        string
	AccentColor    string
	BgColor        string
	BorderColor    string
	HighlightColor string
	TextColor      string
}

const lockedPage = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta http-equiv="refresh" content="10">
<title>{{.BrandName}}</title>
<style>
:root {
  --accent: {{$.AccentColor}};
  --bg: {{$.BgColor}};
  --border: {{$.BorderColor}};
  --highlight: {{$.HighlightColor}};
  --text: {{$.TextColor}};
  --text-muted: #9aa3b2;
}
* { box-sizing: border-box; margin: 0; }
body { font-family: system-ui, sans-serif; background: var(--bg); color: var(--text); min-height: 100vh; display: grid; place-items: center; }
.card { text-align: center; padding: 3rem 2rem; background: var(--border); border-top: 4px solid var(--accent); border-radius: 8px; max-width: 34rem; }
h1 { font-size: 2rem; overflow-wrap: anywhere; }
.caption { color: var(--text-muted); margin-top: .75rem; }
.logo { height: 48px; margin-bottom: 1rem; }
a.cta { display: inline-block; margin-top: 1.5rem; padding: .7rem 1.25rem; border-radius: 6px; background: var(--accent); color: var(--bg); text-decoration: none; font-weight: 600; }
a.cta:hover { filter: brightness(1.1); }
</style>
</head>
<body>
<main class="card">
{{- if .LogoURL }}<img class="logo" src="{{.LogoURL}}" alt="">{{ end }}
<h1>{{.BrandName}}</h1>
{{- if .Caption }}<p class="caption">{{.Caption}}</p>{{ end }}
<a class="cta" href="/ui/">Open the UX SPA</a>
</main>
</body>
</html>`

const unlockedPage = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta http-equiv="refresh" content="10">
<title>{{.BrandName}}</title>
<style>
:root {
  --accent: {{$.AccentColor}};
  --bg: {{$.BgColor}};
  --border: {{$.BorderColor}};
  --highlight: {{$.HighlightColor}};
  --text: {{$.TextColor}};
  --text-muted: #9aa3b2;
}
* { box-sizing: border-box; margin: 0; }
body { font-family: system-ui, sans-serif; background: var(--bg); color: var(--text); min-height: 100vh; display: grid; place-items: center; }
.card { text-align: center; padding: 3rem 2rem; background: var(--border); border-top: 4px solid var(--highlight); border-radius: 8px; max-width: 34rem; }
h1 { font-size: 2rem; overflow-wrap: anywhere; }
.caption { color: var(--text-muted); margin-top: .75rem; }
.logo { height: 48px; margin-bottom: 1rem; }
a.cta { display: inline-block; margin-top: 1.5rem; padding: .7rem 1.25rem; border-radius: 6px; background: var(--highlight); color: var(--text); text-decoration: none; font-weight: 600; }
a.cta:hover { filter: brightness(1.1); }
</style>
</head>
<body>
<main class="card">
{{- if .LogoURL }}<img class="logo" src="{{.LogoURL}}" alt="">{{ end }}
<h1>{{.BrandName}}</h1>
{{- if .Caption }}<p class="caption">{{.Caption}}</p>{{ end }}
<a class="cta" href="/ui/">Open the UX SPA</a>
</main>
</body>
</html>`

const speedtestPage = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>{{.BrandName}} — speed test</title>
<style>
:root { --accent: #38bdf8; }
* { box-sizing: border-box; margin: 0; }
body { font-family: system-ui, sans-serif; background: #0b0e14; color: #e6e9ef; min-height: 100vh; display: grid; place-items: center; }
.card { text-align: center; padding: 3rem 2rem; background: #11151f; border-top: 4px solid var(--accent); border-radius: 8px; max-width: 34rem; width: 100%; }
h1 { font-size: 1.5rem; margin-bottom: 1.5rem; }
button { font: inherit; padding: .6rem 1.4rem; border-radius: 6px; border: 1px solid var(--accent); background: transparent; color: var(--accent); cursor: pointer; }
pre { text-align: left; margin-top: 1.5rem; color: #9aa3b2; white-space: pre-wrap; min-height: 6rem; }
</style>
</head>
<body>
<main class="card">
<h1>{{.BrandName}} — mesh speed test</h1>
<button id="run" onclick="run()">Run speed test</button>
<pre id="out">idle</pre>
</main>
<script>
async function run() {
  const out = document.getElementById('out');
  const btn = document.getElementById('run');
  btn.disabled = true;
  try {
    let t0 = performance.now();
    await fetch('/speedtest/ping', {cache: 'no-store'});
    out.textContent = 'ping: ' + (performance.now() - t0).toFixed(1) + ' ms\n';

    out.textContent += 'downloading 10 MB...\n';
    t0 = performance.now();
    const resp = await fetch('download?bytes=10485760', {cache: 'no-store'});
    const buf = await resp.arrayBuffer();
    const dMs = performance.now() - t0;
    out.textContent += 'download: ' + ((buf.byteLength * 8 / 1000) / dMs).toFixed(1) + ' Mbit/s (' + dMs.toFixed(0) + ' ms)\n';

    out.textContent += 'uploading 4 MB...\n';
    const blob = new Blob([new Uint8Array(crypto.getRandomValues(new Uint8Array(4 << 20)))]);
    t0 = performance.now();
    const up = await fetch('upload', {method: 'POST', body: blob});
    const jr = await up.json();
    out.textContent += 'upload: ' + jr.mbit_per_sec + ' Mbit/s (' + jr.bytes + ' bytes)\n';

    out.textContent += 'done.';
  } catch (err) {
    out.textContent += 'error: ' + err;
  } finally {
    btn.disabled = false;
  }
}
</script>
</body>
</html>`

// Server is the HTTP front door for a single Frontdoor resource.
type Server struct {
	cfg          Config
	tplLocked    *template.Template
	tplUnlocked  *template.Template
	tplSpeedtest *template.Template
	mux          http.Handler // prebuilt route table (see Handler)
	peerVerifier peer.Verifier
	logger       *slog.Logger

	lanesActive bool                 // lane map loaded → identity-chain authz on
	laneTenant  string               // tenant namespace this door serves
	lanesByName map[string]LaneEntry // verified peer name → declaration

	proxy *httputil.ReverseProxy // nil → redirect/unlocked-page mode
}

// LaneEntry is one peer's lane declaration (git intent, synced to the gateway
// as /etc/frontdoor/lanes.json). Namespaces may contain "*" for admin-layer
// identities; internal marks the fleet-internal face entitlement (enforced at
// the quadra.lan terminus lane, not here).
type LaneEntry struct {
	Name       string   `json:"name"`
	PublicKey  string   `json:"publicKey"`
	TunnelIP   string   `json:"tunnelIP,omitempty"`
	Namespaces []string `json:"namespaces"`
	Internal   bool     `json:"internal,omitempty"`
}

// loadLanes reads the lane map. Accepts either {"version":N,"peers":[...]} or
// a bare array. A missing file yields found=false: the caller falls back to
// legacy behavior with a warning rather than failing the edge at boot.
func loadLanes(path string) ([]LaneEntry, bool, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, err
	}
	var wrapped struct {
		Version int         `json:"version"`
		Peers   []LaneEntry `json:"peers"`
	}
	if json.Unmarshal(raw, &wrapped) == nil && len(wrapped.Peers) > 0 {
		return wrapped.Peers, true, validateLanesEntries(wrapped.Peers)
	}
	var bare []LaneEntry
	if json.Unmarshal(raw, &bare) != nil {
		return nil, false, fmt.Errorf("unparseable lane map")
	}
	return bare, true, validateLanesEntries(bare)
}

func validateLanesEntries(entries []LaneEntry) error {
	for i, e := range entries {
		if e.Name == "" || e.PublicKey == "" || len(e.Namespaces) == 0 {
			return fmt.Errorf("lane #%d: name/publicKey/namespaces required", i)
		}
	}
	return nil
}

// NewServer validates cfg and compiles the page templates.
func NewServer(cfg Config, logger *slog.Logger) (*Server, error) {
	if logger == nil {
		logger = slog.Default()
	}
	if cfg.BrandName == "" {
		cfg.BrandName = cfg.Domain
	}
	if cfg.BrandName == "" {
		return nil, errors.New("frontdoor: brand name or domain is required")
	}
	if cfg.AccentColor == "" {
		cfg.AccentColor = "#38bdf8"
	}
	if cfg.BgColor == "" {
		cfg.BgColor = "#0b0e14"
	}
	if cfg.BorderColor == "" {
		cfg.BorderColor = "#334155"
	}
	if cfg.HighlightColor == "" {
		cfg.HighlightColor = "#0f766e"
	}
	if cfg.TextColor == "" {
		cfg.TextColor = "#e6e9ef"
	}
	// Color validation (the contract TestInvalidColorRejected has always
	// claimed; the theming refactor left it unimplemented — invalid branding
	// died as broken CSS instead of a loud boot error). House law: authoring
	// lies die at load. #rgb / #rrggbb / #rrggbbaa only. Fixed order so the
	// reported field is deterministic.
	for _, c := range []struct {
		name string
		v    string
	}{
		{"accent", cfg.AccentColor}, {"bg", cfg.BgColor},
		{"border", cfg.BorderColor}, {"highlight", cfg.HighlightColor},
		{"text", cfg.TextColor},
	} {
		if err := validHexColor(c.v); err != nil {
			return nil, fmt.Errorf("frontdoor: %s color: %w", c.name, err)
		}
	}

	s := &Server{cfg: cfg, logger: logger}
	var err error
	if s.tplLocked, err = template.New("locked").Parse(lockedPage); err != nil {
		return nil, fmt.Errorf("frontdoor: parsing locked page: %w", err)
	}
	if s.tplUnlocked, err = template.New("unlocked").Parse(unlockedPage); err != nil {
		return nil, fmt.Errorf("frontdoor: parsing unlocked page: %w", err)
	}
	if s.tplSpeedtest, err = template.New("speedtest").Parse(speedtestPage); err != nil {
		return nil, fmt.Errorf("frontdoor: parsing speedtest page: %w", err)
	}

	if cfg.LanesPath != "" {
		entries, found, lerr := loadLanes(cfg.LanesPath)
		if lerr != nil {
			return nil, fmt.Errorf("frontdoor: lanes %s: %w", cfg.LanesPath, lerr)
		}
		switch {
		case !found:
			logger.Warn("lane map absent — legacy CIDR-only unlock", "path", cfg.LanesPath)
		default:
			s.lanesActive = true
			s.lanesByName = make(map[string]LaneEntry, len(entries))
			for _, e := range entries {
				s.lanesByName[e.Name] = e
			}
			if cfg.PeerVerification != "wireguard" {
				logger.Warn("lane map present — peer verification upgraded to the WG identity chain",
					"from", cfg.PeerVerification)
				cfg.PeerVerification = string(peer.ModeWireGuard)
				for _, e := range entries {
					cfg.TrustedPeers = append(cfg.TrustedPeers, peer.TrustedPeer{
						Name: e.Name, PublicKey: e.PublicKey, TunnelIP: e.TunnelIP,
					})
				}
			}
		}
	}
	if t := strings.TrimSpace(cfg.LaneTenant); t != "" {
		s.laneTenant = t
	} else if h := strings.SplitN(cfg.Domain, ".", 2)[0]; h != "" {
		s.laneTenant = h
	}

	mode := peer.Mode(cfg.PeerVerification)
	if mode == "" {
		mode = peer.ModeCIDR
	}
	verifier, err := peer.Build(mode, cfg.TrustedCIDRs, cfg.TrustedPeers)
	if err != nil {
		return nil, fmt.Errorf("frontdoor: building peer verifier: %w", err)
	}
	s.peerVerifier = verifier

	if cfg.ProxyUpstream != "" {
		u, uerr := url.Parse(cfg.ProxyUpstream)
		if uerr != nil || u.Scheme != "http" || u.Host == "" {
			return nil, fmt.Errorf("frontdoor: --proxy-upstream must be an http:// URL (the tunnel already encrypts the hop): %q", cfg.ProxyUpstream)
		}
		host := cfg.ProxyHost
		if host == "" {
			host = u.Hostname()
		}
		rp := &httputil.ReverseProxy{
			// Stream byte-for-byte; dashboards and websockets alike.
			FlushInterval: -1,
			Director: func(r *http.Request) {
				r.URL.Scheme = u.Scheme
				r.URL.Host = u.Host
				// Internal vhost selection happens on this header, not the
				// dial target (we point at a tunnel IP). The PUBLIC origin
				// travels on X-Forwarded-Host so apps generating absolute
				// links keep the browser on the LE-cert door.
				publicHost := r.Host
				r.Host = host
				r.Header.Set("X-Forwarded-Host", publicHost)
			},
		}
		s.proxy = rp
		logger.Info("frontdoor proxy mode armed", "upstream", cfg.ProxyUpstream, "host", host)
	}

	s.mux = s.buildMux()
	return s, nil
}

// version is set at build time via -ldflags.
var version = "dev"

// hexColorRe accepts CSS hex colors: #rgb, #rrggbb, #rrggbbaa.
var hexColorRe = regexp.MustCompile(`^#(?:[0-9a-fA-F]{3}|[0-9a-fA-F]{6}|[0-9a-fA-F]{8})$`)

func validHexColor(s string) error {
	if s == "" {
		return nil // defaults already applied upstream; empty never reaches here rejected
	}
	if !hexColorRe.MatchString(s) {
		return fmt.Errorf("%q is not a CSS hex color (want #rgb, #rrggbb or #rrggbbaa)", s)
	}
	return nil
}

// buildMux constructs the route table once at startup.
func (s *Server) buildMux() http.Handler {
	mux := http.NewServeMux()
	if s.proxy != nil {
		// Proxy mode: every allowed path (not just "/") rides the same
		// public-door/private-body chain into the internal terminus, so the
		// UX SPA at /ui/ and its assets/config work on the *.cafe origin.
		mux.HandleFunc("/", s.handleHome)
	} else {
		mux.HandleFunc("GET /{$}", s.handleHome)
	}
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		fmt.Fprintf(w, `{"status":"ok","version":"%s","domain":"%s"}`, version, s.cfg.Domain)
	})
	mux.HandleFunc("GET /heartbeat", s.handleHeartbeat)
	mux.HandleFunc("GET /speedtest", s.handleSpeedtestPage)
	mux.HandleFunc("GET /speedtest/ping", s.handleSpeedtestPing)
	mux.HandleFunc("GET /speedtest/download", s.handleSpeedtestDownload)
	mux.HandleFunc("POST /speedtest/upload", s.handleSpeedtestUpload)
	return mux
}

// Handler exposes the routes of this frontdoor.
func (s *Server) Handler() http.Handler {
	return s.mux
}

func (s *Server) handleHome(w http.ResponseWriter, r *http.Request) {
	data := s.pageData()

	trusted, peerName, err := s.peerVerifier.Verify(r)
	switch {
	case err != nil:
		s.logger.Warn("frontdoor.decision", "outcome", "locked-verify-error",
			"door", s.cfg.Domain, "err", err)
		s.render(w, s.tplLocked, data)
	case !trusted:
		s.logger.Info("frontdoor.decision", "outcome", "locked-not-mesh",
			"door", s.cfg.Domain)
		s.render(w, s.tplLocked, data)
	case !s.laneAllows(peerName):
		// In mesh but not entitled to THIS door: the same locked card (no
		// invented copy), audited so misconfiguration is visible, not silent.
		s.logger.Warn("frontdoor.decision", "outcome", "locked-lane",
			"door", s.cfg.Domain, "peer", peerName, "lane_tenant", s.laneTenant)
		s.render(w, s.tplLocked, data)
	default:
		s.logger.Info("frontdoor.decision", "outcome", "allow",
			"door", s.cfg.Domain, "peer", peerName)
		if s.proxy != nil {
			// Public door, private body: reverse-proxy to the internal
			// terminus over the tunnel; the browser never leaves the
			// LE-cert origin.
			s.proxy.ServeHTTP(w, r)
			return
		}
		if s.cfg.RedirectURL != "" {
			http.Redirect(w, r, s.cfg.RedirectURL, http.StatusFound)
			return
		}
		s.render(w, s.tplUnlocked, data)
	}
}

// laneAllows applies the lane map to a verified peer. Without a lane map the
// edge keeps its historical whole-mesh unlock (legacy CIDR deployments).
func (s *Server) laneAllows(peerName string) bool {
	if !s.lanesActive {
		return true
	}
	entry, ok := s.lanesByName[peerName]
	if !ok {
		// Trusted by the verifier but undeclared in the lane map: deny.
		return false
	}
	for _, ns := range entry.Namespaces {
		if ns == "*" || ns == s.laneTenant {
			return true
		}
	}
	return false
}

// handleHeartbeat answers the controller's downlink probes. Deliberately
// unauthenticated and cheap: reachability is the signal being measured.
func (s *Server) handleHeartbeat(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"status":  "ok",
		"version": heartbeat.AgentVersion,
		"domain":  s.cfg.Domain,
		"time":    time.Now().UTC().Format(time.RFC3339),
	})
}

func (s *Server) handleSpeedtestPage(w http.ResponseWriter, r *http.Request) {
	if !s.allowSpeedtest(w, r) {
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = s.tplSpeedtest.Execute(w, s.pageData())
}

func (s *Server) handleSpeedtestPing(w http.ResponseWriter, r *http.Request) {
	if !s.allowSpeedtest(w, r) {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"pong":                 true,
		"server_time_unixnano": time.Now().UnixNano(),
	})
}

// handleSpeedtestDownload streams a pseudo-random payload so clients can
// measure throughput. Size is clamped between 1 byte and 100 MiB.
func (s *Server) handleSpeedtestDownload(w http.ResponseWriter, r *http.Request) {
	if !s.allowSpeedtest(w, r) {
		return
	}
	bytes := resolveDownloadBytes(r.URL.Query().Get("bytes"))

	block, _ := getDownloadBlock()

	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(bytes, 10))
	w.Header().Set("Cache-Control", "no-store")

	start := time.Now()
	remaining := bytes
	for remaining > 0 {
		chunk := block
		if int64(len(chunk)) > remaining {
			chunk = chunk[:remaining]
		}
		if _, err := w.Write(chunk); err != nil {
			s.logger.Debug("speedtest download aborted", "err", err, "written", bytes-remaining)
			return
		}
		remaining -= int64(len(chunk))
	}
	elapsed := time.Since(start)
	if elapsed > 0 {
		s.logger.Debug("speedtest download served",
			"bytes", bytes, "mbit_per_sec", float64(bytes*8)/elapsed.Seconds()/1e6)
	}
}

// handleSpeedtestUpload consumes (and discards) an uploaded body, returning
// measured throughput. Bodies above the cap are rejected with 413.
func (s *Server) handleSpeedtestUpload(w http.ResponseWriter, r *http.Request) {
	if !s.allowSpeedtest(w, r) {
		return
	}
	cap := int64(speedtestDefaultUploadCap)
	if s.cfg.SpeedtestMaxUploadBytes > 0 {
		cap = s.cfg.SpeedtestMaxUploadBytes
	}
	r.Body = http.MaxBytesReader(w, r.Body, cap)

	start := time.Now()
	n, err := io.Copy(io.Discard, r.Body)
	elapsed := time.Since(start)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{
				"error": fmt.Sprintf("upload exceeds %d bytes", cap),
			})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}

	mbps := 0.0
	if elapsed > 0 {
		mbps = float64(n*8) / elapsed.Seconds() / 1e6
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"bytes":        n,
		"elapsed_ms":   elapsed.Milliseconds(),
		"mbit_per_sec": mathRound1(mbps),
	})
}

func mathRound1(v float64) float64 {
	return float64(int64(v*10+0.5)) / 10
}

// resolveDownloadBytes parses and clamps the ?bytes= query parameter.
func resolveDownloadBytes(raw string) int64 {
	n := int64(speedtestDefaultDownloadBytes)
	if raw != "" {
		if parsed, err := strconv.ParseInt(raw, 10, 64); err == nil && parsed > 0 {
			n = parsed
		}
	}
	return min(n, speedtestMaxDownloadBytes)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// allowSpeedtest gates the speed-test suite: mesh clients always pass;
// others only when SpeedtestPublic is enabled. Writes the rejection itself.
func (s *Server) allowSpeedtest(w http.ResponseWriter, r *http.Request) bool {
	if s.cfg.SpeedtestPublic || s.isMeshClient(r) {
		return true
	}
	writeJSON(w, http.StatusForbidden, map[string]any{
		"error": "speed test requires mesh membership (join the mesh, or enable -speedtest-public)",
	})
	return false
}

func (s *Server) pageData() pageData {
	return pageData{
		Domain:         s.cfg.Domain,
		BrandName:      s.cfg.BrandName,
		Caption:        s.cfg.Caption,
		LogoURL:        s.cfg.LogoURL,
		AccentColor:    s.cfg.AccentColor,
		BgColor:        s.cfg.BgColor,
		BorderColor:    s.cfg.BorderColor,
		HighlightColor: s.cfg.HighlightColor,
		TextColor:      s.cfg.TextColor,
	}
}

// isMeshClient decides whether a request comes from a trusted peer inside
// the WireGuard mesh, using the verifier built at startup (CIDR interim or
// WireGuard peer-identity).
func (s *Server) isMeshClient(r *http.Request) bool {
	trusted, _, err := s.peerVerifier.Verify(r)
	if err != nil {
		s.logger.Warn("peer verification failed", "err", err)
		return false
	}
	return trusted
}

func (s *Server) render(w http.ResponseWriter, tpl *template.Template, data pageData) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := tpl.Execute(w, data); err != nil {
		s.logger.Error("rendering page", "err", err)
	}
}

// Run serves until addr until ctx is cancelled, then shuts down gracefully.
func (s *Server) Run(ctx context.Context, addr string) error {
	return Serve(ctx, addr, s.Handler(), s.logger)
}

// Serve runs an HTTP handler until ctx is cancelled, then shuts down
// gracefully. Shared by the single-server (flag) mode and the cluster-backed
// (store) mode of the edge binary.
func Serve(ctx context.Context, addr string, handler http.Handler, logger *slog.Logger) error {
	srv := &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()

	logger.Info("frontdoor edge listening", "addr", addr)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
