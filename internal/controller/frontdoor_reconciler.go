// Package controller contains the control-plane reconcilers running inside
// the cluster. The Frontdoor reconciler owns the DNS lifecycle of each front
// door (idempotent records with ownership sidecars, stale-record GC) plus
// gateway lifecycle policy: power-state convergence (static state or cron
// schedule) and soft/hard disposal on deletion.
package controller

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/go-logr/logr"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"quadra.iq/k8s/frontdoor/api/v1alpha1"
	do "quadra.iq/k8s/frontdoor/internal/providers/digitalocean"
)

const (
	// dnsFinalizer gates Frontdoor deletion until DNS (and, for hard delete,
	// the gateway droplet itself) is disposed of per policy.
	dnsFinalizer = "frontdoor.quadra.iq/dns"

	// healthyRequeue keeps periodic drift correction and stale-record GC alive
	// even without cluster events.
	healthyRequeue = 5 * time.Minute

	// unmanagedZoneRequeue is how long to wait before re-checking a domain
	// that falls outside every managed zone.
	unmanagedZoneRequeue = 10 * time.Minute
)

// dnsBackend is the narrow slice of the DigitalOcean manager the reconciler
// needs; faked in unit tests.
type dnsBackend interface {
	ResolveGateway(ctx context.Context, instance string) (do.DropletInfo, error)
	Ensure(ctx context.Context, zone, fqdn, ip string, owner do.Owner) (do.EnsureResult, error)
	DeleteOwned(ctx context.Context, zone, fqdn string, owner do.Owner) (bool, error)
	ParkOwned(ctx context.Context, zone, fqdn, holdingIP string, owner do.Owner) (bool, error)
	GCStale(ctx context.Context, zone string, active map[string]bool) ([]string, error)
	EnsurePowerState(ctx context.Context, instance, want string) (action string, observed string, err error)
	DestroyGateway(ctx context.Context, instance string) error
}

// FrontdoorReconciler owns the DNS and gateway lifecycle of Frontdoor
// resources:
//
//  1. resolve the gateway droplet (name or numeric ID),
//  2. idempotently ensure an A record for spec.domain plus an ownership
//     sidecar TXT (_fd.<name>) recording which Frontdoor owns the pair,
//  3. converge the droplet's power state toward the lifecycle policy
//     (spec.lifecycle.state, or a cron schedule when present),
//  4. sweep managed zones for owned pairs whose Frontdoor is gone or moved,
//  5. on delete, dispose per spec.lifecycle.onDelete: Soft re-points the A
//     record at the holding page; Hard destroys the droplet (unless shared
//     or protected) and removes the records.
//
// Every step is idempotent: repeated reconciles converge without writes.
type FrontdoorReconciler struct {
	client.Client
	Log    logr.Logger
	Scheme *runtime.Scheme
	DNS    dnsBackend
	Zones  []string // DNS zones this controller manages, e.g. ["quadra.cafe"]

	// HoldingAddress is the IPv4 that soft-deleted frontdoors are re-pointed
	// to. When empty, soft deletes fall back to removing DNS records.
	HoldingAddress string

	// ProtectedInstances lists gateway instances that hard delete may never
	// destroy (e.g. droplets coupled to the mesh or shared infrastructure).
	ProtectedInstances map[string]bool

	// Now is injectable for schedule tests; nil means time.Now.
	Now func() time.Time
}

// +kubebuilder:rbac:groups=quadra.iq,resources=frontdoors,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=quadra.iq,resources=frontdoors/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=quadra.iq,resources=frontdoors/finalizers,verbs=update
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch

