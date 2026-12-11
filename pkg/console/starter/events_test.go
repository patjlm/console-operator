package starter

import (
	"context"
	"testing"
	"time"

	"github.com/openshift/library-go/pkg/controller/controllercmd"
	"github.com/openshift/library-go/pkg/operator/events"
	"k8s.io/apimachinery/pkg/util/wait"
	clocktesting "k8s.io/utils/clock/testing"

	"github.com/openshift/console-operator/pkg/api"
)

// In single mode both recorders must stay the controllerContext one: one
// API, one identity, byte-identical behavior with the flags unset.
func TestNewEventRecordersSingleModeReturnControllerContextRecorder(t *testing.T) {
	controllerContext := &controllercmd.ControllerContext{
		EventRecorder: events.NewInMemoryRecorder("console-operator", clocktesting.NewFakePassiveClock(time.Now())),
	}
	cl := &operatorClients{dualMode: false}

	recorders := newEventRecorders(context.Background(), controllerContext, cl)
	if recorders.deploy != controllerContext.EventRecorder || recorders.config != controllerContext.EventRecorder {
		t.Error("single mode replaced the controllerContext event recorder")
	}
}

// In dual mode the recorders must split by the cluster that owns the
// involved object. The controllerContext recorder is built from
// --kubeconfig (the config API), so handing it to the deployment-anchored
// consumers is what got their events rejected ("events is forbidden ...
// will not retry!") in placement mode; conversely the config-anchored
// events (Console CR clamps, ClusterOperator status) must reach the guest
// where its admin can see them.
//
// POD_NAME is unset in tests, so the deployment recorder's involved object
// resolves through the documented fallback (the namespace itself) after the
// pod lookup fails on the deployment API — exercising the exact anchor
// shape of a deployment without pods RBAC.
func TestNewEventRecordersDualModeRouteBySide(t *testing.T) {
	configServer := newFakeAPIServer(t)
	deployServer := newFakeAPIServer(t)

	configKubeconfig := writeKubeconfig(t, "http://"+configServer.host())
	deployKubeconfig := writeKubeconfig(t, "http://"+deployServer.host())

	controllerContext := &controllercmd.ControllerContext{
		OperatorNamespace: "clusters-smoke",
		EventRecorder:     events.NewInMemoryRecorder("console-operator", clocktesting.NewFakePassiveClock(time.Now())),
	}
	configAPI, err := resolveAPI(controllerContext, configKubeconfig)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	deployAPI, err := resolveAPI(controllerContext, deployKubeconfig)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	cl, err := buildClients(configAPI, deployAPI, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !cl.dualMode {
		t.Fatal("dualMode is false with both flags set to different kubeconfigs")
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	recorders := newEventRecorders(ctx, controllerContext, cl)

	// a deployment-anchored event (e.g. a config copy into the operand
	// namespace) and a config-anchored one (e.g. a Console CR clamp)
	recorders.deploy.Event("ConfigMapUpdated", "Updated configmap/clusters-smoke/console-config")
	recorders.config.Eventf("PlacementConfigClamped", "control-plane placement mode clamped guest cluster configuration: managementState")

	// the recorders' sinks are asynchronous (event broadcasters); wait for
	// each create to land on its API
	deployEventsPath := "/api/v1/namespaces/clusters-smoke/events"
	configEventsPath := "/api/v1/namespaces/" + api.OpenShiftConsoleOperatorNamespace + "/events"
	err = wait.PollUntilContextTimeout(t.Context(), 50*time.Millisecond, 10*time.Second, true,
		func(ctx context.Context) (bool, error) {
			return deployServer.requestCount(deployEventsPath) > 0 && configServer.requestCount(configEventsPath) > 0, nil
		})
	if err != nil {
		t.Fatalf("event creates never reached both APIs: %v; deploy requests: %v; config requests: %v",
			err, deployServer.requested, configServer.requested)
	}

	// neither side may leak to the other API or the other namespace
	if got := configServer.requestCount(deployEventsPath); got > 0 {
		t.Errorf("deployment-anchored event reached the config API %d times", got)
	}
	if got := deployServer.requestCount(configEventsPath); got > 0 {
		t.Errorf("config-anchored event reached the deployment API %d times", got)
	}
	// the deployment anchor's pod lookup lists pods on the deployment API,
	// never on the config API
	if got := configServer.requestCount("/api/v1/namespaces/clusters-smoke/pods"); got > 0 {
		t.Errorf("pod lookup for the event anchor hit the config API %d times", got)
	}
}
