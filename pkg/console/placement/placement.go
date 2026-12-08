// Package placement implements the control-plane placement mode: the console
// operand runs as a HyperShift control-plane component on the management
// cluster (in the HCP namespace), exposure is platform-owned, and TLS is
// served by the bridge pod from a platform-provided certificate.
//
// The mode is operator-side configuration only: the flags live on the
// operator Deployment, which is created by the control-plane operator on the
// management cluster, outside guest reach. No new user-facing API field.
package placement

import (
	"fmt"
	"net/url"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"
)

// ConsoleHost returns the host the console-config's consoleBaseAddress is
// built from. In placement mode the operator-side console URL is
// authoritative and may carry an explicit port (a console served on a
// non-443 port, for example behind a port-forward): the bridge derives its
// OAuth redirect URI from consoleBaseAddress, so the port must survive.
// Cluster-mode URLs are route-derived and always 443 — the hostname-only
// form keeps that behavior unchanged.
func ConsoleHost(u *url.URL, opts *Options) string {
	if Enabled(opts) {
		return u.Host
	}
	return u.Hostname()
}

// urlHost returns the host part of an absolute https URL, or "" when the
// URL is not usable.
func urlHost(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil || u.Hostname() == "" {
		return ""
	}
	return u.Hostname()
}

// URLHost is the exported form of urlHost: the host part of an absolute
// https URL, or "" when the URL is not usable. Consumers outside the
// placement package (the custom-certificate carry in the main sync) need
// the desired effective hostname of a URL field.
func URLHost(rawURL string) string {
	return urlHost(rawURL)
}

// PlatformDomain returns the platform's base domain — derived from the
// Infrastructure apiServerURL (the -k8s-public-endpoint source): the
// host with its first label dropped (api.<cluster>.<domain> →
// <cluster>.<domain>; on HCP the per-cluster domain the control-plane
// router serves its SNI names under). The platform names and their
// wildcard certificates live at exactly ONE label under this domain
// (see UnderPlatformDomain for the boundary). An apiServerURL
// that yields no multi-label host returns "" — the domain rule is
// skipped (the input is platform-rendered; missing means the platform
// did not provide it).
func PlatformDomain(apiServerURL string) string {
	host := urlHost(apiServerURL)
	if host == "" {
		return ""
	}
	labels := strings.Split(host, ".")
	if len(labels) < 2 {
		return ""
	}
	return strings.Join(labels[1:], ".")
}

// UnderPlatformDomain reports whether host is the platform domain
// itself or a DIRECT child of it (one label under the domain): the
// territory the platform router serves its exact-hostname SNI ACLs on
// and the platform wildcard certificates cover — a custom hostname
// there could collide with a platform name or fall under a platform
// wildcard (the coalescing hazard). Deeper subdomains are delegated
// territory (for example the guest ingress zone, NS-delegated from the
// platform) and are allowed as custom hostnames: preserved guest-side
// console URLs live there. An empty domain never matches.
func UnderPlatformDomain(host, domain string) bool {
	if domain == "" || host == "" {
		return false
	}
	if host == domain {
		return true
	}
	_, rest, _ := strings.Cut(host, ".")
	return rest == domain
}

// DefaultDownloadsServingCertSecretName is the derived name of the
// downloads serving-cert secret when --downloads-serving-cert-secret is
// empty.
const DefaultDownloadsServingCertSecretName = "console-downloads-serving-cert"

// EffectiveDownloadsServingCertSecretName returns the secret the downloads
// TLS sidecar mounts: the flag value, or the derived default when unset. A
// nil Options falls back to the default (the sidecar is placement-only, so
// a nil Options never reaches the emission path).
func EffectiveDownloadsServingCertSecretName(opts *Options) string {
	if opts != nil && opts.DownloadsServingCertSecretName != "" {
		return opts.DownloadsServingCertSecretName
	}
	return DefaultDownloadsServingCertSecretName
}

// Mode selects where the console operand is placed.
type Mode string

const (
	// ModeCluster is the default: the operand runs in the operand namespace
	// of the deployment API with operator-managed routes (today's behavior).
	ModeCluster Mode = "cluster"
	// ModeControlPlane places the operand as a control-plane component:
	// ClusterIP-only service dialed directly by the platform router, TLS
	// from a provided secret, off-cluster bridge talking to the config API.
	ModeControlPlane Mode = "control-plane"
)