func (r *FrontdoorReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := r.Log.WithValues("frontdoor", req.NamespacedName)

	var fd v1alpha1.Frontdoor
	if err := r.Get(ctx, req.NamespacedName, &fd); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	owner := do.Owner{Namespace: fd.Namespace, Name: fd.Name}

	if !fd.DeletionTimestamp.IsZero() {
		return r.finalize(ctx, log, &fd, owner)
	}

	// Ensure the finalizer is present so deletion is deterministic.
	if !hasFinalizer(&fd, dnsFinalizer) {
		before := fd.DeepCopy()
		fd.Finalizers = append(fd.Finalizers, dnsFinalizer)
		if err := r.Patch(ctx, &fd, client.MergeFrom(before)); err != nil {
			return ctrl.Result{}, fmt.Errorf("adding finalizer: %w", err)
		}
		log.V(1).Info("added finalizer", "finalizer", dnsFinalizer)
	}

	zone, ok := r.resolveZone(fd.Spec.Domain)
	if !ok {
		statusBefore := fd.DeepCopy()
		setCondition(&fd, metav1.ConditionFalse, "ZoneUnmanaged",
			fmt.Sprintf("domain %q does not fall in any managed zone (%s)",
				fd.Spec.Domain, strings.Join(r.Zones, ", ")))
		fd.Status.Phase = "Pending"
		fd.Status.ObservedGeneration = fd.Generation
		if err := r.syncStatus(ctx, &fd, statusBefore); err != nil {
			return ctrl.Result{}, err
		}
		log.V(1).Info("domain outside managed zones; skipping provisioning")
		return ctrl.Result{RequeueAfter: unmanagedZoneRequeue}, nil
	}

	info, err := r.DNS.ResolveGateway(ctx, fd.Spec.Gateway.Instance)
	if err != nil {
		return r.degraded(ctx, &fd, log, "GatewayLookupFailed", err.Error(), err)
	}
	if info.PublicIP == "" {
		err := fmt.Errorf("gateway droplet %s has no public IPv4", fd.Spec.Gateway.Instance)
		return r.degraded(ctx, &fd, log, "GatewayNoPublicIP", err.Error(), err)
	}

	// DNS first: the A record follows the resolved IP on every reconcile, so
	// frequent redeploys/IP changes converge automatically (bounded by TTL).
	res, err := r.DNS.Ensure(ctx, zone, fd.Spec.Domain, info.PublicIP, owner)
	if err != nil {
		return r.degraded(ctx, &fd, log, "DNSProvisionFailed", err.Error(), err)
	}

	// Power-state convergence per lifecycle policy. Protected instances keep
	// their power state under external management (e.g. mesh-coupled
	// gateways): neither power nor destruction is ever enforced on them.
	now := r.currentTime()
	var action, powerObserved, wantState string
	if r.isProtected(fd.Spec.Gateway.Instance) {
		powerObserved = info.Status
		wantState = "(protected)"
		log.V(1).Info("instance protected; skipping power convergence", "instance", fd.Spec.Gateway.Instance)
	} else {
		ws, err := EffectiveState(&fd, now)
		if err != nil {
			return r.degraded(ctx, &fd, log, "ScheduleInvalid", err.Error(), err)
		}
		wantState = ws
		action, powerObserved, err = r.DNS.EnsurePowerState(ctx, fd.Spec.Gateway.Instance, wantState)
		if err != nil {
			return r.degraded(ctx, &fd, log, "GatewayPowerFailed", err.Error(), err)
		}
		if action != "" {
			log.Info("gateway power transition", "action", action, "observed", powerObserved)
		}
	}

	r.gcStaleZones(ctx, log)

	statusBefore := fd.DeepCopy()
	fd.Status.ObservedGeneration = fd.Generation
	fd.Status.Phase = "Active"
	fd.Status.Gateway = &v1alpha1.GatewayStatus{
		Address:    fd.Spec.Domain,
		IP:         info.PublicIP,
		PowerState: powerObserved,
	}
	msg := fmt.Sprintf("dns ensured (A: %s, ownership TXT: %s)", res.AAction, res.TXTAction)
	if action != "" {
		msg += fmt.Sprintf("; gateway %s -> %s", action, powerObserved)
	}
	setCondition(&fd, metav1.ConditionTrue, "Active", msg)
	if err := r.syncStatus(ctx, &fd, statusBefore); err != nil {
		return ctrl.Result{}, err
	}

	log.Info("frontdoor reconciled",
		"zone", zone, "domain", fd.Spec.Domain, "ip", info.PublicIP,
		"aRecord", res.AAction, "ownershipTXT", res.TXTAction,
		"power", wantState, "powerObserved", powerObserved)

	// Schedule-driven frontdoors requeue at the next policy boundary; others
	// on the healthy interval.
	if sch := lifecycleSchedule(&fd); sch != nil {
		if next, err := NextTransition(sch, now); err == nil && next.After(now) {
			return ctrl.Result{RequeueAfter: next.Sub(now)}, nil
		}
	}
	return ctrl.Result{RequeueAfter: healthyRequeue}, nil
}

