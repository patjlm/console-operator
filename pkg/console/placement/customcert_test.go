package placement

import (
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
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/openshift/console-operator/pkg/api"
)

// tlsSecretWithSANs builds a kubernetes.io/tls secret carrying a
// self-signed certificate whose SANs are the given hosts.
func tlsSecretWithSANs(t *testing.T, name string, hosts ...string) *corev1.Secret {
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
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "operand"},
		Type:       corev1.SecretTypeTLS,
		Data: map[string][]byte{
			"tls.crt": pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
			"tls.key": pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}),
		},
	}
}

// certState builds the certificate state for the retraction tests: the
// two guest carries.
func certState(consoleCert, downloadsCert *corev1.Secret) CustomCertState {
	return CustomCertState{
		Console:   consoleCert,
		Downloads: downloadsCert,
	}
}

// customCR builds an already-CampConsole-sanitized CR (platform defaults
// filled) with the given URL overrides.
func customCR(consoleURL, downloadsURL string) *operatorv1.Console {
	return &operatorv1.Console{Spec: operatorv1.ConsoleSpec{
		OperatorSpec: operatorv1.OperatorSpec{ManagementState: operatorv1.Managed},
		Ingress: operatorv1.ConsoleIngress{
			ConsoleURL:         consoleURL,
			ClientDownloadsURL: downloadsURL,
		},
	}}
}

// TestClampCustomCertHostnamesAtomicSwitch asserts the per-endpoint atomic
// switch: a custom hostname applies ONLY when its covering guest
// certificate is available and valid; otherwise the endpoint stays on the
// platform hostname (and the platform certificate), with a clamp reason —
// never the custom hostname with a non-covering certificate.
func TestClampCustomCertHostnamesAtomicSwitch(t *testing.T) {
	opts := controlPlaneOptions() // console https://console.example.com, downloads https://downloads.example.com
	consoleCert := tlsSecretWithSANs(t, CustomCertSecretName, "custom.example.com")
	downloadsCert := tlsSecretWithSANs(t, DownloadsCustomCertSecretName, "dl.example.com")

	cases := []struct {
		name         string
		consoleURL   string
		downloadsURL string
		state        CustomCertState
		wantConsole  string
		wantDownload string
		wantReasons  []string
	}{
		{
			name:         "both covered: both custom hostnames apply",
			consoleURL:   "https://custom.example.com",
			downloadsURL: "https://dl.example.com",
			state:        certState(consoleCert, downloadsCert),
			wantConsole:  "https://custom.example.com",
			wantDownload: "https://dl.example.com",
		},
		{
			name:         "console carry absent: console hostname withheld, downloads unaffected",
			consoleURL:   "https://custom.example.com",
			downloadsURL: "https://dl.example.com",
			state:        certState(nil, downloadsCert),
			wantConsole:  opts.ConsoleURL,
			wantDownload: "https://dl.example.com",
			wantReasons:  []string{clampCustomCertConsole},
		},
		{
			name:         "downloads carry absent: downloads hostname withheld, console unaffected",
			consoleURL:   "https://custom.example.com",
			downloadsURL: "https://dl.example.com",
			state:        certState(consoleCert, nil),
			wantConsole:  "https://custom.example.com",
			wantDownload: opts.DownloadsURL,
			wantReasons:  []string{clampCustomCertDownloads},
		},
		{
			name:         "wrong certificate per endpoint: both withheld (per-hostname separation)",
			consoleURL:   "https://custom.example.com",
			downloadsURL: "https://dl.example.com",
			state:        certState(downloadsCert, consoleCert), // swapped: each covers the OTHER hostname
			wantConsole:  opts.ConsoleURL,
			wantDownload: opts.DownloadsURL,
			wantReasons:  []string{clampCustomCertConsole, clampCustomCertDownloads},
		},
		{
			name:         "the console certificate never covers the downloads hostname",
			consoleURL:   "https://custom.example.com",
			downloadsURL: "https://dl.example.com",
			state:        certState(tlsSecretWithSANs(t, CustomCertSecretName, "custom.example.com", "dl.example.com"), nil),
			wantConsole:  "https://custom.example.com",
			wantDownload: opts.DownloadsURL,
			wantReasons:  []string{clampCustomCertDownloads},
		},
		{
			name:         "no overrides: no clamps, no carries needed",
			consoleURL:   "",
			downloadsURL: "",
			state:        certState(nil, nil),
			wantConsole:  opts.ConsoleURL,
			wantDownload: opts.DownloadsURL,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// pre-clamp: an empty guest field means the platform value the
			// retraction expects on the sanitized CR
			cr := customCR(tc.consoleURL, tc.downloadsURL)
			if tc.consoleURL == "" {
				cr.Spec.Ingress.ConsoleURL = opts.ConsoleURL
			}
			if tc.downloadsURL == "" {
				cr.Spec.Ingress.ClientDownloadsURL = opts.DownloadsURL
			}
			out, reasons := ClampCustomCertHostnames(cr, tc.state, opts)
			if out.Spec.Ingress.ConsoleURL != tc.wantConsole {
				t.Errorf("consoleURL = %q, want %q", out.Spec.Ingress.ConsoleURL, tc.wantConsole)
			}
			if out.Spec.Ingress.ClientDownloadsURL != tc.wantDownload {
				t.Errorf("clientDownloadsURL = %q, want %q", out.Spec.Ingress.ClientDownloadsURL, tc.wantDownload)
			}
			if len(reasons) != len(tc.wantReasons) {
				t.Fatalf("reasons = %v, want %v", reasons, tc.wantReasons)
			}
			for i := range reasons {
				if reasons[i] != tc.wantReasons[i] {
					t.Errorf("reasons = %v, want %v", reasons, tc.wantReasons)
				}
			}
		})
	}

	// outside placement mode: pass-through
	out, reasons := ClampCustomCertHostnames(customCR("https://custom.example.com", ""), certState(nil, nil), nil)
	if len(reasons) != 0 || out.Spec.Ingress.ConsoleURL != "https://custom.example.com" {
		t.Errorf("expected nil options to leave the CR untouched, got %v", reasons)
	}
}

