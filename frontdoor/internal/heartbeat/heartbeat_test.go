package heartbeat

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"quadra.iq/k8s/frontdoor/api/v1alpha1"
)

type resolverStub struct {
	domains []string
	owners  map[string]string
}

func (r resolverStub) Domains() []string { return r.domains }
func (r resolverStub) OwnerByDomain(d string) (string, bool) {
	owner, ok := r.owners[d]
	return owner, ok
}

func hbScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(s))
	utilruntime.Must(v1alpha1.AddToScheme(s))
	return s
}

func closedPort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	return port
}

func TestReporterRunOnceStampsHeartbeat(t *testing.T) {
	// Even a 401 proves the network path — that's what we're measuring.
	uplink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(25 * time.Millisecond)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer uplink.Close()

	scheme := hbScheme(t)
	fdA := &v1alpha1.Frontdoor{ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "quadra"}}
	fdB := &v1alpha1.Frontdoor{ObjectMeta: metav1.ObjectMeta{Name: "b", Namespace: "edge"}}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(fdA, fdB).
		WithStatusSubresource(&v1alpha1.Frontdoor{}).Build()

	res := resolverStub{
		domains: []string{"a.quadra.cafe", "b.quadra.iq"},
		owners:  map[string]string{"a.quadra.cafe": "quadra/a", "b.quadra.iq": "edge/b"},
	}
	rep := NewReporterWithHTTP(cl, res, uplink.Client(), uplink.URL+"/readyz", time.Minute, nil)
	rep.RunOnce(context.Background())

	for _, key := range []types.NamespacedName{{Namespace: "quadra", Name: "a"}, {Namespace: "edge", Name: "b"}} {
		var got v1alpha1.Frontdoor
		if err := cl.Get(context.Background(), key, &got); err != nil {
			t.Fatalf("get %s: %v", key, err)
		}
		hb := got.Status.Heartbeat
		if hb == nil || hb.LastReport == nil {
			t.Fatalf("%s: heartbeat missing: %+v", key, got.Status)
		}
		if hb.UplinkRttMillis < 15 {
			t.Errorf("%s: uplinkRttMillis = %d, want >= ~25 (uplink sleeps 25ms)", key, hb.UplinkRttMillis)
		}
		if hb.AgentVersion != AgentVersion {
			t.Errorf("%s: agentVersion = %q, want %q", key, hb.AgentVersion, AgentVersion)
		}
	}
}

func TestReporterUplinkFailureRecordsMinusOne(t *testing.T) {
	port := closedPort(t)
	cl := fake.NewClientBuilder().WithScheme(hbScheme(t)).
		WithObjects(&v1alpha1.Frontdoor{ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "quadra"}}).
		WithStatusSubresource(&v1alpha1.Frontdoor{}).Build()

	res := resolverStub{domains: []string{"a.quadra.cafe"}, owners: map[string]string{"a.quadra.cafe": "quadra/a"}}
	httpClient := &http.Client{Timeout: 2 * time.Second}
	rep := NewReporterWithHTTP(cl, res, httpClient, fmt.Sprintf("http://127.0.0.1:%d/readyz", port), time.Minute, nil)
	rep.RunOnce(context.Background())

	var got v1alpha1.Frontdoor
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: "quadra", Name: "a"}, &got); err != nil {
		t.Fatalf("get: %v", err)
	}
	hb := got.Status.Heartbeat
	if hb == nil {
		t.Fatal("heartbeat block missing even on uplink failure")
	}
	if hb.LastReport == nil {
		t.Error("lastReport should still be stamped after failed measurement")
	}
	if hb.UplinkRttMillis != -1 {
		t.Errorf("uplinkRttMillis = %d, want -1 (failure marker)", hb.UplinkRttMillis)
	}
}

