package deployment

import (
	"context"
	"crypto/sha256"
	"fmt"
	"slices"

	// kube
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	appsclientv1 "k8s.io/client-go/kubernetes/typed/apps/v1"
	"k8s.io/klog/v2"

	// openshift
	configv1 "github.com/openshift/api/config/v1"
	operatorv1 "github.com/openshift/api/operator/v1"
	"github.com/openshift/console-operator/bindata"
	"github.com/openshift/console-operator/pkg/api"
	"github.com/openshift/console-operator/pkg/console/placement"
	"github.com/openshift/console-operator/pkg/console/subresource/util"
	"github.com/openshift/library-go/pkg/operator/resource/resourceread"
)

const (
	ConsoleOauthConfigName    = "console-oauth-config"
	DefaultConsoleReplicas    = 2
	SingleNodeConsoleReplicas = 1
)

const (
	configMapResourceVersionAnnotation             = "console.openshift.io/console-config-version"
	proxyConfigResourceVersionAnnotation           = "console.openshift.io/proxy-config-version"
	infrastructureConfigResourceVersionAnnotation  = "console.openshift.io/infrastructure-config-version"
	serviceCAConfigMapResourceVersionAnnotation    = "console.openshift.io/service-ca-config-version"
	trustedCAConfigMapResourceVersionAnnotation    = "console.openshift.io/trusted-ca-config-version"
	secretResourceVersionAnnotation                = "console.openshift.io/oauth-secret-version"
	consoleImageAnnotation                         = "console.openshift.io/image"
	authnConfigVersionAnnotation                   = "console.openshift.io/authentication-config-version"
	authnCATrustConfigMapResourceVersionAnnotation = "console.openshift.io/authn-ca-trust-config-version"
	sessionSecretRVAnnotation                      = "console.openshift.io/session-secret-version"
	servingCertSecretResourceVersionAnnotation     = "console.openshift.io/serving-cert-secret-version"
)

var (
	resourceAnnotations = []string{
		configMapResourceVersionAnnotation,
		proxyConfigResourceVersionAnnotation,
		infrastructureConfigResourceVersionAnnotation,
		serviceCAConfigMapResourceVersionAnnotation,
		authnCATrustConfigMapResourceVersionAnnotation,
		trustedCAConfigMapResourceVersionAnnotation,
		secretResourceVersionAnnotation,
		consoleImageAnnotation,
		servingCertSecretResourceVersionAnnotation,
	}
)

type volumeConfig struct {
	name     string
	readOnly bool
	path     string
	// sourceName is the Secret or ConfigMap the volume is backed by; it
	// defaults to the volume name. Placement mode uses it to keep volume
	// names and mount paths stable while the source object is
	// parameterized (provided serving-cert secret, HCP-namespace CA
	// ConfigMaps).
	sourceName string
	// isSecret or isConfigMap and isEmptyDir are mutually exclusive
	isSecret    bool
	isConfigMap bool
	isEmptyDir  bool
	// emptyDirMedium sets the emptyDir medium (Memory for the shared
	// token file).
	emptyDirMedium corev1.StorageMedium
	mappedKeys     map[string]string
}

