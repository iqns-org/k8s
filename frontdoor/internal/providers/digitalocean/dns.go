package digitalocean

import (
	"context"
	"fmt"
	"strings"
)

const (
	// DefaultTTL is the TTL (seconds) applied to records we create when the
	// caller does not specify one. Matches gitops/scripts/do-deploy-dns.sh.
	DefaultTTL = 300

	// ownerMarker prefixes sidecar TXT payloads identifying quadra frontdoor
	// records. Cleanup only ever touches records carrying this marker.
	ownerMarker = "quadra-frontdoor/v1"

	// holdingMarker prefixes sidecar TXT payloads of intentionally parked
	// (soft-deleted) records. GC treats them as foreign-by-design: they are
	// deliberate holding-page pointers, not orphans.
	holdingMarker = "quadra-holding/v1"

	// txtPrefix is the zone-relative name prefix of the ownership sidecar:
	// the A record "arrakis" gets its sidecar at "_fd.arrakis".
	txtPrefix = "_fd."
)

// Owner identifies the Frontdoor resource that owns a DNS record pair.
type Owner struct {
	Namespace string
	Name      string
}

// OwnershipKey builds the canonical key used to decide whether an owned
// record pair is still backed by a live Frontdoor (namespace/name plus the
// domain the sidecar claims, lower-cased).
func OwnershipKey(owner Owner, domain string) string {
	return owner.Namespace + "/" + owner.Name + "|" + strings.ToLower(strings.TrimSpace(domain))
}

// EncodeOwner renders the sidecar TXT payload for an owner+domain pair.
func EncodeOwner(owner Owner, domain string) string {
	return fmt.Sprintf("%s ns=%s name=%s domain=%s", ownerMarker, owner.Namespace, owner.Name, domain)
}

// EncodeHolding renders the sidecar TXT payload of a parked (soft-deleted)
// record. Distinct from EncodeOwner so GC never sweeps deliberate holdings.
func EncodeHolding(owner Owner, domain string) string {
	return fmt.Sprintf("%s ns=%s name=%s domain=%s", holdingMarker, owner.Namespace, owner.Name, domain)
}

// ParseOwner decodes a sidecar TXT payload. ok is false for payloads that are
// not ours, so cleanup never touches foreign records.
func ParseOwner(data string) (owner Owner, domain string, ok bool) {
	fields := strings.Fields(data)
	if len(fields) == 0 || fields[0] != ownerMarker {
		return Owner{}, "", false
	}
	kv := map[string]string{}
	for _, f := range fields[1:] {
		if k, v, found := strings.Cut(f, "="); found {
			kv[k] = v
		}
	}
	ns, name, dom := kv["ns"], kv["name"], kv["domain"]
	if ns == "" || name == "" || dom == "" {
		return Owner{}, "", false
	}
	return Owner{Namespace: ns, Name: name}, dom, true
}

// EnsureResult describes what Ensure did, for logging and status messages.
type EnsureResult struct {
	ARecordID int
	AAction   string // created | updated | unchanged
	TXTAction string // created | updated | unchanged
}

// Manager performs idempotent DNS operations for frontdoor records.
type Manager struct {
	client *Client
	ttl    int
}

// NewManager builds a DNS manager. ttl <= 0 selects DefaultTTL.
func NewManager(client *Client, ttl int) *Manager {
	if ttl <= 0 {
		ttl = DefaultTTL
	}
	return &Manager{client: client, ttl: ttl}
}

// ResolveGatewayIP resolves the public IPv4 of the gateway droplet.
func (m *Manager) ResolveGatewayIP(ctx context.Context, instance string) (string, error) {
	return m.client.ResolveDropletIP(ctx, instance)
}

// ResolveGateway resolves the gateway droplet's identity, power status, and
// public IP.
func (m *Manager) ResolveGateway(ctx context.Context, instance string) (DropletInfo, error) {
	return m.client.ResolveGateway(ctx, instance)
}

// relativeName converts an FQDN to its zone-relative record name.
func relativeName(fqdn, zone string) (string, error) {
	fqdn = strings.ToLower(strings.TrimSpace(fqdn))
	zone = strings.ToLower(strings.TrimSpace(zone))
	if !strings.HasSuffix(fqdn, "."+zone) {
		return "", fmt.Errorf("digitalocean: domain %q is not in zone %q", fqdn, zone)
	}
	rel := strings.TrimSuffix(fqdn, "."+zone)
	if rel == "" {
		return "", fmt.Errorf("digitalocean: apex domains are not supported (got %q)", fqdn)
	}
	return rel, nil
}

// txtNameFor derives the sidecar TXT record name for a relative record name.
func txtNameFor(rel string) (string, error) {
	if strings.Contains(rel, "*") {
		return "", fmt.Errorf("digitalocean: wildcard domains are not supported yet (record %q)", rel)
	}
	return txtPrefix + rel, nil
}

