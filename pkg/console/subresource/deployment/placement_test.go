package deployment

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"slices"
	"strings"
	"testing"
	"time"

	configv1 "github.com/openshift/api/config/v1"
	operatorsv1 "github.com/openshift/api/operator/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/openshift/console-operator/pkg/api"
	"github.com/openshift/console-operator/pkg/console/placement"
	configmapsub "github.com/openshift/console-operator/pkg/console/subresource/configmap"
)

// wantNoProxy builds the expected NO_PROXY value: the given hosts, then
// the cloud-API suffixes, then the loopback entries.
func wantNoProxy(hosts ...string) string {
	entries := make([]string, 0, len(hosts)+len(cloudAPISuffixes)+2)
	entries = append(entries, hosts...)
	entries = append(entries, cloudAPISuffixes...)
	entries = append(entries, "localhost", "127.0.0.1")
	return strings.Join(entries, ",")
}

func placementOptions() *placement.Options {
	return &placement.Options{
		Mode:                           placement.ModeControlPlane,
		ServingCertSecretName:          "external-api-cert",
		DownloadsServingCertSecretName: "external-downloads-cert",
		ConsoleURL:                     "https://console.example.com",
	}
}

func placementScheduling() *placement.Scheduling {
	return &placement.Scheduling{
		KonnectivitySidecar: &placement.KonnectivitySidecar{Image: "registry.example/cpo:latest"},
		TokenMinterSidecar:  &placement.TokenMinterSidecar{Image: "registry.example/cpo:latest", Audience: "https://issuer.example.com"},
	}
}

func placementConsoleDeployment(t *testing.T) *appsv1.Deployment {
	t.Helper()
	return DefaultDeployment(
		&operatorsv1.Console{},
		&corev1.ConfigMap{},
		nil, // no service-ca configmap in placement mode
		nil,
		nil,
		&corev1.ConfigMap{},
		&corev1.Secret{},
		&corev1.Secret{},
		&corev1.Secret{},
		&configv1.Proxy{},
		&configv1.Infrastructure{Status: configv1.InfrastructureStatus{APIServerURL: "https://api.guest.example.com:6443"}},
		placementOptions(),
		placementScheduling())
}

func TestDefaultDeploymentPlacement(t *testing.T) {
	dep := placementConsoleDeployment(t)
	pod := dep.Spec.Template.Spec

	// scheduling input: defaults, not guest-derived values
	if pod.PriorityClassName != "hypershift-control-plane" {
		t.Errorf("expected hypershift-control-plane priority class, got %q", pod.PriorityClassName)
	}
	if dep.Spec.Replicas == nil || *dep.Spec.Replicas != 1 {
		t.Errorf("expected 1 default replica, got %v", dep.Spec.Replicas)
	}
	if _, ok := pod.NodeSelector["node-role.kubernetes.io/master"]; ok {
		t.Errorf("expected the master node selector to be dropped")
	}
	if pod.Affinity != nil {
		t.Errorf("expected guest-derived affinity to be dropped")
	}
	if dep.Spec.Template.Labels["hypershift.openshift.io/request-serving-component"] != "true" {
		t.Errorf("expected the required request-serving-component label")
	}

	// SA policy: default SA, no automounted token
	if pod.ServiceAccountName != "" || pod.DeprecatedServiceAccount != "" {
		t.Errorf("expected no serviceAccountName (nor its deprecated alias), got %q/%q", pod.ServiceAccountName, pod.DeprecatedServiceAccount)
	}
	if pod.AutomountServiceAccountToken == nil || *pod.AutomountServiceAccountToken {
		t.Errorf("expected automountServiceAccountToken=false")
	}

	// serving cert: provided secret, fixed volume name and mount path
	certVolume := volumeByName(t, pod.Volumes, api.ConsoleServingCertName)
	if certVolume.Secret == nil || certVolume.Secret.SecretName != "external-api-cert" {
		t.Errorf("expected serving-cert volume backed by the provided secret, got %+v", certVolume)
	}

	// service-ca volume: HCP-namespace guest bundle, not the operand asset
	serviceCAVolume := volumeByName(t, pod.Volumes, api.ServiceCAConfigMapName)
	if serviceCAVolume.ConfigMap == nil || serviceCAVolume.ConfigMap.Name != "service-serving-ca" {
		t.Errorf("expected service-ca volume backed by the guest bundle, got %+v", serviceCAVolume)
	}

	// guest KAS CA mounted for -ca-file
	guestCAVolume := volumeByName(t, pod.Volumes, "guest-ca")
	if guestCAVolume.ConfigMap == nil || guestCAVolume.ConfigMap.Name != "root-ca" {
		t.Errorf("expected guest-ca volume backed by ConfigMap root-ca, got %+v", guestCAVolume)
	}

	// sidecars and their volumes
	if containerByName(t, pod.Containers, "konnectivity-proxy-socks5") == nil {
		t.Errorf("expected the konnectivity-socks5 sidecar")
	}
	minter := pod.InitContainers
	if len(minter) != 1 || minter[0].Name != "console-sa-token-minter" {
		t.Errorf("expected the token-minter native sidecar, got %v", pod.InitContainers)
	}
	if minter[0].RestartPolicy == nil || *minter[0].RestartPolicy != corev1.ContainerRestartPolicyAlways {
		t.Errorf("expected the token-minter to be a native sidecar (restartPolicy=Always)")
	}
	// the minter image's entrypoint is /usr/bin/hypershift; without the
	// explicit command the token-minter flags hit the wrong binary
	if got := strings.Join(minter[0].Command, " "); got != "/usr/bin/control-plane-operator token-minter" {
		t.Errorf("expected the token-minter command to select the token-minter subcommand, got %q", got)
	}
	if !hasVolume(pod.Volumes, "console-sa-token") {
		t.Errorf("expected the shared console-sa-token volume")
	}
	if !hasVolume(pod.Volumes, "konnectivity-kubeconfig") {
		t.Errorf("expected the konnectivity kubeconfig volume")
	}

	// off-cluster bridge flags
	assertCommandContains(t, pod.Containers[0].Command, "-k8s-mode=off-cluster")
	assertCommandContains(t, pod.Containers[0].Command, "-k8s-mode-off-cluster-endpoint=https://kube-apiserver.openshift-console.svc:6443")
	assertCommandContains(t, pod.Containers[0].Command, "-k8s-public-endpoint=https://api.guest.example.com:6443")
	assertCommandContains(t, pod.Containers[0].Command, "-ca-file=/var/run/guest-ca/ca.crt")
	assertCommandContains(t, pod.Containers[0].Command, "-k8s-mode-off-cluster-service-account-bearer-token-file=/var/run/console-sa/token")

	// proxy env: socks5 tunnel, not the guest proxy config
	env := envByName(t, pod.Containers[0].Env, "HTTPS_PROXY")
	if env.Value != "socks5://127.0.0.1:8090" {
		t.Errorf("expected socks5 HTTPS_PROXY, got %q", env.Value)
	}
	if noProxy := envByName(t, pod.Containers[0].Env, "NO_PROXY"); noProxy.Value != wantNoProxy("kube-apiserver.openshift-console.svc") {
		t.Errorf("expected NO_PROXY to keep the in-namespace KAS dial and the cloud APIs direct, got %q", noProxy.Value)
	}

	// serving-cert rotation is hot reload: no rv-annotation rollout
	if rv, ok := dep.Annotations[servingCertSecretResourceVersionAnnotation]; !ok || rv != "" {
		t.Errorf("expected an empty serving-cert rv annotation (no rollout on renewal), got %q", rv)
	}
}

