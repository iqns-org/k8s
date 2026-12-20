package digitalocean

import (
	"context"
	"testing"
)

const testZone = "quadra.cafe"

var testOwner = Owner{Namespace: "quadra", Name: "mesh-gateway"}

func TestEnsureCreatesBothRecords(t *testing.T) {
	ctx := context.Background()
	f := newFakeDO(t)
	m := NewManager(f.client(t), 0)

	res, err := m.Ensure(ctx, testZone, "arrakis.quadra.cafe", "45.55.178.201", testOwner)
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if res.AAction != "created" || res.TXTAction != "created" {
		t.Fatalf("actions = (%s, %s), want (created, created)", res.AAction, res.TXTAction)
	}

	records := f.snapshot(t)
	a := find(records, "A", "arrakis")
	if a == nil || a.Data != "45.55.178.201" || a.TTL != DefaultTTL {
		t.Fatalf("A record wrong: %+v", a)
	}
	txt := find(records, "TXT", "_fd.arrakis")
	if txt == nil {
		t.Fatal("ownership sidecar TXT missing")
	}
	owner, domain, ok := ParseOwner(txt.Data)
	if !ok || owner != testOwner || domain != "arrakis.quadra.cafe" {
		t.Errorf("sidecar payload wrong: %q (ok=%v owner=%+v domain=%q)", txt.Data, ok, owner, domain)
	}
}

func TestEnsureIsIdempotent(t *testing.T) {
	ctx := context.Background()
	f := newFakeDO(t)
	m := NewManager(f.client(t), 0)

	if _, err := m.Ensure(ctx, testZone, "arrakis.quadra.cafe", "45.55.178.201", testOwner); err != nil {
		t.Fatalf("first Ensure: %v", err)
	}
	posts, puts := f.posts, f.puts

	res, err := m.Ensure(ctx, testZone, "arrakis.quadra.cafe", "45.55.178.201", testOwner)
	if err != nil {
		t.Fatalf("second Ensure: %v", err)
	}
	if res.AAction != "unchanged" || res.TXTAction != "unchanged" {
		t.Errorf("actions = (%s, %s), want (unchanged, unchanged)", res.AAction, res.TXTAction)
	}
	if f.posts != posts || f.puts != puts {
		t.Errorf("second Ensure wrote: posts %d->%d puts %d->%d", posts, f.posts, puts, f.puts)
	}
}

func TestEnsureUpdatesDriftedRecordAndAdopts(t *testing.T) {
	ctx := context.Background()
	f := newFakeDO(t)
	m := NewManager(f.client(t), 0)

	// Simulate the pre-existing hand-made record: correct IP, no sidecar yet.
	f.seed(t, Record{Type: "A", Name: "arrakis", Data: "45.55.178.201", TTL: 300})

	res, err := m.Ensure(ctx, testZone, "arrakis.quadra.cafe", "45.55.178.201", testOwner)
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if res.AAction != "unchanged" {
		t.Errorf("A action = %s, want unchanged (pre-existing record adopted as-is)", res.AAction)
	}
	if res.TXTAction != "created" {
		t.Errorf("TXT action = %s, want created (adoption tags the record)", res.TXTAction)
	}

	// Now drift the IP and re-ensure: A gets updated, sidecar stays put.
	f.mu.Lock()
	for id, rec := range f.records {
		if rec.Type == "A" {
			rec.Data = "198.51.100.7"
			f.records[id] = rec
		}
	}
	f.mu.Unlock()

	res, err = m.Ensure(ctx, testZone, "arrakis.quadra.cafe", "203.0.113.99", testOwner)
	if err != nil {
		t.Fatalf("second Ensure: %v", err)
	}
	if res.AAction != "updated" || res.TXTAction != "unchanged" {
		t.Errorf("actions = (%s, %s), want (updated, unchanged)", res.AAction, res.TXTAction)
	}
	a := find(f.snapshot(t), "A", "arrakis")
	if a == nil || a.Data != "203.0.113.99" {
		t.Errorf("A record not updated: %+v", a)
	}
}