// Ensure idempotently points fqdn at ip and attaches the ownership sidecar:
//
//   - the A record is created if missing, updated if the IP drifted, and left
//     untouched otherwise (including pre-existing records, which are adopted),
//   - the sidecar TXT is created if missing and updated if its payload drifted.
//
// Repeated calls with the same inputs perform no writes.
func (m *Manager) Ensure(ctx context.Context, zone, fqdn, ip string, owner Owner) (EnsureResult, error) {
	var res EnsureResult
	rel, err := relativeName(fqdn, zone)
	if err != nil {
		return res, err
	}
	txtRel, err := txtNameFor(rel)
	if err != nil {
		return res, err
	}

	records, err := m.client.ListRecords(ctx, zone)
	if err != nil {
		return res, err
	}

	// A record.
	aSpec := RecordSpec{Type: "A", Name: rel, Data: ip, TTL: m.ttl}
	switch existing := findRecord(records, "A", rel); {
	case existing == nil:
		created, err := m.client.CreateRecord(ctx, zone, aSpec)
		if err != nil {
			return res, fmt.Errorf("creating A record %s: %w", fqdn, err)
		}
		res.ARecordID, res.AAction = created.ID, "created"
	case existing.Data != ip:
		if _, err := m.client.UpdateRecord(ctx, zone, existing.ID, aSpec); err != nil {
			return res, fmt.Errorf("updating A record %s: %w", fqdn, err)
		}
		res.ARecordID, res.AAction = existing.ID, "updated"
	default:
		res.ARecordID, res.AAction = existing.ID, "unchanged"
	}

	// Ownership sidecar.
	txtSpec := RecordSpec{Type: "TXT", Name: txtRel, Data: EncodeOwner(owner, fqdn), TTL: m.ttl}
	switch existing := findRecord(records, "TXT", txtRel); {
	case existing == nil:
		if _, err := m.client.CreateRecord(ctx, zone, txtSpec); err != nil {
			return res, fmt.Errorf("creating ownership TXT for %s: %w", fqdn, err)
		}
		res.TXTAction = "created"
	case existing.Data != txtSpec.Data:
		if _, err := m.client.UpdateRecord(ctx, zone, existing.ID, txtSpec); err != nil {
			return res, fmt.Errorf("updating ownership TXT for %s: %w", fqdn, err)
		}
		res.TXTAction = "updated"
	default:
		res.TXTAction = "unchanged"
	}
	return res, nil
}

// DeleteOwned removes the A record and ownership sidecar for fqdn, but only
// when the sidecar proves the pair belongs to owner. Without a matching
// sidecar the pair is left alone (it may be hand-managed). Returns whether
// anything was deleted.
func (m *Manager) DeleteOwned(ctx context.Context, zone, fqdn string, owner Owner) (bool, error) {
	rel, err := relativeName(fqdn, zone)
	if err != nil {
		return false, err
	}
	txtRel, err := txtNameFor(rel)
	if err != nil {
		return false, err
	}

	records, err := m.client.ListRecords(ctx, zone)
	if err != nil {
		return false, err
	}

	txt := findRecord(records, "TXT", txtRel)
	if txt == nil {
		return false, nil // unmanaged: refuse to touch
	}
	parsedOwner, _, ok := ParseOwner(txt.Data)
	if !ok || parsedOwner != owner {
		return false, nil // owned by someone else (or corrupt): refuse
	}

	if a := findRecord(records, "A", rel); a != nil {
		if err := m.client.DeleteRecord(ctx, zone, a.ID); err != nil {
			return false, fmt.Errorf("deleting A record %s: %w", fqdn, err)
		}
	}
	if err := m.client.DeleteRecord(ctx, zone, txt.ID); err != nil {
		return false, fmt.Errorf("deleting ownership TXT %s: %w", txtRel, err)
	}
	return true, nil
}

// GCStale deletes owned record pairs in the zone whose Frontdoor no longer
// exists or has moved to another domain. active maps OwnershipKey -> true.
// Records without a parsable sidecar are never touched. Returns
// human-readable descriptors of what was deleted.
func (m *Manager) GCStale(ctx context.Context, zone string, active map[string]bool) ([]string, error) {
	records, err := m.client.ListRecords(ctx, zone)
	if err != nil {
		return nil, err
	}

	var deleted []string
	for _, rec := range records {
		if rec.Type != "TXT" || !strings.HasPrefix(rec.Name, txtPrefix) {
			continue
		}
		owner, domain, ok := ParseOwner(rec.Data)
		if !ok {
			continue
		}
		if active[OwnershipKey(owner, domain)] {
			continue
		}

		rel := strings.TrimPrefix(rec.Name, txtPrefix)
		var descs []string
		if a := findRecord(records, "A", rel); a != nil {
			if err := m.client.DeleteRecord(ctx, zone, a.ID); err != nil {
				return deleted, fmt.Errorf("gc: deleting stale A record %s: %w", rel, err)
			}
			descs = append(descs, fmt.Sprintf("A %s.%s", rel, zone))
		}
		if err := m.client.DeleteRecord(ctx, zone, rec.ID); err != nil {
			return deleted, fmt.Errorf("gc: deleting stale TXT %s: %w", rec.Name, err)
		}
		descs = append(descs, "TXT "+rec.Name)
		deleted = append(deleted, strings.Join(descs, ", "))
	}
	return deleted, nil
}

