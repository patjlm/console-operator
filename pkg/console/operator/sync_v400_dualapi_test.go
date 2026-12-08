package operator

import (
	"context"
	"testing"
	"time"

	operatorv1 "github.com/openshift/api/operator/v1"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	corev1listers "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
	clocktesting "k8s.io/utils/clock/testing"

	"github.com/openshift/console-operator/pkg/api"
	"github.com/openshift/console-operator/pkg/console/placement"
	"github.com/openshift/console-operator/pkg/console/status"
	"github.com/openshift/library-go/pkg/controller/factory"
	"github.com/openshift/library-go/pkg/operator/events"
	v1helpers "github.com/openshift/library-go/pkg/operator/v1helpers"
)

// newDualModeOperatorClients builds two fake core clientsets standing in for
// the config and deployment APIs, plus a consoleOperator wired to them. The
// config side owns openshift-config-managed writes, the deployment side owns
// operand namespace writes.
func newDualModeOperatorClients(t *testing.T) (configFake, deployFake *fake.Clientset, co *consoleOperator) {
	t.Helper()
	configFake = fake.NewSimpleClientset()
	deployFake = fake.NewSimpleClientset()

	// empty indexer: lister Get returns NotFound, driving the create paths
	cmIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})

	co = &consoleOperator{
		configMapClient:           deployFake.CoreV1(),
		configSideConfigMapClient: configFake.CoreV1(),
		targetNSConfigMapLister:   corev1listers.NewConfigMapLister(cmIndexer),
	}
	return configFake, deployFake, co
}

// SyncConsolePublicConfig writes public-console-config into
// openshift-config-managed, which belongs to the config API.
func TestSyncConsolePublicConfigWritesToConfigSide(t *testing.T) {
	configFake, deployFake, co := newDualModeOperatorClients(t)
	recorder := events.NewInMemoryRecorder("test", clocktesting.NewFakePassiveClock(time.Now()))

	_, _, err := co.SyncConsolePublicConfig(context.Background(), "https://console.example.com", recorder)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	cm, err := configFake.CoreV1().ConfigMaps(api.OpenShiftConfigManagedNamespace).
		Get(context.Background(), api.OpenShiftConsolePublicConfigMapName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("public-console-config missing on the config side: %v", err)
	}
	if got := cm.Data["consoleURL"]; got != "https://console.example.com" {
		t.Errorf("consoleURL = %q, want %q", got, "https://console.example.com")
	}

	// the deployment side must not see it
	_, err = deployFake.CoreV1().ConfigMaps(api.OpenShiftConfigManagedNamespace).
		Get(context.Background(), api.OpenShiftConsolePublicConfigMapName, metav1.GetOptions{})
	if err == nil {
		t.Error("public-console-config leaked to the deployment side")
	}
}

// SyncServiceCAConfigMap writes the service-ca configmap into the operand
// namespace, which belongs to the deployment API.
func TestSyncServiceCAConfigMapWritesToDeploymentSide(t *testing.T) {
	configFake, deployFake, co := newDualModeOperatorClients(t)

	operatorConfig := &operatorv1.Console{ObjectMeta: metav1.ObjectMeta{Name: api.ConfigResourceName, Namespace: ""}}
	_, _, err := co.SyncServiceCAConfigMap(context.Background(), operatorConfig)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	_, err = deployFake.CoreV1().ConfigMaps(api.OpenShiftConsoleNamespace).
		Get(context.Background(), "service-ca", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("service-ca configmap missing on the deployment side: %v", err)
	}

	_, err = configFake.CoreV1().ConfigMaps(api.OpenShiftConsoleNamespace).
		Get(context.Background(), "service-ca", metav1.GetOptions{})
	if err == nil {
		t.Error("service-ca configmap leaked to the config side")
	}
}

// The PlacementConfigClamped event is about the guest Console CR, so it
// must be recorded through the config recorder — the deployment recorder
// (still passed to the sync context for the operand-anchored events) must
// not carry it.
func TestPlacementClampEventUsesConfigRecorder(t *testing.T) {
	deployRecorder := events.NewInMemoryRecorder("deploy", clocktesting.NewFakePassiveClock(time.Now()))
	configRecorder := events.NewInMemoryRecorder("config", clocktesting.NewFakePassiveClock(time.Now()))
	operatorClient := v1helpers.NewFakeOperatorClient(
		&operatorv1.OperatorSpec{ManagementState: operatorv1.Managed},
		&operatorv1.OperatorStatus{},
		nil,
	)
	co := &consoleOperator{
		operatorClient: operatorClient,
		placement:      &placement.Options{Mode: placement.ModeControlPlane},
		configRecorder: configRecorder,
	}

	// first observation of non-empty clamp reasons: the transition fires
	// the event
	co.addPlacementClampCondition(
		status.NewStatusHandler(operatorClient),
		factory.NewSyncContext("test", deployRecorder),
		&operatorv1.Console{},
		[]string{"managementState forced to Managed"},
	)

	configEvents := configRecorder.Events()
	if len(configEvents) != 1 {
		t.Fatalf("config recorder saw %d events, want 1", len(configEvents))
	}
	if configEvents[0].Reason != "PlacementConfigClamped" {
		t.Errorf("config recorder event reason = %q, want PlacementConfigClamped", configEvents[0].Reason)
	}
	// (the anchor namespace is a property of the real recorders built in
	// the starter; see TestNewEventRecordersDualModeRouteBySide)
	if got := len(deployRecorder.Events()); got != 0 {
		t.Errorf("deployment recorder saw %d clamp events, want 0", got)
	}
}
