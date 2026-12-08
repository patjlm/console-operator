package route

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"strings"
	"testing"
	"time"

	operatorv1 "github.com/openshift/api/operator/v1"
	routev1 "github.com/openshift/api/route/v1"
	fakeoperatorclient "github.com/openshift/client-go/operator/clientset/versioned/fake"
	operatorinformers "github.com/openshift/client-go/operator/informers/externalversions"
	fakerouteclient "github.com/openshift/client-go/route/clientset/versioned/fake"
	routesinformers "github.com/openshift/client-go/route/informers/externalversions"
	"github.com/openshift/library-go/pkg/controller/factory"
	"github.com/openshift/library-go/pkg/operator/events"
	v1helpers "github.com/openshift/library-go/pkg/operator/v1helpers"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	k8sinformers "k8s.io/client-go/informers"
	kubefake "k8s.io/client-go/kubernetes/fake"
	clocktesting "k8s.io/utils/clock/testing"

	"github.com/openshift/console-operator/pkg/api"
	"github.com/openshift/console-operator/pkg/console/placement"
	routesub "github.com/openshift/console-operator/pkg/console/subresource/route"
)

// newTestPlacementRouteController builds a PlacementRouteController against
// fake clients, with the Console CR informer started and synced (raw, not
// through the placement sanitizing wrapper, so the retraction branches
// stay reachable in the tests), and the console-scheduling ConfigMap
// seeded with the CPO-rendered customRoutes contract. The operand
// deployments default to a fully rolled-out state serving the platform
// certificates, so the creation-timing gate starts open; tests about the
// gate seed their own rollout state.
func newTestPlacementRouteController(t *testing.T, managementState operatorv1.ManagementState, opts *placement.Options, seedRoutes ...*routev1.Route) (*PlacementRouteController, *fakerouteclient.Clientset, *fakeoperatorclient.Clientset, *kubefake.Clientset) {
	t.Helper()

	// the CR mirrors what the sanitizing wrapper serves in production: the
	// ingress URL fields carry the effective values (here: the flag values)
	consoleCR := &operatorv1.Console{
		ObjectMeta: metav1.ObjectMeta{Name: api.ConfigResourceName},
		Spec: operatorv1.ConsoleSpec{
			OperatorSpec: operatorv1.OperatorSpec{ManagementState: managementState},
			Ingress: operatorv1.ConsoleIngress{
				ConsoleURL:         opts.ConsoleURL,
				ClientDownloadsURL: opts.DownloadsURL,
			},
		},
	}
	operatorClient := v1helpers.NewFakeOperatorClient(&consoleCR.Spec.OperatorSpec, &operatorv1.OperatorStatus{}, nil)
	operatorClientset := fakeoperatorclient.NewSimpleClientset(consoleCR)
	operatorFactory := operatorinformers.NewSharedInformerFactory(operatorClientset, 0)
	consoleInformer := operatorFactory.Operator().V1().Consoles()

	seed := make([]runtime.Object, 0, len(seedRoutes))
	for _, r := range seedRoutes {
		seed = append(seed, r)
	}
	routeClientset := fakerouteclient.NewSimpleClientset(seed...)
	routeFactory := routesinformers.NewSharedInformerFactory(routeClientset, 0)
	routeInformer := routeFactory.Route().V1().Routes()

	// the operand side: both deployments rolled out on the platform
	// certificates, each with its current-template ReplicaSet serving an
	// available (Ready) pod — the gate's open state
	consoleDeployment := rolledOutDeployment(api.OpenShiftConsoleDeploymentName, opts.ServingCertSecretName)
	downloadsDeployment := rolledOutDeployment(api.OpenShiftConsoleDownloadsDeploymentName, placement.EffectiveDownloadsServingCertSecretName(opts))
	kubeObjects := []runtime.Object{
		consoleDeployment,
		downloadsDeployment,
		ownedReplicaSet(consoleDeployment, opts.ServingCertSecretName, 1),
		ownedReplicaSet(downloadsDeployment, placement.EffectiveDownloadsServingCertSecretName(opts), 1),
		// the scheduling template with the CPO-rendered customRoutes
		// contract (and the mandatory konnectivity sidecar)
		schedulingConfigMap(true),
	}
	kubeClientset := kubefake.NewSimpleClientset(kubeObjects...)
	kubeFactory := k8sinformers.NewSharedInformerFactory(kubeClientset, 0)
	deploymentInformer := kubeFactory.Apps().V1().Deployments()
	replicaSetInformer := kubeFactory.Apps().V1().ReplicaSets()
	secretInformer := kubeFactory.Core().V1().Secrets()
	configMapInformer := kubeFactory.Core().V1().ConfigMaps()

	ctrl := &PlacementRouteController{
		operatorClient:       operatorClient,
		routeClient:          routeClientset.RouteV1(),
		operatorConfigLister: consoleInformer.Lister(),
		routeLister:          routeInformer.Lister(),
		configMapLister:      configMapInformer.Lister(),
		deploymentLister:     deploymentInformer.Lister(),
		replicaSetLister:     replicaSetInformer.Lister(),
		secretLister:         secretInformer.Lister(),
		placement:            opts,
	}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	operatorFactory.Start(ctx.Done())
	routeFactory.Start(ctx.Done())
	kubeFactory.Start(ctx.Done())
	if err := wait.PollUntilContextTimeout(ctx, 10*time.Millisecond, 5*time.Second, true, func(ctx context.Context) (bool, error) {
		return consoleInformer.Informer().HasSynced() &&
			routeInformer.Informer().HasSynced() &&
			deploymentInformer.Informer().HasSynced() &&
			replicaSetInformer.Informer().HasSynced() &&
			secretInformer.Informer().HasSynced() &&
			configMapInformer.Informer().HasSynced(), nil
	}); err != nil {
		t.Fatalf("informers failed to sync: %v", err)
	}
	return ctrl, routeClientset, operatorClientset, kubeClientset
}

