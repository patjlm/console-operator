package placement

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"fmt"

	corev1 "k8s.io/api/core/v1"

	configv1 "github.com/openshift/api/config/v1"
	operatorv1 "github.com/openshift/api/operator/v1"

	corev1listers "k8s.io/client-go/listers/core/v1"

	"github.com/openshift/console-operator/pkg/api"
)

// The guest custom-hostname certificate carries. End-users have no
// management-cluster access and no secret may transit the managed
// platform, so customer-owned certificates cross from the GUEST API,
// carried by the operator — the same channel as the OAuth client secret.
// Each endpoint carries its OWN certificate: a single certificate covering
// both custom hostnames is the HTTP/2-coalescing failure mode (a browser
// that has a console connection open will ride a downloads request on it
// when one certificate validates both origins, landing it on the bridge's
// auth flow), so the two certificates are sourced, carried and validated
// independently, each against exactly its own hostname.
const (
	// CustomCertSecretName is the FIXED operand-namespace name of the
	// EFFECTIVE (mounted) console custom-hostname certificate: the
	// operator writes it, after carry-time validation (see
	// CustomCertStagedSecretName), from the guest source the guest names
	// (Console spec.route.secret, the cluster-mode custom-certificate
	// convention, in the guest's openshift-config namespace). Fixed on
	// both ends of the carry: no guest-chosen name ever becomes a sync
	// target.
	CustomCertSecretName = "console-custom-serving-cert"

	// CustomCertStagedSecretName is the FIXED operand-namespace name the
	// resource syncer mirrors the UNVALIDATED guest console certificate
	// into. It is never mounted: the operator validates it (see
	// CarryRejectionReason) and writes the effective secret
	// (CustomCertSecretName) only when admissible — a rejected certificate
	// never reaches a pod.
	CustomCertStagedSecretName = "console-custom-serving-cert-staged"

	// DownloadsCustomCertSourceName is the FIXED guest-side name of the
	// downloads custom-hostname certificate: a kubernetes.io/tls secret
	// (tls.crt/tls.key) the guest admin creates in the guest's
	// openshift-config namespace. No Console CR surface: cluster mode has
	// no downloads secret field either — its standard mechanism (Ingress
	// spec.componentRoutes[downloads].servingCertKeyPairSecret) names a
	// guest-chosen secret in openshift-config, so there is no mandatory
	// standard name to adopt; the fixed name is documented, and the
	// namespace follows the standard.
	DownloadsCustomCertSourceName = "console-downloads-custom-cert"

	// DownloadsCustomCertSecretName is the FIXED operand-namespace name of
	// the EFFECTIVE (mounted) downloads custom-hostname certificate,
	// written by the operator after carry-time validation.
	DownloadsCustomCertSecretName = "downloads-custom-serving-cert"

	// DownloadsCustomCertStagedSecretName is the FIXED operand-namespace
	// name the resource syncer mirrors the UNVALIDATED guest downloads
	// certificate into; the operator validates it and writes the
	// effective secret (DownloadsCustomCertSecretName) only when
	// admissible.
	DownloadsCustomCertStagedSecretName = "downloads-custom-serving-cert-staged"
)

// CustomCertSourceNamespace is the guest namespace the cluster-mode
// custom-certificate convention reads spec.route.secret from.
const CustomCertSourceNamespace = api.OpenShiftConfigNamespace

