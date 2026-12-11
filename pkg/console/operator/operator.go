package operator

import (
	// standard lib
	"context"
	"fmt"
	"syscall"
	"time"

	// kube
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/dynamicinformer"
	corev1informers "k8s.io/client-go/informers/core/v1"
	appsclientv1 "k8s.io/client-go/kubernetes/typed/apps/v1"
	coreclientv1 "k8s.io/client-go/kubernetes/typed/core/v1"
	appsv1listers "k8s.io/client-go/listers/apps/v1"
	corev1listers "k8s.io/client-go/listers/core/v1"
	"k8s.io/klog/v2"

	// openshift
	configv1 "github.com/openshift/api/config/v1"
	operatorsv1 "github.com/openshift/api/operator/v1"
	configclientv1 "github.com/openshift/client-go/config/clientset/versioned/typed/config/v1"
	configinformer "github.com/openshift/client-go/config/informers/externalversions"
	configlistersv1 "github.com/openshift/client-go/config/listers/config/v1"
	consoleinformersv1 "github.com/openshift/client-go/console/informers/externalversions/console/v1"
	listerv1 "github.com/openshift/client-go/console/listers/console/v1"
	oauthlistersv1 "github.com/openshift/client-go/oauth/listers/oauth/v1"
	operatorclientv1 "github.com/openshift/client-go/operator/clientset/versioned/typed/operator/v1"
	operatorinformerv1 "github.com/openshift/client-go/operator/informers/externalversions/operator/v1"
	operatorlistersv1 "github.com/openshift/client-go/operator/listers/operator/v1"
	routeclientv1 "github.com/openshift/client-go/route/clientset/versioned/typed/route/v1"
	routesinformersv1 "github.com/openshift/client-go/route/informers/externalversions/route/v1"
	routev1listers "github.com/openshift/client-go/route/listers/route/v1"
	"github.com/openshift/console-operator/pkg/api"
	"github.com/openshift/console-operator/pkg/console/controllers/util"
	"github.com/openshift/console-operator/pkg/console/placement"
	consolestatus "github.com/openshift/console-operator/pkg/console/status"
	"github.com/openshift/library-go/pkg/controller/factory"
	"github.com/openshift/library-go/pkg/operator/events"
	"github.com/openshift/library-go/pkg/operator/resource/resourceapply"
	"github.com/openshift/library-go/pkg/operator/status"
	"github.com/openshift/library-go/pkg/operator/v1helpers"
	appsinformersv1 "k8s.io/client-go/informers/apps/v1"

	// operator

	"github.com/openshift/console-operator/pkg/console/subresource/configmap"
	"github.com/openshift/console-operator/pkg/console/subresource/deployment"
	infrastructuresub "github.com/openshift/console-operator/pkg/console/subresource/infrastructure"
	"github.com/openshift/console-operator/pkg/console/subresource/secret"
	telemetry "github.com/openshift/console-operator/pkg/console/telemetry"
)

type consoleOperator struct {
	// configs
	operatorClient       v1helpers.OperatorClient
	consoleConfigClient  configclientv1.ConsoleInterface
	consoleConfigLister  configlistersv1.ConsoleLister
	infrastructureLister configlistersv1.InfrastructureLister
	ingressConfigLister  configlistersv1.IngressLister
	proxyConfigLister    configlistersv1.ProxyLister
	oauthConfigLister    configlistersv1.OAuthLister
	authnConfigLister    configlistersv1.AuthenticationLister
	clusterVersionLister configlistersv1.ClusterVersionLister
	featureGateLister    configlistersv1.FeatureGateLister
	dynamicClient        dynamic.Interface
	// core kube
	secretsClient             coreclientv1.SecretsGetter
	secretsLister             corev1listers.SecretLister
	configNSSecretLister      corev1listers.SecretLister
	configMapClient           coreclientv1.ConfigMapsGetter
	configSideConfigMapClient coreclientv1.ConfigMapsGetter
	targetNSConfigMapLister   corev1listers.ConfigMapLister // for openshift-console namespace
	managedNSConfigMapLister  corev1listers.ConfigMapLister // for openshift-config-managed namespace
	nodeLister                corev1listers.NodeLister
	deploymentClient          appsclientv1.DeploymentsGetter
	// openshift
	operatorNSConfigMapLister corev1listers.ConfigMapLister //for openshift-console-operator namespace
	configNSConfigMapLister   corev1listers.ConfigMapLister //for openshift-config namespace
	oauthClientLister         oauthlistersv1.OAuthClientLister
	consoleOperatorLister     operatorlistersv1.ConsoleLister
	routeClient               routeclientv1.RoutesGetter
	routeLister               routev1listers.RouteLister
	versionGetter             status.VersionGetter
	// lister
	consolePluginLister listerv1.ConsolePluginLister

	trackables trackables

	monitoringDeploymentLister appsv1listers.DeploymentLister

	lastDeploymentAvailableTime     time.Time
	lastAppliedDeploymentGeneration int64

	// placement mode (nil or Mode==cluster keeps the default behavior)
	placement *placement.Options
	// configRecorder carries events about config-side objects (see the
	// constructor)
	configRecorder events.Recorder
	// lastClampReasons suppresses repeat ConfigClamped events; the resync
	// runs every minute
	lastClampReasons []string
}