func DefaultDeployment(
	operatorConfig *operatorv1.Console,
	consoleConfigMap *corev1.ConfigMap,
	serviceCAConfigMap *corev1.ConfigMap,
	localOAuthServingCertConfigMap *corev1.ConfigMap,
	authServerCAConfigMap *corev1.ConfigMap,
	trustedCAConfigMap *corev1.ConfigMap,
	oAuthClientSecret *corev1.Secret,
	sessionSecret *corev1.Secret,
	consoleServingCertSecret *corev1.Secret,
	proxyConfig *configv1.Proxy,
	infrastructureConfig *configv1.Infrastructure,
	placementOpts *placement.Options,
	scheduling *placement.Scheduling,
) *appsv1.Deployment {
	authnCATrustConfigMap := localOAuthServingCertConfigMap
	if authnCATrustConfigMap == nil {
		authnCATrustConfigMap = authServerCAConfigMap
	}

	deployment := resourceread.ReadDeploymentV1OrDie(bindata.MustAsset("assets/deployments/console-deployment.yaml"))
	// the manifest carries the default operand namespace; follow the
	// parameterized one
	deployment.Namespace = api.OperandNamespace()
	if placement.Enabled(placementOpts) {
		// operator-side scheduling input replaces the guest-derived values
		withPlacementScheduling(deployment, scheduling)
	} else {
		withReplicas(deployment, infrastructureConfig)
		withAffinity(deployment, infrastructureConfig, "ui")
		withStrategy(deployment, infrastructureConfig)
		withNodeSelector(deployment, infrastructureConfig)
	}
	withConsoleAnnotations(
		deployment,
		consoleConfigMap,
		serviceCAConfigMap,
		authnCATrustConfigMap,
		trustedCAConfigMap,
		oAuthClientSecret,
		sessionSecret,
		consoleServingCertSecret,
		proxyConfig,
		infrastructureConfig,
		placementOpts,
	)
	withConsoleVolumes(
		deployment,
		localOAuthServingCertConfigMap,
		authServerCAConfigMap,
		trustedCAConfigMap,
		sessionSecret,
		oAuthClientSecret,
		&operatorConfig.Spec.Customization,
		placementOpts,
		scheduling,
		// the fetched serving-cert secret's name is the effective one: the
		// carried guest certificate in placement mode when it covers the
		// custom console hostname (see placement.ResolveConsoleServingCert)
		consoleServingCertSecret,
	)
	withConsoleContainerImage(deployment, operatorConfig, proxyConfig, placementOpts)
	util.AddOwnerRef(deployment, util.OwnerRefFrom(operatorConfig))
	if placement.Enabled(placementOpts) {
		// off-cluster bridge emission: the bridge talks to the config API
		// (guest cluster) from the management cluster
		withOffClusterBridgeArgs(deployment, infrastructureConfig, scheduling)
		if scheduling.Konnectivity() != nil {
			withOffClusterProxyEnv(deployment, scheduling)
		}
		withPlacementSidecars(deployment, scheduling)
		deployment.Spec.Template.Spec.Volumes = append(deployment.Spec.Template.Spec.Volumes, placementVolumes(scheduling)...)
	}
	return deployment
}

func DefaultDownloadsDeployment(
	operatorConfig *operatorv1.Console,
	infrastructureConfig *configv1.Infrastructure,
	placementOpts *placement.Options,
	scheduling *placement.Scheduling,
	// the carried guest custom-certificate secret (operand namespace,
	// possibly nil): when a custom downloads hostname is active and the
	// certificate covers it, the TLS sidecar mounts it instead of the
	// platform downloads secret (see placement.ResolveDownloadsServingCert)
	customCertSecret *corev1.Secret,
) *appsv1.Deployment {
	downloadsDeployment := resourceread.ReadDeploymentV1OrDie(
		bindata.MustAsset("assets/deployments/downloads-deployment.yaml"),
	)
	// the manifest carries the default operand namespace; follow the
	// parameterized one
	downloadsDeployment.Namespace = api.OperandNamespace()
	if placement.Enabled(placementOpts) {
		downloadsCertName, _ := placement.ResolveDownloadsServingCert(operatorConfig.Spec.Ingress.ClientDownloadsURL, customCertSecret, placementOpts)
		withDownloadsPlacement(downloadsDeployment, placementOpts, scheduling, downloadsCertName)
	} else {
		withReplicas(downloadsDeployment, infrastructureConfig)
		withAffinity(downloadsDeployment, infrastructureConfig, "downloads")
		withStrategy(downloadsDeployment, infrastructureConfig)
		withNodeSelector(downloadsDeployment, infrastructureConfig)
	}
	withDownloadsContainerImage(downloadsDeployment)
	util.AddOwnerRef(downloadsDeployment, util.OwnerRefFrom(operatorConfig))
	return downloadsDeployment
}

