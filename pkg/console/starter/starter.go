package starter

import (
	"context"
	"fmt"
	"os"
	"syscall"
	"time"

	// kube
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/klog/v2"
	"k8s.io/utils/clock"

	// openshift
	configv1 "github.com/openshift/api/config/v1"
	"github.com/openshift/api/oauth"
	operatorv1 "github.com/openshift/api/operator/v1"
	"github.com/openshift/console-operator/pkg/api"

	consoleapiserver "github.com/openshift/console-operator/pkg/console/configobservation/apiserver"
	"github.com/openshift/console-operator/pkg/console/configobservation/configobservercontroller"
	"github.com/openshift/console-operator/pkg/console/controllers/clidownloads"
	"github.com/openshift/console-operator/pkg/console/controllers/clioidcclientstatus"
	"github.com/openshift/console-operator/pkg/console/controllers/downloadsdeployment"
	"github.com/openshift/console-operator/pkg/console/controllers/healthcheck"
	"github.com/openshift/console-operator/pkg/console/controllers/migration"
	"github.com/openshift/console-operator/pkg/console/controllers/oauthclients"
	"github.com/openshift/console-operator/pkg/console/controllers/oauthclientsecret"
	"github.com/openshift/console-operator/pkg/console/controllers/oidcsetup"
	pdb "github.com/openshift/console-operator/pkg/console/controllers/poddisruptionbudget"
	"github.com/openshift/console-operator/pkg/console/controllers/route"
	"github.com/openshift/console-operator/pkg/console/controllers/service"
	"github.com/openshift/console-operator/pkg/console/controllers/serviceaccounts"
	"github.com/openshift/console-operator/pkg/console/controllers/storageversionmigration"
	upgradenotification "github.com/openshift/console-operator/pkg/console/controllers/upgradenotification"
	"github.com/openshift/console-operator/pkg/console/controllers/util"
	"github.com/openshift/console-operator/pkg/console/placement"
	deploymentsub "github.com/openshift/console-operator/pkg/console/subresource/deployment"
	infrastructuresub "github.com/openshift/console-operator/pkg/console/subresource/infrastructure"
	subresourceutil "github.com/openshift/console-operator/pkg/console/subresource/util"
	"github.com/openshift/library-go/pkg/controller/controllercmd"
	"github.com/openshift/library-go/pkg/controller/factory"
	"github.com/openshift/library-go/pkg/operator/configobserver/featuregates"
	"github.com/openshift/library-go/pkg/operator/events"
	"github.com/openshift/library-go/pkg/operator/managementstatecontroller"
	"github.com/openshift/library-go/pkg/operator/resourcesynccontroller"
	"github.com/openshift/library-go/pkg/operator/staleconditions"
	"github.com/openshift/library-go/pkg/operator/status"
	"github.com/openshift/library-go/pkg/operator/unsupportedconfigoverridescontroller"
	"github.com/openshift/library-go/pkg/operator/v1helpers"

	// clients
	configclient "github.com/openshift/client-go/config/clientset/versioned"

	applyoperatorv1 "github.com/openshift/client-go/operator/applyconfigurations/operator/v1"

	"github.com/go-test/deep"
	consoleoperator "github.com/openshift/console-operator/pkg/console/operator"
	"github.com/openshift/library-go/pkg/operator/loglevel"
)

const (
	clusterRoleResource    = "clusterroles"
	namespaceResource      = "namespaces"
	configMapResource      = "configmaps"
	consoleResource        = "consoles"
	infrastructureResource = "infrastructures"
	proxyResource          = "proxies"
	oauthResource          = "oauths"
	oauthClientResource    = "oauthclients"
	consolePluginResource  = "consoleplugins"
)

// tlsGroupPreferencesFeatureGate gates observation of servingInfo.tlsGroups.
// Defined locally until the openshift/api features package is vendored.
const tlsGroupPreferencesFeatureGate configv1.FeatureGateName = "TLSGroupPreferences"