type trackables struct {
	// used to keep track of OLM capability
	isOLMDisabled bool
	// track organization ID and mail
	organizationID string
	accountMail    string
	// customLogoConfigMaps tracks the operand-namespace names of the
	// custom-logo copies from the previous sync (the guest source names in
	// cluster mode, the fixed slot names in placement mode) so a cleared
	// reference removes its copy
	customLogoConfigMaps []string
}

func NewConsoleOperator(
	ctx context.Context,
	// top level config
	configClient configclientv1.ConfigV1Interface,
	configInformer configinformer.SharedInformerFactory,
	dynamicClient dynamic.Interface,
	dynamicInformers dynamicinformer.DynamicSharedInformerFactory,
	// operator
	operatorClient v1helpers.OperatorClient,
	operatorConfigClient operatorclientv1.OperatorV1Interface,
	operatorConfigInformer operatorinformerv1.ConsoleInformer,
	// core resources
	corev1Client coreclientv1.CoreV1Interface,
	// operand informers (name-scoped composites in dual mode)
	operandSecretsInformer corev1informers.SecretInformer,
	operandConfigMapsInformer corev1informers.ConfigMapInformer,
	operandServicesInformer corev1informers.ServiceInformer,
	// config-side core resources: public-console-config writes and Nodes,
	// which describe the config cluster's fleet
	configSideCoreClient coreclientv1.CoreV1Interface,
	configSideNodeInformer corev1informers.NodeInformer,
	// deployments
	deploymentClient appsclientv1.DeploymentsGetter,
	deploymentInformer appsinformersv1.DeploymentInformer,
	monitoringDeploymentInformer appsinformersv1.DeploymentInformer,
	// oauth API
	oauthClientSwitchedInformer *util.InformerWithSwitch,
	// routes
	routeClient routeclientv1.RoutesGetter,
	routeInformer routesinformersv1.RouteInformer,
	// plugins
	consolePluginInformer consoleinformersv1.ConsolePluginInformer,
	// openshift config
	operatorNSConfigMapInformer corev1informers.ConfigMapInformer,
	configNSConfigMapInformer corev1informers.ConfigMapInformer,
	configSecretsInformer corev1informers.SecretInformer,
	// openshift config managed
	managedCoreV1 corev1informers.Interface,
	// event handling
	versionGetter status.VersionGetter,
	// recorder records events about deployment-side objects (operands,
	// secrets, config maps) with the deployment identity
	recorder events.Recorder,
	// configRecorder records events about config-side objects (the guest
	// Console CR clamps, the public console-config) with the config
	// identity; the same instance in single mode
	configRecorder events.Recorder,
	// placement mode (nil leaves the default behavior unchanged)
	placementOpts *placement.Options,
) factory.Controller {

	secretsInformer := operandSecretsInformer
	targetNSConfigMapInformer := operandConfigMapsInformer
	managedNSConfigMapInformer := managedCoreV1.ConfigMaps()
	serviceInformer := operandServicesInformer
	nodeInformer := configSideNodeInformer
	configV1Informers := configInformer.Config().V1()
	configNameFilter := util.IncludeNamesFilter(api.ConfigResourceName)

	targetNameFilter := util.IncludeNamesFilter(api.OpenShiftConsoleName)

	c := &consoleOperator{
		// configs
		operatorClient:        operatorClient,
		consoleOperatorLister: operatorConfigInformer.Lister(),
		consoleConfigClient:   configClient.Consoles(),
		consoleConfigLister:   configInformer.Config().V1().Consoles().Lister(),
		infrastructureLister:  configInformer.Config().V1().Infrastructures().Lister(),
		ingressConfigLister:   configInformer.Config().V1().Ingresses().Lister(),
		proxyConfigLister:     configInformer.Config().V1().Proxies().Lister(),
		oauthConfigLister:     configInformer.Config().V1().OAuths().Lister(),
		clusterVersionLister:  configInformer.Config().V1().ClusterVersions().Lister(),
		featureGateLister:     configInformer.Config().V1().FeatureGates().Lister(),
		authnConfigLister:     configV1Informers.Authentications().Lister(),
		// console resources
		// core kube
		secretsClient:        corev1Client,
		secretsLister:        secretsInformer.Lister(),
		configNSSecretLister: configSecretsInformer.Lister(),

		configMapClient:           corev1Client,
		configSideConfigMapClient: configSideCoreClient,

		targetNSConfigMapLister:   targetNSConfigMapInformer.Lister(),
		operatorNSConfigMapLister: operatorNSConfigMapInformer.Lister(),
		configNSConfigMapLister:   configNSConfigMapInformer.Lister(),
		managedNSConfigMapLister:  managedNSConfigMapInformer.Lister(),

		nodeLister:       nodeInformer.Lister(),
		deploymentClient: deploymentClient,
		dynamicClient:    dynamicClient,
		// openshift
		oauthClientLister: oauthClientSwitchedInformer.Lister(),
		routeClient:       routeClient,
		routeLister:       routeInformer.Lister(),
		versionGetter:     versionGetter,
		// events: deployment-side applies use the deployment recorder,
		// config-side ones (public console-config, Console CR clamps) the
		// config recorder — see sync_v400
		configRecorder: configRecorder,
		// plugins
		consolePluginLister: consolePluginInformer.Lister(),

		monitoringDeploymentLister: monitoringDeploymentInformer.Lister(),

		placement: placementOpts,
	}

	informers := []factory.Informer{
		configV1Informers.Consoles().Informer(),
		operatorConfigInformer.Informer(),
		configV1Informers.Infrastructures().Informer(),
		configV1Informers.Ingresses().Informer(),
		configV1Informers.Proxies().Informer(),
		configV1Informers.OAuths().Informer(),
		configV1Informers.Authentications().Informer(),
		configV1Informers.FeatureGates().Informer(),
	}

	olmGroupVersionResource := schema.GroupVersionResource{
		Group:    api.OLMConfigGroup,
		Version:  api.OLMConfigVersion,
		Resource: api.OLMConfigResource,
	}

	// set default values for trackables
	c.trackables = trackables{
		isOLMDisabled:  false,
		organizationID: "",
		accountMail:    "",
	}

	if found, _ := isResourceEnabled(dynamicClient, olmGroupVersionResource); found {
		olmConfigInformer := dynamicInformers.ForResource(olmGroupVersionResource)
		informers = append(informers, olmConfigInformer.Informer())
	} else {
		klog.Info("olmconfigs resource does not exist in cluster, launching poll and disabling olmconfigs informer")
		c.trackables.isOLMDisabled = true
		c.startPollAndRestartIfResourceEnabled(olmGroupVersionResource)
	}

	return factory.New().
		WithFilteredEventsInformers( // configs
			configNameFilter,
			informers...,
		).WithFilteredEventsInformers( // console resources
		targetNameFilter,
		deploymentInformer.Informer(),
		routeInformer.Informer(),
		serviceInformer.Informer(),
	).WithInformers(
		nodeInformer.Informer(),
		consolePluginInformer.Informer(),
	).WithInformers(
		targetNSConfigMapInformer.Informer(),
		// openshift-config ConfigMaps and Secrets: the sources of the
		// custom-logo and custom-certificate carries (guest-chosen names,
		// so no name filter); a source change must re-run the guarded copy
		configNSConfigMapInformer.Informer(),
		configSecretsInformer.Informer(),
	).WithFilteredEventsInformers(
		util.IncludeNamesFilter(api.OpenShiftConsoleConfigMapName, api.OpenShiftConsolePublicConfigMapName),
		managedNSConfigMapInformer.Informer(),
	).WithFilteredEventsInformers(
		factory.NamesFilter(api.OAuthClientName),
		oauthClientSwitchedInformer.Informer(),
	).WithFilteredEventsInformers(
		util.IncludeNamesFilter(c.servingCertSecretNames()...),
		secretsInformer.Informer(),
	).WithFilteredEventsInformers(
		util.IncludeNamesFilter(telemetry.TelemetryConfigMapName),
		operatorNSConfigMapInformer.Informer(),
	).WithFilteredEventsInformers(
		util.IncludeNamesFilter(telemetry.TelemeterClientDeploymentName),
		monitoringDeploymentInformer.Informer(),
	).ResyncEvery(time.Minute).WithSync(c.Sync).
		ToController("ConsoleOperator", recorder.WithComponentSuffix("console-operator"))
}

