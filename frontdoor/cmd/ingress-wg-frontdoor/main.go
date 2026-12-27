// Command ingress-wg-frontdoor is the edge container deployed on a cloud VPS
// gateway. It serves the locked/unlocked home pages for its Frontdoors,
// answers operational probes (/heartbeat), and hosts the gated mesh
// speed-test suite (/speedtest).
//
// Two operating modes:
//
//   - flag mode (default): serve a single frontdoor configured on the CLI —
//     useful for bring-up, local development, and gateways that cannot reach
//     the cluster API yet. Heartbeats are unavailable in this mode.
//   - cluster mode (--watch): keep a live set of frontdoors in sync with
//     Frontdoor objects from the cluster, route requests by Host header, and
//     report heartbeats (with uplink latency) back into each CR's status.
//     Requires cluster API access via KUBECONFIG or the --kubeconfig flag
//     (registered by controller-runtime; see docs/architecture.md).
//
// Both modes share the interim mesh-membership signal (-mesh-cidrs) until
// WireGuard peer identity verification lands.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlzap "sigs.k8s.io/controller-runtime/pkg/log/zap"
	manager "sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"quadra.iq/k8s/frontdoor/api/v1alpha1"
	"quadra.iq/k8s/frontdoor/internal/frontdoor"
	"quadra.iq/k8s/frontdoor/internal/heartbeat"
	"quadra.iq/k8s/frontdoor/internal/peer"
)

