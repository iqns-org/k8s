# Architecture: WireGuard ingress control plane

Status: draft v2 — DNS lifecycle and gateway lifecycle policy (power
schedules, soft/hard disposal) implemented and verified live against
DigitalOcean; edge cluster-watch mode implemented. WireGuard peer
provisioning and membership verification are still ahead.

## 1. Goal

Give every namespace a branded, internet-reachable front door that knows
whether the caller is inside our WireGuard mesh:

- **Outside the mesh** → locked home page (branding only; signals that access
  requires joining the mesh).
- **Inside the mesh** → unlocked experience: either a redirect to an in-mesh
  URL or a list of in-mesh services.

The same primitives must survive a move from DigitalOcean to other clouds
(AWS, GCP, Azure) without changing the user-facing model.

## 2. Current production shape (from `../gitops`)

- Droplet `quadra-wg-mesh` (region nyc3) hosts the mesh edge today.
- DO-managed DNS zone `quadra.cafe`; A record `arrakis.quadra.cafe` points at
  the droplet (created by `gitops/scripts/do-deploy-dns.sh`).
- Mesh: WireGuard CIDR `10.88.0.0/24`; control-plane peer (`mac00`) at
  `10.88.0.1` (also cluster DNS), droplet at `10.88.0.2`. Topology lives in
  `gitops/config/wireguard.yaml`, rendered into the platform wireguard chart.
- The droplet already runs nginx serving two sites — the prototype of our
  locked/unlocked model:
  - `www/mesh.public` → public front door on `arrakis.quadra.cafe`
  - `www/mesh.private` → internal dashboard on `quadra.lan` / `*.quadra.lan`
- Credentials: `DO_API_KEY` in `gitops/.env` (same variable this repo's
  controller consumes).

This repo supersedes the ad-hoc DNS script with a declarative, Kubernetes-
native loop; the existing scripts remain valid for bootstrap.

## 3. Pieces

```
                        ┌──────────────────────────────┐
                        │        Kubernetes cluster     │
                        │                              │
  Frontdoor CRD ───────►│  ingress-wg-controller        │
  (per namespace,       │   - droplet IP resolution     │
   one or more)         │   - DNS ensure + ownership    │◄──── DO API v2
                        │   - stale-record GC           │      (DO_API_KEY)
                        │   - status/conditions         │
                        └──────┬───────────────────────┘
                               │ WireGuard mesh (10.88.0.0/24)
                               ▼
                 ┌───────────────────────────────┐
                 │  Cloud VPS gateway (DO today) │
                 │  ingress-wg-frontdoor         │
                 │   - serves spec.domain        │
                 │   - locked / unlocked pages   │
                 │   - redirect in-mesh clients  │
                 └───────────────────────────────┘
                               ▲
                               │ HTTPS
                 outside client│        inside-mesh client
                 (locked page)│        (302 → mesh URL)
```

### 3.1 `Frontdoor` CRD (`api/v1alpha1`)

Namespaced, short name `fd`, group `quadra.iq`. One resource = one public
hostname on one gateway.

| Field | Meaning |
|---|---|
| `spec.domain` | Public hostname (wildcards allowed in schema; DNS tagging for wildcards is a TODO — see §4.4). |
| `spec.gateway.provider` | `digitalocean` (enum pre-declares `aws`, `gcp`, `azure`). |
| `spec.gateway.region` | Optional provider region/zone. |
| `spec.gateway.instance` | Droplet **name or numeric ID** (e.g. `quadra-wg-mesh`). |
| `spec.branding.*` | `brandName`, `caption`, `color` (hex), `logoURL` — page theme inputs. |
| `spec.mesh.redirectURL` | In-mesh URL trusted clients get redirected to; empty → unlocked page lists services. |
| `status.phase` | `Pending` / `Active` / `Degraded`. |
| `status.conditions` | `Ready` with reasons `Active`, `ZoneUnmanaged`, `GatewayLookupFailed`, `DNSProvisionFailed`. |
| `status.gateway.address` / `.ip` | Public hostname and resolved droplet IPv4. |

Validation lives in schema markers (domain pattern incl. wildcards, hex
color, http(s) URLs, provider enum) so bad config fails at admission.
`kubectl get fd` shows Domain / Phase / Address / Age via print columns.

### 3.2 `ingress-wg-controller` (in-cluster)

Per-Frontdoor reconcile (implemented for the DNS lifecycle):

1. **Finalizer** `frontdoor.quadra.iq/dns` added so deletion is deterministic.
2. **Zone resolution** — longest suffix match of `spec.domain` against
   `--dns-zones` (default `quadra.cafe`). Domains outside managed zones get
   `Ready=False (ZoneUnmanaged)` and are left alone.