func TestEnsureRejectsDomainOutsideZone(t *testing.T) {
	f := newFakeDO(t)
	m := NewManager(f.client(t), 0)

	if _, err := m.Ensure(context.Background(), testZone, "acme.example.org", "1.2.3.4", testOwner); err == nil {
		t.Fatal("expected error for domain outside zone")
	}
}

func TestEnsureRejectsWildcardForNow(t *testing.T) {
	f := newFakeDO(t)
	m := NewManager(f.client(t), 0)

	if _, err := m.Ensure(context.Background(), testZone, "*.acme.quadra.cafe", "1.2.3.4", testOwner); err == nil {
		t.Fatal("expected error for wildcard domain")
	}
}

func TestDeleteOwnedRefusesWithoutSidecar(t *testing.T) {
	ctx := context.Background()
	f := newFakeDO(t)
	m := NewManager(f.client(t), 0)

	f.seed(t, Record{Type: "A", Name: "arrakis", Data: "45.55.178.201", TTL: 300})

	deleted, err := m.DeleteOwned(ctx, testZone, "arrakis.quadra.cafe", testOwner)
	if err != nil {
		t.Fatalf("DeleteOwned: %v", err)
	}
	if deleted {
		t.Error("reported deletion without sidecar proof")
	}
	if find(f.snapshot(t), "A", "arrakis") == nil {
		t.Error("unmanaged A record was deleted")
	}
}

func TestDeleteOwnedRefusesForeignOwner(t *testing.T) {
	ctx := context.Background()
	f := newFakeDO(t)
	m := NewManager(f.client(t), 0)

	other := Owner{Namespace: "someone", Name: "else"}
	f.seed(t, Record{Type: "A", Name: "arrakis", Data: "45.55.178.201", TTL: 300})
	f.seed(t, Record{Type: "TXT", Name: "_fd.arrakis", Data: EncodeOwner(other, "arrakis.quadra.cafe"), TTL: 300})

	deleted, err := m.DeleteOwned(ctx, testZone, "arrakis.quadra.cafe", testOwner)
	if err != nil {
		t.Fatalf("DeleteOwned: %v", err)
	}
	if deleted {
		t.Error("deleted a pair owned by someone else")
	}
	if len(f.snapshot(t)) != 2 {
		t.Error("foreign records were modified")
	}
}

func TestDeleteOwnedRemovesPairWhenProven(t *testing.T) {
	ctx := context.Background()
	f := newFakeDO(t)
	m := NewManager(f.client(t), 0)

	if _, err := m.Ensure(ctx, testZone, "arrakis.quadra.cafe", "45.55.178.201", testOwner); err != nil {
		t.Fatalf("Ensure: %v", err)
	}

	deleted, err := m.DeleteOwned(ctx, testZone, "arrakis.quadra.cafe", testOwner)
	if err != nil {
		t.Fatalf("DeleteOwned: %v", err)
	}
	if !deleted {
		t.Fatal("expected deletion of owned pair")
	}
	if len(f.snapshot(t)) != 0 {
		t.Errorf("records remain after delete: %+v", f.snapshot(t))
	}
}