// TestResolveConsoleServingCert asserts the console serving-certificate
// resolution: the carried guest console certificate when the (retracted-in)
// custom console hostname is covered, the platform secret otherwise.
func TestResolveConsoleServingCert(t *testing.T) {
	opts := controlPlaneOptions() // platform cert "external-api-cert", console https://console.example.com
	covering := tlsSecretWithSANs(t, CustomCertSecretName, "custom.example.com")

	cases := []struct {
		name        string
		url         string
		customCert  *corev1.Secret
		wantName    string
		wantClamped bool
	}{
		{
			name:       "custom hostname covered by the guest console certificate",
			url:        "https://custom.example.com",
			customCert: covering,
			wantName:   CustomCertSecretName,
		},
		{
			name:       "wildcard SAN covers a deeper subdomain",
			url:        "https://custom.example.com",
			customCert: tlsSecretWithSANs(t, CustomCertSecretName, "*.example.com"),
			wantName:   CustomCertSecretName,
		},
		{
			name:        "custom hostname not covered: platform cert (the retraction already withheld the hostname)",
			url:         "https://custom.example.com",
			customCert:  tlsSecretWithSANs(t, CustomCertSecretName, "other.example.com"),
			wantName:    "external-api-cert",
			wantClamped: true,
		},
		{
			name:        "carry absent: platform cert",
			url:         "https://custom.example.com",
			customCert:  nil,
			wantName:    "external-api-cert",
			wantClamped: true,
		},
		{
			name:       "no custom hostname: platform cert",
			url:        "https://console.example.com",
			customCert: covering,
			wantName:   "external-api-cert",
		},
		{
			// upstream's fold: a custom secret whose hostname is empty or
			// equals the default is folded onto the DEFAULT route; in
			// placement the default Route is CPO's passthrough route, so the
			// fold is the bridge mount — a carried certificate covering the
			// PLATFORM hostname mounts, no retraction
			name:       "platform hostname covered by the guest console certificate (upstream's default-route fold)",
			url:        "https://console.example.com",
			customCert: tlsSecretWithSANs(t, CustomCertSecretName, "console.example.com"),
			wantName:   CustomCertSecretName,
		},
		{
			name:       "platform hostname not covered: platform cert (no retraction)",
			url:        "https://console.example.com",
			customCert: tlsSecretWithSANs(t, CustomCertSecretName, "other.example.com"),
			wantName:   "external-api-cert",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotName, gotClamped := ResolveConsoleServingCert(tc.url, tc.customCert, opts)
			if gotName != tc.wantName || gotClamped != tc.wantClamped {
				t.Errorf("ResolveConsoleServingCert(%q) = (%q, %v), want (%q, %v)",
					tc.url, gotName, gotClamped, tc.wantName, tc.wantClamped)
			}
		})
	}

	// cluster mode: the service-CA-signed default, never the carry
	gotName, gotClamped := ResolveConsoleServingCert("https://custom.example.com", covering, nil)
	if gotName != "console-serving-cert" || gotClamped {
		t.Errorf("expected the cluster-mode default outside placement, got (%q, %v)", gotName, gotClamped)
	}
}

