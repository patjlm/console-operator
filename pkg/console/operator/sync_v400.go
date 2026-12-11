package operator

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"os"
	"slices"
	"sort"
	"strings"
	"time"

	// kube
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/klog/v2"

	// openshift
	configv1 "github.com/openshift/api/config/v1"
	v1 "github.com/openshift/api/console/v1"
	operatorv1 "github.com/openshift/api/operator/v1"
	routev1 "github.com/openshift/api/route/v1"
	"github.com/openshift/library-go/pkg/controller/factory"
	"github.com/openshift/library-go/pkg/operator/events"
	"github.com/openshift/library-go/pkg/operator/resource/resourceapply"
	"github.com/openshift/library-go/pkg/operator/resource/resourcemerge"
	"github.com/openshift/library-go/pkg/operator/v1helpers"

	// operator
	"github.com/openshift/console-operator/pkg/api"
	controllersutil "github.com/openshift/console-operator/pkg/console/controllers/util"
	customerrors "github.com/openshift/console-operator/pkg/console/errors"
	"github.com/openshift/console-operator/pkg/console/metrics"
	"github.com/openshift/console-operator/pkg/console/placement"
	"github.com/openshift/console-operator/pkg/console/status"
	authnsub "github.com/openshift/console-operator/pkg/console/subresource/authentication"
	configmapsub "github.com/openshift/console-operator/pkg/console/subresource/configmap"
	deploymentsub "github.com/openshift/console-operator/pkg/console/subresource/deployment"
	oauthsub "github.com/openshift/console-operator/pkg/console/subresource/oauthclient"
	routesub "github.com/openshift/console-operator/pkg/console/subresource/route"
	secretsub "github.com/openshift/console-operator/pkg/console/subresource/secret"
	utilsub "github.com/openshift/console-operator/pkg/console/subresource/util"
	telemetry "github.com/openshift/console-operator/pkg/console/telemetry"
)

// deploymentAvailableGracePeriod is the duration the operator tolerates zero
// available replicas before reporting DeploymentAvailable=False. This absorbs
// brief disruptions (e.g. node reboots during conformance-serial tests) that
// take all replicas offline for ~10 seconds. Kept short so genuine production
// outages are still reported promptly.
const deploymentAvailableGracePeriod = 15 * time.Second