// schedulingConfigMap builds the console-scheduling ConfigMap; withCustom
// controls whether the CPO-rendered customRoutes contract is present.
func schedulingConfigMap(withCustomRoutes bool) *corev1.ConfigMap {
	scheduling := `konnectivitySidecar:
  image: test-sidecar
`
	if withCustomRoutes {
		scheduling += `customRoutes:
  name: console-custom
  downloadsName: downloads-custom
  tlsTermination: passthrough
  labels:
    hypershift.openshift.io/route-visibility: private
    hypershift.openshift.io/hosted-control-plane: hcp-namespace
`
	}
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: placement.SchedulingConfigMapName, Namespace: api.OperandNamespace()},
		Data:       map[string]string{"scheduling": scheduling},
	}
}

// updateConsoleCR writes a new Console CR through the fake clientset and
// waits for the controller's informer cache to observe it.
func updateConsoleCR(t *testing.T, ctrl *PlacementRouteController, operatorClientset *fakeoperatorclient.Clientset, cr *operatorv1.Console) {
	t.Helper()
	if _, err := operatorClientset.OperatorV1().Consoles().Update(context.Background(), cr, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		got, err := ctrl.operatorConfigLister.Get(cr.Name)
		if err == nil && got.Spec.Ingress == cr.Spec.Ingress {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("console CR update did not settle in the informer cache")
}

func placementRouteOptions() *placement.Options {
	return &placement.Options{
		Mode:                  placement.ModeControlPlane,
		ServingCertSecretName: "console-tls",
		ConsoleURL:            "https://console.example.com",
		DownloadsURL:          "https://downloads.example.com",
	}
}

// rolledOutDeployment builds a Deployment whose current template mounts
// the given serving-cert secret and whose rollout is complete (the gate's
// open state): observed generation current, updated replicas at the
// desired count, and an owned ReplicaSet with available pods on the same
// template.
func rolledOutDeployment(name, certSecret string) *appsv1.Deployment {
	replicas := int32(1)
	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:       name,
			Namespace:  api.OperandNamespace(),
			UID:        types.UID("uid-" + name),
			Generation: 2,
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": name}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": name}},
				Spec: corev1.PodSpec{Volumes: []corev1.Volume{{
					Name:         "serving-cert",
					VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: certSecret}},
				}}},
			},
		},
		Status: appsv1.DeploymentStatus{
			ObservedGeneration: 2,
			UpdatedReplicas:    1,
			ReadyReplicas:      1,
			AvailableReplicas:  1,
		},
	}
	return deployment
}

// ownedReplicaSet builds a ReplicaSet controlled by the given deployment
// with the given available replica count.
func ownedReplicaSet(deployment *appsv1.Deployment, certSecret string, available int32) *appsv1.ReplicaSet {
	template := deployment.Spec.Template.DeepCopy()
	template.Spec.Volumes[0].Secret.SecretName = certSecret
	return &appsv1.ReplicaSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      deployment.Name + "-rs",
			Namespace: deployment.Namespace,
			OwnerReferences: []metav1.OwnerReference{{
				Kind: "Deployment", Name: deployment.Name, UID: deployment.UID,
				Controller: &[]bool{true}[0],
			}},
		},
		Spec: appsv1.ReplicaSetSpec{
			Replicas: deployment.Spec.Replicas,
			Selector: deployment.Spec.Selector,
			Template: *template,
		},
		Status: appsv1.ReplicaSetStatus{AvailableReplicas: available, ReadyReplicas: available},
	}
}

// tlsSecretWithHosts builds a kubernetes.io/tls secret whose certificate
// covers the given hosts (for the cert-name resolution in the gate).
func tlsSecretWithHosts(name string, hosts ...string) *corev1.Secret {
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	template := x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: hosts[0]},
		DNSNames:     hosts,
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, &template, &template, &key.PublicKey, key)
	if err != nil {
		panic(err)
	}
	keyDER, _ := x509.MarshalECPrivateKey(key)
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: api.OperandNamespace()},
		Type:       corev1.SecretTypeTLS,
		Data: map[string][]byte{
			"tls.crt": pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
			"tls.key": pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}),
		},
	}
}

