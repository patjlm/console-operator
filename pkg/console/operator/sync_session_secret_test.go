package operator

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	corev1listers "k8s.io/client-go/listers/core/v1"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	clocktesting "k8s.io/utils/clock/testing"

	configv1 "github.com/openshift/api/config/v1"
	operatorv1 "github.com/openshift/api/operator/v1"

	"github.com/openshift/console-operator/pkg/api"
	"github.com/openshift/console-operator/pkg/console/placement"
	secretsub "github.com/openshift/console-operator/pkg/console/subresource/secret"
	utilsub "github.com/openshift/console-operator/pkg/console/subresource/util"
	"github.com/openshift/library-go/pkg/operator/events"
	"k8s.io/utils/clock"
)

// sessionSecretTestEnv wires a consoleOperator against one fake clientset
// standing in for the deployment API, with a lister the test fills by hand
// (simulating the name-scoped operand informer cache).
type sessionSecretTestEnv struct {
	co       *consoleOperator
	client   *fake.Clientset
	indexer  cache.Indexer
	recorder events.Recorder
}

func newSessionSecretTestEnv(t *testing.T, placementOpts *placement.Options) *sessionSecretTestEnv {
	t.Helper()
	// dual mode disables Console owner refs on operand objects (the CR
	// lives on the config API); mirror the starter's startup call
	if placement.Enabled(placementOpts) {
		utilsub.SetOwnerRefsEnabled(false)
		t.Cleanup(func() { utilsub.SetOwnerRefsEnabled(true) })
	}
	client := fake.NewSimpleClientset()
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	return &sessionSecretTestEnv{
		co: &consoleOperator{
			secretsClient: client.CoreV1(),
			secretsLister: corev1listers.NewSecretLister(indexer),
			placement:     placementOpts,
		},
		client:   client,
		indexer:  indexer,
		recorder: events.NewInMemoryRecorder("test", clocktesting.NewFakePassiveClock(time.Now())),
	}
}

// placementOptions returns control-plane placement options; the session
// secret has no dependencies to fail soft on (the operator generates the
// keys itself).
func placementOptions() *placement.Options {
	return &placement.Options{Mode: placement.ModeControlPlane, ServingCertSecretName: "console-tls"}
}

func (e *sessionSecretTestEnv) sync() (*corev1.Secret, error) {
	operatorConfig := &operatorv1.Console{ObjectMeta: metav1.ObjectMeta{Name: api.ConfigResourceName, UID: "test-uid"}}
	return e.co.syncSessionSecret(context.Background(), operatorConfig, e.recorder)
}

// informerSeeds simulates the informer cache observing the secret.
func (e *sessionSecretTestEnv) informerSeeds(secret *corev1.Secret) {
	e.indexer.Add(secret)
}

// countWrites installs reactors counting create and update calls on
// secrets and returns a func reading the counters.
func (e *sessionSecretTestEnv) countWrites() func() (creates, updates int) {
	creates, updates := 0, 0
	e.client.PrependReactor("create", "secrets", func(action clienttesting.Action) (bool, runtime.Object, error) {
		creates++
		return false, nil, nil
	})
	e.client.PrependReactor("update", "secrets", func(action clienttesting.Action) (bool, runtime.Object, error) {
		updates++
		return false, nil, nil
	})
	return func() (int, int) { return creates, updates }
}

// In placement mode the operator creates the session secret in the
// operand (HCP) namespace, carrying both the current and the previous key
// pair the bridge reads from /var/session-secret.
func TestSyncSessionSecretPlacementCreatesInOperandNamespace(t *testing.T) {
	api.SetOperandNamespace("clusters-test")
	t.Cleanup(func() { api.SetOperandNamespace("") })

	env := newSessionSecretTestEnv(t, placementOptions())

	secret, err := env.sync()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if secret.Namespace != "clusters-test" {
		t.Errorf("secret namespace = %q, want the operand namespace %q", secret.Namespace, "clusters-test")
	}
	if secret.Name != api.SessionSecretName {
		t.Errorf("secret name = %q, want %q", secret.Name, api.SessionSecretName)
	}
	for _, key := range []string{"sessionEncryptionKey", "sessionAuthenticationKey", "previousSessionEncryptionKey", "previousSessionAuthenticationKey"} {
		if len(secret.Data[key]) == 0 {
			t.Errorf("secret data key %q missing", key)
		}
	}
	if string(secret.Data["previousSessionEncryptionKey"]) != string(secret.Data["sessionEncryptionKey"]) {
		t.Error("previousSessionEncryptionKey should be seeded from the current key")
	}
	if string(secret.Data["previousSessionAuthenticationKey"]) != string(secret.Data["sessionAuthenticationKey"]) {
		t.Error("previousSessionAuthenticationKey should be seeded from the current key")
	}
	// no owner refs in dual mode: the Console CR lives on the config API
	if len(secret.OwnerReferences) != 0 {
		t.Errorf("secret carries %d owner refs, want 0 in placement mode", len(secret.OwnerReferences))
	}

	// the secret is readable back from the (deployment) client
	got, err := env.client.CoreV1().Secrets("clusters-test").Get(context.Background(), api.SessionSecretName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("secret missing on the deployment client: %v", err)
	}
	if len(got.Data["sessionEncryptionKey"]) == 0 {
		t.Error("applied secret has no sessionEncryptionKey")
	}
}