// CarryRejectionReason reports why a staged guest certificate carry must
// be rejected — never written into the effective (mounted) secret — or ""
// when it is admissible. Two defects are rejected:
//
//   - a private key that does not match its certificate: a mismatched
//     pair would mount and kill TLS on every handshake;
//   - a certificate whose SANs cover BOTH the console and the downloads
//     hostname — the HTTP/2-coalescing failure mode: a browser holding a
//     console connection open rides a downloads request on it whenever
//     one certificate validates both origins, landing it on the bridge's
//     auth flow.
//
// Carry-time rejection is the pre-activation gate — the untrusted guest
// path can never mount material that would kill TLS or activate an
// overlap. Covering neither hostname, or exactly one, is admissible: the
// per-endpoint retraction (ClampCustomCertHostnames) withholds a custom
// hostname its certificate does not cover.
//
// The hostnames are the RESOLVED ones (see ResolvedHostnames: the guest
// override if it survives the cert-independent clamps, platform value
// otherwise), not the raw requested names — a clamp that changes the
// served host changes the pair a both-hostnames certificate would
// collide with.
func CarryRejectionReason(staged *corev1.Secret, consoleHost, downloadsHost string) string {
	if staged == nil {
		return ""
	}
	if !certKeyPairMatches(staged) {
		return "its private key does not match its certificate"
	}
	if consoleHost == "" || downloadsHost == "" || consoleHost == downloadsHost {
		return ""
	}
	if certCoversHost(staged, consoleHost) && certCoversHost(staged, downloadsHost) {
		return fmt.Sprintf("its SANs cover both the console (%s) and the downloads (%s) hostname (HTTP/2 coalescing hazard)", consoleHost, downloadsHost)
	}
	return ""
}

// certKeyPairMatches reports whether the secret's tls.key is the private
// key of its tls.crt: both are parsed and their public keys compared. A
// mismatched pair passes a name-based check but fails every TLS
// handshake, so it is rejected at the carry gate instead of mounted.
// Missing or unparseable material on either side is a mismatch (the
// retraction withholds the hostname anyway).
func certKeyPairMatches(secret *corev1.Secret) bool {
	if secret == nil {
		return false
	}
	certPEM := secret.Data["tls.crt"]
	keyPEM := secret.Data["tls.key"]
	if len(certPEM) == 0 || len(keyPEM) == 0 {
		return false
	}
	certBlock, _ := pem.Decode(certPEM)
	if certBlock == nil || certBlock.Type != "CERTIFICATE" {
		return false
	}
	cert, err := x509.ParseCertificate(certBlock.Bytes)
	if err != nil {
		return false
	}
	keyBlock, _ := pem.Decode(keyPEM)
	if keyBlock == nil {
		return false
	}
	var key crypto.PrivateKey
	if k, err := x509.ParsePKCS1PrivateKey(keyBlock.Bytes); err == nil {
		key = k
	} else if k, err := x509.ParseECPrivateKey(keyBlock.Bytes); err == nil {
		key = k
	} else if k, err := x509.ParsePKCS8PrivateKey(keyBlock.Bytes); err == nil {
		key = k
	} else {
		return false
	}
	return publicKeysEqual(cert.PublicKey, publicKeyOf(key))
}

// publicKeyOf returns the public key of a parsed RSA, ECDSA or Ed25519
// private key, or nil for anything else (a nil public key never compares
// equal).
func publicKeyOf(key crypto.PrivateKey) crypto.PublicKey {
	switch k := key.(type) {
	case *rsa.PrivateKey:
		return &k.PublicKey
	case *ecdsa.PrivateKey:
		return &k.PublicKey
	case ed25519.PrivateKey:
		return k.Public()
	}
	return nil
}

// publicKeysEqual compares two parsed public keys of known types.
func publicKeysEqual(a, b crypto.PublicKey) bool {
	switch ka := a.(type) {
	case *rsa.PublicKey:
		kb, ok := b.(*rsa.PublicKey)
		return ok && ka.Equal(kb)
	case *ecdsa.PublicKey:
		kb, ok := b.(*ecdsa.PublicKey)
		return ok && ka.Equal(kb)
	case ed25519.PublicKey:
		kb, ok := b.(ed25519.PublicKey)
		return ok && ka.Equal(kb)
	}
	return false
}

// CustomCertState is the operand-side certificate state the
// custom-hostname clamps evaluate: the two carried guest certificates
// plus the platform domain. The carried secrets live in the operand
// namespace; a missing or unreadable secret is nil (fail-soft). The
// platform certificates are deliberately absent: they mount by name
// (see ResolveConsoleServingCert / ResolveDownloadsServingCert) and
// nothing evaluates their material.
type CustomCertState struct {
	// Console is the carried guest console certificate
	// (CustomCertSecretName).
	Console *corev1.Secret
	// Downloads is the carried guest downloads certificate
	// (DownloadsCustomCertSecretName).
	Downloads *corev1.Secret
	// PlatformDomain is the platform's base domain (from the
	// Infrastructure apiServerURL — see PlatformDomain): a custom
	// hostname equal to it or a DIRECT child of it is platform
	// territory (see UnderPlatformDomain); deeper subdomains are
	// delegated territory. Empty skips the domain rule
	// (the platform input is absent).
	PlatformDomain string
}