// TestResolveDownloadsServingCert asserts the downloads-side resolution:
// only the guest DOWNLOADS certificate (its own carry, never the console
// one) can move the sidecar off the platform downloads secret.
func TestResolveDownloadsServingCert(t *testing.T) {
	opts := controlPlaneOptions() // downloads https://downloads.example.com
	downloadsCert := tlsSecretWithSANs(t, DownloadsCustomCertSecretName, "dl.example.com")

	cases := []struct {
		name        string
		url         string
		customCert  *corev1.Secret
		wantName    string
		wantClamped bool
	}{
		{
			name:       "custom downloads hostname covered by the guest downloads certificate",
			url:        "https://dl.example.com",
			customCert: downloadsCert,
			wantName:   DownloadsCustomCertSecretName,
		},
		{
			name:        "custom downloads hostname, carry absent: platform cert",
			url:         "https://dl.example.com",
			customCert:  nil,
			wantName:    DefaultDownloadsServingCertSecretName,
			wantClamped: true,
		},
		{
			name:       "no downloads override: platform cert",
			url:        "https://downloads.example.com",
			customCert: downloadsCert,
			wantName:   DefaultDownloadsServingCertSecretName,
		},
		{
			name:       "platform downloads hostname covered by the guest downloads certificate (upstream's default-route fold)",
			url:        "https://downloads.example.com",
			customCert: tlsSecretWithSANs(t, DownloadsCustomCertSecretName, "downloads.example.com"),
			wantName:   DownloadsCustomCertSecretName,
		},
		{
			name:       "no downloads URL at all: platform cert",
			url:        "",
			customCert: downloadsCert,
			wantName:   DefaultDownloadsServingCertSecretName,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotName, gotClamped := ResolveDownloadsServingCert(tc.url, tc.customCert, opts)
			if gotName != tc.wantName || gotClamped != tc.wantClamped {
				t.Errorf("ResolveDownloadsServingCert(%q) = (%q, %v), want (%q, %v)",
					tc.url, gotName, gotClamped, tc.wantName, tc.wantClamped)
			}
		})
	}
}

// TestCustomCertReference asserts the clamp keeps spec.route.secret as the
// console carry source and the reference helper reads it back.
func TestCustomCertReference(t *testing.T) {
	cr := &operatorv1.Console{Spec: operatorv1.ConsoleSpec{
		OperatorSpec: operatorv1.OperatorSpec{ManagementState: operatorv1.Managed},
		Route: operatorv1.ConsoleConfigRoute{
			Hostname: "legacy.example.com",
			Secret:   configv1.SecretNameReference{Name: "guest-custom-cert"},
		},
	}}
	out, reasons := ClampConsole(cr, controlPlaneOptions())
	if len(reasons) != 1 || reasons[0] != clampLegacyRouteHostname {
		t.Fatalf("expected the legacy-hostname clamp only, got %v", reasons)
	}
	if ref := CustomCertReference(out); ref.Name != "guest-custom-cert" {
		t.Errorf("expected the route secret reference kept, got %+v", ref)
	}
	if out.Spec.Route.Hostname != "" {
		t.Errorf("expected the legacy hostname cleared, got %q", out.Spec.Route.Hostname)
	}
	if CustomCertReference(nil).Name != "" {
		t.Errorf("expected an empty reference for a nil CR")
	}
}