// Options carries the operator-side placement configuration resolved from
// flags. A nil Options or Mode == ModeCluster means "not in placement mode"
// and leaves every code path unchanged.
type Options struct {
	// Mode is the placement mode. Only "cluster" and "control-plane" are
	// valid; anything else fails validation.
	Mode Mode

	// ServingCertSecretName is the name of the secret in the operand (HCP)
	// namespace that carries the bridge serving certificate. It must be a
	// kubernetes.io/tls secret with tls.crt/tls.key; cert-manager output
	// matches. The certificate is hot-reloaded by the bridge on every
	// handshake, so renewals do not require a rollout.
	ServingCertSecretName string

	// DownloadsServingCertSecretName is the name of the secret in the operand
	// (HCP) namespace that carries the downloads TLS sidecar's certificate.
	// Optional; empty derives DefaultDownloadsServingCertSecretName. The
	// certificate must cover ONLY the downloads hostname (and the bridge
	// cert only the console hostname): both endpoints can share one router
	// LB IP behind SNI-routed passthrough, and browsers HTTP/2-coalesce
	// same-IP connections — a certificate validating both origins lets a
	// downloads request ride the console connection and land on the
	// bridge's auth flow. Same kubernetes.io/tls shape (cert-manager output
	// matches) and hot-reload caveat as the bridge certificate.
	DownloadsServingCertSecretName string

	// ConsoleURL is the externally visible console URL. It must be absolute
	// https with no path, query or fragment; an explicit port is allowed
	// and preserved: the bridge derives its OAuth redirect URI from the
	// console base address, so a console served on a non-443 port (for
	// example behind a port-forward) must carry that port here to match the
	// registered redirect URI.
	ConsoleURL string

	// DownloadsURL is the externally visible CLI downloads URL, subject to
	// the same format rules. Optional; without it no ConsoleCLIDownload CR
	// is synced in placement mode (there is no route to derive it from).
	DownloadsURL string

	// DownloadsTLSProxy reports whether the downloads oauth-proxy TLS
	// sidecar will be emitted (OAUTH_PROXY_IMAGE set on the operator). It is
	// not a flag: the starter resolves it from the operator environment,
	// and the console CR clamp uses it to clear a guest downloads URL
	// override when nothing can terminate it.
	DownloadsTLSProxy bool
}

// Enabled reports whether control-plane placement is active. A nil receiver
// is allowed so callers can write placement.Enabled(opts) without nil checks.
func Enabled(opts *Options) bool {
	return opts != nil && opts.Mode == ModeControlPlane
}

// Validate checks the placement options at startup, failing fast on
// inconsistent input. configKubeconfigSet and dualMode are asserted
// explicitly rather than implied: control-plane placement only makes sense
// reading CRs and cluster config from the guest cluster through a config
// kubeconfig.
func Validate(opts *Options, configKubeconfigSet, dualMode bool) error {
	if opts == nil {
		return nil
	}

	switch opts.Mode {
	case "":
		opts.Mode = ModeCluster
		fallthrough
	case ModeCluster:
		if opts.ServingCertSecretName != "" || opts.DownloadsServingCertSecretName != "" || opts.ConsoleURL != "" || opts.DownloadsURL != "" {
			return fmt.Errorf("--serving-cert-secret, --downloads-serving-cert-secret, --console-url and --downloads-url require --placement=control-plane")
		}
		return nil
	case ModeControlPlane:
	default:
		return fmt.Errorf("unknown --placement mode %q (must be cluster or control-plane)", opts.Mode)
	}

	if !configKubeconfigSet {
		return fmt.Errorf("--placement=control-plane requires --config-kubeconfig pointing at the guest cluster API")
	}
	if !dualMode {
		return fmt.Errorf("--placement=control-plane requires dual-API mode (--config-kubeconfig must be set to a kubeconfig loaded separately from the in-cluster configuration: the mode is selected by which kubeconfig flags are set, not by comparing API endpoints)")
	}
	if opts.ServingCertSecretName == "" {
		return fmt.Errorf("--placement=control-plane requires --serving-cert-secret (a kubernetes.io/tls secret with tls.crt/tls.key in the operand namespace)")
	}
	// a port is allowed on the console URL and preserved into
	// consoleBaseAddress (the bridge derives its OAuth redirect URI from it)
	if err := validateHTTPSURL("--console-url", opts.ConsoleURL, true); err != nil {
		return err
	}
	if opts.DownloadsURL != "" {
		if err := validateHTTPSURL("--downloads-url", opts.DownloadsURL, false); err != nil {
			return err
		}
	}
	return nil
}

// validateHTTPSURL enforces the URL shape the placement mode can honor:
// absolute https, a DNS-resolvable host (a malformed host like "a;b"
// parses as a URL yet would produce a Route the router can never admit —
// and, on the guest-override path, one the operator must not feed into
// exposure), no path, no query or fragment. With allowPort an explicit
// port is accepted and preserved (the console URL feeds
// consoleBaseAddress, from which the bridge derives its OAuth redirect
// URI); without it a port is rejected (the downloads URL is served as-is
// in CLI download links and no port is expected there).
func validateHTTPSURL(flag, value string, allowPort bool) error {
	if value == "" {
		return fmt.Errorf("%s is required", flag)
	}
	u, err := url.Parse(value)
	if err != nil {
		return fmt.Errorf("%s must be a valid URL: %w", flag, err)
	}
	if u.Scheme != "https" {
		return fmt.Errorf("%s must use https, got %q", flag, u.Scheme)
	}
	if u.Host == "" {
		return fmt.Errorf("%s must be absolute with a host, got %q", flag, value)
	}
	if errs := validation.IsDNS1123Subdomain(u.Hostname()); len(errs) != 0 {
		return fmt.Errorf("%s must carry a DNS-resolvable hostname (%v): %q", flag, errs, value)
	}
	if u.Port() != "" && !allowPort {
		return fmt.Errorf("%s must not carry a port: %q", flag, value)
	}
	if u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("%s must not carry a path, query or fragment: %q", flag, value)
	}
	return nil
}
