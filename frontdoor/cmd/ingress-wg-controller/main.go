// Command ingress-wg-controller runs inside the cluster and reconciles
// Frontdoor resources: it binds each frontdoor to its cloud gateway's public
// IP via idempotent, ownership-tagged DNS records, garbage-collects stale
// records, and keeps status current.
package main

import (
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"os"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	ctrlzap "sigs.k8s.io/controller-runtime/pkg/log/zap"
	manager "sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"quadra.iq/k8s/frontdoor/api/v1alpha1"
	"quadra.iq/k8s/frontdoor/internal/controller"
	"quadra.iq/k8s/frontdoor/internal/heartbeat"
	do "quadra.iq/k8s/frontdoor/internal/providers/digitalocean"
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(v1alpha1.AddToScheme(scheme))
}

func main() {
	ctrl.SetLogger(ctrlzap.New(ctrlzap.UseDevMode(true)))

	var metricsAddr string
	var probeAddr string
	var enableLeaderElection bool
	var dnsZones string
	var dnsTTL int
	var holdingAddr string
	var protectedRaw string
	flag.StringVar(&metricsAddr, "metrics-bind-address", ":8080", "The address the metric endpoint binds to.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. Enabling this will ensure there is only one active controller manager.")
	flag.StringVar(&dnsZones, "dns-zones", "quadra.cafe", "Comma-separated DNS zones the controller manages records in.")
	flag.IntVar(&dnsTTL, "dns-ttl", do.DefaultTTL, "TTL (seconds) applied to DNS records the controller creates.")
	flag.StringVar(&holdingAddr, "holding-page-address", "",
		"IPv4 address soft-deleted frontdoors are re-pointed to (generic holding page). Empty: soft deletes fall back to removing DNS records.")
	flag.StringVar(&protectedRaw, "protected-instances", "",
		"Comma-separated gateway instances that hard delete may never destroy (e.g. mesh-coupled droplets).")
	var probeInterval time.Duration
	var probePort int
	var probeTimeout time.Duration
	flag.DurationVar(&probeInterval, "probe-interval", 30*time.Second,
		"How often to probe each active frontdoor's edge over HTTP; 0 disables probing.")
	flag.IntVar(&probePort, "probe-port", 8080, "TCP port of the edge container's /heartbeat endpoint.")
	flag.DurationVar(&probeTimeout, "probe-timeout", 5*time.Second, "Per-probe HTTP timeout.")
	flag.Parse()

	// Credentials come from the environment — same variable as gitops/.env.
	apiKey := os.Getenv("DO_API_KEY")
	if apiKey == "" {
		setupLog.Error(errors.New("DO_API_KEY not set"),
			"DigitalOcean credentials are required (e.g. set -a && source ../gitops/.env && set +a)")
		os.Exit(1)
	}

	doClient, err := do.NewClient(apiKey, "")
	if err != nil {
		setupLog.Error(err, "unable to build DigitalOcean client")
		os.Exit(1)
	}

	zones := splitZones(dnsZones)
	if len(zones) == 0 {
		setupLog.Error(fmt.Errorf("no valid zones in --dns-zones %q", dnsZones), "invalid configuration")
		os.Exit(1)
	}

	if holdingAddr != "" {
		if ip := net.ParseIP(holdingAddr); ip == nil || ip.To4() == nil {
			setupLog.Error(fmt.Errorf("--holding-page-address %q is not a valid IPv4 address", holdingAddr), "invalid configuration")
			os.Exit(1)
		}
	}
	protected := map[string]bool{}
	for _, p := range strings.Split(protectedRaw, ",") {
		if p = strings.TrimSpace(p); p != "" {
			protected[p] = true
		}
	}

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: metricsAddr},
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       "ingress-wg-controller.quadra.iq",
	})
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}

	if err = (&controller.FrontdoorReconciler{
		Client:             mgr.GetClient(),
		Log:                ctrl.Log.WithName("controllers").WithName("Frontdoor"),
		Scheme:             mgr.GetScheme(),
		DNS:                do.NewManager(doClient, dnsTTL),
		Zones:              zones,
		HoldingAddress:     holdingAddr,
		ProtectedInstances: protected,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "Frontdoor")
		os.Exit(1)
	}

	if probeInterval > 0 {
		// Heartbeat/prober packages log via slog; the manager logs via logr.
		// Unifying the two pipelines is a known cleanup item.
		prober := heartbeat.NewProber(mgr.GetClient(), probeInterval, probeTimeout, probePort,
			slog.Default())
		if err := mgr.Add(manager.RunnableFunc(prober.Run)); err != nil {
			setupLog.Error(err, "unable to register edge prober")
			os.Exit(1)
		}
		setupLog.Info("edge probing enabled", "interval", probeInterval.String(), "port", probePort)
	} else {
		setupLog.Info("edge probing disabled")
	}

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up ready check")
		os.Exit(1)
	}

	setupLog.Info("starting manager", "dnsZones", zones)
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}

func splitZones(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