func findRecord(records []Record, typ, name string) *Record {
	for i := range records {
		if records[i].Type == typ && records[i].Name == name {
			return &records[i]
		}
	}
	return nil
}

// ParkOwned re-points a soft-deleted frontdoor's A record at holdingIP and
// re-tags the sidecar with the holding marker. Like DeleteOwned, it only
// acts when the existing sidecar proves ownership; without a matching
// sidecar the pair is left alone. Returns whether anything was parked.
func (m *Manager) ParkOwned(ctx context.Context, zone, fqdn, holdingIP string, owner Owner) (bool, error) {
	rel, err := relativeName(fqdn, zone)
	if err != nil {
		return false, err
	}
	txtRel, err := txtNameFor(rel)
	if err != nil {
		return false, err
	}

	records, err := m.client.ListRecords(ctx, zone)
	if err != nil {
		return false, err
	}

	txt := findRecord(records, "TXT", txtRel)
	if txt == nil {
		return false, nil // unmanaged: refuse to touch
	}
	parsedOwner, _, ok := ParseOwner(txt.Data)
	if !ok || parsedOwner != owner {
		return false, nil // owned by someone else (or corrupt): refuse
	}

	aSpec := RecordSpec{Type: "A", Name: rel, Data: holdingIP, TTL: m.ttl}
	if a := findRecord(records, "A", rel); a != nil {
		if _, err := m.client.UpdateRecord(ctx, zone, a.ID, aSpec); err != nil {
			return false, fmt.Errorf("parking A record %s: %w", fqdn, err)
		}
	} else {
		if _, err := m.client.CreateRecord(ctx, zone, aSpec); err != nil {
			return false, fmt.Errorf("parking A record %s: %w", fqdn, err)
		}
	}

	heldSpec := RecordSpec{Type: "TXT", Name: txtRel, Data: EncodeHolding(owner, fqdn), TTL: m.ttl}
	if txt.Data != heldSpec.Data {
		if _, err := m.client.UpdateRecord(ctx, zone, txt.ID, heldSpec); err != nil {
			return false, fmt.Errorf("tagging holding sidecar %s: %w", txtRel, err)
		}
	}
	return true, nil
}

// EnsurePowerState converges a droplet's power state toward want
// ("Running" or "Stopped") using DO power actions. It returns the action
// taken ("" when already converged) and the observed post-action status.
func (m *Manager) EnsurePowerState(ctx context.Context, instance, want string) (action string, observed string, err error) {
	info, err := m.client.ResolveGateway(ctx, instance)
	if err != nil {
		return "", "", err
	}

	target := strings.ToLower(strings.TrimSpace(want))
	if target == "" {
		target = "running"
	}

	var wantAction string
	switch target {
	case "running":
		if info.Status == "off" {
			wantAction = DropletActionPowerOn
		} else if info.Status != "active" && info.Status != "new" {
			return "", info.Status, fmt.Errorf("digitalocean: droplet %d (%s) in transitional state %q", info.ID, info.Name, info.Status)
		}
	case "stopped":
		if info.Status == "active" || info.Status == "new" {
			wantAction = DropletActionPowerOff
		} else if info.Status != "off" {
			return "", info.Status, fmt.Errorf("digitalocean: droplet %d (%s) in transitional state %q", info.ID, info.Name, info.Status)
		}
	default:
		return "", "", fmt.Errorf("digitalocean: invalid desired power state %q", want)
	}

	if wantAction != "" {
		if err := m.client.RunDropletAction(ctx, info.ID, wantAction); err != nil {
			return "", "", fmt.Errorf("running droplet action %s: %w", wantAction, err)
		}
		action = wantAction
		// Re-resolve once after acting so the reported state is real.
		updated, err := m.client.ResolveGateway(ctx, instance)
		if err != nil {
			return action, "", fmt.Errorf("re-resolving droplet after %s: %w", wantAction, err)
		}
		return action, updated.Status, nil
	}
	return "", info.Status, nil
}

// DestroyGateway destroys the droplet backing instance. An already-absent
// droplet is treated as destroyed (idempotent disposal). Callers are
// responsible for sharing/ownership guards before invoking this.
func (m *Manager) DestroyGateway(ctx context.Context, instance string) error {
	info, err := m.client.ResolveGateway(ctx, instance)
	if err != nil {
		if IsNotFound(err) {
			return nil // already destroyed
		}
		return err
	}
	if err := m.client.DeleteDroplet(ctx, info.ID); err != nil {
		return fmt.Errorf("destroying droplet %d (%s): %w", info.ID, info.Name, err)
	}
	return nil
}
