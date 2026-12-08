package deployment

import (
	"fmt"
	"net"
	"net/url"
	"path"
	"slices"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	configv1 "github.com/openshift/api/config/v1"
	"k8s.io/klog/v2"

	"github.com/openshift/console-operator/pkg/console/placement"
	infrastructuresub "github.com/openshift/console-operator/pkg/console/subresource/infrastructure"
	"github.com/openshift/console-operator/pkg/console/subresource/util"
)

// OAuthProxyImageEnv is the env var carrying the oauth-proxy image for the
// downloads TLS sidecar (a CPO/deployer deliverable; the release payload's
// console-operator image does not carry oauth-proxy).
const OAuthProxyImageEnv = "OAUTH_PROXY_IMAGE"

// HasDownloadsTLSProxy reports whether the downloads oauth-proxy TLS
// sidecar will be emitted (OAUTH_PROXY_IMAGE set on the operator). The
// downloads pod listens on plain HTTP :8080 by itself; only the sidecar
// terminates TLS on :8443.
func HasDownloadsTLSProxy() bool {
	return util.GetImageEnv(OAuthProxyImageEnv) != ""
}

const (
	konnectivitySidecarName      = "konnectivity-proxy-socks5"
	tokenMinterSidecarName       = "console-sa-token-minter"
	konnectivityKubeconfigVolume = "konnectivity-kubeconfig"
	tokenMinterKubeconfigVolume  = "token-minter-kubeconfig"
	konnectivityProxyCertVolume  = "konnectivity-proxy-cert"
	konnectivityProxyCAVolume    = "konnectivity-proxy-ca"
	konnectivityTmpVolume        = "konnectivity-tmp"
	consoleSATokenVolume         = "console-sa-token"
	// downloadsServingCertVolume backs the downloads TLS sidecar's
	// /var/serving-cert mount. It is deliberately NOT the console
	// serving-cert volume: the sidecar mounts its own secret
	// (--downloads-serving-cert-secret, default
	// console-downloads-serving-cert) whose certificate covers only the
	// downloads hostname — a shared certificate validating both origins
	// lets browsers HTTP/2-coalesce same-IP connections and land downloads
	// requests on the console bridge's auth flow.
	downloadsServingCertVolume  = "downloads-serving-cert"
	konnectivityKubeconfigMount = "/etc/kubernetes/secrets/kubeconfig"
	tokenMinterKubeconfigMount  = "/etc/kubernetes/token-minter-kubeconfig"
	nonRootUID                  = 1001
	secretDefaultMode           = 0o640
)

// withPlacementScheduling applies the operator-side scheduling input to an
// operand deployment in placement mode, replacing the guest-derived values
// (replicas/affinity/strategy from the guest Infrastructure, the manifest's
// master node selector and tolerations, and the OCP
// system-cluster-critical priority class), which are meaningless for a
// management-cluster workload.
func withPlacementScheduling(deployment *appsv1.Deployment, scheduling *placement.Scheduling) {
	replicas := scheduling.EffectiveReplicas()
	deployment.Spec.Replicas = &replicas

	podSpec := &deployment.Spec.Template.Spec
	podSpec.NodeSelector = scheduling.EffectiveNodeSelector()
	podSpec.Tolerations = scheduling.EffectiveTolerations()
	podSpec.PriorityClassName = scheduling.EffectivePriorityClassName()
	// guest-derived pod anti-affinity and rollout strategy are dropped with
	// the rest of the guest-derived scheduling; the management cluster's
	// scheduler places the pods

	if deployment.Spec.Template.Labels == nil {
		deployment.Spec.Template.Labels = map[string]string{}
	}
	for k, v := range scheduling.EffectivePodLabels() {
		deployment.Spec.Template.Labels[k] = v
	}

	// Operand ServiceAccount policy: the operator-created operand SAs carry
	// no imagePullSecrets in the HCP namespace (401 ErrImagePull), while the
	// namespace default SA inherits the CPO pull secret. Neither the bridge
	// nor the download-server needs a management-cluster API identity, so
	// the pods run on the default SA with the token not mounted (the
	// downloads pod re-enables the mount when its oauth-proxy TLS sidecar is
	// present — see withDownloadsPlacement).
	podSpec.ServiceAccountName = ""
	// the manifests carry the deprecated serviceAccount alias too; the API
	// server defaults serviceAccountName from it, so clearing only
	// ServiceAccountName leaves the pod on the operand SA
	podSpec.DeprecatedServiceAccount = ""
	automount := false
	podSpec.AutomountServiceAccountToken = &automount

	// The sidecars run as UID 1001 and the secret volumes are mounted
	// 0o640: on a non-OpenShift management cluster nothing injects a pod
	// fsGroup (OpenShift's restricted SCCs do), so without an explicit one
	// the kubelet leaves the files root-owned and the sidecars cannot read
	// their kubeconfigs. The bridge image also runs as 1001, so group read
	// covers every container in the pod.
	if podSpec.SecurityContext == nil {
		podSpec.SecurityContext = &corev1.PodSecurityContext{}
	}
	fsGroup := int64(nonRootUID)
	podSpec.SecurityContext.FSGroup = &fsGroup
}