func TestGCStaleRemovesOnlyOrphanedPairs(t *testing.T) {
	ctx := context.Background()
	f := newFakeDO(t)
	m := NewManager(f.client(t), 0)

	// Live frontdoor: stays.
	if _, err := m.Ensure(ctx, testZone, "live.quadra.cafe", "10.0.0.1", Owner{Namespace: "quadra", Name: "live"}); err != nil {
		t.Fatalf("Ensure live: %v", err)
	}
	// Orphaned frontdoor (CR gone): must be swept.
	if _, err := m.Ensure(ctx, testZone, "old.quadra.cafe", "10.0.0.2", Owner{Namespace: "quadra", Name: "old"}); err != nil {
		t.Fatalf("Ensure old: %v", err)
	}
	// Foreign records: never touched, sidecar or not.
	f.seed(t, Record{Type: "TXT", Name: "_fd.shop", Data: "other-tool/v1 ns=x name=y", TTL: 300})
	f.seed(t, Record{Type: "A", Name: "shop", Data: "10.0.0.9", TTL: 300})

	active := map[string]bool{
		OwnershipKey(Owner{Namespace: "quadra", Name: "live"}, "live.quadra.cafe"): true,
	}

	deleted, err := m.GCStale(ctx, testZone, active)
	if err != nil {
		t.Fatalf("GCStale: %v", err)
	}
	if len(deleted) != 1 {
		t.Fatalf("deleted %d descriptors, want 1: %v", len(deleted), deleted)
	}

	records := f.snapshot(t)
	if find(records, "A", "live") == nil || find(records, "TXT", "_fd.live") == nil {
		t.Error("live pair was removed")
	}
	if find(records, "A", "old") != nil || find(records, "TXT", "_fd.old") != nil {
		t.Error("orphaned pair survived GC")
	}
	if find(records, "A", "shop") == nil || find(records, "TXT", "_fd.shop") == nil {
		t.Error("foreign records were touched")
	}
}

func TestParkOwnedRepointsAndRetags(t *testing.T) {
	ctx := context.Background()
	f := newFakeDO(t)
	m := NewManager(f.client(t), 0)

	if _, err := m.Ensure(ctx, testZone, "arrakis.quadra.cafe", "45.55.178.201", testOwner); err != nil {
		t.Fatalf("Ensure: %v", err)
	}

	parked, err := m.ParkOwned(ctx, testZone, "arrakis.quadra.cafe", "192.0.2.1", testOwner)
	if err != nil {
		t.Fatalf("ParkOwned: %v", err)
	}
	if !parked {
		t.Fatal("expected owned pair to be parked")
	}

	records := f.snapshot(t)
	a := find(records, "A", "arrakis")
	if a == nil || a.Data != "192.0.2.1" {
		t.Errorf("A record not re-pointed at holding page: %+v", a)
	}
	txt := find(records, "TXT", "_fd.arrakis")
	if txt == nil {
		t.Fatal("sidecar vanished")
	}
	if txt.Data != EncodeHolding(testOwner, "arrakis.quadra.cafe") {
		t.Errorf("sidecar not retagged: %q", txt.Data)
	}
	if _, _, ok := ParseOwner(txt.Data); ok {
		t.Error("holding marker must not parse as an active frontdoor owner")
	}

	// Re-parking an already-held pair is a no-op (sidecar no longer proves
	// active ownership).
	parked, err = m.ParkOwned(ctx, testZone, "arrakis.quadra.cafe", "192.0.2.1", testOwner)
	if err != nil {
		t.Fatalf("second ParkOwned: %v", err)
	}
	if parked {
		t.Error("second park should report nothing to do")
	}
}

func TestParkOwnedRefusesForeignOrMissing(t *testing.T) {
	ctx := context.Background()
	f := newFakeDO(t)
	m := NewManager(f.client(t), 0)

	// No sidecar at all.
	f.seed(t, Record{Type: "A", Name: "arrakis", Data: "45.55.178.201", TTL: 300})
	parked, err := m.ParkOwned(ctx, testZone, "arrakis.quadra.cafe", "192.0.2.1", testOwner)
	if err != nil || parked {
		t.Errorf("park without sidecar = (%v, %v), want (false, nil)", parked, err)
	}

	// Sidecar belongs to someone else.
	other := Owner{Namespace: "someone", Name: "else"}
	f.seed(t, Record{Type: "TXT", Name: "_fd.other", Data: EncodeOwner(other, "other.quadra.cafe"), TTL: 300})
	f.seed(t, Record{Type: "A", Name: "other", Data: "10.0.0.5", TTL: 300})
	parked, err = m.ParkOwned(ctx, testZone, "other.quadra.cafe", "192.0.2.1", testOwner)
	if err != nil || parked {
		t.Errorf("park of foreign pair = (%v, %v), want (false, nil)", parked, err)
	}
	if a := find(f.snapshot(t), "A", "other"); a == nil || a.Data != "10.0.0.5" {
		t.Error("foreign A record was modified")
	}
}