3. **Gateway resolution** — droplet looked up by name or ID via the DO API;
   public IPv4 extracted.
4. **DNS ensure** (§4) — idempotent A record + ownership sidecar.
5. **GC sweep** — every managed zone is swept for owned pairs whose
   Frontdoor is gone or moved domains (§4.3).
6. **Status** — phase/conditions/observedGeneration/gateway address+IP.
   Errors mark `Degraded` with the failing reason and return for backoff
   retry; healthy reconciles requeue every 5 min for drift correction.

Still ahead: WireGuard peer provisioning (mesh keys/config publication) and
edge config delivery hardening (§6).

### 3.3 `ingress-wg-frontdoor` (edge container)

Small Go HTTP server per gateway host (one process can serve several
Frontdoors — keyed by `Host` header):

- `/` decides locked vs unlocked per request (§6); locked renders the
  branding template, unlocked either 302s to `mesh.redirectURL` or shows the
  unlocked page.
- `/healthz` for probes.
- Currently configured via flags; target state: the edge joins the mesh and
  watches its `Frontdoor` objects (scoped service account) so config changes
  propagate without restarts. Flag-based config remains for bring-up/dev.
- Today's nginx portal (`gitops/www/mesh.public|private`) proves the two-page
  model; this binary replaces it with CRD-driven rendering. TLS terminates at
  the edge/reverse proxy initially; ACME on the edge is a possible later step.

### 3.4 Multi-cloud gateway abstraction

`internal/providers/digitalocean` holds the concrete DO implementation
(API client + DNS manager). Future providers (`aws`, `gcp`, `azure`) follow
the same shape behind the controller's `dnsBackend` interface (consumer-side
interface in `internal/controller`), so nothing above that layer changes when
providers are added.

## 4. DNS ownership & cleanup

### 4.1 Why sidecar TXT records

The DO API's record `tag` field is **CAA-only** (valid values `issue`,
`issuewild`, `iodef`) — there is no native per-record metadata channel for A
records. So ownership is encoded in a paired TXT record:

```
A     arrakis          45.55.x.x        TTL 300
TXT   _fd.arrakis      "quadra-frontdoor/v1 ns=quadra name=mesh-gateway domain=arrakis.quadra.cafe"
```

Properties this buys us:

- **Cleanup safety**: GC and delete paths only ever touch records whose
  sidecar parses with our marker *and* matches the expected owner. Hand-made
  or foreign records are never modified.
- **Adoption**: the currently hand-created `arrakis` record has no sidecar;
  the first reconcile of a matching Frontdoor adopts it (A left untouched if
  the IP agrees, sidecar created). No migration needed.
- **Versioning**: the `v1` marker lets the payload format evolve; unparsable
  payloads are treated as foreign.

### 4.2 Idempotency contract (matches `do-deploy-dns.sh` semantics)

| Situation | Result |
|---|---|
| No A record | create (TTL from `--dns-ttl`, default 300) |
| A record exists, IP drifted | update in place (same record ID) |
| A record exists, IP matches | no write |
| Sidecar missing | create (adoption) |
| Sidecar payload drifted (owner/domain moved) | update in place |
| Everything matches | zero writes — verified in unit tests |

Deletes are idempotent too: deleting an absent record is a no-op, and
repeated reconciles converge without API churn.

### 4.3 Stale-record GC

Two complementary paths remove old records:

1. **Finalizer path** (deterministic): deleting a Frontdoor removes its owned
   pair before the CR is released. If cleanup fails, deletion blocks and
   retries — records never orphan silently.
2. **Sweep path** (safety net): after each successful reconcile, every
   managed zone is listed; owned pairs whose `ns/name|domain` key is absent
   from the live Frontdoor set (or whose CR is being deleted) are removed.
   This catches records orphaned by crashes, manual CR deletes with
   force/finalizer stripping, or domains edited onto a new hostname.

The active-set key includes the domain, so moving a Frontdoor to a new domain
sweeps its old pair on the next reconcile.

### 4.4 Known limitations

- **Wildcard domains** (`*.acme.quadra.cafe`): allowed by the schema, but
  sidecar naming for wildcard records is unverified against the DO API and
  explicitly rejected until tested. Tracked in the roadmap.
- **Apex domains**: rejected with a clear error (sidecar naming would clash
  with `_fd.@`); front doors are subdomains by design.
- Multiple A records for one name (round-robin): only the first is managed.

## 5. Gateway lifecycle & disposal

Frontdoors declare runtime and disposal policy via `spec.lifecycle`:

| Field | Values | Meaning |
|---|---|---|
| `state` | `Running` (default) / `Stopped` | Desired droplet power state; the reconciler converges via DO power actions (`poweron`/`poweroff`). DNS keeps pointing at the gateway while stopped — service resumes on power-on. |
| `schedule` | `{start, stop, timezone?}` | Five-field cron pair (IANA timezone, default UTC) driving power transitions: the last-fired Start/Stop boundary decides the expected state; simultaneous fires favor Running. Reconciles requeue on the next boundary. |
| `onDelete` | `Soft` (default) / `Hard` | Disposal semantics when the Frontdoor is removed (§5.1/§5.2). |

### 5.1 Soft delete (park)

The A record is re-pointed at the controller's `--holding-page-address`
(a generic holding page: the domain stays visible, no ingress droplet behind
it) and the sidecar TXT is re-tagged `quadra-holding/v1 …`. Holding-marked
pairs are deliberately invisible to GC — they persist until an operator
reuses the domain (a Frontdoor with the same owner+domain re-tags it back
through Ensure) or the records are removed manually. With no holding address
configured, soft delete falls back to plain record removal (logged).

### 5.2 Hard delete

Destroys the gateway droplet and removes the owned record pair. Two guards
skip destruction (the records are still removed):

- **Shared instance**: another live Frontdoor references the same
  provider+instance. The usage check fails closed (listing errors ⇒ assume
  shared).
- **Protected instances**: `--protected-instances` (comma-separated) — for
  droplets coupled to infrastructure the CRD model does not yet own (e.g.
  `quadra-wg-mesh`, which also hosts the WireGuard endpoint and the portal).

Protection extends to power convergence: protected instances are never
powered on/off by the controller either; status just reports the observed
state.

### 5.3 IP churn

Redeploys that change a droplet's IPv4 converge automatically: every
reconcile re-resolves the gateway and updates the A record on drift
(staleness bounded by the record TTL; lower `--dns-ttl` for faster
propagation). Exercised live against the real DO API: adoption, converge,
update (park), and finalizer removal.

### 5.4 Open questions

- **Billing**: verify whether DO actually reduces charges for powered-off
  droplets; if not, cost-control schedules may need a snapshot-and-destroy
  pattern instead of stop/start.
- **Mesh coupling**: until WireGuard peers/gateways are first-class
  resources, hard delete relies on the guards above rather than dependency
  analysis.

## 6. Mesh-membership detection (open design point)

Current scaffold uses source CIDRs (`-mesh-cidrs`) as an interim signal.
Target model: identify clients by **WireGuard peer identity** — the public key
presented during the handshake — because NAT makes source IPs unreliable:

- The controller provisions each member's keypair and publishes public keys
  (+ allowed IPs) to the relevant gateways; topology mirrors
  `gitops/config/wireguard.yaml` (mesh `10.88.0.0/24`).
- The edge checks the handshake identity (userspace `wireguard-go`, or WG
  terminated on the host with peer info exposed locally).
- Fallback for shared-NAT offices: explicitly listed CIDRs or a second factor.

**Decision needed**: where the trusted-peer list lives (pushed config vs.
dedicated CR field vs. secrets) and how the edge authenticates handshake
identity to userspace. Main open question before mesh provisioning lands.

## 7. Security considerations

- Private keys never leave the cluster/VPS they're minted on; the controller
  stores them in Secrets and distributes only public keys.
- `DO_API_KEY` comes from the environment (gitops `.env` convention); never
  committed. Controller RBAC is generated from markers (`config/rbac`).
- The edge's Kubernetes credentials (once it watches CRDs) must be scoped to
  its own namespace(s) and read-only.
- Locked page must not leak in-mesh topology (no service lists, no internal
  URLs) — templates comply today; keep it that way.
- Cleanup operations are sidecar-gated (§4.1), so automation cannot damage
  records it doesn't own.
- `redirectURL` is admin-supplied via CR; scheme-validated (`https?://`).
  Consider an allowlist of in-mesh suffixes if the CR API widens beyond
  cluster admins.

## 8. Roadmap

1. ~~DNS lifecycle~~ done: ensure/adopt/update/GC + finalizers (DO), verified
   live.
2. ~~Gateway lifecycle policy~~ done: power-state convergence, cron
   schedules, soft (park) / hard disposal with sharing + protection guards;
   billing verification pending (§5.4).
3. Decide and implement mesh-membership handshake verification (§6).
4. WireGuard peer provisioning in the controller (publish keys/config; retire
   manual `wg-keys.py` flow).
5. Config delivery hardening: edge watch mode is implemented; still needed —
   scoped service account for the edge and a reachable API path from the
   gateway (mesh or exposed endpoint).
6. Dockerfiles + image build/release for both components; replace the nginx
   portal with the edge container.
7. Wildcard-domain DNS tagging support (verify DO API behavior first).
8. AWS/GCP/Azure adapters behind the same interfaces.
9. Unlocked-page service discovery (list in-mesh services dynamically).
