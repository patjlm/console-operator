package operator

import (
	"testing"

	operatorv1 "github.com/openshift/api/operator/v1"
)

// TestClampCondition asserts the ConfigClamped condition shape derived from
// the freshly computed clamp reasons: reasons present → True/PlacementModeClamp,
// none → False/AsExpected (the reset that clears a previous clamp).
func TestClampCondition(t *testing.T) {
	condition := clampCondition(nil)
	if condition.Status != operatorv1.ConditionFalse || condition.Reason != "AsExpected" {
		t.Errorf("expected False/AsExpected for no reasons, got %+v", condition)
	}

	condition = clampCondition([]string{"managementState forced to Managed", "legacy spec.route cleared"})
	if condition.Status != operatorv1.ConditionTrue || condition.Reason != "PlacementModeClamp" {
		t.Errorf("expected True/PlacementModeClamp, got %+v", condition)
	}
	if condition.Message != "control-plane placement mode clamped guest cluster configuration: managementState forced to Managed; legacy spec.route cleared" {
		t.Errorf("unexpected message: %q", condition.Message)
	}
}

// TestHasTrueClampCondition asserts the stale-condition detection that lets
// an operator restarted without placement mode clear a ConfigClamped
// condition left by a previous placement-mode run — while a cluster-mode CR
// without the condition stays untouched.
func TestHasTrueClampCondition(t *testing.T) {
	if hasTrueClampCondition(&operatorv1.Console{}) {
		t.Errorf("expected no stale condition on a bare CR")
	}
	if hasTrueClampCondition(&operatorv1.Console{Status: operatorv1.ConsoleStatus{
		OperatorStatus: operatorv1.OperatorStatus{Conditions: []operatorv1.OperatorCondition{
			{Type: "Available", Status: operatorv1.ConditionTrue},
			{Type: configClampedCondition, Status: operatorv1.ConditionFalse, Reason: "AsExpected"},
		}},
	}}) {
		t.Errorf("a False ConfigClamped condition is not stale")
	}
	if !hasTrueClampCondition(&operatorv1.Console{Status: operatorv1.ConsoleStatus{
		OperatorStatus: operatorv1.OperatorStatus{Conditions: []operatorv1.OperatorCondition{
			{Type: configClampedCondition, Status: operatorv1.ConditionTrue, Reason: "PlacementModeClamp"},
		}},
	}}) {
		t.Errorf("expected the True ConfigClamped condition to be detected as stale")
	}
	if !hasTrueClampCondition(&operatorv1.Console{Status: operatorv1.ConsoleStatus{
		OperatorStatus: operatorv1.OperatorStatus{Conditions: []operatorv1.OperatorCondition{
			{Type: configClampedCondition, Status: operatorv1.ConditionUnknown},
		}},
	}}) {
		t.Errorf("expected a non-False ConfigClamped condition to be detected as stale")
	}
}
