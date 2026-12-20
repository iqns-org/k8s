package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/go-logr/logr"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"quadra.iq/k8s/frontdoor/api/v1alpha1"
	do "quadra.iq/k8s/frontdoor/internal/providers/digitalocean"
)

// stubDNS records calls and returns canned results.
type stubDNS struct {
	info          do.DropletInfo
	resolveErr    error
	res           do.EnsureResult
	ensureErr     error
	powerAction   string
	powerObserved string
	powerErr      error

	resolveCalls int
	ensureCalls  []string
	deleteCalls  []string
	parkCalls    []string
	gcCalls      []string
	lastActive   map[string]bool
	powerCalls   []string
	destroyCalls []string
}

func (s *stubDNS) ResolveGateway(_ context.Context, _ string) (do.DropletInfo, error) {
	s.resolveCalls++
	return s.info, s.resolveErr
}

func (s *stubDNS) Ensure(_ context.Context, zone, fqdn, ip string, owner do.Owner) (do.EnsureResult, error) {
	s.ensureCalls = append(s.ensureCalls, zone+"|"+fqdn+"|"+ip+"|"+owner.Namespace+"/"+owner.Name)
	return s.res, s.ensureErr
}

func (s *stubDNS) DeleteOwned(_ context.Context, zone, fqdn string, owner do.Owner) (bool, error) {
	s.deleteCalls = append(s.deleteCalls, zone+"|"+fqdn+"|"+owner.Namespace+"/"+owner.Name)
	return true, nil
}

func (s *stubDNS) ParkOwned(_ context.Context, zone, fqdn, holdingIP string, owner do.Owner) (bool, error) {
	s.parkCalls = append(s.parkCalls, zone+"|"+fqdn+"|"+holdingIP+"|"+owner.Namespace+"/"+owner.Name)
	return true, nil
}

func (s *stubDNS) GCStale(_ context.Context, zone string, active map[string]bool) ([]string, error) {
	s.gcCalls = append(s.gcCalls, zone)
	s.lastActive = active
	return nil, nil
}

func (s *stubDNS) EnsurePowerState(_ context.Context, instance, want string) (string, string, error) {
	s.powerCalls = append(s.powerCalls, instance+"|"+want)
	return s.powerAction, s.powerObserved, s.powerErr
}

func (s *stubDNS) DestroyGateway(_ context.Context, instance string) error {
	s.destroyCalls = append(s.destroyCalls, instance)
	return nil
}

func newScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(s))
	utilruntime.Must(v1alpha1.AddToScheme(s))
	return s
}

func testFrontdoor(name, namespace, domain string) *v1alpha1.Frontdoor {
	return &v1alpha1.Frontdoor{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Generation: 1},
		Spec: v1alpha1.FrontdoorSpec{
			Domain:  domain,
			Gateway: v1alpha1.Gateway{Provider: "digitalocean", Region: "nyc3", Instance: "quadra-wg-mesh"},
		},
	}
}

func newReconciler(t *testing.T, stub *stubDNS, objs ...client.Object) (*FrontdoorReconciler, client.Client) {
	t.Helper()
	scheme := newScheme(t)
	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(objs...).
		WithStatusSubresource(&v1alpha1.Frontdoor{}).
		Build()
	r := &FrontdoorReconciler{
		Client: cl,
		Log:    logr.Discard(),
		Scheme: scheme,
		DNS:    stub,
		Zones:  []string{"quadra.cafe"},
	}
	return r, cl
}

func activeStub() *stubDNS {
	return &stubDNS{
		info:          do.DropletInfo{ID: 1, Name: "quadra-wg-mesh", Status: "active", PublicIP: "45.55.178.201"},
		res:           do.EnsureResult{ARecordID: 1, AAction: "created", TXTAction: "created"},
		powerObserved: "active",
	}
}