func TestDefaultDeploymentPlacementWithoutSidecars(t *testing.T) {
	dep := DefaultDeployment(
		&operatorsv1.Console{},
		&corev1.ConfigMap{},
		nil, nil, nil, &corev1.ConfigMap{},
		&corev1.Secret{}, &corev1.Secret{}, &corev1.Secret{},
		&configv1.Proxy{},
		&configv1.Infrastructure{},
		placementOptions(),
		nil)
	pod := dep.Spec.Template.Spec
	for _, c := range pod.Containers {
		if c.Name == "konnectivity-proxy-socks5" {
			t.Errorf("expected no konnectivity sidecar without a template")
		}
	}
	if len(pod.InitContainers) != 0 {
		t.Errorf("expected no token-minter sidecar without a template")
	}
	if hasVolume(pod.Volumes, "console-sa-token") {
		t.Errorf("expected no console-sa-token volume without a token minter")
	}
	assertCommandNotContains(t, pod.Containers[0].Command, "-k8s-mode-off-cluster-service-account-bearer-token-file")
	// without the konnectivity sidecar there is no proxy env either
	if envByName(t, pod.Containers[0].Env, "HTTPS_PROXY") != nil {
		t.Errorf("expected no proxy env without the konnectivity sidecar")
	}
}

func TestDefaultDeploymentPlacementWithoutClientSecret(t *testing.T) {
	// placement mode before the guest-side OAuth client registration lands
	// the operand secret: fail soft, the deployment is still emitted, minus
	// the /var/oauth-config volume (the bridge runs with authType disabled)
	dep := DefaultDeployment(
		&operatorsv1.Console{},
		&corev1.ConfigMap{},
		nil, nil, nil, &corev1.ConfigMap{},
		nil, // no console-oauth-config in the operand namespace yet
		&corev1.Secret{}, &corev1.Secret{},
		&configv1.Proxy{},
		&configv1.Infrastructure{},
		placementOptions(),
		placementScheduling())
	pod := dep.Spec.Template.Spec

	if hasVolume(pod.Volumes, ConsoleOauthConfigName) {
		t.Errorf("expected no /var/oauth-config volume without the client secret")
	}
	for _, m := range pod.Containers[0].VolumeMounts {
		if m.Name == ConsoleOauthConfigName {
			t.Errorf("expected no /var/oauth-config mount without the client secret")
		}
	}
	if rv, ok := dep.Annotations[secretResourceVersionAnnotation]; !ok || rv != "" {
		t.Errorf("expected an empty oauth-secret-version annotation without the client secret, got %q", rv)
	}
	// every other default volume is unaffected
	for _, name := range []string{api.ConsoleServingCertName, api.OpenShiftConsoleConfigMapName, api.ServiceCAConfigMapName} {
		if !hasVolume(pod.Volumes, name) {
			t.Errorf("expected the %s volume to stay", name)
		}
	}
}

func TestDefaultDeploymentPlacementClientSecretRolloutAnnotation(t *testing.T) {
	// once the secret exists, the volume returns and the operand-side
	// resource version rolls the deployment when the content changes (the
	// bridge reads the file only at startup)
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{ResourceVersion: "12345"}}
	dep := DefaultDeployment(
		&operatorsv1.Console{},
		&corev1.ConfigMap{},
		nil, nil, nil, &corev1.ConfigMap{},
		secret,
		&corev1.Secret{}, &corev1.Secret{},
		&configv1.Proxy{},
		&configv1.Infrastructure{},
		placementOptions(),
		placementScheduling())
	if !hasVolume(dep.Spec.Template.Spec.Volumes, ConsoleOauthConfigName) {
		t.Errorf("expected the /var/oauth-config volume with the client secret present")
	}
	if rv := dep.Annotations[secretResourceVersionAnnotation]; rv != "12345" {
		t.Errorf("expected the oauth-secret-version annotation to carry the secret rv, got %q", rv)
	}
	if rv := dep.Spec.Template.Annotations[secretResourceVersionAnnotation]; rv != "12345" {
		t.Errorf("expected the oauth-secret-version pod annotation to carry the secret rv, got %q", rv)
	}
}