// The sync loop starts from zero and works its way through the requirements for a running console.
// If at any point something is missing, it creates/updates that piece and immediately dies.
// The next loop will pick up where they previous left off and move the process forward one step.
// This ensures the logic is simpler as we do not have to handle coordination between objects within
// the loop.
func (co *consoleOperator) sync_v400(ctx context.Context, controllerContext factory.SyncContext, updatedOperatorConfig *operatorv1.Console, set configSet) error {
	klog.V(4).Infoln("running sync loop 4.0.0")

	var (
		statusHandler = status.NewStatusHandler(co.operatorClient)
		consoleRoute  *routev1.Route
		consoleURL    *url.URL
	)

	// the guest custom-certificate carries run BEFORE the clamp condition
	// is written: a rejected carry is a clamp reason (the guest's
	// configuration is declined, not a failed sync), so it belongs on the
	// same ConfigClamped condition as the retraction it causes
	customCertErr, customCertErrReason, carryRejections := co.SyncCustomCert(ctx)
	customLogosErr, customLogosErrReason := co.SyncCustomLogos(ctx, updatedOperatorConfig)
	set.ClampReasons = append(set.ClampReasons, carryRejections...)
	co.addPlacementClampCondition(statusHandler, controllerContext, updatedOperatorConfig, set.ClampReasons)
	statusHandler.AddConditions(status.HandleProgressingOrDegraded("CustomCertSync", customCertErrReason, customCertErr))
	if customCertErr != nil {
		return statusHandler.FlushAndReturn(ctx, customCertErr)
	}
	statusHandler.AddConditions(status.HandleProgressingOrDegraded("CustomLogoSync", customLogosErrReason, customLogosErr))
	if customLogosErr != nil {
		return statusHandler.FlushAndReturn(ctx, customLogosErr)
	}

	if len(set.Operator.Spec.Ingress.ConsoleURL) == 0 {
		clusterVersionConfig, err := co.clusterVersionLister.Get(api.VersionResourceName)
		if err != nil {
			return statusHandler.FlushAndReturn(ctx, err)
		}
		if controllersutil.IsExternalControlPlaneWithIngressDisabled(set.Infrastructure, clusterVersionConfig) {
			statusHandler.AddConditions(status.HandleProgressingOrDegraded("WaitingForConsoleURL", "", nil))
			return statusHandler.FlushAndReturn(ctx, nil)
		}

		routeName := api.OpenShiftConsoleRouteName
		routeConfig := routesub.NewRouteConfig(updatedOperatorConfig, set.Ingress, routeName)
		if routeConfig.IsCustomHostnameSet() {
			routeName = api.OpenshiftConsoleCustomRouteName
		}

		route, url, routeReasonErr, routeErr := routesub.GetActiveRouteInfo(co.routeLister, routeName)
		// TODO: this controller is no longer responsible for syncing the route.
		//   however, the route is essential for several of the components below.
		//   - the loop should exit early and wait until the RouteSyncController creates the route.
		//     there is nothing new in this flow, other than 2 controllers now look
		//     at the same resource.
		//     - RouteSyncController is responsible for updates
		//     - ConsoleOperatorController (future ConsoleDeploymentController) is responsible for reads only.
		statusHandler.AddConditions(status.HandleProgressingOrDegraded("SyncLoopRefresh", routeReasonErr, routeErr))
		if routeErr != nil {
			return statusHandler.FlushAndReturn(ctx, routeErr)
		}
		consoleRoute = route
		consoleURL = url
	} else {
		url, err := url.Parse(set.Operator.Spec.Ingress.ConsoleURL)
		if err != nil {
			return statusHandler.FlushAndReturn(ctx, fmt.Errorf("failed to get console url: %w", err))
		}
		consoleURL = url
	}

	authnConfig := set.Authn

	var (
		targetNamespaceAuthServerCA *corev1.ConfigMap
		sessionSecret               *corev1.Secret
		err                         error
	)
	switch authnConfig.Spec.Type {
	case configv1.AuthenticationTypeOIDC:
		if len(authnConfig.Spec.OIDCProviders) > 0 {
			oidcProvider := authnConfig.Spec.OIDCProviders[0]
			certAuthorityName := oidcProvider.Issuer.CertificateAuthority.Name
			if certAuthorityName != "" {
				// the oidcsetup controller copies the guest CA into the
				// operand namespace: under its source name in cluster mode,
				// under the fixed console-oidc-provider-ca in placement mode
				// (see placement.ProviderCACopyName)
				targetNamespaceAuthServerCA, err = co.targetNSConfigMapLister.ConfigMaps(api.OperandNamespace()).Get(placement.ProviderCACopyName(certAuthorityName, co.placement))
				statusHandler.AddConditions(status.HandleProgressingOrDegraded("OIDCProviderTrustedAuthorityConfigGet", "FailedGet", err))
				if err != nil {
					return statusHandler.FlushAndReturn(ctx, err)
				}
			} else {
				// Empty CA name — no lookup required, clear any stale
				// condition from a prior reconciliation that had a CA.
				statusHandler.AddConditions(status.HandleProgressingOrDegraded("OIDCProviderTrustedAuthorityConfigGet", "", nil))
			}
		} else {
			// No OIDC provider configured — clear any stale condition
			// from a prior reconciliation that had an OIDC provider with
			// a CA configured.
			statusHandler.AddConditions(status.HandleProgressingOrDegraded("OIDCProviderTrustedAuthorityConfigGet", "", nil))
		}

	default:
		// Clear any stale OIDC-related degraded/progressing conditions that
		// may have been set during a previous reconciliation when the
		// authentication type was OIDC. Without this, switching away from
		// OIDC leaves the OIDCProviderTrustedAuthorityConfigGet condition
		// permanently degraded because the OIDC code path is no longer
		// executed and the condition is never updated.
		statusHandler.AddConditions(status.HandleProgressingOrDegraded("OIDCProviderTrustedAuthorityConfigGet", "", nil))
	}

	// Generate session secret for all auth types
	sessionSecret, err = co.syncSessionSecret(ctx, updatedOperatorConfig, controllerContext.Recorder())
	if err != nil {
		return statusHandler.FlushAndReturn(ctx, fmt.Errorf("sync session Secret: %w", err))
	}

	techPreviewEnabled, techPreviewErrReason, techPreviewErr := co.SyncTechPreview()
	statusHandler.AddConditions(status.HandleProgressingOrDegraded("TechPreviewSync", techPreviewErrReason, techPreviewErr))
	if techPreviewErr != nil {
		return statusHandler.FlushAndReturn(ctx, techPreviewErr)
	}

	olmLifecycleMetadataEnabled, olmLifecycleMetadataErrReason, olmLifecycleMetadataErr := co.SyncOLMLifecycleMetadata()
	statusHandler.AddConditions(status.HandleProgressingOrDegraded("OLMLifecycleMetadataSync", olmLifecycleMetadataErrReason, olmLifecycleMetadataErr))
	if olmLifecycleMetadataErr != nil {
		return statusHandler.FlushAndReturn(ctx, olmLifecycleMetadataErr)
	}

	additionalHosts := routesub.GetAdditionalRouteHostnames(set.Ingress)

	clientSecret, secErr := co.secretsLister.Secrets(api.OperandNamespace()).Get(secretsub.Stub().Name)
	if secErr != nil {
		// In placement mode the operand secret is a copy of the guest-side
		// OIDC client secret (the oauthclientsecret controller carries it
		// across the two APIs once the guest registers the console client).
		// Until then there is nothing to copy: fail soft instead of blocking
		// the whole operand — the console-config omits clientSecretFile and
		// the deployment is emitted without the /var/oauth-config volume
		// (both keyed on this same check), so the bridge runs without an
		// authenticator. The secret appearing re-triggers this controller
		// (the informer watches it by name) and rolls the deployment
		// through the oauth-secret-version annotation.
		if !(apierrors.IsNotFound(secErr) && placement.Enabled(co.placement)) {
			statusHandler.AddConditions(status.HandleProgressingOrDegraded("OAuthClientSecretGet", "FailedGet", secErr))
			return statusHandler.FlushAndReturn(ctx, secErr)
		}
		klog.V(2).Infof("placement mode: operand secret %s/%s not found yet; waiting for the guest-side OAuth client registration", api.OperandNamespace(), secretsub.Stub().Name)
		// the crash-loop guard's surface: with an OIDC client registered
		// but no usable runtime credential, authentication is rendered
		// DISABLED (the bridge runs, login disabled) until the credential
		// lands — surfaced as an explicit Degraded condition (a non-nil
		// error through HandleProgressingOrDegraded degrades, matching
		// upstream's severity for a missing client secret) so the state
		// is visible on the CR
		if authnConfig.Spec.Type == configv1.AuthenticationTypeOIDC && len(authnConfig.Spec.OIDCProviders) > 0 {
			if _, clientConfig := authnsub.GetOIDCClientConfig(authnConfig, api.ConfigClusterConsoleNamespace, api.OpenShiftConsoleName); clientConfig != nil {
				statusHandler.AddConditions(status.HandleProgressingOrDegraded("OAuthClientSecretGet", "MissingOIDCClientCredential",
					fmt.Errorf("the guest OIDC client is registered but its runtime credential has not landed yet; authentication is served disabled until it does")))
			} else {
				statusHandler.AddConditions(status.HandleProgressingOrDegraded("OAuthClientSecretGet", "", nil))
			}
		} else {
			statusHandler.AddConditions(status.HandleProgressingOrDegraded("OAuthClientSecretGet", "", nil))
		}
		clientSecret = nil
	} else {
		// upstream emits this condition unconditionally after the Get; a
		// nil error is the healthy arm (Degraded=False/Progressing=False),
		// which clears the MissingOIDCClientCredential fossil once the
		// carried operand secret lands
		statusHandler.AddConditions(status.HandleProgressingOrDegraded("OAuthClientSecretGet", "FailedGet", nil))
	}

	// In placement mode the operator-side console URL is authoritative and
	// may carry an explicit port (a console served on a non-443 port, for
	// example behind a port-forward); the bridge derives its OAuth redirect
	// URI from consoleBaseAddress, so the port must survive. Cluster-mode
	// URLs are route-derived and always 443 — the hostname-only form keeps
	// that behavior byte-identical.
	consoleHost := placement.ConsoleHost(consoleURL, co.placement)

	cm, cmErrReason, cmErr := co.SyncConfigMap(
		ctx,
		set.Operator,
		set.Console,
		clientSecret,
		set.Infrastructure,
		set.OAuth,
		authnConfig,
		consoleRoute,
		controllerContext.Recorder(),
		consoleHost,
		techPreviewEnabled,
		olmLifecycleMetadataEnabled,
		additionalHosts,
	)
	statusHandler.AddConditions(status.HandleProgressingOrDegraded("ConfigMapSync", cmErrReason, cmErr))
	if cmErr != nil {
		return statusHandler.FlushAndReturn(ctx, cmErr)
	}

	serviceCAConfigMap, serviceCAErrReason, serviceCAErr := co.SyncServiceCAConfigMap(ctx, set.Operator)
	statusHandler.AddConditions(status.HandleProgressingOrDegraded("ServiceCASync", serviceCAErrReason, serviceCAErr))
	if serviceCAErr != nil {
		return statusHandler.FlushAndReturn(ctx, serviceCAErr)
	}

	trustedCAConfigMap, trustedCAErrReason, trustedCAErr := co.SyncTrustedCAConfigMap(ctx, set.Operator)
	statusHandler.AddConditions(status.HandleProgressingOrDegraded("TrustedCASync", trustedCAErrReason, trustedCAErr))
	if trustedCAErr != nil {
		return statusHandler.FlushAndReturn(ctx, trustedCAErr)
	}

	var oauthServingCertConfigMap *corev1.ConfigMap
	switch authnConfig.Spec.Type {
	// We don't disable auth since the internal OAuth server is not disabled even with auth type 'None'.
	case "", configv1.AuthenticationTypeIntegratedOAuth, configv1.AuthenticationTypeNone:
		var oauthServingCertErrReason string
		var oauthServingCertErr error

		oauthServingCertConfigMap, oauthServingCertErrReason, oauthServingCertErr = co.ValidateOAuthServingCertConfigMap(ctx)
		statusHandler.AddConditions(status.HandleProgressingOrDegraded("OAuthServingCertValidation", oauthServingCertErrReason, oauthServingCertErr))
		if oauthServingCertErr != nil {
			return statusHandler.FlushAndReturn(ctx, oauthServingCertErr)
		}
	}

	// In placement mode the serving certificate is a provided
	// (cert-manager-managed) secret, not the service-CA-signed
	// console-serving-cert — unless the guest custom-hostname certificate
	// carry covers the effective console hostname, in which case the
	// carried secret replaces it (see customcert.go for the precedence;
	// the sanitized CR carries a custom hostname only when the carry
	// covers it, so the two clamps agree).
	servingCertSecretName := api.ConsoleServingCertName
	if placement.Enabled(co.placement) {
		servingCertSecretName, _ = placement.ResolveConsoleServingCert(set.Operator.Spec.Ingress.ConsoleURL, co.customCertState().Console, co.placement)
	}
	consoleServingCertSecret, servingCertErr := co.secretsLister.Secrets(api.OperandNamespace()).Get(servingCertSecretName)
	statusHandler.AddConditions(status.HandleProgressingOrDegraded("ConsoleServingCertSecretGet", "FailedGet", servingCertErr))
	if servingCertErr != nil {
		return statusHandler.FlushAndReturn(ctx, servingCertErr)
	}

	actualDeployment, depErrReason, depErr := co.SyncDeployment(
		ctx,
		set.Operator,
		cm,
		serviceCAConfigMap,
		oauthServingCertConfigMap,
		targetNamespaceAuthServerCA,
		trustedCAConfigMap,
		clientSecret,
		sessionSecret,
		consoleServingCertSecret,
		set.Proxy,
		set.Infrastructure,
		authnConfig,
		controllerContext.Recorder(),
	)
	statusHandler.AddConditions(status.HandleProgressingOrDegraded("DeploymentSync", depErrReason, depErr))
	if depErr != nil {
		return statusHandler.FlushAndReturn(ctx, depErr)
	}

	statusHandler.UpdateDeploymentGeneration(actualDeployment)
	statusHandler.UpdateReadyReplicas(actualDeployment.Status.ReadyReplicas)
	statusHandler.UpdateObservedGeneration(set.Operator.ObjectMeta.Generation)

	statusHandler.AddCondition(status.HandleProgressing("SyncLoopRefresh", "InProgress", func() error {
		version := os.Getenv("OPERATOR_IMAGE_VERSION")
		isUpgrading := co.versionGetter.GetVersions()["operator"] != version

		if isUpgrading {
			if err := checkDeploymentRolloutStatus(actualDeployment); err != nil {
				return err
			}
			co.versionGetter.SetVersion("operator", version)
		}
		return nil
	}()))

	statusHandler.AddCondition(status.HandleAvailable(co.evaluateDeploymentAvailability(actualDeployment)))

	// if we survive the gauntlet, we need to update the console config with the
	// public hostname so that the world can know the console is ready to roll
	klog.V(4).Infoln("sync_v400: updating console status")

	_, consoleConfigErr := co.SyncConsoleConfig(ctx, set.Console, consoleURL.String())
	statusHandler.AddCondition(status.HandleDegraded("ConsoleConfig", "FailedUpdate", consoleConfigErr))
	if consoleConfigErr != nil {
		klog.Errorf("could not update console config status: %v", consoleConfigErr)
		return statusHandler.FlushAndReturn(ctx, consoleConfigErr)
	}

	// the public console-config lands in openshift-config-managed on the
	// config API: config-anchored
	_, _, consolePublicConfigErr := co.SyncConsolePublicConfig(ctx, consoleURL.String(), co.configRecorder)
	statusHandler.AddCondition(status.HandleDegraded("ConsolePublicConfigMap", "FailedApply", consolePublicConfigErr))
	if consolePublicConfigErr != nil {
		klog.Errorf("could not update public console config status: %v", consolePublicConfigErr)
		return statusHandler.FlushAndReturn(ctx, consolePublicConfigErr)
	}

	klog.V(4).Infof("sync loop 4.0.0 complete")
	return statusHandler.FlushAndReturn(ctx, nil)
}