func RunOperator(ctx context.Context, controllerContext *controllercmd.ControllerContext, options DualAPIOptions) error {

	// Resolve the operand namespace before any client or informer is built:
	// the operand-namespace informer factories and every operand builder read
	// api.OperandNamespace(). See resolveOperandNamespace for the resolution
	// order; the constant fallback preserves single-cluster behavior exactly
	// (the operator's own namespace is openshift-console-operator, not the
	// operand namespace, so the env var is only present where a deployer set
	// it).
	operandNamespace := resolveOperandNamespace(options.OperandNamespace)
	if operandNamespace != "" && operandNamespace != api.TargetNamespace {
		klog.Infof("operand namespace parameterized to %q (identity references stay %q)", operandNamespace, api.ConfigClusterConsoleNamespace)
	}
	api.SetOperandNamespace(operandNamespace)

	configAPI, deployAPI, err := resolveAPIs(controllerContext, options)
	if err != nil {
		return err
	}

	// Validate the placement options before anything is built: placement
	// mode is fail-fast on inconsistent operator-side input. dualMode is
	// asserted explicitly, not implied.
	dualMode := configAPI.json != deployAPI.json
	placementOpts := &options.Placement
	if err := placement.Validate(placementOpts, options.ConfigKubeconfig != "", dualMode); err != nil {
		return err
	}
	// --downloads-url is https and externally exposed: without the
	// oauth-proxy TLS sidecar nothing can terminate it, so this is a
	// guaranteed-broken configuration, not a degraded state to wait out
	if placement.Enabled(placementOpts) && placementOpts.DownloadsURL != "" && !deploymentsub.HasDownloadsTLSProxy() {
		return fmt.Errorf("--downloads-url requires OAUTH_PROXY_IMAGE (the oauth-proxy TLS sidecar terminates the downloads URL)")
	}
	// the clamp needs to know whether the downloads TLS sidecar will be
	// emitted: a guest clientDownloadsURL override is cleared when nothing
	// can terminate it
	placementOpts.DownloadsTLSProxy = deploymentsub.HasDownloadsTLSProxy()
	if placement.Enabled(placementOpts) {
		klog.Infof("control-plane placement mode: serving cert secret %q, downloads serving cert secret %q, console URL %q", placementOpts.ServingCertSecretName, placement.EffectiveDownloadsServingCertSecretName(placementOpts), placementOpts.ConsoleURL)
	}

	cl, err := buildClients(configAPI, deployAPI, placementOpts)
	if err != nil {
		return err
	}

	if placement.Enabled(placementOpts) {
		// warn, don't fail: allow cert-manager lag between secret creation
		// and operator startup
		if _, err := cl.deployKubeClient.CoreV1().Secrets(api.OperandNamespace()).Get(ctx, placementOpts.ServingCertSecretName, metav1.GetOptions{}); err != nil {
			klog.Warningf("placement mode: serving cert secret %s/%s not available yet (%v); the sync loop will wait for it", api.OperandNamespace(), placementOpts.ServingCertSecretName, err)
		}
		// same fail-soft shape for the downloads sidecar's own secret (it
		// exists only when the sidecar is emitted at all)
		if deploymentsub.HasDownloadsTLSProxy() {
			if _, err := cl.deployKubeClient.CoreV1().Secrets(api.OperandNamespace()).Get(ctx, placement.EffectiveDownloadsServingCertSecretName(placementOpts), metav1.GetOptions{}); err != nil {
				klog.Warningf("placement mode: downloads serving cert secret %s/%s not available yet (%v); the downloads pod will wait for it", api.OperandNamespace(), placement.EffectiveDownloadsServingCertSecretName(placementOpts), err)
			}
		}
	}

	// In dual mode the operand objects are applied to a different cluster
	// than the one hosting the Console CR: the CR's UID is meaningless there
	// and the deployment cluster's garbage collector would treat the
	// dependents as orphans to delete, so operand objects carry no owner
	// references.
	subresourceutil.SetOwnerRefsEnabled(!cl.dualMode)

	// In dual mode these are NOT the controllerContext recorder: that one
	// is built from --kubeconfig, i.e. the config API, while the events are
	// anchored to objects on both clusters. See newEventRecorders: the
	// deployment recorder carries the in-cluster identity for
	// deployment-anchored events, the config recorder the minted identity
	// for config-anchored ones (Console CR clamps, ClusterOperator status,
	// OAuthClient, feature gates). In single mode both are the
	// controllerContext recorder and nothing changes.
	recorders := newEventRecorders(ctx, controllerContext, cl)

	// The operator client read by controllers that gate on the CR's
	// managementState but must observe the placement clamp: the resource
	// syncer skips every copy while the RAW guest CR reads Removed (the
	// HostedCluster owns lifecycle, the clamp reports Managed), and the
	// status-writing controllers below would mirror the raw state into the
	// ClusterOperator (ManagementStateDegraded, Upgradeable=False) that the
	// clamps are supposed to neutralize. In placement mode they read the
	// clamped state instead; writes pass through unchanged.
	clampedOperatorClient := placement.NewClampedOperatorClient(cl.operatorClient, placementOpts)

	versionGetter := status.NewVersionGetter()

	// the resource syncer copies config maps into the operand namespace:
	// its events describe the deployment-side copies
	resourceSyncerInformers, resourceSyncer := getResourceSyncer(recorders.deploy, cl.configKubeClient, cl.deployKubeClient, cl.dualMode, clampedOperatorClient, cl.operandSyncerFactory)

	// watches the guest Authentication CR: config-anchored
	oauthClientsSwitchedInformer := util.NewSwitchedInformer(ctx,
		cl.oauthClient,
		resync,
		cl.configInformers.Config().V1().Authentications(),
		recorders.config,
	)

	err = startStaticResourceSyncing(resourceSyncer)
	if err != nil {
		return err
	}

	desiredVersion := status.VersionForOperatorFromEnv()
	missingVersion := "0.0.1-snapshot"

	featureGateAccessor := featuregates.NewFeatureGateAccess(
		desiredVersion, missingVersion,
		cl.configInformers.Config().V1().ClusterVersions(),
		cl.configInformers.Config().V1().FeatureGates(),
		// feature gate detection reads the guest ClusterVersion and
		// FeatureGate: config-anchored
		recorders.config,
	)

	cl.configInformers.Start(ctx.Done())
	go featureGateAccessor.Run(ctx)

	select {
	case <-featureGateAccessor.InitialFeatureGatesObserved():
		featureGates, _ := featureGateAccessor.CurrentFeatureGates()
		klog.Infof("FeatureGates initialized: knownFeatureGates=%v", featureGates.KnownFeatures())
	case <-time.After(1 * time.Minute):
		klog.Errorf("timed out waiting for FeatureGate detection")
		return fmt.Errorf("timed out waiting for FeatureGate detection")
	}

	featureGates, err := featureGateAccessor.CurrentFeatureGates()
	if err != nil {
		return err
	}

	infrastructureConfig, err := cl.configClient.ConfigV1().Infrastructures().Get(ctx, api.ConfigResourceName, metav1.GetOptions{})
	if err != nil {
		return err
	}
	clusterVersionConfig, err := cl.configClient.ConfigV1().ClusterVersions().Get(ctx, api.VersionResourceName, metav1.GetOptions{})
	if err != nil {
		return err
	}
	ingressDisabled := util.IsExternalControlPlaneWithIngressDisabled(infrastructureConfig, clusterVersionConfig)
	if ingressDisabled {
		klog.Info("Ingress capability is disabled in external control plane topology, skipping route and health check controllers")
		// in dual mode the route controllers stay disabled regardless, so
		// there is nothing to restart for when ingress becomes enabled
		if !cl.dualMode {
			pollAndCallOnIngressEnabled(ctx, cl.configClient, time.Minute*5, func() {
				klog.Info("Ingress capability has been enabled, restarting to start route and health check controllers")
				syscall.Kill(syscall.Getpid(), syscall.SIGINT)
			})
		}
	}

	// The Console (operator CR) informer is wrapped once in placement mode:
	// every controller reading the CR through it observes the sanitization
	// (managementState Managed, spec.route/spec.ingress/operator overrides
	// clamped to operator-side values, and the custom-hostname certificate
	// clamps: a custom hostname without its covering guest certificate
	// stays retracted to the platform hostname). In cluster mode the
	// informer passes through unchanged. The main console operator is
	// deliberately given the RAW informer instead: it clamps the CR itself
	// in its sync so the clamp reasons are computed fresh from the raw CR
	// on every sync (the ConfigClamped condition clears when the guest
	// admin cleans the CR).
	rawConsoleInformer := cl.operatorConfigInformers.Operator().V1().Consoles()
	certState := operandCertState(cl)
	consoleInformer := placement.NewConsoleInformerWrapper(
		rawConsoleInformer,
		placementOpts,
		certState,
	)

	// TODO: rearrange these into informer,client pairs, NOT separated.
	consoleOperator := consoleoperator.NewConsoleOperator(
		ctx,
		// top level config
		cl.configClient.ConfigV1(),
		cl.configInformers,
		cl.dynamicClient,
		cl.dynamicInformers,
		// operator
		cl.operatorClient,
		cl.operatorConfigClient.OperatorV1(),
		rawConsoleInformer, // OperatorConfig (raw: the operator clamps it itself)
		// core resources
		cl.deployKubeClient.CoreV1(), // Secrets, ConfigMaps, Service
		// operand informers (name-scoped composites in dual mode)
		cl.operandSecrets,
		cl.operandConfigMaps,
		cl.operandServices,
		// config-side core resources
		cl.configKubeClient.CoreV1(),                         // public-console-config writes
		cl.kubeInformersConfigNamespaced.Core().V1().Nodes(), // Nodes
		// deployments
		cl.deployKubeClient.AppsV1(),
		cl.operandDeployments, // Deployments
		cl.kubeInformersMonitoringNamespaced.Apps().V1().Deployments(),
		// oauth
		oauthClientsSwitchedInformer,
		// routes
		cl.routesClient.RouteV1(),
		cl.operandRoutes, // Route
		// plugins
		cl.consoleInformers.Console().V1().ConsolePlugins(),
		// openshift
		cl.kubeInformersOperatorConfigNamespaced.Core().V1().ConfigMaps(), // openshift-console-operator configMaps
		cl.kubeInformersConfigNamespaced.Core().V1().ConfigMaps(),         // openshift-config configMaps
		cl.kubeInformersConfigNamespaced.Core().V1().Secrets(),            // openshift-config secrets
		// openshift managed
		cl.kubeInformersManagedNamespaced.Core().V1(), // Managed ConfigMaps
		// event handling
		versionGetter,
		recorders.deploy,
		recorders.config, // config-side events (guest Console CR clamps, public config)
		// placement mode
		placementOpts,
	)

	oauthClientController := oauthclients.NewOAuthClientsController(
		cl.operatorClient,
		cl.oauthClient,
		cl.configInformers.Config().V1().Authentications(),
		consoleInformer, // OperatorConfig (sanitized in placement mode)
		cl.operandRoutes,
		cl.configInformers.Config().V1().Ingresses(),
		cl.configInformers.Config().V1().Infrastructures(),
		cl.configInformers.Config().V1().ClusterVersions(),
		cl.operandSecrets,
		oauthClientsSwitchedInformer,
		// placement mode
		placementOpts,
		// the OAuthClient is a guest object: config-anchored
		recorders.config,
	)

	oauthClientSecretController := oauthclientsecret.NewOAuthClientSecretController(
		cl.operatorClient,
		cl.deployKubeClient.CoreV1(),
		cl.configInformers.Config().V1().Authentications(),
		consoleInformer, // OperatorConfig (sanitized in placement mode)
		cl.kubeInformersConfigNamespaced.Core().V1().Secrets(),
		cl.operandSecrets,
		// the applied object is the operand secret: deployment-anchored
		recorders.deploy,
	)

	externalOIDCEnabled := featureGates.Enabled("ExternalOIDC")
	// The oidcsetup controller copies the OIDC provider CA from a config
	// namespace into the operand namespace through
	// resourceapply.SyncPartialConfigMap, which does a live Get on the source
	// namespace. In dual mode a namespace-routing getter keeps the source
	// read on the config API and the target apply on the deployment API; in
	// single mode the shared client is passed through unchanged.
	oidcConfigMapClient := corev1client.ConfigMapsGetter(cl.deployKubeClient.CoreV1())
	if cl.dualMode {
		oidcConfigMapClient = routingConfigMapsGetter{
			config: cl.configKubeClient.CoreV1(),
			deploy: cl.deployKubeClient.CoreV1(),
		}
	}
	oidcSetupController := oidcsetup.NewOIDCSetupController(
		cl.operatorClient,
		oidcConfigMapClient,
		cl.configInformers.Config().V1().Authentications(),
		cl.configClient.ConfigV1().Authentications(),
		consoleInformer, // OperatorConfig (sanitized in placement mode)
		cl.kubeInformersConfigNamespaced.Core().V1().ConfigMaps(),
		cl.operandSecrets,
		cl.operandConfigMaps,
		cl.operandDeployments,
		externalOIDCEnabled,
		// placement mode: the provider CA copy lands under its fixed
		// operand name (console-oidc-provider-ca)
		placementOpts,
		// the applied object is the operand CA ConfigMap: deployment-anchored
		recorders.deploy,
	)

	cliOIDCClientStatusController := clioidcclientstatus.NewCLIOIDCClientStatusController(
		cl.operatorClient,
		cl.configInformers.Config().V1().Authentications(),
		cl.configClient.ConfigV1().Authentications(),
		consoleInformer, // OperatorConfig (sanitized in placement mode)
		externalOIDCEnabled,
		// writes the guest Authentication status: config-anchored
		recorders.config,
	)

	// In placement mode no operand ServiceAccounts are created: the
	// operator-created SAs carry no imagePullSecrets in the HCP namespace
	// (401 ErrImagePull), while the namespace default SA inherits the CPO
	// pull secret. The pods run on default with
	// automountServiceAccountToken: false (set by the deployment builder).
	var consoleServiceAccountController, downloadsServiceAccountController factory.Controller
	if !placement.Enabled(placementOpts) {
		consoleServiceAccountController = serviceaccounts.NewServiceAccountSyncController(
			// clients
			cl.operatorClient,
			cl.configInformers,
			// operator
			cl.operatorConfigInformers.Operator().V1().Consoles(),

			cl.deployKubeClient.CoreV1(), // ServiceAccount
			cl.operandServiceAccounts,    // ServiceAccount

			recorders.deploy,
			api.OpenShiftConsoleServiceAccountName,
			api.OpenShiftConsoleName, // controller name
		)

		downloadsServiceAccountController = serviceaccounts.NewServiceAccountSyncController(
			// clients
			cl.operatorClient,
			cl.configInformers,
			// operator
			cl.operatorConfigInformers.Operator().V1().Consoles(),

			cl.deployKubeClient.CoreV1(), // ServiceAccount
			cl.operandServiceAccounts,    // ServiceAccount

			recorders.deploy,

			api.OpenShiftConsoleDownloadsServiceAccountName,
			api.DownloadsResourceName,
		)
	}

	downloadsDeploymentController := downloadsdeployment.NewDownloadsDeploymentSyncController(
		// clients
		cl.operatorClient,
		cl.configInformers,
		// operator
		consoleInformer, // OperatorConfig (sanitized in placement mode)

		cl.deployKubeClient.AppsV1(), // Deployments
		cl.operandDeployments,        // Deployments
		// placement mode: scheduling template ConfigMap
		placementOpts,
		cl.operandConfigMaps,
		// placement mode: the carried guest custom-certificate secret
		// (operand namespace; watched by name)
		cl.operandSecrets,

		// the applied object is the operand Deployment: deployment-anchored
		recorders.deploy,
	)

	cliDownloadsController := clidownloads.NewCLIDownloadsSyncController(
		// top level config
		cl.configClient.ConfigV1(),
		// clients
		cl.operatorClient,
		cl.consoleClient.ConsoleV1().ConsoleCLIDownloads(),
		// informers
		consoleInformer,    // OperatorConfig (sanitized in placement mode)
		cl.configInformers, // Config
		cl.consoleInformers.Console().V1().ConsoleCLIDownloads(), // ConsoleCliDownloads
		cl.operandRoutes, // Routes
		// placement mode
		placementOpts,
		// events: the applied objects are guest ConsoleCLIDownload CRs —
		// config-anchored
		recorders.config,
	)

	consoleServiceController := service.NewServiceSyncController(
		api.OpenShiftConsoleServiceName,
		// top level config
		cl.configClient.ConfigV1(),
		cl.configInformers,
		// clients
		cl.operatorClient,
		cl.deployKubeClient.CoreV1(), // only needs to interact with the service resource
		// informers
		consoleInformer,    // OperatorConfig (sanitized in placement mode)
		cl.operandServices, // Services
		// placement mode
		placementOpts,
		// events
		recorders.deploy,
	)

	downloadsServiceController := service.NewServiceSyncController(
		api.DownloadsResourceName,
		// top level config
		cl.configClient.ConfigV1(),
		cl.configInformers,
		cl.operatorClient,
		// clients
		cl.deployKubeClient.CoreV1(), // only needs to interact with the service resource
		// informers
		consoleInformer,    // OperatorConfig (sanitized in placement mode)
		cl.operandServices, // Services
		// placement mode
		placementOpts,
		// events
		recorders.deploy,
	)

	var consoleRouteController, downloadsRouteController interface {
		Run(ctx context.Context, workers int)
	}
	var consoleRouteHealthCheckController interface {
		Run(ctx context.Context, workers int)
	}
	// dual-API mode: the deployer of the deployment cluster owns Routes, and
	// route hostnames and certificates derive from config-side Ingress and
	// IngressController objects, which would produce wrong routes and a
	// failing health check on the deployment cluster
	skipRouteControllers := ingressDisabled || cl.dualMode
	if cl.dualMode {
		klog.Info("dual-API mode: route and health-check controllers are disabled, the deployment cluster's operator owns Routes")
	}
	// ...except in placement mode: upstream's two-route model applies —
	// the DEFAULT console/downloads Routes are platform-owned (CPO), and
	// the operator manages ONLY the custom Routes (console-custom /
	// downloads-custom, created while a custom hostname is active; see
	// PlacementRouteController).
	var placementRouteController factory.Controller
	if placement.Enabled(placementOpts) {
		placementRouteController = route.NewPlacementRouteController(
			// clients
			cl.operatorClient,
			// JSON route client: the deployment cluster may serve Routes as a
			// CRD, which cannot decode protobuf request bodies
			cl.routesJSONClient.RouteV1(),
			// informers
			consoleInformer, // OperatorConfig (sanitized in placement mode)
			cl.operandRoutes,
			// the scheduling template: the CPO-rendered customRoutes
			// contract the custom Routes are built from
			cl.operandConfigMaps,
			// the operand deployments and ReplicaSets: the creation-timing
			// gate reads the rollout state
			cl.operandDeployments,
			cl.operandReplicaSets,
			cl.operandSecrets,
			// placement mode
			placementOpts,
			// events: the controller emits no events of its own — its
			// failures surface as conditions on the operator config
			recorders.deploy,
		)
	}
	if !skipRouteControllers {
		consoleRouteController = route.NewRouteSyncController(
			api.OpenShiftConsoleRouteName,
			// enable health check for console route
			true,
			// top level config
			cl.configInformers,
			// clients
			cl.operatorClient,
			cl.routesClient.RouteV1(),
			// route
			cl.operatorConfigInformers.Operator().V1().Consoles(),
			cl.operatorConfigInformers.Operator().V1().IngressControllers(),
			cl.kubeInformersConfigNamespaced.Core().V1().Secrets(), // `openshift-config` namespace informers
			cl.operandRoutes,
			// events
			recorders.deploy,
		)

		downloadsRouteController = route.NewRouteSyncController(
			api.OpenShiftConsoleDownloadsRouteName,
			// disable health check for console route
			false,
			// top level config
			cl.configInformers,
			// clients
			cl.operatorClient,
			cl.routesClient.RouteV1(),
			// route
			cl.operatorConfigInformers.Operator().V1().Consoles(),
			cl.operatorConfigInformers.Operator().V1().IngressControllers(),
			cl.kubeInformersConfigNamespaced.Core().V1().Secrets(), // `openshift-config` namespace informers
			cl.operandRoutes,
			// events
			recorders.deploy,
		)

		consoleRouteHealthCheckController = healthcheck.NewHealthCheckController(
			// top level config
			cl.configClient.ConfigV1(),
			// clients
			cl.operatorClient,
			// route
			cl.operatorConfigInformers.Operator().V1().Consoles(),
			cl.configInformers, // Config
			// `openshift-console` namespace informers: this controller only
			// runs in single mode, where the operand namespace factory is the
			// standard namespace-wide one
			cl.kubeInformersNamespaced.Core().V1(),
			cl.operandRoutes,
			// events
			recorders.deploy,
		)
	}

	upgradeNotificationController := upgradenotification.NewUpgradeNotificationController(
		// top level config
		cl.configInformers,
		// clients
		cl.operatorClient,
		consoleInformer, // OperatorConfig (sanitized in placement mode)
		cl.consoleClient.ConsoleV1().ConsoleNotifications(),
		//events: the ConsoleNotification CRs are guest objects —
		// config-anchored
		recorders.config,
	)

	versionRecorder := status.NewVersionGetter()
	versionRecorder.SetVersion("operator", os.Getenv("OPERATOR_IMAGE_VERSION"))

	// In dual mode the ClusterOperator status lives on the config cluster,
	// where the operand namespace (a deployment-API namespace) does not
	// exist: the related namespace reference stays the identity namespace
	// (openshift-console), not the operand namespace. In single mode the
	// parameterized operand namespace is on the same cluster and is the
	// correct reference.
	relatedNamespace := api.OperandNamespace()
	if cl.dualMode {
		relatedNamespace = api.ConfigClusterConsoleNamespace
	}
	clusterOperatorStatus := status.NewClusterOperatorStatusController(
		api.ClusterOperatorName,
		[]configv1.ObjectReference{
			{Group: operatorv1.GroupName, Resource: consoleResource, Name: api.ConfigResourceName},
			{Group: configv1.GroupName, Resource: consoleResource, Name: api.ConfigResourceName},
			{Group: configv1.GroupName, Resource: infrastructureResource, Name: api.ConfigResourceName},
			{Group: configv1.GroupName, Resource: proxyResource, Name: api.ConfigResourceName},
			{Group: configv1.GroupName, Resource: oauthResource, Name: api.ConfigResourceName},
			{Group: corev1.GroupName, Resource: namespaceResource, Name: api.OpenShiftConsoleOperatorNamespace},
			{Group: corev1.GroupName, Resource: namespaceResource, Name: relatedNamespace},
			{Group: corev1.GroupName, Resource: configMapResource, Name: api.OpenShiftConsolePublicConfigMapName, Namespace: api.OpenShiftConfigManagedNamespace},
			{Group: rbacv1.GroupName, Resource: clusterRoleResource, Name: api.OpenShiftConsoleOperator},
			{Group: rbacv1.GroupName, Resource: clusterRoleResource, Name: api.OpenShiftConsoleName},
			{Group: rbacv1.GroupName, Resource: clusterRoleResource, Name: api.HelmChartreposViewerRoleName},
			{Group: rbacv1.GroupName, Resource: clusterRoleResource, Name: api.ProjectHelmChartrepositoryEditorRoleName},
			{Group: rbacv1.GroupName, Resource: clusterRoleResource, Name: api.ConsoleExtensionsReaderRoleName},
		},
		// clusteroperator client
		cl.configClient.ConfigV1(),
		// cluster operator informer
		cl.configInformers.Config().V1().ClusterOperators(),
		// operator client
		cl.operatorClient,
		versionRecorder,
		// the ClusterOperator lives on the guest: config-anchored, so the
		// guest admin sees the status-change events next to the object
		recorders.config,
		clock.RealClock{},
	)

	// Show all ConsolePlugin instances as related objects
	// Show all namespaces that are used by ConsolePlugin Backend Service as related objects
	// Show all namespaces that are used by Proxy Service configs as related objects
	// Deduplicate related objects
	clusterOperatorStatus.WithRelatedObjectsFunc(func() (bool, []configv1.ObjectReference) {
		relatedObjects := []configv1.ObjectReference{}
		consolePlugins, err := cl.consoleClient.ConsoleV1().ConsolePlugins().List(ctx, metav1.ListOptions{})
		if err != nil {
			return false, nil
		}
		for _, plugin := range consolePlugins.Items {
			relatedObjects = append(relatedObjects, configv1.ObjectReference{
				Group:    "console.openshift.io",
				Resource: consolePluginResource,
				Name:     plugin.GetName(),
			})
			if plugin.Spec.Backend.Service != nil {
				ns := plugin.Spec.Backend.Service.Namespace
				relatedObjects = append(relatedObjects, configv1.ObjectReference{
					Group:    corev1.GroupName,
					Resource: namespaceResource,
					Name:     ns,
				})
			}
			for _, proxy := range plugin.Spec.Proxy {
				if proxy.Endpoint.Service != nil && proxy.Endpoint.Service.Namespace != "" {
					relatedObjects = append(relatedObjects, configv1.ObjectReference{
						Group:    corev1.GroupName,
						Resource: namespaceResource,
						Name:     proxy.Endpoint.Service.Namespace,
					})
				}
			}
		}

		authn, err := cl.configInformers.Config().V1().Authentications().Lister().Get("cluster")
		if err != nil {
			return false, nil
		}
		switch authn.Spec.Type {
		case "", configv1.AuthenticationTypeIntegratedOAuth:
			relatedObjects = append(relatedObjects, configv1.ObjectReference{
				Group:    oauth.GroupName,
				Resource: oauthClientResource,
				Name:     api.OAuthClientName})
		}

		return true, deduplicateObjectReferences(relatedObjects)
	})

	// NOTE: be sure to uncomment the .Run() below if using this
	staleConditions := []string{
		// If a condition is removed, we need to add it here for at least
		// one release to ensure the operator does not permanently wedge.
		// Please do something like the following:
		//
		// example: in 4.x.x we removed FooDegraded condition and can remove
		// this in 4.x+1:
		// "FooDegraded",
		//
		// in 4.8 we removed DonwloadsDeploymentSyncDegraded and can remove this in 4.9
		// "DonwloadsDeploymentSyncDegraded",
		// in 4.9 we replaced DefaultIngressCertValidation with OAuthServingCertValidation and can remove this in 4.10
		// "DefaultIngressCertValidation",
		// in 4.13 we are removing CustomRouteSync and DefaultRouteSync
		// we are need to backport the removal of these conditions all the way down to 4.10
		// since we only remove them in https://github.com/openshift/console-operator/pull/662
		// and its causing upgrade issues to the customers
		// in 4.20 we removed ODOConsoleCLIDownloads and can remove ODODownloadsSyncDegraded in 4.21
		"CustomRouteSyncDegraded",
		"CustomRouteSyncProgressing",
		"DefaultRouteSyncDegraded",
		"DefaultRouteSyncProgressing",
		"ODODownloadsSyncDegraded",
	}
	if cl.dualMode {
		// the health-check controller does not run in dual mode; without
		// this, a RouteHealth condition stored before the switch would keep
		// ClusterOperator/console Degraded forever
		staleConditions = append(staleConditions,
			"RouteHealthDegraded",
			"RouteHealthProgressing",
			"RouteHealthAvailable",
		)
	}
	staleConditionsController := staleconditions.NewRemoveStaleConditionsController(
		"RemoveStaleConditionsController",
		staleConditions,
		cl.operatorClient,
		// conditions on the guest Console CR: config-anchored
		recorders.config,
	)

	// The migration cleanup controller deletes resources in the operator's
	// own namespace on the cluster the pod runs in. That cluster is not
	// necessarily reachable through the deployment kubeconfig, and the
	// dual-mode deployment Role does not cover the operator namespace, so it
	// keeps using the pod's own in-cluster config.
	migrationKubeClient, err := kubernetes.NewForConfig(controllerContext.ProtoKubeConfig)
	if err != nil {
		return err
	}

	migrationCleanupController := migration.NewMigrationCleanupController(
		migrationKubeClient,
		// cleans up in the operator's own namespace on the cluster the pod
		// runs on: deployment-anchored
		recorders.deploy,
	)

	consolePDBController := pdb.NewPodDisruptionBudgetController(
		api.OpenShiftConsoleName,
		// clients
		cl.operatorClient,
		consoleInformer, // OperatorConfig (sanitized in placement mode)
		cl.policyClient,
		// informers
		cl.operandPDBs,
		//events: operand PDBs — deployment-anchored
		recorders.deploy,
	)

	downloadsPDBController := pdb.NewPodDisruptionBudgetController(
		api.DownloadsResourceName,
		// clients
		cl.operatorClient,
		consoleInformer, // OperatorConfig (sanitized in placement mode)
		cl.policyClient,
		// informers
		cl.operandPDBs,
		//events: operand PDBs — deployment-anchored
		recorders.deploy,
	)

	// Create the StorageVersionMigration controller
	storageversionmigrationController := storageversionmigration.NewStorageVersionMigrationController(
		cl.operatorClient,
		cl.dynamicClient,
		cl.dynamicInformers,
		// migrates config-side resources: config-anchored
		recorders.config,
	)

	// The status-writing controllers below read the guest Console CR
	// through the clamped operator client built above (see the comment
	// there).
	configUpgradeableController := unsupportedconfigoverridescontroller.NewUnsupportedConfigOverridesController("UnsupportedConfigOverridesController", clampedOperatorClient, recorders.config)
	logLevelController := loglevel.NewClusterOperatorLoggingController(clampedOperatorClient, recorders.config)
	managementStateController := managementstatecontroller.NewOperatorManagementStateController(api.ClusterOperatorName, clampedOperatorClient, recorders.config)

	// Config observer watches APIServer and writes TLS config to Console CR's observedConfig.
	// tlsGroups is gated on the TLSGroupPreferences feature gate; FIPS mode is resolved once
	// here since it is an immutable property of the node's kernel.
	configObserver := configobservercontroller.NewConfigObserver(
		cl.operatorClient,
		cl.configInformers,
		resourceSyncer,
		// observes guest config into the Console CR: config-anchored
		recorders.config,
		featureGates.Enabled(tlsGroupPreferencesFeatureGate),
		consoleapiserver.IsFIPSEnabled(),
	)

	for _, informer := range []interface {
		Start(stopCh <-chan struct{})
	}{
		cl.apiextensionsInformers,
		cl.configInformers,
		// every deployment-side operand informer (the namespace-wide
		// factories in single mode, the name-scoped composites in dual
		// mode, including the routes)
		informerStartFunc(cl.startOperandInformers),
		cl.kubeInformersConfigNamespaced,
		cl.kubeInformersManagedNamespaced,
		cl.kubeInformersMonitoringNamespaced,
		cl.kubeInformersOperatorConfigNamespaced,
		resourceSyncerInformers,
		cl.operatorConfigInformers,
		cl.consoleInformers,
		cl.dynamicInformers,
		oauthClientsSwitchedInformer,
	} {
		informer.Start(ctx.Done())
	}

	controllers := []interface {
		Run(ctx context.Context, workers int)
	}{
		migrationCleanupController,
		resourceSyncer,
		clusterOperatorStatus,
		logLevelController,
		managementStateController,
		configUpgradeableController,
		configObserver,
		consoleServiceController,
		downloadsServiceController,
		consoleOperator,
		cliDownloadsController,
		downloadsDeploymentController,
		consolePDBController,
		downloadsPDBController,
		oauthClientController,
		oauthClientSecretController,
		oidcSetupController,
		cliOIDCClientStatusController,
		upgradeNotificationController,
		staleConditionsController,
		storageversionmigrationController,
	}
	if consoleServiceAccountController != nil {
		controllers = append(controllers, consoleServiceAccountController, downloadsServiceAccountController)
	}
	if !skipRouteControllers {
		controllers = append(controllers,
			consoleRouteController,
			downloadsRouteController,
			consoleRouteHealthCheckController,
		)
	}
	if placementRouteController != nil {
		controllers = append(controllers, placementRouteController)
	}
	for _, controller := range controllers {
		go controller.Run(ctx, 1)
	}

	<-ctx.Done()
	return fmt.Errorf("stopped")
}

