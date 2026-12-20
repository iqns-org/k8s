package digitalocean

import (
	"context"
	"testing"
)

func TestListRecordsPaginates(t *testing.T) {
	f := newFakeDO(t)
	f.perPage = 2
	for _, name := range []string{"a1", "a2", "a3", "a4", "a5"} {
		f.seed(t, Record{Type: "A", Name: name, Data: "10.0.0.1", TTL: 300})
	}

	got, err := f.client(t).ListRecords(context.Background(), "quadra.cafe")
	if err != nil {
		t.Fatalf("ListRecords: %v", err)
	}
	if len(got) != 5 {
		t.Fatalf("got %d records, want 5: %+v", len(got), got)
	}
	for i, name := range []string{"a1", "a2", "a3", "a4", "a5"} {
		if got[i].Name != name {
			t.Errorf("record %d = %q, want %q", i, got[i].Name, name)
		}
	}
}

func TestResolveDropletIPByNamePrefersExactMatch(t *testing.T) {
	f := newFakeDO(t)
	f.seedDroplet(1, "quadra-wg-mesh-backup", "203.0.113.10")
	f.seedDroplet(2, "quadra-wg-mesh", "45.55.178.201")

	ip, err := f.client(t).ResolveDropletIP(context.Background(), "quadra-wg-mesh")
	if err != nil {
		t.Fatalf("ResolveDropletIP: %v", err)
	}
	if ip != "45.55.178.201" {
		t.Errorf("ip = %q, want 45.55.178.201", ip)
	}
}

func TestResolveDropletIPByID(t *testing.T) {
	f := newFakeDO(t)
	f.seedDroplet(123, "quadra-wg-mesh", "45.55.178.201")

	ip, err := f.client(t).ResolveDropletIP(context.Background(), "123")
	if err != nil {
		t.Fatalf("ResolveDropletIP: %v", err)
	}
	if ip != "45.55.178.201" {
		t.Errorf("ip = %q, want 45.55.178.201", ip)
	}
}

func TestResolveDropletMissingIsNotFound(t *testing.T) {
	f := newFakeDO(t)

	_, err := f.client(t).ResolveDropletIP(context.Background(), "nope")
	if err == nil {
		t.Fatal("expected error for missing droplet")
	}
	if !IsNotFound(err) {
		t.Errorf("err = %v, want not-found APIError", err)
	}
}

func TestRecordCreateUpdateRoundTrip(t *testing.T) {
	ctx := context.Background()
	f := newFakeDO(t)
	c := f.client(t)

	created, err := c.CreateRecord(ctx, "quadra.cafe", RecordSpec{Type: "A", Name: "arrakis", Data: "1.2.3.4", TTL: 300})
	if err != nil {
		t.Fatalf("CreateRecord: %v", err)
	}
	if created.ID == 0 || created.Data != "1.2.3.4" {
		t.Fatalf("unexpected created record: %+v", created)
	}

	updated, err := c.UpdateRecord(ctx, "quadra.cafe", created.ID, RecordSpec{Type: "A", Name: "arrakis", Data: "5.6.7.8", TTL: 300})
	if err != nil {
		t.Fatalf("UpdateRecord: %v", err)
	}
	if updated.Data != "5.6.7.8" {
		t.Errorf("updated data = %q, want 5.6.7.8", updated.Data)
	}

	if f.puts != 1 {
		t.Errorf("puts = %d, want 1", f.puts)
	}
}

func TestDeleteRecordIsIdempotent(t *testing.T) {
	ctx := context.Background()
	f := newFakeDO(t)
	c := f.client(t)

	rec := f.seed(t, Record{Type: "A", Name: "old", Data: "9.9.9.9", TTL: 300})

	if err := c.DeleteRecord(ctx, "quadra.cafe", rec.ID); err != nil {
		t.Fatalf("first delete: %v", err)
	}
	// Second delete hits a 404 and must be tolerated (idempotent cleanup).
	if err := c.DeleteRecord(ctx, "quadra.cafe", rec.ID); err != nil {
		t.Fatalf("second delete should be a no-op, got: %v", err)
	}
}

func TestParseAPIErrorShapes(t *testing.T) {
	tests := []struct {
		name string
		body string
		want string
	}{
		{"single message", `{"message":"record not found"}`, "record not found"},
		{"id plus message", `{"id":"xyz","message":"not found"}`, "not found"},
		{"errors array", `{"errors":[{"message":"bad name"},{"message":"bad data"}]}`, "bad name; bad data"},
		{"empty body falls back to status text", "", "Internal Server Error"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := parseAPIError(500, []byte(tt.body))
			apiErr, ok := err.(*APIError)
			if !ok {
				t.Fatalf("err type = %T, want *APIError", err)
			}
			if apiErr.Message != tt.want {
				t.Errorf("message = %q, want %q", apiErr.Message, tt.want)
			}
		})
	}
}

func TestRunDropletActionUpdatesStatus(t *testing.T) {
	ctx := context.Background()
	f := newFakeDO(t)
	f.seedDroplet(11, "gw", "203.0.113.11")
	c := f.client(t)

	if err := c.RunDropletAction(ctx, 11, DropletActionPowerOff); err != nil {
		t.Fatalf("RunDropletAction: %v", err)
	}
	info, err := c.ResolveGateway(ctx, "gw")
	if err != nil {
		t.Fatalf("ResolveGateway: %v", err)
	}
	if info.Status != "off" {
		t.Errorf("status = %q, want off", info.Status)
	}

	if err := c.RunDropletAction(ctx, 11, "reboot"); err == nil {
		t.Error("expected error for unsupported action")
	}
}

func TestDeleteDropletIsIdempotent(t *testing.T) {
	ctx := context.Background()
	f := newFakeDO(t)
	f.seedDroplet(12, "doomed", "203.0.113.12")
	c := f.client(t)

	if err := c.DeleteDroplet(ctx, 12); err != nil {
		t.Fatalf("first delete: %v", err)
	}
	if err := c.DeleteDroplet(ctx, 12); err != nil {
		t.Fatalf("second delete should be a no-op, got: %v", err)
	}
}