// The existing session secret must be preserved across syncs: regenerating
// the keys would invalidate every user session. A second sync with the
// informer cache populated must not write at all.
func TestSyncSessionSecretPlacementPreservesExistingSecret(t *testing.T) {
	api.SetOperandNamespace("clusters-test")
	t.Cleanup(func() { api.SetOperandNamespace("") })

	env := newSessionSecretTestEnv(t, placementOptions())

	first, err := env.sync()
	if err != nil {
		t.Fatalf("first sync: %v", err)
	}
	env.informerSeeds(first.DeepCopy())

	writes := env.countWrites()
	second, err := env.sync()
	if err != nil {
		t.Fatalf("second sync: %v", err)
	}
	if creates, updates := writes(); creates != 0 || updates != 0 {
		t.Errorf("second sync wrote to the secret (creates=%d updates=%d); existing keys must be preserved", creates, updates)
	}
	for _, key := range []string{"sessionEncryptionKey", "sessionAuthenticationKey", "previousSessionEncryptionKey", "previousSessionAuthenticationKey"} {
		if string(second.Data[key]) != string(first.Data[key]) {
			t.Errorf("key %q changed across syncs; sessions would be invalidated", key)
		}
	}
}

// A pre-existing placement-mode secret from before the previous-key
// seeding (the live finding's shape: current keys only) is backfilled
// once with previous keys equal to the current ones and left stable
// afterwards.
func TestSyncSessionSecretPlacementBackfillsPreviousKeysOnce(t *testing.T) {
	api.SetOperandNamespace("clusters-test")
	t.Cleanup(func() { api.SetOperandNamespace("") })

	env := newSessionSecretTestEnv(t, placementOptions())

	// the live shape: valid current keys, no previous keys (the API
	// server defaults the type to Opaque on create; the fake does not)
	existing := secretsub.DefaultSessionSecret(&operatorv1.Console{ObjectMeta: metav1.ObjectMeta{Name: api.ConfigResourceName, UID: "test-uid"}})
	existing.Type = corev1.SecretTypeOpaque
	delete(existing.Data, "previousSessionEncryptionKey")
	delete(existing.Data, "previousSessionAuthenticationKey")
	if _, err := env.client.CoreV1().Secrets("clusters-test").Create(context.Background(), existing, metav1.CreateOptions{}); err != nil {
		t.Fatalf("seeding existing secret: %v", err)
	}
	env.informerSeeds(existing.DeepCopy())

	writes := env.countWrites()
	updated, err := env.sync()
	if err != nil {
		t.Fatalf("sync over existing secret: %v", err)
	}
	if creates, updates := writes(); creates != 0 || updates != 1 {
		t.Errorf("backfill wrote creates=%d updates=%d, want 0/1", creates, updates)
	}
	if string(updated.Data["previousSessionEncryptionKey"]) != string(updated.Data["sessionEncryptionKey"]) {
		t.Error("previousSessionEncryptionKey not backfilled from the current key")
	}
	if string(updated.Data["sessionAuthenticationKey"]) != string(existing.Data["sessionAuthenticationKey"]) {
		t.Error("current sessionAuthenticationKey changed during backfill; sessions would be invalidated")
	}

	// stable from the next sync on
	env.informerSeeds(updated.DeepCopy())
	writes = env.countWrites()
	again, err := env.sync()
	if err != nil {
		t.Fatalf("sync after backfill: %v", err)
	}
	if creates, updates := writes(); creates != 0 || updates != 0 {
		t.Errorf("post-backfill sync wrote creates=%d updates=%d, want 0/0", creates, updates)
	}
	if string(again.Data["sessionEncryptionKey"]) != string(updated.Data["sessionEncryptionKey"]) {
		t.Error("sessionEncryptionKey changed after backfill")
	}
}