func TestDefaultDownloadsDeploymentPlacement(t *testing.T) {
	t.Setenv("OAUTH_PROXY_IMAGE", "registry.example/oauth-proxy:latest")
	dep := DefaultDownloadsDeployment(
		&operatorsv1.Console{},
		&configv1.Infrastructure{},
		placementOptions(),
		placementScheduling(),
		nil,
	)
	pod := dep.Spec.Template.Spec

	if dep.Spec.Template.Labels["hypershift.openshift.io/request-serving-component"] != "true" {
		t.Errorf("expected the required request-serving-component label")
	}
	if pod.PriorityClassName != "hypershift-control-plane" {
		t.Errorf("expected hypershift-control-plane priority class, got %q", pod.PriorityClassName)
	}
	// with the oauth-proxy TLS sidecar the pod must automount its service
	// account token: the sidecar builds a Kubernetes client at startup
	// and the in-cluster token is its only client source
	if pod.AutomountServiceAccountToken == nil || !*pod.AutomountServiceAccountToken {
		t.Errorf("expected automountServiceAccountToken=true with the oauth-proxy sidecar")
	}

	server := pod.Containers[0]
	if server.SecurityContext == nil || server.SecurityContext.RunAsUser == nil || *server.SecurityContext.RunAsUser != 1001 {
		t.Errorf("expected explicit non-root UID 1001 on the download-server container")
	}
	if es := server.Resources.Requests[corev1.ResourceEphemeralStorage]; es.String() != "6Gi" {
		t.Errorf("expected 6Gi ephemeral-storage request, got %q", es.String())
	}
	if es := server.Resources.Limits[corev1.ResourceEphemeralStorage]; es.String() != "6Gi" {
		t.Errorf("expected 6Gi ephemeral-storage limit, got %q", es.String())
	}

	proxy := containerByName(t, pod.Containers, "tls-proxy")
	if proxy == nil {
		t.Fatal("expected the oauth-proxy TLS sidecar")
	}
	assertArgsContains(t, proxy.Args, "-https-address=:8443")
	assertArgsContains(t, proxy.Args, "-upstream=http://127.0.0.1:8080")
	// the sidecar mounts its OWN downloads serving-cert secret, never the
	// console one: both hostnames can share one router LB IP behind
	// SNI-routed passthrough, and browsers HTTP/2-coalesce same-IP
	// connections — a shared cert validating both origins sends downloads
	// requests down the console connection onto the bridge's auth flow
	certVolume := volumeByName(t, pod.Volumes, downloadsServingCertVolume)
	if certVolume.Secret == nil || certVolume.Secret.SecretName != "external-downloads-cert" {
		t.Errorf("expected the downloads TLS sidecar to mount the downloads serving-cert secret, got %+v", certVolume)
	}
	for _, m := range proxy.VolumeMounts {
		if m.Name == downloadsServingCertVolume && m.MountPath != "/var/serving-cert" {
			t.Errorf("expected the /var/serving-cert mount path, got %q", m.MountPath)
		}
	}
	// the old shared-cert shape (console-serving-cert volume on the
	// downloads pod) is gone
	if hasVolume(pod.Volumes, api.ConsoleServingCertName) {
		t.Errorf("expected no console-serving-cert volume on the downloads pod")
	}
}

func TestDefaultDownloadsDeploymentPlacementDerivesDownloadsSecret(t *testing.T) {
	// empty --downloads-serving-cert-secret derives the default name
	// (standalone placement use without the flag)
	t.Setenv("OAUTH_PROXY_IMAGE", "registry.example/oauth-proxy:latest")
	opts := placementOptions()
	opts.DownloadsServingCertSecretName = ""
	dep := DefaultDownloadsDeployment(
		&operatorsv1.Console{},
		&configv1.Infrastructure{},
		opts,
		placementScheduling(),
		nil,
	)
	certVolume := volumeByName(t, dep.Spec.Template.Spec.Volumes, downloadsServingCertVolume)
	if certVolume.Secret == nil || certVolume.Secret.SecretName != placement.DefaultDownloadsServingCertSecretName {
		t.Errorf("expected the derived default %q, got %+v", placement.DefaultDownloadsServingCertSecretName, certVolume)
	}
}

// TestDefaultDownloadsDeploymentPlacementMissingDownloadsSecret asserts the
// fail-soft shape: the deployment builder never reads the downloads
// serving-cert secret (it is not even a parameter), so a missing secret
// never blocks the sync — the deployment is emitted with the sidecar and
// its volume, and the pod simply waits in ContainerCreating until the
// secret lands (the operator warns at startup; see starter.RunOperator).
func TestDefaultDownloadsDeploymentPlacementMissingDownloadsSecret(t *testing.T) {
	t.Setenv("OAUTH_PROXY_IMAGE", "registry.example/oauth-proxy:latest")
	dep := DefaultDownloadsDeployment(
		&operatorsv1.Console{},
		&configv1.Infrastructure{},
		placementOptions(),
		placementScheduling(),
		nil,
	)
	pod := dep.Spec.Template.Spec
	if containerByName(t, pod.Containers, "tls-proxy") == nil {
		t.Error("expected the oauth-proxy TLS sidecar despite a missing secret")
	}
	if !hasVolume(pod.Volumes, downloadsServingCertVolume) {
		t.Error("expected the downloads serving-cert volume despite a missing secret")
	}
}

func hasVolume(volumes []corev1.Volume, name string) bool {
	for _, v := range volumes {
		if v.Name == name {
			return true
		}
	}
	return false
}

func volumeByName(t *testing.T, volumes []corev1.Volume, name string) corev1.Volume {
	t.Helper()
	for _, v := range volumes {
		if v.Name == name {
			return v
		}
	}
	return corev1.Volume{}
}

func containerByName(t *testing.T, containers []corev1.Container, name string) *corev1.Container {
	t.Helper()
	for i := range containers {
		if containers[i].Name == name {
			return &containers[i]
		}
	}
	return nil
}

func envByName(t *testing.T, env []corev1.EnvVar, name string) *corev1.EnvVar {
	t.Helper()
	for i := range env {
		if env[i].Name == name {
			return &env[i]
		}
	}
	return nil
}

func assertCommandContains(t *testing.T, command []string, want string) {
	t.Helper()
	assertArgsContains(t, command, want)
}

func assertCommandNotContains(t *testing.T, command []string, want string) {
	t.Helper()
	for _, c := range command {
		if c == want {
			t.Errorf("expected command not to contain %q", want)
		}
	}
}

func assertArgsContains(t *testing.T, args []string, want string) {
	t.Helper()
	for _, a := range args {
		if a == want {
			return
		}
	}
	t.Errorf("expected args to contain %q, got %v", want, args)
}

