package placement

import (
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/yaml"

	"github.com/openshift/console-operator/pkg/api"
)

// Fixed placement-mode values that are not negotiable through the template:
// the CPO router's egress NetworkPolicy only allows traffic to pods carrying
// this label (on GKE Dataplane V2/Cilium, ipBlock CIDR rules don't cover
// intra-cluster pod IPs), and the HCP-namespace priority class convention.
const (
	requestServingComponentLabel = "hypershift.openshift.io/request-serving-component"
	requestServingComponentValue = "true"

	defaultPriorityClassName = "hypershift-control-plane"

	// Paths and sources of the guest CA bundles mounted from HCP-namespace
	// ConfigMaps: the guest KAS serving CA (ConfigMap root-ca, key ca.crt)
	// protects the off-cluster k8s resource proxy and terminal; the guest
	// service-serving CA (ConfigMap service-serving-ca, key service-ca.crt)
	// protects the Thanos/Alertmanager/plugin-backend proxies. These are
	// distinct signers and both objects already exist in the HCP namespace:
	// the operator mounts them, it does not create or sync them.
	GuestCAMountPath            = "/var/run/guest-ca"
	GuestCAConfigMapName        = "root-ca"
	GuestCAKey                  = "ca.crt"
	GuestServiceCAKey           = "service-ca.crt"
	GuestServiceCAConfigMapName = "service-serving-ca"

	// off-cluster bridge constants
	KASServiceName            = "kube-apiserver"
	KASServicePort            = 6443
	OffClusterThanosURL       = "https://thanos-querier.openshift-monitoring.svc:9091"
	OffClusterAlertmanagerURL = "https://alertmanager-main.openshift-monitoring.svc:9094"
	ConsoleSATokenMountPath   = "/var/run/console-sa"
	ConsoleSATokenFileName    = "token"

	KonnectivitySocks5ProxyAddr = "socks5://127.0.0.1:8090"

	// SchedulingConfigMapName is the ConfigMap, in the operand (HCP)
	// namespace on the deployment API, that carries the scheduling and
	// sidecar template for the operand pods. The control-plane operator
	// renders it per hosted cluster; the operator only reads it.
	SchedulingConfigMapName = "console-scheduling"
	schedulingConfigMapKey  = "scheduling"

	// defaults for the sidecar volume sources
	defaultKonnectivityKubeconfigSecret = "service-network-admin-kubeconfig"
	defaultKonnectivityProxyCertSecret  = "konnectivity-client"
	defaultKonnectivityProxyCAConfigMap = "konnectivity-ca-bundle"

	// defaultKonnectivityCommand is the sidecar command a real HCP's CPO
	// image serves; the rig's fake-konnectivity stand-in accepts the same
	// invocation.
	defaultKonnectivityCommand = "/usr/bin/control-plane-operator konnectivity-socks5-proxy run --prefer-ipv4=true"
)

// Scheduling is the operand scheduling and sidecar input for placement
// mode, parsed from the console-scheduling ConfigMap. It replaces the
// guest-derived scheduling (replicas/affinity/strategy from the guest
// Infrastructure CR, master node selector and tolerations), which is
// meaningless for a management-cluster workload.
type Scheduling struct {
	// Replicas defaults to 1, the safe default: without upstream
	// session-resilience work (the OIDC refresh-token approach is still an
	// open draft, openshift/console#17420) a request load-balanced to a
	// replica without the in-memory session forces a re-login. Multi-replica
	// also needs POD_NAME (already injected) for pod-specific session
	// cookies; set replicas explicitly once session resilience lands.
	Replicas *int32 `json:"replicas,omitempty"`
	// PriorityClassName defaults to hypershift-control-plane.
	PriorityClassName string `json:"priorityClassName,omitempty"`
	// NodeSelector replaces the manifest's master node selector when set;
	// an explicit empty map clears it.
	NodeSelector map[string]string `json:"nodeSelector,omitempty"`
	// Tolerations replaces the manifest's master tolerations when set.
	Tolerations []corev1.Toleration `json:"tolerations,omitempty"`
	// PodLabels are merged onto the pod template (the required
	// request-serving-component label is always applied and wins).
	PodLabels map[string]string `json:"podLabels,omitempty"`
	// KubeAPIServerEndpoint is the guest kube-apiserver endpoint the
	// off-cluster bridge dials (host:port). Defaults to the in-namespace
	// HCP service, kube-apiserver.<operand-namespace>.svc:6443; set it when
	// the guest API is reached differently.
	KubeAPIServerEndpoint string `json:"kubeAPIServerEndpoint,omitempty"`

	// OIDCIssuerURL is the OIDC issuer URL the platform (CPO) renders from
	// the HostedCluster configuration — the trust source for the bridge's
	// NO_PROXY issuer entry (see the deployment emission's
	// withOffClusterProxyEnv). It is deliberately NOT the guest
	// Authentication CR's mirror: a guest admin can tamper with that
	// mirror until HCCO reverts it, and a tampered issuer host on NO_PROXY
	// is a direct dial into the management network. A full URL
	// (https://host[:port][/path]); only the host is used. Empty or absent
	// fails closed: no issuer entry is added, the issuer dial rides the
	// konnectivity tunnel and login fails visibly until the platform
	// template carries the field.
	OIDCIssuerURL string `json:"oidcIssuerURL,omitempty"`

	// KonnectivitySidecar, when its image is set, adds the
	// konnectivity-proxy-socks5 sidecar that tunnels the bridge's service
	// proxies into the guest service network. CPO cannot inject it into an
	// operator-owned Deployment, so the operator emits it itself.
	KonnectivitySidecar *KonnectivitySidecar `json:"konnectivitySidecar,omitempty"`
	// TokenMinterSidecar, when its image is set, adds the token-minter
	// native sidecar minting a token for the guest console ServiceAccount
	// (created by the minter if absent), giving the bridge's own backend
	// calls a real identity instead of system:anonymous.
	TokenMinterSidecar *TokenMinterSidecar `json:"tokenMinterSidecar,omitempty"`
}