// withOffClusterBridgeArgs appends the bridge flags for off-cluster mode.
// Where console-config.yaml already carries a setting (branding, plugins,
// auth, session keys, serving cert paths, masterPublicURL) it is emitted
// through the config; these flags exist only because the config file does
// not carry them.
func withOffClusterBridgeArgs(deployment *appsv1.Deployment, infrastructureConfig *configv1.Infrastructure, scheduling *placement.Scheduling) {
	args := []string{
		"-k8s-mode=off-cluster",
		fmt.Sprintf("-k8s-mode-off-cluster-endpoint=https://%s", scheduling.EffectiveKubeAPIServerEndpoint()),
		fmt.Sprintf("-k8s-public-endpoint=%s", infrastructuresub.GetAPIServerURL(infrastructureConfig)),
		"-ca-file=" + path.Join(placement.GuestCAMountPath, placement.GuestCAKey),
		"-k8s-mode-off-cluster-thanos=" + placement.OffClusterThanosURL,
		"-k8s-mode-off-cluster-alertmanager=" + placement.OffClusterAlertmanagerURL,
	}
	if scheduling.TokenMinter() != nil {
		args = append(args, "-k8s-mode-off-cluster-service-account-bearer-token-file="+path.Join(placement.ConsoleSATokenMountPath, placement.ConsoleSATokenFileName))
	}
	deployment.Spec.Template.Spec.Containers[0].Command = append(deployment.Spec.Template.Spec.Containers[0].Command, args...)
}

// cloudAPISuffixes lists the public cloud-API domain suffixes the bridge
// dials directly, mirroring the konnectivity socks5 proxy's IsCloudAPI
// allowlist (support/konnectivityproxy/dialer.go in the hypershift
// checkout): the OIDC token and JWKS endpoints the bridge learns at
// runtime from the discovery document (oauth2.googleapis.com,
// www.googleapis.com) sit under these suffixes but are not the issuer
// host, so the issuer entry alone does not cover them. With the suffixes
// in NO_PROXY the bridge's http.ProxyFromEnvironment dials them
// directly, bypassing the sidecar — a zero-worker guest has no
// konnectivity agents to tunnel through.
//
// Drift risk: this copy must track the upstream allowlist. The
// platform-aligned long-term shape is the sidecar's
// --connect-directly-to-cloud-apis flag with its own allowlist (which
// arrives with the rebase onto main carrying PR #10441); until then
// .googleapis.com is included here even though our hypershift base
// predates #10441, because Google is the IdP this bridge must reach.
var cloudAPISuffixes = []string{
	"amazonaws.com",       // AWS
	"c2s.ic.gov",          // AWS ISO
	"hci.ic.gov",          // AWS ISOB
	"sc2s.sgov.gov",       // AWS ISOB.eUS
	"microsoftonline.com", // Azure AD
	"azure.com",           // Azure
	"cloud.ibm.com",       // IBM Cloud
	"googleapis.com",      // GCP (upstream PR #10441)
}

