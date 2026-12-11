package route

import (
	"context"
	"fmt"
	"time"

	// k8s
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	appsv1informers "k8s.io/client-go/informers/apps/v1"
	corev1informers "k8s.io/client-go/informers/core/v1"
	appsv1listers "k8s.io/client-go/listers/apps/v1"
	corev1listers "k8s.io/client-go/listers/core/v1"

	// openshift
	routev1 "github.com/openshift/api/route/v1"
	operatorinformersv1 "github.com/openshift/client-go/operator/informers/externalversions/operator/v1"
	operatorv1listers "github.com/openshift/client-go/operator/listers/operator/v1"
	routeclientv1 "github.com/openshift/client-go/route/clientset/versioned/typed/route/v1"
	routesinformersv1 "github.com/openshift/client-go/route/informers/externalversions/route/v1"
	routev1listers "github.com/openshift/client-go/route/listers/route/v1"
	"github.com/openshift/library-go/pkg/controller/factory"
	"github.com/openshift/library-go/pkg/operator/events"
	"github.com/openshift/library-go/pkg/operator/v1helpers"

	// console-operator
	"github.com/openshift/console-operator/pkg/api"
	"github.com/openshift/console-operator/pkg/console/controllers/util"
	"github.com/openshift/console-operator/pkg/console/placement"
	"github.com/openshift/console-operator/pkg/console/status"
	routesub "github.com/openshift/console-operator/pkg/console/subresource/route"
)

// PlacementRouteController manages the operator-owned CUSTOM Routes in
// control-plane placement mode — upstream's two-route model, adopted as-is:
//
//   - the DEFAULT `console` and `downloads` Routes are PLATFORM-OWNED in
//     placement (CPO creates and manages them: platform hostnames,
//     targeting the operator's Services `console` / `downloads` /
//     `console-redirect`, admission-side labels). The operator never
//     creates, updates or deletes them, and never writes or clears the
//     route-visibility label on them.
//   - the operator owns ONLY the custom Routes, `console-custom` and
//     `downloads-custom` (upstream names: routesub.GetCustomRouteName),
//     built from upstream's manifests: created while a custom hostname is
//     active (the effective URL's host differing from the platform
//     value), host = the custom hostname, DELETED on reversion —
//     upstream's own create-when-set/delete-when-unset lifecycle
//     (RouteSyncController.SyncCustomRoute).
//   - upstream's fold of a custom secret onto the DEFAULT route when the
//     custom hostname is empty or equals the default (route.go,
//     NewRouteConfig) has no placement counterpart: the carried guest
//     certificate covering the PLATFORM hostname mounts on the bridge
//     (placement.ResolveConsoleServingCert), so the platform SNI is
//     served from it and CPO's passthrough default route needs no
//     route-TLS write.
//
// The hypershift-specific settings of the custom Routes are NOT the
// operator's knowledge: they come from the CPO-rendered scheduling
// contract (the console-scheduling ConfigMap's `customRoutes` section —
// placement.CustomRoutes: the TLS termination policy, plus any
// annotations the HCP router needs). While a custom hostname is active
// but the contract is absent, the controller fails closed: no custom
// Route is created (or an existing one is not reconciled against
// invented settings), the condition degrades with an explicit reason,
// and the platform hostname keeps being served by CPO's default Routes —
// the stuck state is safe. The operator carries no hypershift route
// conventions of its own beyond the contract fields.
//
// Creation timing — never host-first: a custom Route is created only
// after the deployment rollout mounting its covering certificate has
// completed (rolloutServes — the existing gate, applied to creation
// instead of a host flip): the custom hostname is not published until a
// ready pod serves its certificate, so no reachable state serves a
// non-covering certificate (a guaranteed browser TLS error). A Route
// already carrying the ACTIVE custom host is kept as-is through later
// rollouts: its certificate is live by construction (the hostname stayed
// active, so the effective secret still covers it; same-name material
// rotation hot-reloads), and a transient gate closure (pod churn) must
// not unpublish a working hostname — the gate decides CREATION only. A
// Route carrying a RETRACTED host (the custom hostname was retracted,
// uncovered, rejected or clamped) is deleted right away: its deletion
// publishes nothing, and the reversion is never delayed by any rollout
// state. The custom Routes carry no hypershift conventions of the
// operator's own: their complete hypershift-specific shape — the TLS
// termination, the LABELS (router admission plus the external-dns
// exclusion; CPO does not label the operator's custom Routes at all) and
// any annotations — is the CPO-rendered customRoutes contract, applied
// verbatim, so a Route is created already-admittable (no unlabeled
// window) and a re-rendered contract (an HCP mode transition) is
// re-applied by the reconcile the scheduling watch already triggers.
// The operator never writes or clears labels on any Route it does not
// own. Revert = delete the custom Route; the labels leave with it.
//
// A custom hostname on the platform domain itself or a direct child of
// it never reaches this controller: the CR-level domain rule
// (placement.PlatformDomain, applied by the sanitizing informer wrapper)
// retracts it before any consumer reads it. Deeper subdomains under the
// domain are delegated territory (the guest ingress zone) and are
// honored as custom hostnames.
//
// The controller runs whenever placement mode is active, so a cleared
// hostname source (an operator restart or a config-side change) still
// reconciles the custom Route away. It is never constructed in cluster
// or plain dual mode.
type PlacementRouteController struct {
	// clients
	operatorClient v1helpers.OperatorClient
	routeClient    routeclientv1.RoutesGetter

	operatorConfigLister operatorv1listers.ConsoleLister
	routeLister          routev1listers.RouteLister
	configMapLister      corev1listers.ConfigMapLister
	deploymentLister     appsv1listers.DeploymentLister
	replicaSetLister     appsv1listers.ReplicaSetLister
	secretLister         corev1listers.SecretLister

	// placement mode; the controller is only constructed when enabled
	placement *placement.Options
}

