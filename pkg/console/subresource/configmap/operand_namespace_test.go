package configmap

import (
	"testing"

	"github.com/openshift/console-operator/pkg/api"
)

// TestStubFollowsOperandNamespace asserts the console-config ConfigMap stub
// lands in the parameterized operand namespace.
func TestStubFollowsOperandNamespace(t *testing.T) {
	t.Cleanup(func() { api.SetOperandNamespace("") })
	api.SetOperandNamespace("clusters-example")

	if ns := Stub().Namespace; ns != "clusters-example" {
		t.Errorf("expected console-config stub namespace clusters-example, got %q", ns)
	}
	if ns := ServiceCAStub().Namespace; ns != "clusters-example" {
		t.Errorf("expected service-ca stub namespace clusters-example, got %q", ns)
	}
	if ns := TrustedCAStub().Namespace; ns != "clusters-example" {
		t.Errorf("expected trusted-ca stub namespace clusters-example, got %q", ns)
	}
}