func TestReconcileProvisionsDNSAndSetsStatus(t *testing.T) {
	fd := testFrontdoor("mesh-gateway", "quadra", "arrakis.quadra.cafe")
	stub := activeStub()
	r, cl := newReconciler(t, stub, fd)

	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "quadra", Name: "mesh-gateway"}}
	res, err := r.Reconcile(context.Background(), req)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if res.RequeueAfter != healthyRequeue {
		t.Errorf("RequeueAfter = %v, want %v", res.RequeueAfter, healthyRequeue)
	}

	var got v1alpha1.Frontdoor
	if err := cl.Get(context.Background(), req.NamespacedName, &got); err != nil {
		t.Fatalf("get frontdoor: %v", err)
	}
	if !hasFinalizer(&got, dnsFinalizer) {
		t.Error("dns finalizer missing after reconcile")
	}

	wantCall := "quadra.cafe|arrakis.quadra.cafe|45.55.178.201|quadra/mesh-gateway"
	if len(stub.ensureCalls) != 1 || stub.ensureCalls[0] != wantCall {
		t.Errorf("ensureCalls = %v, want [%s]", stub.ensureCalls, wantCall)
	}
	if len(stub.powerCalls) != 1 || stub.powerCalls[0] != "quadra-wg-mesh|Running" {
		t.Errorf("powerCalls = %v, want [quadra-wg-mesh|Running]", stub.powerCalls)
	}

	if got.Status.Phase != "Active" {
		t.Errorf("phase = %q, want Active", got.Status.Phase)
	}
	if got.Status.Gateway == nil ||
		got.Status.Gateway.Address != "arrakis.quadra.cafe" ||
		got.Status.Gateway.IP != "45.55.178.201" ||
		got.Status.Gateway.PowerState != "active" {
		t.Errorf("gateway status = %+v", got.Status.Gateway)
	}
	if got.Status.ObservedGeneration != got.Generation {
		t.Errorf("observedGeneration = %d, want %d", got.Status.ObservedGeneration, got.Generation)
	}
	cond := findCondition(got.Status.Conditions, v1alpha1.FrontdoorConditionReady)
	if cond == nil || cond.Status != metav1.ConditionTrue || cond.Reason != "Active" {
		t.Errorf("Ready condition = %+v", cond)
	}

	if len(stub.gcCalls) != 1 || stub.gcCalls[0] != "quadra.cafe" {
		t.Errorf("gcCalls = %v, want [quadra.cafe]", stub.gcCalls)
	}
	key := do.OwnershipKey(do.Owner{Namespace: "quadra", Name: "mesh-gateway"}, "arrakis.quadra.cafe")
	if !stub.lastActive[key] {
		t.Errorf("active set missing %q: %v", key, stub.lastActive)
	}
}

func TestReconcileSkipsDomainsOutsideManagedZones(t *testing.T) {
	fd := testFrontdoor("outside", "quadra", "app.example.org")
	stub := activeStub()
	r, cl := newReconciler(t, stub, fd)

	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "quadra", Name: "outside"}}
	res, err := r.Reconcile(context.Background(), req)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if res.RequeueAfter != unmanagedZoneRequeue {
		t.Errorf("RequeueAfter = %v, want %v", res.RequeueAfter, unmanagedZoneRequeue)
	}
	if stub.resolveCalls != 0 || len(stub.ensureCalls) != 0 || len(stub.powerCalls) != 0 {
		t.Errorf("DNS/power should not be touched: resolve=%d ensure=%v power=%v",
			stub.resolveCalls, stub.ensureCalls, stub.powerCalls)
	}

	var got v1alpha1.Frontdoor
	if err := cl.Get(context.Background(), req.NamespacedName, &got); err != nil {
		t.Fatalf("get frontdoor: %v", err)
	}
	if got.Status.Phase != "Pending" {
		t.Errorf("phase = %q, want Pending", got.Status.Phase)
	}
	cond := findCondition(got.Status.Conditions, v1alpha1.FrontdoorConditionReady)
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != "ZoneUnmanaged" {
		t.Errorf("Ready condition = %+v", cond)
	}
}

func TestReconcileEnforcesStoppedPolicy(t *testing.T) {
	fd := testFrontdoor("mesh-gateway", "quadra", "arrakis.quadra.cafe")
	fd.Spec.Lifecycle = &v1alpha1.Lifecycle{State: v1alpha1.LifecycleStateStopped}
	stub := activeStub()
	stub.powerObserved = "off"
	r, cl := newReconciler(t, stub, fd)

	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "quadra", Name: "mesh-gateway"}}
	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if len(stub.powerCalls) != 1 || stub.powerCalls[0] != "quadra-wg-mesh|Stopped" {
		t.Errorf("powerCalls = %v, want [quadra-wg-mesh|Stopped]", stub.powerCalls)
	}
	var got v1alpha1.Frontdoor
	if err := cl.Get(context.Background(), req.NamespacedName, &got); err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Status.Gateway == nil || got.Status.Gateway.PowerState != "off" {
		t.Errorf("powerState = %+v, want off", got.Status.Gateway)
	}
}