func (co *consoleOperator) SyncConsoleConfig(ctx context.Context, consoleConfig *configv1.Console, consoleURL string) (*configv1.Console, error) {
	oldURL := consoleConfig.Status.ConsoleURL
	metrics.HandleConsoleURL(oldURL, consoleURL)
	if oldURL != consoleURL {
		klog.V(4).Infof("updating console.config.openshift.io with url: %v", consoleURL)
		var result *configv1.Console
		err := controllersutil.RetryOnTransientError(func() error {
			latest, e := co.consoleConfigClient.Get(ctx, consoleConfig.Name, metav1.GetOptions{})
			if e != nil {
				return e
			}
			latest.Status.ConsoleURL = consoleURL
			result, e = co.consoleConfigClient.UpdateStatus(ctx, latest, metav1.UpdateOptions{})
			return e
		})
		return result, err
	}
	return consoleConfig, nil
}

func (co *consoleOperator) SyncConsolePublicConfig(ctx context.Context, consoleURL string, recorder events.Recorder) (*corev1.ConfigMap, bool, error) {
	requiredConfigMap := configmapsub.DefaultPublicConfig(consoleURL)
	var cm *corev1.ConfigMap
	var changed bool
	err := controllersutil.RetryOnTransientError(func() error {
		var e error
		cm, changed, e = resourceapply.ApplyConfigMap(ctx, co.configSideConfigMapClient, recorder, requiredConfigMap)
		return e
	})
	return cm, changed, err
}

func (co *consoleOperator) SyncDeployment(
	ctx context.Context,
	operatorConfig *operatorv1.Console,
	cm *corev1.ConfigMap,
	serviceCAConfigMap *corev1.ConfigMap,
	oauthServingCertConfigMap *corev1.ConfigMap,
	authServerCAConfigMap *corev1.ConfigMap,
	trustedCAConfigMap *corev1.ConfigMap,
	sec *corev1.Secret,
	sessionSecret *corev1.Secret,
	consoleServingCertSecret *corev1.Secret,
	proxyConfig *configv1.Proxy,
	infrastructureConfig *configv1.Infrastructure,
	authnConfig *configv1.Authentication,
	recorder events.Recorder,
) (consoleDeployment *appsv1.Deployment, reason string, err error) {
	updatedOperatorConfig := operatorConfig.DeepCopy()
	scheduling, schedulingErr := co.getPlacementScheduling()
	if schedulingErr != nil {
		return nil, "FailedGetSchedulingConfig", schedulingErr
	}
	requiredDeployment := deploymentsub.DefaultDeployment(
		operatorConfig,
		cm,
		serviceCAConfigMap,
		oauthServingCertConfigMap,
		authServerCAConfigMap,
		trustedCAConfigMap,
		sec,
		sessionSecret,
		consoleServingCertSecret,
		proxyConfig,
		infrastructureConfig,
		co.placement,
		scheduling,
	)
	genChanged := operatorConfig.ObjectMeta.Generation != operatorConfig.Status.ObservedGeneration

	if genChanged {
		klog.V(4).Infof("deployment generation changed from %d to %d", operatorConfig.ObjectMeta.Generation, operatorConfig.Status.ObservedGeneration)
	}
	deploymentsub.LogDeploymentAnnotationChanges(co.deploymentClient, requiredDeployment, ctx)

	expectedGen := resourcemerge.ExpectedDeploymentGeneration(requiredDeployment, updatedOperatorConfig.Status.Generations)
	// After the operator updates the deployment, the deployment informer
	// triggers a re-sync before the operator config informer has processed
	// the corresponding status write. The stale expected generation causes
	// a no-op update and a spurious DeploymentUpdated event. Use the
	// in-memory cached generation to bridge the informer cache gap.
	if co.lastAppliedDeploymentGeneration > expectedGen {
		expectedGen = co.lastAppliedDeploymentGeneration
	}

	var deployment *appsv1.Deployment
	applyDepErr := controllersutil.RetryOnTransientError(func() error {
		var e error
		deployment, _, e = resourceapply.ApplyDeployment(
			ctx,
			co.deploymentClient,
			recorder,
			requiredDeployment,
			expectedGen,
		)
		return e
	})

	if applyDepErr != nil {
		return nil, "FailedApply", applyDepErr
	}
	co.lastAppliedDeploymentGeneration = deployment.Generation
	return deployment, "", nil
}

// evaluateDeploymentAvailability checks whether the console deployment should
// be reported as available. When replicas drop to zero during a transient
// disruption (e.g. node reboot in conformance-serial tests), the operator
// suppresses Available=False for up to deploymentAvailableGracePeriod to
// avoid alarming ClusterOperator condition blips.
func (co *consoleOperator) evaluateDeploymentAvailability(deployment *appsv1.Deployment) (prefix string, reason string, err error) {
	prefix = "Deployment"
	if deploymentsub.IsAvailable(deployment) {
		co.lastDeploymentAvailableTime = time.Now()
		return prefix, "", nil
	}
	if sinceLast := time.Since(co.lastDeploymentAvailableTime); !co.lastDeploymentAvailableTime.IsZero() && sinceLast <= deploymentAvailableGracePeriod {
		klog.V(4).Infof("deployment has 0 available replicas but was available %v ago, within %v grace period",
			sinceLast, deploymentAvailableGracePeriod)
		return prefix, "", nil
	}
	return prefix, "InsufficientReplicas", fmt.Errorf("%v replicas available for console deployment", deployment.Status.ReadyReplicas)
}

