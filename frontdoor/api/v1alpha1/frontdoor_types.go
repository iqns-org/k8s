package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	// FrontdoorConditionReady reflects whether the frontdoor is fully
	// provisioned: gateway bound, mesh membership published, pages serving.
	FrontdoorConditionReady = "Ready"

	// FrontdoorReasonPending is used while provisioning has not completed.
	FrontdoorReasonPending = "Pending"

	// FrontdoorReasonGatewayUnbound is used when no cloud gateway backs the
	// frontdoor yet.
	FrontdoorReasonGatewayUnbound = "GatewayUnbound"
)

// FrontdoorSpec defines the desired state of a Frontdoor: the public entry
// point mapped to a cloud gateway VM, its branding, and how trusted in-mesh
// clients are handled.
type FrontdoorSpec struct {
	// Domain is the public hostname this frontdoor answers on. Wildcard
	// hostnames (e.g. *.acme.quadra.iq) are allowed.
	// +kubebuilder:validation:Pattern=`^(\*\.)?([a-z0-9]([a-z0-9-]*[a-z0-9])?\.)+[a-z0-9]([a-z0-9-]*[a-z0-9])?$`
	// +kubebuilder:validation:MinLength=4
	// +kubebuilder:validation:MaxLength=253
	Domain string `json:"domain"`

	// Gateway identifies the cloud VPS that terminates this frontdoor.
	Gateway Gateway `json:"gateway"`

	// Branding customizes the home pages rendered by the edge container.
	// +optional
	Branding Branding `json:"branding,omitempty"`

	// Mesh controls behavior for clients authenticated inside the WireGuard
	// mesh.
	// +optional
	Mesh *Mesh `json:"mesh,omitempty"`

	// Lifecycle declares the desired runtime state and disposal policy for
	// the gateway backing this frontdoor.
	// +optional
	Lifecycle *Lifecycle `json:"lifecycle,omitempty"`
}

// LifecycleState enumerates the desired power states of a gateway.
const (
	// LifecycleStateRunning keeps the gateway powered on.
	LifecycleStateRunning = "Running"
	// LifecycleStateStopped powers the gateway off (cost control). DNS keeps
	// pointing at the gateway; service resumes when it is powered back on.
	LifecycleStateStopped = "Stopped"
)

// DeletePolicy enumerates disposal semantics when a Frontdoor is removed.
const (
	// DeletePolicySoft re-points the A record at the controller's holding
	// page: the domain stays visible, but traffic no longer reaches an
	// ingress droplet.
	DeletePolicySoft = "Soft"
	// DeletePolicyHard removes the A record and destroys the gateway droplet
	// (skipped when other Frontdoors or protected-instance configuration
	// still reference it).
	DeletePolicyHard = "Hard"
)

// Lifecycle declares the desired runtime state and disposal policy for the
// gateway backing a frontdoor.
type Lifecycle struct {
	// State is the desired power state of the gateway. Ignored when Schedule
	// is set (the schedule decides); used as the baseline otherwise.
	// +kubebuilder:validation:Enum=Running;Stopped
	// +kubebuilder:default=Running
	// +optional
	State string `json:"state,omitempty"`

	// Schedule drives power-state transitions on cron timers (e.g.
	// business-hours-only gateways for cost control). Both expressions are
	// five-field cron strings evaluated in Timezone (default UTC). The
	// last-fired Start/Stop before now decides the expected state; a Start
	// firing at the same instant as a Stop wins.
	// +optional
	Schedule *Schedule `json:"schedule,omitempty"`

	// OnDelete selects disposal semantics when the Frontdoor is removed.
	// Default: Soft.
	// +kubebuilder:validation:Enum=Soft;Hard
	// +kubebuilder:default=Soft
	// +optional
	OnDelete string `json:"onDelete,omitempty"`
}

// Schedule is a pair of cron expressions bounding when the gateway runs.
type Schedule struct {
	// Start is the cron expression (five fields) marking when the gateway
	// should be powered on.
	// +kubebuilder:validation:Pattern=`^(\S+\s+){4}\S+$`
	Start string `json:"start"`

	// Stop is the cron expression (five fields) marking when the gateway
	// should be powered off.
	// +kubebuilder:validation:Pattern=`^(\S+\s+){4}\S+$`
	Stop string `json:"stop"`

	// Timezone is an IANA timezone name for evaluating both expressions
	// (defaults to UTC).
	// +optional
	// +kubebuilder:validation:Pattern=`^[A-Za-z]+(/[A-Za-z0-9_+-]+)*$`
	Timezone string `json:"timezone,omitempty"`
}