// servingCertSecretNames returns the secret names whose changes must
// trigger a sync: the operand OAuth client secret and, depending on the
// mode, the service-CA-signed console-serving-cert or the placement-mode
// provided serving-cert secret. In placement mode the carried guest
// custom-certificate secret is watched too: its arrival (or a SAN-changing
// renewal) flips the effective serving certificate and must re-emit the
// deployment.
func (c *consoleOperator) servingCertSecretNames() []string {
	if placement.Enabled(c.placement) {
		return []string{
			deployment.ConsoleOauthConfigName,
			c.placement.ServingCertSecretName,
			// the guest custom-certificate carries: a landing or renewed
			// certificate flips the effective certificate (and the
			// custom-hostname retraction) and must re-emit the deployment
			placement.CustomCertSecretName,
			placement.DownloadsCustomCertSecretName,
			// the staged (pre-validation) carry mirrors: the validated
			// effective write must follow a landing or renewed staged
			// copy promptly (a rejected certificate must be withdrawn
			// from the effective name just as promptly)
			placement.CustomCertStagedSecretName,
			placement.DownloadsCustomCertStagedSecretName,
		}
	}
	return []string{deployment.ConsoleOauthConfigName, api.ConsoleServingCertName}
}

// customCertState reads the carried-certificate state from the operand
// namespace, fail-soft: a missing or unreadable secret (the guest has not
// created the source yet, or the carry has not landed) yields nil and the
// platform certificate stays in effect for that endpoint. The platform
// domain (the Infrastructure apiServerURL — see placement.PlatformDomain)
// rides along for the domain rule; a missing Infrastructure CR skips it.
// The platform certificates are not read: they mount by name and nothing
// evaluates their material.
func (c *consoleOperator) customCertState() placement.CustomCertState {
	get := placement.FailSoftSecretGetter(c.secretsLister.Secrets(api.OperandNamespace()))
	state := placement.ReadCustomCertState(get)
	if c.infrastructureLister != nil {
		if infra, err := c.infrastructureLister.Get(api.ConfigResourceName); err == nil {
			state.PlatformDomain = placement.PlatformDomain(infrastructuresub.GetAPIServerURL(infra))
		}
	}
	return state
}

