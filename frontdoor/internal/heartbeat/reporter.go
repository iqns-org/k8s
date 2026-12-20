// Package heartbeat implements liveness plumbing between the control plane
// and the edge containers, in both directions:
//
//   - Reporter (edge side): periodically stamps each served Frontdoor's
//     status with a heartbeat — report time, edge-measured uplink latency to
//     the cluster API, and the agent version.
//   - Prober (controller side): periodically probes each active frontdoor's
//     edge over HTTP, recording downlink reachability and RTT in status.
//
// Both write via surgical raw merge patches that touch only their own status
// block, so edge and controller never clobber each other's fields.
//
// +kubebuilder:rbac:groups=quadra.iq,resources=frontdoors,verbs=get;list;watch
// +kubebuilder:rbac:groups=quadra.iq,resources=frontdoors/status,verbs=get;update;patch
package heartbeat

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"quadra.iq/k8s/frontdoor/api/v1alpha1"
)

// AgentVersion is stamped into heartbeats; override at build time with
// -ldflags "-X quadra.iq/k8s/frontdoor/internal/heartbeat.AgentVersion=v1.2.3".
var AgentVersion = "v0.1.0-dev"

// uplinkTimeout bounds a single latency measurement.
const uplinkTimeout = 5 * time.Second

// DomainResolver maps served domains back to their owners; *frontdoor.Store
// satisfies it.
type DomainResolver interface {
	Domains() []string
	OwnerByDomain(domain string) (string, bool)
}

// Reporter periodically stamps each served Frontdoor's status with a
// heartbeat. Patches touch only status.heartbeat and never collide with the
// controller's ownership of the rest of status.
type Reporter struct {
	cli       client.Client
	resolver  DomainResolver
	http      *http.Client
	uplinkURL string
	interval  time.Duration
	logger    *slog.Logger
}

// NewReporter builds a reporter that measures uplink latency against the
// cluster API's readyz endpoint. Any HTTP response (including 401) proves
// the network path, which is what matters for latency.
func NewReporter(cli client.Client, resolver DomainResolver, restConfig *rest.Config, interval time.Duration, logger *slog.Logger) (*Reporter, error) {
	httpClient, err := rest.HTTPClientFor(restConfig)
	if err != nil {
		return nil, fmt.Errorf("building uplink http client: %w", err)
	}
	return NewReporterWithHTTP(cli, resolver, httpClient, strings.TrimRight(restConfig.Host, "/")+"/readyz", interval, logger), nil
}

// NewReporterWithHTTP is the test seam: explicit client/URL instead of a
// rest.Config.
func NewReporterWithHTTP(cli client.Client, resolver DomainResolver, httpClient *http.Client, uplinkURL string, interval time.Duration, logger *slog.Logger) *Reporter {
	if logger == nil {
		logger = slog.Default()
	}
	return &Reporter{
		cli:       cli,
		resolver:  resolver,
		http:      httpClient,
		uplinkURL: uplinkURL,
		interval:  interval,
		logger:    logger,
	}
}

// Run ticks RunOnce until ctx is cancelled.
func (r *Reporter) Run(ctx context.Context) error {
	t := time.NewTicker(r.interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
			r.RunOnce(ctx) // best-effort telemetry; failures logged, retried next tick
		}
	}
}

// RunOnce performs a single report cycle across all served domains.
func (r *Reporter) RunOnce(ctx context.Context) {
	domains := r.resolver.Domains()
	if len(domains) == 0 {
		return
	}
	rtt := r.measureUplink(ctx)
	for _, domain := range domains {
		key, ok := r.resolver.OwnerByDomain(domain)
		if !ok {
			continue
		}
		ns, name, found := strings.Cut(key, "/")
		if !found {
			r.logger.Warn("heartbeat: unparsable owner key", "key", key)
			continue
		}
		fd := &v1alpha1.Frontdoor{}
		fd.SetNamespace(ns)
		fd.SetName(name)
		body := fmt.Sprintf(
			`{"status":{"heartbeat":{"lastReport":"%s","uplinkRttMillis":%d,"agentVersion":"%s"}}}`,
			metav1.Now().UTC().Format(time.RFC3339), rtt, AgentVersion)
		if err := r.cli.Status().Patch(ctx, fd, client.RawPatch(types.MergePatchType, []byte(body))); err != nil {
			r.logger.Warn("heartbeat: patch failed", "frontdoor", key, "err", err)
			continue
		}
		r.logger.Debug("heartbeat sent", "frontdoor", key, "uplinkRttMillis", rtt)
	}
}

// measureUplink times a request to the cluster API; -1 signals failure.
// Non-2xx responses still count: reaching the API server is the point.
func (r *Reporter) measureUplink(ctx context.Context) int64 {
	ctx, cancel := context.WithTimeout(ctx, uplinkTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.uplinkURL, nil)
	if err != nil {
		r.logger.Warn("heartbeat: uplink request build failed", "err", err)
		return -1
	}
	start := time.Now()
	resp, err := r.http.Do(req)
	elapsed := time.Since(start)
	if err != nil {
		r.logger.Warn("heartbeat: uplink measurement failed", "url", r.uplinkURL, "err", err)
		return -1
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	_ = resp.Body.Close()
	return elapsed.Milliseconds()
}