func TestDefaultDownloadsDeploymentPlacementWithoutTLSProxy(t *testing.T) {
	// no OAUTH_PROXY_IMAGE: no sidecar, and the pod keeps its service
	// account token unmounted (nothing in it needs an API client)
	dep := DefaultDownloadsDeployment(
		&operatorsv1.Console{},
		&configv1.Infrastructure{},
		placementOptions(),
		placementScheduling(),
		nil,
	)
	pod := dep.Spec.Template.Spec
	if containerByName(t, pod.Containers, "tls-proxy") != nil {
		t.Errorf("expected no oauth-proxy sidecar without OAUTH_PROXY_IMAGE")
	}
	if pod.AutomountServiceAccountToken == nil || *pod.AutomountServiceAccountToken {
		t.Errorf("expected automountServiceAccountToken=false without the oauth-proxy sidecar")
	}
}

func TestTokenMinterKubeconfigVolumePlacement(t *testing.T) {
	// the minter gets its own kubeconfig volume (it must not depend on the
	// konnectivity-kubeconfig volume, which only exists with the
	// konnectivity sidecar configured), shared with the konnectivity
	// sidecar when both name the same secret
	newScheduling := func(minterSecret string) *placement.Scheduling {
		return &placement.Scheduling{
			KonnectivitySidecar: &placement.KonnectivitySidecar{Image: "registry.example/cpo:latest"},
			TokenMinterSidecar: &placement.TokenMinterSidecar{
				Image:            "registry.example/cpo:latest",
				Audience:         "https://issuer.example.com",
				KubeconfigSecret: minterSecret,
			},
		}
	}

	// different secret: the minter's own volume, the konnectivity volume stays
	s := newScheduling("minter-kubeconfig")
	dep := DefaultDeployment(
		&operatorsv1.Console{}, &corev1.ConfigMap{}, nil, nil, nil, &corev1.ConfigMap{},
		&corev1.Secret{}, &corev1.Secret{}, &corev1.Secret{},
		&configv1.Proxy{}, &configv1.Infrastructure{},
		placementOptions(), s)
	pod := dep.Spec.Template.Spec
	if !hasVolume(pod.Volumes, tokenMinterKubeconfigVolume) {
		t.Errorf("expected the minter's own kubeconfig volume for a distinct secret")
	}
	vol := volumeByName(t, pod.Volumes, tokenMinterKubeconfigVolume)
	if vol.Secret == nil || vol.Secret.SecretName != "minter-kubeconfig" {
		t.Errorf("expected the minter volume backed by minter-kubeconfig, got %+v", vol)
	}
	mounter := containerByName(t, pod.InitContainers, tokenMinterSidecarName)
	if mounter == nil {
		t.Fatal("expected the token-minter sidecar")
	}
	if mounter.VolumeMounts[1].Name != tokenMinterKubeconfigVolume || mounter.VolumeMounts[1].MountPath != tokenMinterKubeconfigMount {
		t.Errorf("expected the minter to mount its own kubeconfig volume, got %+v", mounter.VolumeMounts)
	}
	assertArgsContains(t, mounter.Args, "--kubeconfig="+tokenMinterKubeconfigMount+"/kubeconfig")

	// same secret (the defaults): the shared konnectivity volume backs both,
	// no duplicate volume is emitted
	s = newScheduling("")
	dep = DefaultDeployment(
		&operatorsv1.Console{}, &corev1.ConfigMap{}, nil, nil, nil, &corev1.ConfigMap{},
		&corev1.Secret{}, &corev1.Secret{}, &corev1.Secret{},
		&configv1.Proxy{}, &configv1.Infrastructure{},
		placementOptions(), s)
	pod = dep.Spec.Template.Spec
	if hasVolume(pod.Volumes, tokenMinterKubeconfigVolume) {
		t.Errorf("expected no separate minter volume when the secrets match")
	}
	mounter = containerByName(t, pod.InitContainers, tokenMinterSidecarName)
	if mounter == nil {
		t.Fatal("expected the token-minter sidecar")
	}
	if mounter.VolumeMounts[1].Name != konnectivityKubeconfigVolume {
		t.Errorf("expected the minter to share the konnectivity kubeconfig volume, got %+v", mounter.VolumeMounts)
	}
}

func TestTokenMinterWithoutKonnectivityGetsItsOwnVolume(t *testing.T) {
	// a minter without the konnectivity sidecar still mounts a kubeconfig:
	// its volume must not depend on the konnectivity sidecar being present
	s := &placement.Scheduling{
		TokenMinterSidecar: &placement.TokenMinterSidecar{
			Image:    "registry.example/cpo:latest",
			Audience: "https://issuer.example.com",
		},
	}
	dep := DefaultDeployment(
		&operatorsv1.Console{}, &corev1.ConfigMap{}, nil, nil, nil, &corev1.ConfigMap{},
		&corev1.Secret{}, &corev1.Secret{}, &corev1.Secret{},
		&configv1.Proxy{}, &configv1.Infrastructure{},
		placementOptions(), s)
	pod := dep.Spec.Template.Spec
	if !hasVolume(pod.Volumes, tokenMinterKubeconfigVolume) {
		t.Errorf("expected the minter's own kubeconfig volume without konnectivity")
	}
	if containerByName(t, pod.Containers, konnectivitySidecarName) != nil {
		t.Errorf("expected no konnectivity sidecar")
	}
}