// ShouldDeployHA returns true if the console should be deployed in HA mode.
// If the control plane is externalized, the console should be deployed in HA mode based on the InfrastructureTopology,
// otherwise it should be deployed in HA mode based on the ControlPlaneTopology.
//
// On HighlyAvailableArbiter control plane topologies, with a minimum of two full sized master nodes, we also deploy HA
// since the default for HA is 2 pods.
// On DualReplica control plane topologies, we are deploying on two nodes and should be deployed in HA mode.
func ShouldDeployHA(infrastructureConfig *configv1.Infrastructure) bool {
	return infrastructureConfig.Status.ControlPlaneTopology == configv1.HighlyAvailableTopologyMode ||
		infrastructureConfig.Status.ControlPlaneTopology == configv1.HighlyAvailableArbiterMode ||
		infrastructureConfig.Status.ControlPlaneTopology == configv1.DualReplicaTopologyMode ||
		(infrastructureConfig.Status.ControlPlaneTopology == configv1.ExternalTopologyMode &&
			infrastructureConfig.Status.InfrastructureTopology == configv1.HighlyAvailableTopologyMode)
}

func withReplicas(deployment *appsv1.Deployment, infrastructureConfig *configv1.Infrastructure) {
	replicas := int32(SingleNodeConsoleReplicas)
	if ShouldDeployHA(infrastructureConfig) {
		replicas = int32(DefaultConsoleReplicas)
	}
	deployment.Spec.Replicas = &replicas
}

func withAffinity(
	deployment *appsv1.Deployment,
	infrastructureConfig *configv1.Infrastructure,
	component string,
) {
	affinity := &corev1.Affinity{}
	if ShouldDeployHA(infrastructureConfig) {
		affinity = &corev1.Affinity{
			PodAntiAffinity: &corev1.PodAntiAffinity{
				RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{{
					LabelSelector: &metav1.LabelSelector{
						MatchExpressions: []metav1.LabelSelectorRequirement{
							{
								Key:      "component",
								Operator: metav1.LabelSelectorOpIn,
								Values:   []string{component},
							},
						},
					},
					TopologyKey: "kubernetes.io/hostname",
				}},
			},
		}
	}
	deployment.Spec.Template.Spec.Affinity = affinity
}

func withStrategy(deployment *appsv1.Deployment, infrastructureConfig *configv1.Infrastructure) {
	rollingUpdateParams := &appsv1.RollingUpdateDeployment{
		MaxSurge:       &intstr.IntOrString{Type: intstr.String, StrVal: "25%"},
		MaxUnavailable: &intstr.IntOrString{Type: intstr.String, StrVal: "25%"},
	}
	if ShouldDeployHA(infrastructureConfig) {
		topology := infrastructureConfig.Status.ControlPlaneTopology
		if topology == configv1.DualReplicaTopologyMode || topology == configv1.HighlyAvailableArbiterMode {
			// On 2-node topologies the required pod anti-affinity prevents
			// scheduling a surge pod when every eligible node already runs
			// a console pod, so maxUnavailable must be >= 1 to allow the
			// rollout to make progress.
			rollingUpdateParams = &appsv1.RollingUpdateDeployment{
				MaxSurge: &intstr.IntOrString{
					IntVal: int32(1),
				},
				MaxUnavailable: &intstr.IntOrString{
					IntVal: int32(1),
				},
			}
		} else {
			// On 3+ node topologies a free node is available for the surge
			// pod, so maxUnavailable=0 guarantees zero-downtime rollouts:
			// no old pod is terminated until its replacement is ready.
			rollingUpdateParams = &appsv1.RollingUpdateDeployment{
				MaxSurge: &intstr.IntOrString{
					IntVal: int32(1),
				},
				MaxUnavailable: &intstr.IntOrString{
					IntVal: int32(0),
				},
			}
		}
	}
	deployment.Spec.Strategy.RollingUpdate = rollingUpdateParams
}

