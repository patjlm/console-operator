package starter

// Dual-API operand informers.
//
// The operand namespace on the deployment cluster is not an openshift-console
// the operator owns alone: in control-plane placement it is the HCP
// namespace. Non-secret operand objects (ConfigMaps, Services, Deployments,
// PDBs, Routes, ServiceAccounts) are read through standard namespace-scoped
// informers — the RBAC cost of a namespace-wide list/watch is accepted for
// them.
//
// Secrets are the exception and stay NAME-SCOPED: the HCP namespace holds
// service-network-admin kubeconfigs and KAS and etcd key material the
// console operator has no business reading. One informer per watched name
// (field selector metadata.name=<name>) means the API server only ever
// serves the secrets the operator actually consumes, and the deployment
// Role can scope secret list/watch with resourceNames (see
// examples/placement/role.yaml). Every secret the operator touches in the
// operand namespace is accessed by a fixed name, so one informer per name
// loses nothing.

import (
	"context"
	"fmt"
	"reflect"
	"sort"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/informers"
	appsv1informers "k8s.io/client-go/informers/apps/v1"
	coreinformers "k8s.io/client-go/informers/core"
	corev1informers "k8s.io/client-go/informers/core/v1"
	policyv1informers "k8s.io/client-go/informers/policy/v1"
	"k8s.io/client-go/kubernetes"
	corev1listers "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"

	routeclient "github.com/openshift/client-go/route/clientset/versioned"
	routesinformers "github.com/openshift/client-go/route/informers/externalversions"
	routeinformersv1 "github.com/openshift/client-go/route/informers/externalversions/route/v1"
	"github.com/openshift/console-operator/pkg/api"
	"github.com/openshift/console-operator/pkg/console/placement"
	deploymentsub "github.com/openshift/console-operator/pkg/console/subresource/deployment"
)

// newOperandSecretInformer builds the name-scoped Secret informer for the
// operand namespace: one factory and one informer per watched name, each
// field-selected down to that name, composed into the single
// corev1informers.SecretInformer the controllers and the resource syncer
// consume.
func newOperandSecretInformer(client kubernetes.Interface, namespace string, resync time.Duration, names ...string) (*scopedSecretInformer, []informers.SharedInformerFactory) {
	composite := &scopedSecretInformer{
		perName: map[string]corev1listers.SecretNamespaceLister{},
		gr:      schema.GroupResource{Resource: "secrets"},
	}
	for _, name := range names {
		if name == "" {
			// an unset name (e.g. the platform downloads secret outside
			// placement mode) watches nothing
			continue
		}
		factory := informers.NewSharedInformerFactoryWithOptions(
			client, resync,
			informers.WithNamespace(namespace),
			informers.WithTweakListOptions(func(opts *metav1.ListOptions) {
				opts.FieldSelector = "metadata.name=" + name
			}),
		)
		informer := factory.Core().V1().Secrets()
		// Informer() registers the informer with the factory so its Start
		// runs it (the typed accessor alone does not)
		informer.Informer()
		composite.informers = append(composite.informers, informer)
		composite.factories = append(composite.factories, factory)
		composite.perName[name] = informer.Lister().Secrets(namespace)
	}
	return composite, composite.factories
}

// scopedSecretInformer presents the per-name Secret informers as one
// SecretInformer: the Informer() facade fans event handlers, cache-sync
// checks and Run out to every underlying informer, and the lister routes
// Get by name (an unwatched name is a NotFound, because the informers are
// name-scoped) and List over all of them.
//
// It implements the full cache.SharedIndexInformer interface so it can be
// handed to library-go's controller factory and the resource syncer; the
// store and indexer methods are unsupported — no consumer of these
// informers uses them, and a silently incomplete implementation would be
// worse than a loud failure.
type scopedSecretInformer struct {
	informers []corev1informers.SecretInformer
	factories []informers.SharedInformerFactory
	perName   map[string]corev1listers.SecretNamespaceLister
	gr        schema.GroupResource
}