// withOffClusterProxyEnv replaces the guest-cluster proxy env with the
// konnectivity socks5 tunnel: service-proxy dials (Thanos, Alertmanager,
// plugin backends) ride the sidecar into the guest service network, while
// NO_PROXY keeps the guest KAS dial (the effective endpoint's host), the
// OIDC issuer host, and the cloud-API domain suffixes direct. The issuer
// and the token/JWKS endpoints under the cloud suffixes are public IdP
// endpoints the bridge reaches at startup or during login, and the
// konnectivity agents run on guest worker nodes — a zero-worker guest has
// none, so a tunneled dial can never succeed.
//
// The issuer host comes from the SCHEDULING TEMPLATE (CPO renders the
// HostedCluster-configured issuer there), never from the guest
// Authentication CR mirror: a guest admin can tamper with the mirror until
// HCCO reverts it, and a tampered issuer host on NO_PROXY is a direct dial
// into the management network. With no template issuer the operator FAILS
// CLOSED — no issuer entry is added, the issuer dial rides the tunnel and
// login fails visibly until the platform template carries the field.
func withOffClusterProxyEnv(deployment *appsv1.Deployment, scheduling *placement.Scheduling) {
	kasHost := scheduling.EffectiveKubeAPIServerEndpoint()
	if host, _, err := net.SplitHostPort(kasHost); err == nil {
		kasHost = host
	}
	noProxy := []string{kasHost}
	if issuerHost := schedulingIssuerHost(scheduling); issuerHost != "" && issuerHost != kasHost {
		noProxy = append(noProxy, issuerHost)
	}
	// Cloud-API suffixes after the issuer host, before the loopback
	// entries. Go's NO_PROXY matcher (golang.org/x/net/http/httpproxy,
	// behind the bridge's http.ProxyFromEnvironment) treats a bare
	// "domain.com" entry as matching the host itself and any subdomain
	// ("foo.domain.com"), which is the suffix shape these need. The guard
	// keeps the issuer or KAS host from duplicating an entry verbatim.
	for _, suffix := range cloudAPISuffixes {
		if !slices.Contains(noProxy, suffix) {
			noProxy = append(noProxy, suffix)
		}
	}
	noProxy = append(noProxy, "localhost", "127.0.0.1")
	deployment.Spec.Template.Spec.Containers[0].Env = append(
		deployment.Spec.Template.Spec.Containers[0].Env,
		corev1.EnvVar{Name: "HTTP_PROXY", Value: placement.KonnectivitySocks5ProxyAddr},
		corev1.EnvVar{Name: "HTTPS_PROXY", Value: placement.KonnectivitySocks5ProxyAddr},
		corev1.EnvVar{Name: "NO_PROXY", Value: strings.Join(noProxy, ",")},
	)
}

// schedulingIssuerHost returns the host of the platform-rendered OIDC
// issuer URL from the scheduling template (see withOffClusterProxyEnv for
// why this is the trust source), or "" when the template carries no usable
// issuer — the fail-closed shape: no NO_PROXY entry is added.
func schedulingIssuerHost(scheduling *placement.Scheduling) string {
	if scheduling == nil || scheduling.OIDCIssuerURL == "" {
		return ""
	}
	issuerURL, err := url.Parse(scheduling.OIDCIssuerURL)
	if err != nil || issuerURL.Hostname() == "" {
		klog.Warningf("the scheduling template carries an unparseable oidcIssuerURL %q: no NO_PROXY issuer entry is added (the issuer dial rides the konnectivity tunnel)", scheduling.OIDCIssuerURL)
		return ""
	}
	return issuerURL.Hostname()
}