func TestReconcileScheduleDrivesPowerState(t *testing.T) {
	tests := []struct {
		name    string
		now     time.Time
		want    string
		requeue time.Duration
	}{
		{
			name:    "business hours -> running",
			now:     time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC), // Mon 10:00; start fired 08:00
			want:    "Running",
			requeue: 9 * time.Hour, // next boundary: 19:00 stop
		},
		{
			name:    "after hours -> stopped",
			now:     time.Date(2026, 12, 21, 22, 0, 0, 0, time.UTC), // stop fired 19:00
			want:    "Stopped",
			requeue: 10 * time.Hour, // next boundary: tomorrow 08:00 start
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fd := testFrontdoor("office", "quadra", "office.quadra.cafe")
			fd.Spec.Lifecycle = &v1alpha1.Lifecycle{
				Schedule: &v1alpha1.Schedule{Start: "0 8 * * *", Stop: "0 19 * * *"},
			}
			stub := activeStub()
			r, _ := newReconciler(t, stub, fd)
			r.Now = func() time.Time { return tt.now }

			req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "quadra", Name: "office"}}
			res, err := r.Reconcile(context.Background(), req)
			if err != nil {
				t.Fatalf("Reconcile: %v", err)
			}
			wantCall := "quadra-wg-mesh|" + tt.want
			if len(stub.powerCalls) != 1 || stub.powerCalls[0] != wantCall {
				t.Errorf("powerCalls = %v, want [%s]", stub.powerCalls, wantCall)
			}
			if res.RequeueAfter != tt.requeue {
				t.Errorf("RequeueAfter = %v, want %v", res.RequeueAfter, tt.requeue)
			}
		})
	}
}

func TestReconcileSoftDeleteParksAtHoldingAddress(t *testing.T) {
	fd := testFrontdoor("parkme", "quadra", "parkme.quadra.cafe")
	fd.Finalizers = []string{dnsFinalizer}
	stub := activeStub()
	r, cl := newReconciler(t, stub, fd)
	r.HoldingAddress = "192.0.2.1"

	key := types.NamespacedName{Namespace: "quadra", Name: "parkme"}
	if err := cl.Delete(context.Background(), &v1alpha1.Frontdoor{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace}}); err != nil {
		t.Fatalf("delete: %v", err)
	}

	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("Reconcile during delete: %v", err)
	}

	wantPark := "quadra.cafe|parkme.quadra.cafe|192.0.2.1|quadra/parkme"
	if len(stub.parkCalls) != 1 || stub.parkCalls[0] != wantPark {
		t.Errorf("parkCalls = %v, want [%s]", stub.parkCalls, wantPark)
	}
	if len(stub.deleteCalls) != 0 {
		t.Errorf("soft delete must not remove records: %v", stub.deleteCalls)
	}
	assertFinalizerReleased(t, cl, key)
}

func TestReconcileSoftDeleteWithoutHoldingFallsBackToRemove(t *testing.T) {
	fd := testFrontdoor("parkme", "quadra", "parkme.quadra.cafe")
	fd.Finalizers = []string{dnsFinalizer}
	stub := activeStub()
	r, cl := newReconciler(t, stub, fd) // HoldingAddress unset

	key := types.NamespacedName{Namespace: "quadra", Name: "parkme"}
	if err := cl.Delete(context.Background(), &v1alpha1.Frontdoor{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace}}); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("Reconcile during delete: %v", err)
	}

	if len(stub.parkCalls) != 0 {
		t.Errorf("unexpected park calls: %v", stub.parkCalls)
	}
	wantDel := "quadra.cafe|parkme.quadra.cafe|quadra/parkme"
	if len(stub.deleteCalls) != 1 || stub.deleteCalls[0] != wantDel {
		t.Errorf("deleteCalls = %v, want [%s]", stub.deleteCalls, wantDel)
	}
	assertFinalizerReleased(t, cl, key)
}