// KonnectivitySidecar parameterizes the konnectivity socks5 proxy sidecar.
type KonnectivitySidecar struct {
	Image string `json:"image,omitempty"`
	// Command is the sidecar's container command, one whitespace-separated
	// string. Defaults to the control-plane operator's
	// konnectivity-socks5-proxy invocation; set it when a different image
	// entrypoint or different arguments are needed.
	Command string `json:"command,omitempty"`
	// KubeconfigSecret defaults to service-network-admin-kubeconfig.
	KubeconfigSecret string `json:"kubeconfigSecret,omitempty"`
	// ProxyCertSecret defaults to konnectivity-client.
	ProxyCertSecret string `json:"proxyCertSecret,omitempty"`
	// ProxyCAConfigMap defaults to konnectivity-ca-bundle.
	ProxyCAConfigMap string `json:"proxyCAConfigMap,omitempty"`
}

// TokenMinterSidecar parameterizes the guest console SA token-minter sidecar.
type TokenMinterSidecar struct {
	Image string `json:"image,omitempty"`
	// Audience is the token audience; the guest KAS accepts SA tokens whose
	// audience is the cluster issuer URL. Required when the sidecar is used.
	Audience string `json:"audience,omitempty"`
	// ServiceAccountNamespace defaults to the identity namespace
	// (openshift-console on the guest).
	ServiceAccountNamespace string `json:"serviceAccountNamespace,omitempty"`
	// ServiceAccountName defaults to console.
	ServiceAccountName string `json:"serviceAccountName,omitempty"`
	// KubeconfigSecret defaults to service-network-admin-kubeconfig.
	KubeconfigSecret string `json:"kubeconfigSecret,omitempty"`
}

// ParseScheduling decodes the scheduling template from the console-scheduling
// ConfigMap. A missing ConfigMap or key is not an error: it yields nil and
// the placement defaults apply. A configured token-minter sidecar without
// an audience is an error: the guest KAS only accepts service-account
// tokens whose audience is the cluster issuer, so a minter without one
// mints tokens the guest rejects. A template without the konnectivity
// sidecar is an error too: it is mandatory in control-plane placement —
// without the socks5 tunnel the bridge's plugin/thanos/alertmanager proxy
// URLs resolve in the management cluster's DNS (an SSRF-shaped hole into
// the management cluster's services).
func ParseScheduling(cm *corev1.ConfigMap) (*Scheduling, error) {
	if cm == nil {
		return nil, nil
	}
	raw, ok := cm.Data[schedulingConfigMapKey]
	if !ok || raw == "" {
		return nil, nil
	}
	s := &Scheduling{}
	if err := yaml.UnmarshalStrict([]byte(raw), s); err != nil {
		return nil, fmt.Errorf("parsing %s/%s key %q: %w", cm.Namespace, cm.Name, schedulingConfigMapKey, err)
	}
	if s.TokenMinterSidecar != nil && s.TokenMinterSidecar.Image != "" && s.TokenMinterSidecar.Audience == "" {
		return nil, fmt.Errorf("parsing %s/%s key %q: tokenMinterSidecar.audience is required when the token-minter sidecar is configured", cm.Namespace, cm.Name, schedulingConfigMapKey)
	}
	if s.KonnectivitySidecar == nil || s.KonnectivitySidecar.Image == "" {
		return nil, fmt.Errorf("parsing %s/%s key %q: konnectivitySidecar.image is required — control-plane placement without the konnectivity sidecar leaves the bridge's service proxies dialing the management cluster's DNS", cm.Namespace, cm.Name, schedulingConfigMapKey)
	}
	return s, nil
}