// Gateway identifies a cloud virtual private server hosting a frontdoor edge.
type Gateway struct {
	// Provider is the cloud/VPS provider hosting the gateway.
	// +kubebuilder:validation:Enum=digitalocean;aws;gcp;azure
	Provider string `json:"provider"`

	// Region is the provider region or zone hosting the gateway.
	// +optional
	Region string `json:"region,omitempty"`

	// Instance is the provider-scoped identifier of the VPS, e.g. a
	// DigitalOcean droplet ID or an AWS instance ID (i-...).
	Instance string `json:"instance"`
}

// Branding carries presentation metadata used to customize the locked and
// unlocked home pages.
type Branding struct {
	// BrandName is the human-readable name shown on the home pages. Defaults
	// to the frontdoor's spec.domain when empty.
	// +optional
	// +kubebuilder:validation:MaxLength=128
	BrandName string `json:"brandName,omitempty"`

	// Caption is a short tagline rendered under the brand name.
	// +optional
	// +kubebuilder:validation:MaxLength=512
	Caption string `json:"caption,omitempty"`

	// Color is the primary accent color as a hex code (#RGB[A] / #RRGGBB[AA]).
	// +optional
	// +kubebuilder:validation:Pattern=`^#([0-9A-Fa-f]{3}|[0-9A-Fa-f]{4}|[0-9A-Fa-f]{6}|[0-9A-Fa-f]{8})$`
	Color string `json:"color,omitempty"`

	// LogoURL is an optional image URL rendered at the top of the home pages.
	// +optional
	// +kubebuilder:validation:Pattern=`^https?://`
	// +kubebuilder:validation:MaxLength=2048
	LogoURL string `json:"logoURL,omitempty"`
}

// Mesh describes how the frontdoor treats clients that are members of the
// WireGuard mesh.
type Mesh struct {
	// RedirectURL is the in-mesh URL trusted clients are redirected to upon
	// reaching the frontdoor. When unset, the unlocked page lists available
	// services instead of redirecting.
	// +optional
	// +kubebuilder:validation:Pattern=`^https?://`
	// +kubebuilder:validation:MaxLength=2048
	RedirectURL string `json:"redirectURL,omitempty"`

	// PeerVerification selects how the edge decides whether a client is
	// inside the WireGuard mesh.
	//
	//   - "cidr":   source-address matching (interim, NAT-unfriendly) — the
	//     current default until WireGuard peer keys are published.
	//   - "wireguard": the connecting client's WireGuard peer public key is
	//     checked against TrustedPeers. The edge resolves the peer owning the
	//     connection's tunnel IP via `wg show` (requires the edge to run on
	//     the host that terminates wg0) and refuses connections whose peer
	//     key is not trusted.
	// +kubebuilder:validation:Enum=cidr;wireguard
	// +kubebuilder:default=cidr
	// +optional
	PeerVerification string `json:"peerVerification,omitempty"`

	// TrustedPeers lists WireGuard peers allowed to reach this frontdoor
	// when peerVerification=wireguard. The controller publishes these from
	// the mesh topology it provisions; the edge enforces them per-request.
	// Empty list means "trust nothing in wireguard mode".
	// +optional
	TrustedPeers []TrustedPeer `json:"trustedPeers,omitempty"`
}