// apply configmap (needs route)
// by the time we get to the configmap, we can assume the route exits & is configured properly
// therefore no additional error handling is needed here.
func (co *consoleOperator) SyncConfigMap(
	ctx context.Context,
	operatorConfig *operatorv1.Console,
	consoleConfig *configv1.Console,
	oAuthClientSecret *corev1.Secret,
	infrastructureConfig *configv1.Infrastructure,
	oauthConfig *configv1.OAuth,
	authConfig *configv1.Authentication,
	activeConsoleRoute *routev1.Route,
	recorder events.Recorder,
	consoleHost string,
	techPreviewEnabled bool,
	olmLifecycleMetadataEnabled bool,
	additionalHosts []string,
) (consoleConfigMap *corev1.ConfigMap, reason string, err error) {

	managedConfig, mcErr := co.managedNSConfigMapLister.ConfigMaps(api.OpenShiftConfigManagedNamespace).Get(api.OpenShiftConsoleConfigMapName)
	if mcErr != nil {
		if !apierrors.IsNotFound(mcErr) {
			return nil, "FailedGetManagedConfig", mcErr
		}
		managedConfig = &corev1.ConfigMap{}
	}
	if placement.Enabled(co.placement) {
		// the guest's managed console-config layer is user-side
		// configuration for a management-side workload; it is clamped so a
		// guest cluster-admin cannot rewrite servingInfo, consoleBaseAddress
		// or the off-cluster endpoint settings
		managedConfig = &corev1.ConfigMap{}
	}
	nodeList, nodeListErr := co.nodeLister.List(labels.Everything())
	if nodeListErr != nil {
		return nil, "FailedListNodes", nodeListErr
	}
	nodeArchitectures, nodeOperatingSystems := getNodeComputeEnvironments(nodeList)

	// TODO: currently there's no way to get this for authentication type OIDC
	inactivityTimeoutSeconds := 0
	switch authConfig.Spec.Type {
	case "", configv1.AuthenticationTypeIntegratedOAuth:
		oauthClient, oacErr := co.oauthClientLister.Get(oauthsub.Stub().Name)
		if oacErr != nil {
			return nil, "FailedGetOAuthClient", oacErr
		}
		if oauthClient.AccessTokenInactivityTimeoutSeconds != nil {
			inactivityTimeoutSeconds = int(*oauthClient.AccessTokenInactivityTimeoutSeconds)
		} else {
			if oauthConfig.Spec.TokenConfig.AccessTokenInactivityTimeout != nil {
				inactivityTimeoutSeconds = int(oauthConfig.Spec.TokenConfig.AccessTokenInactivityTimeout.Seconds())
			}
		}
	}

	availablePlugins := co.GetAvailablePlugins(operatorConfig.Spec.Plugins)

	monitoringSharedConfig, mscErr := co.managedNSConfigMapLister.ConfigMaps(api.OpenShiftConfigManagedNamespace).Get(api.OpenShiftMonitoringConfigMapName)
	if mscErr != nil {
		if !apierrors.IsNotFound(mscErr) {
			return nil, "FailedGetMonitoringSharedConfig", mscErr
		}
		monitoringSharedConfig = &corev1.ConfigMap{}
	}

	telemetryConfig, tcErr := co.GetTelemetryConfiguration(ctx, operatorConfig)
	if tcErr != nil {
		return nil, "FailedGetTelemetryConfig", tcErr
	}

	var (
		copiedCSVsDisabled bool
		ccdErr             error
	)
	if !co.trackables.isOLMDisabled {
		copiedCSVsDisabled, ccdErr = co.isCopiedCSVsDisabled(ctx)
		if ccdErr != nil {
			return nil, "FailedGetOLMConfig", ccdErr
		}
	}

	tlsMinVersion, tlsCiphers, tlsGroups, tlsErr := getTLSConfigFromObservedConfig(operatorConfig)
	if tlsErr != nil {
		return nil, "FailedGetTLSConfig", tlsErr
	}

	defaultConfigmap, _, err := configmapsub.DefaultConfigMap(
		operatorConfig,
		consoleConfig,
		authConfig,
		managedConfig,
		monitoringSharedConfig,
		infrastructureConfig,
		activeConsoleRoute,
		inactivityTimeoutSeconds,
		availablePlugins,
		nodeArchitectures,
		nodeOperatingSystems,
		copiedCSVsDisabled,
		telemetryConfig,
		consoleHost,
		techPreviewEnabled,
		olmLifecycleMetadataEnabled,
		additionalHosts,
		tlsMinVersion,
		tlsCiphers,
		tlsGroups,
		co.placement,
		oAuthClientSecret,
	)
	if err != nil {
		return nil, "FailedConsoleConfigBuilder", err
	}
	var cm *corev1.ConfigMap
	var cmChanged bool
	cmErr := controllersutil.RetryOnTransientError(func() error {
		var e error
		cm, cmChanged, e = resourceapply.ApplyConfigMap(ctx, co.configMapClient, recorder, defaultConfigmap)
		return e
	})
	if cmErr != nil {
		return nil, "FailedApply", cmErr
	}
	if cmChanged {
		klog.V(4).Infoln("new console config yaml:")
		klog.V(4).Infof("%s", cm.Data)
	}
	return cm, "ConsoleConfigBuilder", cmErr
}

// Build telemetry configuration in following order:
//  1. check if the telemetry client is available and set the "TELEMETER_CLIENT_DISABLED" annotation accordingly
//  2. get telemetry annotation from console-operator config
//  3. get default telemetry value from telemetry-config configmap
//  4. get CLUSTER_ID from the cluster-version config
//  5. get ORGANIZATION_ID and ACCOUNT_MAIL from OCM, if they are not already set
func (co *consoleOperator) GetTelemetryConfiguration(ctx context.Context, operatorConfig *operatorv1.Console) (map[string]string, error) {
	telemetryConfig := make(map[string]string)

	if len(operatorConfig.Annotations) > 0 {
		for k, v := range operatorConfig.Annotations {
			if strings.HasPrefix(k, telemetry.TelemetryAnnotationPrefix) && len(k) > len(telemetry.TelemetryAnnotationPrefix) {
				telemetryConfig[k[len(telemetry.TelemetryAnnotationPrefix):]] = v
			}
		}
	}

	telemetryConfigMap, err := co.operatorNSConfigMapLister.ConfigMaps(api.OpenShiftConsoleOperatorNamespace).Get(telemetry.TelemetryConfigMapName)
	if err != nil {
		return telemetryConfig, err
	}

	if len(telemetryConfigMap.Data) > 0 {
		for k, v := range telemetryConfigMap.Data {
			telemetryConfig[k] = v
		}
	}

	clusterID, err := telemetry.GetClusterID(co.clusterVersionLister)
	if err != nil {
		return nil, err
	}
	telemetryConfig["CLUSTER_ID"] = clusterID

	telemeterClientIsAvailable, err := telemetry.IsTelemeterClientAvailable(co.monitoringDeploymentLister)
	if err != nil {
		return telemetryConfig, err
	}
	telemetryConfig["TELEMETER_CLIENT_DISABLED"] = fmt.Sprintf("%t", !telemeterClientIsAvailable)

	var accessToken string
	accessToken, err = telemetry.GetAccessToken(co.configNSSecretLister)
	if err != nil {
		klog.V(4).Infof("telemetry config: failed to get access token, proceeding without organization metadata: %v", err)
		accessToken = ""
	}
	organizationID, accountMail, refreshCache := telemetry.GetOrganizationMeta(telemetryConfig, co.trackables.organizationID, co.trackables.accountMail, clusterID, accessToken)
	// cache fetched ORGANIZATION_ID and ACCOUNT_MAIL
	if refreshCache {
		co.trackables.organizationID = organizationID
		co.trackables.accountMail = accountMail
	}
	telemetryConfig["ORGANIZATION_ID"] = organizationID
	telemetryConfig["ACCOUNT_MAIL"] = accountMail

	return telemetryConfig, nil
}

