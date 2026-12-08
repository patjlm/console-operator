package operator

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"strings"
	"testing"
	"time"

	configv1 "github.com/openshift/api/config/v1"
	operatorv1 "github.com/openshift/api/operator/v1"
	configlistersv1 "github.com/openshift/client-go/config/listers/config/v1"
	operatorlistersv1 "github.com/openshift/client-go/operator/listers/operator/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	corev1listers "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"

	"github.com/openshift/console-operator/pkg/api"
	"github.com/openshift/console-operator/pkg/console/placement"
)

// carryCR builds a raw Console CR with the given spec.route.secret
// reference and URL overrides.
func carryCR(secretName, consoleURL, downloadsURL string) *operatorv1.Console {
	return &operatorv1.Console{
		ObjectMeta: metav1.ObjectMeta{Name: api.ConfigResourceName},
		Spec: operatorv1.ConsoleSpec{
			OperatorSpec: operatorv1.OperatorSpec{ManagementState: operatorv1.Managed},
			Route:        operatorv1.ConsoleConfigRoute{Secret: configv1.SecretNameReference{Name: secretName}},
			Ingress:      operatorv1.ConsoleIngress{ConsoleURL: consoleURL, ClientDownloadsURL: downloadsURL},
		},
	}
}

// tlsSecret builds a kubernetes.io/tls secret whose certificate covers the
// given hosts.
func tlsSecret(namespace, name string, hosts ...string) *corev1.Secret {
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	template := x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: hosts[0]},
		DNSNames:     hosts,
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, &template, &template, &key.PublicKey, key)
	if err != nil {
		panic(err)
	}
	keyDER, _ := x509.MarshalECPrivateKey(key)
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Type:       corev1.SecretTypeTLS,
		Data: map[string][]byte{
			"tls.crt": pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
			"tls.key": pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}),
		},
	}
}

