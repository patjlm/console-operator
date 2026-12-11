package operator

import (
	"context"
	"strings"
	"testing"

	configv1 "github.com/openshift/api/config/v1"
	operatorv1 "github.com/openshift/api/operator/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	corev1listers "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/utils/clock"

	"github.com/openshift/console-operator/pkg/api"
	"github.com/openshift/console-operator/pkg/console/placement"
	"github.com/openshift/library-go/pkg/operator/events"
)

// schedulingTemplateCM builds the console-scheduling ConfigMap.
func schedulingTemplateCM(t *testing.T, template string) (*corev1.ConfigMap, *corev1listers.ConfigMapLister) {
	t.Helper()
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: placement.SchedulingConfigMapName, Namespace: api.OperandNamespace()},
		Data:       map[string]string{"scheduling": template},
	}
	if template == "" {
		cm = &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: placement.SchedulingConfigMapName, Namespace: api.OperandNamespace()},
		}
	}
	if err := indexer.Add(cm); err != nil {
		t.Fatal(err)
	}
	lister := corev1listers.NewConfigMapLister(indexer)
	return cm, &lister
}

// missingTemplateLister serves no console-scheduling ConfigMap at all.
func missingTemplateLister() *corev1listers.ConfigMapLister {
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	lister := corev1listers.NewConfigMapLister(indexer)
	return &lister
}

// newSchedulingTestOperator builds the minimal consoleOperator SyncDeployment
// needs: placement options, the operand ConfigMap lister serving the
// scheduling template, and a fake deployment client.
func newSchedulingTestOperator(lister *corev1listers.ConfigMapLister) (*consoleOperator, *fake.Clientset) {
	kubeClient := fake.NewSimpleClientset()
	return &consoleOperator{
		placement: &placement.Options{
			Mode:                  placement.ModeControlPlane,
			ServingCertSecretName: "console-tls",
			ConsoleURL:            "https://console.example.com",
		},
		targetNSConfigMapLister: *lister,
		deploymentClient:        kubeClient.AppsV1(),
	}, kubeClient
}

func syncDeploymentForScheduling(t *testing.T, co *consoleOperator) error {
	t.Helper()
	_, _, err := co.SyncDeployment(
		context.Background(),
		&operatorv1.Console{ObjectMeta: metav1.ObjectMeta{Name: api.ConfigResourceName}},
		&corev1.ConfigMap{},
		nil, nil, nil, &corev1.ConfigMap{},
		&corev1.Secret{}, &corev1.Secret{}, &corev1.Secret{},
		&configv1.Proxy{},
		&configv1.Infrastructure{Status: configv1.InfrastructureStatus{APIServerURL: "https://api.guest.example.com:6443"}},
		nil,
		events.NewInMemoryRecorder("test", clock.RealClock{}),
	)
	return err
}

// TestSyncDeploymentRequiresSchedulingTemplate asserts the bridge sync never
// applies the console bridge without the konnectivity sidecar: a missing
// console-scheduling ConfigMap (or one without the sidecar) is an error and
// no Deployment is rolled out; a template with the sidecar applies normally.
func TestSyncDeploymentRequiresSchedulingTemplate(t *testing.T) {
	const withSidecar = `
replicas: 1
konnectivitySidecar:
  image: registry.example/cpo:latest
`

	t.Run("template with sidecar applies the bridge", func(t *testing.T) {
		_, lister := schedulingTemplateCM(t, withSidecar)
		co, kubeClient := newSchedulingTestOperator(lister)
		if err := syncDeploymentForScheduling(t, co); err != nil {
			t.Fatalf("expected the deployment to sync with a valid template: %v", err)
		}
		dep, err := kubeClient.AppsV1().Deployments(api.OperandNamespace()).Get(
			context.Background(), api.OpenShiftConsoleDeploymentName, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("expected the bridge Deployment to be applied: %v", err)
		}
		found := false
		for _, c := range dep.Spec.Template.Spec.Containers {
			if c.Name == "konnectivity-proxy-socks5" {
				found = true
			}
		}
		if !found {
			t.Errorf("expected the konnectivity sidecar on the applied bridge")
		}
	})

	t.Run("missing template errors and no bridge is rolled out", func(t *testing.T) {
		co, kubeClient := newSchedulingTestOperator(missingTemplateLister())
		err := syncDeploymentForScheduling(t, co)
		if err == nil {
			t.Fatal("expected an error when the scheduling template is missing")
		}
		if !strings.Contains(err.Error(), "konnectivity sidecar") {
			t.Errorf("expected the konnectivity-required error, got %v", err)
		}
		if _, err := kubeClient.AppsV1().Deployments(api.OperandNamespace()).Get(
			context.Background(), api.OpenShiftConsoleDeploymentName, metav1.GetOptions{}); err == nil {
			t.Errorf("expected no bridge Deployment to be rolled out")
		}
	})

	t.Run("template without sidecar degrades and no bridge is rolled out", func(t *testing.T) {
		_, lister := schedulingTemplateCM(t, "replicas: 1")
		co, kubeClient := newSchedulingTestOperator(lister)
		err := syncDeploymentForScheduling(t, co)
		if err == nil {
			t.Fatal("expected an error when the template has no konnectivity sidecar")
		}
		if !strings.Contains(err.Error(), "konnectivitySidecar.image is required") {
			t.Errorf("expected the missing-sidecar error, got %v", err)
		}
		if _, err := kubeClient.AppsV1().Deployments(api.OperandNamespace()).Get(
			context.Background(), api.OpenShiftConsoleDeploymentName, metav1.GetOptions{}); err == nil {
			t.Errorf("expected no bridge Deployment to be rolled out")
		}
	})
}