var (
	_ corev1informers.SecretInformer      = (*scopedSecretInformer)(nil)
	_ corev1informers.TypedSecretInformer = (*scopedSecretInformer)(nil)
	_ corev1listers.SecretLister          = (*scopedSecretInformer)(nil)
	_ corev1listers.SecretNamespaceLister = (*scopedSecretInformer)(nil)
	_ cache.SharedIndexInformer           = (*scopedSecretInformer)(nil)
)

// SecretInformer / TypedSecretInformer

func (s *scopedSecretInformer) Informer() cache.SharedIndexInformer { return s }
func (s *scopedSecretInformer) Lister() corev1listers.SecretLister  { return s }
func (s *scopedSecretInformer) TypedInformer() corev1informers.SecretIndexInformer {
	return corev1informers.SecretIndexInformer(cache.NewTypedSharedIndexInformer[*corev1.Secret](s))
}

// SecretLister / SecretNamespaceLister

func (s *scopedSecretInformer) Secrets(string) corev1listers.SecretNamespaceLister { return s }

func (s *scopedSecretInformer) Get(name string) (*corev1.Secret, error) {
	lister, ok := s.perName[name]
	if !ok {
		return nil, apierrors.NewNotFound(s.gr, name)
	}
	return lister.Get(name)
}

func (s *scopedSecretInformer) List(selector labels.Selector) ([]*corev1.Secret, error) {
	var out []*corev1.Secret
	for _, name := range sortedKeys(s.perName) {
		items, err := s.perName[name].List(selector)
		if err != nil {
			return nil, err
		}
		out = append(out, items...)
	}
	return out, nil
}

// cache.SharedIndexInformer facade. Event handler registrations fan out to
// every underlying informer; a composite handle removes them again.

func (s *scopedSecretInformer) AddEventHandler(handler cache.ResourceEventHandler) (cache.ResourceEventHandlerRegistration, error) {
	return s.AddEventHandlerWithOptions(handler, cache.HandlerOptions{})
}

func (s *scopedSecretInformer) AddEventHandlerWithResyncPeriod(handler cache.ResourceEventHandler, resyncPeriod time.Duration) (cache.ResourceEventHandlerRegistration, error) {
	period := resyncPeriod
	return s.AddEventHandlerWithOptions(handler, cache.HandlerOptions{ResyncPeriod: &period})
}

func (s *scopedSecretInformer) AddEventHandlerWithOptions(handler cache.ResourceEventHandler, options cache.HandlerOptions) (cache.ResourceEventHandlerRegistration, error) {
	regs := make(scopedRegistration, 0, len(s.informers))
	for _, informer := range s.informers {
		reg, err := informer.Informer().AddEventHandlerWithOptions(handler, options)
		if err != nil {
			return nil, err
		}
		regs = append(regs, reg)
	}
	return regs, nil
}

func (s *scopedSecretInformer) RemoveEventHandler(handle cache.ResourceEventHandlerRegistration) error {
	regs, ok := handle.(scopedRegistration)
	if !ok {
		return fmt.Errorf("scopedSecretInformer: unknown registration handle %T", handle)
	}
	for i, informer := range s.informers {
		if err := informer.Informer().RemoveEventHandler(regs[i]); err != nil {
			return err
		}
	}
	return nil
}

// scopedRegistration is the AddEventHandler handle over all underlying
// informers.
type scopedRegistration []cache.ResourceEventHandlerRegistration

var _ cache.ResourceEventHandlerRegistration = scopedRegistration{}

func (r scopedRegistration) HasSynced() bool {
	for _, reg := range r {
		if !reg.HasSynced() {
			return false
		}
	}
	return true
}

func (r scopedRegistration) HasSyncedChecker() cache.DoneChecker {
	checkers := make([]cache.DoneChecker, 0, len(r))
	for _, reg := range r {
		checkers = append(checkers, reg.HasSyncedChecker())
	}
	return &scopedDoneChecker{checkers: checkers}
}