func NewPlacementRouteController(
	// clients
	operatorClient v1helpers.OperatorClient,
	routev1Client routeclientv1.RoutesGetter,
	// informers
	operatorConfigInformer operatorinformersv1.ConsoleInformer, // OperatorConfig (sanitized in placement mode)
	routeInformer routesinformersv1.RouteInformer,
	configMapInformer corev1informers.ConfigMapInformer, // the scheduling template (customRoutes contract)
	deploymentInformer appsv1informers.DeploymentInformer,
	replicaSetInformer appsv1informers.ReplicaSetInformer,
	secretInformer corev1informers.SecretInformer,
	// placement mode
	placementOpts *placement.Options,
	// events
	recorder events.Recorder,
) factory.Controller {
	ctrl := &PlacementRouteController{
		operatorClient:       operatorClient,
		routeClient:          routev1Client,
		operatorConfigLister: operatorConfigInformer.Lister(),
		routeLister:          routeInformer.Lister(),
		configMapLister:      configMapInformer.Lister(),
		deploymentLister:     deploymentInformer.Lister(),
		replicaSetLister:     replicaSetInformer.Lister(),
		secretLister:         secretInformer.Lister(),
		placement:            placementOpts,
	}

	// the carried guest certificates: their arrival, renewal or
	// withdrawal flips the effective certificate (and with it the gate)
	// for either endpoint. The platform certificates mount by name and
	// nothing evaluates their material, so they are not watched here;
	// their rollouts surface through the deployment informer below.
	certSecretNames := []string{
		placement.CustomCertSecretName,
		placement.DownloadsCustomCertSecretName,
	}

	return factory.New().
		WithFilteredEventsInformers( // configs
			util.IncludeNamesFilter(api.ConfigResourceName),
			operatorConfigInformer.Informer(),
		).WithInformers( // the operator-owned custom Routes (RENDERED names — see the customRoutes contract; watch the namespace)
		routeInformer.Informer(),
	).WithFilteredEventsInformers( // the scheduling template (customRoutes contract)
		util.IncludeNamesFilter(placement.SchedulingConfigMapName),
		configMapInformer.Informer(),
	).WithFilteredEventsInformers( // the operand deployments whose rollouts gate the custom-route creation
		util.IncludeNamesFilter(api.OpenShiftConsoleDeploymentName, api.OpenShiftConsoleDownloadsDeploymentName),
		deploymentInformer.Informer(),
	).WithInformers( // ReplicaSets (hashed names, few in the operand namespace)
		replicaSetInformer.Informer(),
	).WithFilteredEventsInformers( // the effective certificate secrets
		util.IncludeNamesFilter(certSecretNames...),
		secretInformer.Informer(),
	).ResyncEvery(time.Minute).WithSync(ctrl.Sync).
		ToController("ConsolePlacementRouteController", recorder.WithComponentSuffix("console-placement-route-controller"))
}

