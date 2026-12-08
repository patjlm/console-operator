package starter

import (
	// standard lib
	"context"

	// kube
	corev1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"
	"k8s.io/utils/clock"

	// openshift
	"github.com/openshift/console-operator/pkg/api"
	"github.com/openshift/library-go/pkg/controller/controllercmd"
	"github.com/openshift/library-go/pkg/operator/events"
)

// eventRecorders carries one recorder per API side, so every controller and
// helper records through the identity that matches the objects its events
// are anchored to.
type eventRecorders struct {
	// deploy records events about deployment-side objects (the operand
	// workloads, Routes, secrets and config copies in the operand
	// namespace, and the operator's own pod): written with the in-cluster
	// identity into the operator's namespace on the deployment cluster.
	deploy events.Recorder
	// config records events about config-side objects (the guest Console
	// CR and its clamp notifications, the ClusterOperator status changes,
	// the OAuthClient, feature gates and observed cluster config): written
	// with the config-side identity into the guest's
	// openshift-console-operator namespace, where a guest admin looks for
	// this operator's events.
	config events.Recorder
}

// newEventRecorders builds the recorders RunOperator hands out.
//
// In single mode both are library-go's controllerContext recorder unchanged:
// one API, one identity, and the builder constructs it from the operator's
// only kubeconfig.
//
// In dual mode that recorder is wired to the wrong cluster. The builder
// constructs it from --kubeconfig, which the dual-API deployment points at
// the CONFIG API (the guest, through the minted token), while most events
// are anchored to objects that only exist on the DEPLOYMENT cluster (the
// operator's own pod, the operands in the HCP namespace). Writing those with
// the config identity gets them rejected ("events is forbidden ... will not
// retry!"), silently dropping them — the placement bug this wiring fixes.
//
// The fix routes each event to the cluster that owns its involved object:
//   - the deployment recorder is rebuilt on the deployment client, in the
//     same shape the controllercmd builder uses (correlator options,
//     component name, involved object resolved from the operator pod), so
//     the in-cluster identity writes into the namespace it lives in;
//   - the config recorder is rebuilt on the config client and anchored to
//     the guest's openshift-console-operator namespace — the namespace the
//     operator's pod would live in on a single-cluster guest, the one a
//     guest admin watches, and one the guest payload's Role already grants
//     the minted identity events create in.
func newEventRecorders(ctx context.Context, controllerContext *controllercmd.ControllerContext, cl *operatorClients) eventRecorders {
	if !cl.dualMode {
		return eventRecorders{deploy: controllerContext.EventRecorder, config: controllerContext.EventRecorder}
	}

	// deployment side: resolve the operator pod's controller reference on
	// the cluster the pod actually runs on
	namespace := controllerContext.OperatorNamespace
	controllerRef, err := events.GetControllerReferenceForCurrentPod(ctx, cl.deployKubeClient, namespace, nil)
	if err != nil {
		// the reference stays usable: on lookup failure library-go falls
		// back to the namespace itself as the involved object, so the
		// events keep their namespace anchor
		klog.Warningf("dual-API mode: unable to resolve the operator pod's controller reference on the deployment cluster; events will be anchored to the namespace %q: %v", namespace, err)
	}
	deployRecorder := events.NewKubeRecorderWithOptions(
		cl.deployKubeClient.CoreV1().Events(namespace),
		events.RecommendedClusterSingletonCorrelatorOptions(),
		"console-operator",
		controllerRef,
		clock.RealClock{},
	)

	// config side: anchor to the guest operator namespace directly — the
	// operator's pod does not exist there, so a pod lookup would only
	// produce noise before falling back to this same reference
	configRecorder := events.NewKubeRecorderWithOptions(
		cl.configKubeClient.CoreV1().Events(api.OpenShiftConsoleOperatorNamespace),
		events.RecommendedClusterSingletonCorrelatorOptions(),
		"console-operator",
		&corev1.ObjectReference{
			Kind:       "Namespace",
			Name:       api.OpenShiftConsoleOperatorNamespace,
			Namespace:  api.OpenShiftConsoleOperatorNamespace,
			APIVersion: "v1",
		},
		clock.RealClock{},
	)

	// the controllercmd builder shuts its own recorder down when the run
	// context ends; give the rebuilt ones the same treatment so their
	// broadcasters flush queued events instead of leaking
	go func() {
		<-ctx.Done()
		deployRecorder.Shutdown()
		configRecorder.Shutdown()
	}()

	return eventRecorders{deploy: deployRecorder, config: configRecorder}
}
