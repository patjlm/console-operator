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

	// defaults for the sidecar parameterization; the experiment shapes
	defaultKonnectivityKubeconfigSecret = "service-network-admin-kubeconfig"
	defaultKonnectivityProxyCertSecret  = "konnectivity-client"
	defaultKonnectivityProxyCAConfigMap = "konnectivity-ca-bundle"
)

// Scheduling is the operand scheduling and sidecar input for placement
// mode, parsed from the console-scheduling ConfigMap. It replaces the
// guest-derived scheduling (replicas/affinity/strategy from the guest
// Infrastructure CR, master node selector and tolerations), which is
// meaningless for a management-cluster workload.
type Scheduling struct {
	// Replicas defaults to 2. Multi-replica is safe: the bridge reloads
	// sessions from the refresh-token cookie and POD_NAME makes session
	// cookies pod-specific.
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
// the placement defaults apply.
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
	return s, nil
}

// EffectiveReplicas returns the replica count to apply.
func (s *Scheduling) EffectiveReplicas() int32 {
	if s == nil || s.Replicas == nil || *s.Replicas < 1 {
		return 2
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