// startPollAndRestartIfResourceEnabled is a helper function to watch for the re-creation of a resource that is initiated
// at start up, for example the OLMConfigs resource, because OLM is an optional operator and we initiate an informer at start up
// this method tries to offer a way of trigger a container restart.
func (c *consoleOperator) startPollAndRestartIfResourceEnabled(resource schema.GroupVersionResource) {
	go func() {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var enabled bool
		// Poll Resource to see if resource has been re-enabled
		wait.PollInfiniteWithContext(ctx, time.Minute*5, func(ctx context.Context) (done bool, err error) {
			enabled, err = isResourceEnabled(c.dynamicClient, resource)
			if err != nil {
				klog.Errorf("failed to find if resource is enabled, retrying in 5 minutes: %v", err)
			}
			return enabled, nil
		})

		// If we exit out of a poll and enabled is not set to true do not issue interrupt
		if !enabled {
			return
		}

		// This is a brute force technique that won't involve additional permissions
		// TODO: investigate alternative approaches for re-attaching informer
		klog.Info("OLM has been re-enabled, restarting container")
		syscall.Kill(syscall.Getpid(), syscall.SIGINT)
	}()
}

func isResourceEnabled(client dynamic.Interface, resource schema.GroupVersionResource) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute*5)
	defer cancel()
	_, err := client.Resource(resource).List(ctx, metav1.ListOptions{})
	// If List returns NotFound, then we know the resource does not exist
	if err != nil && apierrors.IsNotFound(err) {
		return false, nil
	}
	return true, err
}