func (c *PlacementRouteController) Sync(ctx context.Context, controllerContext factory.SyncContext) error {
	// The CR is read through the placement sanitizing wrapper, so its
	// ingress URL fields already carry the EFFECTIVE values (user override
	// if set, platform flags otherwise; an uncovered custom hostname is
	// already retracted to the platform value); there is no
	// management-state switch — the wrapper always reports Managed (the
	// HostedCluster spec is the lifecycle owner).
	operatorConfig, err := c.operatorConfigLister.Get(api.ConfigResourceName)
	if err != nil {
		return err
	}

	statusHandler := status.NewStatusHandler(c.operatorClient)

	// The resolved hosts: plain hostname resolution of the effective URL
	// (the CR-level clamps — the platform-domain rule, the equal-hostname
	// guard and the per-endpoint certificate retraction — have already
	// shaped it). An empty host means no custom hostname at all.
	consoleHost := placement.URLHost(operatorConfig.Spec.Ingress.ConsoleURL)
	downloadsHost := placement.URLHost(operatorConfig.Spec.Ingress.ClientDownloadsURL)

	// a custom hostname is active when the resolved host is set and
	// differs from the platform host
	consoleCustom := consoleHost != "" && consoleHost != placement.URLHost(c.placement.ConsoleURL)
	downloadsCustom := downloadsHost != "" && downloadsHost != placement.URLHost(c.placement.DownloadsURL)

	// the CPO-rendered custom-route contract — names included: the names
	// are whitelisted in CPO's operand-route list and the config is the
	// single source, so it is read once up front (the whole sync, delete
	// paths included, keys off the RENDERED names). Absent while a custom
	// hostname is active: fail closed (see the controller comment). An
	// invalid section (a missing required field, an unsupported
	// termination) degrades the sync instead of producing Routes against
	// invented settings.
	customRoutes, contractErr := c.customRoutesConfig()
	if contractErr != nil {
		statusHandler.AddConditions(status.HandleProgressingOrDegraded("PlacementRouteSync", "FailedPlacementRouteSync", contractErr))
		return statusHandler.FlushAndReturn(ctx, contractErr)
	}
	if customRoutes == nil {
		if consoleCustom || downloadsCustom {
			err := fmt.Errorf("the customRoutes contract is missing from the scheduling template %s/%s: the platform (CPO) must render it (customRoutes.name, downloadsName, tlsTermination, at minimum) before a custom hostname can be served",
				api.OperandNamespace(), placement.SchedulingConfigMapName)
			statusHandler.AddConditions(status.HandleProgressingOrDegraded("PlacementRouteSync", "FailedPlacementRouteSync", err))
			return statusHandler.FlushAndReturn(ctx, err)
		}
		// no custom hostname and no contract: nothing to create. Leftover
		// custom Routes cannot be cleaned in this state — deletion needs
		// the rendered names — and stay until CPO renders the contract
		// again (the stuck state is safe: the platform hostname keeps
		// being served by CPO's default Routes).
		return statusHandler.FlushAndReturn(ctx, nil)
	}

	// the effective certificate each endpoint is (to be) mounted on —
	// the same resolution the deployment emission applies. The uncovered
	// flag is defense in depth: the sanitizing wrapper already retracted
	// an uncovered custom hostname, and a custom Route is never created
	// for one.
	certs := c.certState()
	consoleCertName, consoleUncovered := placement.ResolveConsoleServingCert(operatorConfig.Spec.Ingress.ConsoleURL, certs.Console, c.placement)
	downloadsCertName, downloadsUncovered := placement.ResolveDownloadsServingCert(operatorConfig.Spec.Ingress.ClientDownloadsURL, certs.Downloads, c.placement)

	routes := []struct {
		name       string // the RENDERED name (customRoutes contract)
		host       string
		active     bool
		deployment string
		certName   string
		uncovered  bool
		build      func(string, *placement.CustomRoutes) *routev1.Route
	}{
		{
			name:       customRoutes.Name,
			host:       consoleHost,
			active:     consoleCustom,
			deployment: api.OpenShiftConsoleDeploymentName,
			certName:   consoleCertName,
			uncovered:  consoleUncovered,
			build:      routesub.PlacementConsoleCustomRoute,
		},
		{
			name:       customRoutes.DownloadsName,
			host:       downloadsHost,
			active:     downloadsCustom,
			deployment: api.OpenShiftConsoleDownloadsDeploymentName,
			certName:   downloadsCertName,
			uncovered:  downloadsUncovered,
			build:      routesub.PlacementDownloadsCustomRoute,
		},
	}

	var syncErrs []error
	for _, r := range routes {
		if err := c.syncCustomRoute(ctx, r.host, r.active, r.name, r.deployment, r.certName, r.uncovered, customRoutes, r.build); err != nil {
			syncErrs = append(syncErrs, fmt.Errorf("%s route: %w", r.name, err))
		}
	}
	syncErr := utilerrors.NewAggregate(syncErrs)
	statusHandler.AddConditions(status.HandleProgressingOrDegraded("PlacementRouteSync", "FailedPlacementRouteSync", syncErr))
	return statusHandler.FlushAndReturn(ctx, syncErr)
}

