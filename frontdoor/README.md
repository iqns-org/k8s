# k8s — quadra control plane components

Mono repo for the components that manage our cluster's WireGuard-based ingress
control plane.

## Components

| Component | Where it runs | Role |
|---|---|---|
| [`ingress-wg-controller`](cmd/ingress-wg-controller) | in-cluster | Reconciles `Frontdoor` resources: resolves the gateway droplet's public IP, manages ownership-tagged DNS records idempotently, garbage-collects stale records, enforces gateway lifecycle policy (power state / cron schedules, soft & hard disposal), keeps status current. Owns WireGuard mesh provisioning over time. |
| [`ingress-wg-frontdoor`](cmd/ingress-wg-frontdoor) | cloud VPS edge (DigitalOcean today; AWS/GCP/Azure later) | Edge container serving two home pages per domain: **locked** for clients outside the mesh, **unlocked** (redirect or service list) for trusted in-mesh clients. |

Both are driven by the `Frontdoor` CRD ([`api/v1alpha1`](api/v1alpha1)): a
namespaced resource mapping a subdomain/domain to a cloud VPS gateway, with
branding metadata (brand name, caption, color, logo) and an in-mesh redirect
URL. A namespace may hold one or more `Frontdoor` resources — each is an
independent branded front door.

See [docs/architecture.md](docs/architecture.md) for the full design,
including the DNS ownership/cleanup scheme.

## Repository layout

```
.
├── api/v1alpha1/                  # Frontdoor CRD types (shared API package)
├── cmd/
│   ├── ingress-wg-controller/     # in-cluster controller binary
│   └── ingress-wg-frontdoor/      # edge container binary
├── internal/
│   ├── controller/                # Frontdoor reconciler (DNS lifecycle, GC)
│   ├── frontdoor/                 # edge HTTP server + page rendering
│   └── providers/digitalocean/    # DO API client + idempotent DNS manager
├── config/
│   ├── crd/bases/                 # generated CRD manifest
│   ├── rbac/                      # generated controller RBAC role
│   └── samples/                   # example Frontdoor resources
├── docs/architecture.md
└── Makefile
```

## Quick start

Requires Go ≥ 1.23 and (for cluster commands) `kubectl`.

```sh
make build          # builds both binaries into bin/
make test           # runs unit tests (DO API is faked; no live calls)
make manifests      # regenerate CRDs + RBAC from markers (controller-gen)
make generate       # regenerate deepcopy functions

make install-crd    # apply the CRD to your current cluster
make sample         # deploy the example Frontdoor (namespace "quadra")

make run-controller # local controller against KUBECONFIG (needs DO_API_KEY)
make run-frontdoor  # local edge with demo branding on :8080
```

The controller reads DigitalOcean credentials from `DO_API_KEY` — the same
variable used by the scripts in `../gitops`:

```sh
set -a && source ../gitops/.env && set +a
make run-controller            # manages DNS zones from --dns-zones (default quadra.cafe)
```

Optional controller policy flags:

```
--holding-page-address 198.51.100.2    # where soft-deleted frontdoors park
--protected-instances quadra-wg-mesh   # never power-manage or destroy these droplets
```

Then browse `http://localhost:8080` (locked page) or add yourself to the mesh
CIDR list via `-mesh-cidrs` to see the unlocked experience.

## Observability

- **Uplink heartbeat** (edge → cluster): in `--watch` mode the edge stamps
  `status.heartbeat` on each served Frontdoor — check-in time, measured API
  RTT, agent version — every `-heartbeat-interval` (default 30s). Visible
  via the Heartbeat column of `kubectl get fd`. Needs the scoped RBAC in
  `config/rbac/edge-agent.yaml` applied for the edge's identity.
- **Downlink probe** (cluster → edge): the controller polls each active
  frontdoor's `/heartbeat` endpoint (`--probe-interval`, default 30s;
  `--probe-port`, `--probe-timeout`) and records RTT + consecutive failures
  in `status.probe`. Failures don't flip Ready yet (tuning decision).
- **Speed test** (client ↔ gateway): gated suite at `/speedtest` —
  branded page plus `ping`, `download?bytes=N`, `upload` JSON endpoints.
  In-mesh clients only unless `-speedtest-public`.

```sh
make run-frontdoor-watch   # local edge in cluster mode (demo CIDRs, 5s heartbeats)
curl -H "Host: arrakis.quadra.cafe" http://127.0.0.1:8080/speedtest/ping
kubectl get fd -n quadra   # DOMAIN PHASE ADDRESS HEARTBEAT AGE
```

## Conventions

- **Module path**: `quadra.iq/k8s/frontdoor` (per repo path convention).
- **API group**: `quadra.iq` — CRD `frontdoors.quadra.iq`, short name `fd`.
- **DNS zones managed**: configured via `--dns-zones` (default `quadra.cafe`);
  every generated record carries a `_fd.<name>` ownership sidecar so cleanup
  never touches hand-managed records.
- **Gateway lifecycle**: `spec.lifecycle` drives power state (static
  `Running`/`Stopped` or a cron `schedule`) and disposal on delete —
  `onDelete: Soft` (default) parks the A record at the holding page;
  `onDelete: Hard` destroys the droplet unless it is shared with another
  live Frontdoor or listed in `--protected-instances`. See
  [docs/architecture.md §5](docs/architecture.md).
