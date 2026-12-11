package operator

import (
	"context"
	"testing"

	configv1 "github.com/openshift/api/config/v1"
	operatorv1 "github.com/openshift/api/operator/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	corev1listers "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/utils/clock"

	configlistersv1 "github.com/openshift/client-go/config/listers/config/v1"
	listerv1 "github.com/openshift/client-go/console/listers/console/v1"
	operatorlistersv1 "github.com/openshift/client-go/operator/listers/operator/v1"
	"github.com/openshift/library-go/pkg/controller/factory"
	"github.com/openshift/library-go/pkg/operator/events"
	v1helpers "github.com/openshift/library-go/pkg/operator/v1helpers"

	"github.com/openshift/console-operator/pkg/api"
	"github.com/openshift/console-operator/pkg/console/placement"
	secretsub "github.com/openshift/console-operator/pkg/console/subresource/secret"
)

// missingOIDCClientCredentialMessage mirrors the fail-soft arm's message in
// sync_v400 so the regression assertion pins the exact surfaced text.
const missingOIDCClientCredentialMessage = "the guest OIDC client is registered but its runtime credential has not landed yet; authentication is served disabled until it does"

// oauthClientSecretGetCondition digs one condition out of the fake operator
// client's flushed status.
func oauthClientSecretGetCondition(t *testing.T, operatorClient v1helpers.OperatorClient, conditionType string) operatorv1.OperatorCondition {
	t.Helper()
	_, opStatus, _, err := operatorClient.GetOperatorState()
	if err != nil {
		t.Fatalf("failed to read operator status: %v", err)
	}
	for _, condition := range opStatus.Conditions {
		if condition.Type == conditionType {
			return condition
		}
	}
	return operatorv1.OperatorCondition{Type: conditionType}
}

// runSyncV400OAuthCond drives one sync_v400 pass in placement mode with the
// OIDC console client registered, the operand (client secret) lister driven
// by the test's indexer. The sync deliberately stops early (the serving-cert
// secret is absent from the lister), which still flushes every condition
// queued before the return — including OAuthClientSecretGet.
func runSyncV400OAuthCond(t *testing.T, operatorClient v1helpers.OperatorClient, secretsIndexer cache.Indexer) {
	t.Helper()

	kubeClient := fake.NewSimpleClientset()

	consoleIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	if err := consoleIndexer.Add(&operatorv1.Console{ObjectMeta: metav1.ObjectMeta{Name: api.ConfigResourceName}}); err != nil {
		t.Fatal(err)
	}
	featureGateIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	if err := featureGateIndexer.Add(&configv1.FeatureGate{ObjectMeta: metav1.ObjectMeta{Name: api.ConfigResourceName}}); err != nil {
		t.Fatal(err)
	}

	co := &consoleOperator{
		operatorClient:        operatorClient,
		consoleOperatorLister: operatorlistersv1.NewConsoleLister(consoleIndexer),
		featureGateLister:     configlistersv1.NewFeatureGateLister(featureGateIndexer),
		secretsLister:         corev1listers.NewSecretLister(secretsIndexer),
		secretsClient:         kubeClient.CoreV1(),
		configNSSecretLister:  corev1listers.NewSecretLister(cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})),
		configMapClient:       kubeClient.CoreV1(),
		managedNSConfigMapLister: corev1listers.NewConfigMapLister(
			cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})),
		nodeLister: corev1listers.NewNodeLister(
			cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})),
		consolePluginLister: listerv1.NewConsolePluginLister(
			cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})),
		operatorNSConfigMapLister: corev1listers.NewConfigMapLister(
			cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})),
		configRecorder: events.NewInMemoryRecorder("config", clock.RealClock{}),
		placement: &placement.Options{
			Mode:                  placement.ModeControlPlane,
			ServingCertSecretName: "console-tls",
			ConsoleURL:            "https://console.example.com",
		},
	}

	set := configSet{
		Console: &configv1.Console{ObjectMeta: metav1.ObjectMeta{Name: api.ConfigResourceName}},
		Operator: &operatorv1.Console{
			ObjectMeta: metav1.ObjectMeta{Name: api.ConfigResourceName},
			Spec: operatorv1.ConsoleSpec{
				Ingress: operatorv1.ConsoleIngress{
					ConsoleURL: "https://console.example.com",
				},
			},
		},
		Infrastructure: &configv1.Infrastructure{},
		Proxy:          &configv1.Proxy{},
		OAuth:          &configv1.OAuth{},
		Ingress:        &configv1.Ingress{},
		Authn: &configv1.Authentication{
			Spec: configv1.AuthenticationSpec{
				Type: configv1.AuthenticationTypeOIDC,
				OIDCProviders: []configv1.OIDCProvider{{
					OIDCClients: []configv1.OIDCClientConfig{{
						ComponentNamespace: api.ConfigClusterConsoleNamespace,
						ComponentName:      api.OpenShiftConsoleName,
						ClientID:           "console",
					}},
				}},
			},
		},
	}

	syncCtx := factory.NewSyncContext("test", events.NewInMemoryRecorder("test", clock.RealClock{}))
	// the error return is the expected early exit at the serving-cert Get;
	// the conditions queued before it are what this test asserts on
	_ = co.sync_v400(context.Background(), syncCtx, set.Operator, set)
}