func TestGCIgnoresHoldingMarkedPairs(t *testing.T) {
	ctx := context.Background()
	f := newFakeDO(t)
	m := NewManager(f.client(t), 0)

	held := Owner{Namespace: "quadra", Name: "gone-soft"}
	f.seed(t, Record{Type: "A", Name: "held", Data: "192.0.2.1", TTL: 300})
	f.seed(t, Record{Type: "TXT", Name: "_fd.held", Data: EncodeHolding(held, "held.quadra.cafe"), TTL: 300})

	deleted, err := m.GCStale(ctx, testZone, map[string]bool{}) // nothing active
	if err != nil {
		t.Fatalf("GCStale: %v", err)
	}
	if len(deleted) != 0 {
		t.Errorf("holding-marked pair was swept: %v", deleted)
	}
	if len(f.snapshot(t)) != 2 {
		t.Error("holding records must survive GC by design")
	}
}

func TestEnsurePowerStateCycle(t *testing.T) {
	ctx := context.Background()
	f := newFakeDO(t)
	f.seedDroplet(7, "gw", "203.0.113.5")
	m := NewManager(f.client(t), 0)

	action, observed, err := m.EnsurePowerState(ctx, "gw", "Stopped")
	if err != nil {
		t.Fatalf("stop: %v", err)
	}
	if action != DropletActionPowerOff || observed != "off" {
		t.Errorf("stop result = (%q, %q), want (poweroff, off)", action, observed)
	}

	// Converged: no action.
	action, observed, err = m.EnsurePowerState(ctx, "gw", "Stopped")
	if err != nil || action != "" || observed != "off" {
		t.Errorf("re-stop = (%q, %q, %v), want (\"\", off, nil)", action, observed, err)
	}

	action, observed, err = m.EnsurePowerState(ctx, "gw", "Running")
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	if action != DropletActionPowerOn || observed != "active" {
		t.Errorf("start result = (%q, %q), want (poweron, active)", action, observed)
	}

	if len(f.actions) != 2 || f.actions[0] != DropletActionPowerOff || f.actions[1] != DropletActionPowerOn {
		t.Errorf("actions = %v, want [poweroff poweron]", f.actions)
	}

	if _, _, err := m.EnsurePowerState(ctx, "gw", "Sideways"); err == nil {
		t.Error("expected error for invalid desired state")
	}
}

func TestEnsurePowerStateRejectsTransitionalStatus(t *testing.T) {
	f := newFakeDO(t)
	f.seedDropletWithStatus(8, "gw2", "203.0.113.6", "archive")
	m := NewManager(f.client(t), 0)

	if _, _, err := m.EnsurePowerState(context.Background(), "gw2", "Running"); err == nil {
		t.Fatal("expected error for transitional droplet status")
	}
}

func TestDestroyGatewayIdempotent(t *testing.T) {
	ctx := context.Background()
	f := newFakeDO(t)
	f.seedDroplet(9, "doomed", "203.0.113.9")
	m := NewManager(f.client(t), 0)

	if err := m.DestroyGateway(ctx, "doomed"); err != nil {
		t.Fatalf("first destroy: %v", err)
	}
	if _, err := f.client(t).ResolveGateway(ctx, "doomed"); !IsNotFound(err) {
		t.Fatalf("droplet still resolvable after destroy: %v", err)
	}
	// Second destroy: droplet already gone — tolerated.
	if err := m.DestroyGateway(ctx, "doomed"); err != nil {
		t.Fatalf("second destroy should be a no-op, got: %v", err)
	}
}