func (s *scopedSecretInformer) Run(stopCh <-chan struct{}) {
	for _, informer := range s.informers {
		go informer.Informer().Run(stopCh)
	}
	<-stopCh
}

func (s *scopedSecretInformer) RunWithContext(ctx context.Context) {
	for _, informer := range s.informers {
		go informer.Informer().RunWithContext(ctx)
	}
	<-ctx.Done()
}

func (s *scopedSecretInformer) HasSynced() bool {
	for _, informer := range s.informers {
		if !informer.Informer().HasSynced() {
			return false
		}
	}
	return true
}

func (s *scopedSecretInformer) HasSyncedChecker() cache.DoneChecker {
	checkers := make([]cache.DoneChecker, 0, len(s.informers))
	for _, informer := range s.informers {
		checkers = append(checkers, informer.Informer().HasSyncedChecker())
	}
	return &scopedDoneChecker{checkers: checkers}
}

func (s *scopedSecretInformer) LastSyncResourceVersion() string {
	if len(s.informers) == 0 {
		return ""
	}
	return s.informers[0].Informer().LastSyncResourceVersion()
}

func (s *scopedSecretInformer) SetWatchErrorHandler(handler cache.WatchErrorHandler) error {
	for _, informer := range s.informers {
		if err := informer.Informer().SetWatchErrorHandler(handler); err != nil {
			return err
		}
	}
	return nil
}

func (s *scopedSecretInformer) SetWatchErrorHandlerWithContext(handler cache.WatchErrorHandlerWithContext) error {
	for _, informer := range s.informers {
		if err := informer.Informer().SetWatchErrorHandlerWithContext(handler); err != nil {
			return err
		}
	}
	return nil
}

func (s *scopedSecretInformer) SetTransform(handler cache.TransformFunc) error {
	for _, informer := range s.informers {
		if err := informer.Informer().SetTransform(handler); err != nil {
			return err
		}
	}
	return nil
}

func (s *scopedSecretInformer) IsStopped() bool {
	for _, informer := range s.informers {
		if !informer.Informer().IsStopped() {
			return false
		}
	}
	return true
}

func (s *scopedSecretInformer) GetStore() cache.Store {
	panic("scopedSecretInformer does not support stores")
}

func (s *scopedSecretInformer) GetController() cache.Controller {
	panic("scopedSecretInformer does not support controllers")
}

func (s *scopedSecretInformer) AddIndexers(cache.Indexers) error {
	return fmt.Errorf("scopedSecretInformer does not support indexers")
}

func (s *scopedSecretInformer) GetIndexer() cache.Indexer {
	panic("scopedSecretInformer does not support indexers")
}

// scopedDoneChecker is a DoneChecker over several underlying checkers. The
// channel is built once under a sync.Once: Done may be called concurrently
// (cache.WaitForCacheSync and the controller framework both call it), and
// an unsynchronized lazy init would leak goroutines and race.
type scopedDoneChecker struct {
	checkers []cache.DoneChecker
	once     sync.Once
	done     chan struct{}
}

var _ cache.DoneChecker = (*scopedDoneChecker)(nil)

func (c *scopedDoneChecker) Name() string {
	return fmt.Sprintf("scopedSecretInformer(%d informers)", len(c.checkers))
}

func (c *scopedDoneChecker) Done() <-chan struct{} {
	c.once.Do(func() {
		c.done = make(chan struct{})
		go func() {
			for _, checker := range c.checkers {
				<-checker.Done()
			}
			close(c.done)
		}()
	})
	return c.done
}

// sortedKeys gives the fan-out List a deterministic order.
func sortedKeys(m map[string]corev1listers.SecretNamespaceLister) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// operandSyncerCoreV1 presents the operand ConfigMap and Secret informers
// as the core/v1 informer group version the resource syncer consumes. The
// nil embedded interface keeps every other resource method compilable;
// calling one panics — the resource syncer requests exactly ConfigMaps and
// Secrets, and nothing else may be requested from the operand namespace
// without an explicit scoping decision (fail loudly rather than silently
// widening to a namespace-wide informer).
type operandSyncerCoreV1 struct {
	corev1informers.Interface

	configMaps corev1informers.TypedConfigMapInformer
	secrets    corev1informers.TypedSecretInformer
}