// TestReadCustomCertState asserts the state reader wires the two fixed
// carry names through the fail-soft getter.
func TestReadCustomCertState(t *testing.T) {
	secrets := map[string]*corev1.Secret{
		CustomCertSecretName:          {ObjectMeta: metav1.ObjectMeta{Name: CustomCertSecretName}},
		DownloadsCustomCertSecretName: {ObjectMeta: metav1.ObjectMeta{Name: DownloadsCustomCertSecretName}},
		"external-api-cert":           {ObjectMeta: metav1.ObjectMeta{Name: "external-api-cert"}},
	}
	state := ReadCustomCertState(func(name string) *corev1.Secret { return secrets[name] })
	if state.Console == nil || state.Downloads == nil {
		t.Errorf("expected both carry secrets resolved, got %+v", state)
	}
	missing := ReadCustomCertState(func(string) *corev1.Secret { return nil })
	if missing.Console != nil || missing.Downloads != nil {
		t.Errorf("expected a fail-soft empty state, got %+v", missing)
	}
}

// TestCarryRejectionReason asserts the carry-time gate: a staged guest
// certificate covering BOTH the console and the downloads hostname is
// rejected (never written into the effective, mounted secret), while
// covering exactly one hostname — or neither — is admissible (the
// per-endpoint retraction handles the uncovered case).
func TestCarryRejectionReason(t *testing.T) {
	bothHosts := tlsSecretWithSANs(t, CustomCertStagedSecretName, "custom.example.com", "dl.example.com")
	consoleOnly := tlsSecretWithSANs(t, CustomCertStagedSecretName, "custom.example.com")
	downloadsOnly := tlsSecretWithSANs(t, CustomCertStagedSecretName, "dl.example.com")
	unrelated := tlsSecretWithSANs(t, CustomCertStagedSecretName, "elsewhere.example.com")

	if reason := CarryRejectionReason(bothHosts, "custom.example.com", "dl.example.com"); reason == "" {
		t.Error("a certificate covering both hostnames must be rejected at carry")
	} else if !strings.Contains(reason, "custom.example.com") || !strings.Contains(reason, "dl.example.com") {
		t.Errorf("the rejection reason should name both hostnames, got %q", reason)
	}

	for _, secret := range []*corev1.Secret{consoleOnly, downloadsOnly, unrelated} {
		if reason := CarryRejectionReason(secret, "custom.example.com", "dl.example.com"); reason != "" {
			t.Errorf("a certificate covering at most one hostname is admissible, got rejection %q", reason)
		}
	}

	// degenerate shapes: no staged material or unusable hostnames are not
	// rejections (fail-soft, the retraction withholds the hostname)
	if reason := CarryRejectionReason(nil, "custom.example.com", "dl.example.com"); reason != "" {
		t.Errorf("a nil staged secret is not a rejection, got %q", reason)
	}
	if reason := CarryRejectionReason(bothHosts, "", "dl.example.com"); reason != "" {
		t.Errorf("an unusable console hostname is not a rejection, got %q", reason)
	}
	if reason := CarryRejectionReason(bothHosts, "same.example.com", "same.example.com"); reason != "" {
		t.Errorf("equal hostnames are not a rejection (the routes collide, which is a different failure), got %q", reason)
	}
}

// TestPlatformDomain asserts the base-domain derivation from the
// Infrastructure apiServerURL: the host minus its first label (the
// per-cluster domain the control-plane router serves platform SNI names
// under), or "" when no multi-label host can be derived.
func TestPlatformDomain(t *testing.T) {
	cases := []struct {
		apiServerURL string
		want         string
	}{
		{"https://api.my-cluster.example.com", "my-cluster.example.com"},
		{"https://api.hcp-abc123.base.example.com:6443", "hcp-abc123.base.example.com"},
		{"https://kubernetes.default.svc", "default.svc"},
		{"https://api.example.com", "example.com"},
		{"", ""},
		{"https://localhost", ""},
		{"not a url", ""},
	}
	for _, tc := range cases {
		if got := PlatformDomain(tc.apiServerURL); got != tc.want {
			t.Errorf("PlatformDomain(%q) = %q, want %q", tc.apiServerURL, got, tc.want)
		}
	}
}