// apply service-ca configmap
func (co *consoleOperator) SyncServiceCAConfigMap(ctx context.Context, operatorConfig *operatorv1.Console) (consoleCM *corev1.ConfigMap, reason string, err error) {
	if placement.Enabled(co.placement) {
		// No injection request and no operand asset: the HCP-namespace guest
		// service-serving CA (ConfigMap service-serving-ca) is mounted
		// directly by the deployment builder. On a non-OpenShift management
		// cluster the injection annotation is inert anyway; on an OpenShift
		// one it would mint a useless (and wrong-cluster) cert.
		return nil, "", nil
	}
	required := configmapsub.DefaultServiceCAConfigMap(operatorConfig)
	// we can't use `resourceapply.ApplyConfigMap` since it compares data, and the service serving cert operator injects the data
	existing, err := co.targetNSConfigMapLister.ConfigMaps(required.Namespace).Get(required.Name)
	if apierrors.IsNotFound(err) {
		var actual *corev1.ConfigMap
		createErr := controllersutil.RetryOnTransientError(func() error {
			var e error
			actual, e = co.configMapClient.ConfigMaps(required.Namespace).Create(ctx, required, metav1.CreateOptions{})
			return e
		})
		if createErr == nil {
			klog.V(4).Infoln("service-ca configmap created")
			return actual, "", nil
		}
		return actual, "FailedCreate", createErr
	}
	if err != nil {
		return nil, "FailedGet", err
	}

	modified := resourcemerge.BoolPtr(false)
	resourcemerge.EnsureObjectMeta(modified, &existing.ObjectMeta, required.ObjectMeta)
	if !*modified {
		klog.V(4).Infoln("service-ca configmap exists and is in the correct state")
		return existing, "", nil
	}

	var actual *corev1.ConfigMap
	updateErr := controllersutil.RetryOnTransientError(func() error {
		latest, e := co.configMapClient.ConfigMaps(required.Namespace).Get(ctx, required.Name, metav1.GetOptions{})
		if e != nil {
			return e
		}
		resourcemerge.EnsureObjectMeta(resourcemerge.BoolPtr(false), &latest.ObjectMeta, required.ObjectMeta)
		actual, e = co.configMapClient.ConfigMaps(required.Namespace).Update(ctx, latest, metav1.UpdateOptions{})
		return e
	})
	if updateErr == nil {
		klog.V(4).Infoln("service-ca configmap updated")
		return actual, "", nil
	}
	return actual, "FailedUpdate", updateErr
}

func (co *consoleOperator) SyncTrustedCAConfigMap(ctx context.Context, operatorConfig *operatorv1.Console) (trustedCA *corev1.ConfigMap, reason string, err error) {
	required := configmapsub.DefaultTrustedCAConfigMap(operatorConfig)
	existing, err := co.targetNSConfigMapLister.ConfigMaps(required.Namespace).Get(required.Name)
	if apierrors.IsNotFound(err) {
		var actual *corev1.ConfigMap
		createErr := controllersutil.RetryOnTransientError(func() error {
			var e error
			actual, e = co.configMapClient.ConfigMaps(required.Namespace).Create(ctx, required, metav1.CreateOptions{})
			return e
		})
		if createErr != nil {
			return actual, "FailedCreate", createErr
		}
		klog.V(4).Infoln("trusted-ca-bundle configmap created")
		return actual, "", nil
	}
	if err != nil {
		return nil, "FailedGet", err
	}

	modified := resourcemerge.BoolPtr(false)
	resourcemerge.EnsureObjectMeta(modified, &existing.ObjectMeta, required.ObjectMeta)
	if !*modified {
		klog.V(4).Infoln("trusted-ca-bundle configmap exists and is in the correct state")
		return existing, "", nil
	}

	var actual *corev1.ConfigMap
	updateErr := controllersutil.RetryOnTransientError(func() error {
		latest, e := co.configMapClient.ConfigMaps(required.Namespace).Get(ctx, required.Name, metav1.GetOptions{})
		if e != nil {
			return e
		}
		resourcemerge.EnsureObjectMeta(resourcemerge.BoolPtr(false), &latest.ObjectMeta, required.ObjectMeta)
		actual, e = co.configMapClient.ConfigMaps(required.Namespace).Update(ctx, latest, metav1.UpdateOptions{})
		return e
	})
	if updateErr != nil {
		return actual, "FailedUpdate", updateErr
	}
	klog.V(4).Infoln("trusted-ca-bundle configmap updated")
	return actual, "", nil
}

// SyncTechPreview determines if tech preview features should be enabled based on cluster FeatureSet
func (co *consoleOperator) SyncTechPreview() (techPreviewEnabled bool, reason string, err error) {
	featureGate, err := co.featureGateLister.Get(api.ConfigResourceName)
	if err != nil {
		klog.V(4).Infof("failed to get FeatureGate resource: %v", err)
		return false, "FailedGet", err
	}

	techPreviewEnabled = featureGate.Spec.FeatureSet == configv1.TechPreviewNoUpgrade

	if techPreviewEnabled {
		klog.V(4).Infoln("Console Technology Preview features enabled based on cluster FeatureSet TechPreviewNoUpgrade.")
	}
	return techPreviewEnabled, "", nil
}

// Replace with features.FeatureGateOLMLifecycleAndCompatibility once openshift/api is bumped.
const olmLifecycleAndCompatibilityFeatureGate configv1.FeatureGateName = "OLMLifecycleAndCompatibility"

// SyncOLMLifecycleMetadata determines if OLM lifecycle metadata features should be enabled
// by checking if the OLMLifecycleAndCompatibility feature gate is enabled in the cluster.
func (co *consoleOperator) SyncOLMLifecycleMetadata() (olmLifecycleMetadataEnabled bool, reason string, err error) {
	featureGate, err := co.featureGateLister.Get(api.ConfigResourceName)
	if err != nil {
		klog.V(4).Infof("failed to get FeatureGate resource: %v", err)
		return false, "FailedGet", err
	}

	for _, versionedGates := range featureGate.Status.FeatureGates {
		for _, gate := range versionedGates.Enabled {
			if gate.Name == olmLifecycleAndCompatibilityFeatureGate {
				klog.V(4).Infoln("OLM lifecycle metadata features are enabled based on the OLMLifecycleAndCompatibility feature gate")
				return true, "", nil
			}
		}
	}
	return false, "", nil
}

// SyncCustomLogos validates the guest custom-logo references and copies
// the referenced ConfigMaps into the operand namespace (see
// UpdateCustomLogoSyncSources). Any invalid reference degrades the sync
// before a copy or a deployment render happens.
func (co *consoleOperator) SyncCustomLogos(ctx context.Context, operatorConfig *operatorv1.Console) (error, string) {
	if operatorConfig.Spec.Customization.CustomLogoFile.Name != "" || operatorConfig.Spec.Customization.CustomLogoFile.Key != "" {
		return co.SyncCustomLogoConfigMap(ctx, operatorConfig)
	}

	var (
		aggregatedError error
		err             error
		reason          string
	)
	for _, logo := range operatorConfig.Spec.Customization.Logos {
		for _, theme := range logo.Themes {
			logoToSync := theme.Source.ConfigMap
			if err, reason = co.ValidateCustomLogo(logoToSync); err != nil {
				if aggregatedError == nil {
					aggregatedError = fmt.Errorf("error syncing custom logos:  - Invalid config: %v, %s", logoToSync, err.Error())
				} else {
					aggregatedError = fmt.Errorf("%s  - %v, %s", aggregatedError.Error(), logoToSync, err.Error())
				}
			}
		}
	}
	if aggregatedError != nil {
		return aggregatedError, reason
	}
	return co.UpdateCustomLogoSyncSources(ctx, &operatorConfig.Spec.Customization)
}

// TODO remove deprecated CustomLogoFile API
func (co *consoleOperator) SyncCustomLogoConfigMap(ctx context.Context, operatorConfig *operatorv1.Console) (error, string) {
	var customLogoRef = operatorv1.ConfigMapFileReference(operatorConfig.Spec.Customization.CustomLogoFile)
	klog.V(4).Infof("[SyncCustomLogoConfigMap] syncing customLogoFile, Name: %s, Key: %s", customLogoRef.Name, customLogoRef.Key)
	err, reason := co.ValidateCustomLogo(&customLogoRef)
	if err != nil {
		klog.V(4).Infof("[SyncCustomLogoConfigMap] failed to sync customLogoFile, %v", err)
		return err, reason
	}
	// the legacy API is the masthead slot: sync its reference only (the
	// API forbids logos and customLogoFile being set at the same time)
	legacyOnly := operatorv1.ConsoleCustomization{CustomLogoFile: operatorConfig.Spec.Customization.CustomLogoFile}
	return co.UpdateCustomLogoSyncSources(ctx, &legacyOnly)
}