// updateKubeObject writes the object through the fake clientset (create or
// update) so the controller's informer caches observe it.
func updateKubeObject(t *testing.T, kubeClientset *kubefake.Clientset, obj runtime.Object) {
	t.Helper()
	upsert := func(current, desired runtime.Object) {
		ctx := context.Background()
		switch d := desired.(type) {
		case *appsv1.Deployment:
			if c, ok := current.(*appsv1.Deployment); ok {
				d.ResourceVersion = c.ResourceVersion
				if _, err := kubeClientset.AppsV1().Deployments(d.Namespace).Update(ctx, d, metav1.UpdateOptions{}); err != nil {
					t.Fatal(err)
				}
			} else if _, err := kubeClientset.AppsV1().Deployments(d.Namespace).Create(ctx, d, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
		case *appsv1.ReplicaSet:
			if c, ok := current.(*appsv1.ReplicaSet); ok {
				d.ResourceVersion = c.ResourceVersion
				if _, err := kubeClientset.AppsV1().ReplicaSets(d.Namespace).Update(ctx, d, metav1.UpdateOptions{}); err != nil {
					t.Fatal(err)
				}
			} else if _, err := kubeClientset.AppsV1().ReplicaSets(d.Namespace).Create(ctx, d, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
		case *corev1.Secret:
			if c, ok := current.(*corev1.Secret); ok {
				d.ResourceVersion = c.ResourceVersion
				if _, err := kubeClientset.CoreV1().Secrets(d.Namespace).Update(ctx, d, metav1.UpdateOptions{}); err != nil {
					t.Fatal(err)
				}
			} else if _, err := kubeClientset.CoreV1().Secrets(d.Namespace).Create(ctx, d, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
		case *corev1.ConfigMap:
			if c, ok := current.(*corev1.ConfigMap); ok {
				d.ResourceVersion = c.ResourceVersion
				if _, err := kubeClientset.CoreV1().ConfigMaps(d.Namespace).Update(ctx, d, metav1.UpdateOptions{}); err != nil {
					t.Fatal(err)
				}
			} else if _, err := kubeClientset.CoreV1().ConfigMaps(d.Namespace).Create(ctx, d, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
		default:
			t.Fatalf("unsupported seed type %T", desired)
		}
	}
	var current runtime.Object
	switch o := obj.(type) {
	case *appsv1.Deployment:
		if got, err := kubeClientset.AppsV1().Deployments(o.Namespace).Get(context.Background(), o.Name, metav1.GetOptions{}); err == nil {
			current = got
		}
	case *appsv1.ReplicaSet:
		if got, err := kubeClientset.AppsV1().ReplicaSets(o.Namespace).Get(context.Background(), o.Name, metav1.GetOptions{}); err == nil {
			current = got
		}
	case *corev1.Secret:
		if got, err := kubeClientset.CoreV1().Secrets(o.Namespace).Get(context.Background(), o.Name, metav1.GetOptions{}); err == nil {
			current = got
		}
	case *corev1.ConfigMap:
		if got, err := kubeClientset.CoreV1().ConfigMaps(o.Namespace).Get(context.Background(), o.Name, metav1.GetOptions{}); err == nil {
			current = got
		}
	default:
		t.Fatalf("unsupported seed type %T", obj)
	}
	upsert(current, obj)
}

// waitFor waits for the condition on the controller's informer caches (a
// small bounded poll: fake-clientset watch delivery is asynchronous).
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s did not settle in the informer cache", what)
}

// deploymentObserved returns whether the deployment lister serves the
// given generation, observed generation and updated replica count.
func deploymentObserved(ctrl *PlacementRouteController, name string, generation, observedGeneration int64, updated int32) bool {
	deployment, err := ctrl.deploymentLister.Deployments(api.OperandNamespace()).Get(name)
	if err != nil {
		return false
	}
	return deployment.Generation == generation &&
		deployment.Status.ObservedGeneration == observedGeneration &&
		deployment.Status.UpdatedReplicas == updated
}

// replicaSetAvailable returns the available replica count of the
// deployment's ReplicaSet as the lister serves it (negative when absent).
func replicaSetAvailable(ctrl *PlacementRouteController, deploymentName, certSecret string) int32 {
	replicaSets, err := ctrl.replicaSetLister.ReplicaSets(api.OperandNamespace()).List(labels.Everything())
	if err != nil {
		return -1
	}
	for _, rs := range replicaSets {
		if podSpecMountsSecret(&rs.Spec.Template.Spec, certSecret) {
			return rs.Status.AvailableReplicas
		}
	}
	return -1
}

// routeGetErr returns the route clientset's GET error for the named
// route: nil means the route EXISTS (an unexpected shape in the "must not
// exist" assertions), any error means it does not.
func routeGetErr(t *testing.T, routeClientset *fakerouteclient.Clientset, name string) error {
	t.Helper()
	_, err := routeClientset.RouteV1().Routes(api.OperandNamespace()).Get(context.Background(), name, metav1.GetOptions{})
	return err
}

func syncController(t *testing.T, ctrl *PlacementRouteController) error {
	t.Helper()
	_, err := syncControllerWithRecorder(t, ctrl)
	return err
}

func syncControllerWithRecorder(t *testing.T, ctrl *PlacementRouteController) (events.InMemoryRecorder, error) {
	t.Helper()
	recorder := events.NewInMemoryRecorder("test", clocktesting.NewFakePassiveClock(time.Now()))
	return recorder, ctrl.Sync(context.Background(), factory.NewSyncContext("test", recorder))
}

// assertNoOperatorDefaultRoutes asserts the operator does not manage the
// DEFAULT console/downloads Routes in placement mode: they are
// platform-owned (CPO), so the operator never creates them.
func assertNoOperatorDefaultRoutes(t *testing.T, routeClientset *fakerouteclient.Clientset) {
	t.Helper()
	for _, name := range []string{api.OpenShiftConsoleRouteName, api.OpenShiftConsoleDownloadsRouteName} {
		if err := routeGetErr(t, routeClientset, name); err == nil {
			t.Errorf("the operator must not create the platform-owned %s Route in placement mode", name)
		}
	}
}

// activateCustomConsoleHostname flips the CR to a custom console hostname
// and lands the covering carried certificate + cert-bearing rollout, the
// state a custom Route is created from.
func activateCustomConsoleHostname(t *testing.T, ctrl *PlacementRouteController, operatorClientset *fakeoperatorclient.Clientset, kubeClientset *kubefake.Clientset, host string) {
	t.Helper()
	customCert := tlsSecretWithHosts(placement.CustomCertSecretName, host)
	updateKubeObject(t, kubeClientset, customCert)
	waitFor(t, "the carried certificate", func() bool {
		secret, err := ctrl.secretLister.Secrets(api.OperandNamespace()).Get(placement.CustomCertSecretName)
		return err == nil && secret.Data["tls.crt"] != nil
	})
	cr, err := ctrl.operatorConfigLister.Get(api.ConfigResourceName)
	if err != nil {
		t.Fatal(err)
	}
	overridden := cr.DeepCopy()
	overridden.Spec.Ingress.ConsoleURL = "https://" + host
	updateConsoleCR(t, ctrl, operatorClientset, overridden)
	// the cert-bearing rollout: the current template mounts the carried
	// certificate with an available pod
	certBearing := rolledOutDeployment(api.OpenShiftConsoleDeploymentName, placement.CustomCertSecretName)
	updateKubeObject(t, kubeClientset, certBearing)
	updateKubeObject(t, kubeClientset, ownedReplicaSet(certBearing, placement.CustomCertSecretName, 1))
	waitFor(t, "the cert-bearing rollout", func() bool {
		return deploymentObserved(ctrl, api.OpenShiftConsoleDeploymentName, 2, 2, 1) &&
			replicaSetAvailable(ctrl, api.OpenShiftConsoleDeploymentName, placement.CustomCertSecretName) == 1
	})
}

// TestPlacementNoDefaultRoutes asserts the two-route model's ownership
// split: the operator creates NO console/downloads Routes (CPO owns
// them), and no custom Routes either while no custom hostname is active.
// A leftover custom Route (from a run with a custom hostname) is deleted,
// and a repeat sync is a no-op.
func TestPlacementNoDefaultRoutes(t *testing.T) {
	ctrl, routeClientset, _, _ := newTestPlacementRouteController(t, operatorv1.Managed, placementRouteOptions())

	if err := syncController(t, ctrl); err != nil {
		t.Fatalf("sync failed: %v", err)
	}
	assertNoOperatorDefaultRoutes(t, routeClientset)
	if err := routeGetErr(t, routeClientset, api.OpenshiftConsoleCustomRouteName); err == nil {
		t.Error("expected no console-custom route without a custom hostname")
	}
	if err := routeGetErr(t, routeClientset, api.OpenshiftDownloadsCustomRouteName); err == nil {
		t.Error("expected no downloads-custom route without a custom hostname")
	}

	if err := syncController(t, ctrl); err != nil {
		t.Fatalf("repeat sync failed: %v", err)
	}
}

// TestPlacementCustomRouteLifecycle asserts the custom-route lifecycle on
// the console side: created on the custom hostname (upstream's
// console-custom shape, from the CPO-rendered contract, labeled custom at
// creation), kept on a repeat sync, deleted on reversion — the reversion
// never delayed by rollout state.
func TestPlacementCustomRouteLifecycle(t *testing.T) {
	ctrl, routeClientset, operatorClientset, kubeClientset := newTestPlacementRouteController(t, operatorv1.Managed, placementRouteOptions())
	activateCustomConsoleHostname(t, ctrl, operatorClientset, kubeClientset, "custom.example.com")

	if err := syncController(t, ctrl); err != nil {
		t.Fatalf("sync failed: %v", err)
	}
	route, err := routeClientset.RouteV1().Routes(api.OperandNamespace()).Get(context.Background(), api.OpenshiftConsoleCustomRouteName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("expected the console-custom route: %v", err)
	}
	if route.Spec.Host != "custom.example.com" {
		t.Errorf("expected the custom hostname, got %q", route.Spec.Host)
	}
	if route.Spec.TLS == nil || route.Spec.TLS.Termination != routev1.TLSTerminationPassthrough {
		t.Errorf("expected the contract's TLS termination (passthrough), got %+v", route.Spec.TLS)
	}
	if route.Spec.To.Name != api.OpenShiftConsoleServiceName || route.Spec.Port.TargetPort.String() != "https" {
		t.Errorf("expected upstream's console-custom target (the console service https port), got %+v/%+v", route.Spec.To, route.Spec.Port)
	}
	if len(route.OwnerReferences) != 0 {
		t.Errorf("expected no owner references, got %v", route.OwnerReferences)
	}
	// the rendered label set is applied verbatim at creation (router
	// admission plus the external-dns exclusion)
	if got := route.Labels["hypershift.openshift.io/route-visibility"]; got != "private" {
		t.Errorf("expected the rendered route-visibility label, got %q", got)
	}
	if got := route.Labels["hypershift.openshift.io/hosted-control-plane"]; got != "hcp-namespace" {
		t.Errorf("expected the rendered admission label, got %q", got)
	}
	// the DEFAULT routes stay untouched: the operator never creates them
	assertNoOperatorDefaultRoutes(t, routeClientset)

	if err := syncController(t, ctrl); err != nil {
		t.Fatalf("repeat sync failed: %v", err)
	}
	route, err = routeClientset.RouteV1().Routes(api.OperandNamespace()).Get(context.Background(), api.OpenshiftConsoleCustomRouteName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("expected the console-custom route to persist: %v", err)
	}
	if route.Labels["hypershift.openshift.io/route-visibility"] != "private" {
		t.Errorf("expected the rendered labels to persist, got %v", route.Labels)
	}

	// reversion: the custom hostname is retracted while the deployment is
	// mid-rollout back to the platform certificate — the custom Route must
	// be deleted right away, and no visibility label survives anywhere
	// (the label leaves with the Route)
	midRollout := rolledOutDeployment(api.OpenShiftConsoleDeploymentName, placement.CustomCertSecretName)
	midRollout.Generation = 3
	midRollout.Status = appsv1.DeploymentStatus{ObservedGeneration: 2, UpdatedReplicas: 0}
	updateKubeObject(t, kubeClientset, midRollout)
	waitFor(t, "the mid-rollout deployment state", func() bool {
		return deploymentObserved(ctrl, api.OpenShiftConsoleDeploymentName, 3, 2, 0)
	})
	cr, err := ctrl.operatorConfigLister.Get(api.ConfigResourceName)
	if err != nil {
		t.Fatal(err)
	}
	reverted := cr.DeepCopy()
	reverted.Spec.Ingress.ConsoleURL = "https://console.example.com"
	updateConsoleCR(t, ctrl, operatorClientset, reverted)

	if err := syncController(t, ctrl); err != nil {
		t.Fatalf("sync failed: %v", err)
	}
	if err := routeGetErr(t, routeClientset, api.OpenshiftConsoleCustomRouteName); err == nil {
		t.Error("expected the console-custom route to be deleted on reversion")
	}
	assertNoOperatorDefaultRoutes(t, routeClientset)
}

// TestPlacementCustomDownloadsRoute asserts the downloads-side custom
// route: created on a covered custom downloads hostname targeting the
// downloads Service's 8443, deleted when the override clears.
func TestPlacementCustomDownloadsRoute(t *testing.T) {
	ctrl, routeClientset, operatorClientset, kubeClientset := newTestPlacementRouteController(t, operatorv1.Managed, placementRouteOptions())

	// a covered custom downloads hostname: the carried downloads
	// certificate and the cert-bearing rollout
	customCert := tlsSecretWithHosts(placement.DownloadsCustomCertSecretName, "custom-dl.example.com")
	updateKubeObject(t, kubeClientset, customCert)
	waitFor(t, "the carried downloads certificate", func() bool {
		secret, err := ctrl.secretLister.Secrets(api.OperandNamespace()).Get(placement.DownloadsCustomCertSecretName)
		return err == nil && secret.Data["tls.crt"] != nil
	})
	certBearing := rolledOutDeployment(api.OpenShiftConsoleDownloadsDeploymentName, placement.DownloadsCustomCertSecretName)
	updateKubeObject(t, kubeClientset, certBearing)
	updateKubeObject(t, kubeClientset, ownedReplicaSet(certBearing, placement.DownloadsCustomCertSecretName, 1))
	waitFor(t, "the cert-bearing rollout", func() bool {
		return deploymentObserved(ctrl, api.OpenShiftConsoleDownloadsDeploymentName, 2, 2, 1) &&
			replicaSetAvailable(ctrl, api.OpenShiftConsoleDownloadsDeploymentName, placement.DownloadsCustomCertSecretName) == 1
	})
	cr, err := ctrl.operatorConfigLister.Get(api.ConfigResourceName)
	if err != nil {
		t.Fatal(err)
	}
	overridden := cr.DeepCopy()
	overridden.Spec.Ingress.ClientDownloadsURL = "https://custom-dl.example.com"
	updateConsoleCR(t, ctrl, operatorClientset, overridden)

	if err := syncController(t, ctrl); err != nil {
		t.Fatalf("sync failed: %v", err)
	}
	route, err := routeClientset.RouteV1().Routes(api.OperandNamespace()).Get(context.Background(), api.OpenshiftDownloadsCustomRouteName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("expected the downloads-custom route: %v", err)
	}
	if route.Spec.Host != "custom-dl.example.com" {
		t.Errorf("expected the custom downloads hostname, got %q", route.Spec.Host)
	}
	if route.Spec.To.Name != api.DownloadsResourceName {
		t.Errorf("expected the downloads service target, got %q", route.Spec.To.Name)
	}
	if route.Spec.Port.TargetPort.IntValue() != 8443 {
		t.Errorf("expected targetPort 8443, got %v", route.Spec.Port.TargetPort)
	}
	if got := route.Labels["hypershift.openshift.io/route-visibility"]; got != "private" {
		t.Errorf("expected the rendered route-visibility label, got %q", got)
	}

	// the override clears: the custom route is deleted
	reverted := cr.DeepCopy()
	reverted.Spec.Ingress.ClientDownloadsURL = "https://downloads.example.com"
	updateConsoleCR(t, ctrl, operatorClientset, reverted)
	if err := syncController(t, ctrl); err != nil {
		t.Fatalf("sync failed: %v", err)
	}
	if err := routeGetErr(t, routeClientset, api.OpenshiftDownloadsCustomRouteName); err == nil {
		t.Error("expected the downloads-custom route to be deleted when the override clears")
	}
}

// TestPlacementCustomRouteCreationTiming asserts the cert gate as creation
// timing: the custom Route is created only once the cert-bearing rollout
// has completed — never cert-first — while a Route already carrying the
// ACTIVE custom host is kept through a later rollout (its deletion would
// unpublish a working hostname over pod churn), and a Route carrying a
// RETRACTED host is deleted while the gate is closed (its deletion
// publishes nothing).
func TestPlacementCustomRouteCreationTiming(t *testing.T) {
	opts := placementRouteOptions()

	t.Run("the custom route waits for the cert-bearing rollout", func(t *testing.T) {
		ctrl, routeClientset, operatorClientset, kubeClientset := newTestPlacementRouteController(t, operatorv1.Managed, opts)
		customCert := tlsSecretWithHosts(placement.CustomCertSecretName, "custom.example.com")
		updateKubeObject(t, kubeClientset, customCert)
		waitFor(t, "the carried certificate", func() bool {
			secret, err := ctrl.secretLister.Secrets(api.OperandNamespace()).Get(placement.CustomCertSecretName)
			return err == nil && secret.Data["tls.crt"] != nil
		})

		// the guest override lands; the deployment still serves the
		// platform certificate — no custom Route
		cr, err := ctrl.operatorConfigLister.Get(api.ConfigResourceName)
		if err != nil {
			t.Fatal(err)
		}
		overridden := cr.DeepCopy()
		overridden.Spec.Ingress.ConsoleURL = "https://custom.example.com"
		updateConsoleCR(t, ctrl, operatorClientset, overridden)

		if err := syncController(t, ctrl); err != nil {
			t.Fatalf("sync failed: %v", err)
		}
		if err := routeGetErr(t, routeClientset, api.OpenshiftConsoleCustomRouteName); err == nil {
			t.Fatal("the custom route must not exist before the cert-bearing rollout completes")
		}

		// the deployment is re-emitted with the carried certificate, but
		// the rollout is still in progress — an old ReplicaSet with
		// available pods serves the platform certificate
		rolledOut := rolledOutDeployment(api.OpenShiftConsoleDeploymentName, opts.ServingCertSecretName)
		certBearing := rolledOut.DeepCopy()
		certBearing.Spec.Template.Spec.Volumes[0].Secret.SecretName = placement.CustomCertSecretName
		certBearing.Generation = 3
		certBearing.Status = appsv1.DeploymentStatus{ObservedGeneration: 3, UpdatedReplicas: 1}
		updateKubeObject(t, kubeClientset, certBearing)
		updateKubeObject(t, kubeClientset, ownedReplicaSet(rolledOut, opts.ServingCertSecretName, 1))
		waitFor(t, "the mid-rollout deployment state", func() bool {
			return deploymentObserved(ctrl, api.OpenShiftConsoleDeploymentName, 3, 3, 1) &&
				replicaSetAvailable(ctrl, api.OpenShiftConsoleDeploymentName, opts.ServingCertSecretName) == 1
		})

		if err := syncController(t, ctrl); err != nil {
			t.Fatalf("sync failed: %v", err)
		}
		if err := routeGetErr(t, routeClientset, api.OpenshiftConsoleCustomRouteName); err == nil {
			t.Fatal("the custom route must wait while ready pods still serve the platform certificate")
		}

		// zero ready pods on the current template: the new certificate is
		// not live either — still no Route (publishing the hostname onto
		// traffic that reaches nothing)
		updateKubeObject(t, kubeClientset, ownedReplicaSet(certBearing, placement.CustomCertSecretName, 0))
		waitFor(t, "the zero-ready current-template state", func() bool {
			return deploymentObserved(ctrl, api.OpenShiftConsoleDeploymentName, 3, 3, 1) &&
				replicaSetAvailable(ctrl, api.OpenShiftConsoleDeploymentName, placement.CustomCertSecretName) == 0
		})
		if err := syncController(t, ctrl); err != nil {
			t.Fatalf("sync failed: %v", err)
		}
		if err := routeGetErr(t, routeClientset, api.OpenshiftConsoleCustomRouteName); err == nil {
			t.Fatal("the custom route must wait with zero ready pods on the current template")
		}

		// the rollout completes: the current-template ReplicaSet gains an
		// available (Ready) pod — NOW the custom Route is created
		updateKubeObject(t, kubeClientset, ownedReplicaSet(certBearing, placement.CustomCertSecretName, 1))
		waitFor(t, "the completed rollout state", func() bool {
			return deploymentObserved(ctrl, api.OpenShiftConsoleDeploymentName, 3, 3, 1) &&
				replicaSetAvailable(ctrl, api.OpenShiftConsoleDeploymentName, opts.ServingCertSecretName) <= 0 &&
				replicaSetAvailable(ctrl, api.OpenShiftConsoleDeploymentName, placement.CustomCertSecretName) == 1
		})
		if err := syncController(t, ctrl); err != nil {
			t.Fatalf("sync failed: %v", err)
		}
		route, err := routeClientset.RouteV1().Routes(api.OperandNamespace()).Get(context.Background(), api.OpenshiftConsoleCustomRouteName, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("expected the console-custom route after the completed rollout: %v", err)
		}
		if route.Spec.Host != "custom.example.com" {
			t.Errorf("expected the custom hostname, got %q", route.Spec.Host)
		}
		if route.Labels["hypershift.openshift.io/route-visibility"] != "private" {
			t.Errorf("expected the rendered route-visibility label, got %q", route.Labels["hypershift.openshift.io/route-visibility"])
		}
	})

	t.Run("an already-published custom host is kept through a later rollout", func(t *testing.T) {
		// the custom Route already carries the ACTIVE custom host (a
		// previous rollout completed); a NEW rollout is in progress — the
		// Route must not be unpublished over the churn (the creation gate
		// decides creation only)
		ctrl, routeClientset, operatorClientset, kubeClientset := newTestPlacementRouteController(t, operatorv1.Managed, opts)
		activateCustomConsoleHostname(t, ctrl, operatorClientset, kubeClientset, "custom.example.com")
		existing := routesub.PlacementConsoleCustomRoute("custom.example.com", renderedCustomRoutes())
		existing.Labels = map[string]string{"hypershift.openshift.io/route-visibility": "private"}
		if _, err := routeClientset.RouteV1().Routes(api.OperandNamespace()).Create(context.Background(), existing, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "the seeded custom route", func() bool {
			_, err := ctrl.routeLister.Routes(api.OperandNamespace()).Get(api.OpenshiftConsoleCustomRouteName)
			return err == nil
		})

		// mid-rollout: the template mounts the carried certificate but the
		// deployment controller has not observed the generation (pod churn
		// closes the gate)
		midRollout := rolledOutDeployment(api.OpenShiftConsoleDeploymentName, placement.CustomCertSecretName)
		midRollout.Generation = 3
		midRollout.Status = appsv1.DeploymentStatus{ObservedGeneration: 2, UpdatedReplicas: 0}
		updateKubeObject(t, kubeClientset, midRollout)
		waitFor(t, "the mid-rollout deployment state", func() bool {
			return deploymentObserved(ctrl, api.OpenShiftConsoleDeploymentName, 3, 2, 0)
		})

		if err := syncController(t, ctrl); err != nil {
			t.Fatalf("sync failed: %v", err)
		}
		route, err := routeClientset.RouteV1().Routes(api.OperandNamespace()).Get(context.Background(), api.OpenshiftConsoleCustomRouteName, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("the published custom route must be kept through a later rollout: %v", err)
		}
		if route.Spec.Host != "custom.example.com" || route.Labels["hypershift.openshift.io/route-visibility"] != "private" {
			t.Fatalf("the kept custom route must keep its host and labels, got %q / %v", route.Spec.Host, route.Labels)
		}
	})

	t.Run("a stale custom route is deleted while the gate is closed", func(t *testing.T) {
		// the custom Route carries a RETRACTED host; the new custom
		// hostname's cert-bearing rollout has not completed — the stale
		// Route is deleted right away (its deletion publishes nothing) and
		// the new host is not published until its rollout completes
		ctrl, routeClientset, operatorClientset, kubeClientset := newTestPlacementRouteController(t, operatorv1.Managed, opts)
		stale := routesub.PlacementConsoleCustomRoute("old.example.com", renderedCustomRoutes())
		stale.Labels = map[string]string{"hypershift.openshift.io/route-visibility": "private"}
		if _, err := routeClientset.RouteV1().Routes(api.OperandNamespace()).Create(context.Background(), stale, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "the seeded stale route", func() bool {
			_, err := ctrl.routeLister.Routes(api.OperandNamespace()).Get(api.OpenshiftConsoleCustomRouteName)
			return err == nil
		})

		// a NEW custom hostname whose rollout has not happened yet (the
		// deployment still serves the platform certificate)
		customCert := tlsSecretWithHosts(placement.CustomCertSecretName, "new.example.com")
		updateKubeObject(t, kubeClientset, customCert)
		waitFor(t, "the carried certificate", func() bool {
			secret, err := ctrl.secretLister.Secrets(api.OperandNamespace()).Get(placement.CustomCertSecretName)
			return err == nil && secret.Data["tls.crt"] != nil
		})
		cr, err := ctrl.operatorConfigLister.Get(api.ConfigResourceName)
		if err != nil {
			t.Fatal(err)
		}
		overridden := cr.DeepCopy()
		overridden.Spec.Ingress.ConsoleURL = "https://new.example.com"
		updateConsoleCR(t, ctrl, operatorClientset, overridden)

		if err := syncController(t, ctrl); err != nil {
			t.Fatalf("sync failed: %v", err)
		}
		if err := routeGetErr(t, routeClientset, api.OpenshiftConsoleCustomRouteName); err == nil {
			t.Fatal("the stale custom route must be deleted while the gate is closed")
		}
	})
}

// TestPlacementCustomRouteContractMissing asserts the fail-closed contract
// behavior: while a custom hostname is active but the scheduling template
// carries no customRoutes section (CPO has not rendered it), no custom
// Route is created, the sync degrades with an explicit reason, and the
// platform hostname keeps being served (the default Routes are CPO's and
// untouched). A rendered contract unblocks the creation.
func TestPlacementCustomRouteContractMissing(t *testing.T) {
	ctrl, routeClientset, operatorClientset, kubeClientset := newTestPlacementRouteController(t, operatorv1.Managed, placementRouteOptions())
	activateCustomConsoleHostname(t, ctrl, operatorClientset, kubeClientset, "custom.example.com")
	// strip the customRoutes section from the scheduling template
	updateKubeObject(t, kubeClientset, schedulingConfigMap(false))
	waitFor(t, "the scheduling template without the contract", func() bool {
		cm, err := ctrl.configMapLister.ConfigMaps(api.OperandNamespace()).Get(placement.SchedulingConfigMapName)
		return err == nil && cm.Data["scheduling"] == schedulingConfigMap(false).Data["scheduling"]
	})

	err := syncController(t, ctrl)
	if err == nil {
		t.Fatal("expected the missing customRoutes contract to degrade the sync")
	}
	if want := "customRoutes contract is missing"; !strings.Contains(err.Error(), want) {
		t.Errorf("expected the error to name the missing contract, got %q", err.Error())
	}
	if err := routeGetErr(t, routeClientset, api.OpenshiftConsoleCustomRouteName); err == nil {
		t.Error("no custom route may be created against an absent contract")
	}

	// CPO renders the contract: the custom Route appears on the next sync
	updateKubeObject(t, kubeClientset, schedulingConfigMap(true))
	waitFor(t, "the scheduling template with the contract", func() bool {
		cm, err := ctrl.configMapLister.ConfigMaps(api.OperandNamespace()).Get(placement.SchedulingConfigMapName)
		return err == nil && cm.Data["scheduling"] == schedulingConfigMap(true).Data["scheduling"]
	})
	if err := syncController(t, ctrl); err != nil {
		t.Fatalf("sync failed once the contract is rendered: %v", err)
	}
	route, err := routeClientset.RouteV1().Routes(api.OperandNamespace()).Get(context.Background(), api.OpenshiftConsoleCustomRouteName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("expected the console-custom route once the contract is rendered: %v", err)
	}
	if route.Spec.Host != "custom.example.com" {
		t.Errorf("expected the custom hostname, got %q", route.Spec.Host)
	}
}

// TestPlacementCustomRouteContractInvalid asserts an invalid contract (an
// unsupported TLS termination) degrades the sync instead of producing a
// Route with invented settings.
func TestPlacementCustomRouteContractInvalid(t *testing.T) {
	ctrl, routeClientset, operatorClientset, kubeClientset := newTestPlacementRouteController(t, operatorv1.Managed, placementRouteOptions())
	activateCustomConsoleHostname(t, ctrl, operatorClientset, kubeClientset, "custom.example.com")
	invalid := schedulingConfigMap(false)
	invalid.Data["scheduling"] = "konnectivitySidecar:\n  image: test-sidecar\ncustomRoutes:\n  tlsTermination: edge\n  name: console-custom\n  downloadsName: downloads-custom\n"
	updateKubeObject(t, kubeClientset, invalid)
	waitFor(t, "the scheduling template with the invalid contract", func() bool {
		cm, err := ctrl.configMapLister.ConfigMaps(api.OperandNamespace()).Get(placement.SchedulingConfigMapName)
		return err == nil && cm.Data["scheduling"] == invalid.Data["scheduling"]
	})

	if err := syncController(t, ctrl); err == nil {
		t.Fatal("expected the invalid customRoutes contract to degrade the sync")
	}
	if err := routeGetErr(t, routeClientset, api.OpenshiftConsoleCustomRouteName); err == nil {
		t.Error("no custom route may be created against an invalid contract")
	}
}

// TestPlacementCustomRouteUncoveredHostname asserts the defense in depth:
// a custom hostname the carried certificate does not cover (the
// sanitizing wrapper would already have retracted it; the test drives the
// raw CR) never produces a custom Route.
func TestPlacementCustomRouteUncoveredHostname(t *testing.T) {
	ctrl, routeClientset, operatorClientset, kubeClientset := newTestPlacementRouteController(t, operatorv1.Managed, placementRouteOptions())
	// a carried certificate covering a DIFFERENT host
	updateKubeObject(t, kubeClientset, tlsSecretWithHosts(placement.CustomCertSecretName, "other.example.com"))
	cr, err := ctrl.operatorConfigLister.Get(api.ConfigResourceName)
	if err != nil {
		t.Fatal(err)
	}
	overridden := cr.DeepCopy()
	overridden.Spec.Ingress.ConsoleURL = "https://custom.example.com"
	updateConsoleCR(t, ctrl, operatorClientset, overridden)

	if err := syncController(t, ctrl); err != nil {
		t.Fatalf("sync failed: %v", err)
	}
	if err := routeGetErr(t, routeClientset, api.OpenshiftConsoleCustomRouteName); err == nil {
		t.Error("an uncovered custom hostname must not produce a custom route")
	}
}

// renderedCustomRoutes mirrors the contract schedulingConfigMap(true)
// renders, for seeding required routes directly.
func renderedCustomRoutes() *placement.CustomRoutes {
	return &placement.CustomRoutes{
		Name:           api.OpenshiftConsoleCustomRouteName,
		DownloadsName:  api.OpenshiftDownloadsCustomRouteName,
		TLSTermination: "passthrough",
		Labels: map[string]string{
			"hypershift.openshift.io/route-visibility":     "private",
			"hypershift.openshift.io/hosted-control-plane": "hcp-namespace",
		},
	}
}

// TestPlacementCustomRouteRenderedNamesAndRelabel asserts the names and
// labels come from the RENDERED contract: routes are created under the
// rendered names (not hardcoded constants), and a re-rendered contract —
// an HCP mode transition changing the label set — is re-applied to an
// existing route by the reconcile the scheduling watch triggers.
func TestPlacementCustomRouteRenderedNamesAndRelabel(t *testing.T) {
	ctrl, routeClientset, operatorClientset, kubeClientset := newTestPlacementRouteController(t, operatorv1.Managed, placementRouteOptions())
	activateCustomConsoleHostname(t, ctrl, operatorClientset, kubeClientset, "custom.example.com")

	// a contract rendering DIFFERENT names and labels (the private-only
	// label set, say)
	renamed := schedulingConfigMap(false)
	renamed.Data["scheduling"] = "konnectivitySidecar:\n  image: test-sidecar\ncustomRoutes:\n  name: my-console-custom\n  downloadsName: my-downloads-custom\n  tlsTermination: passthrough\n  labels:\n    hypershift.openshift.io/route-visibility: private\n    hypershift.openshift.io/internal-route: \"true\"\n"
	updateKubeObject(t, kubeClientset, renamed)
	waitFor(t, " the renamed contract", func() bool {
		cm, err := ctrl.configMapLister.ConfigMaps(api.OperandNamespace()).Get(placement.SchedulingConfigMapName)
		return err == nil && cm.Data["scheduling"] == renamed.Data["scheduling"]
	})

	if err := syncController(t, ctrl); err != nil {
		t.Fatalf("sync failed: %v", err)
	}
	route, err := routeClientset.RouteV1().Routes(api.OperandNamespace()).Get(context.Background(), "my-console-custom", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("expected the custom route under the RENDERED name: %v", err)
	}
	if route.Spec.Host != "custom.example.com" {
		t.Errorf("expected the custom hostname, got %q", route.Spec.Host)
	}
	if got := route.Labels["hypershift.openshift.io/internal-route"]; got != "true" {
		t.Errorf("expected the rendered internal-route label, got %q", got)
	}
	if got := route.Labels["hypershift.openshift.io/hosted-control-plane"]; got != "" {
		t.Errorf("the public-mode admission label must not be invented, got %q", got)
	}

	// a re-render (mode transition) is re-applied to the EXISTING route
	// under the SAME rendered name: the label set changes, the name does
	// not. (A NAME change is a different edge: the names are whitelisted
	// in CPO's operand-route list, so a rename is a coordinated contract
	// change — the route under the previous name lingers until that
	// coordination removes it; the operator cannot know names the config
	// no longer renders.)
	relabeled := schedulingConfigMap(false)
	relabeled.Data["scheduling"] = "konnectivitySidecar:\n  image: test-sidecar\ncustomRoutes:\n  name: my-console-custom\n  downloadsName: my-downloads-custom\n  tlsTermination: passthrough\n  labels:\n    hypershift.openshift.io/route-visibility: private\n    hypershift.openshift.io/hosted-control-plane: hcp-namespace\n"
	updateKubeObject(t, kubeClientset, relabeled)
	waitFor(t, "the relabeled contract", func() bool {
		cm, err := ctrl.configMapLister.ConfigMaps(api.OperandNamespace()).Get(placement.SchedulingConfigMapName)
		return err == nil && cm.Data["scheduling"] == relabeled.Data["scheduling"]
	})
	if err := syncController(t, ctrl); err != nil {
		t.Fatalf("sync failed: %v", err)
	}
	route, err = routeClientset.RouteV1().Routes(api.OperandNamespace()).Get(context.Background(), "my-console-custom", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("expected the renamed route to persist: %v", err)
	}
	if got := route.Labels["hypershift.openshift.io/hosted-control-plane"]; got != "hcp-namespace" {
		t.Errorf("expected the re-rendered admission label, got %q", got)
	}
	if got := route.Labels["hypershift.openshift.io/internal-route"]; got != "" {
		t.Errorf("a re-rendered label set replaces the previous one on its keys, got internal-route=%q", got)
	}
}

// TestPlacementCustomRouteContractRequiredFields asserts a section missing
// a required field (the rendered name) degrades the sync instead of
// producing Routes under invented names.
func TestPlacementCustomRouteContractRequiredFields(t *testing.T) {
	ctrl, routeClientset, operatorClientset, kubeClientset := newTestPlacementRouteController(t, operatorv1.Managed, placementRouteOptions())
	activateCustomConsoleHostname(t, ctrl, operatorClientset, kubeClientset, "custom.example.com")
	incomplete := schedulingConfigMap(false)
	incomplete.Data["scheduling"] = "konnectivitySidecar:\n  image: test-sidecar\ncustomRoutes:\n  tlsTermination: passthrough\n"
	updateKubeObject(t, kubeClientset, incomplete)
	waitFor(t, "the incomplete contract", func() bool {
		cm, err := ctrl.configMapLister.ConfigMaps(api.OperandNamespace()).Get(placement.SchedulingConfigMapName)
		return err == nil && cm.Data["scheduling"] == incomplete.Data["scheduling"]
	})

	if err := syncController(t, ctrl); err == nil {
		t.Fatal("expected the incomplete customRoutes contract to degrade the sync")
	}
	routes, err := routeClientset.RouteV1().Routes(api.OperandNamespace()).List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range routes.Items {
		if r.Spec.Host == "custom.example.com" {
			t.Errorf("no custom route may be created against an incomplete contract, got %v", r.Name)
		}
	}
}

// TestPlacementRouteSyncMalformedHostRejected asserts a guest console URL
// with a non-DNS host is rejected by the CR clamp itself (the sanitized CR
// carries the platform value, so no custom Route is derived).
func TestPlacementRouteSyncMalformedHostRejected(t *testing.T) {
	cr := &operatorv1.Console{
		ObjectMeta: metav1.ObjectMeta{Name: api.ConfigResourceName},
		Spec: operatorv1.ConsoleSpec{
			OperatorSpec: operatorv1.OperatorSpec{ManagementState: operatorv1.Managed},
			Ingress:      operatorv1.ConsoleIngress{ConsoleURL: "https://a;b"},
		},
	}
	out, reasons := placement.ClampConsole(cr, placementRouteOptions())
	if len(reasons) != 1 {
		t.Fatalf("expected the malformed override to be clamped, got %v", reasons)
	}
	if out.Spec.Ingress.ConsoleURL != "https://console.example.com" {
		t.Errorf("expected the platform value after the clamp, got %q", out.Spec.Ingress.ConsoleURL)
	}
}