func (f *operandSyncerCoreV1) ConfigMaps() corev1informers.TypedConfigMapInformer {
	return f.configMaps
}
func (f *operandSyncerCoreV1) Secrets() corev1informers.TypedSecretInformer { return f.secrets }

// operandCoreGroupFacade presents the syncer's core/v1 facade as the core
// informer group (Core().V1()) of the factory shim below.
type operandCoreGroupFacade struct {
	coreinformers.Interface

	v1 corev1informers.Interface
}

func (f *operandCoreGroupFacade) V1() corev1informers.Interface { return f.v1 }

// operandSyncerFactory adapts the operand informers to the
// informers.SharedInformerFactory the resource syncer's
// KubeInformersForNamespaces requires for the operand namespace. The
// resource syncer requests exactly ConfigMaps and Secrets from it; every
// other group method panics through the nil embedded interface.
//
// Start is a no-op: the underlying informers are shared with the
// operator's own informers and started once by the operator's informer
// start list (a shared informer must not be run twice).
type operandSyncerFactory struct {
	informers.SharedInformerFactory

	core       *operandCoreGroupFacade
	toSync     []cache.SharedIndexInformer
	syncedType reflect.Type
}

var _ informers.SharedInformerFactory = (*operandSyncerFactory)(nil)

func (f *operandSyncerFactory) Core() coreinformers.Interface { return f.core }

func (f *operandSyncerFactory) Start(stopCh <-chan struct{}) {
	// no-op: see the type comment
}

func (f *operandSyncerFactory) WaitForCacheSync(stopCh <-chan struct{}) map[reflect.Type]bool {
	synced := map[reflect.Type]bool{}
	if !cache.WaitForCacheSync(stopCh, f.toSyncHasAllSynced) {
		synced[f.syncedType] = false
		return synced
	}
	synced[f.syncedType] = true
	return synced
}

func (f *operandSyncerFactory) toSyncHasAllSynced() bool {
	for _, informer := range f.toSync {
		if !informer.HasSynced() {
			return false
		}
	}
	return true
}

// informerStartFunc adapts a start function to the informer-starter shape
// the RunOperator start list consumes.
type informerStartFunc func(stopCh <-chan struct{})

func (f informerStartFunc) Start(stopCh <-chan struct{}) { f(stopCh) }

// dualOperandInformers is the deployment-side operand informer set for
// dual-API mode (see the file comment).
type dualOperandInformers struct {
	secrets         corev1informers.SecretInformer
	configMaps      corev1informers.ConfigMapInformer
	services        corev1informers.ServiceInformer
	deployments     appsv1informers.DeploymentInformer
	replicaSets     appsv1informers.ReplicaSetInformer
	pdbs            policyv1informers.PodDisruptionBudgetInformer
	serviceAccounts corev1informers.ServiceAccountInformer // nil in placement mode
	routes          routeinformersv1.RouteInformer
	// syncerFactory presents the operand namespace to the resource syncer
	// (sharing these informers; its Start is a no-op).
	syncerFactory informers.SharedInformerFactory
	// start starts every underlying informer factory exactly once.
	start func(stopCh <-chan struct{})
}