func (co *consoleOperator) ValidateOAuthServingCertConfigMap(ctx context.Context) (oauthServingCert *corev1.ConfigMap, reason string, err error) {
	oauthServingCertConfigMap, err := co.targetNSConfigMapLister.ConfigMaps(api.OperandNamespace()).Get(api.OAuthServingCertConfigMapName)
	if err != nil {
		klog.V(4).Infoln("oauth-serving-cert configmap not found")
		return nil, "FailedGet", fmt.Errorf("oauth-serving-cert configmap not found")
	}

	_, caBundle := oauthServingCertConfigMap.Data["ca-bundle.crt"]
	if !caBundle {
		return nil, "MissingOAuthServingCertBundle", fmt.Errorf("oauth-serving-cert configmap is missing ca-bundle.crt data")
	}
	return oauthServingCertConfigMap, "", nil
}

// UpdateCustomLogoSyncSources copies the custom-logo ConfigMaps the
// customization references from the guest's openshift-config namespace
// into the operand namespace and removes the copies of references that
// went away. Copies are plain applies: created when absent, updated when
// the content differs, deleted when the reference goes away. In cluster
// mode the copy keeps the guest-chosen source name (upstream behavior);
// in placement mode it lands under the fixed per-slot name (see
// placement.LogoCopyDestinations), so a guest-chosen name is never an
// object name in the shared operand (HCP) namespace. The tracked list
// from the previous sync — the destination names — drives the removals.
func (co *consoleOperator) UpdateCustomLogoSyncSources(ctx context.Context, customization *operatorv1.ConsoleCustomization) (error, string) {
	klog.V(4).Infof("[UpdateCustomLogoSyncSources] syncing custom logo configmap resources: %+v", customization)

	destinations := placement.LogoCopyDestinations(customization, co.placement)
	current := sets.New[string]()
	for _, destination := range destinations {
		current.Insert(destination)
	}

	// copies, in a deterministic order
	for _, source := range slices.Sorted(maps.Keys(destinations)) {
		if err := co.syncCustomLogoConfigMap(ctx, source, destinations[source]); err != nil {
			return fmt.Errorf("error syncing custom logo configmap %q: %w", source, err), "FailedCustomLogoSync"
		}
	}

	// references that went away: remove their copies
	for _, destination := range co.trackables.customLogoConfigMaps {
		if current.Has(destination) {
			continue
		}
		if err := co.configMapClient.ConfigMaps(api.OperandNamespace()).Delete(ctx, destination, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("error removing the custom logo configmap copy %q: %w", destination, err), "FailedCustomLogoSync"
		}
	}

	tracked := current.UnsortedList()
	slices.Sort(tracked)
	co.trackables.customLogoConfigMaps = tracked
	return nil, ""
}

// syncCustomLogoConfigMap copies one guest logo ConfigMap into the
// operand namespace under the given destination name: the guest-chosen
// source name in cluster mode (upstream behavior), the fixed slot name in
// placement mode. A plain apply: created when absent, updated when the
// content differs.
func (co *consoleOperator) syncCustomLogoConfigMap(ctx context.Context, sourceName, destinationName string) error {
	source, err := co.configNSConfigMapLister.ConfigMaps(api.OpenShiftConfigNamespace).Get(sourceName)
	if err != nil {
		return fmt.Errorf("failed to get the logo configMap %q: %w", sourceName, err)
	}
	required := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: destinationName, Namespace: api.OperandNamespace()},
		Data:       source.Data,
		BinaryData: source.BinaryData,
	}
	existing, err := co.targetNSConfigMapLister.ConfigMaps(api.OperandNamespace()).Get(destinationName)
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	if err != nil {
		existing = nil
	}
	if existing != nil && logoDataEquals(existing, required) {
		return nil
	}
	if existing == nil {
		_, err = co.configMapClient.ConfigMaps(api.OperandNamespace()).Create(ctx, required, metav1.CreateOptions{})
		return err
	}
	required.ResourceVersion = existing.ResourceVersion
	_, err = co.configMapClient.ConfigMaps(api.OperandNamespace()).Update(ctx, required, metav1.UpdateOptions{})
	return err
}

// logoDataEquals compares the logo payload a copy carries (the whole
// guest ConfigMap content).
func logoDataEquals(a, b *corev1.ConfigMap) bool {
	return equality.Semantic.DeepEqual(a.Data, b.Data) && equality.Semantic.DeepEqual(a.BinaryData, b.BinaryData)
}

func (co *consoleOperator) ValidateCustomLogo(logoFileRef *operatorv1.ConfigMapFileReference) (err error, reason string) {
	logoConfigMapName := logoFileRef.Name
	logoImageKey := logoFileRef.Key

	if (len(logoConfigMapName) == 0) != (len(logoImageKey) == 0) {
		msg := "custom logo filename or key have not been set"
		klog.V(4).Infof("[ValidateCustomLogo] %s", msg)
		return customerrors.NewCustomLogoError(msg), "KeyOrFilenameInvalid"
	}
	// fine if nothing set, but don't mount it
	if len(logoConfigMapName) == 0 {
		klog.V(4).Infoln("[ValidateCustomLogo] no custom logo configured")
		return nil, ""
	}
	logoConfigMap, err := co.configNSConfigMapLister.ConfigMaps(api.OpenShiftConfigNamespace).Get(logoConfigMapName)
	// If we 404, the logo file may not have been created yet.
	if err != nil {
		msg := fmt.Sprintf("failed to get ConfigMap %v, %v", logoConfigMapName, err)
		klog.V(4).Infof("[ValidateCustomLogo] %s", msg)
		return customerrors.NewCustomLogoError(msg), "FailedGet"
	}

	_, imageDataFound := logoConfigMap.BinaryData[logoImageKey]
	if !imageDataFound {
		_, imageDataFound = logoConfigMap.Data[logoImageKey]
	}
	if !imageDataFound {
		msg := "custom logo file exists but no image provided"
		klog.V(4).Infof("[ValidateCustomLogo] %s", msg)
		return customerrors.NewCustomLogoError(msg), "NoImageProvided"
	}

	klog.V(4).Infof("[ValidateCustomLogo] custom logo %s ok to mount", logoConfigMapName)
	return nil, ""
}