// finalize disposes of the frontdoor per its delete policy, then releases
// the finalizer so the CR can go away.
func (r *FrontdoorReconciler) finalize(ctx context.Context, log logr.Logger, fd *v1alpha1.Frontdoor, owner do.Owner) (ctrl.Result, error) {
	if !hasFinalizer(fd, dnsFinalizer) {
		return ctrl.Result{}, nil
	}

	onDelete := v1alpha1.DeletePolicySoft
	if fd.Spec.Lifecycle != nil && fd.Spec.Lifecycle.OnDelete != "" {
		onDelete = fd.Spec.Lifecycle.OnDelete
	}

	removeRecords := func(zone string) error {
		deleted, err := r.DNS.DeleteOwned(ctx, zone, fd.Spec.Domain, owner)
		if err != nil {
			return err
		}
		if deleted {
			log.Info("removed owned dns records", "domain", fd.Spec.Domain)
		} else {
			log.Info("no owned dns records to remove (unmanaged or already gone)", "domain", fd.Spec.Domain)
		}
		return nil
	}

	if zone, ok := r.resolveZone(fd.Spec.Domain); ok {
		switch onDelete {
		case v1alpha1.DeletePolicyHard:
			instance := fd.Spec.Gateway.Instance
			switch {
			case r.instanceInUseByOthers(ctx, fd):
				log.Info("hard delete requested but instance is referenced by another live Frontdoor; skipping droplet destruction",
					"instance", instance)
			case r.isProtected(instance):
				log.Info("hard delete requested but instance is protected; skipping droplet destruction",
					"instance", instance)
			default:
				if err := r.DNS.DestroyGateway(ctx, instance); err != nil {
					log.Error(err, "destroying gateway during hard delete; will retry")
					return ctrl.Result{}, err
				}
				log.Info("destroyed gateway droplet", "instance", instance)
			}
			if err := removeRecords(zone); err != nil {
				log.Error(err, "removing dns records during hard delete; will retry")
				return ctrl.Result{}, err
			}
		case v1alpha1.DeletePolicySoft:
			if r.HoldingAddress != "" {
				parked, err := r.DNS.ParkOwned(ctx, zone, fd.Spec.Domain, r.HoldingAddress, owner)
				if err != nil {
					log.Error(err, "parking dns records during soft delete; will retry")
					return ctrl.Result{}, err
				}
				if parked {
					log.Info("parked frontdoor at holding page",
						"domain", fd.Spec.Domain, "holdingAddress", r.HoldingAddress)
				} else {
					log.Info("nothing to park (unmanaged or already gone)", "domain", fd.Spec.Domain)
				}
			} else {
				log.Info("soft delete requested but --holding-page-address is unset; removing dns records instead",
					"domain", fd.Spec.Domain)
				if err := removeRecords(zone); err != nil {
					log.Error(err, "removing dns records during soft-delete fallback; will retry")
					return ctrl.Result{}, err
				}
			}
		default:
			log.Info("unknown onDelete policy; treating as soft without holding page",
				"onDelete", onDelete)
			if err := removeRecords(zone); err != nil {
				log.Error(err, "removing dns records during delete; will retry")
				return ctrl.Result{}, err
			}
		}
	}

	before := fd.DeepCopy()
	fd.Finalizers = removeFinalizer(fd.Finalizers, dnsFinalizer)
	if err := r.Patch(ctx, fd, client.MergeFrom(before)); err != nil {
		return ctrl.Result{}, fmt.Errorf("removing finalizer: %w", err)
	}
	return ctrl.Result{}, nil
}

// degraded marks the frontdoor Degraded with a failing condition (best
// effort) and returns the error for controller-runtime backoff retry.
func (r *FrontdoorReconciler) degraded(ctx context.Context, fd *v1alpha1.Frontdoor, log logr.Logger, reason, message string, err error) (ctrl.Result, error) {
	statusBefore := fd.DeepCopy()
	markDegraded(fd, reason, message)
	if syncErr := r.syncStatus(ctx, fd, statusBefore); syncErr != nil {
		log.Error(syncErr, "updating degraded status", "reason", reason)
	}
	log.Error(err, "reconcile failed", "reason", reason)
	return ctrl.Result{}, err
}

// gcStaleZones sweeps every managed zone for owned record pairs no longer
// backed by a live Frontdoor. Failures are logged, not fatal: the next
// reconcile retries.
func (r *FrontdoorReconciler) gcStaleZones(ctx context.Context, log logr.Logger) {
	var all v1alpha1.FrontdoorList
	if err := r.List(ctx, &all); err != nil {
		log.Error(err, "listing frontdoors for gc; skipping stale-record sweep")
		return
	}

	active := make(map[string]bool, len(all.Items))
	for i := range all.Items {
		item := &all.Items[i]
		if !item.DeletionTimestamp.IsZero() {
			continue // being deleted; its own finalizer path cleans up
		}
		active[do.OwnershipKey(do.Owner{Namespace: item.Namespace, Name: item.Name}, item.Spec.Domain)] = true
	}

	for _, zone := range r.Zones {
		deleted, err := r.DNS.GCStale(ctx, zone, active)
		if err != nil {
			log.Error(err, "stale-record gc", "zone", zone)
			continue
		}
		for _, d := range deleted {
			log.Info("removed stale dns records", "zone", zone, "records", d)
		}
	}
}