// newCarryTestOperator builds a placement-mode consoleOperator whose
// operand secret lister and fake client serve the given operand secrets,
// whose config-namespace (openshift-config) secret lister serves the given
// sources, and whose raw Console CR is the given one.
func newCarryTestOperator(t *testing.T, cr *operatorv1.Console, sources, operandSecrets []*corev1.Secret) (*consoleOperator, *fake.Clientset) {
	t.Helper()
	operandIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	sourceIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	crIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	if err := crIndexer.Add(cr); err != nil {
		t.Fatal(err)
	}
	kubeClient := fake.NewSimpleClientset()
	for _, s := range sources {
		if err := sourceIndexer.Add(s); err != nil {
			t.Fatal(err)
		}
	}
	for _, s := range operandSecrets {
		if err := operandIndexer.Add(s); err != nil {
			t.Fatal(err)
		}
		if _, err := kubeClient.CoreV1().Secrets(s.Namespace).Create(context.Background(), s, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	co := &consoleOperator{
		secretsLister:         corev1listers.NewSecretLister(operandIndexer),
		secretsClient:         kubeClient.CoreV1(),
		configNSSecretLister:  corev1listers.NewSecretLister(sourceIndexer),
		consoleOperatorLister: operatorlistersv1.NewConsoleLister(crIndexer),
		placement: &placement.Options{
			Mode:                  placement.ModeControlPlane,
			ServingCertSecretName: "console-tls",
			ConsoleURL:            "https://console.example.com",
			DownloadsURL:          "https://downloads.example.com",
			DownloadsTLSProxy:     true,
		},
	}
	return co, kubeClient
}

// operandSecret reads a secret from the fake clientset.
func operandSecret(t *testing.T, kubeClient *fake.Clientset, name string) *corev1.Secret {
	t.Helper()
	secret, err := kubeClient.CoreV1().Secrets(api.OperandNamespace()).Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		return nil
	}
	return secret
}

// TestSyncCustomCertCarry performs the full carry: a valid guest source is
// mirrored into the marked staged secret and, when admissible, into the
// marked effective (mounted) secret; the carries follow the reference and
// the fixed downloads source; a cleared reference or a missing source
// clears both copies.
func TestSyncCustomCertCarry(t *testing.T) {
	cr := carryCR("guest-cert", "https://custom.example.com", "https://downloads.example.com")
	consoleSource := tlsSecret(placement.CustomCertSourceNamespace, "guest-cert", "custom.example.com")
	downloadsSource := tlsSecret(placement.CustomCertSourceNamespace, placement.DownloadsCustomCertSourceName, "custom.example.com")

	co, kubeClient := newCarryTestOperator(t, cr, []*corev1.Secret{consoleSource, downloadsSource}, nil)
	if err, reason, rejections := co.SyncCustomCert(context.Background()); err != nil || reason != "" || rejections != nil {
		t.Fatalf("SyncCustomCert failed: %v (%s, %v)", err, reason, rejections)
	}

	staged := operandSecret(t, kubeClient, placement.CustomCertStagedSecretName)
	if staged == nil {
		t.Fatal("expected the staged console carry")
	}
	if !placement.IsManagedCopy(staged) {
		t.Error("the staged copy must carry the managed-copy mark")
	}
	if string(staged.Data["tls.crt"]) != string(consoleSource.Data["tls.crt"]) {
		t.Error("the staged copy must mirror the guest source verbatim")
	}
	effective := operandSecret(t, kubeClient, placement.CustomCertSecretName)
	if effective == nil {
		t.Fatal("expected the effective console carry")
	}
	if !placement.IsManagedCopy(effective) || effective.Type != corev1.SecretTypeTLS {
		t.Error("the effective copy must be a marked kubernetes.io/tls secret")
	}
	if string(effective.Data["tls.crt"]) != string(consoleSource.Data["tls.crt"]) {
		t.Error("the effective copy must carry the validated key pair")
	}
	if got := operandSecret(t, kubeClient, placement.DownloadsCustomCertSecretName); got == nil || !placement.IsManagedCopy(got) {
		t.Error("expected the marked effective downloads carry from the fixed-name source")
	}

	// a cleared reference clears the console carry (staged and effective,
	// only when marked); the downloads carry is unaffected
	cleared := carryCR("", "https://custom.example.com", "https://downloads.example.com")
	co, kubeClient = newCarryTestOperator(t, cleared,
		[]*corev1.Secret{downloadsSource},
		[]*corev1.Secret{
			markCopy(tlsSecret(api.OperandNamespace(), placement.CustomCertStagedSecretName, "custom.example.com")),
			markCopy(tlsSecret(api.OperandNamespace(), placement.CustomCertSecretName, "custom.example.com")),
		})
	if err, reason, rejections := co.SyncCustomCert(context.Background()); err != nil || reason != "" || rejections != nil {
		t.Fatalf("SyncCustomCert failed: %v (%s, %v)", err, reason, rejections)
	}
	if operandSecret(t, kubeClient, placement.CustomCertStagedSecretName) != nil || operandSecret(t, kubeClient, placement.CustomCertSecretName) != nil {
		t.Error("a cleared reference must delete the staged and effective console copies")
	}
	if operandSecret(t, kubeClient, placement.DownloadsCustomCertSecretName) == nil {
		t.Error("the downloads carry must be unaffected by the console reference clearing")
	}

	// a source the guest has not created yet clears the downloads carry
	co, kubeClient = newCarryTestOperator(t, carryCR("", "", ""),
		nil,
		[]*corev1.Secret{markCopy(tlsSecret(api.OperandNamespace(), placement.DownloadsCustomCertStagedSecretName, "custom.example.com"))})
	if err, reason, rejections := co.SyncCustomCert(context.Background()); err != nil || reason != "" || rejections != nil {
		t.Fatalf("SyncCustomCert failed: %v (%s, %v)", err, reason, rejections)
	}
	if operandSecret(t, kubeClient, placement.DownloadsCustomCertStagedSecretName) != nil {
		t.Error("a missing source must delete the staged downloads copy")
	}

	// outside placement mode nothing is carried
	clusterMode := &consoleOperator{placement: nil}
	if err, reason, rejections := clusterMode.SyncCustomCert(context.Background()); err != nil || reason != "" || rejections != nil {
		t.Fatalf("SyncCustomCert failed: %v (%s, %v)", err, reason, rejections)
	}
}

// markCopy marks a secret as an operator-written copy.
func markCopy(secret *corev1.Secret) *corev1.Secret {
	placement.MarkManagedCopy(secret)
	return secret
}

// TestSyncCustomCertCarryValidation asserts the carry gate end to end: a
// certificate covering both resolved hostnames, or a mismatched key pair,
// is staged (never mounted) but never written into the effective secret,
// and the rejection is returned as a clamp reason.
func TestSyncCustomCertCarryValidation(t *testing.T) {
	cr := carryCR("guest-cert", "https://custom.example.com", "https://dl.example.com")

	// one certificate covering both resolved hostnames
	bothSource := tlsSecret(placement.CustomCertSourceNamespace, "guest-cert", "custom.example.com", "dl.example.com")
	co, kubeClient := newCarryTestOperator(t, cr, []*corev1.Secret{bothSource}, nil)
	err, reason, rejections := co.SyncCustomCert(context.Background())
	if err != nil || reason != "" {
		t.Fatalf("SyncCustomCert failed: %v (%s)", err, reason)
	}
	if len(rejections) != 1 || !strings.Contains(rejections[0], "rejected at carry") {
		t.Fatalf("expected one carry rejection reason, got %v", rejections)
	}
	if operandSecret(t, kubeClient, placement.CustomCertStagedSecretName) == nil {
		t.Error("the staged mirror is written whatever the material (it is never mounted)")
	}
	if operandSecret(t, kubeClient, placement.CustomCertSecretName) != nil {
		t.Fatal("a certificate covering both hostnames must never be written into the effective name")
	}

	// a previously admissible carry is withdrawn when the material becomes
	// both-covering (the downloads override moves under the certificate's
	// SANs)
	co, kubeClient = newCarryTestOperator(t, cr, []*corev1.Secret{bothSource},
		[]*corev1.Secret{markCopy(tlsSecret(api.OperandNamespace(), placement.CustomCertSecretName, "custom.example.com"))})
	if err, reason, _ := co.SyncCustomCert(context.Background()); err != nil || reason != "" {
		t.Fatalf("SyncCustomCert failed: %v (%s)", err, reason)
	}
	if operandSecret(t, kubeClient, placement.CustomCertSecretName) != nil {
		t.Fatal("the previously admissible effective copy must be withdrawn on rejection")
	}

	// a mismatched key pair is rejected with the specific reason
	broken := tlsSecret(placement.CustomCertSourceNamespace, "guest-cert", "custom.example.com")
	other := tlsSecret(placement.CustomCertSourceNamespace, "other", "elsewhere.example.com")
	broken.Data["tls.key"] = other.Data["tls.key"]
	co, kubeClient = newCarryTestOperator(t, cr, []*corev1.Secret{broken}, nil)
	err, reason, rejections = co.SyncCustomCert(context.Background())
	if err != nil || reason != "" {
		t.Fatalf("SyncCustomCert failed: %v (%s)", err, reason)
	}
	if len(rejections) != 1 || !strings.Contains(rejections[0], "private key does not match") {
		t.Fatalf("expected the key-pair rejection reason, got %v", rejections)
	}
	if operandSecret(t, kubeClient, placement.CustomCertSecretName) != nil {
		t.Fatal("a mismatched key pair must never be written into the effective name")
	}
}

// TestSyncCustomCertCarryMarkedApply asserts the carry write path is a
// marked apply: an existing marked copy is updated to the new material
// (kept marked), and a cleared reference deletes only marked copies — an
// unmarked object under a carry name is never deleted.
func TestSyncCustomCertCarryMarkedApply(t *testing.T) {
	cr := carryCR("guest-cert", "https://custom.example.com", "https://downloads.example.com")
	source := tlsSecret(placement.CustomCertSourceNamespace, "guest-cert", "custom.example.com")

	// an existing marked copy with stale material is updated in place
	stale := tlsSecret(api.OperandNamespace(), placement.CustomCertSecretName, "stale.example.com")
	co, kubeClient := newCarryTestOperator(t, cr, []*corev1.Secret{source}, []*corev1.Secret{markCopy(stale)})
	if err, reason, rejections := co.SyncCustomCert(context.Background()); err != nil || reason != "" || rejections != nil {
		t.Fatalf("SyncCustomCert failed: %v (%s, %v)", err, reason, rejections)
	}
	updated := operandSecret(t, kubeClient, placement.CustomCertSecretName)
	if updated == nil || !placement.IsManagedCopy(updated) {
		t.Fatal("expected the marked effective carry to remain")
	}
	if string(updated.Data["tls.crt"]) != string(source.Data["tls.crt"]) {
		t.Error("an existing marked copy must be updated to the new material")
	}

	// a cleared reference deletes only marked copies: the unmarked object
	// under the carry name is left alone
	unmarked := tlsSecret(api.OperandNamespace(), placement.CustomCertStagedSecretName, "custom.example.com")
	co, kubeClient = newCarryTestOperator(t, carryCR("", "", ""), nil, []*corev1.Secret{unmarked})
	if err, reason, rejections := co.SyncCustomCert(context.Background()); err != nil || reason != "" || rejections != nil {
		t.Fatalf("SyncCustomCert failed: %v (%s, %v)", err, reason, rejections)
	}
	if operandSecret(t, kubeClient, placement.CustomCertStagedSecretName) == nil {
		t.Error("a cleared reference must not delete an unmarked object under the carry name")
	}
}

// TestCustomCertStateFailSoft asserts the operand-side carried-certificate
// state read is fail-soft: absent secrets yield nil (the platform
// certificate stays in effect for that endpoint), present secrets are
// resolved by their fixed names.
func TestCustomCertStateFailSoft(t *testing.T) {
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	infraIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	if err := infraIndexer.Add(&configv1.Infrastructure{
		ObjectMeta: metav1.ObjectMeta{Name: api.ConfigResourceName},
		Status:     configv1.InfrastructureStatus{APIServerURL: "https://api.my-cluster.example.com"},
	}); err != nil {
		t.Fatal(err)
	}
	co := &consoleOperator{
		secretsLister:        corev1listers.NewSecretLister(indexer),
		infrastructureLister: configlistersv1.NewInfrastructureLister(infraIndexer),
		placement: &placement.Options{
			Mode:                  placement.ModeControlPlane,
			ServingCertSecretName: "console-tls",
			ConsoleURL:            "https://console.example.com",
			DownloadsTLSProxy:     true,
		},
	}

	state := co.customCertState()
	if state.Console != nil || state.Downloads != nil {
		t.Errorf("expected an empty fail-soft state, got %+v", state)
	}
	if state.PlatformDomain != "my-cluster.example.com" {
		t.Errorf("expected the platform domain derived from the Infrastructure apiServerURL, got %q", state.PlatformDomain)
	}

	for _, name := range []string{
		placement.CustomCertSecretName,
		placement.DownloadsCustomCertSecretName,
	} {
		if err := indexer.Add(&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: api.OperandNamespace()}}); err != nil {
			t.Fatal(err)
		}
	}
	state = co.customCertState()
	if state.Console == nil || state.Downloads == nil {
		t.Errorf("expected both carry names resolved, got %+v", state)
	}
}