func main() {
	ctrl.SetLogger(ctrlzap.New(ctrlzap.UseDevMode(true)))

	var (
		addr             = flag.String("addr", ":8080", "Address to listen on.")
		watch            = flag.Bool("watch", false, "Serve frontdoors discovered from the cluster instead of flags.")
		meshCIDRs        = flag.String("mesh-cidrs", "", "Comma-separated CIDRs treated as in-mesh (interim membership signal, both modes).")
		peerVerification = flag.String("peer-verification", "cidr", "Mesh membership mode: cidr (interim) or wireguard.")
		meshPeers        = flag.String("mesh-peers", "", "Comma-separated trusted peers as name:pubkey:tunnelIP (wireguard mode).")

		speedtestPublic      = flag.Bool("speedtest-public", false, "Open the speed-test suite to non-mesh clients.")
		speedtestMaxUploadMB = flag.Int("speedtest-max-upload-mb", 32, "Cap (MiB) for speed-test upload bodies.")

		heartbeatInterval = flag.Duration("heartbeat-interval", 30*time.Second,
			"Cluster mode: heartbeat/report interval; 0 disables reporting.")

		domain         = flag.String("domain", "", "Flag mode: public hostname this frontdoor answers on.")
		brandName      = flag.String("brand-name", "", "Flag mode: brand name shown on the home pages (defaults to -domain).")
		caption        = flag.String("caption", "", "Flag mode: tagline rendered under the brand name.")
		accentColor    = flag.String("accent-color", "", "Flag mode: accent color as hex, e.g. #0f766e.")
		bgColor        = flag.String("bg-color", "", "Flag mode: background color as hex.")
		borderColor    = flag.String("border-color", "", "Flag mode: card border color as hex.")
		highlightColor = flag.String("highlight-color", "", "Flag mode: highlight/accent color as hex.")
		textColor      = flag.String("text-color", "", "Flag mode: text color as hex.")
		logoURL        = flag.String("logo-url", "", "Flag mode: optional logo image URL.")
		redirectURL    = flag.String("redirect-url", "", "Flag mode: in-mesh URL trusted clients are redirected to.")
		lanesPath      = flag.String("lanes-path", "", "Flag mode: path to the lane map JSON (identity-chain authz; upgrades peer verification to wireguard).")
		laneTenant     = flag.String("lane-tenant", "", "Flag mode: tenant namespace this door serves (defaults to -domain's first label).")
		proxyUpstream  = flag.String("proxy-upstream", "", "Flag mode: http:// URL (dialable over the wg tunnel) that allowed requests are reverse-proxied to; supersedes -redirect-url.")
		proxyHost      = flag.String("proxy-host", "", "Flag mode: Host header sent upstream (tenant internal name) so the internal vhost matches; defaults to the upstream URL host.")
	)
	flag.Parse()

	logger := slog.Default()

	trusted, err := parseCIDRs(*meshCIDRs)
	if err != nil {
		logger.Error("invalid -mesh-cidrs", "err", err)
		os.Exit(1)
	}
	trustedPeers, err := parseTrustedPeers(*meshPeers)
	if err != nil {
		logger.Error("invalid -mesh-peers", "err", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if *watch {
		if err := runClusterMode(ctx, *addr, trusted, *peerVerification, trustedPeers,
			*speedtestPublic, int64(*speedtestMaxUploadMB)<<20, *heartbeatInterval, logger); err != nil {
			logger.Error("edge exited", "err", err)
			os.Exit(1)
		}
		return
	}

	if *heartbeatInterval > 0 {
		logger.Warn("heartbeat requested but flag mode has no cluster connection; heartbeats disabled")
	}

	cfg := frontdoor.Config{
		Domain:                  *domain,
		BrandName:               *brandName,
		Caption:                 *caption,
		AccentColor:             *accentColor,
		BgColor:                 *bgColor,
		BorderColor:             *borderColor,
		HighlightColor:          *highlightColor,
		TextColor:               *textColor,
		LogoURL:                 *logoURL,
		RedirectURL:             *redirectURL,
		LaneTenant:              *laneTenant,
		LanesPath:               *lanesPath,
		ProxyUpstream:           *proxyUpstream,
		ProxyHost:               *proxyHost,
		TrustedCIDRs:            trusted,
		SpeedtestPublic:         *speedtestPublic,
		SpeedtestMaxUploadBytes: int64(*speedtestMaxUploadMB) << 20,
	}
	server, err := frontdoor.NewServer(cfg, logger)
	if err != nil {
		logger.Error("invalid frontdoor configuration", "err", err)
		os.Exit(1)
	}
	if err := server.Run(ctx, *addr); err != nil {
		logger.Error("frontdoor exited", "err", err)
		os.Exit(1)
	}
}

// runClusterMode starts the config-sync manager (plus the heartbeat
// reporter, when enabled) and serves the store's frontdoors until ctx is
// cancelled. Cluster credentials come from KUBECONFIG or the --kubeconfig
// flag registered by controller-runtime itself.
func runClusterMode(ctx context.Context, addr string, trusted []*net.IPNet,
	peerVerification string, trustedPeers []peer.TrustedPeer,
	speedtestPublic bool, maxUploadBytes int64, heartbeatInterval time.Duration, logger *slog.Logger) error {

	restConfig, err := ctrl.GetConfig()
	if err != nil {
		return fmt.Errorf("loading kubeconfig: %w", err)
	}

	scheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(v1alpha1.AddToScheme(scheme))

	mgr, err := ctrl.NewManager(restConfig, ctrl.Options{
		Scheme:  scheme,
		Metrics: metricsserver.Options{BindAddress: "0"}, // edge exposes no metrics endpoint
	})
	if err != nil {
		return fmt.Errorf("creating manager: %w", err)
	}

	store := frontdoor.NewStore(frontdoor.StoreOptions{
		TrustedCIDRs:            trusted,
		PeerVerification:        peerVerification,
		TrustedPeers:            trustedPeers,
		SpeedtestPublic:         speedtestPublic,
		SpeedtestMaxUploadBytes: maxUploadBytes,
		Logger:                  logger,
	})
	if err := (&crSync{Client: mgr.GetClient(), Store: store}).SetupWithManager(mgr); err != nil {
		return fmt.Errorf("setting up config sync: %w", err)
	}

	if heartbeatInterval > 0 {
		reporter, err := heartbeat.NewReporter(mgr.GetClient(), store, restConfig, heartbeatInterval,
			logger.With("component", "heartbeat"))
		if err != nil {
			return fmt.Errorf("building heartbeat reporter: %w", err)
		}
		if err := mgr.Add(manager.RunnableFunc(reporter.Run)); err != nil {
			return fmt.Errorf("registering heartbeat reporter: %w", err)
		}
		logger.Info("heartbeat enabled", "interval", heartbeatInterval.String(), "version", heartbeat.AgentVersion)
	} else {
		logger.Info("heartbeat disabled")
	}

	go func() {
		if err := mgr.Start(ctx); err != nil {
			logger.Error("config-sync manager stopped", "err", err)
		}
	}()

	// Don't serve until the cache reflects current cluster state.
	if !mgr.GetCache().WaitForCacheSync(ctx) {
		return fmt.Errorf("waiting for cache sync: cancelled or failed")
	}
	logger.Info("serving frontdoors from cluster", "domains", store.Domains())

	return frontdoor.Serve(ctx, addr, store.Handler(), logger)
}

// crSync keeps the frontdoor.Store in sync with Frontdoor objects: the
// initial list plus watches apply branding/routing config live and remove
// deleted frontdoors without restarts.
type crSync struct {
	client.Client
	Store *frontdoor.Store
}

func (r *crSync) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var fd v1alpha1.Frontdoor
	if err := r.Get(ctx, req.NamespacedName, &fd); err != nil {
		if apierrors.IsNotFound(err) {
			r.Store.Remove(req.NamespacedName.String())
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	cfg := frontdoor.Config{
		Domain:         fd.Spec.Domain,
		BrandName:      fd.Spec.Branding.BrandName,
		Caption:        fd.Spec.Branding.Caption,
		AccentColor:    fd.Spec.Branding.Color,
		BgColor:        "",
		BorderColor:    "",
		HighlightColor: "",
		TextColor:      "",
		LogoURL:        fd.Spec.Branding.LogoURL,
	}
	if fd.Spec.Mesh != nil {
		cfg.RedirectURL = fd.Spec.Mesh.RedirectURL
		cfg.PeerVerification = fd.Spec.Mesh.PeerVerification
		for _, p := range fd.Spec.Mesh.TrustedPeers {
			cfg.TrustedPeers = append(cfg.TrustedPeers, peer.TrustedPeer{
				Name:      p.Name,
				PublicKey: p.PublicKey,
				TunnelIP:  p.TunnelIP,
			})
		}
	}
	if err := r.Store.Apply(req.NamespacedName.String(), fd.Spec.Domain, cfg); err != nil {
		return ctrl.Result{}, err // backoff-retry; last good config keeps serving
	}
	return ctrl.Result{}, nil
}

func (r *crSync) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("frontdoor-config-sync").
		For(&v1alpha1.Frontdoor{}).
		Complete(r)
}

func parseCIDRs(raw string) ([]*net.IPNet, error) {
	var out []*net.IPNet
	for _, cidr := range strings.Split(raw, ",") {
		cidr = strings.TrimSpace(cidr)
		if cidr == "" {
			continue
		}
		_, network, err := net.ParseCIDR(cidr)
		if err != nil {
			return nil, fmt.Errorf("invalid CIDR %q: %w", cidr, err)
		}
		out = append(out, network)
	}
	return out, nil
}

func parseTrustedPeers(raw string) ([]peer.TrustedPeer, error) {
	var out []peer.TrustedPeer
	for _, entry := range strings.Split(raw, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		parts := strings.SplitN(entry, ":", 3)
		if len(parts) < 2 {
			return nil, fmt.Errorf("invalid peer %q: want name:pubkey[:tunnelIP]", entry)
		}
		out = append(out, peer.TrustedPeer{
			Name:      parts[0],
			PublicKey: parts[1],
		})
		if len(parts) == 3 {
			out[len(out)-1].TunnelIP = parts[2]
		}
	}
	return out, nil
}