// startResourceSyncing should start syncing process of all secrets and configmaps that need to be synced.
func startStaticResourceSyncing(resourceSyncer *resourcesynccontroller.ResourceSyncController) error {
	// sync: 'oauth-serving-cert' configmap
	// from: 'openshift-config-managed' namespace
	// to:   'openshift-console' namespace
	err := resourceSyncer.SyncConfigMap(
		resourcesynccontroller.ResourceLocation{Name: api.OAuthServingCertConfigMapName, Namespace: api.OperandNamespace()},
		resourcesynccontroller.ResourceLocation{Name: api.OAuthServingCertConfigMapName, Namespace: api.OpenShiftConfigManagedNamespace},
	)
	if err != nil {
		return err
	}

	// sync: 'default-ingress-cert' configmap
	// from: 'openshift-config-managed' namespace
	// to:   'openshift-console' namespace
	return resourceSyncer.SyncConfigMap(
		resourcesynccontroller.ResourceLocation{Name: api.DefaultIngressCertConfigMapName, Namespace: api.OperandNamespace()},
		resourcesynccontroller.ResourceLocation{Name: api.DefaultIngressCertConfigMapName, Namespace: api.OpenShiftConfigManagedNamespace},
	)
}

func getResourceSyncer(recorder events.Recorder, configKubeClient, deployKubeClient kubernetes.Interface, dualMode bool, operatorClient v1helpers.OperatorClient, operandSyncerFactory informers.SharedInformerFactory) (v1helpers.KubeInformersForNamespaces, *resourcesynccontroller.ResourceSyncController) {
	if !dualMode {
		// single mode: unchanged construction; configKubeClient and
		// deployKubeClient alias one instance here
		resourceSyncerInformers := v1helpers.NewKubeInformersForNamespaces(
			deployKubeClient,
			api.OpenShiftConfigNamespace,
			api.OperandNamespace(),
			api.OpenShiftConfigManagedNamespace,
		)
		resourceSyncer := resourcesynccontroller.NewResourceSyncController(
			"console",
			operatorClient,
			resourceSyncerInformers,
			v1helpers.CachedSecretGetter(deployKubeClient.CoreV1(), resourceSyncerInformers),
			v1helpers.CachedConfigMapGetter(deployKubeClient.CoreV1(), resourceSyncerInformers),
			recorder,
		)
		return resourceSyncerInformers, resourceSyncer
	}

	// dual mode: the sync rules copy resources from config namespaces into
	// the operand namespace, so the informer map reads each namespace from
	// the API that owns it while the deployment client carries the writes.
	// The operand entry is the name-scoped shim (see namescoped.go): the
	// resource syncer registers ConfigMap and Secret informers for every
	// namespace in this map unconditionally, and a plain factory here would
	// list every Secret in the operand (HCP) namespace — the shim serves
	// the name-scoped Secret composite and the (namespace-wide, documented)
	// ConfigMap informer instead, sharing the operator's informers.
	resourceSyncerInformers := mixedKubeInformersForNamespaces{
		api.OpenShiftConfigNamespace: informers.NewSharedInformerFactoryWithOptions(
			configKubeClient,
			resync,
			informers.WithNamespace(api.OpenShiftConfigNamespace),
		),
		api.OpenShiftConfigManagedNamespace: informers.NewSharedInformerFactoryWithOptions(
			configKubeClient,
			resync,
			informers.WithNamespace(api.OpenShiftConfigManagedNamespace),
		),
		// NOTE: both custom-certificate carry sources (the console one named
		// by spec.route.secret and the fixed-name downloads one) live in
		// openshift-config, the standard OpenShift config namespace — the
		// entry above already serves the resource syncer's informers for it.
		api.OperandNamespace(): operandSyncerFactory,
	}
	resourceSyncer := resourcesynccontroller.NewResourceSyncController(
		"console",
		operatorClient,
		resourceSyncerInformers,
		v1helpers.CachedSecretGetter(deployKubeClient.CoreV1(), resourceSyncerInformers),
		v1helpers.CachedConfigMapGetter(deployKubeClient.CoreV1(), resourceSyncerInformers),
		recorder,
	)
	return resourceSyncerInformers, resourceSyncer
}