// TestClampCustomCertHostnamesPlatformDomain asserts the domain rule: a
// custom hostname on the platform domain itself or a DIRECT child of it
// is platform territory and is clamped to the platform value (whatever
// its certificate covers); a hostname deeper under the domain is
// delegated territory (the guest ingress zone) and is unaffected, as is
// a hostname outside the domain; an absent domain skips the rule.
func TestClampCustomCertHostnamesPlatformDomain(t *testing.T) {
	opts := controlPlaneOptions() // platform: console.example.com / downloads.example.com
	consoleCert := tlsSecretWithSANs(t, CustomCertSecretName, "custom.example.com", "console-openshift-console.apps.my-cluster.example.com")
	downloadsCert := tlsSecretWithSANs(t, DownloadsCustomCertSecretName, "dl.example.com")

	cases := []struct {
		name         string
		consoleURL   string
		downloadsURL string
		domain       string
		wantConsole  string
		wantDownload string
		wantReasons  []string
	}{
		{
			name:         "console override under the platform domain: clamped",
			consoleURL:   "https://console.my-cluster.example.com",
			downloadsURL: "https://dl.example.com",
			domain:       "my-cluster.example.com",
			wantConsole:  opts.ConsoleURL,
			wantDownload: "https://dl.example.com",
			wantReasons:  []string{clampConsoleURLPlatformDomain},
		},
		{
			name:         "a two-label-deep console override under the platform domain (the delegated guest ingress zone): allowed",
			consoleURL:   "https://console-openshift-console.apps.my-cluster.example.com",
			downloadsURL: "https://dl.example.com",
			domain:       "my-cluster.example.com",
			wantConsole:  "https://console-openshift-console.apps.my-cluster.example.com",
			wantDownload: "https://dl.example.com",
			wantReasons:  nil,
		},
		{
			name:         "downloads override under the platform domain: clamped",
			consoleURL:   "https://custom.example.com",
			downloadsURL: "https://dl.my-cluster.example.com",
			domain:       "my-cluster.example.com",
			wantConsole:  "https://custom.example.com",
			wantDownload: opts.DownloadsURL,
			wantReasons:  []string{clampDownloadsURLPlatformDomain},
		},
		{
			name:         "both overrides under the platform domain: both clamped",
			consoleURL:   "https://a.my-cluster.example.com",
			downloadsURL: "https://b.my-cluster.example.com",
			domain:       "my-cluster.example.com",
			wantConsole:  opts.ConsoleURL,
			wantDownload: opts.DownloadsURL,
			wantReasons:  []string{clampConsoleURLPlatformDomain, clampDownloadsURLPlatformDomain},
		},
		{
			name:         "the domain itself: clamped",
			consoleURL:   "https://my-cluster.example.com",
			downloadsURL: "",
			domain:       "my-cluster.example.com",
			wantConsole:  opts.ConsoleURL,
			wantDownload: opts.DownloadsURL,
			wantReasons:  []string{clampConsoleURLPlatformDomain},
		},
		{
			name:         "a sibling under the base domain only: allowed",
			consoleURL:   "https://console.example.com",
			downloadsURL: "https://dl.example.com",
			domain:       "my-cluster.example.com",
			wantConsole:  "https://console.example.com",
			wantDownload: "https://dl.example.com",
			wantReasons:  nil, // the console host IS the platform value; the downloads host is covered
		},
		{
			name:         "no domain derivable: rule skipped",
			consoleURL:   "https://console.my-cluster.example.com",
			downloadsURL: "",
			domain:       "",
			wantConsole:  opts.ConsoleURL, // no domain rule, but the carry does not cover the host
			wantDownload: opts.DownloadsURL,
			wantReasons:  []string{clampCustomCertConsole},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			state := certState(consoleCert, downloadsCert)
			state.PlatformDomain = tc.domain
			cr := customCR(tc.consoleURL, tc.downloadsURL)
			// an already-ClampConsole-sanitized CR: empty fields carry the
			// platform values
			if cr.Spec.Ingress.ConsoleURL == "" {
				cr.Spec.Ingress.ConsoleURL = opts.ConsoleURL
			}
			if cr.Spec.Ingress.ClientDownloadsURL == "" {
				cr.Spec.Ingress.ClientDownloadsURL = opts.DownloadsURL
			}
			out, reasons := ClampCustomCertHostnames(cr, state, opts)
			if out.Spec.Ingress.ConsoleURL != tc.wantConsole {
				t.Errorf("consoleURL = %q, want %q", out.Spec.Ingress.ConsoleURL, tc.wantConsole)
			}
			if out.Spec.Ingress.ClientDownloadsURL != tc.wantDownload {
				t.Errorf("clientDownloadsURL = %q, want %q", out.Spec.Ingress.ClientDownloadsURL, tc.wantDownload)
			}
			if len(reasons) != len(tc.wantReasons) {
				t.Fatalf("reasons = %v, want %v", reasons, tc.wantReasons)
			}
			for i := range reasons {
				if reasons[i] != tc.wantReasons[i] {
					t.Errorf("reasons = %v, want %v", reasons, tc.wantReasons)
				}
			}
		})
	}
}