// TestClientSecretConfigAndVolumeAgree asserts the config's
// clientSecretFile and the deployment's /var/oauth-config volume are based
// on the same single check — whether the operand secret exists — so they
// can never disagree (a config referencing a file whose volume is missing
// rolls out a crash-looping bridge).
func TestClientSecretConfigAndVolumeAgree(t *testing.T) {
	authnConfig := &configv1.Authentication{Spec: configv1.AuthenticationSpec{
		Type: configv1.AuthenticationTypeOIDC,
		OIDCProviders: []configv1.OIDCProvider{{
			Name:   "fake",
			Issuer: configv1.TokenIssuer{URL: "https://issuer.example.com", Audiences: []configv1.TokenAudience{"aud"}},
			OIDCClients: []configv1.OIDCClientConfig{{
				ComponentNamespace: "openshift-console",
				ComponentName:      "console",
				ClientID:           "console-client",
			}},
		}},
	}}

	build := func(clientSecret *corev1.Secret) (string, bool) {
		cm, _, err := configmapsub.DefaultConfigMap(
			&operatorsv1.Console{},
			&configv1.Console{},
			authnConfig,
			&corev1.ConfigMap{}, &corev1.ConfigMap{},
			&configv1.Infrastructure{},
			nil, 0, nil, nil, nil, false, nil, "", false, false, nil, "", nil, nil,
			placementOptions(),
			clientSecret,
		)
		if err != nil {
			t.Fatal(err)
		}
		hasFile := strings.Contains(cm.Data["console-config.yaml"], "clientSecretFile:")

		dep := DefaultDeployment(
			&operatorsv1.Console{}, cm, nil, nil, nil, &corev1.ConfigMap{},
			clientSecret, &corev1.Secret{}, &corev1.Secret{},
			&configv1.Proxy{}, &configv1.Infrastructure{},
			placementOptions(), placementScheduling())
		hasVolume := hasVolume(dep.Spec.Template.Spec.Volumes, ConsoleOauthConfigName)
		return map[bool]string{true: "present", false: "absent"}[hasFile], hasVolume
	}

	// secret missing: the config must omit clientSecretFile AND the
	// deployment must omit the volume
	fileState, volState := build(nil)
	if fileState != "absent" || volState {
		t.Errorf("secret missing: expected clientSecretFile absent and no volume, got file=%s volume=%v", fileState, volState)
	}
	// secret present: both must be present
	fileState, volState = build(&corev1.Secret{})
	if fileState != "present" || !volState {
		t.Errorf("secret present: expected clientSecretFile present and the volume mounted, got file=%s volume=%v", fileState, volState)
	}
}

// TestPlacementPodFSGroup asserts the explicit pod fsGroup: the sidecars
// run as UID 1001 and the secret volumes are 0o640, so on a non-OpenShift
// management cluster (no SCC fsGroup injection) the group must be set
// explicitly for the sidecars to read their kubeconfig secrets.
func TestPlacementPodFSGroup(t *testing.T) {
	dep := placementConsoleDeployment(t)
	sc := dep.Spec.Template.Spec.SecurityContext
	if sc == nil || sc.FSGroup == nil || *sc.FSGroup != 1001 {
		t.Errorf("expected pod fsGroup 1001, got %+v", sc)
	}
	// the manifest's runAsNonRoot/seccompProfile survive the merge
	if sc == nil || sc.RunAsNonRoot == nil || !*sc.RunAsNonRoot {
		t.Errorf("expected the manifest's runAsNonRoot to survive")
	}
	if sc != nil && sc.SeccompProfile == nil {
		t.Errorf("expected the manifest's seccompProfile to survive")
	}

	// the downloads pod gets it too (its TLS sidecar mounts the 0o640
	// serving-cert secret as UID 1001)
	dep = DefaultDownloadsDeployment(
		&operatorsv1.Console{}, &configv1.Infrastructure{},
		placementOptions(), placementScheduling(), nil,
	)
	sc = dep.Spec.Template.Spec.SecurityContext
	if sc == nil || sc.FSGroup == nil || *sc.FSGroup != 1001 {
		t.Errorf("expected downloads pod fsGroup 1001, got %+v", sc)
	}
}

// TestPlacementSchedulingOverrides asserts the two template-injected values:
// the konnectivity sidecar command and the guest KAS endpoint (with NO_PROXY
// following the endpoint's host).
func TestPlacementSchedulingOverrides(t *testing.T) {
	scheduling := &placement.Scheduling{
		KubeAPIServerEndpoint: "kas.external.example.com:7443",
		KonnectivitySidecar: &placement.KonnectivitySidecar{
			Image:   "registry.example/cpo:latest",
			Command: "/usr/bin/konnectivity-agent --mode socks5",
		},
	}
	dep := DefaultDeployment(
		&operatorsv1.Console{}, &corev1.ConfigMap{}, nil, nil, nil, &corev1.ConfigMap{},
		&corev1.Secret{}, &corev1.Secret{}, &corev1.Secret{},
		&configv1.Proxy{},
		&configv1.Infrastructure{Status: configv1.InfrastructureStatus{APIServerURL: "https://api.guest.example.com:6443"}},
		placementOptions(), scheduling)
	pod := dep.Spec.Template.Spec

	assertCommandContains(t, pod.Containers[0].Command, "-k8s-mode-off-cluster-endpoint=https://kas.external.example.com:7443")
	noProxy := envByName(t, pod.Containers[0].Env, "NO_PROXY")
	if noProxy == nil || noProxy.Value != wantNoProxy("kas.external.example.com") {
		t.Errorf("expected NO_PROXY to keep the endpoint host and the cloud APIs direct, got %+v", noProxy)
	}

	sidecar := containerByName(t, pod.Containers, konnectivitySidecarName)
	if sidecar == nil {
		t.Fatal("expected the konnectivity sidecar")
	}
	want := []string{"/usr/bin/konnectivity-agent", "--mode", "socks5"}
	if len(sidecar.Command) != len(want) {
		t.Fatalf("expected the template command split on whitespace, got %v", sidecar.Command)
	}
	for i := range want {
		if sidecar.Command[i] != want[i] {
			t.Errorf("expected command %v, got %v", want, sidecar.Command)
		}
	}
	if len(sidecar.Args) != 0 {
		t.Errorf("expected no separate args, got %v", sidecar.Args)
	}
}

// TestPlacementSchedulingDefaults asserts the defaults reproduce the exact
// shapes the fixed values used to produce.
func TestPlacementSchedulingDefaults(t *testing.T) {
	dep := placementConsoleDeployment(t)
	pod := dep.Spec.Template.Spec

	assertCommandContains(t, pod.Containers[0].Command, "-k8s-mode-off-cluster-endpoint=https://kube-apiserver.openshift-console.svc:6443")
	noProxy := envByName(t, pod.Containers[0].Env, "NO_PROXY")
	if noProxy == nil || noProxy.Value != wantNoProxy("kube-apiserver.openshift-console.svc") {
		t.Errorf("expected the default NO_PROXY, got %+v", noProxy)
	}
	sidecar := containerByName(t, pod.Containers, konnectivitySidecarName)
	if sidecar == nil {
		t.Fatal("expected the konnectivity sidecar")
	}
	if len(sidecar.Command) != 4 || sidecar.Command[0] != "/usr/bin/control-plane-operator" || sidecar.Command[1] != "konnectivity-socks5-proxy" {
		t.Errorf("expected the default CPO command, got %v", sidecar.Command)
	}
}