// customRoutesConfig reads and validates the CPO-rendered customRoutes
// contract from the scheduling template: nil (no error) when the template
// or the section is absent, the validated contract when present.
func (c *PlacementRouteController) customRoutesConfig() (*placement.CustomRoutes, error) {
	schedulingCM, err := c.configMapLister.ConfigMaps(api.OperandNamespace()).Get(placement.SchedulingConfigMapName)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	scheduling, err := placement.ParseScheduling(schedulingCM)
	if err != nil {
		return nil, err
	}
	return scheduling.EffectiveCustomRoutes()
}

// syncCustomRoute reconciles one operator-owned custom Route to the
// two-route model (see the controller comment): deleted when no custom
// hostname is active, created once the cert-bearing rollout has completed,
// kept (and reconciled in shape only) while it already carries the active
// custom host.
func (c *PlacementRouteController) syncCustomRoute(
	ctx context.Context,
	host string,
	active bool,
	name, deploymentName, certName string,
	uncovered bool,
	customRoutes *placement.CustomRoutes,
	build func(string, *placement.CustomRoutes) *routev1.Route,
) error {
	if !active || uncovered {
		// no custom hostname (or one the retraction already withheld):
		// the custom Route must not exist. Its deletion publishes nothing.
		return util.RetryOnTransientError(func() error {
			return c.removeRoute(ctx, name)
		})
	}

	// the existing Route (absent on first creation)
	existing, err := c.routeLister.Routes(api.OperandNamespace()).Get(name)
	exists := true
	if err != nil {
		if !apierrors.IsNotFound(err) {
			return err
		}
		exists = false
	}

	if exists && existing.Spec.Host == host {
		// already claimed: the creation gate does not retract a published
		// host (its certificate is live by construction, and same-name
		// renewals hot-reload); reconcile the shape only — a no-op when
		// nothing changed. ApplyAdditionalRoute reconciles the label set
		// FULLY (stale keys from a previous render leave; the manifest's
		// operator-managed labels stay), so a re-rendered contract — an
		// HCP mode transition — replaces the previous label set verbatim.
		return util.RetryOnTransientError(func() error {
			_, _, err := routesub.ApplyAdditionalRoute(ctx, c.routeClient, build(host, customRoutes))
			return err
		})
	}

	if !c.rolloutServes(deploymentName, certName) {
		// the cert-bearing rollout has not completed: the custom hostname
		// is not publishable yet. A stale Route (carrying a retracted
		// host) is deleted — its deletion publishes nothing; a first
		// creation waits for the gate.
		if !exists {
			return nil
		}
		return util.RetryOnTransientError(func() error {
			return c.removeRoute(ctx, name)
		})
	}

	// ApplyAdditionalRoute: the rendered label set is applied verbatim —
	// created already-admittable, re-applied in full on a re-render (see
	// the already-claimed branch above)
	return util.RetryOnTransientError(func() error {
		_, _, err := routesub.ApplyAdditionalRoute(ctx, c.routeClient, build(host, customRoutes))
		return err
	})
}