type configSet struct {
	Console        *configv1.Console
	Operator       *operatorsv1.Console
	Infrastructure *configv1.Infrastructure
	Proxy          *configv1.Proxy
	OAuth          *configv1.OAuth
	Ingress        *configv1.Ingress
	Authn          *configv1.Authentication
	// ClampReasons are the placement-mode clamp reasons computed fresh from
	// the raw Console and Ingress CRs at the start of this sync (empty in
	// cluster mode), surfaced as the ConfigClamped condition.
	ClampReasons []string
}

func (c *consoleOperator) Sync(ctx context.Context, controllerContext factory.SyncContext) error {
	// The raw (unsanitized) Console CR: the main operator clamps it itself
	// below, computing the clamp reasons fresh on every sync — no
	// accumulating state, so a guest admin cleaning the CR clears the
	// ConfigClamped condition on the next sync. (Every other controller
	// reads the same CR through the sanitizing lister wrapper installed by
	// the starter; its reads stay clamped but record nothing.)
	operatorConfig, err := c.consoleOperatorLister.Get(api.ConfigResourceName)
	if err != nil {
		klog.Errorf("failed to retrieve operator config: %v", err)
		return err
	}
	operatorConfig, consoleClampReasons := placement.ClampConsole(operatorConfig, c.placement)
	// the custom-hostname certificate clamps: a custom hostname without its
	// covering guest certificate is withheld (the endpoint stays on the
	// platform hostname and certificate) — the same retraction every
	// controller observes through the sanitizing informer wrapper; computed
	// here so the ConfigClamped condition and events carry the reasons.
	// Overlap of the effective pair is NOT handled here: sync_v400 surfaces
	// it as a Degraded condition (detection only, no action).
	operatorConfig, customCertReasons := placement.ClampCustomCertHostnames(operatorConfig, c.customCertState(), c.placement)
	consoleClampReasons = append(consoleClampReasons, customCertReasons...)

	startTime := time.Now()
	klog.V(4).Infof("started syncing operator %q (%v)", operatorConfig.Name, startTime)
	defer func() {
		klog.V(4).Infof("finished syncing operator %q (%v)", operatorConfig.Name, time.Since(startTime))
	}()

	// ensure we have top level console config
	consoleConfig, err := c.consoleConfigLister.Get(api.ConfigResourceName)
	if err != nil {
		klog.Errorf("console config error: %v", err)
		return err
	}

	// we need infrastructure config for apiServerURL
	infrastructureConfig, err := c.infrastructureLister.Get(api.ConfigResourceName)
	if err != nil {
		klog.Errorf("infrastructure config error: %v", err)
		return err
	}

	proxyConfig, err := c.proxyConfigLister.Get(api.ConfigResourceName)
	if err != nil {
		klog.Errorf("proxy config error: %v", err)
		return err
	}

	oauthConfig, err := c.oauthConfigLister.Get(api.ConfigResourceName)
	if err != nil {
		klog.Errorf("oauth config error: %v", err)
		return err
	}

	authnConfig, err := c.authnConfigLister.Get(api.ConfigResourceName)
	if err != nil {
		klog.Errorf("authentication config error: %v", err)
		return err
	}

	ingressConfig, err := c.ingressConfigLister.Get(api.ConfigResourceName)
	if err != nil {
		klog.Errorf("ingress config error: %v", err)
		return err
	}

	// placement mode: componentRoutes stripped (custom domains are
	// guest-side configuration; exposure is platform-owned)
	clampedIngress, ingressClampReasons := placement.ClampIngress(ingressConfig, c.placement)

	clampReasons := append(consoleClampReasons, ingressClampReasons...)
	// (the custom-hostname certificate clamp reasons were computed above,
	// together with the retraction they describe)

	configs := configSet{
		Console:        consoleConfig.DeepCopy(),
		Operator:       operatorConfig.DeepCopy(),
		Infrastructure: infrastructureConfig.DeepCopy(),
		Proxy:          proxyConfig.DeepCopy(),
		OAuth:          oauthConfig.DeepCopy(),
		// DeepCopy even though ClampIngress already copied in placement
		// mode: in cluster mode it returns the informer's cached object,
		// and every other member of the set is a copy — a consumer
		// mutating the set must never touch the shared cache
		Ingress:      clampedIngress.DeepCopy(),
		Authn:        authnConfig.DeepCopy(),
		ClampReasons: clampReasons,
	}

	if err := c.handleSync(ctx, controllerContext, configs); err != nil {
		return err
	}

	return nil
}