// placementVolumes returns the sidecar-only volumes of the placement-mode
// bridge pod (the guest CA and the shared token file are mounted on the
// bridge container itself and are built by withConsoleVolumes).
func placementVolumes(scheduling *placement.Scheduling) []corev1.Volume {
	var volumes []corev1.Volume
	defaultMode := int32(secretDefaultMode)

	if konnectivity := scheduling.Konnectivity(); konnectivity != nil {
		volumes = append(volumes,
			corev1.Volume{
				Name: konnectivityKubeconfigVolume,
				VolumeSource: corev1.VolumeSource{
					Secret: &corev1.SecretVolumeSource{
						SecretName:  konnectivity.KubeconfigSecret,
						DefaultMode: &defaultMode,
					},
				},
			},
			corev1.Volume{
				Name: konnectivityProxyCertVolume,
				VolumeSource: corev1.VolumeSource{
					Secret: &corev1.SecretVolumeSource{
						SecretName:  konnectivity.ProxyCertSecret,
						DefaultMode: &defaultMode,
					},
				},
			},
			corev1.Volume{
				Name: konnectivityProxyCAVolume,
				VolumeSource: corev1.VolumeSource{
					ConfigMap: &corev1.ConfigMapVolumeSource{
						LocalObjectReference: corev1.LocalObjectReference{Name: konnectivity.ProxyCAConfigMap},
					},
				},
			},
			corev1.Volume{
				Name: konnectivityTmpVolume,
				VolumeSource: corev1.VolumeSource{
					EmptyDir: &corev1.EmptyDirVolumeSource{},
				},
			},
		)
	}

	// the token-minter's kubeconfig: its own volume unless it names the
	// same secret as the konnectivity sidecar (then the shared
	// konnectivity-kubeconfig volume backs both, and the minter mounts it
	// at its own path)
	if m := scheduling.TokenMinter(); m != nil && tokenMinterKubeconfigVolumeName(scheduling) == tokenMinterKubeconfigVolume {
		volumes = append(volumes, corev1.Volume{
			Name: tokenMinterKubeconfigVolume,
			VolumeSource: corev1.VolumeSource{
				Secret: &corev1.SecretVolumeSource{
					SecretName:  m.KubeconfigSecret,
					DefaultMode: &defaultMode,
				},
			},
		})
	}

	return volumes
}

// tokenMinterKubeconfigVolumeName returns the volume backing the
// token-minter's kubeconfig mount: the shared konnectivity volume when both
// sidecars name the same secret, the minter's own volume otherwise. The
// minter must not depend on the konnectivity volume existing: the
// konnectivity-kubeconfig volume is only emitted when the konnectivity
// sidecar is configured.
func tokenMinterKubeconfigVolumeName(scheduling *placement.Scheduling) string {
	m := scheduling.TokenMinter()
	if m == nil {
		return ""
	}
	if k := scheduling.Konnectivity(); k != nil && k.KubeconfigSecret == m.KubeconfigSecret {
		return konnectivityKubeconfigVolume
	}
	return tokenMinterKubeconfigVolume
}

// withPlacementSidecars appends the konnectivity socks5 proxy sidecar and
// the token-minter native sidecar to the bridge pod. The operator must emit
// both itself: CPO's framework injection applies to Deployments CPO creates,
// and the bridge Deployment is operator-owned and continuously reconciled.
func withPlacementSidecars(deployment *appsv1.Deployment, scheduling *placement.Scheduling) {
	if konnectivity := scheduling.Konnectivity(); konnectivity != nil {
		deployment.Spec.Template.Spec.Containers = append(deployment.Spec.Template.Spec.Containers, konnectivitySidecar(konnectivity))
	}
	if minter := scheduling.TokenMinter(); minter != nil {
		deployment.Spec.Template.Spec.InitContainers = append(deployment.Spec.Template.Spec.InitContainers,
			tokenMinterSidecar(minter, tokenMinterKubeconfigVolumeName(scheduling)))
	}
}

func konnectivitySidecar(k *placement.KonnectivitySidecar) corev1.Container {
	return corev1.Container{
		Name:  konnectivitySidecarName,
		Image: k.Image,
		// the command comes from the scheduling template (one
		// whitespace-separated string; the default is the control-plane
		// operator's konnectivity-socks5-proxy invocation)
		Command: strings.Fields(k.Command),
		Env:     []corev1.EnvVar{{Name: "KUBECONFIG", Value: konnectivityKubeconfigMount + "/kubeconfig"}},
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("10m"),
				corev1.ResourceMemory: resource.MustParse("30Mi"),
			},
		},
		VolumeMounts: []corev1.VolumeMount{
			{Name: konnectivityKubeconfigVolume, MountPath: konnectivityKubeconfigMount},
			{Name: konnectivityProxyCertVolume, MountPath: "/etc/konnectivity/proxy-client"},
			{Name: konnectivityProxyCAVolume, MountPath: "/etc/konnectivity/proxy-ca"},
			{Name: konnectivityTmpVolume, MountPath: "/tmp"},
		},
		SecurityContext:          restrictedSecurityContext(),
		TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
	}
}

