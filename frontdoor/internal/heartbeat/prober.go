package heartbeat

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"quadra.iq/k8s/frontdoor/api/v1alpha1"
)

// HealthPath is the edge endpoint probed for downlink reachability.
const HealthPath = "/heartbeat"

// Prober measures downlink reachability and latency from the control plane
// to each active frontdoor's edge, recording results in status.probe via
// surgical raw merge patches (never touching fields owned elsewhere).
type Prober struct {
	cli      client.Client
	interval time.Duration
	http     *http.Client
	port     int
	logger   *slog.Logger
}

// NewProber builds a prober polling every interval with the given HTTP
// timeout and edge port.
func NewProber(cli client.Client, interval, timeout time.Duration, port int, logger *slog.Logger) *Prober {
	if logger == nil {
		logger = slog.Default()
	}
	return &Prober{
		cli:      cli,
		interval: interval,
		http:     &http.Client{Timeout: timeout},
		port:     port,
		logger:   logger,
	}
}

// Run ticks RunOnce until ctx is cancelled.
func (p *Prober) Run(ctx context.Context) error {
	t := time.NewTicker(p.interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
			p.RunOnce(ctx)
		}
	}
}

// RunOnce probes every active frontdoor once.
func (p *Prober) RunOnce(ctx context.Context) {
	var list v1alpha1.FrontdoorList
	if err := p.cli.List(ctx, &list); err != nil {
		p.logger.Warn("probe: listing frontdoors", "err", err)
		return
	}
	for i := range list.Items {
		fd := &list.Items[i]
		if !fd.DeletionTimestamp.IsZero() {
			continue
		}
		if fd.Status.Gateway == nil || fd.Status.Gateway.Address == "" {
			continue // not provisioned yet — nothing to probe
		}
		p.probeOne(ctx, fd)
	}
}

func (p *Prober) probeOne(ctx context.Context, fd *v1alpha1.Frontdoor) {
	endpoint := fmt.Sprintf("http://%s:%d%s", fd.Status.Gateway.Address, p.port, HealthPath)

	success := false
	var rtt int64
	var failReason string

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		failReason = fmt.Sprintf("request build: %v", err)
	} else {
		start := time.Now()
		resp, doErr := p.http.Do(req)
		elapsed := time.Since(start)
		switch {
		case doErr != nil:
			failReason = doErr.Error()
		default:
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				success = true
				rtt = elapsed.Milliseconds()
			} else {
				failReason = fmt.Sprintf("status %d", resp.StatusCode)
			}
		}
	}

	previous := int32(0)
	if fd.Status.Probe != nil {
		previous = fd.Status.Probe.ConsecutiveFailures
	}
	failures := int32(0)
	if !success {
		failures = previous + 1 // success resets the counter by design
	}

	key := fd.Namespace + "/" + fd.Name
	if success {
		p.logger.Debug("probe ok", "frontdoor", key, "rttMillis", rtt)
	} else {
		p.logger.Warn("probe failed", "frontdoor", key, "endpoint", endpoint,
			"reason", failReason, "consecutiveFailures", failures)
	}

	now := metav1.Now()
	body := fmt.Sprintf(
		`{"status":{"probe":{"lastProbeTime":"%s","endpoint":"%s","rttMillis":%d,"success":%t,"consecutiveFailures":%d}}}`,
		now.UTC().Format(time.RFC3339), endpoint, rtt, success, failures)

	target := &v1alpha1.Frontdoor{}
	target.SetNamespace(fd.Namespace)
	target.SetName(fd.Name)
	if err := p.cli.Status().Patch(ctx, target, client.RawPatch(types.MergePatchType, []byte(body))); err != nil {
		p.logger.Warn("probe: patch failed", "frontdoor", key, "err", err)
	}
}
