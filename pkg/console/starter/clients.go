package starter

import (
	// standard lib
	"time"

	// kube
	apiextensionsclient "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset"
	apiextensionsinformers "k8s.io/apiextensions-apiserver/pkg/client/informers/externalversions"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/informers"
	appsv1informers "k8s.io/client-go/informers/apps/v1"
	corev1informers "k8s.io/client-go/informers/core/v1"
	policyv1informers "k8s.io/client-go/informers/policy/v1"
	"k8s.io/client-go/kubernetes"
	policyv1client "k8s.io/client-go/kubernetes/typed/policy/v1"
	"k8s.io/utils/clock"

	// openshift
	operatorv1 "github.com/openshift/api/operator/v1"
	"github.com/openshift/console-operator/pkg/api"
	"github.com/openshift/console-operator/pkg/console/placement"
	telemetry "github.com/openshift/console-operator/pkg/console/telemetry"
	"github.com/openshift/library-go/pkg/operator/genericoperatorclient"
	"github.com/openshift/library-go/pkg/operator/v1helpers"

	// clients
	configclient "github.com/openshift/client-go/config/clientset/versioned"
	configinformers "github.com/openshift/client-go/config/informers/externalversions"

	authclient "github.com/openshift/client-go/oauth/clientset/versioned"

	operatorversionedclient "github.com/openshift/client-go/operator/clientset/versioned"
	operatorinformers "github.com/openshift/client-go/operator/informers/externalversions"

	routesclient "github.com/openshift/client-go/route/clientset/versioned"
	routesinformers "github.com/openshift/client-go/route/informers/externalversions"
	routeinformersv1 "github.com/openshift/client-go/route/informers/externalversions/route/v1"

	consolev1client "github.com/openshift/client-go/console/clientset/versioned"
	consoleinformers "github.com/openshift/client-go/console/informers/externalversions"
)

const resync = 10 * time.Minute

// operatorClients bundles every clientset and informer factory RunOperator
// needs, split by the API side each one talks to:
//
//   - config API (default: in-cluster): custom resources, cluster config,
//     status writes. Constructed from configAPI.
//   - deployment API (default: in-cluster): operand workloads in the operand
//     namespace. Constructed from deployAPI.
//
// With both kubeconfig flags unset both pairs are the controllerContext
// configs and the two kube client names alias one instance, so the default
// path cannot diverge between the two sides.
type operatorClients struct {
	// dualMode is true when the config and deployment APIs resolve to
	// different REST configs (exactly one flag set, or both set to different
	// files). It is a pointer comparison on the REST configs, so pointing a
	// flag at the same cluster the operator runs in still selects dual mode.
	dualMode bool

	// core kube clients, protobuf content type.
	// configKubeClient == deployKubeClient unless dualMode.
	configKubeClient kubernetes.Interface
	deployKubeClient kubernetes.Interface

	// config-side clients
	configClient         configclient.Interface
	operatorConfigClient operatorversionedclient.Interface
	consoleClient        consolev1client.Interface
	oauthClient          authclient.Interface
	dynamicClient        dynamic.Interface
	apiextensionsClient  apiextensionsclient.Interface
	operatorClient       v1helpers.OperatorClientWithFinalizers

	// deployment-side clients
	routesClient routesclient.Interface
	// routesJSONClient talks to the same deployment-side route API with
	// JSON content negotiation: in placement mode the deployment cluster
	// may serve Routes as a CRD (non-OpenShift management clusters), and
	// CRD-backed endpoints cannot decode protobuf request bodies (the
	// apiserver panics on them). Cluster mode's openshift-apiserver serves
	// protobuf fine, so the shared proto client is unchanged there.
	routesJSONClient routesclient.Interface
	policyClient     policyv1client.PolicyV1Interface

	// informer factories
	// operand namespace: deployment side. In single mode the plain
	// namespace-wide factory (upstream behavior), whose typed informers are
	// the operand fields below; in dual mode the operand namespace is a
	// foreign namespace (the HCP namespace in placement mode), so the typed
	// fields below carry the dual-mode set (see namescoped.go: standard
	// namespace-scoped informers plus the name-scoped Secret composite) and
	// this field stays nil (nothing may consume it in dual mode). Access
	// the typed fields, never the factory, in dual mode.
	kubeInformersNamespaced informers.SharedInformerFactory
	// openshift-config-managed, openshift-config,
	// openshift-console-operator (telemetry-config) and
	// openshift-monitoring (telemeter-client): config side
	kubeInformersManagedNamespaced        informers.SharedInformerFactory
	kubeInformersConfigNamespaced         informers.SharedInformerFactory
	kubeInformersOperatorConfigNamespaced informers.SharedInformerFactory
	kubeInformersMonitoringNamespaced     informers.SharedInformerFactory

	// deployment-side operand informers, valid in both modes (single mode:
	// the namespace-wide factory's; dual mode: see namescoped.go)
	operandSecrets         corev1informers.SecretInformer
	operandConfigMaps      corev1informers.ConfigMapInformer
	operandServices        corev1informers.ServiceInformer
	operandDeployments     appsv1informers.DeploymentInformer
	operandReplicaSets     appsv1informers.ReplicaSetInformer
	operandPDBs            policyv1informers.PodDisruptionBudgetInformer
	operandServiceAccounts corev1informers.ServiceAccountInformer // nil in placement mode
	operandRoutes          routeinformersv1.RouteInformer
	// startOperandInformers starts every operand informer exactly once.
	startOperandInformers func(stopCh <-chan struct{})
	// operandSyncerFactory presents the operand namespace to the resource
	// syncer (dual mode only; nil otherwise).
	operandSyncerFactory    informers.SharedInformerFactory
	configInformers         configinformers.SharedInformerFactory
	operatorConfigInformers operatorinformers.SharedInformerFactory
	consoleInformers        consoleinformers.SharedInformerFactory
	apiextensionsInformers  apiextensionsinformers.SharedInformerFactory
	dynamicInformers        dynamicinformer.DynamicSharedInformerFactory
}