// ReadCustomCertState reads the carried-certificate state through the
// given fail-soft getter (an operand-namespace secret lookup by name).
func ReadCustomCertState(get func(name string) *corev1.Secret) CustomCertState {
	return CustomCertState{
		Console:   get(CustomCertSecretName),
		Downloads: get(DownloadsCustomCertSecretName),
	}
}

// FailSoftSecretGetter returns a fail-soft operand-secret getter over the
// given namespace lister: a missing or unreadable secret yields nil (the
// carry sources are guest-owned and may be absent; the callers fall back
// to the platform certificate). One getter, shared by the informer
// wrapper sanitizer, the main sync and the route controller.
func FailSoftSecretGetter(lister corev1listers.SecretNamespaceLister) func(name string) *corev1.Secret {
	return func(name string) *corev1.Secret {
		secret, err := lister.Get(name)
		if err != nil {
			return nil
		}
		return secret
	}
}

// ClampCustomCertHostnames applies the custom-hostname clamps to an
// already-CampConsole-sanitized CR. Two rules, in order:
//
//   - the domain rule: a custom hostname (console or downloads override)
//     on the platform's base domain or a DIRECT child of it
//     (PlatformDomain, from the Infrastructure apiServerURL — platform
//     names and wildcard certificates live at exactly one label under
//     the domain) is platform territory and is clamped
//     to the platform value, whatever its certificate covers. Deeper
//     subdomains are delegated territory and stay allowed.
//   - the per-endpoint atomic switch: a custom hostname is served ONLY
//     when its covering guest certificate is available and valid — the
//     hostname and the certificate switch atomically per endpoint. An
//     uncovered custom hostname (absent reference, carry not landed yet,
//     non-matching SANs, or the carry rejected at the gate — see
//     CarryRejectionReason) is withheld: the endpoint stays on the
//     platform hostname AND the platform certificate, surfaced as a
//     clamp — never the custom hostname with a non-covering certificate
//     (a guaranteed browser TLS error).
//
// The coalescing hazard's one residual is documented, not detected: a
// guest certificate whose SANs deliberately claim the other endpoint's
// PLATFORM hostname combined with a post-promotion retraction of that
// endpoint's custom hostname (see docs/control-plane-placement.md) —
// the admission-time checks keep every other shape out.
func ClampCustomCertHostnames(cr *operatorv1.Console, certs CustomCertState, opts *Options) (*operatorv1.Console, []string) {
	if !Enabled(opts) || cr == nil {
		return cr, nil
	}
	out := cr.DeepCopy()

	// the cert-independent resolution clamps first (see
	// resolveCustomHostnames): the platform-domain rule and the
	// equal-hostname guard
	reasons := resolveCustomHostnames(out, certs, opts)
	consoleCustom := customHostnameActive(out.Spec.Ingress.ConsoleURL, opts.ConsoleURL)
	downloadsCustom := customHostnameActive(out.Spec.Ingress.ClientDownloadsURL, opts.DownloadsURL)

	// per-endpoint atomic switch: uncovered custom hostname → platform
	if consoleCustom && !certCoversHost(certs.Console, urlHost(out.Spec.Ingress.ConsoleURL)) {
		out.Spec.Ingress.ConsoleURL = opts.ConsoleURL
		reasons = append(reasons, clampCustomCertConsole)
		consoleCustom = false
	}
	if downloadsCustom && !certCoversHost(certs.Downloads, urlHost(out.Spec.Ingress.ClientDownloadsURL)) {
		out.Spec.Ingress.ClientDownloadsURL = opts.DownloadsURL
		reasons = append(reasons, clampCustomCertDownloads)
		downloadsCustom = false
	}

	return out, reasons
}