// newDualModeOperandInformers builds the operand informers for dual-API
// mode: standard namespace-scoped factories for every non-secret type the
// operator consumes (ConfigMaps — including the guest-chosen logo and OIDC
// CA copies — Services, Deployments, PodDisruptionBudgets, Routes, and
// ServiceAccounts outside placement mode), and the name-scoped composite
// for the secrets (see the file comment).
//
// routesClient must be the JSON route client: the deployment cluster may
// serve Routes as a CRD (non-OpenShift management clusters), and
// CRD-backed endpoints cannot decode protobuf request bodies.
func newDualModeOperandInformers(deployKubeClient kubernetes.Interface, routesClient routeclient.Interface, placementOpts *placement.Options) *dualOperandInformers {
	servingCertSecret := api.ConsoleServingCertName
	if placement.Enabled(placementOpts) {
		servingCertSecret = placementOpts.ServingCertSecretName
	}

	// Secrets: the operand OAuth client secret, the session secret, the
	// platform console serving-cert secret and the FIXED targets of the
	// guest custom-cert carries (staged and
	// effective — see customcert.go) — every secret the operator reads or
	// watches in the operand namespace, all by fixed name (see the file
	// comment). The platform downloads secret is not among them: it mounts
	// by name into the downloads sidecar and nothing reads it.
	secrets, secretFactories := newOperandSecretInformer(deployKubeClient, api.OperandNamespace(), resync,
		deploymentsub.ConsoleOauthConfigName, api.SessionSecretName, servingCertSecret,
		placement.CustomCertSecretName, placement.DownloadsCustomCertSecretName,
		placement.CustomCertStagedSecretName, placement.DownloadsCustomCertStagedSecretName)

	kubeFactory := informers.NewSharedInformerFactoryWithOptions(
		deployKubeClient, resync, informers.WithNamespace(api.OperandNamespace()))
	routeFactory := routesinformers.NewSharedInformerFactoryWithOptions(
		routesClient, resync, routesinformers.WithNamespace(api.OperandNamespace()))

	// ServiceAccounts: only in plain dual mode — the operand SA controllers
	// are skipped in placement mode (pods run on the namespace default SA).
	var serviceAccounts corev1informers.ServiceAccountInformer
	if !placement.Enabled(placementOpts) {
		serviceAccounts = kubeFactory.Core().V1().ServiceAccounts()
		serviceAccounts.Informer()
	}

	configMaps := kubeFactory.Core().V1().ConfigMaps()
	services := kubeFactory.Core().V1().Services()
	deployments := kubeFactory.Apps().V1().Deployments()
	// ReplicaSets: the placement route controller attributes ready pods to
	// pod templates (the custom-route creation-timing gate). Placement
	// only — plain dual mode never consumes it and its example Role does
	// not grant the permission, so an unconditional informer would recur
	// forbidden logs there.
	var replicaSets appsv1informers.ReplicaSetInformer
	if placement.Enabled(placementOpts) {
		replicaSets = kubeFactory.Apps().V1().ReplicaSets()
		replicaSets.Informer()
	}
	pdbs := kubeFactory.Policy().V1().PodDisruptionBudgets()
	routes := routeFactory.Route().V1().Routes()
	// register every informer with its factory (Informer() does the
	// registration; the typed accessors above alone do not), so the
	// factory Start below runs them all regardless of which controllers
	// end up consuming them
	configMaps.Informer()
	services.Informer()
	deployments.Informer()
	pdbs.Informer()
	routes.Informer()

	return &dualOperandInformers{
		secrets:         secrets,
		configMaps:      configMaps,
		services:        services,
		deployments:     deployments,
		replicaSets:     replicaSets,
		pdbs:            pdbs,
		serviceAccounts: serviceAccounts,
		routes:          routes,
		syncerFactory: &operandSyncerFactory{
			core: &operandCoreGroupFacade{v1: &operandSyncerCoreV1{
				configMaps: configMaps,
				secrets:    secrets,
			}},
			toSync: []cache.SharedIndexInformer{
				configMaps.Informer(), secrets.Informer(),
			},
			syncedType: reflect.TypeOf((*operandSyncerFactory)(nil)),
		},
		start: func(stopCh <-chan struct{}) {
			kubeFactory.Start(stopCh)
			routeFactory.Start(stopCh)
			for _, factory := range secretFactories {
				factory.Start(stopCh)
			}
		},
	}
}