// buildClients constructs every client and informer factory for the two API
// sides. In single mode (both flags unset or resolving to the same configs)
// the kube clients alias one instance and every client is built from the
// controllerContext configs, exactly as RunOperator did before the split.
func buildClients(configAPI, deployAPI apiPair, placementOpts *placement.Options) (*operatorClients, error) {
	dualMode := configAPI.json != deployAPI.json

	// In single mode one shared clientset serves both names so the default
	// path stays structurally non-divergent; in dual mode each side gets its
	// own instance.
	deployKubeClient, err := kubernetes.NewForConfig(deployAPI.proto)
	if err != nil {
		return nil, err
	}
	configKubeClient := deployKubeClient
	if dualMode {
		configKubeClient, err = kubernetes.NewForConfig(configAPI.proto)
		if err != nil {
			return nil, err
		}
	}

	configClient, err := configclient.NewForConfig(configAPI.json)
	if err != nil {
		return nil, err
	}

	operatorConfigClient, err := operatorversionedclient.NewForConfig(configAPI.json)
	if err != nil {
		return nil, err
	}

	consoleClient, err := consolev1client.NewForConfig(configAPI.json)
	if err != nil {
		return nil, err
	}

	routesClient, err := routesclient.NewForConfig(deployAPI.proto)
	if err != nil {
		return nil, err
	}

	routesJSONClient, err := routesclient.NewForConfig(deployAPI.json)
	if err != nil {
		return nil, err
	}

	oauthClient, err := authclient.NewForConfig(configAPI.proto)
	if err != nil {
		return nil, err
	}

	dynamicClient, err := dynamic.NewForConfig(configAPI.json)
	if err != nil {
		return nil, err
	}

	apiextensionsClient, err := apiextensionsclient.NewForConfig(configAPI.json)
	if err != nil {
		return nil, err
	}

	policyClient, err := policyv1client.NewForConfig(deployAPI.json)
	if err != nil {
		return nil, err
	}

	kubeInformersManagedNamespaced := informers.NewSharedInformerFactoryWithOptions(
		configKubeClient,
		resync,
		informers.WithNamespace(api.OpenShiftConfigManagedNamespace),
	)

	kubeInformersConfigNamespaced := informers.NewSharedInformerFactoryWithOptions(
		configKubeClient,
		resync,
		informers.WithNamespace(api.OpenShiftConfigNamespace),
	)

	kubeInformersOperatorConfigNamespaced := informers.NewSharedInformerFactoryWithOptions(
		configKubeClient,
		resync,
		informers.WithNamespace(api.OpenShiftConsoleOperatorNamespace),
	)

	kubeInformersMonitoringNamespaced := informers.NewSharedInformerFactoryWithOptions(
		configKubeClient,
		resync,
		informers.WithNamespace(telemetry.TelemeterClientDeploymentNamespace),
	)

	//configs are all named "cluster", but our clusteroperator is named "console"
	configInformers := configinformers.NewSharedInformerFactoryWithOptions(
		configClient,
		resync,
	)

	operatorConfigInformers := operatorinformers.NewSharedInformerFactoryWithOptions(
		operatorConfigClient,
		resync,
	)

	consoleInformers := consoleinformers.NewSharedInformerFactory(
		consoleClient,
		resync,
	)

	apiextensionsInformers := apiextensionsinformers.NewSharedInformerFactory(apiextensionsClient, resync)

	operatorClient, dynamicInformers, err := genericoperatorclient.NewClusterScopedOperatorClient(
		clock.RealClock{},
		configAPI.json,
		operatorv1.GroupVersion.WithResource("consoles"),
		operatorv1.GroupVersion.WithKind("Console"),
		extractStaticPodOperatorSpec,
		extractStaticPodOperatorStatus,
	)
	if err != nil {
		return nil, err
	}

	// In single mode the operand informers come from one namespace-wide
	// kube factory and one namespace-wide route factory (today's
	// behavior). In dual mode the operand namespace is a foreign namespace
	// — the HCP namespace in placement mode — and the informers come from
	// newDualModeOperandInformers instead (see namescoped.go), so neither
	// factory is even constructed: a factory that is never started would
	// only be a dead allocation.
	var (
		kubeInformersNamespaced   informers.SharedInformerFactory
		routesInformersNamespaced routesinformers.SharedInformerFactory
	)
	if !dualMode {
		kubeInformersNamespaced = informers.NewSharedInformerFactoryWithOptions(
			deployKubeClient,
			resync,
			informers.WithNamespace(api.OperandNamespace()),
		)
		routesInformersNamespaced = routesinformers.NewSharedInformerFactoryWithOptions(
			routesClient,
			resync,
			routesinformers.WithNamespace(api.OperandNamespace()),
		)
	}

	var (
		operandSecrets         corev1informers.SecretInformer
		operandConfigMaps      corev1informers.ConfigMapInformer
		operandServices        corev1informers.ServiceInformer
		operandDeployments     appsv1informers.DeploymentInformer
		operandReplicaSets     appsv1informers.ReplicaSetInformer
		operandPDBs            policyv1informers.PodDisruptionBudgetInformer
		operandServiceAccounts corev1informers.ServiceAccountInformer
		operandRoutes          routeinformersv1.RouteInformer
		startOperandInformers  func(stopCh <-chan struct{})
		syncerFactory          informers.SharedInformerFactory
	)
	if dualMode {
		// the JSON route client: the deployment cluster may serve Routes as
		// a CRD, which cannot decode protobuf request bodies
		oi := newDualModeOperandInformers(deployKubeClient, routesJSONClient, placementOpts)
		operandSecrets = oi.secrets
		operandConfigMaps = oi.configMaps
		operandServices = oi.services
		operandDeployments = oi.deployments
		operandReplicaSets = oi.replicaSets
		operandPDBs = oi.pdbs
		operandServiceAccounts = oi.serviceAccounts
		operandRoutes = oi.routes
		startOperandInformers = oi.start
		syncerFactory = oi.syncerFactory
	} else {
		operandSecrets = kubeInformersNamespaced.Core().V1().Secrets()
		operandConfigMaps = kubeInformersNamespaced.Core().V1().ConfigMaps()
		operandServices = kubeInformersNamespaced.Core().V1().Services()
		operandDeployments = kubeInformersNamespaced.Apps().V1().Deployments()
		operandReplicaSets = kubeInformersNamespaced.Apps().V1().ReplicaSets()
		operandPDBs = kubeInformersNamespaced.Policy().V1().PodDisruptionBudgets()
		operandServiceAccounts = kubeInformersNamespaced.Core().V1().ServiceAccounts()
		operandRoutes = routesInformersNamespaced.Route().V1().Routes()
		startOperandInformers = func(stopCh <-chan struct{}) {
			kubeInformersNamespaced.Start(stopCh)
			routesInformersNamespaced.Start(stopCh)
		}
	}

	return &operatorClients{
		dualMode: dualMode,

		configKubeClient: configKubeClient,
		deployKubeClient: deployKubeClient,

		configClient:         configClient,
		operatorConfigClient: operatorConfigClient,
		consoleClient:        consoleClient,
		oauthClient:          oauthClient,
		dynamicClient:        dynamicClient,
		apiextensionsClient:  apiextensionsClient,
		operatorClient:       operatorClient,

		routesClient:     routesClient,
		routesJSONClient: routesJSONClient,
		policyClient:     policyClient,

		kubeInformersNamespaced:               kubeInformersNamespaced,
		operandSecrets:                        operandSecrets,
		operandConfigMaps:                     operandConfigMaps,
		operandServices:                       operandServices,
		operandDeployments:                    operandDeployments,
		operandReplicaSets:                    operandReplicaSets,
		operandPDBs:                           operandPDBs,
		operandServiceAccounts:                operandServiceAccounts,
		operandRoutes:                         operandRoutes,
		startOperandInformers:                 startOperandInformers,
		operandSyncerFactory:                  syncerFactory,
		kubeInformersManagedNamespaced:        kubeInformersManagedNamespaced,
		kubeInformersConfigNamespaced:         kubeInformersConfigNamespaced,
		kubeInformersOperatorConfigNamespaced: kubeInformersOperatorConfigNamespaced,
		kubeInformersMonitoringNamespaced:     kubeInformersMonitoringNamespaced,
		configInformers:                       configInformers,
		operatorConfigInformers:               operatorConfigInformers,
		consoleInformers:                      consoleInformers,
		apiextensionsInformers:                apiextensionsInformers,
		dynamicInformers:                      dynamicInformers,
	}, nil
}