func (c *consoleOperator) handleSync(ctx context.Context, controllerContext factory.SyncContext, configs configSet) error {
	updatedStatus := configs.Operator

	switch updatedStatus.Spec.ManagementState {
	case operatorsv1.Managed:
		klog.V(4).Infoln("console is in a managed state.")
		// handled below
	case operatorsv1.Unmanaged:
		klog.V(4).Infoln("console is in an unmanaged state.")
		return nil
	case operatorsv1.Removed:
		klog.V(4).Infoln("console has been removed.")
		// the removed-state cleanup rewrites the guest's public
		// console-config: config-anchored
		return c.removeConsole(ctx, updatedStatus, c.configRecorder)
	default:
		return fmt.Errorf("console is in an unknown state: %v", updatedStatus.Spec.ManagementState)
	}

	return c.sync_v400(ctx, controllerContext, updatedStatus, configs)
}

// this may need to move to sync_v400 if versions ever have custom delete logic
func (c *consoleOperator) removeConsole(ctx context.Context, operatorConfig *operatorsv1.Console, recorder events.Recorder) error {
	klog.V(2).Info("deleting console resources")
	defer klog.V(2).Info("finished deleting console resources")
	var errs []error
	// configmaps
	errs = append(errs, c.configMapClient.ConfigMaps(api.OperandNamespace()).Delete(ctx, configmap.Stub().Name, metav1.DeleteOptions{}))
	errs = append(errs, c.configMapClient.ConfigMaps(api.OperandNamespace()).Delete(ctx, configmap.ServiceCAStub().Name, metav1.DeleteOptions{}))
	// secret
	errs = append(errs, c.secretsClient.Secrets(api.OperandNamespace()).Delete(ctx, secret.Stub().Name, metav1.DeleteOptions{}))

	// deployment
	// NOTE: CVO controls the deployment for downloads, console-operator cannot delete it.
	errs = append(errs, c.deploymentClient.Deployments(api.OperandNamespace()).Delete(ctx, deployment.Stub().Name, metav1.DeleteOptions{}))
	// clear the console URL from the public config map in openshift-config-managed
	// (a config-API namespace)
	_, _, updateConfigErr := resourceapply.ApplyConfigMap(ctx, c.configSideConfigMapClient, recorder, configmap.EmptyPublicConfig())
	errs = append(errs, updateConfigErr)

	// filter out 404 errors, which indicate that resource is already deleted
	err := utilerrors.FilterOut(utilerrors.NewAggregate(errs), apierrors.IsNotFound)

	statusHandler := consolestatus.NewStatusHandler(c.operatorClient)
	statusHandler.AddConditions(statusHandler.ResetConditions(operatorConfig.Status.Conditions))
	return statusHandler.FlushAndReturn(ctx, err)
}
