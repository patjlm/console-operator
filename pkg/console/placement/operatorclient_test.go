package placement

import (
	"context"
	"testing"

	operatorv1 "github.com/openshift/api/operator/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/openshift/library-go/pkg/operator/v1helpers"
)

// TestClampedOperatorClientReadsClampedState asserts the status-writing
// controllers' operator client wrapper: reads observe the placement clamps
// (managementState Managed, unsupportedConfigOverrides cleared) while
// writes pass through, and outside placement mode the inner client is
// returned unchanged.
func TestClampedOperatorClientReadsClampedState(t *testing.T) {
	spec := &operatorv1.OperatorSpec{
		ManagementState:            operatorv1.Removed,
		UnsupportedConfigOverrides: runtime.RawExtension{Raw: []byte(`{"servingInfo":{"minTLSVersion":"VersionTLS10"}}`)},
		LogLevel:                   operatorv1.TraceAll,
	}
	inner := v1helpers.NewFakeOperatorClient(spec, &operatorv1.OperatorStatus{}, nil)

	// outside placement mode: pass-through, the very same client
	if got := NewClampedOperatorClient(inner, nil); got != v1helpers.OperatorClientWithFinalizers(inner) {
		t.Errorf("expected the inner client outside placement mode")
	}

	wrapped := NewClampedOperatorClient(inner, controlPlaneOptions())
	gotSpec, _, _, err := wrapped.GetOperatorState()
	if err != nil {
		t.Fatal(err)
	}
	if gotSpec.ManagementState != operatorv1.Managed {
		t.Errorf("expected managementState read as Managed, got %q", gotSpec.ManagementState)
	}
	if len(gotSpec.UnsupportedConfigOverrides.Raw) != 0 {
		t.Errorf("expected unsupportedConfigOverrides read as cleared")
	}
	// fields the clamp does not touch pass through
	if gotSpec.LogLevel != operatorv1.TraceAll {
		t.Errorf("expected logLevel to pass through, got %q", gotSpec.LogLevel)
	}
	// the raw spec the wrapper read from is untouched
	if spec.ManagementState != operatorv1.Removed || len(spec.UnsupportedConfigOverrides.Raw) == 0 {
		t.Errorf("expected the underlying raw spec to stay unmutated")
	}

	// the quorum read is clamped the same way
	gotSpec, _, _, err = wrapped.GetOperatorStateWithQuorum(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if gotSpec.ManagementState != operatorv1.Managed || len(gotSpec.UnsupportedConfigOverrides.Raw) != 0 {
		t.Errorf("expected the quorum read clamped, got %+v", gotSpec)
	}

	// writes pass through to the raw CR unchanged (observedConfig and
	// status updates keep their raw-CR field-manager ownership)
	_, _, rv, err := inner.GetOperatorState()
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := wrapped.UpdateOperatorSpec(context.Background(), rv, &operatorv1.OperatorSpec{ManagementState: operatorv1.Managed, LogLevel: operatorv1.Normal}); err != nil {
		t.Fatal(err)
	}
	// the write landed on the raw CR through the wrapper
	written, _, _, err := inner.GetOperatorState()
	if err != nil {
		t.Fatal(err)
	}
	if written.LogLevel != operatorv1.Normal {
		t.Errorf("expected the write to reach the raw CR, got %+v", written)
	}
}