func pollAndCallOnIngressEnabled(ctx context.Context, configClient configclient.Interface, interval time.Duration, onIngressEnabled func()) {
	go func() {
		err := wait.PollUntilContextCancel(ctx, interval, false, func(ctx context.Context) (done bool, err error) {
			infrastructureConfig, err := configClient.ConfigV1().Infrastructures().Get(ctx, api.ConfigResourceName, metav1.GetOptions{})
			if err != nil {
				klog.Errorf("failed to check infrastructure config for ingress capability, retrying: %v", err)
				return false, nil
			}
			clusterVersionConfig, err := configClient.ConfigV1().ClusterVersions().Get(ctx, api.VersionResourceName, metav1.GetOptions{})
			if err != nil {
				klog.Errorf("failed to check cluster version for ingress capability, retrying: %v", err)
				return false, nil
			}
			ingressEnabled := !util.IsExternalControlPlaneWithIngressDisabled(infrastructureConfig, clusterVersionConfig)
			return ingressEnabled, nil
		})

		if err != nil {
			return
		}

		onIngressEnabled()
	}()
}

func extractStaticPodOperatorSpec(obj *unstructured.Unstructured, fieldManager string) (*applyoperatorv1.OperatorSpecApplyConfiguration, error) {
	castObj := &operatorv1.Console{}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, castObj); err != nil {
		return nil, fmt.Errorf("unable to convert to Console: %w", err)
	}

	ret, err := applyoperatorv1.ExtractConsole(castObj, fieldManager)
	if err != nil {
		return nil, fmt.Errorf("unable to extract fields for %q: %w", fieldManager, err)
	}
	if ret.Spec == nil {
		return nil, nil
	}
	return &ret.Spec.OperatorSpecApplyConfiguration, nil
}