// SyncCustomCert performs the guest custom-hostname certificate carries
// in placement mode: each source is copied into a STAGED operand secret
// (never mounted) and, when the material is admissible, into the
// EFFECTIVE (mounted) secret. Two independent carries, one per endpoint
// (a single certificate covering both custom hostnames is the
// HTTP/2-coalescing failure mode, so each endpoint carries its own):
//
//   - console: the secret the guest references through Console
//     spec.route.secret — the cluster-mode custom-certificate convention,
//     in the guest's openshift-config namespace; a cleared reference
//     clears the carry.
//   - downloads: the FIXED-NAME secret the guest creates in its
//     openshift-config namespace, the standard OpenShift config namespace
//     (placement.DownloadsCustomCertSourceName; cluster mode has no
//     downloads secret field on the Console CR — its standard mechanism,
//     Ingress componentRoutes, also reads the certificate from
//     openshift-config under a guest-chosen name, so there is no
//     mandatory standard name to adopt). A source the guest has not
//     created yet is an idempotent no-op.
//
// Every write goes through utilsub.EnsureMarkedSecret: the staged and
// effective secrets are applied (created or updated) and always carry
// the managed-copy mark (placement.ManagedCopyAnnotation — the
// cross-repo contract CPO's opt-out cleanup checks). The staged mirror
// is written whatever the material (it is never mounted); the effective
// secret is written only when the material
// passes the carry gate (placement.CarryRejectionReason: a mismatched
// key pair, or a certificate covering both RESOLVED hostnames — see
// placement.ResolvedHostnames), and a rejected certificate is withdrawn
// from the effective name, so the untrusted guest path can never mount
// material that would kill TLS or activate a coalescing overlap. A
// missing or removed source clears staged and effective copies (only
// when marked).
//
// Both carries are operator-performed guest→HCP — the same channel as
// the OAuth client secret carry: no platform layer holds or handles the
// certificates — and the fixed target names keep guest-chosen names away
// from operand objects. Fail-soft: a missing source secret only means no
// custom certificate; the platform secret keeps serving and the clamp
// machinery withholds the custom hostname. Outside placement mode this
// is a no-op.
//
// The third return value lists the carry rejections as clamp reasons
// (surfaced on the ConfigClamped condition).
func (co *consoleOperator) SyncCustomCert(ctx context.Context) (error, string, []string) {
	if !placement.Enabled(co.placement) {
		return nil, "", nil
	}

	// the RESOLVED hostnames (guest override after the cert-independent
	// clamps, platform value otherwise — see placement.ResolvedHostnames):
	// the pair the carry gate validates against. Cert-independent, so a
	// rejection cannot oscillate with the per-endpoint retraction; final,
	// so a clamp that changes the served host is accounted for.
	rawCR, err := co.consoleOperatorLister.Get(api.ConfigResourceName)
	if err != nil {
		return err, "FailedGetOperatorConfig", nil
	}
	desiredCR, _ := placement.ClampConsole(rawCR, co.placement)
	consoleHost, downloadsHost := placement.ResolvedHostnames(desiredCR, co.customCertState(), co.placement)

	// console: source follows the guest's spec.route.secret reference
	consoleSource := ""
	if ref := placement.CustomCertReference(desiredCR); ref.Name != "" {
		consoleSource = ref.Name
	}

	var rejections []string
	for _, carry := range []struct {
		source, staged, effective, endpoint string
	}{
		{consoleSource, placement.CustomCertStagedSecretName, placement.CustomCertSecretName, "console"},
		{placement.DownloadsCustomCertSourceName, placement.DownloadsCustomCertStagedSecretName, placement.DownloadsCustomCertSecretName, "downloads"},
	} {
		reason, err := co.syncCarriedCert(ctx, carry.source, carry.staged, carry.effective, carry.endpoint, consoleHost, downloadsHost)
		if err != nil {
			return err, "FailedCustomCertCarry", nil
		}
		if reason != "" {
			rejections = append(rejections, reason)
		}
	}
	return nil, "", rejections
}

// syncCarriedCert carries one endpoint's guest certificate: the source
// secret (in the guest's openshift-config namespace, absent when the
// reference is cleared or the source deleted) is mirrored into the staged
// operand name, validated, and — when admissible — written into the
// effective (mounted) name (both marked applies). The returned reason is
// a clamp reason, not an error: a rejected carry is the guest's
// configuration being declined, not a failed sync.
func (co *consoleOperator) syncCarriedCert(ctx context.Context, sourceName, stagedName, effectiveName, endpoint, consoleHost, downloadsHost string) (string, error) {
	operandGet := func(name string) *corev1.Secret {
		secret, err := co.secretsLister.Secrets(api.OperandNamespace()).Get(name)
		if err != nil {
			return nil // absent or unreadable: treated as absent (fail-soft)
		}
		return secret
	}

	// no source: the carry clears — staged and effective copies are
	// removed, only when marked
	if sourceName == "" {
		if err := utilsub.DeleteMarkedSecret(ctx, co.secretsClient, operandGet(stagedName)); err != nil {
			return "", err
		}
		return "", utilsub.DeleteMarkedSecret(ctx, co.secretsClient, operandGet(effectiveName))
	}
	source, err := co.configNSSecretLister.Secrets(placement.CustomCertSourceNamespace).Get(sourceName)
	if err != nil {
		if !apierrors.IsNotFound(err) {
			return "", err
		}
		source = nil
	}
	if source == nil {
		// the reference names a secret that does not exist (yet): the
		// carry clears, as above
		if err := utilsub.DeleteMarkedSecret(ctx, co.secretsClient, operandGet(stagedName)); err != nil {
			return "", err
		}
		return "", utilsub.DeleteMarkedSecret(ctx, co.secretsClient, operandGet(effectiveName))
	}

	// the staged mirror: never mounted, written whatever the material so
	// the carry state is observable; marked like every operator write
	stagedRequired := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: stagedName, Namespace: api.OperandNamespace()},
		Type:       source.Type,
		Data:       source.Data,
	}
	if err := utilsub.EnsureMarkedSecret(ctx, co.secretsClient, operandGet(stagedName), stagedRequired); err != nil {
		return "", err
	}

	// the carry gate: a mismatched key pair or a certificate covering
	// both resolved hostnames never becomes the effective (mounted)
	// secret; a previously admissible effective copy is withdrawn
	if reason := placement.CarryRejectionReason(source, consoleHost, downloadsHost); reason != "" {
		if err := utilsub.DeleteMarkedSecret(ctx, co.secretsClient, operandGet(effectiveName)); err != nil {
			return "", err
		}
		return fmt.Sprintf("guest %s certificate rejected at carry: %s", endpoint, reason), nil
	}

	// the effective (mounted) secret: the validated key pair, verbatim
	effectiveRequired := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: effectiveName, Namespace: api.OperandNamespace()},
		Type:       corev1.SecretTypeTLS,
		Data:       map[string][]byte{"tls.crt": source.Data["tls.crt"], "tls.key": source.Data["tls.key"]},
	}
	if err := utilsub.EnsureMarkedSecret(ctx, co.secretsClient, operandGet(effectiveName), effectiveRequired); err != nil {
		return "", err
	}
	return "", nil
}

func (co *consoleOperator) GetAvailablePlugins(enabledPluginsNames []string) []*v1.ConsolePlugin {
	var availablePlugins []*v1.ConsolePlugin
	for _, pluginName := range utilsub.RemoveDuplicateStr(enabledPluginsNames) {
		plugin, err := co.consolePluginLister.Get(pluginName)
		if err != nil {
			klog.Errorf("failed to get %q plugin: %v", pluginName, err)
			continue
		}
		availablePlugins = append(availablePlugins, plugin)
	}
	// Sort plugins by name to ensure deterministic processing order
	sort.Slice(availablePlugins, func(i, j int) bool {
		return availablePlugins[i].Name < availablePlugins[j].Name
	})
	return availablePlugins
}

// checkDeploymentRolloutStatus checks whether a deployment's rollout has completed
// by examining the deployment controller's own status conditions. This follows
// the 3CMO pattern (openshift/cluster-cloud-controller-manager-operator#488).
//
// See https://issues.redhat.com/browse/OCPBUGS-93982
func checkDeploymentRolloutStatus(deployment *appsv1.Deployment) error {
	if deployment.Status.ObservedGeneration < deployment.Generation {
		return fmt.Errorf("deployment generation %d not yet observed (observed: %d)",
			deployment.Generation, deployment.Status.ObservedGeneration)
	}

	for _, condition := range deployment.Status.Conditions {
		if condition.Type == appsv1.DeploymentProgressing {
			if condition.Status == corev1.ConditionTrue && condition.Reason == "NewReplicaSetAvailable" {
				return nil
			}
			if condition.Status == corev1.ConditionFalse && condition.Reason == "ProgressDeadlineExceeded" {
				return fmt.Errorf("deployment rollout stalled: ProgressDeadlineExceeded")
			}
			return fmt.Errorf("deployment rollout in progress: %s", condition.Reason)
		}
	}

	return fmt.Errorf("deployment rollout status not yet available")
}

func getNodeComputeEnvironments(nodes []*corev1.Node) ([]string, []string) {
	nodeArchitecturesSet := sets.NewString()
	nodeOperatingSystemSet := sets.NewString()
	for _, node := range nodes {
		nodeArch := node.Labels[api.NodeArchitectureLabel]
		if nodeArch == "" {
			klog.Warningf("Missing architecture label %q on node %q.", api.NodeArchitectureLabel, node.GetName())
		} else {
			nodeArchitecturesSet.Insert(nodeArch)
		}

		nodeOperatingSystem := node.Labels[api.NodeOperatingSystemLabel]
		if nodeOperatingSystem == "" {
			klog.Warningf("Missing operating system label %q on node %q", api.NodeOperatingSystemLabel, node.GetName())
		} else {
			nodeOperatingSystemSet.Insert(nodeOperatingSystem)
		}
	}
	return nodeArchitecturesSet.List(), nodeOperatingSystemSet.List()
}

