package deployment

import (
	"encoding/json"
	"testing"

	configv1 "github.com/openshift/api/config/v1"
	operatorsv1 "github.com/openshift/api/operator/v1"
	corev1 "k8s.io/api/core/v1"

	"github.com/openshift/console-operator/pkg/console/placement"
	configmapsub "github.com/openshift/console-operator/pkg/console/subresource/configmap"
)

// TestClusterModeIsByteIdenticalWithFlagsUnset proves the placement
// plumbing is inert in cluster mode: the Deployment, downloads Deployment
// and console-config ConfigMap built with explicit cluster-mode options
// (all the new flags unset) serialize byte-identically to the ones built
// with no placement options at all. A regression that keys on
// "options present" instead of placement.Enabled leaks into cluster mode
// and fails here.
func TestClusterModeIsByteIdenticalWithFlagsUnset(t *testing.T) {
	// pin the env the placement branches read, so ambient values cannot
	// perturb either side of the comparison
	t.Setenv("OAUTH_PROXY_IMAGE", "")

	operatorConfig := &operatorsv1.Console{}
	consoleConfig := &configv1.Console{}
	authnConfig := &configv1.Authentication{
		Spec: configv1.AuthenticationSpec{Type: configv1.AuthenticationTypeNone},
	}
	infrastructureConfig := &configv1.Infrastructure{
		Status: configv1.InfrastructureStatus{
			APIServerURL:         "https://api.cluster.example.com:6443",
			ControlPlaneTopology: configv1.HighlyAvailableTopologyMode,
		},
	}
	consoleConfigMap := &corev1.ConfigMap{}
	clientSecret := &corev1.Secret{Data: map[string][]byte{"clientSecret": []byte("secret")}}
	sessionSecret := &corev1.Secret{}
	servingCertSecret := &corev1.Secret{}
	proxyConfig := &configv1.Proxy{}

	buildDeployment := func(placementOpts *placement.Options) []byte {
		dep := DefaultDeployment(
			operatorConfig, consoleConfigMap, nil, nil, nil, consoleConfigMap,
			clientSecret, sessionSecret, servingCertSecret,
			proxyConfig, infrastructureConfig, placementOpts, nil,
		)
		out, err := json.Marshal(dep)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	buildDownloadsDeployment := func(placementOpts *placement.Options) []byte {
		dep := DefaultDownloadsDeployment(operatorConfig, infrastructureConfig, placementOpts, nil, nil)
		out, err := json.Marshal(dep)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	buildConfigMap := func(placementOpts *placement.Options) []byte {
		cm, _, err := configmapsub.DefaultConfigMap(
			operatorConfig, consoleConfig, authnConfig,
			&corev1.ConfigMap{}, &corev1.ConfigMap{}, infrastructureConfig,
			nil, 0, nil, []string{"amd64"}, []string{"linux"}, false, nil,
			"console.cluster.example.com", false, false, nil, "", nil, nil,
			placementOpts, clientSecret,
		)
		if err != nil {
			t.Fatal(err)
		}
		out, err := json.Marshal(cm)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}

	clusterOpts := &placement.Options{Mode: placement.ModeCluster}

	if a, b := buildDeployment(nil), buildDeployment(clusterOpts); string(a) != string(b) {
		t.Errorf("cluster-mode Deployment differs with explicit cluster options:\n%s\n%s", a, b)
	}
	if a, b := buildDownloadsDeployment(nil), buildDownloadsDeployment(clusterOpts); string(a) != string(b) {
		t.Errorf("cluster-mode downloads Deployment differs with explicit cluster options:\n%s\n%s", a, b)
	}
	if a, b := buildConfigMap(nil), buildConfigMap(clusterOpts); string(a) != string(b) {
		t.Errorf("cluster-mode ConfigMap differs with explicit cluster options:\n%s\n%s", a, b)
	}
}