// TestSyncV400OAuthClientSecretGetConditionCoversTheFailSoftLifecycle pins
// the OAuthClientSecretGet condition behavior of the placement-mode
// operand-secret Get:
//
//   - NotFound with the guest OIDC client registered must surface the
//     MissingOIDCClientCredential Degraded condition (fail-soft arm, exact
//     message) so the bootstrap window is visible on the CR — unchanged.
//   - once the carried operand secret lands, the very next sync must emit
//     the healthy OAuthClientSecretGet condition on the found path,
//     clearing the previously latched Degraded condition: the fossil left
//     behind on gcp-1352-v3 could never clear because the found path
//     stopped emitting the condition entirely.
func TestSyncV400OAuthClientSecretGetConditionCoversTheFailSoftLifecycle(t *testing.T) {
	api.SetOperandNamespace("clusters-test")
	t.Cleanup(func() { api.SetOperandNamespace("") })

	operatorClient := v1helpers.NewFakeOperatorClient(
		&operatorv1.OperatorSpec{ManagementState: operatorv1.Managed},
		&operatorv1.OperatorStatus{},
		nil,
	)

	secretsIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})

	// bootstrap window: the operand secret has not landed yet, but the
	// guest OIDC client registration is visible — fail-soft latches the
	// explicit Degraded condition
	runSyncV400OAuthCond(t, operatorClient, secretsIndexer)

	degraded := oauthClientSecretGetCondition(t, operatorClient, "OAuthClientSecretGetDegraded")
	if degraded.Status != operatorv1.ConditionTrue {
		t.Fatalf("before the secret lands: OAuthClientSecretGetDegraded = %s, want True (fail-soft arm)", degraded.Status)
	}
	if degraded.Reason != "MissingOIDCClientCredential" {
		t.Errorf("before the secret lands: OAuthClientSecretGetDegraded reason = %q, want MissingOIDCClientCredential", degraded.Reason)
	}
	if degraded.Message != missingOIDCClientCredentialMessage {
		t.Errorf("before the secret lands: OAuthClientSecretGetDegraded message = %q, want %q", degraded.Message, missingOIDCClientCredentialMessage)
	}

	// the operand carry lands: the oauthclientsecret controller has copied
	// the guest OIDC client secret into the operand namespace
	landed := secretsub.Stub()
	landed.Namespace = api.OperandNamespace()
	landed.Data = map[string][]byte{"clientSecret": []byte("top-secret")}
	if err := secretsIndexer.Add(landed); err != nil {
		t.Fatal(err)
	}

	// next sync: the found path must emit the healthy arm — the latched
	// condition from the window above is cleared on the very same
	// ClusterOperator status
	runSyncV400OAuthCond(t, operatorClient, secretsIndexer)

	degraded = oauthClientSecretGetCondition(t, operatorClient, "OAuthClientSecretGetDegraded")
	if degraded.Status != operatorv1.ConditionFalse {
		t.Errorf("after the secret lands: OAuthClientSecretGetDegraded = %s, want False (the fossil must clear; got reason %q message %q)",
			degraded.Status, degraded.Reason, degraded.Message)
	}
	if degraded.Reason != "" || degraded.Message != "" {
		t.Errorf("after the secret lands: OAuthClientSecretGetDegraded reason %q and message %q must be empty", degraded.Reason, degraded.Message)
	}
	progressing := oauthClientSecretGetCondition(t, operatorClient, "OAuthClientSecretGetProgressing")
	if progressing.Status != operatorv1.ConditionFalse {
		t.Errorf("after the secret lands: OAuthClientSecretGetProgressing = %s, want False", progressing.Status)
	}
}