// TestCarrySourceNamespaces pins the carry-source convention: both guest
// custom-certificate sources live in openshift-config, the standard
// OpenShift config namespace the cluster-mode route controller reads
// every custom serving certificate from (console and downloads alike).
func TestCarrySourceNamespaces(t *testing.T) {
	if CustomCertSourceNamespace != api.OpenShiftConfigNamespace {
		t.Errorf("console carry source namespace = %q, want the standard config namespace %q", CustomCertSourceNamespace, api.OpenShiftConfigNamespace)
	}
}

// TestClampCustomCertHostnamesEqualResolvedHostname asserts the
// equal-hostname guard: console and downloads overrides resolving to the
// SAME host would make one SNI backend silently shadow the other behind
// the shared router, so the downloads endpoint is clamped to its platform
// value (counted on ConfigClamped) while the console endpoint is
// unaffected. Distinct hosts are untouched.
func TestClampCustomCertHostnamesEqualResolvedHostname(t *testing.T) {
	opts := controlPlaneOptions()
	consoleCert := tlsSecretWithSANs(t, CustomCertSecretName, "custom.example.com")
	downloadsCert := tlsSecretWithSANs(t, DownloadsCustomCertSecretName, "custom.example.com")
	state := certState(consoleCert, downloadsCert)

	// both overrides on the same host: downloads yields
	out, reasons := ClampCustomCertHostnames(customCR("https://custom.example.com", "https://custom.example.com"), state, opts)
	if out.Spec.Ingress.ConsoleURL != "https://custom.example.com" {
		t.Errorf("the console hostname must be unaffected, got %q", out.Spec.Ingress.ConsoleURL)
	}
	if out.Spec.Ingress.ClientDownloadsURL != opts.DownloadsURL {
		t.Errorf("the equal downloads hostname must be clamped to the platform value, got %q", out.Spec.Ingress.ClientDownloadsURL)
	}
	if len(reasons) != 1 || !strings.Contains(reasons[0], "resolve to the same host") {
		t.Errorf("expected one equal-hostname clamp reason, got %v", reasons)
	}

	// the guard runs before the coverage retraction: an UNCOVERED equal
	// pair still clamps the downloads side (the retraction then withholds
	// the uncovered console side for its own reason)
	out, reasons = ClampCustomCertHostnames(customCR("https://custom.example.com", "https://custom.example.com"), certState(nil, nil), opts)
	if out.Spec.Ingress.ClientDownloadsURL != opts.DownloadsURL {
		t.Errorf("the equal downloads hostname must be clamped without certificates too, got %q", out.Spec.Ingress.ClientDownloadsURL)
	}
	if len(reasons) != 2 {
		t.Errorf("expected the equal-hostname and the withhold reasons, got %v", reasons)
	}

	// distinct hosts are untouched (a downloads certificate covering its
	// own host)
	distinct := certState(consoleCert, tlsSecretWithSANs(t, DownloadsCustomCertSecretName, "dl.example.com"))
	out, reasons = ClampCustomCertHostnames(customCR("https://custom.example.com", "https://dl.example.com"), distinct, opts)
	if out.Spec.Ingress.ConsoleURL != "https://custom.example.com" || out.Spec.Ingress.ClientDownloadsURL != "https://dl.example.com" {
		t.Errorf("distinct custom hostnames must be unaffected, got %q / %q", out.Spec.Ingress.ConsoleURL, out.Spec.Ingress.ClientDownloadsURL)
	}
	if len(reasons) != 0 {
		t.Errorf("distinct custom hostnames must not clamp, got %v", reasons)
	}

	// the domain rule runs first: both hostnames under the platform
	// domain are clamped by the domain rule and never compare equal
	state.PlatformDomain = "my-cluster.example.com"
	out, reasons = ClampCustomCertHostnames(customCR("https://a.my-cluster.example.com", "https://a.my-cluster.example.com"), state, opts)
	if len(reasons) != 2 || !strings.Contains(reasons[0], "platform base domain") {
		t.Errorf("expected the two domain clamps, got %v", reasons)
	}
}