func (co *consoleOperator) isCopiedCSVsDisabled(ctx context.Context) (bool, error) {
	olmConfig, err := co.dynamicClient.Resource(schema.GroupVersionResource{Group: api.OLMConfigGroup, Version: api.OLMConfigVersion, Resource: api.OLMConfigResource}).Get(ctx, api.ConfigResourceName, metav1.GetOptions{})
	if err != nil {
		return false, err
	}
	copiedCSVsDisabled, found, err := unstructured.NestedBool(olmConfig.Object, "spec", "features", "disableCopiedCSVs")
	if err != nil || !found {
		return false, err
	}

	return copiedCSVsDisabled, nil
}

func (co *consoleOperator) syncSessionSecret(
	ctx context.Context,
	operatorConfig *operatorv1.Console,
	recorder events.Recorder,
) (*corev1.Secret, error) {

	sessionSecret, err := co.secretsLister.Secrets(api.OperandNamespace()).Get(api.SessionSecretName)
	if err != nil && !apierrors.IsNotFound(err) {
		return nil, err
	}

	var required *corev1.Secret
	var changed bool
	if sessionSecret == nil {
		required = secretsub.DefaultSessionSecret(operatorConfig)
		changed = true
	} else {
		required = sessionSecret.DeepCopy()
		changed = secretsub.ResetSessionSecretKeysIfNeeded(required)
	}
	// In placement mode the secret must also carry the previous key pair
	// from the start: the bridge reads current + previous keys from
	// /var/session-secret and warns on every start while the previous files
	// are missing (a never-rotated secret has none). Cluster mode keeps the
	// upstream shape — previous keys appear only after a real rotation.
	if placement.Enabled(co.placement) {
		changed = secretsub.SeedPreviousSessionKeys(required) || changed
	}
	if !changed {
		return required, nil
	}

	var secret *corev1.Secret
	err = controllersutil.RetryOnTransientError(func() error {
		var e error
		secret, _, e = resourceapply.ApplySecret(ctx, co.secretsClient, recorder, required)
		return e
	})
	return secret, err
}

// getTLSConfigFromObservedConfig reads TLS configuration from the Console CR's observedConfig field.
func getTLSConfigFromObservedConfig(operatorConfig *operatorv1.Console) (configv1.TLSProtocolVersion, []string, []string, error) {
	if operatorConfig == nil || operatorConfig.Spec.ObservedConfig.Raw == nil {
		// Not an error - the config observer hasn't injected the config yet
		return "", nil, nil, nil
	}

	observedConfig := map[string]interface{}{}
	if err := json.Unmarshal(operatorConfig.Spec.ObservedConfig.Raw, &observedConfig); err != nil {
		return "", nil, nil, fmt.Errorf("failed to parse the operator observedConfig: %w; inspect spec.observedConfig on console.operator.openshift.io/cluster", err)
	}

	minTLSVersion, _, err := unstructured.NestedString(observedConfig, "servingInfo", "minTLSVersion")
	if err != nil {
		return "", nil, nil, fmt.Errorf("failed to read servingInfo.minTLSVersion from observedConfig: %w; inspect spec.observedConfig on console.operator.openshift.io/cluster", err)
	}

	cipherSuites, _, err := unstructured.NestedStringSlice(observedConfig, "servingInfo", "cipherSuites")
	if err != nil {
		return "", nil, nil, fmt.Errorf("failed to read servingInfo.cipherSuites from observedConfig: %w; inspect spec.observedConfig on console.operator.openshift.io/cluster", err)
	}

	groups, _, err := unstructured.NestedStringSlice(observedConfig, "servingInfo", "tlsGroups")
	if err != nil {
		return "", nil, nil, fmt.Errorf("failed to read servingInfo.tlsGroups from observedConfig: %w; inspect spec.observedConfig on console.operator.openshift.io/cluster", err)
	}

	return configv1.TLSProtocolVersion(minTLSVersion), cipherSuites, groups, nil
}

// getPlacementScheduling reads the scheduling/sidecar template ConfigMap
// from the operand (HCP) namespace. The template is required in placement
// mode (the konnectivity sidecar is mandatory); a missing ConfigMap or key
// is an error that degrades the deployment sync — the bridge must never be
// applied without the sidecar, which would leave its service proxies
// dialing the management cluster's DNS.
func (co *consoleOperator) getPlacementScheduling() (*placement.Scheduling, error) {
	if !placement.Enabled(co.placement) {
		return nil, nil
	}
	cm, err := co.targetNSConfigMapLister.ConfigMaps(api.OperandNamespace()).Get(placement.SchedulingConfigMapName)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, placement.KonnectivityRequired(placement.SchedulingConfigMapName, api.OperandNamespace())
		}
		return nil, err
	}
	scheduling, err := placement.ParseScheduling(cm)
	if err != nil {
		return nil, err
	}
	if scheduling == nil {
		return nil, placement.KonnectivityRequired(placement.SchedulingConfigMapName, api.OperandNamespace())
	}
	return scheduling, nil
}

// addPlacementClampCondition surfaces the clamp reasons computed fresh at
// the start of this sync from the raw Console and Ingress CRs as a
// ConfigClamped condition on the guest Console CR, and emits an event on
// transitions only (the resync runs every minute, so unconditional events
// would spam). The event is about the guest Console CR, so it goes through
// the config recorder and lands in the guest's
// openshift-console-operator namespace where the guest admin looks;
// the condition is the durable signal on the CR itself.
//
// With placement mode off the condition is not written unless a previous
// placement-mode run left it True — a stale clamp must clear, but a
// cluster-mode CR's status stays untouched.
func (co *consoleOperator) addPlacementClampCondition(statusHandler status.StatusHandler, controllerContext factory.SyncContext, operatorConfig *operatorv1.Console, reasons []string) {
	if !placement.Enabled(co.placement) {
		if !hasTrueClampCondition(operatorConfig) {
			return
		}
		statusHandler.AddCondition(status.ConditionUpdate{
			ConditionType: configClampedCondition,
			StatusUpdateFn: v1helpers.UpdateConditionFn(operatorv1.OperatorCondition{
				Type:   configClampedCondition,
				Status: operatorv1.ConditionFalse,
				Reason: "AsExpected",
			}),
		})
		return
	}

	condition := clampCondition(reasons)
	if !slices.Equal(reasons, co.lastClampReasons) {
		if len(reasons) > 0 {
			co.configRecorder.Eventf("PlacementConfigClamped", "control-plane placement mode clamped guest cluster configuration: %s", strings.Join(reasons, "; "))
		}
		co.lastClampReasons = reasons
	}

	statusHandler.AddCondition(status.ConditionUpdate{
		ConditionType:  configClampedCondition,
		StatusUpdateFn: v1helpers.UpdateConditionFn(condition),
	})
}

// clampCondition builds the ConfigClamped condition for the freshly
// computed clamp reasons (empty reasons = no active clamp).
func clampCondition(reasons []string) operatorv1.OperatorCondition {
	condition := operatorv1.OperatorCondition{
		Type:   configClampedCondition,
		Status: operatorv1.ConditionFalse,
		Reason: "AsExpected",
	}
	if len(reasons) > 0 {
		condition.Status = operatorv1.ConditionTrue
		condition.Reason = "PlacementModeClamp"
		condition.Message = "control-plane placement mode clamped guest cluster configuration: " + strings.Join(reasons, "; ")
	}
	return condition
}

// hasTrueClampCondition reports whether the operator CR carries a stale
// ConfigClamped condition from a previous placement-mode run.
func hasTrueClampCondition(operatorConfig *operatorv1.Console) bool {
	for _, condition := range operatorConfig.Status.Conditions {
		if condition.Type == configClampedCondition && condition.Status != operatorv1.ConditionFalse {
			return true
		}
	}
	return false
}

// configClampedCondition is a non-standard condition type: the standard
// status helpers only emit Degraded/Progressing/Available/Upgradeable.
// library-go's ClusterOperator aggregation ignores non-standard types,
// which is acceptable — the condition's audience is the guest admin.
const configClampedCondition = "ConfigClamped"