// configMapContentHash returns a hex-encoded SHA-256 digest of the
// ConfigMap's Data and BinaryData. Using a content hash instead of
// the Kubernetes ResourceVersion means the annotation only changes
// when the actual config content changes, preventing spurious
// deployment rollouts when the ConfigMap is rewritten with identical
// content (e.g. during componentRoute churn in techpreview tests).
func configMapContentHash(cm *corev1.ConfigMap) string {
	if cm == nil {
		return ""
	}
	h := sha256.New()
	keys := make([]string, 0, len(cm.Data))
	for k := range cm.Data {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		h.Write([]byte(k))
		h.Write([]byte{0})
		h.Write([]byte(cm.Data[k]))
		h.Write([]byte{0})
	}
	bkeys := make([]string, 0, len(cm.BinaryData))
	for k := range cm.BinaryData {
		bkeys = append(bkeys, k)
	}
	slices.Sort(bkeys)
	for _, k := range bkeys {
		h.Write([]byte(k))
		h.Write([]byte{0})
		h.Write(cm.BinaryData[k])
		h.Write([]byte{0})
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

// withConsoleAnnotations adds annotations in the console deployment which are used to track
// resources that when updated, trigger a new deployment rollout; this happens when the resource
// version changes.
func withConsoleAnnotations(
	deployment *appsv1.Deployment,
	consoleConfigMap *corev1.ConfigMap,
	serviceCAConfigMap *corev1.ConfigMap,
	authServerCAConfigMap *corev1.ConfigMap,
	trustedCAConfigMap *corev1.ConfigMap,
	oAuthClientSecret *corev1.Secret,
	sessionSecret *corev1.Secret,
	consoleServingCertSecret *corev1.Secret,
	proxyConfig *configv1.Proxy,
	infrastructureConfig *configv1.Infrastructure,
	placementOpts *placement.Options,
) {
	// In placement mode the serving cert is a cert-manager-managed secret:
	// the bridge hot-reloads the key pair on every handshake and the kubelet
	// refreshes non-subPath secret volumes, so renewals must NOT roll the
	// deployment. Keep the annotation key with a constant empty value.
	servingCertRV := consoleServingCertSecret.GetResourceVersion()
	if placement.Enabled(placementOpts) {
		servingCertRV = ""
	}
	// The OAuth client secret rv rolls the deployment when the secret
	// content changes (the bridge reads the file only at startup). A nil
	// secret (placement mode before the guest-side client registration
	// exists) keeps the annotation key with a constant empty value, so the
	// secret landing later is a template change and triggers the rollout.
	oauthSecretRV := ""
	if oAuthClientSecret != nil {
		oauthSecretRV = oAuthClientSecret.GetResourceVersion()
	}
	deployment.ObjectMeta.Annotations = map[string]string{
		configMapResourceVersionAnnotation:            configMapContentHash(consoleConfigMap),
		serviceCAConfigMapResourceVersionAnnotation:   configMapContentHash(serviceCAConfigMap),
		trustedCAConfigMapResourceVersionAnnotation:   configMapContentHash(trustedCAConfigMap),
		proxyConfigResourceVersionAnnotation:          proxyConfig.GetResourceVersion(),
		infrastructureConfigResourceVersionAnnotation: infrastructureConfig.GetResourceVersion(),
		secretResourceVersionAnnotation:               oauthSecretRV,
		consoleImageAnnotation:                        util.GetImageEnv("CONSOLE_IMAGE"),
		servingCertSecretResourceVersionAnnotation:    servingCertRV,
	}

	if authServerCAConfigMap != nil {
		deployment.ObjectMeta.Annotations[authnCATrustConfigMapResourceVersionAnnotation] = configMapContentHash(authServerCAConfigMap)
	}

	if sessionSecret != nil {
		deployment.ObjectMeta.Annotations[sessionSecretRVAnnotation] = sessionSecret.GetResourceVersion()
	}

	podAnnotations := deployment.Spec.Template.ObjectMeta.Annotations
	for k, v := range deployment.ObjectMeta.Annotations {
		podAnnotations[k] = v
	}
	deployment.Spec.Template.ObjectMeta.Annotations = podAnnotations
}

func withConsoleVolumes(
	deployment *appsv1.Deployment,
	oauthServingCert *corev1.ConfigMap,
	authServerCAConfigMap *corev1.ConfigMap,
	trustedCAConfigMap *corev1.ConfigMap,
	sessionSecret *corev1.Secret,
	oAuthClientSecret *corev1.Secret,
	customization *operatorv1.ConsoleCustomization,
	placementOpts *placement.Options,
	scheduling *placement.Scheduling,
	consoleServingCertSecret *corev1.Secret,
) {
	volumeConfigs := defaultVolumeConfig()

	if placement.Enabled(placementOpts) {
		volumeConfigs = withPlacementVolumeConfig(volumeConfigs, placementOpts, scheduling, consoleServingCertSecret)
		// Fail-soft while the guest-side OAuth client registration is
		// missing: the operand secret does not exist yet and the bridge runs
		// with authType disabled, so the /var/oauth-config volume is dropped
		// rather than leaving the pod in ContainerCreating. When the
		// oauthclientsecret controller lands the secret, the volume returns
		// and the oauth-secret-version annotation rolls the deployment.
		if oAuthClientSecret == nil {
			volumeConfigs = withoutVolumeConfig(volumeConfigs, ConsoleOauthConfigName)
		}
	}

	caBundle, caBundleExists := trustedCAConfigMap.Data["ca-bundle.crt"]
	if caBundleExists && caBundle != "" {
		volumeConfigs = append(volumeConfigs, trustedCAVolume())
	}

	// the logo copy destinations: in placement mode the copies land under
	// the fixed slot names (see placement.LogoCopyDestinations), so each
	// volume references its copy's fixed name while keeping the
	// guest-chosen volume name — and mount path /var/logo/<name>/: the
	// console-config references the guest names, and the operand resolves
	// the logo files through them
	logoDestinations := placement.LogoCopyDestinations(customization, placementOpts)
	if len(customization.Logos) > 0 {
		volumeConfigs = withCustomLogoVolumes(volumeConfigs, customization.Logos, logoDestinations)
		// TODO remove deprecated CustomLogoFile API
	} else if customization.CustomLogoFile.Name != "" && customization.CustomLogoFile.Key != "" {
		volumeConfigs = append(volumeConfigs, customLogoVolume(customization.CustomLogoFile.Name, logoDestinations[customization.CustomLogoFile.Name]))
	}

	if oauthServingCert != nil {
		volumeConfigs = append(volumeConfigs, oauthServingCertVolumeConfig())
	}

	if authServerCAConfigMap != nil {
		volumeConfigs = append(volumeConfigs, authServerCAVolumeConfig(authServerCAConfigMap.Name))
	}

	if sessionSecret != nil {
		volumeConfigs = append(volumeConfigs, sessionSecretVolumeConfig())
	}

	volMountList := make([]corev1.VolumeMount, len(volumeConfigs))
	for i, item := range volumeConfigs {
		volMountList[i] = corev1.VolumeMount{
			Name:      item.name,
			ReadOnly:  item.readOnly,
			MountPath: item.path,
		}
	}
	deployment.Spec.Template.Spec.Containers[0].VolumeMounts = volMountList

	sourceName := func(item volumeConfig) string {
		if item.sourceName != "" {
			return item.sourceName
		}
		return item.name
	}
	vols := make([]corev1.Volume, len(volumeConfigs))
	for i, item := range volumeConfigs {
		if item.isSecret {
			vols[i] = corev1.Volume{
				Name: item.name,
				VolumeSource: corev1.VolumeSource{
					Secret: &corev1.SecretVolumeSource{
						SecretName: sourceName(item),
					},
				},
			}
		}
		if item.isConfigMap {
			var items []corev1.KeyToPath
			for key, val := range item.mappedKeys {
				items = append(items, corev1.KeyToPath{
					Key:  key,
					Path: val,
				})
			}
			vols[i] = corev1.Volume{
				Name: item.name,
				VolumeSource: corev1.VolumeSource{
					ConfigMap: &corev1.ConfigMapVolumeSource{
						LocalObjectReference: corev1.LocalObjectReference{
							Name: sourceName(item),
						},
						Items: items,
					},
				},
			}
		}
		if item.isEmptyDir {
			vols[i] = corev1.Volume{
				Name: item.name,
				VolumeSource: corev1.VolumeSource{
					EmptyDir: &corev1.EmptyDirVolumeSource{Medium: item.emptyDirMedium},
				},
			}
		}
	}
	deployment.Spec.Template.Spec.Volumes = vols
}

// withPlacementVolumeConfig adapts the standard operand volumes for
// placement mode: the serving-cert volume is backed by the provided secret
// — the effective one, which is the carried guest certificate when it
// covers the custom console hostname (the fetched secret's name; falling
// back to --serving-cert-secret for an unnamed test secret) — the
// service-ca volume is backed by the HCP-namespace guest bundle instead of
// the operator-created service-ca ConfigMap, and the guest KAS CA plus the
// token-minter's shared token file are mounted on the bridge container.
func withPlacementVolumeConfig(volumeConfigs []volumeConfig, opts *placement.Options, scheduling *placement.Scheduling, consoleServingCertSecret *corev1.Secret) []volumeConfig {
	servingCertSecretName := placement.EffectiveConsoleServingCertSecretName(consoleServingCertSecret, opts)
	for i := range volumeConfigs {
		if volumeConfigs[i].name == api.ConsoleServingCertName {
			volumeConfigs[i].sourceName = servingCertSecretName
		}
		if volumeConfigs[i].name == api.ServiceCAConfigMapName {
			// the HCP-namespace bundle replaces the operand asset; the
			// operator never requests service-CA injection here
			volumeConfigs[i].sourceName = placement.GuestServiceCAConfigMapName
			volumeConfigs[i].mappedKeys = map[string]string{
				placement.GuestServiceCAKey: placement.GuestServiceCAKey,
			}
		}
	}

	volumeConfigs = append(volumeConfigs, volumeConfig{
		name:        "guest-ca",
		readOnly:    true,
		path:        placement.GuestCAMountPath,
		isConfigMap: true,
		sourceName:  placement.GuestCAConfigMapName,
		mappedKeys: map[string]string{
			placement.GuestCAKey: placement.GuestCAKey,
		},
	})

	if scheduling.TokenMinter() != nil {
		volumeConfigs = append(volumeConfigs, volumeConfig{
			name:           consoleSATokenVolume,
			readOnly:       true,
			path:           placement.ConsoleSATokenMountPath,
			isEmptyDir:     true,
			emptyDirMedium: corev1.StorageMediumMemory,
		})
	}

	return volumeConfigs
}

func withCustomLogoVolumes(volumeConfig []volumeConfig, customLogos []operatorv1.Logo, logoDestinations map[string]string) []volumeConfig {
	if len(customLogos) == 0 {
		return volumeConfig
	}

	// Build a map, where each key is a unique conifgmap name
	u := map[string]string{}
	for _, logo := range customLogos {
		for _, theme := range logo.Themes {
			name := theme.Source.ConfigMap.Name
			u[name] = name
		}
	}

	// Convert map to a slice of unique conifg map names
	keys := []string{}
	for k := range u {
		keys = append(keys, k)
	}

	// Sort for idempotency
	slices.Sort(keys)

	// Add each to volume config
	for _, name := range keys {
		volumeConfig = append(volumeConfig, customLogoVolume(name, logoDestinations[name]))
	}
	return volumeConfig
}

func withConsoleContainerImage(
	deployment *appsv1.Deployment,
	operatorConfig *operatorv1.Console,
	proxyConfig *configv1.Proxy,
	placementOpts *placement.Options,
) {
	commands := deployment.Spec.Template.Spec.Containers[0].Command
	commands = withLogLevelFlag(operatorConfig.Spec.LogLevel, commands)
	commands = withStatusPageFlag(operatorConfig.Spec.Providers, commands)
	deployment.Spec.Template.Spec.Containers[0].Command = commands
	if placement.Enabled(placementOpts) {
		// the guest cluster's proxy config does not apply to a
		// management-cluster pod; the off-cluster proxy env (konnectivity
		// socks5) is set by withOffClusterProxyEnv
		deployment.Spec.Template.Spec.Containers[0].Env = nil
	} else {
		deployment.Spec.Template.Spec.Containers[0].Env = setEnvironmentVariables(proxyConfig)
	}
	// console distinguishes cookie sessions by pod names in OIDC envs
	deployment.Spec.Template.Spec.Containers[0].Env = append(
		deployment.Spec.Template.Spec.Containers[0].Env,
		corev1.EnvVar{
			Name: "POD_NAME",
			ValueFrom: &corev1.EnvVarSource{
				FieldRef: &corev1.ObjectFieldSelector{
					APIVersion: "v1",
					FieldPath:  "metadata.name",
				},
			},
		},
	)
	deployment.Spec.Template.Spec.Containers[0].Image = util.GetImageEnv("CONSOLE_IMAGE")
}

func withNodeSelector(
	deployment *appsv1.Deployment,
	infrastructureConfig *configv1.Infrastructure,
) {
	nodeSelector := deployment.Spec.Template.Spec.NodeSelector

	// If running with an externalized control plane, remove only the master node selector
	if infrastructureConfig.Status.ControlPlaneTopology == configv1.ExternalTopologyMode {
		if nodeSelector == nil {
			nodeSelector = map[string]string{}
		}
		delete(nodeSelector, "node-role.kubernetes.io/master")
	}

	deployment.Spec.Template.Spec.NodeSelector = nodeSelector
}

func withDownloadsContainerImage(downloadsDeployment *appsv1.Deployment) {
	downloadsDeployment.Spec.Template.Spec.Containers[0].Image = util.GetImageEnv("DOWNLOADS_IMAGE")
}

func Stub() *appsv1.Deployment {
	meta := util.SharedMeta()
	dep := &appsv1.Deployment{
		ObjectMeta: meta,
	}
	return dep
}

func LogDeploymentAnnotationChanges(
	client appsclientv1.DeploymentsGetter,
	updated *appsv1.Deployment,
	ctx context.Context,
) {
	existing, err := client.Deployments(updated.Namespace).Get(ctx, updated.Name, metav1.GetOptions{})
	if err != nil {
		klog.V(4).Infof("%v", err)
		return
	}

	changed := false
	for _, annot := range resourceAnnotations {
		if existing.ObjectMeta.Annotations[annot] != updated.ObjectMeta.Annotations[annot] {
			changed = true
			klog.V(4).Infof("deployment annotation[%v] has changed from: %v to %v", annot, existing.ObjectMeta.Annotations[annot], updated.ObjectMeta.Annotations[annot])
		}
	}
	if changed {
		klog.V(4).Infoln("deployment resource versions have changed")
	}
}

func GetLogLevelFlag(logLevel operatorv1.LogLevel) string {
	flag := ""
	switch logLevel {
	case operatorv1.Normal:
		flag = "--v=2"
	case operatorv1.Debug:
		flag = "--v=4"
	case operatorv1.Trace:
		flag = "--v=6"
	case operatorv1.TraceAll:
		flag = "--v=10"
	}
	return flag
}

func withLogLevelFlag(logLevel operatorv1.LogLevel, flags []string) []string {
	if logLevelFlag := GetLogLevelFlag(logLevel); logLevelFlag != "" {
		return append(flags, logLevelFlag)
	}
	return flags
}

func withStatusPageFlag(providers operatorv1.ConsoleProviders, flags []string) []string {
	if providers.Statuspage != nil && len(providers.Statuspage.PageID) != 0 {
		return append(flags, fmt.Sprintf("--statuspage-id=%s", providers.Statuspage.PageID))
	}
	return flags
}

func setEnvironmentVariables(proxyConfig *configv1.Proxy) []corev1.EnvVar {
	envVars := []corev1.EnvVar{}
	if proxyConfig == nil {
		return envVars
	}
	if len(proxyConfig.Status.HTTPSProxy) != 0 {
		envVars = append(envVars, corev1.EnvVar{
			Name:  "HTTPS_PROXY",
			Value: proxyConfig.Status.HTTPSProxy,
		})
	}
	if len(proxyConfig.Status.HTTPProxy) != 0 {
		envVars = append(envVars, corev1.EnvVar{
			Name:  "HTTP_PROXY",
			Value: proxyConfig.Status.HTTPProxy,
		})
	}
	if len(proxyConfig.Status.NoProxy) != 0 {
		envVars = append(envVars, corev1.EnvVar{
			Name:  "NO_PROXY",
			Value: proxyConfig.Status.NoProxy,
		})
	}
	return envVars
}

func IsAvailable(deployment *appsv1.Deployment) bool {
	avail := deployment.Status.AvailableReplicas > 0
	if !avail {
		klog.V(4).Infof("deployment is not available, expected replicas: %v, available replicas: %v, total replicas: %v", deployment.Spec.Replicas, deployment.Status.AvailableReplicas, deployment.Status.Replicas)
	}
	return avail
}

func IsAvailableAndUpdated(deployment *appsv1.Deployment) bool {
	available := IsAvailable(deployment)
	currentGen := deployment.Status.ObservedGeneration >= deployment.Generation
	updated := deployment.Status.UpdatedReplicas == deployment.Status.Replicas
	if !currentGen {
		klog.V(4).Infof("deployment is not current, observing generation: %v, generation: %v", deployment.Status.ObservedGeneration, deployment.Generation)
	}
	if !updated {
		klog.V(4).Infof("deployment is not updated, updated replicas: %v, available replicas: %v, total replicas: %v", deployment.Spec.Replicas, deployment.Status.UpdatedReplicas, deployment.Status.Replicas)
	}

	return available && currentGen && updated
}

func defaultVolumeConfig() []volumeConfig {
	return []volumeConfig{
		{
			name:     api.ConsoleServingCertName,
			readOnly: true,
			path:     "/var/serving-cert",
			isSecret: true,
		},
		{
			name:     ConsoleOauthConfigName,
			readOnly: true,
			path:     "/var/oauth-config",
			isSecret: true,
		},
		{
			name:        api.OpenShiftConsoleConfigMapName,
			readOnly:    true,
			path:        "/var/console-config",
			isConfigMap: true,
		},
		{
			name:        api.ServiceCAConfigMapName,
			readOnly:    true,
			path:        "/var/service-ca",
			isConfigMap: true,
		},
		{
			name:       "tmp",
			readOnly:   false,
			path:       "/tmp",
			isEmptyDir: true,
		},
	}
}

func withoutVolumeConfig(volumeConfigs []volumeConfig, name string) []volumeConfig {
	filtered := make([]volumeConfig, 0, len(volumeConfigs))
	for _, vc := range volumeConfigs {
		if vc.name != name {
			filtered = append(filtered, vc)
		}
	}
	return filtered
}

func trustedCAVolume() volumeConfig {
	return volumeConfig{
		name:        api.TrustedCAConfigMapName,
		readOnly:    true,
		path:        api.TrustedCABundleMountDir,
		isConfigMap: true,
		mappedKeys: map[string]string{
			api.TrustedCABundleKey: api.TrustedCABundleMountFile,
		},
	}
}

// customLogoVolume builds the volume for one guest logo ConfigMap: the
// volume name and mount path keep the guest source name (the
// console-config references it); destination is the operand-namespace
// copy the volume is backed by — the fixed slot name in placement mode,
// empty (the volume name) in cluster mode.
func customLogoVolume(name, destination string) volumeConfig {
	volume := volumeConfig{
		name:        name,
		path:        fmt.Sprintf("/var/logo/%s/", name),
		isConfigMap: true}
	if destination != "" && destination != name {
		volume.sourceName = destination
	}
	return volume
}

func oauthServingCertVolumeConfig() volumeConfig {
	return volumeConfig{
		name:        api.OAuthServingCertConfigMapName,
		readOnly:    true,
		path:        "/var/oauth-serving-cert",
		isConfigMap: true,
	}
}

func authServerCAVolumeConfig(cmName string) volumeConfig {
	return volumeConfig{
		name:        cmName,
		path:        api.AuthServerCAMountDir,
		readOnly:    true,
		isConfigMap: true,
	}
}

func sessionSecretVolumeConfig() volumeConfig {
	return volumeConfig{
		name:     api.SessionSecretName,
		path:     "/var/session-secret",
		readOnly: true,
		isSecret: true,
	}
}