// TestOffClusterProxyEnvOIDCIssuerHost asserts the NO_PROXY issuer entry
// comes from the SCHEDULING TEMPLATE (the platform-rendered issuer), not
// the guest Authentication CR mirror: the bridge fetches the issuer's
// discovery document at startup, the konnectivity agents run on guest
// worker nodes (a zero-worker guest has no agent to tunnel through), and
// a tampered guest-side issuer host on NO_PROXY would be a direct dial
// into the management network. With no template issuer the operator FAILS
// CLOSED: no entry, whatever the guest CR says — the issuer dial rides
// the tunnel and login fails visibly until the platform template carries
// the field.
func TestOffClusterProxyEnvOIDCIssuerHost(t *testing.T) {
	issuerScheduling := func(issuerURL string) *placement.Scheduling {
		s := placementScheduling()
		s.OIDCIssuerURL = issuerURL
		return s
	}

	// the platform-rendered issuer: its host joins the KAS entry
	dep := DefaultDeployment(
		&operatorsv1.Console{}, &corev1.ConfigMap{}, nil, nil, nil, &corev1.ConfigMap{},
		&corev1.Secret{}, &corev1.Secret{}, &corev1.Secret{},
		&configv1.Proxy{}, &configv1.Infrastructure{},
		placementOptions(), issuerScheduling("https://accounts.google.com"))
	noProxy := envByName(t, dep.Spec.Template.Spec.Containers[0].Env, "NO_PROXY")
	if noProxy == nil || noProxy.Value != wantNoProxy("kube-apiserver.openshift-console.svc", "accounts.google.com") {
		t.Errorf("expected NO_PROXY to merge the KAS and issuer hosts, got %+v", noProxy)
	}

	// an issuer URL with a port and a path: the host is matched regardless
	dep = DefaultDeployment(
		&operatorsv1.Console{}, &corev1.ConfigMap{}, nil, nil, nil, &corev1.ConfigMap{},
		&corev1.Secret{}, &corev1.Secret{}, &corev1.Secret{},
		&configv1.Proxy{}, &configv1.Infrastructure{},
		placementOptions(), issuerScheduling("https://issuer.example.com:8443/realms/guest"))
	noProxy = envByName(t, dep.Spec.Template.Spec.Containers[0].Env, "NO_PROXY")
	if noProxy == nil || noProxy.Value != wantNoProxy("kube-apiserver.openshift-console.svc", "issuer.example.com") {
		t.Errorf("expected NO_PROXY to carry the port-stripped issuer host, got %+v", noProxy)
	}

	// issuer host equal to the KAS host: no duplicate entry
	dep = DefaultDeployment(
		&operatorsv1.Console{}, &corev1.ConfigMap{}, nil, nil, nil, &corev1.ConfigMap{},
		&corev1.Secret{}, &corev1.Secret{}, &corev1.Secret{},
		&configv1.Proxy{}, &configv1.Infrastructure{},
		placementOptions(), issuerScheduling("https://kube-apiserver.openshift-console.svc:6443"))
	noProxy = envByName(t, dep.Spec.Template.Spec.Containers[0].Env, "NO_PROXY")
	if noProxy == nil || noProxy.Value != wantNoProxy("kube-apiserver.openshift-console.svc") {
		t.Errorf("expected no duplicate NO_PROXY entry for the KAS host, got %+v", noProxy)
	}

	// an unparseable issuer URL: fail closed, no entry
	dep = DefaultDeployment(
		&operatorsv1.Console{}, &corev1.ConfigMap{}, nil, nil, nil, &corev1.ConfigMap{},
		&corev1.Secret{}, &corev1.Secret{}, &corev1.Secret{},
		&configv1.Proxy{}, &configv1.Infrastructure{},
		placementOptions(), issuerScheduling("not a url"))
	noProxy = envByName(t, dep.Spec.Template.Spec.Containers[0].Env, "NO_PROXY")
	if noProxy == nil || noProxy.Value != wantNoProxy("kube-apiserver.openshift-console.svc") {
		t.Errorf("expected the default NO_PROXY for an unparseable issuer URL, got %+v", noProxy)
	}

	// NO template issuer: fail closed — no entry, even though the guest
	// Authentication CR carries an OIDC issuer (the mirror is untrusted:
	// a guest admin can tamper with it until HCCO reverts)
	dep = DefaultDeployment(
		&operatorsv1.Console{}, &corev1.ConfigMap{}, nil, nil, nil, &corev1.ConfigMap{},
		&corev1.Secret{}, &corev1.Secret{}, &corev1.Secret{},
		&configv1.Proxy{}, &configv1.Infrastructure{},
		placementOptions(), placementScheduling())
	noProxy = envByName(t, dep.Spec.Template.Spec.Containers[0].Env, "NO_PROXY")
	if noProxy == nil || noProxy.Value != wantNoProxy("kube-apiserver.openshift-console.svc") {
		t.Errorf("expected the default NO_PROXY without a template issuer (fail closed), got %+v", noProxy)
	}
}