func TestReconcileHardDeleteDestroysUnsharedGateway(t *testing.T) {
	fd := testFrontdoor("dedicated", "quadra", "dedicated.quadra.cafe")
	fd.Spec.Gateway.Instance = "quadra-wg-edge-01"
	fd.Spec.Lifecycle = &v1alpha1.Lifecycle{OnDelete: v1alpha1.DeletePolicyHard}
	fd.Finalizers = []string{dnsFinalizer}
	stub := activeStub()
	r, cl := newReconciler(t, stub, fd)

	key := types.NamespacedName{Namespace: "quadra", Name: "dedicated"}
	if err := cl.Delete(context.Background(), &v1alpha1.Frontdoor{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace}}); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("Reconcile during delete: %v", err)
	}

	if len(stub.destroyCalls) != 1 || stub.destroyCalls[0] != "quadra-wg-edge-01" {
		t.Errorf("destroyCalls = %v, want [quadra-wg-edge-01]", stub.destroyCalls)
	}
	if len(stub.deleteCalls) != 1 {
		t.Errorf("deleteCalls = %v, want exactly one record removal", stub.deleteCalls)
	}
	assertFinalizerReleased(t, cl, key)
}

func TestReconcileHardDeleteSkipsSharedGateway(t *testing.T) {
	target := testFrontdoor("shared-target", "quadra", "a.quadra.cafe")
	target.Spec.Gateway.Instance = "shared-gw"
	target.Spec.Lifecycle = &v1alpha1.Lifecycle{OnDelete: v1alpha1.DeletePolicyHard}
	target.Finalizers = []string{dnsFinalizer}

	other := testFrontdoor("shared-peer", "quadra", "b.quadra.cafe")
	other.Spec.Gateway.Instance = "shared-gw"

	stub := activeStub()
	r, cl := newReconciler(t, stub, target, other)

	key := types.NamespacedName{Namespace: "quadra", Name: "shared-target"}
	if err := cl.Delete(context.Background(), &v1alpha1.Frontdoor{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace}}); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("Reconcile during delete: %v", err)
	}

	if len(stub.destroyCalls) != 0 {
		t.Errorf("shared gateway was destroyed: %v", stub.destroyCalls)
	}
	if len(stub.deleteCalls) != 1 {
		t.Errorf("records should still be removed: %v", stub.deleteCalls)
	}
	assertFinalizerReleased(t, cl, key)
}

func TestReconcileHardDeleteRespectsProtectedInstances(t *testing.T) {
	fd := testFrontdoor("protected-one", "quadra", "prot.quadra.cafe")
	fd.Spec.Gateway.Instance = "quadra-wg-mesh"
	fd.Spec.Lifecycle = &v1alpha1.Lifecycle{OnDelete: v1alpha1.DeletePolicyHard}
	fd.Finalizers = []string{dnsFinalizer}
	stub := activeStub()
	r, cl := newReconciler(t, stub, fd)
	r.ProtectedInstances = map[string]bool{"quadra-wg-mesh": true}

	key := types.NamespacedName{Namespace: "quadra", Name: "protected-one"}
	if err := cl.Delete(context.Background(), &v1alpha1.Frontdoor{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace}}); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("Reconcile during delete: %v", err)
	}

	if len(stub.destroyCalls) != 0 {
		t.Errorf("protected gateway was destroyed: %v", stub.destroyCalls)
	}
	if len(stub.deleteCalls) != 1 {
		t.Errorf("records should still be removed: %v", stub.deleteCalls)
	}
	assertFinalizerReleased(t, cl, key)
}

func TestReconcileDeleteRemovesOwnedRecordsThenReleases(t *testing.T) {
	fd := testFrontdoor("mesh-gateway", "quadra", "arrakis.quadra.cafe")
	fd.Finalizers = []string{dnsFinalizer}
	stub := activeStub()
	r, cl := newReconciler(t, stub, fd)

	key := types.NamespacedName{Namespace: "quadra", Name: "mesh-gateway"}
	if err := cl.Delete(context.Background(), &v1alpha1.Frontdoor{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace}}); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("Reconcile during delete: %v", err)
	}

	wantCall := "quadra.cafe|arrakis.quadra.cafe|quadra/mesh-gateway"
	if len(stub.deleteCalls) != 1 || stub.deleteCalls[0] != wantCall {
		t.Errorf("deleteCalls = %v, want [%s]", stub.deleteCalls, wantCall)
	}
	assertFinalizerReleased(t, cl, key)
}

