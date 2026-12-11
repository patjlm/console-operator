package api

import "testing"

func TestOperandNamespaceDefaultsToTargetNamespace(t *testing.T) {
	if OperandNamespace() != TargetNamespace {
		t.Errorf("expected default operand namespace %q, got %q", TargetNamespace, OperandNamespace())
	}
	if OperandNamespace() != "openshift-console" {
		t.Errorf("expected default operand namespace openshift-console, got %q", OperandNamespace())
	}
}

func TestSetOperandNamespace(t *testing.T) {
	t.Cleanup(func() { SetOperandNamespace("") })

	SetOperandNamespace("clusters-example")
	if OperandNamespace() != "clusters-example" {
		t.Errorf("expected parameterized operand namespace clusters-example, got %q", OperandNamespace())
	}

	// an empty value resets to the default
	SetOperandNamespace("")
	if OperandNamespace() != TargetNamespace {
		t.Errorf("expected empty SetOperandNamespace to reset the default, got %q", OperandNamespace())
	}
}

func TestIdentityNamespaceIsPinnedConstant(t *testing.T) {
	// The bridge's identity in the config cluster never follows the operand
	// namespace: it stays openshift-console even when the operand namespace
	// is parameterized.
	if ConfigClusterConsoleNamespace != "openshift-console" {
		t.Errorf("expected identity namespace openshift-console, got %q", ConfigClusterConsoleNamespace)
	}
	if ConfigClusterConsoleNamespace != TargetNamespace {
		t.Errorf("expected identity namespace to equal TargetNamespace")
	}
}