// TrustedPeer is a WireGuard peer whose key the edge accepts as in-mesh.
type TrustedPeer struct {
	// Name is a human label for diagnostics (e.g. "mac00", "do-droplet").
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	Name string `json:"name"`

	// PublicKey is the WireCurve25519 public key (base64, 44 chars) of the
	// peer. The edge only accepts connections whose verified peer key matches
	// one of these.
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9+/]{43}=$`
	PublicKey string `json:"publicKey"`

	// TunnelIP is the peer's WireGuard tunnel address (e.g. 10.88.0.5). The
	// edge uses this to map an incoming connection to its peer via `wg show`.
	// +kubebuilder:validation:Pattern=`^((25[0-5]|(2[0-4]|1[0-9]|[1-9]|)[0-9])(\.(25[0-5]|(2[0-4]|1[0-9]|[1-9]|)[0-9])){3})(\/([0-9]|[1-2][0-9]|3[0-2]))?$`
	// +optional
	TunnelIP string `json:"tunnelIP,omitempty"`
}

// FrontdoorStatus represents actual state of a Frontdoor as observed by the
// ingress-wg-controller.
type FrontdoorStatus struct {
	// ObservedGeneration reflects the generation of the most recently
	// observed Frontdoor spec.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Phase summarizes the frontdoor lifecycle from the control plane's view.
	// +kubebuilder:validation:Enum=Pending;Active;Degraded
	// +optional
	Phase string `json:"phase,omitempty"`

	// Conditions holds the list of conditions a Frontdoor has reached.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// Gateway reports runtime information about the bound edge gateway.
	// +optional
	Gateway *GatewayStatus `json:"gateway,omitempty"`

	// Heartbeat carries liveness information reported by the edge container
	// itself (uplink direction: edge -> cluster).
	// +optional
	Heartbeat *HeartbeatStatus `json:"heartbeat,omitempty"`

	// Probe carries controller-measured reachability results for the edge
	// (downlink direction: cluster -> edge).
	// +optional
	Probe *ProbeStatus `json:"probe,omitempty"`
}

// HeartbeatStatus is the edge-reported liveness block. Written exclusively by
// the edge container via surgical status patches; the controller never
// modifies these fields.
type HeartbeatStatus struct {
	// LastReport is when the edge last checked in.
	// +optional
	LastReport *metav1.Time `json:"lastReport,omitempty"`

	// UplinkRttMillis is the edge-measured round-trip time to the cluster
	// API in milliseconds (-1 when the last measurement failed).
	// +optional
	UplinkRttMillis int64 `json:"uplinkRttMillis,omitempty"`

	// AgentVersion is the version of the edge binary that reported.
	// +optional
	AgentVersion string `json:"agentVersion,omitempty"`
}

// ProbeStatus is the controller-measured reachability block. Written
// exclusively by the controller's prober.
type ProbeStatus struct {
	// LastProbeTime is when the edge was last probed.
	// +optional
	LastProbeTime *metav1.Time `json:"lastProbeTime,omitempty"`

	// Endpoint is the URL that was probed.
	// +optional
	Endpoint string `json:"endpoint,omitempty"`

	// RttMillis is the round-trip time of the last successful probe.
	// +optional
	RttMillis int64 `json:"rttMillis,omitempty"`

	// Success reflects the outcome of the last probe.
	// +optional
	Success bool `json:"success,omitempty"`

	// ConsecutiveFailures counts back-to-back failed probes (reset on
	// success). Useful for alerting thresholds downstream.
	// +optional
	ConsecutiveFailures int32 `json:"consecutiveFailures,omitempty"`
}

// GatewayStatus is the runtime state reported for a frontdoor's edge gateway.
type GatewayStatus struct {
	// Address is the public hostname where this frontdoor is reachable by
	// clients.
	// +optional
	Address string `json:"address,omitempty"`

	// IP is the resolved public IPv4 of the bound gateway droplet.
	// +optional
	IP string `json:"ip,omitempty"`

	// PowerState is the last observed power state of the droplet (DO reports
	// "active", "off", or transitional values).
	// +optional
	PowerState string `json:"powerState,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,shortName=fd
// +kubebuilder:printcolumn:name="Domain",type=string,JSONPath=`.spec.domain`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Address",type=string,JSONPath=`.status.gateway.address`
// +kubebuilder:printcolumn:name="Heartbeat",type=date,JSONPath=`.status.heartbeat.lastReport`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// Frontdoor maps a public subdomain/domain to a cloud VPS gateway and carries
// the branding metadata the edge container uses to render its home pages.
// A namespace may hold one or more Frontdoor resources.
type Frontdoor struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   FrontdoorSpec   `json:"spec,omitempty"`
	Status FrontdoorStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// FrontdoorList contains a list of Frontdoor.
type FrontdoorList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Frontdoor `json:"items"`
}

func init() {
	SchemeBuilder.Register(&Frontdoor{}, &FrontdoorList{})
}
