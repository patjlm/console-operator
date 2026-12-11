package placement

import (
	"net/url"
	"reflect"
	"testing"

	configv1 "github.com/openshift/api/config/v1"
	operatorv1 "github.com/openshift/api/operator/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

func controlPlaneOptions() *Options {
	return &Options{
		Mode:                  ModeControlPlane,
		ServingCertSecretName: "external-api-cert",
		ConsoleURL:            "https://console.example.com",
		DownloadsURL:          "https://downloads.example.com",
		// a downloads URL implies the oauth-proxy TLS sidecar (startup
		// validation enforces this in production)
		DownloadsTLSProxy: true,
	}
}

func TestValidate(t *testing.T) {
	testCases := []struct {
		name    string
		opts    Options
		cfgSet  bool
		dual    bool
		wantErr bool
	}{
		{name: "nil options pass", opts: Options{}, wantErr: false},
		{name: "cluster mode passes", opts: Options{Mode: ModeCluster}, wantErr: false},
		{
			name:    "cluster mode with stray flags fails",
			opts:    Options{Mode: ModeCluster, ConsoleURL: "https://console.example.com"},
			wantErr: true,
		},
		{
			name:    "cluster mode with a stray downloads serving-cert secret fails",
			opts:    Options{Mode: ModeCluster, DownloadsServingCertSecretName: "console-downloads-serving-cert"},
			wantErr: true,
		},
		{
			name:    "unknown mode fails",
			opts:    Options{Mode: "somewhere-else"},
			wantErr: true,
		},
		{
			name:    "control plane without config kubeconfig fails",
			opts:    *controlPlaneOptions(),
			cfgSet:  false,
			dual:    true,
			wantErr: true,
		},
		{
			name:    "control plane without dual mode fails",
			opts:    *controlPlaneOptions(),
			cfgSet:  true,
			dual:    false,
			wantErr: true,
		},
		{
			name:    "control plane without serving cert secret fails",
			opts:    Options{Mode: ModeControlPlane, ConsoleURL: "https://console.example.com"},
			cfgSet:  true,
			dual:    true,
			wantErr: true,
		},
		{
			name:    "control plane without console url fails",
			opts:    Options{Mode: ModeControlPlane, ServingCertSecretName: "cert"},
			cfgSet:  true,
			dual:    true,
			wantErr: true,
		},
		{
			name: "console url with port passes (preserved into consoleBaseAddress)",
			opts: Options{Mode: ModeControlPlane, ServingCertSecretName: "cert",
				ConsoleURL: "https://console.example.com:8443"},
			cfgSet: true, dual: true, wantErr: false,
		},
		{
			name: "console url with path fails",
			opts: Options{Mode: ModeControlPlane, ServingCertSecretName: "cert",
				ConsoleURL: "https://console.example.com/console"},
			cfgSet: true, dual: true, wantErr: true,
		},
		{
			name: "console url with a malformed (non-DNS) host fails",
			opts: Options{Mode: ModeControlPlane, ServingCertSecretName: "cert",
				ConsoleURL: "https://a;b"},
			cfgSet: true, dual: true, wantErr: true,
		},
		{
			name: "console url with an underscored host fails",
			opts: Options{Mode: ModeControlPlane, ServingCertSecretName: "cert",
				ConsoleURL: "https://console_example.com"},
			cfgSet: true, dual: true, wantErr: true,
		},
		{
			name: "console url with http fails",
			opts: Options{Mode: ModeControlPlane, ServingCertSecretName: "cert",
				ConsoleURL: "http://console.example.com"},
			cfgSet: true, dual: true, wantErr: true,
		},
		{
			name:   "valid control plane options pass",
			opts:   *controlPlaneOptions(),
			cfgSet: true, dual: true, wantErr: false,
		},
		{
			name: "downloads url with port fails",
			opts: Options{Mode: ModeControlPlane, ServingCertSecretName: "cert",
				ConsoleURL: "https://console.example.com", DownloadsURL: "https://downloads.example.com:8443"},
			cfgSet: true, dual: true, wantErr: true,
		},
		{
			name: "downloads url optional",
			opts: Options{Mode: ModeControlPlane, ServingCertSecretName: "cert",
				ConsoleURL: "https://console.example.com"},
			cfgSet: true, dual: true, wantErr: false,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			opts := tc.opts
			err := Validate(&opts, tc.cfgSet, tc.dual)
			if (err != nil) != tc.wantErr {
				t.Errorf("Validate() error = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}

func TestEffectiveDownloadsServingCertSecretName(t *testing.T) {
	// explicit flag value wins
	if got := EffectiveDownloadsServingCertSecretName(&Options{DownloadsServingCertSecretName: "downloads-cert"}); got != "downloads-cert" {
		t.Errorf("expected the explicit flag value, got %q", got)
	}
	// empty derives the default (standalone placement use without the flag)
	if got := EffectiveDownloadsServingCertSecretName(&Options{}); got != DefaultDownloadsServingCertSecretName {
		t.Errorf("expected the derived default %q, got %q", DefaultDownloadsServingCertSecretName, got)
	}
	// nil Options (never reaches the emission path) falls back too
	if got := EffectiveDownloadsServingCertSecretName(nil); got != DefaultDownloadsServingCertSecretName {
		t.Errorf("expected the derived default for nil options, got %q", got)
	}
}

func TestValidateEmptyModeDefaultsToCluster(t *testing.T) {
	opts := &Options{}
	if err := Validate(opts, false, false); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if opts.Mode != ModeCluster {
		t.Errorf("expected empty mode to default to cluster, got %q", opts.Mode)
	}
}

func TestClampConsole(t *testing.T) {
	cr := &operatorv1.Console{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster"},
		Spec: operatorv1.ConsoleSpec{
			OperatorSpec: operatorv1.OperatorSpec{
				ManagementState: operatorv1.Removed,
				UnsupportedConfigOverrides: runtime.RawExtension{
					Raw: []byte(`{"servingInfo":{"minTLSVersion":"VersionTLS10"}}`),
				},
			},
			Route: operatorv1.ConsoleConfigRoute{
				Hostname: "console.custom.example.com",
				Secret:   configv1.SecretNameReference{Name: "custom-cert"},
			},
			Ingress: operatorv1.ConsoleIngress{
				ConsoleURL:         "https://guest-set.example.com",
				ClientDownloadsURL: "https://guest-downloads.example.com",
			},
		},
	}

	out, reasons := ClampConsole(cr, controlPlaneOptions())
	if len(reasons) != 3 {
		t.Errorf("expected 3 clamp reasons, got %v", reasons)
	}
	if out.Spec.ManagementState != operatorv1.Managed {
		t.Errorf("expected managementState clamped to Managed, got %q", out.Spec.ManagementState)
	}
	if out.Spec.Route.Hostname != "" {
		t.Errorf("expected legacy spec.route.hostname cleared, got %+v", out.Spec.Route)
	}
	// spec.route.secret is KEPT: it names the guest custom-certificate
	// carry source in placement mode
	if out.Spec.Route.Secret.Name != "custom-cert" {
		t.Errorf("expected spec.route.secret kept as the custom-cert source, got %+v", out.Spec.Route)
	}
	// URL precedence is user-first: the guest's valid URLs win, the
	// operator flags only supply defaults
	if out.Spec.Ingress.ConsoleURL != "https://guest-set.example.com" {
		t.Errorf("expected the guest consoleURL override to win, got %q", out.Spec.Ingress.ConsoleURL)
	}
	if out.Spec.Ingress.ClientDownloadsURL != "https://guest-downloads.example.com" {
		t.Errorf("expected the guest clientDownloadsURL override to win, got %q", out.Spec.Ingress.ClientDownloadsURL)
	}
	if len(out.Spec.UnsupportedConfigOverrides.Raw) != 0 {
		t.Errorf("expected unsupportedConfigOverrides cleared")
	}
	// the original must not be mutated
	if cr.Spec.ManagementState != operatorv1.Removed {
		t.Errorf("expected the input CR to stay unmutated")
	}
}

func TestClampConsoleMatchingValuesAreNotClamped(t *testing.T) {
	opts := controlPlaneOptions()
	cr := &operatorv1.Console{
		Spec: operatorv1.ConsoleSpec{
			OperatorSpec: operatorv1.OperatorSpec{ManagementState: operatorv1.Managed},
			Ingress:      operatorv1.ConsoleIngress{ConsoleURL: opts.ConsoleURL, ClientDownloadsURL: opts.DownloadsURL},
		},
	}
	_, reasons := ClampConsole(cr, opts)
	if len(reasons) != 0 {
		t.Errorf("expected no clamp reasons for a matching CR, got %v", reasons)
	}
}

func TestClampConsoleMalformedOverrideIsReplaced(t *testing.T) {
	// a guest URL override the operator cannot honor (wrong scheme, or a
	// port where none is allowed) is replaced by the operator value and
	// counted as a clamp; the empty-field default fill is not counted
	cr := &operatorv1.Console{
		Spec: operatorv1.ConsoleSpec{
			OperatorSpec: operatorv1.OperatorSpec{ManagementState: operatorv1.Managed},
			Ingress: operatorv1.ConsoleIngress{
				ConsoleURL:         "http://insecure.example.com",
				ClientDownloadsURL: "https://downloads.example.com:8443",
			},
		},
	}
	out, reasons := ClampConsole(cr, controlPlaneOptions())
	if len(reasons) != 2 {
		t.Fatalf("expected 2 clamp reasons for malformed overrides, got %v", reasons)
	}
	if out.Spec.Ingress.ConsoleURL != "https://console.example.com" {
		t.Errorf("expected the malformed consoleURL override replaced, got %q", out.Spec.Ingress.ConsoleURL)
	}
	if out.Spec.Ingress.ClientDownloadsURL != "https://downloads.example.com" {
		t.Errorf("expected the malformed clientDownloadsURL override replaced, got %q", out.Spec.Ingress.ClientDownloadsURL)
	}
}

// TestUnderPlatformDomain asserts the one-label boundary of the domain
// rule: the platform domain itself and its DIRECT children are platform
// territory (the platform router serves its exact-hostname SNI ACLs and
// the platform wildcard certificates at exactly one label under the
// per-cluster domain), while deeper subdomains are delegated territory
// (the guest ingress zone, NS-delegated from the platform) and stay
// allowed as custom hostnames — preserved guest-side console URLs live
// there. An empty domain skips the rule.
func TestUnderPlatformDomain(t *testing.T) {
	const domain = "hcp-abc123.base.example.com"

	for _, host := range []string{
		domain,                // the domain itself
		"api." + domain,       // a direct child: a platform SNI name
		"oauth." + domain,     // a direct child: a platform SNI name
		"console." + domain,   // a direct child: the platform console host
		"downloads." + domain, // a direct child: the platform downloads host
	} {
		if !UnderPlatformDomain(host, domain) {
			t.Errorf("expected %q to be platform territory", host)
		}
	}

	for _, host := range []string{
		"console-openshift-console.apps." + domain, // TWO labels deep: the delegated guest ingress zone
		"x.apps." + domain,                         // two labels deep: delegated territory
		"apps." + domain + ".example.com",          // a host that merely CONTAINS the domain is not under it
		"hcp-abc123.base.example.org",
		"example.com",
		"",
	} {
		if UnderPlatformDomain(host, domain) {
			t.Errorf("expected %q to not be platform territory", host)
		}
	}

	// an empty domain (no apiServerURL derivable) skips the rule
	if UnderPlatformDomain("api.hcp-abc123.base.example.com", "") {
		t.Error("expected an empty domain to never match")
	}
}

// TestPlatformDomainHCPShape pins the derivation against the real HCP
// apiServerURL shape: api.<hcp-name>.<base> yields the per-cluster
// domain <hcp-name>.<base>, and the platform console and downloads
// hosts are DIRECT children of it — the one-label boundary the domain
// rule enforces (deeper subdomains are the delegated guest territory).
func TestPlatformDomainHCPShape(t *testing.T) {
	const apiServerURL = "https://api.hcp-abc123.base.example.com:6443"
	domain := PlatformDomain(apiServerURL)
	if domain != "hcp-abc123.base.example.com" {
		t.Fatalf("PlatformDomain(%q) = %q, want the per-cluster domain", apiServerURL, domain)
	}
	// the platform console and downloads hosts are direct children of the
	// per-cluster domain
	for _, host := range []string{
		"console." + domain,
		"downloads." + domain,
	} {
		if !UnderPlatformDomain(host, domain) {
			t.Errorf("expected the platform host %q to be a direct child of %q", host, domain)
		}
	}
	// the guest-side console URL preserved through migration lives in the
	// delegated ingress zone, two labels under the domain
	if UnderPlatformDomain("console-openshift-console.apps."+domain, domain) {
		t.Error("expected the delegated ingress-zone host to stay allowed")
	}
}

// TestClampConsoleClearsGuestDownloadsURLWithoutTLSProxy: a guest
// clientDownloadsURL override needs the oauth-proxy TLS sidecar; without
// it the override is clamped to empty (no ConsoleCLIDownload CR, no
// downloads Route) and counted.
func TestClampConsoleClearsGuestDownloadsURLWithoutTLSProxy(t *testing.T) {
	opts := controlPlaneOptions()
	opts.DownloadsTLSProxy = false
	cr := &operatorv1.Console{
		Spec: operatorv1.ConsoleSpec{
			OperatorSpec: operatorv1.OperatorSpec{ManagementState: operatorv1.Managed},
			Ingress:      operatorv1.ConsoleIngress{ClientDownloadsURL: "https://my-downloads.example.com"},
		},
	}
	out, reasons := ClampConsole(cr, opts)
	if len(reasons) != 1 || reasons[0] != clampDownloadsURLNoTLSProxy {
		t.Fatalf("expected the no-TLS-proxy clamp, got %v", reasons)
	}
	if out.Spec.Ingress.ClientDownloadsURL != "" {
		t.Errorf("expected the guest downloads URL cleared, got %q", out.Spec.Ingress.ClientDownloadsURL)
	}

	// with the sidecar present the override wins as before
	opts.DownloadsTLSProxy = true
	out, reasons = ClampConsole(cr, opts)
	if len(reasons) != 0 {
		t.Errorf("expected no clamp with the TLS proxy present, got %v", reasons)
	}
	if out.Spec.Ingress.ClientDownloadsURL != "https://my-downloads.example.com" {
		t.Errorf("expected the guest downloads URL to win, got %q", out.Spec.Ingress.ClientDownloadsURL)
	}
}

func TestClampConsoleDisabledIsNoop(t *testing.T) {
	cr := &operatorv1.Console{
		Spec: operatorv1.ConsoleSpec{
			OperatorSpec: operatorv1.OperatorSpec{ManagementState: operatorv1.Removed},
		},
	}
	out, reasons := ClampConsole(cr, nil)
	if len(reasons) != 0 || out != cr {
		t.Errorf("expected nil options to leave the CR untouched")
	}
	out, reasons = ClampConsole(cr, &Options{Mode: ModeCluster})
	if len(reasons) != 0 || out != cr {
		t.Errorf("expected cluster mode to leave the CR untouched")
	}
}

func TestClampIngress(t *testing.T) {
	in := &configv1.Ingress{
		Spec: configv1.IngressSpec{
			ComponentRoutes: []configv1.ComponentRouteSpec{
				{Name: "console", Namespace: "openshift-console", Hostname: "custom.example.com"},
			},
		},
		Status: configv1.IngressStatus{
			ComponentRoutes: []configv1.ComponentRouteStatus{
				{Name: "console", Namespace: "openshift-console"},
			},
		},
	}
	out, reasons := ClampIngress(in, controlPlaneOptions())
	if len(reasons) != 1 {
		t.Errorf("expected 1 clamp reason, got %v", reasons)
	}
	if len(out.Spec.ComponentRoutes) != 0 || len(out.Status.ComponentRoutes) != 0 {
		t.Errorf("expected componentRoutes stripped from spec and status")
	}
	if len(in.Spec.ComponentRoutes) != 1 {
		t.Errorf("expected the input Ingress to stay unmutated")
	}

	// no componentRoutes: untouched, same object
	plain := &configv1.Ingress{Spec: configv1.IngressSpec{Domain: "apps.example.com"}}
	out, reasons = ClampIngress(plain, controlPlaneOptions())
	if len(reasons) != 0 || out != plain {
		t.Errorf("expected plain Ingress untouched")
	}

	// another component's componentRoute alone: not the operator's
	// business — no clamp, no strip
	other := &configv1.Ingress{Spec: configv1.IngressSpec{
		ComponentRoutes: []configv1.ComponentRouteSpec{
			{Name: "authentication", Namespace: "openshift-authentication", Hostname: "auth.example.com"},
		},
	}}
	out, reasons = ClampIngress(other, controlPlaneOptions())
	if len(reasons) != 0 || out != other {
		t.Errorf("expected an Ingress with only foreign componentRoutes untouched, got reasons %v", reasons)
	}

	// mixed spec: the clamp fires and only the console/downloads entries
	// are stripped; the foreign entry survives in spec and status
	mixed := &configv1.Ingress{
		Spec: configv1.IngressSpec{
			ComponentRoutes: []configv1.ComponentRouteSpec{
				{Name: "authentication", Namespace: "openshift-authentication", Hostname: "auth.example.com"},
				{Name: "console", Namespace: "openshift-console", Hostname: "custom.example.com"},
				{Name: "downloads", Namespace: "openshift-console", Hostname: "dl.example.com"},
			},
		},
		Status: configv1.IngressStatus{
			ComponentRoutes: []configv1.ComponentRouteStatus{
				{Name: "authentication", Namespace: "openshift-authentication"},
				{Name: "console", Namespace: "openshift-console"},
			},
		},
	}
	out, reasons = ClampIngress(mixed, controlPlaneOptions())
	if len(reasons) != 1 {
		t.Errorf("expected 1 clamp reason, got %v", reasons)
	}
	if len(out.Spec.ComponentRoutes) != 1 || out.Spec.ComponentRoutes[0].Name != "authentication" {
		t.Errorf("expected only the authentication componentRoute to survive in spec, got %v", out.Spec.ComponentRoutes)
	}
	if len(out.Status.ComponentRoutes) != 1 || out.Status.ComponentRoutes[0].Name != "authentication" {
		t.Errorf("expected only the authentication componentRoute to survive in status, got %v", out.Status.ComponentRoutes)
	}
}

func TestClampConsoleEmptyGuestCRIsNotClamped(t *testing.T) {
	// a guest CR carrying only API-server defaults (managementState Managed,
	// nothing user-set) must not fire any clamp: the ConfigClamped condition
	// stays False until the guest admin actually sets a clamped field
	cr := &operatorv1.Console{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster"},
		Spec: operatorv1.ConsoleSpec{
			OperatorSpec: operatorv1.OperatorSpec{ManagementState: operatorv1.Managed},
		},
	}
	out, reasons := ClampConsole(cr, controlPlaneOptions())
	if len(reasons) != 0 {
		t.Errorf("expected no clamp reasons on an empty guest CR, got %v", reasons)
	}
	// the operator-side URLs are still written into the sanitized copy
	if out.Spec.Ingress.ConsoleURL != "https://console.example.com" {
		t.Errorf("expected the operator consoleURL in the sanitized copy, got %q", out.Spec.Ingress.ConsoleURL)
	}
	if out.Spec.Ingress.ClientDownloadsURL != "https://downloads.example.com" {
		t.Errorf("expected the operator clientDownloadsURL in the sanitized copy, got %q", out.Spec.Ingress.ClientDownloadsURL)
	}
}

func TestClampConsoleReasonsResetWhenGuestCleansUp(t *testing.T) {
	// clamp reasons are computed fresh from the raw CR on every sync: once
	// the guest admin removes the offending fields, the same call that
	// previously reported clamps reports none (the ConfigClamped condition
	// clears instead of sticking forever)
	cr := &operatorv1.Console{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster"},
		Spec: operatorv1.ConsoleSpec{
			OperatorSpec: operatorv1.OperatorSpec{ManagementState: operatorv1.Removed},
			// a valid guest URL is an override, not a clamp
			Ingress: operatorv1.ConsoleIngress{ConsoleURL: "https://guest-set.example.com"},
		},
	}
	if _, reasons := ClampConsole(cr, controlPlaneOptions()); len(reasons) != 1 {
		t.Fatalf("expected 1 clamp reason before the cleanup, got %v", reasons)
	}

	cr.Spec.ManagementState = operatorv1.Managed
	cr.Spec.Ingress.ConsoleURL = ""
	_, reasons := ClampConsole(cr, controlPlaneOptions())
	if len(reasons) != 0 {
		t.Errorf("expected no clamp reasons after the guest cleaned the CR, got %v", reasons)
	}
}

func TestParseScheduling(t *testing.T) {
	if s, err := ParseScheduling(nil); s != nil || err != nil {
		t.Errorf("expected nil ConfigMap to yield nil scheduling, got %v, %v", s, err)
	}
	if s, err := ParseScheduling(&corev1.ConfigMap{}); s != nil || err != nil {
		t.Errorf("expected empty ConfigMap to yield nil scheduling, got %v, %v", s, err)
	}

	cm := &corev1.ConfigMap{Data: map[string]string{"scheduling": `
replicas: 3
priorityClassName: my-priority
oidcIssuerURL: https://issuer.example.com/realms/guest
nodeSelector:
  pool: console
tolerations:
- key: node-role.kubernetes.io/console
  operator: Exists
  effect: NoSchedule
podLabels:
  my-label: "1"
konnectivitySidecar:
  image: registry.example/cpo:latest
tokenMinterSidecar:
  image: registry.example/cpo:latest
  audience: https://issuer.example.com
`}}
	s, err := ParseScheduling(cm)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if s.EffectiveReplicas() != 3 {
		t.Errorf("expected 3 replicas, got %d", s.EffectiveReplicas())
	}
	if s.EffectivePriorityClassName() != "my-priority" {
		t.Errorf("expected my-priority, got %q", s.EffectivePriorityClassName())
	}
	if s.OIDCIssuerURL != "https://issuer.example.com/realms/guest" {
		t.Errorf("expected the platform-rendered issuer URL, got %q", s.OIDCIssuerURL)
	}
	if s.EffectiveNodeSelector()["pool"] != "console" {
		t.Errorf("expected nodeSelector pool=console, got %v", s.EffectiveNodeSelector())
	}
	if len(s.EffectiveTolerations()) != 1 || s.EffectiveTolerations()[0].Key != "node-role.kubernetes.io/console" {
		t.Errorf("expected 1 toleration, got %v", s.EffectiveTolerations())
	}
	if s.EffectivePodLabels()["my-label"] != "1" {
		t.Errorf("expected podLabels my-label=1, got %v", s.EffectivePodLabels())
	}
	// the request-serving-component label is always applied and wins
	if s.EffectivePodLabels()[requestServingComponentLabel] != requestServingComponentValue {
		t.Errorf("expected required request-serving-component label")
	}
	if s.EffectivePodLabels()["hypershift.openshift.io/request-serving-component"] != "true" {
		t.Errorf("expected literal request-serving-component label value")
	}
	if k := s.Konnectivity(); k == nil || k.Image != "registry.example/cpo:latest" || k.KubeconfigSecret != defaultKonnectivityKubeconfigSecret {
		t.Errorf("expected konnectivity sidecar with defaults filled, got %+v", k)
	}
	if cmd := s.Konnectivity().Command; cmd != defaultKonnectivityCommand {
		t.Errorf("expected the default konnectivity command, got %q", cmd)
	}
	if endpoint := s.EffectiveKubeAPIServerEndpoint(); endpoint != "kube-apiserver.openshift-console.svc:6443" {
		t.Errorf("expected the default KAS endpoint, got %q", endpoint)
	}
	if m := s.TokenMinter(); m == nil || m.Audience != "https://issuer.example.com" || m.ServiceAccountNamespace != "openshift-console" || m.ServiceAccountName != "console" {
		t.Errorf("expected token minter with defaults filled, got %+v", m)
	}

	// malformed template errors
	bad := &corev1.ConfigMap{Data: map[string]string{"scheduling": "replicas: not-a-number"}}
	if _, err := ParseScheduling(bad); err == nil {
		t.Errorf("expected malformed scheduling template to error")
	}

	// the two operator-injected fields: the KAS endpoint and the socks5
	// sidecar command
	scoped := &corev1.ConfigMap{Data: map[string]string{"scheduling": `
kubeAPIServerEndpoint: kas.external.example.com:7443
konnectivitySidecar:
  image: registry.example/cpo:latest
  command: /usr/bin/konnectivity-agent --mode socks5
`}}
	s2, err := ParseScheduling(scoped)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if endpoint := s2.EffectiveKubeAPIServerEndpoint(); endpoint != "kas.external.example.com:7443" {
		t.Errorf("expected the template KAS endpoint to win, got %q", endpoint)
	}
	if cmd := s2.Konnectivity().Command; cmd != "/usr/bin/konnectivity-agent --mode socks5" {
		t.Errorf("expected the template sidecar command to win, got %q", cmd)
	}

	// a token-minter without an audience is rejected: the guest KAS only
	// accepts SA tokens whose audience is the cluster issuer
	noAudience := &corev1.ConfigMap{Data: map[string]string{"scheduling": `
konnectivitySidecar:
  image: registry.example/cpo:latest
tokenMinterSidecar:
  image: registry.example/cpo:latest
`}}
	if _, err := ParseScheduling(noAudience); err == nil {
		t.Errorf("expected a token-minter without an audience to error")
	}

	// the konnectivity sidecar is mandatory in control-plane placement:
	// without it the bridge's service proxies resolve in the management
	// cluster's DNS
	noKonnectivity := &corev1.ConfigMap{Data: map[string]string{"scheduling": "replicas: 2"}}
	if _, err := ParseScheduling(noKonnectivity); err == nil {
		t.Errorf("expected a template without the konnectivity sidecar to error")
	}
	imageless := &corev1.ConfigMap{Data: map[string]string{"scheduling": "konnectivitySidecar:\n  kubeconfigSecret: some-secret\n"}}
	if _, err := ParseScheduling(imageless); err == nil {
		t.Errorf("expected a template with an imageless konnectivity sidecar to error")
	}
}

func TestSchedulingDefaults(t *testing.T) {
	var s *Scheduling
	if s.EffectiveKubeAPIServerEndpoint() != "kube-apiserver.openshift-console.svc:6443" {
		t.Errorf("expected the default KAS endpoint on nil scheduling")
	}
	if s.EffectiveReplicas() != 1 {
		t.Errorf("expected default 1 replica, got %d", s.EffectiveReplicas())
	}
	if s.EffectivePriorityClassName() != "hypershift-control-plane" {
		t.Errorf("expected default priority class hypershift-control-plane, got %q", s.EffectivePriorityClassName())
	}
	if s.EffectiveNodeSelector() != nil {
		t.Errorf("expected no default node selector, got %v", s.EffectiveNodeSelector())
	}
	if s.EffectivePodLabels()[requestServingComponentLabel] != requestServingComponentValue {
		t.Errorf("expected required request-serving-component label by default")
	}
	if s.Konnectivity() != nil || s.TokenMinter() != nil {
		t.Errorf("expected no sidecars by default")
	}
	// sidecars without an image are treated as absent
	s = &Scheduling{
		KonnectivitySidecar: &KonnectivitySidecar{},
		TokenMinterSidecar:  &TokenMinterSidecar{Image: "some-image"},
	}
	if s.Konnectivity() != nil {
		t.Errorf("expected imageless konnectivity sidecar to be absent")
	}
	if s.TokenMinter() == nil {
		t.Errorf("expected token minter present when image is set")
	}
}

// TestConsoleHost asserts the consoleBaseAddress host derivation: placement
// mode preserves an explicit port (the bridge derives its OAuth redirect
// URI from consoleBaseAddress), cluster mode keeps the hostname-only form.
func TestConsoleHost(t *testing.T) {
	u, err := url.Parse("https://console.example.com:8443")
	if err != nil {
		t.Fatal(err)
	}
	if host := ConsoleHost(u, controlPlaneOptions()); host != "console.example.com:8443" {
		t.Errorf("placement mode: expected host:port, got %q", host)
	}
	if host := ConsoleHost(u, nil); host != "console.example.com" {
		t.Errorf("cluster mode: expected the hostname only, got %q", host)
	}
	uNoPort, _ := url.Parse("https://console.example.com")
	if host := ConsoleHost(uNoPort, controlPlaneOptions()); host != "console.example.com" {
		t.Errorf("placement mode without a port: expected the hostname, got %q", host)
	}
}

// TestManagedCopyMark pins the cross-repo ownership contract: copies the
// operator creates carry console.operator.openshift.io/managed-copy=true
// (CPO's opt-out cleanup deletes the carry Secret names only when the
// annotation is present), and IsManagedCopy recognizes exactly that mark.
func TestManagedCopyMark(t *testing.T) {
	secret := &corev1.Secret{}
	if IsManagedCopy(secret) {
		t.Error("a fresh object must not be a managed copy")
	}
	MarkManagedCopy(secret)
	if !IsManagedCopy(secret) {
		t.Error("a marked object must be a managed copy")
	}
	if secret.GetAnnotations()[ManagedCopyAnnotation] != "true" {
		t.Errorf("the mark must be %s=true, got %v", ManagedCopyAnnotation, secret.GetAnnotations())
	}

	// the exact contract string (hypershift carries the identical constant)
	if ManagedCopyAnnotation != "console.operator.openshift.io/managed-copy" {
		t.Errorf("managed-copy annotation = %q, want console.operator.openshift.io/managed-copy", ManagedCopyAnnotation)
	}

	// foreign values do not count
	foreign := &corev1.Secret{}
	foreign.SetAnnotations(map[string]string{ManagedCopyAnnotation: "false"})
	if IsManagedCopy(foreign) {
		t.Error("a foreign value must not count as a managed copy")
	}
}

// TestLogoCopyDestinations covers the placement-mode copy destinations:
// per-type fixed names, the -dark/-light split when the theme modes
// reference different ConfigMaps, first-slot-wins for a shared source,
// the legacy customLogoFile masthead slot, and nil (source-name
// destinations) in cluster mode.
func TestLogoCopyDestinations(t *testing.T) {
	opts := controlPlaneOptions()
	theme := func(mode operatorv1.ThemeMode, name string) operatorv1.Theme {
		return operatorv1.Theme{Mode: mode, Source: operatorv1.FileReferenceSource{
			From:      "ConfigMap",
			ConfigMap: &operatorv1.ConfigMapFileReference{Name: name, Key: "logo.svg"},
		}}
	}

	t.Run("cluster mode keeps the source names", func(t *testing.T) {
		customization := &operatorv1.ConsoleCustomization{
			Logos: []operatorv1.Logo{{Type: operatorv1.LogoTypeMasthead, Themes: []operatorv1.Theme{theme(operatorv1.ThemeModeDark, "guest-logo")}}},
		}
		want := map[string]string{"guest-logo": "guest-logo"}
		if got := LogoCopyDestinations(customization, nil); !reflect.DeepEqual(got, want) {
			t.Errorf("cluster mode: destinations = %v, want %v", got, want)
		}
		if got := LogoCopyDestinations(customization, &Options{Mode: ModeCluster}); !reflect.DeepEqual(got, want) {
			t.Errorf("cluster mode: destinations = %v, want %v", got, want)
		}
	})

	t.Run("one source per type gets the per-type name", func(t *testing.T) {
		customization := &operatorv1.ConsoleCustomization{
			Logos: []operatorv1.Logo{
				{Type: operatorv1.LogoTypeMasthead, Themes: []operatorv1.Theme{theme(operatorv1.ThemeModeDark, "masthead-cm"), theme(operatorv1.ThemeModeLight, "masthead-cm")}},
				{Type: operatorv1.LogoTypeFavicon, Themes: []operatorv1.Theme{theme(operatorv1.ThemeModeDark, "favicon-cm")}},
			},
		}
		got := LogoCopyDestinations(customization, opts)
		want := map[string]string{
			"masthead-cm": "console-custom-logo-masthead",
			"favicon-cm":  "console-custom-logo-favicon",
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("destinations = %v, want %v", got, want)
		}
	})

	t.Run("split theme sources get per-mode names", func(t *testing.T) {
		customization := &operatorv1.ConsoleCustomization{
			Logos: []operatorv1.Logo{
				{Type: operatorv1.LogoTypeMasthead, Themes: []operatorv1.Theme{theme(operatorv1.ThemeModeDark, "dark-cm"), theme(operatorv1.ThemeModeLight, "light-cm")}},
			},
		}
		got := LogoCopyDestinations(customization, opts)
		want := map[string]string{
			"dark-cm":  "console-custom-logo-masthead-dark",
			"light-cm": "console-custom-logo-masthead-light",
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("destinations = %v, want %v", got, want)
		}
	})

	t.Run("a source shared by both types is copied once, under the masthead name", func(t *testing.T) {
		customization := &operatorv1.ConsoleCustomization{
			Logos: []operatorv1.Logo{
				{Type: operatorv1.LogoTypeMasthead, Themes: []operatorv1.Theme{theme(operatorv1.ThemeModeDark, "shared-cm")}},
				{Type: operatorv1.LogoTypeFavicon, Themes: []operatorv1.Theme{theme(operatorv1.ThemeModeDark, "shared-cm")}},
			},
		}
		got := LogoCopyDestinations(customization, opts)
		want := map[string]string{"shared-cm": "console-custom-logo-masthead"}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("destinations = %v, want %v", got, want)
		}
	})

	t.Run("the legacy customLogoFile is the masthead slot", func(t *testing.T) {
		customization := &operatorv1.ConsoleCustomization{
			CustomLogoFile: configv1.ConfigMapFileReference{Name: "legacy-logo", Key: "logo.png"},
		}
		got := LogoCopyDestinations(customization, opts)
		want := map[string]string{"legacy-logo": "console-custom-logo-masthead"}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("destinations = %v, want %v", got, want)
		}
	})
}