func TestReconcileGatewayLookupFailureMarksDegraded(t *testing.T) {
	fd := testFrontdoor("mesh-gateway", "quadra", "arrakis.quadra.cafe")
	stub := activeStub()
	stub.resolveErr = errors.New("droplet lookup exploded")
	r, cl := newReconciler(t, stub, fd)

	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "quadra", Name: "mesh-gateway"}}
	if _, err := r.Reconcile(context.Background(), req); err == nil {
		t.Fatal("expected reconcile error to propagate for retry")
	}

	var got v1alpha1.Frontdoor
	if err := cl.Get(context.Background(), req.NamespacedName, &got); err != nil {
		t.Fatalf("get frontdoor: %v", err)
	}
	if got.Status.Phase != "Degraded" {
		t.Errorf("phase = %q, want Degraded", got.Status.Phase)
	}
	cond := findCondition(got.Status.Conditions, v1alpha1.FrontdoorConditionReady)
	if cond == nil || cond.Reason != "GatewayLookupFailed" {
		t.Errorf("Ready condition = %+v", cond)
	}
	if len(stub.ensureCalls) != 0 {
		t.Errorf("Ensure should not run after lookup failure: %v", stub.ensureCalls)
	}
}

func TestReconcilePowerFailureMarksDegraded(t *testing.T) {
	fd := testFrontdoor("mesh-gateway", "quadra", "arrakis.quadra.cafe")
	stub := activeStub()
	stub.powerErr = errors.New("api said no")
	r, cl := newReconciler(t, stub, fd)

	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "quadra", Name: "mesh-gateway"}}
	if _, err := r.Reconcile(context.Background(), req); err == nil {
		t.Fatal("expected reconcile error to propagate for retry")
	}
	var got v1alpha1.Frontdoor
	if err := cl.Get(context.Background(), req.NamespacedName, &got); err != nil {
		t.Fatalf("get frontdoor: %v", err)
	}
	cond := findCondition(got.Status.Conditions, v1alpha1.FrontdoorConditionReady)
	if cond == nil || cond.Reason != "GatewayPowerFailed" {
		t.Errorf("Ready condition = %+v", cond)
	}
}

func TestReconcileProtectedInstanceSkipsPowerConvergence(t *testing.T) {
	fd := testFrontdoor("mesh-coupled", "quadra", "arrakis.quadra.cafe")
	fd.Spec.Lifecycle = &v1alpha1.Lifecycle{State: v1alpha1.LifecycleStateStopped}
	stub := activeStub() // droplet reported active
	r, cl := newReconciler(t, stub, fd)
	r.ProtectedInstances = map[string]bool{"quadra-wg-mesh": true}

	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "quadra", Name: "mesh-coupled"}}
	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if len(stub.powerCalls) != 0 {
		t.Errorf("protected instance must not be power-managed: %v", stub.powerCalls)
	}
	var got v1alpha1.Frontdoor
	if err := cl.Get(context.Background(), req.NamespacedName, &got); err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Status.Gateway == nil || got.Status.Gateway.PowerState != "active" {
		t.Errorf("powerState = %+v, want active (observation only)", got.Status.Gateway)
	}
}

func TestResolveZonePicksLongestSuffix(t *testing.T) {
	r := &FrontdoorReconciler{Zones: []string{"cafe", "quadra.cafe", "example.org"}}
	zone, ok := r.resolveZone("arrakis.quadra.cafe")
	if !ok || zone != "quadra.cafe" {
		t.Errorf("resolveZone = (%q, %v), want (quadra.cafe, true)", zone, ok)
	}
	if _, ok := r.resolveZone("x.otherplace.net"); ok {
		t.Error("expected no zone match for x.otherplace.net")
	}
}

// assertFinalizerReleased verifies the object is gone or has lost the finalizer.
func assertFinalizerReleased(t *testing.T, cl client.Client, key types.NamespacedName) {
	t.Helper()
	var got v1alpha1.Frontdoor
	err := cl.Get(context.Background(), key, &got)
	if err != nil {
		return // object fully released — ideal outcome
	}
	if hasFinalizer(&got, dnsFinalizer) {
		t.Error("finalizer still present after successful cleanup")
	}
}

func findCondition(conditions []metav1.Condition, condType string) *metav1.Condition {
	for i := range conditions {
		if conditions[i].Type == condType {
			return &conditions[i]
		}
	}
	return nil
}
