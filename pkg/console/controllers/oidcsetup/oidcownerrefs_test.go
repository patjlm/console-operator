package oidcsetup

import (
	"context"
	"testing"
	"time"

	operatorv1 "github.com/openshift/api/operator/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/cache"

	"github.com/openshift/console-operator/pkg/api"
	"github.com/openshift/console-operator/pkg/console/placement"
	"github.com/openshift/console-operator/pkg/console/status"
	subresourceutil "github.com/openshift/console-operator/pkg/console/subresource/util"

	configfake "github.com/openshift/client-go/config/clientset/versioned/fake"
	"github.com/openshift/library-go/pkg/operator/events"
	clocktesting "k8s.io/utils/clock/testing"
)

// eventsRecorder builds an in-memory event recorder for the CA copy
// applies.
func eventsRecorder(t *testing.T) events.Recorder {
	t.Helper()
	return events.NewInMemoryRecorder("test", clocktesting.NewFakePassiveClock(time.Now()))
}

// newCACopyController builds a minimal oidcSetupController around the
// syncProviderCAConfigMap path: an operand ConfigMap informer (watch-fed,
// so client writes are observed) and a fake client carrying the source
// ConfigMap (SyncPartialConfigMap reads the source through the write
// client — the single-mode shape).
func newCACopyController(t *testing.T, configMaps ...*corev1.ConfigMap) (*oidcSetupController, *fake.Clientset) {
	t.Helper()
	kubeClient := fake.NewSimpleClientset()
	for _, cm := range configMaps {
		if _, err := kubeClient.CoreV1().ConfigMaps(cm.Namespace).Create(context.Background(), cm, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	operandInformer := informers.NewSharedInformerFactoryWithOptions(kubeClient, 0, informers.WithNamespace(api.OperandNamespace())).Core().V1().ConfigMaps()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go operandInformer.Informer().Run(ctx.Done())
	if !cache.WaitForCacheSync(ctx.Done(), operandInformer.Informer().HasSynced) {
		t.Fatal("operand configmap informer failed to sync")
	}
	authnFake := configfake.NewSimpleClientset()
	return &oidcSetupController{
		configMapClient:         kubeClient.CoreV1(),
		targetNSConfigMapLister: operandInformer.Lister(),
		authStatusHandler:       status.NewAuthStatusHandler(authnFake.ConfigV1().Authentications(), api.OpenShiftConsoleName, api.ConfigClusterConsoleNamespace, "test"),
	}, kubeClient
}

func caCopy(namespace, name, bundle string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Data:       map[string]string{"ca-bundle.crt": bundle},
	}
}

// TestSyncProviderCAConfigMapOwnerRefs asserts the owner-reference shape
// of the CA copy: the Console owner reference in single mode, none in
// dual mode — and a stale Console reference from a previous single-API
// deployment (correct data, dual mode now) is cleared by the rewrite
// instead of being left for the deployment cluster's garbage collector.
func TestSyncProviderCAConfigMapOwnerRefs(t *testing.T) {
	operatorConfig := &operatorv1.Console{ObjectMeta: metav1.ObjectMeta{Name: api.ConfigResourceName, UID: "cr-uid"}}
	source := caCopy(api.OpenShiftConfigNamespace, "oidc-ca", "GUEST-CA")
	recorder := eventsRecorder(t)

	t.Run("single mode carries the Console owner reference", func(t *testing.T) {
		subresourceutil.SetOwnerRefsEnabled(true)
		t.Cleanup(func() { subresourceutil.SetOwnerRefsEnabled(true) })

		c, kubeClient := newCACopyController(t, source)
		if err := c.syncProviderCAConfigMap(context.Background(), operatorConfig, recorder, source); err != nil {
			t.Fatal(err)
		}
		cm, err := kubeClient.CoreV1().ConfigMaps(api.OperandNamespace()).Get(context.Background(), "oidc-ca", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if len(cm.OwnerReferences) != 1 || cm.OwnerReferences[0].UID != "cr-uid" {
			t.Errorf("owner references = %+v, want the single Console owner reference", cm.OwnerReferences)
		}
		if cm.Data["ca-bundle.crt"] != "GUEST-CA" {
			t.Errorf("the copy must carry the CA bundle, got %+v", cm.Data)
		}
	})

	t.Run("dual mode clears a stale Console reference from a previous single-API deployment", func(t *testing.T) {
		subresourceutil.SetOwnerRefsEnabled(false)
		t.Cleanup(func() { subresourceutil.SetOwnerRefsEnabled(true) })

		// the target already exists with correct data but a stale Console
		// owner reference from a previous single-API deployment
		stale := caCopy(api.OperandNamespace(), "oidc-ca", "GUEST-CA")
		stale.OwnerReferences = []metav1.OwnerReference{{APIVersion: "operator.openshift.io/v1", Kind: "Console", Name: api.ConfigResourceName, UID: "old-cr-uid"}}
		c, kubeClient := newCACopyController(t, source, stale)
		if err := c.syncProviderCAConfigMap(context.Background(), operatorConfig, recorder, source); err != nil {
			t.Fatal(err)
		}
		cm, err := kubeClient.CoreV1().ConfigMaps(api.OperandNamespace()).Get(context.Background(), "oidc-ca", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		// the rewrite removes the stale reference (the UID + "-" removal
		// convention, processed by the apply machinery), so the deployment
		// cluster's garbage collector never sees it
		if len(cm.OwnerReferences) != 0 {
			t.Errorf("owner references = %+v, want none in dual mode after the rewrite", cm.OwnerReferences)
		}
		if cm.Data["ca-bundle.crt"] != "GUEST-CA" {
			t.Errorf("the copy must carry the CA bundle, got %+v", cm.Data)
		}
	})
}

// TestSyncProviderCAConfigMapPlacementCopyName asserts the placement-mode
// copy destination: the guest CA lands under the fixed
// console-oidc-provider-ca, never under the guest-chosen name.
func TestSyncProviderCAConfigMapPlacementCopyName(t *testing.T) {
	c, kubeClient := newCACopyController(t, caCopy(api.OpenShiftConfigNamespace, "guest-ca", "GUEST-CA"))
	c.placement = &placement.Options{
		Mode:                  placement.ModeControlPlane,
		ServingCertSecretName: "console-tls",
		ConsoleURL:            "https://console.example.com",
	}

	if err := c.syncProviderCAConfigMap(context.Background(), &operatorv1.Console{}, eventsRecorder(t), caCopy(api.OpenShiftConfigNamespace, "guest-ca", "GUEST-CA")); err != nil {
		t.Fatal(err)
	}
	cm, err := kubeClient.CoreV1().ConfigMaps(api.OperandNamespace()).Get(context.Background(), "console-oidc-provider-ca", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("expected the CA copy under the fixed name: %v", err)
	}
	if cm.Data["ca-bundle.crt"] != "GUEST-CA" {
		t.Errorf("expected the guest CA content, got %v", cm.Data)
	}
	if operandCM, err := kubeClient.CoreV1().ConfigMaps(api.OperandNamespace()).Get(context.Background(), "guest-ca", metav1.GetOptions{}); err == nil {
		t.Errorf("the guest-chosen name must not become an operand object name, got %v", operandCM)
	}
}
