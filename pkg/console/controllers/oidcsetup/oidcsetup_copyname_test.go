package oidcsetup

import (
	"context"
	"testing"
	"time"

	configv1 "github.com/openshift/api/config/v1"
	operatorv1 "github.com/openshift/api/operator/v1"
	configfake "github.com/openshift/client-go/config/clientset/versioned/fake"
	configinformers "github.com/openshift/client-go/config/informers/externalversions"
	operatorfake "github.com/openshift/client-go/operator/clientset/versioned/fake"
	operatorinformers "github.com/openshift/client-go/operator/informers/externalversions"
	"github.com/openshift/library-go/pkg/controller/factory"
	"github.com/openshift/library-go/pkg/operator/events"
	v1helpers "github.com/openshift/library-go/pkg/operator/v1helpers"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/informers"
	appsv1informers "k8s.io/client-go/informers/apps/v1"
	corev1informers "k8s.io/client-go/informers/core/v1"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/cache"
	clocktesting "k8s.io/utils/clock/testing"

	"github.com/openshift/console-operator/pkg/api"
	"github.com/openshift/console-operator/pkg/console/placement"
)

// newReservedNameTestController builds an OIDCSetupController against fake
// clients with an OIDC Authentication CR whose provider CA ConfigMap is
// named caCMName, a console OIDC client registration, and the operand
// console-oauth-config secret present.
func newReservedNameTestController(t *testing.T, caCMName string, deploySeed ...runtime.Object) (factory.Controller, *fake.Clientset, *fake.Clientset) {
	t.Helper()

	authn := &configv1.Authentication{
		ObjectMeta: metav1.ObjectMeta{Name: api.ConfigResourceName},
		Spec: configv1.AuthenticationSpec{
			Type: configv1.AuthenticationTypeOIDC,
			OIDCProviders: []configv1.OIDCProvider{{
				Name:   "fake",
				Issuer: configv1.TokenIssuer{URL: "https://fake-issuer.example.com", CertificateAuthority: configv1.ConfigMapNameReference{Name: caCMName}},
				OIDCClients: []configv1.OIDCClientConfig{{
					ComponentNamespace: api.ConfigClusterConsoleNamespace,
					ComponentName:      api.OpenShiftConsoleName,
					ClientID:           "console-client",
					ClientSecret:       configv1.SecretNameReference{Name: "console-oidc-client-secret"},
				}},
			}},
		},
	}
	configFake := fake.NewSimpleClientset(
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "guest-ca", Namespace: api.OpenShiftConfigNamespace}, Data: map[string]string{"ca-bundle.crt": "GUEST-CA"}},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "console-scheduling", Namespace: api.OpenShiftConfigNamespace}, Data: map[string]string{"ca-bundle.crt": "GUEST-SCHEDULING-HIJACK"}},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "empty-ca", Namespace: api.OpenShiftConfigNamespace}, Data: map[string]string{}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "console-oidc-client-secret", Namespace: api.OpenShiftConfigNamespace}, Data: map[string][]byte{"clientSecret": []byte("secret")}},
	)

	consoleCR := &operatorv1.Console{
		ObjectMeta: metav1.ObjectMeta{Name: api.ConfigResourceName},
		Spec:       operatorv1.ConsoleSpec{OperatorSpec: operatorv1.OperatorSpec{ManagementState: operatorv1.Managed}},
	}

	// the configMapClient below is the single-mode shape (one client for
	// both sides) and SyncPartialConfigMap reads the source through it, so
	// the source configmaps must exist on it too
	deploySeed = append(deploySeed,
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "console-oauth-config", Namespace: api.OperandNamespace()}, Data: map[string][]byte{"clientSecret": []byte("secret")}},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "guest-ca", Namespace: api.OpenShiftConfigNamespace}, Data: map[string]string{"ca-bundle.crt": "GUEST-CA"}},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "console-scheduling", Namespace: api.OpenShiftConfigNamespace}, Data: map[string]string{"ca-bundle.crt": "GUEST-SCHEDULING-HIJACK"}},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "empty-ca", Namespace: api.OpenShiftConfigNamespace}, Data: map[string]string{}},
	)
	deployFake := fake.NewSimpleClientset(deploySeed...)

	configClientFake := configfake.NewSimpleClientset(authn)
	operatorClientFake := operatorfake.NewSimpleClientset(consoleCR)

	configFactory := configinformers.NewSharedInformerFactory(configClientFake, 0)
	authnInformer := configFactory.Config().V1().Authentications()
	operatorFactory := operatorinformers.NewSharedInformerFactory(operatorClientFake, 0)
	consoleInformer := operatorFactory.Operator().V1().Consoles()

	configNSConfigMaps := newFakeConfigMapInformer(configFake, api.OpenShiftConfigNamespace)
	targetNSSecretInformers := newFakeSecretInformer(deployFake)
	targetNSDeployments := newFakeDeploymentInformer(deployFake)
	targetNSConfigMaps := newFakeConfigMapInformer(deployFake, api.OperandNamespace())

	operatorClient := v1helpers.NewFakeOperatorClient(&consoleCR.Spec.OperatorSpec, &operatorv1.OperatorStatus{}, nil)
	recorder := events.NewInMemoryRecorder("test", clocktesting.NewFakePassiveClock(time.Now()))

	ctrl := NewOIDCSetupController(
		operatorClient,
		deployFake.CoreV1(),
		authnInformer,
		configClientFake.ConfigV1().Authentications(),
		consoleInformer,
		configNSConfigMaps,
		targetNSSecretInformers,
		targetNSConfigMaps,
		targetNSDeployments,
		true,
		&placement.Options{
			Mode:                  placement.ModeControlPlane,
			ServingCertSecretName: "console-tls",
			ConsoleURL:            "https://console.example.com",
			DownloadsTLSProxy:     true,
		},
		recorder,
	)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	configFactory.Start(ctx.Done())
	operatorFactory.Start(ctx.Done())
	go configNSConfigMaps.Informer().Run(ctx.Done())
	go targetNSSecretInformers.Informer().Run(ctx.Done())
	go targetNSConfigMaps.Informer().Run(ctx.Done())
	go targetNSDeployments.Informer().Run(ctx.Done())
	for _, synced := range []func() bool{
		authnInformer.Informer().HasSynced,
		consoleInformer.Informer().HasSynced,
		configNSConfigMaps.Informer().HasSynced,
		targetNSSecretInformers.Informer().HasSynced,
		targetNSConfigMaps.Informer().HasSynced,
		targetNSDeployments.Informer().HasSynced,
	} {
		if !cache.WaitForCacheSync(ctx.Done(), synced) {
			t.Fatal("informer caches did not sync")
		}
	}
	return ctrl, deployFake, configFake
}

