package deployment

import (
	"testing"

	configv1 "github.com/openshift/api/config/v1"
	operatorsv1 "github.com/openshift/api/operator/v1"
	corev1 "k8s.io/api/core/v1"

	"github.com/openshift/console-operator/pkg/api"
)

// TestDeploymentBuildersFollowOperandNamespace asserts the bindata manifests
// (which carry the default openshift-console namespace) are overridden with
// the parameterized operand namespace.
func TestDeploymentBuildersFollowOperandNamespace(t *testing.T) {
	t.Cleanup(func() { api.SetOperandNamespace("") })
	api.SetOperandNamespace("clusters-example")

	operatorConfig := &operatorsv1.Console{}
	infrastructureConfig := &configv1.Infrastructure{}

	console := DefaultDeployment(
		operatorConfig,
		&corev1.ConfigMap{},
		&corev1.ConfigMap{},
		&corev1.ConfigMap{},
		&corev1.ConfigMap{},
		&corev1.ConfigMap{},
		&corev1.Secret{},
		&corev1.Secret{},
		&corev1.Secret{},
		&configv1.Proxy{},
		infrastructureConfig,
		nil,
		nil,
	)
	if console.Namespace != "clusters-example" {
		t.Errorf("expected console deployment namespace clusters-example, got %q", console.Namespace)
	}

	downloads := DefaultDownloadsDeployment(operatorConfig, infrastructureConfig, nil, nil, nil)
	if downloads.Namespace != "clusters-example" {
		t.Errorf("expected downloads deployment namespace clusters-example, got %q", downloads.Namespace)
	}
}
