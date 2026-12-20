// Package frontdoor implements the edge container that runs on a cloud VPS
// gateway. It serves two home pages for its Frontdoor domain:
//
//   - locked:   rendered for clients outside the WireGuard mesh (branding
//     only, with a hint that joining the mesh unlocks access),
//   - unlocked: rendered for trusted in-mesh clients; redirects them to the
//     configured in-mesh URL when one is set.
package frontdoor

import (
	"context"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"net"
	"net/http"
	"regexp"
	"time"
)

// shutdownTimeout bounds graceful shutdown of the HTTP server.
const shutdownTimeout = 10 * time.Second

// colorPattern guards the accent color interpolated into page CSS. The CRD
// validates this too; the edge re-checks because it may run on config it
// does not fully trust (e.g. pushed by the controller).
var colorPattern = regexp.MustCompile(`^#([0-9A-Fa-f]{3}|[0-9A-Fa-f]{4}|[0-9A-Fa-f]{6}|[0-9A-Fa-f]{8})$`)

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
	Color     string
	LogoURL   string

	// RedirectURL, when set, receives trusted in-mesh clients instead of
	// rendering the unlocked page.
	RedirectURL string

	// TrustedCIDRs are source networks treated as in-mesh. This is an
	// interim membership signal until WireGuard peer identity verification
	// lands (see isMeshClient).
	TrustedCIDRs []*net.IPNet
}

type pageData struct {
	Domain    string
	BrandName string
	Caption   string
	LogoURL   string
}

const lockedPage = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>{{.BrandName}}</title>
<style>
:root { --accent: {{$.Color}}; }
* { box-sizing: border-box; margin: 0; }
body { font-family: system-ui, sans-serif; background: #0b0e14; color: #e6e9ef; min-height: 100vh; display: grid; place-items: center; }
.card { text-align: center; padding: 3rem 2rem; background: #11151f; border-top: 4px solid var(--accent); border-radius: 8px; max-width: 34rem; }
h1 { font-size: 2rem; overflow-wrap: anywhere; }
.caption { color: #9aa3b2; margin-top: .75rem; }
.badge { display: inline-block; margin-top: 1.5rem; padding: .35rem .9rem; border: 1px solid var(--accent); border-radius: 999px; color: var(--accent); font-size: .85rem; letter-spacing: .04em; }
.logo { height: 48px; margin-bottom: 1rem; }
</style>
</head>
<body>
<main class="card">
{{- if .LogoURL }}<img class="logo" src="{{.LogoURL}}" alt="">{{ end }}
<h1>{{.BrandName}}</h1>
{{- if .Caption }}<p class="caption">{{.Caption}}</p>{{ end }}
<p class="badge">Locked &mdash; join the mesh to unlock</p>
</main>
</body>
</html>`

const unlockedPage = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>{{.BrandName}}</title>
<style>
:root { --accent: #22c55e; }
* { box-sizing: border-box; margin: 0; }
body { font-family: system-ui, sans-serif; background: #0b0e14; color: #e6e9ef; min-height: 100vh; display: grid; place-items: center; }
.card { text-align: center; padding: 3rem 2rem; background: #11151f; border-top: 4px solid var(--accent); border-radius: 8px; max-width: 34rem; }
h1 { font-size: 2rem; overflow-wrap: anywhere; }
.caption { color: #9aa3b2; margin-top: .75rem; }
.badge { display: inline-block; margin-top: 1.5rem; padding: .35rem .9rem; border: 1px solid var(--accent); border-radius: 999px; color: var(--accent); font-size: .85rem; letter-spacing: .04em; }
.logo { height: 48px; margin-bottom: 1rem; }
</style>
</head>
<body>
<main class="card">
{{- if .LogoURL }}<img class="logo" src="{{.LogoURL}}" alt="">{{ end }}
<h1>{{.BrandName}}</h1>
{{- if .Caption }}<p class="caption">{{.Caption}}</p>{{ end }}
<p class="badge">Unlocked &mdash; you are inside the mesh</p>
</main>
</body>
</html>`

// Server is the HTTP front door for a single Frontdoor resource.
type Server struct {
	cfg         Config
	color       string
	tplLocked   *template.Template
	tplUnlocked *template.Template
	logger      *slog.Logger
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
	if cfg.Color == "" {
		cfg.Color = "#38bdf8"
	}
	if !colorPattern.MatchString(cfg.Color) {
		return nil, fmt.Errorf("frontdoor: invalid accent color %q", cfg.Color)
	}

	s := &Server{cfg: cfg, color: cfg.Color, logger: logger}
	var err error
	if s.tplLocked, err = template.New("locked").Parse(lockedPage); err != nil {
		return nil, fmt.Errorf("frontdoor: parsing locked page: %w", err)
	}
	if s.tplUnlocked, err = template.New("unlocked").Parse(unlockedPage); err != nil {
		return nil, fmt.Errorf("frontdoor: parsing unlocked page: %w", err)
	}
	return s, nil
}

// Handler exposes the routes of this frontdoor.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.handleHome)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	return mux
}

func (s *Server) handleHome(w http.ResponseWriter, r *http.Request) {
	data := pageData{
		Domain:    s.cfg.Domain,
		BrandName: s.cfg.BrandName,
		Caption:   s.cfg.Caption,
		LogoURL:   s.cfg.LogoURL,
	}

	if s.isMeshClient(r) {
		if s.cfg.RedirectURL != "" {
			http.Redirect(w, r, s.cfg.RedirectURL, http.StatusFound)
			return
		}
		s.render(w, s.tplUnlocked, data)
		return
	}
	s.render(w, s.tplLocked, data)
}

// isMeshClient decides whether a request comes from a trusted client inside
// the WireGuard mesh.
//
// TODO(control-plane): verify WireGuard peer identity (the peer public key
// presented during the handshake) instead of relying on source networks.
// The controller will push the trusted peer list once the frontdoor joins
// the mesh; TrustedCIDRs remain as a fallback for clients behind NAT.
func (s *Server) isMeshClient(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	for _, network := range s.cfg.TrustedCIDRs {
		if network.Contains(ip) {
			return true
		}
	}
	return false
}

func (s *Server) render(w http.ResponseWriter, tpl *template.Template, data pageData) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	// Pass the accent color separately so templates stay simple; it is
	// already validated against colorPattern.
	view := struct {
		pageData
		Color string
	}{data, s.color}
	if err := tpl.Execute(w, view); err != nil {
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