// In placement mode the bridge Deployment mounts the session secret at
// /var/session-secret, with the current + previous key files the bridge
// reads for cookie handling and rotation.
func TestSyncDeploymentPlacementMountsSessionSecret(t *testing.T) {
	api.SetOperandNamespace("clusters-test")
	t.Cleanup(func() { api.SetOperandNamespace("") })

	const withSidecar = `
replicas: 1
konnectivitySidecar:
  image: registry.example/cpo:latest
`
	_, lister := schedulingTemplateCM(t, withSidecar)
	co, kubeClient := newSchedulingTestOperator(lister)

	sessionSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: api.SessionSecretName, Namespace: "clusters-test", ResourceVersion: "100"},
		Data: map[string][]byte{
			"sessionEncryptionKey":             []byte("0123456789abcdef0123456789abcdef"),
			"sessionAuthenticationKey":         []byte("0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"),
			"previousSessionEncryptionKey":     []byte("0123456789abcdef0123456789abcdef"),
			"previousSessionAuthenticationKey": []byte("0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"),
		},
	}

	dep, _, err := co.SyncDeployment(
		context.Background(),
		&operatorv1.Console{ObjectMeta: metav1.ObjectMeta{Name: api.ConfigResourceName}},
		&corev1.ConfigMap{},
		nil, nil, nil, &corev1.ConfigMap{},
		nil, sessionSecret, &corev1.Secret{},
		&configv1.Proxy{},
		&configv1.Infrastructure{Status: configv1.InfrastructureStatus{APIServerURL: "https://api.guest.example.com:6443"}},
		nil,
		events.NewInMemoryRecorder("test", clock.RealClock{}),
	)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var volFound, mountFound bool
	for _, v := range dep.Spec.Template.Spec.Volumes {
		if v.Name == api.SessionSecretName {
			volFound = true
			if v.Secret == nil || v.Secret.SecretName != api.SessionSecretName {
				t.Errorf("session-secret volume not backed by the %s secret", api.SessionSecretName)
			}
		}
	}
	for _, m := range dep.Spec.Template.Spec.Containers[0].VolumeMounts {
		if m.Name == api.SessionSecretName && m.MountPath == "/var/session-secret" {
			mountFound = true
		}
	}
	if !volFound {
		t.Error("session-secret volume missing from the placement-mode bridge Deployment")
	}
	if !mountFound {
		t.Error("/var/session-secret mount missing from the placement-mode bridge container")
	}
	// the rv annotation rolls the deployment when the secret changes
	if got := dep.Spec.Template.ObjectMeta.Annotations["console.openshift.io/session-secret-version"]; got != "100" {
		t.Errorf("session-secret-version annotation = %q, want the secret's resource version %q", got, "100")
	}

	// the applied deployment is readable back from the (deployment) client
	// in the operand namespace
	if _, err := kubeClient.AppsV1().Deployments("clusters-test").Get(
		context.Background(), api.OpenShiftConsoleDeploymentName, metav1.GetOptions{}); err != nil {
		t.Fatalf("bridge Deployment missing in the operand namespace: %v", err)
	}
}

// Cluster mode is unchanged: a fresh secret keeps the upstream shape
// (current keys only — previous keys appear solely through rotation), and
// a valid existing secret is never rewritten.
func TestSyncSessionSecretClusterModeUnchanged(t *testing.T) {
	env := newSessionSecretTestEnv(t, nil)

	created, err := env.sync()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(created.Data["previousSessionEncryptionKey"]) != 0 || len(created.Data["previousSessionAuthenticationKey"]) != 0 {
		t.Error("cluster-mode fresh secret must not carry previous keys (upstream shape)")
	}

	env.informerSeeds(created.DeepCopy())
	writes := env.countWrites()
	again, err := env.sync()
	if err != nil {
		t.Fatalf("second sync: %v", err)
	}
	if creates, updates := writes(); creates != 0 || updates != 0 {
		t.Errorf("second sync wrote creates=%d updates=%d, want 0/0", creates, updates)
	}
	if string(again.Data["sessionEncryptionKey"]) != string(created.Data["sessionEncryptionKey"]) {
		t.Error("sessionEncryptionKey changed across syncs in cluster mode")
	}
}