// TestOffClusterProxyEnvCloudAPISuffixes asserts NO_PROXY carries the
// cloud-API domain suffixes — a mirror of the konnectivity sidecar's
// IsCloudAPI allowlist — so the bridge dials the OIDC token and JWKS
// endpoints (learned at runtime from the discovery document, e.g.
// oauth2.googleapis.com) directly instead of through the socks5 tunnel.
func TestOffClusterProxyEnvCloudAPISuffixes(t *testing.T) {
	// no issuer in the scheduling template: the suffixes are still present
	dep := DefaultDeployment(
		&operatorsv1.Console{}, &corev1.ConfigMap{}, nil, nil, nil, &corev1.ConfigMap{},
		&corev1.Secret{}, &corev1.Secret{}, &corev1.Secret{},
		&configv1.Proxy{}, &configv1.Infrastructure{},
		placementOptions(), placementScheduling())
	noProxy := envByName(t, dep.Spec.Template.Spec.Containers[0].Env, "NO_PROXY")
	if noProxy == nil {
		t.Fatal("expected a NO_PROXY env")
	}

	// every cloud suffix is carried, and no entry is duplicated
	entries := strings.Split(noProxy.Value, ",")
	for _, suffix := range cloudAPISuffixes {
		if !slices.Contains(entries, suffix) {
			t.Errorf("expected NO_PROXY to carry the cloud suffix %q, got %q", suffix, noProxy.Value)
		}
	}
	seen := map[string]bool{}
	for _, entry := range entries {
		if seen[entry] {
			t.Errorf("duplicate NO_PROXY entry %q in %q", entry, noProxy.Value)
		}
		seen[entry] = true
	}

	// the entries are the exact hosts and suffixes the bridge's
	// http.ProxyFromEnvironment must keep direct. The bare-suffix shape
	// ("domain.com", never "*.domain.com") is what Go's NO_PROXY matcher
	// (x/net/http/httpproxy behind the standard library) treats as matching
	// the host itself and any subdomain; exercising that matcher here would
	// mean vendoring x/net for the test alone, so the emitted value is
	// asserted directly instead.
	wantDirect := append([]string{
		"kube-apiserver.openshift-console.svc", // the guest KAS dial
	}, cloudAPISuffixes...)
	wantDirect = append(wantDirect, "localhost", "127.0.0.1") // the loopback dials
	if !slices.Equal(entries, wantDirect) {
		t.Errorf("expected NO_PROXY entries %v, got %v", wantDirect, entries)
	}
	// a same-tail host that is not under a suffix entry must NOT be listed
	// as direct (it keeps tunneling through the socks5 sidecar)
	for _, host := range []string{"notgoogleapis.com", "thanos-querier.openshift-monitoring.svc"} {
		if slices.Contains(entries, host) {
			t.Errorf("expected %q to keep using the socks5 proxy, but it is in NO_PROXY", host)
		}
	}
}

// customCertSecretWithSANs builds a kubernetes.io/tls secret carrying a
// self-signed certificate whose SANs are the given hosts (the shape of the
// carried guest custom-certificate).
func customCertSecretWithSANs(t *testing.T, name string, hosts ...string) *corev1.Secret {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: hosts[0]},
		DNSNames:     hosts,
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, &template, &template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: api.OperandNamespace()},
		Type:       corev1.SecretTypeTLS,
		Data: map[string][]byte{
			"tls.crt": pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
			"tls.key": pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}),
		},
	}
}

// TestDefaultDeploymentPlacementCustomCert asserts the console bridge's
// serving-cert volume follows the EFFECTIVE serving certificate: the
// fetched secret's name (the carried guest certificate when a custom
// console hostname is active and covered — the operator resolved it before
// the fetch), with the platform secret as the fallback for unnamed or
// absent secrets.
func TestDefaultDeploymentPlacementCustomCert(t *testing.T) {
	// the fetched secret carries the custom name: the volume follows it
	dep := DefaultDeployment(
		&operatorsv1.Console{}, &corev1.ConfigMap{}, nil, nil, nil, &corev1.ConfigMap{},
		&corev1.Secret{}, &corev1.Secret{},
		customCertSecretWithSANs(t, placement.CustomCertSecretName, "custom.example.com"),
		&configv1.Proxy{}, &configv1.Infrastructure{},
		placementOptions(), placementScheduling())
	vol := volumeByName(t, dep.Spec.Template.Spec.Volumes, api.ConsoleServingCertName)
	if vol.Secret == nil || vol.Secret.SecretName != placement.CustomCertSecretName {
		t.Errorf("expected the serving-cert volume backed by the carried custom cert, got %+v", vol)
	}

	// the platform secret (named): the volume follows it too
	dep = DefaultDeployment(
		&operatorsv1.Console{}, &corev1.ConfigMap{}, nil, nil, nil, &corev1.ConfigMap{},
		&corev1.Secret{}, &corev1.Secret{},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "external-api-cert"}},
		&configv1.Proxy{}, &configv1.Infrastructure{},
		placementOptions(), placementScheduling())
	vol = volumeByName(t, dep.Spec.Template.Spec.Volumes, api.ConsoleServingCertName)
	if vol.Secret == nil || vol.Secret.SecretName != "external-api-cert" {
		t.Errorf("expected the serving-cert volume backed by the platform secret, got %+v", vol)
	}

	// an unnamed secret (unit-test shape): the platform flag value
	dep = placementConsoleDeployment(t)
	vol = volumeByName(t, dep.Spec.Template.Spec.Volumes, api.ConsoleServingCertName)
	if vol.Secret == nil || vol.Secret.SecretName != "external-api-cert" {
		t.Errorf("expected the serving-cert volume backed by the platform flag secret, got %+v", vol)
	}
}