// resolveCustomHostnames applies the cert-independent hostname
// resolution clamps to an already-ClampConsole-sanitized CR: the
// platform-domain rule (a custom hostname under the platform's base
// domain is platform territory) and the equal-hostname guard (console
// and downloads resolving to the same host would make one SNI backend
// silently shadow the other; the downloads endpoint yields). The
// returned reasons are clamp reasons. The certificate-activation
// retraction is deliberately NOT part of the resolution: it depends on
// the carried material, and the carry gate must validate against a
// cert-independent pair.
func resolveCustomHostnames(out *operatorv1.Console, certs CustomCertState, opts *Options) []string {
	var reasons []string

	consoleCustom := customHostnameActive(out.Spec.Ingress.ConsoleURL, opts.ConsoleURL)
	downloadsCustom := customHostnameActive(out.Spec.Ingress.ClientDownloadsURL, opts.DownloadsURL)

	// the domain rule: a custom hostname on the platform's base domain
	// or a direct child of it is platform territory (the platform router
	// serves its SNI names and the platform wildcard certificates live at
	// exactly one label under the domain), clamped to the platform value
	// whatever its certificate covers; deeper subdomains are delegated
	// territory and stay allowed
	if consoleCustom && UnderPlatformDomain(urlHost(out.Spec.Ingress.ConsoleURL), certs.PlatformDomain) {
		out.Spec.Ingress.ConsoleURL = opts.ConsoleURL
		reasons = append(reasons, clampConsoleURLPlatformDomain)
	}
	if downloadsCustom && UnderPlatformDomain(urlHost(out.Spec.Ingress.ClientDownloadsURL), certs.PlatformDomain) {
		out.Spec.Ingress.ClientDownloadsURL = opts.DownloadsURL
		reasons = append(reasons, clampDownloadsURLPlatformDomain)
		downloadsCustom = customHostnameActive(out.Spec.Ingress.ClientDownloadsURL, opts.DownloadsURL)
	}

	// the equal-hostname guard: with both endpoints behind one
	// SNI-routing router, equal resolved hostnames make one backend
	// silently shadow the other — the downloads endpoint yields to its
	// platform value
	if downloadsCustom {
		consoleHost := urlHost(out.Spec.Ingress.ConsoleURL)
		downloadsHost := urlHost(out.Spec.Ingress.ClientDownloadsURL)
		if downloadsHost != "" && downloadsHost == consoleHost {
			out.Spec.Ingress.ClientDownloadsURL = opts.DownloadsURL
			reasons = append(reasons, clampEqualResolvedHostname)
		}
	}

	return reasons
}

// ResolvedHostnames returns the FINAL resolved console and downloads
// hostnames of an already-ClampConsole-sanitized CR: the guest override
// (or platform value) after the cert-independent resolution clamps — the
// platform-domain rule and the equal-hostname guard — but BEFORE the
// certificate-activation retraction. This is the pair the carry-time
// validation checks the guest certificate against: cert-independent (so
// a rejection cannot oscillate with the retraction) yet final (so a
// clamp that changes the served host is accounted for, and a
// certificate covering the peer's actual hostname is caught).
func ResolvedHostnames(cr *operatorv1.Console, certs CustomCertState, opts *Options) (consoleHost, downloadsHost string) {
	if cr == nil {
		return "", ""
	}
	out := cr.DeepCopy()
	if Enabled(opts) {
		resolveCustomHostnames(out, certs, opts)
	}
	return urlHost(out.Spec.Ingress.ConsoleURL), urlHost(out.Spec.Ingress.ClientDownloadsURL)
}