func tokenMinterSidecar(m *placement.TokenMinterSidecar, kubeconfigVolume string) corev1.Container {
	return corev1.Container{
		Name:  tokenMinterSidecarName,
		Image: m.Image,
		// the image is the combined hypershift image whose entrypoint is
		// /usr/bin/hypershift; the flags below belong to the token-minter
		// subcommand, so the command must be explicit (matching the
		// framework's InjectTokenMinterContainer shape in
		// support/controlplane-component/token-minter-container.go)
		Command: []string{"/usr/bin/control-plane-operator", "token-minter"},
		// native sidecar (K8s >= 1.29), matching the framework's
		// InjectTokenMinterContainer shape; restartPolicy=Always is what
		// makes it a sidecar (and what permits the startupProbe, which
		// blocks the bridge until the token file exists)
		RestartPolicy: &[]corev1.ContainerRestartPolicy{corev1.ContainerRestartPolicyAlways}[0],
		Args: []string{
			fmt.Sprintf("--service-account-namespace=%s", m.ServiceAccountNamespace),
			fmt.Sprintf("--service-account-name=%s", m.ServiceAccountName),
			fmt.Sprintf("--token-audience=%s", m.Audience),
			fmt.Sprintf("--token-file=%s", path.Join(placement.ConsoleSATokenMountPath, placement.ConsoleSATokenFileName)),
			fmt.Sprintf("--kubeconfig=%s/kubeconfig", tokenMinterKubeconfigMount),
		},
		StartupProbe: &corev1.Probe{
			ProbeHandler: corev1.ProbeHandler{
				Exec: &corev1.ExecAction{Command: []string{"test", "-f", path.Join(placement.ConsoleSATokenMountPath, placement.ConsoleSATokenFileName)}},
			},
			PeriodSeconds:    1,
			FailureThreshold: 30,
		},
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("10m"),
				corev1.ResourceMemory: resource.MustParse("30Mi"),
			},
		},
		VolumeMounts: []corev1.VolumeMount{
			{Name: consoleSATokenVolume, MountPath: placement.ConsoleSATokenMountPath},
			{Name: kubeconfigVolume, MountPath: tokenMinterKubeconfigMount},
		},
		SecurityContext:          restrictedSecurityContext(),
		TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
	}
}

func restrictedSecurityContext() *corev1.SecurityContext {
	runAsNonRoot := true
	runAsUser := int64(nonRootUID)
	readOnlyRootFilesystem := true
	allowPrivilegeEscalation := false
	return &corev1.SecurityContext{
		RunAsNonRoot:             &runAsNonRoot,
		RunAsUser:                &runAsUser,
		ReadOnlyRootFilesystem:   &readOnlyRootFilesystem,
		AllowPrivilegeEscalation: &allowPrivilegeEscalation,
		Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
	}
}