// KonnectivityRequired is the error returned for a missing scheduling
// template in control-plane placement: the konnectivity sidecar is
// mandatory (see ParseScheduling).
func KonnectivityRequired(cmName, cmNamespace string) error {
	return fmt.Errorf("reading the scheduling template %s/%s: control-plane placement requires it with a konnectivity sidecar (konnectivitySidecar.image)", cmNamespace, cmName)
}

// EffectiveReplicas returns the replica count to apply. An explicit
// replicas: 0 is coerced to 1: a management-side console with zero replicas
// is indistinguishable from an outage for the hosted cluster's users, and
// the HostedCluster lifecycle (not the scheduling template) is the way to
// tear the operand down.
func (s *Scheduling) EffectiveReplicas() int32 {
	if s == nil || s.Replicas == nil || *s.Replicas < 1 {
		return 1
	}
	return *s.Replicas
}

// EffectivePriorityClassName returns the priority class to apply.
func (s *Scheduling) EffectivePriorityClassName() string {
	if s == nil || s.PriorityClassName == "" {
		return defaultPriorityClassName
	}
	return s.PriorityClassName
}

// EffectiveNodeSelector returns the node selector to apply (nil clears the
// manifest's master selector).
func (s *Scheduling) EffectiveNodeSelector() map[string]string {
	if s == nil {
		return nil
	}
	return s.NodeSelector
}

// EffectiveTolerations returns the tolerations to apply.
func (s *Scheduling) EffectiveTolerations() []corev1.Toleration {
	if s == nil {
		return nil
	}
	return s.Tolerations
}

// EffectiveKubeAPIServerEndpoint returns the guest kube-apiserver endpoint
// the off-cluster bridge dials: the template value, or the in-namespace HCP
// service by default.
func (s *Scheduling) EffectiveKubeAPIServerEndpoint() string {
	if s != nil && s.KubeAPIServerEndpoint != "" {
		return s.KubeAPIServerEndpoint
	}
	return fmt.Sprintf("%s.%s.svc:%d", KASServiceName, api.OperandNamespace(), KASServicePort)
}

// EffectivePodLabels returns the labels to merge onto the pod template. The
// request-serving-component label is load-bearing (router egress
// NetworkPolicy) and always applied.
func (s *Scheduling) EffectivePodLabels() map[string]string {
	labels := map[string]string{
		requestServingComponentLabel: requestServingComponentValue,
	}
	if s != nil {
		for k, v := range s.PodLabels {
			if k == requestServingComponentLabel {
				continue
			}
			labels[k] = v
		}
	}
	return labels
}

// Konnectivity returns the konnectivity sidecar config with defaults filled.
func (s *Scheduling) Konnectivity() *KonnectivitySidecar {
	if s == nil || s.KonnectivitySidecar == nil || s.KonnectivitySidecar.Image == "" {
		return nil
	}
	k := *s.KonnectivitySidecar
	if k.KubeconfigSecret == "" {
		k.KubeconfigSecret = defaultKonnectivityKubeconfigSecret
	}
	if k.ProxyCertSecret == "" {
		k.ProxyCertSecret = defaultKonnectivityProxyCertSecret
	}
	if k.ProxyCAConfigMap == "" {
		k.ProxyCAConfigMap = defaultKonnectivityProxyCAConfigMap
	}
	if k.Command == "" {
		k.Command = defaultKonnectivityCommand
	}
	return &k
}

// TokenMinter returns the token-minter sidecar config with defaults filled,
// or nil when it is not configured.
func (s *Scheduling) TokenMinter() *TokenMinterSidecar {
	if s == nil || s.TokenMinterSidecar == nil || s.TokenMinterSidecar.Image == "" {
		return nil
	}
	t := *s.TokenMinterSidecar
	if t.ServiceAccountNamespace == "" {
		t.ServiceAccountNamespace = api.ConfigClusterConsoleNamespace
	}
	if t.ServiceAccountName == "" {
		t.ServiceAccountName = api.OpenShiftConsoleName
	}
	if t.KubeconfigSecret == "" {
		t.KubeconfigSecret = defaultKonnectivityKubeconfigSecret
	}
	return &t
}