// ResolveConsoleServingCert returns the secret name the bridge's
// serving-cert volume should be backed by: the carried guest console
// certificate when it covers the effective console hostname, the
// platform secret (--serving-cert-secret) otherwise. Coverage is by the
// RESOLVED hostname, whatever it is: a carried certificate covering a
// CUSTOM hostname mounts (the guest override the retraction left in
// place), and so does one covering the PLATFORM hostname — the placement
// counterpart of upstream folding a custom secret onto the default route
// when the custom hostname is empty or equals the default (route.go,
// NewRouteConfig): the default Route is CPO's passthrough route in
// placement, so the fold is the bridge mount, and no route-TLS write on
// the default route happens. The second return value reports an uncovered
// CUSTOM hostname (the retraction the sanitizing wrapper already applied;
// kept as defense in depth: an uncovered custom hostname yields the
// platform certificate whatever the caller did). A platform hostname the
// carried certificate does not cover is NOT a retraction — the platform
// certificate simply stays, the fail-soft fold equivalent.
func ResolveConsoleServingCert(effectiveConsoleURL string, consoleCert *corev1.Secret, opts *Options) (string, bool) {
	if !Enabled(opts) {
		// cluster mode: the service-CA-signed console-serving-cert
		return api.ConsoleServingCertName, false
	}
	platform := opts.ServingCertSecretName
	host := urlHost(effectiveConsoleURL)
	if host != "" && certCoversHost(consoleCert, host) {
		return CustomCertSecretName, false
	}
	if !customHostnameActive(effectiveConsoleURL, opts.ConsoleURL) {
		return platform, false
	}
	return platform, true
}

// ResolveDownloadsServingCert is the downloads-side counterpart: the
// downloads TLS sidecar mounts the carried guest DOWNLOADS certificate
// (DownloadsCustomCertSecretName — its own, never the console one) when it
// covers the effective downloads hostname — custom or platform, the same
// platform-hostname fold equivalence as ResolveConsoleServingCert;
// otherwise the platform downloads secret. Per-endpoint separation is the
// design: the console certificate is never consulted for the downloads
// hostname.
func ResolveDownloadsServingCert(effectiveDownloadsURL string, downloadsCert *corev1.Secret, opts *Options) (string, bool) {
	platform := EffectiveDownloadsServingCertSecretName(opts)
	if !Enabled(opts) {
		// cluster mode: the downloads Route terminates TLS itself; no
		// placement sidecar secret applies
		return "", false
	}
	host := urlHost(effectiveDownloadsURL)
	if host != "" && certCoversHost(downloadsCert, host) {
		return DownloadsCustomCertSecretName, false
	}
	if !customHostnameActive(effectiveDownloadsURL, opts.DownloadsURL) {
		return platform, false
	}
	return platform, true
}

// EffectiveConsoleServingCertSecretName returns the secret name backing
// the bridge's serving-cert volume in placement mode: the fetched
// secret's name when it carries one (the operator fetched the effective
// secret — the carried guest certificate when it covers the custom
// console hostname), the --serving-cert-secret value otherwise. A nil or
// unnamed secret (unit-test shape) falls back to the platform value.
func EffectiveConsoleServingCertSecretName(secret *corev1.Secret, opts *Options) string {
	if secret != nil && secret.Name != "" {
		return secret.Name
	}
	if opts != nil {
		return opts.ServingCertSecretName
	}
	return api.ConsoleServingCertName
}

// customHostnameActive reports whether the effective URL carries a guest
// custom hostname: it differs from the platform value the clamp would have
// filled in (an equal value means either the guest set exactly the
// platform hostname or the clamp filled the platform default — both are
// platform-hostname territory the platform certificate covers).
func customHostnameActive(effectiveURL, platformURL string) bool {
	return effectiveURL != "" && effectiveURL != platformURL
}

// certCoversHost reports whether the kubernetes.io/tls secret's
// certificate is valid for the host: the leaf certificate's SANs (with the
// CN fallback and wildcard matching x509 hostname verification applies)
// must cover it. A nil secret, a missing tls.crt, or an unparseable
// certificate does not cover anything — the caller fails soft to the
// platform certificate.
func certCoversHost(secret *corev1.Secret, host string) bool {
	if secret == nil || host == "" {
		return false
	}
	certPEM, ok := secret.Data["tls.crt"]
	if !ok {
		return false
	}
	block, _ := pem.Decode(certPEM)
	if block == nil {
		return false
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return false
	}
	return cert.VerifyHostname(host) == nil
}

// CustomCertReference returns the guest-side source secret reference from
// the sanitized Console CR: spec.route.secret, the cluster-mode
// custom-certificate convention, kept by the placement clamp as the
// console certificate source. Empty means no console carry.
func CustomCertReference(cr *operatorv1.Console) configv1.SecretNameReference {
	if cr == nil {
		return configv1.SecretNameReference{}
	}
	return cr.Spec.Route.Secret
}