// withDownloadsPlacement applies the placement-mode adaptations to the
// downloads deployment: scheduling input, non-root UID and ephemeral-storage
// sizing for the cli-artifacts download-server, and the TLS-terminating
// oauth-proxy sidecar (the platform router is TLS-passthrough only and
// cannot do the upstream edge termination).
func withDownloadsPlacement(deployment *appsv1.Deployment, opts *placement.Options, scheduling *placement.Scheduling, downloadsServingCertSecretName string) {
	withPlacementScheduling(deployment, scheduling)

	container := &deployment.Spec.Template.Spec.Containers[0]
	// cli-artifacts defaults to root while the pod sets runAsNonRoot, and
	// startup generates .tar+.zip for every oc binary (~3.2 GB observed)
	// into an emptyDir; without an explicit request, GKE Autopilot's 1Gi
	// default limit causes a continuous evict/replace loop.
	container.SecurityContext = restrictedSecurityContext()
	ephemeralStorage := resource.MustParse("6Gi")
	container.Resources = corev1.ResourceRequirements{
		Requests: corev1.ResourceList{corev1.ResourceEphemeralStorage: ephemeralStorage.DeepCopy()},
		Limits:   corev1.ResourceList{corev1.ResourceEphemeralStorage: ephemeralStorage.DeepCopy()},
	}

	if oauthProxyImage := util.GetImageEnv(OAuthProxyImageEnv); oauthProxyImage != "" {
		// the sidecar mounts its OWN serving-cert secret, never the
		// console one: both hostnames can share one router LB IP behind
		// SNI-routed TLS passthrough, and browsers HTTP/2-coalesce
		// same-IP connections — a certificate whose SANs validate both
		// origins lets a downloads request ride the console connection
		// and land on the bridge's auth flow (missing_state). Each
		// certificate covers exactly its own hostname — the effective
		// name here is the carried guest certificate when a custom
		// downloads hostname is active and that certificate covers it
		// (one guest certificate covering both custom hostnames is the
		// documented requirement — a guest choice, not a platform
		// merge); otherwise the platform downloads secret.
		deployment.Spec.Template.Spec.Containers = append(deployment.Spec.Template.Spec.Containers,
			downloadsTLSProxySidecar(oauthProxyImage, downloadsServingCertSecretName))
		// The oauth-proxy sidecar unconditionally builds a Kubernetes
		// client at startup (its OpenShift provider resolves the review URL
		// and watches the OAuth serving cert), and the in-cluster service
		// account is the only client source it has — without the mounted
		// token it exits with "unable to load OpenShift configuration"
		// before ever serving. Authentication is bypassed for every path
		// (-skip-auth-regex=^/), so the token only enables client
		// construction; the bridge pod keeps its token unmounted.
		automount := true
		deployment.Spec.Template.Spec.AutomountServiceAccountToken = &automount
		defaultMode := int32(secretDefaultMode)
		deployment.Spec.Template.Spec.Volumes = append(deployment.Spec.Template.Spec.Volumes,
			corev1.Volume{
				Name: downloadsServingCertVolume,
				VolumeSource: corev1.VolumeSource{
					Secret: &corev1.SecretVolumeSource{
						SecretName:  downloadsServingCertSecretName,
						DefaultMode: &defaultMode,
					},
				},
			})
	}
}

func downloadsTLSProxySidecar(image, servingCertSecretName string) corev1.Container {
	return corev1.Container{
		Name:            "tls-proxy",
		Image:           image,
		ImagePullPolicy: corev1.PullIfNotPresent,
		Ports:           []corev1.ContainerPort{{Name: "https", ContainerPort: 8443, Protocol: corev1.ProtocolTCP}},
		Args: []string{
			// -provider=openshift stays, deliberately: it is the ONLY provider
			// value openshift/oauth-proxy recognizes (anything else exits at
			// startup), and its Complete() unconditionally starts a ConfigMap
			// informer on openshift-config-managed/oauth-serving-cert. On a
			// non-OpenShift management cluster that informer has no RBAC and
			// its reflector logs a forbidden error roughly every 45s — accepted
			// noise: no provider-less mode exists in the proxy source, and the
			// RBAC alternative would mean the operator creating a foreign
			// namespace and role on the management cluster (platform
			// territory; the namespace does not exist on GKE-style hosts).
			// TLS termination is unaffected; auth is fully bypassed below.
			"-provider=openshift",
			"-https-address=:8443",
			"-http-address=",
			"-upstream=http://127.0.0.1:8080",
			"-tls-cert=/var/serving-cert/tls.crt",
			"-tls-key=/var/serving-cert/tls.key",
			// auth is disabled: bypass authentication for every path so the
			// proxy is a pure TLS terminator
			"-skip-auth-regex=^/",
			// oauth-proxy's config validation requires these even with
			// -skip-auth-regex=^/; they are never used
			"-client-id=unused",
			"-client-secret=unused",
			"-cookie-secret=unused",
		},
		VolumeMounts: []corev1.VolumeMount{{Name: downloadsServingCertVolume, MountPath: "/var/serving-cert", ReadOnly: true}},
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("10m"),
				corev1.ResourceMemory: resource.MustParse("50Mi"),
			},
		},
		SecurityContext:          restrictedSecurityContext(),
		TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
	}
}