func TestProberRecordsSuccessAndResetsFailures(t *testing.T) {
	okSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(20 * time.Millisecond)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}))
	defer okSrv.Close()
	port, err := strconv.Atoi(strings.TrimPrefix(okSrv.URL, "http://127.0.0.1:"))
	if err != nil {
		t.Fatal(err)
	}

	fd := &v1alpha1.Frontdoor{
		ObjectMeta: metav1.ObjectMeta{Name: "mesh-gateway", Namespace: "quadra"},
		Status: v1alpha1.FrontdoorStatus{
			Gateway: &v1alpha1.GatewayStatus{Address: "127.0.0.1"},
			Probe:   &v1alpha1.ProbeStatus{ConsecutiveFailures: 3},
		},
	}
	cl := fake.NewClientBuilder().WithScheme(hbScheme(t)).WithObjects(fd).
		WithStatusSubresource(&v1alpha1.Frontdoor{}).Build()

	p := NewProber(cl, time.Minute, 5*time.Second, port, nil)
	p.RunOnce(context.Background())

	var got v1alpha1.Frontdoor
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: "quadra", Name: "mesh-gateway"}, &got); err != nil {
		t.Fatalf("get: %v", err)
	}
	probe := got.Status.Probe
	if probe == nil {
		t.Fatal("probe block missing")
	}
	if !probe.Success {
		t.Error("success = false, want true")
	}
	if probe.RttMillis < 15 {
		t.Errorf("rttMillis = %d, want >= ~20 (server sleeps 20ms)", probe.RttMillis)
	}
	if probe.ConsecutiveFailures != 0 {
		t.Errorf("consecutiveFailures = %d, want 0 (reset on success)", probe.ConsecutiveFailures)
	}
	wantEndpoint := fmt.Sprintf("http://127.0.0.1:%d%s", port, HealthPath)
	if probe.Endpoint != wantEndpoint {
		t.Errorf("endpoint = %q, want %q", probe.Endpoint, wantEndpoint)
	}
}

func TestProberCountsFailures(t *testing.T) {
	port := closedPort(t)
	fd := &v1alpha1.Frontdoor{
		ObjectMeta: metav1.ObjectMeta{Name: "dead-edge", Namespace: "quadra"},
		Status: v1alpha1.FrontdoorStatus{
			Gateway: &v1alpha1.GatewayStatus{Address: "127.0.0.1"},
			Probe:   &v1alpha1.ProbeStatus{ConsecutiveFailures: 1},
		},
	}
	cl := fake.NewClientBuilder().WithScheme(hbScheme(t)).WithObjects(fd).
		WithStatusSubresource(&v1alpha1.Frontdoor{}).Build()

	p := NewProber(cl, time.Minute, 2*time.Second, port, nil)
	p.RunOnce(context.Background())

	var got v1alpha1.Frontdoor
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: "quadra", Name: "dead-edge"}, &got); err != nil {
		t.Fatalf("get: %v", err)
	}
	probe := got.Status.Probe
	if probe == nil {
		t.Fatal("probe block missing")
	}
	if probe.Success {
		t.Error("success = true against a closed port?!")
	}
	if probe.ConsecutiveFailures != 2 {
		t.Errorf("consecutiveFailures = %d, want 2 (incremented from 1)", probe.ConsecutiveFailures)
	}
}

func TestProberSkipsUnprovisionedFrontdoors(t *testing.T) {
	fd := &v1alpha1.Frontdoor{ObjectMeta: metav1.ObjectMeta{Name: "not-yet", Namespace: "quadra"}}
	cl := fake.NewClientBuilder().WithScheme(hbScheme(t)).WithObjects(fd).
		WithStatusSubresource(&v1alpha1.Frontdoor{}).Build()

	p := NewProber(cl, time.Minute, time.Second, 8080, nil)
	p.RunOnce(context.Background()) // must not panic or patch anything

	var got v1alpha1.Frontdoor
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: "quadra", Name: "not-yet"}, &got); err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Status.Probe != nil {
		t.Errorf("unprovisioned frontdoor was probed: %+v", got.Status.Probe)
	}
}