func extractStaticPodOperatorStatus(obj *unstructured.Unstructured, fieldManager string) (*applyoperatorv1.OperatorStatusApplyConfiguration, error) {
	castObj := &operatorv1.Console{}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, castObj); err != nil {
		return nil, fmt.Errorf("unable to convert to Console: %w", err)
	}
	ret, err := applyoperatorv1.ExtractConsoleStatus(castObj, fieldManager)
	if err != nil {
		return nil, fmt.Errorf("unable to extract fields for %q: %w", fieldManager, err)
	}

	if ret.Status == nil {
		return nil, nil
	}
	return &ret.Status.OperatorStatusApplyConfiguration, nil
}

func deduplicateObjectReferences(objs []configv1.ObjectReference) []configv1.ObjectReference {
	result := make([]configv1.ObjectReference, 0, len(objs))
	for _, obj := range objs {
		duplicate := false
		for _, existing := range result {
			if len(deep.Equal(obj, existing)) == 0 {
				duplicate = true
				break
			}
		}
		if !duplicate {
			result = append(result, obj)
		}
	}
	return result
}

// operandCertState builds the custom-certificate state provider the
// Console informer wrapper evaluates on every read: the two carried guest
// certificates, read fail-soft from the operand-namespace secret lister
// (the scoped dual-mode informer watches every fixed name involved), plus
// the platform domain (the Infrastructure apiServerURL — see
// placement.PlatformDomain) the domain rule evaluates; a missing
// Infrastructure CR skips that rule. The platform certificates are not
// read: they mount by name and nothing evaluates their material.
func operandCertState(cl *operatorClients) placement.CertStateProvider {
	infrastructureLister := cl.configInformers.Config().V1().Infrastructures().Lister()
	return func() placement.CustomCertState {
		lister := cl.operandSecrets.Lister().Secrets(api.OperandNamespace())
		state := placement.ReadCustomCertState(placement.FailSoftSecretGetter(lister))
		if infra, err := infrastructureLister.Get(api.ConfigResourceName); err == nil {
			state.PlatformDomain = placement.PlatformDomain(infrastructuresub.GetAPIServerURL(infra))
		}
		return state
	}
}