// rolloutServes reports whether the deployment's live pods serve the
// given certificate: the current template mounts it, the deployment
// controller has observed the current generation, the ReplicaSet matching
// the CURRENT template has at least one available (Ready) pod, and no
// ReplicaSet with available pods runs a template that does not mount the
// certificate. ReplicaSet-level attribution is what makes the check
// precise: the deployment's status counters cannot tell WHICH pods are
// ready, so a rolling update with the surge pod created but the old pod
// still serving would otherwise pass the count check while the old
// certificate is still live. The ready-pod requirement closes the initial
// creation's zero-ready hole: a gate that accepts zero ready pods would
// publish the custom hostname onto traffic that reaches nothing (or the
// old certificate).
//
// Same-name material rotation (a renewed certificate written into the
// same secret) is deliberately NOT gated: both TLS terminators hot-reload
// the mounted serving-cert files — the bridge re-reads the key pair on
// every handshake (cmd/bridge/main.go, tls.Config.GetCertificate), and
// the downloads oauth-proxy watches the files through
// dynamiccertificates.NewDynamicServingContentFromFiles — so a renewal
// takes effect without a rollout and needs none.
func (c *PlacementRouteController) rolloutServes(deploymentName, certName string) bool {
	deployment, err := c.deploymentLister.Deployments(api.OperandNamespace()).Get(deploymentName)
	if err != nil {
		return false
	}
	if !podSpecMountsSecret(&deployment.Spec.Template.Spec, certName) {
		return false
	}
	if deployment.Status.ObservedGeneration != deployment.Generation {
		return false
	}
	replicaSets, err := c.replicaSetLister.ReplicaSets(api.OperandNamespace()).List(labels.Everything())
	if err != nil {
		return false
	}
	currentTemplateReady := false
	for _, rs := range replicaSets {
		if !ownedByDeployment(rs, deployment) {
			continue
		}
		if matchesCurrentTemplate(rs, deployment) {
			if rs.Status.AvailableReplicas > 0 {
				currentTemplateReady = true
			}
			continue
		}
		if rs.Status.AvailableReplicas > 0 && !podSpecMountsSecret(&rs.Spec.Template.Spec, certName) {
			return false
		}
	}
	return currentTemplateReady
}

// matchesCurrentTemplate reports whether the ReplicaSet carries the
// deployment's current pod template, ignoring the pod-template-hash label
// the deployment controller adds to both.
func matchesCurrentTemplate(rs *appsv1.ReplicaSet, deployment *appsv1.Deployment) bool {
	rsTemplate := rs.Spec.Template.DeepCopy()
	delete(rsTemplate.Labels, "pod-template-hash")
	dTemplate := deployment.Spec.Template.DeepCopy()
	delete(dTemplate.Labels, "pod-template-hash")
	return equality.Semantic.DeepEqual(rsTemplate, dTemplate)
}

// ownedByDeployment reports whether the ReplicaSet is controlled by the
// deployment (same name and UID controller owner reference).
func ownedByDeployment(rs *appsv1.ReplicaSet, deployment *appsv1.Deployment) bool {
	for _, ref := range rs.OwnerReferences {
		if ref.Kind == "Deployment" && ref.Name == deployment.Name && ref.UID == deployment.UID {
			return true
		}
	}
	return false
}

// podSpecMountsSecret reports whether the pod spec has a secret volume
// backed by the named secret.
func podSpecMountsSecret(spec *corev1.PodSpec, secretName string) bool {
	if secretName == "" {
		return false
	}
	for _, volume := range spec.Volumes {
		if volume.Secret != nil && volume.Secret.SecretName == secretName {
			return true
		}
	}
	return false
}

// certState reads the operand-side carried-certificate state for the
// cert-name resolution (fail-soft, the same shape the deployment
// emission and the informer wrapper read).
func (c *PlacementRouteController) certState() placement.CustomCertState {
	get := placement.FailSoftSecretGetter(c.secretLister.Secrets(api.OperandNamespace()))
	return placement.ReadCustomCertState(get)
}

func (c *PlacementRouteController) removeRoute(ctx context.Context, name string) error {
	err := c.routeClient.Routes(api.OperandNamespace()).Delete(ctx, name, metav1.DeleteOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}