// TestResolvedHostnames asserts the resolution pair the carry gate
// validates against: the guest override after the cert-independent
// clamps (domain rule, equal-hostname guard) but BEFORE the
// certificate-activation retraction — cert-independent (no oscillation)
// yet accounting for every clamp that changes the served host.
func TestResolvedHostnames(t *testing.T) {
	opts := controlPlaneOptions()
	state := certState(nil, nil)
	state.PlatformDomain = "my-cluster.example.com"

	// plain overrides survive the resolution
	consoleHost, downloadsHost := ResolvedHostnames(customCR("https://custom.example.com", "https://dl.example.com"), state, opts)
	if consoleHost != "custom.example.com" || downloadsHost != "dl.example.com" {
		t.Errorf("expected the overrides resolved, got %q / %q", consoleHost, downloadsHost)
	}

	// the domain clamp changes the resolved console host: the validation
	// pair sees the PLATFORM host, not the requested one
	consoleHost, downloadsHost = ResolvedHostnames(customCR("https://a.my-cluster.example.com", "https://dl.example.com"), state, opts)
	if consoleHost != urlHost(opts.ConsoleURL) || downloadsHost != "dl.example.com" {
		t.Errorf("expected the domain-clamped pair, got %q / %q", consoleHost, downloadsHost)
	}

	// the equal-hostname guard resolves downloads to its platform value
	consoleHost, downloadsHost = ResolvedHostnames(customCR("https://custom.example.com", "https://custom.example.com"), state, opts)
	if consoleHost != "custom.example.com" || downloadsHost != urlHost(opts.DownloadsURL) {
		t.Errorf("expected the equal-host guard pair, got %q / %q", consoleHost, downloadsHost)
	}

	// no overrides: the platform pair (an already-ClampConsole-sanitized CR
	// carries the platform values)
	consoleHost, downloadsHost = ResolvedHostnames(customCR(opts.ConsoleURL, opts.DownloadsURL), state, opts)
	if consoleHost != urlHost(opts.ConsoleURL) || downloadsHost != urlHost(opts.DownloadsURL) {
		t.Errorf("expected the platform pair, got %q / %q", consoleHost, downloadsHost)
	}
}

// TestCarryRejectionReasonKeyPair asserts the key-pair check at the carry
// gate: a tls.key that does not match tls.crt is rejected before it can
// mount and kill TLS; a matching pair is admissible on that ground.
func TestCarryRejectionReasonKeyPair(t *testing.T) {
	matching := tlsSecretWithSANs(t, CustomCertStagedSecretName, "custom.example.com")

	if reason := CarryRejectionReason(matching, "custom.example.com", "dl.example.com"); reason != "" {
		t.Errorf("a matching key pair must be admissible, got %q", reason)
	}

	// a key from a different certificate: same shape, wrong pair
	other := tlsSecretWithSANs(t, "other", "elsewhere.example.com")
	mismatched := matching.DeepCopy()
	mismatched.Data["tls.key"] = other.Data["tls.key"]
	if reason := CarryRejectionReason(mismatched, "custom.example.com", "dl.example.com"); reason != "its private key does not match its certificate" {
		t.Errorf("a mismatched key pair must be rejected with the specific reason, got %q", reason)
	}

	// missing material
	for _, field := range []string{"tls.crt", "tls.key"} {
		broken := matching.DeepCopy()
		delete(broken.Data, field)
		if reason := CarryRejectionReason(broken, "custom.example.com", "dl.example.com"); reason != "its private key does not match its certificate" {
			t.Errorf("missing %s must be rejected as a broken pair, got %q", field, reason)
		}
	}
}
