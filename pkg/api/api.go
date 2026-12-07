package api

const (
	AuthServerCAMountDir                = "/var/auth-server-ca"
	AuthServerCAFileName                = "ca-bundle.crt"
	CLIOIDCClientComponentName          = "cli"
	ClusterOperatorName                 = "console"
	ConfigResourceName                  = "cluster"
	ConsoleContainerPort                = 443
	ConsoleContainerPortName            = "https"
	ConsoleContainerTargetPort          = 8443
	ConsoleServingCertName              = "console-serving-cert"
	DefaultIngressCertConfigMapName     = "default-ingress-cert"
	DownloadsPort                       = 8080
	DownloadsPortName                   = "http"
	DownloadsResourceName               = "downloads"
	NodeArchitectureLabel               = "kubernetes.io/arch"
	NodeOperatingSystemLabel            = "kubernetes.io/os"
	OAuthConfigMapName                  = "oauth-openshift"
	OAuthServingCertConfigMapName       = "oauth-serving-cert"
	OCCLIDownloadsCustomResourceName    = "oc-cli-downloads"
	OLMConfigGroup                      = "operators.coreos.com"
	OLMConfigResource                   = "olmconfigs"
	OLMConfigVersion                    = "v1"
	OpenShiftConfigManagedNamespace     = "openshift-config-managed"
	OpenShiftConfigNamespace            = "openshift-config"
	OpenShiftConsoleConfigMapName       = "console-config"
	OpenShiftConsoleName                = "console"
	OpenShiftConsoleOperator            = "console-operator"
	OpenShiftConsoleOperatorNamespace   = "openshift-console-operator"
	OpenShiftConsolePublicConfigMapName = "console-public"
	OpenShiftCustomLogoConfigMapName    = "custom-logo"
	OpenShiftMonitoringConfigMapName    = "monitoring-shared-config"
	OpenshiftConsoleCustomRouteName     = "console-custom"
	OpenshiftDownloadsCustomRouteName   = "downloads-custom"
	OpenshiftConsoleRedirectServiceName = "console-redirect"
	RedirectContainerPort               = 8444
	RedirectContainerPortName           = "custom-route-redirect"
	ServiceCAConfigMapName              = "service-ca"
	SessionSecretName                   = "session-secret"
	TargetNamespace                     = "openshift-console"
	// ConfigClusterConsoleNamespace is the console's identity namespace on
	// the config cluster: the ComponentNamespace of its
	// Authentication.status.oidcClients entries and the namespace its
	// GetOIDCClientConfig lookups match against. It is an identity literal
	// and deliberately does NOT follow the operand namespace: the bridge's
	// guest identity is registered as openshift-console even when the
	// operand workloads run in a parameterized deployment namespace.
	ConfigClusterConsoleNamespace = "openshift-console"
	TrustedCABundleKey            = "ca-bundle.crt"
	TrustedCABundleMountDir       = "/etc/pki/ca-trust/extracted/pem"
	TrustedCABundleMountFile      = "tls-ca-bundle.pem"
	TrustedCAConfigMapName        = "trusted-ca-bundle"
	UpgradeConsoleNotification    = "cluster-upgrade"
	V1Alpha1PluginI18nAnnotation  = "console.openshift.io/use-i18n"
	VersionResourceName           = "version"

	HelmChartreposViewerRoleName             = "helm-chartrepos-viewer"
	ProjectHelmChartrepositoryEditorRoleName = "project-helm-chartrepository-editor"
	ConsoleExtensionsReaderRoleName          = "console-extensions-reader"

	// ingress instance named "default" is the OOTB ingresscontroller
	// this is an implicit stable API
	DefaultIngressController   = "default"
	IngressControllerNamespace = "openshift-ingress-operator"

	OAuthClientName                             = OpenShiftConsoleName
	OpenShiftConsoleDeploymentName              = OpenShiftConsoleName
	OpenShiftConsoleDownloadsDeploymentName     = DownloadsResourceName
	OpenShiftConsoleDownloadsPDBName            = DownloadsResourceName
	OpenShiftConsoleDownloadsRouteName          = DownloadsResourceName
	OpenShiftConsoleNamespace                   = TargetNamespace
	OpenShiftConsolePDBName                     = OpenShiftConsoleName
	OpenShiftConsoleRouteName                   = OpenShiftConsoleName
	OpenShiftConsoleServiceName                 = OpenShiftConsoleName
	OpenShiftConsoleDownloadsServiceAccountName = OpenShiftConsoleDownloadsDeploymentName
	OpenShiftConsoleServiceAccountName          = OpenShiftConsoleDeploymentName
	RedirectContainerTargetPort                 = RedirectContainerPort
)

// operandNamespace is the deployment-API namespace that receives the console
// operand workloads (Deployment, Service, ConfigMaps, Secrets,
// ServiceAccounts, PDBs, Routes). It defaults to TargetNamespace and is set
// once at operator startup, before any controller or informer is
// constructed, from --operand-namespace or the OPERAND_NAMESPACE env var.
var operandNamespace = TargetNamespace

// SetOperandNamespace parameterizes the operand namespace. An empty value
// resets to the default (TargetNamespace), which preserves single-cluster
// behavior exactly. Call once at startup; not safe for concurrent use with
// OperandNamespace.
func SetOperandNamespace(ns string) {
	if ns == "" {
		ns = TargetNamespace
	}
	operandNamespace = ns
}

// OperandNamespace returns the namespace the operand workloads are applied
// to. Identity references that must stay pinned to openshift-console on the
// config cluster use ConfigClusterConsoleNamespace instead.
func OperandNamespace() string {
	return operandNamespace
}