// TestDefaultDownloadsDeploymentPlacementCustomCert asserts the downloads
// TLS sidecar's certificate follows the guest DOWNLOADS custom-cert carry
// (its own fixed name, never the console one): when a custom downloads
// hostname is active and the downloads certificate covers it, the sidecar
// mounts the carried secret; otherwise the platform downloads secret
// stays. The console certificate is never consulted for the downloads
// hostname.
func TestDefaultDownloadsDeploymentPlacementCustomCert(t *testing.T) {
	t.Setenv("OAUTH_PROXY_IMAGE", "registry.example/oauth-proxy:latest")
	downloadsCert := customCertSecretWithSANs(t, placement.DownloadsCustomCertSecretName, "dl.example.com")
	// a console certificate that also covers the downloads hostname: it
	// must not move the sidecar off the platform secret
	consoleCert := customCertSecretWithSANs(t, placement.CustomCertSecretName, "custom.example.com", "dl.example.com")

	overriddenCR := &operatorsv1.Console{Spec: operatorsv1.ConsoleSpec{
		Ingress: operatorsv1.ConsoleIngress{ClientDownloadsURL: "https://dl.example.com"},
	}}

	// covered custom downloads hostname: the sidecar mounts the downloads carry
	dep := DefaultDownloadsDeployment(overriddenCR, &configv1.Infrastructure{},
		placementOptions(), placementScheduling(), downloadsCert)
	vol := volumeByName(t, dep.Spec.Template.Spec.Volumes, downloadsServingCertVolume)
	if vol.Secret == nil || vol.Secret.SecretName != placement.DownloadsCustomCertSecretName {
		t.Errorf("expected the TLS sidecar backed by the carried downloads cert, got %+v", vol)
	}

	// (the console certificate is structurally never the sidecar's
	// certificate: the caller reads the downloads carry by its own fixed
	// name — see the carry-registration and controller wiring tests; the
	// resolution here only ever sees the downloads carry)
	_ = consoleCert

	// not covered: the platform downloads secret
	dep = DefaultDownloadsDeployment(overriddenCR, &configv1.Infrastructure{},
		placementOptions(), placementScheduling(),
		customCertSecretWithSANs(t, placement.DownloadsCustomCertSecretName, "other.example.com"))
	vol = volumeByName(t, dep.Spec.Template.Spec.Volumes, downloadsServingCertVolume)
	if vol.Secret == nil || vol.Secret.SecretName != "external-downloads-cert" {
		t.Errorf("expected the TLS sidecar backed by the platform secret, got %+v", vol)
	}

	// carry absent: the platform downloads secret
	dep = DefaultDownloadsDeployment(overriddenCR, &configv1.Infrastructure{},
		placementOptions(), placementScheduling(), nil)
	vol = volumeByName(t, dep.Spec.Template.Spec.Volumes, downloadsServingCertVolume)
	if vol.Secret == nil || vol.Secret.SecretName != "external-downloads-cert" {
		t.Errorf("expected the TLS sidecar backed by the platform secret, got %+v", vol)
	}

	// no downloads override: the platform downloads secret even with a
	// covering carry
	dep = DefaultDownloadsDeployment(&operatorsv1.Console{}, &configv1.Infrastructure{},
		placementOptions(), placementScheduling(), downloadsCert)
	vol = volumeByName(t, dep.Spec.Template.Spec.Volumes, downloadsServingCertVolume)
	if vol.Secret == nil || vol.Secret.SecretName != "external-downloads-cert" {
		t.Errorf("expected the TLS sidecar backed by the platform secret without an override, got %+v", vol)
	}
}

// TestPlacementCustomLogoVolumes asserts the placement-mode logo volume
// rendering: the volume names and mount paths keep the guest source names
// (the console-config references them), while each volume is backed by
// the FIXED copy name the operator writes (placement.LogoCopyDestinations)
// — including the split case, where the theme modes reference different
// ConfigMaps. The legacy customLogoFile API is the masthead slot.
func TestPlacementCustomLogoVolumes(t *testing.T) {
	logoTheme := func(mode operatorsv1.ThemeMode, name string) operatorsv1.Theme {
		return operatorsv1.Theme{Mode: mode, Source: operatorsv1.FileReferenceSource{
			From:      "ConfigMap",
			ConfigMap: &operatorsv1.ConfigMapFileReference{Name: name, Key: "logo.svg"},
		}}
	}
	customization := operatorsv1.ConsoleCustomization{
		Logos: []operatorsv1.Logo{
			{
				Type:   operatorsv1.LogoTypeMasthead,
				Themes: []operatorsv1.Theme{logoTheme(operatorsv1.ThemeModeDark, "guest-dark"), logoTheme(operatorsv1.ThemeModeLight, "guest-light")},
			},
			{
				Type:   operatorsv1.LogoTypeFavicon,
				Themes: []operatorsv1.Theme{logoTheme(operatorsv1.ThemeModeDark, "guest-favicon")},
			},
		},
	}
	cr := &operatorsv1.Console{Spec: operatorsv1.ConsoleSpec{Customization: customization}}
	dep := DefaultDeployment(
		cr,
		&corev1.ConfigMap{},
		nil,
		nil,
		nil,
		&corev1.ConfigMap{},
		&corev1.Secret{},
		&corev1.Secret{},
		&corev1.Secret{},
		&configv1.Proxy{},
		&configv1.Infrastructure{Status: configv1.InfrastructureStatus{APIServerURL: "https://api.guest.example.com:6443"}},
		placementOptions(),
		placementScheduling())
	pod := dep.Spec.Template.Spec

	// the guest-named volumes survive (the mount paths the console-config
	// resolves against), backed by the fixed copy names
	for volumeName, backing := range map[string]string{
		"guest-dark":    "console-custom-logo-masthead-dark",
		"guest-light":   "console-custom-logo-masthead-light",
		"guest-favicon": "console-custom-logo-favicon",
	} {
		volume := volumeByName(t, pod.Volumes, volumeName)
		if volume.ConfigMap == nil || volume.ConfigMap.Name != backing {
			t.Errorf("volume %q must be backed by the fixed copy %q, got %+v", volumeName, backing, volume)
		}
		mounted := false
		for _, mount := range pod.Containers[0].VolumeMounts {
			if mount.Name == volumeName {
				mounted = mount.MountPath == "/var/logo/"+volumeName+"/"
			}
		}
		if !mounted {
			t.Errorf("volume %q must keep its /var/logo/<name>/ mount path", volumeName)
		}
	}

	// the legacy customLogoFile API: the masthead slot under the fixed name
	legacyCR := &operatorsv1.Console{Spec: operatorsv1.ConsoleSpec{Customization: operatorsv1.ConsoleCustomization{
		CustomLogoFile: configv1.ConfigMapFileReference{Name: "legacy-logo", Key: "logo.png"},
	}}}
	legacyDep := DefaultDeployment(
		legacyCR,
		&corev1.ConfigMap{},
		nil,
		nil,
		nil,
		&corev1.ConfigMap{},
		&corev1.Secret{},
		&corev1.Secret{},
		&corev1.Secret{},
		&configv1.Proxy{},
		&configv1.Infrastructure{Status: configv1.InfrastructureStatus{APIServerURL: "https://api.guest.example.com:6443"}},
		placementOptions(),
		placementScheduling())
	legacyVolume := volumeByName(t, legacyDep.Spec.Template.Spec.Volumes, "legacy-logo")
	if legacyVolume.ConfigMap == nil || legacyVolume.ConfigMap.Name != "console-custom-logo-masthead" {
		t.Errorf("the legacy logo volume must be backed by console-custom-logo-masthead, got %+v", legacyVolume)
	}
}