// small typed-informer helpers against the fake clientsets
func newFakeSecretInformer(client *fake.Clientset) corev1informers.SecretInformer {
	return informers.NewSharedInformerFactoryWithOptions(client, 0, informers.WithNamespace(api.OperandNamespace())).
		Core().V1().Secrets()
}

func newFakeConfigMapInformer(client *fake.Clientset, namespace string) corev1informers.ConfigMapInformer {
	return informers.NewSharedInformerFactoryWithOptions(client, 0, informers.WithNamespace(namespace)).
		Core().V1().ConfigMaps()
}

func newFakeDeploymentInformer(client *fake.Clientset) appsv1informers.DeploymentInformer {
	return informers.NewSharedInformerFactoryWithOptions(client, 0, informers.WithNamespace(api.OperandNamespace())).
		Apps().V1().Deployments()
}

func syncOIDCSetup(t *testing.T, ctrl factory.Controller) error {
	t.Helper()
	recorder := events.NewInMemoryRecorder("test", clocktesting.NewFakePassiveClock(time.Now()))
	return ctrl.Sync(context.Background(), factory.NewSyncContext("test", recorder))
}

// TestOIDCSetupProviderCACopyName asserts the placement-mode copy
// destination end to end through the controller's sync: the guest CA
// lands under the fixed console-oidc-provider-ca (never under the
// guest-chosen name, so platform content under a guest-chosen name in the
// HCP namespace is untouched), and a source that loses its CA bundle key
// removes the copy (the SyncPartialConfigMap contract).
func TestOIDCSetupProviderCACopyName(t *testing.T) {
	t.Run("the copy lands under the fixed operand name", func(t *testing.T) {
		// a platform object already lives under a guest-usable name in the
		// operand namespace; the guest CA copy must never go near it
		platformCM := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: "console-scheduling", Namespace: api.OperandNamespace()},
			Data:       map[string]string{"scheduling": "replicas: 1"},
		}
		ctrl, deployFake, _ := newReservedNameTestController(t, "guest-ca", platformCM)

		// no console deployment is seeded, so the trailing client-config
		// status check requeues; the CA copy has already happened by then
		if err := syncOIDCSetup(t, ctrl); err != nil && err != factory.SyntheticRequeueError {
			t.Fatalf("sync failed: %v", err)
		}
		got, err := deployFake.CoreV1().ConfigMaps(api.OperandNamespace()).Get(context.Background(), placement.ProviderCAConfigMapName, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("expected the guest CA copy under the fixed name %q: %v", placement.ProviderCAConfigMapName, err)
		}
		if got.Data["ca-bundle.crt"] != "GUEST-CA" {
			t.Errorf("expected the guest CA content, got %v", got.Data)
		}
		if _, err := deployFake.CoreV1().ConfigMaps(api.OperandNamespace()).Get(context.Background(), "guest-ca", metav1.GetOptions{}); err == nil {
			t.Error("the guest-chosen name must not become an operand object name")
		}
		platform, err := deployFake.CoreV1().ConfigMaps(api.OperandNamespace()).Get(context.Background(), "console-scheduling", metav1.GetOptions{})
		if err != nil {
			t.Fatalf("expected the platform configmap to survive: %v", err)
		}
		if platform.Data["scheduling"] != "replicas: 1" {
			t.Errorf("expected the platform content untouched, got %v", platform.Data)
		}
	})

	t.Run("a source without the CA bundle key removes the copy", func(t *testing.T) {
		ctrl, deployFake, _ := newReservedNameTestController(t, "empty-ca")
		if err := syncOIDCSetup(t, ctrl); err != nil && err != factory.SyntheticRequeueError {
			t.Fatalf("sync failed: %v", err)
		}
		if _, err := deployFake.CoreV1().ConfigMaps(api.OperandNamespace()).Get(context.Background(), placement.ProviderCAConfigMapName, metav1.GetOptions{}); err == nil {
			t.Error("expected the fixed-name copy removed when the source loses its CA bundle")
		}
	})
}