// instanceInUseByOthers reports whether any other live Frontdoor references
// the same provider+instance. Fails closed (true) when the listing errors —
// better to skip a destroy than to endanger a shared gateway.
func (r *FrontdoorReconciler) instanceInUseByOthers(ctx context.Context, fd *v1alpha1.Frontdoor) bool {
	var all v1alpha1.FrontdoorList
	if err := r.List(ctx, &all); err != nil {
		return true
	}
	for i := range all.Items {
		other := &all.Items[i]
		if other.Namespace == fd.Namespace && other.Name == fd.Name {
			continue
		}
		if !other.DeletionTimestamp.IsZero() {
			continue // already going away; doesn't count as a user
		}
		if strings.EqualFold(other.Spec.Gateway.Provider, fd.Spec.Gateway.Provider) &&
			other.Spec.Gateway.Instance == fd.Spec.Gateway.Instance {
			return true
		}
	}
	return false
}

func (r *FrontdoorReconciler) isProtected(instance string) bool {
	return r.ProtectedInstances[instance]
}

// resolveZone returns the longest managed zone the domain falls in.
func (r *FrontdoorReconciler) resolveZone(domain string) (string, bool) {
	domain = strings.ToLower(strings.TrimSpace(domain))
	best := ""
	for _, zone := range r.Zones {
		zone = strings.ToLower(strings.TrimSpace(zone))
		if zone != "" && strings.HasSuffix(domain, "."+zone) && len(zone) > len(best) {
			best = zone
		}
	}
	return best, best != ""
}

func (r *FrontdoorReconciler) currentTime() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func lifecycleSchedule(fd *v1alpha1.Frontdoor) *v1alpha1.Schedule {
	if fd.Spec.Lifecycle == nil {
		return nil
	}
	return fd.Spec.Lifecycle.Schedule
}

// syncStatus patches status only when it actually changed since before.
func (r *FrontdoorReconciler) syncStatus(ctx context.Context, fd *v1alpha1.Frontdoor, before *v1alpha1.Frontdoor) error {
	if reflect.DeepEqual(before.Status, fd.Status) {
		return nil
	}
	return r.Status().Patch(ctx, fd, client.MergeFrom(before))
}

func hasFinalizer(fd *v1alpha1.Frontdoor, f string) bool {
	for _, existing := range fd.Finalizers {
		if existing == f {
			return true
		}
	}
	return false
}

func removeFinalizer(finalizers []string, f string) []string {
	out := make([]string, 0, len(finalizers))
	for _, existing := range finalizers {
		if existing != f {
			out = append(out, existing)
		}
	}
	return out
}

// setCondition upserts the Ready condition, updating LastTransitionTime only
// when the condition status itself flips.
func setCondition(fd *v1alpha1.Frontdoor, status metav1.ConditionStatus, reason, message string) {
	for i := range fd.Status.Conditions {
		c := &fd.Status.Conditions[i]
		if c.Type != v1alpha1.FrontdoorConditionReady {
			continue
		}
		statusChanged := c.Status != status
		c.Status = status
		c.Reason = reason
		c.Message = message
		c.ObservedGeneration = fd.Generation
		if statusChanged {
			c.LastTransitionTime = metav1.Now()
		}
		return
	}
	fd.Status.Conditions = append(fd.Status.Conditions, metav1.Condition{
		Type:               v1alpha1.FrontdoorConditionReady,
		Status:             status,
		ObservedGeneration: fd.Generation,
		Reason:             reason,
		Message:            message,
		LastTransitionTime: metav1.Now(),
	})
}

func markDegraded(fd *v1alpha1.Frontdoor, reason, message string) {
	fd.Status.Phase = "Degraded"
	fd.Status.ObservedGeneration = fd.Generation
	setCondition(fd, metav1.ConditionFalse, reason, message)
}

// SetupWithManager registers the reconciler with the manager.
func (r *FrontdoorReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1alpha1.Frontdoor{}).
		Complete(r)
}
