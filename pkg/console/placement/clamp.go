package placement

import (
	configv1 "github.com/openshift/api/config/v1"
	operatorv1 "github.com/openshift/api/operator/v1"
)

// Clamp reasons, surfaced through the ConfigClamped condition and events.
const (
	clampManagementState        = "managementState forced to Managed"
	clampLegacyRouteHostname    = "legacy spec.route.hostname cleared (spec.route.secret kept as the custom-certificate source)"
	clampConsoleURL             = "spec.ingress.consoleURL replaced by the operator value"
	clampClientDownloadsURL     = "spec.ingress.clientDownloadsURL replaced by the operator value"
	clampDownloadsURLNoTLSProxy = "spec.ingress.clientDownloadsURL cleared (no downloads TLS proxy)"
	clampUnsupportedConfig      = "unsupportedConfigOverrides cleared"
	clampIngressComponentRoutes = "ingress componentRoutes stripped"
	clampCustomCertConsole      = "custom console hostname withheld: the guest console certificate is missing, rejected or does not cover it (platform hostname and certificate in use)"
	clampCustomCertDownloads    = "custom downloads hostname withheld: the guest downloads certificate is missing, rejected or does not cover it (platform hostname and certificate in use)"

	clampConsoleURLPlatformDomain   = "custom console hostname is under the platform base domain (platform territory): replaced by the operator value"
	clampDownloadsURLPlatformDomain = "custom downloads hostname is under the platform base domain (platform territory): replaced by the operator value"

	clampEqualResolvedHostname = "console and downloads hostnames resolve to the same host: the downloads hostname is replaced by the operator value (equal hostnames would make one SNI backend shadow the other)"
)

// ClampConsole returns a sanitized copy of the Console CR for placement
// mode: managementState reported Managed, the legacy spec.route.hostname
// cleared (spec.route.secret is kept — it names the guest custom-
// certificate carry source, see customcert.go), the
// ingress URL fields carrying the EFFECTIVE values (a non-empty guest value
// — the user override — wins; the operator-side flags supply the platform
// defaults when the guest fields are empty; a malformed guest value is
// replaced by the operator value and counted
// as a clamp; a guest downloads URL is
// cleared when the downloads TLS proxy is absent), and
// unsupportedConfigOverrides cleared. The guest Console CR is
// user-facing configuration for a management-side workload; without
// the clamp a guest cluster-admin could rewrite servingInfo,
// consoleBaseAddress and the off-cluster endpoint settings on a workload
// they do not own. The second return value lists the clamps that
// fired (empty when nothing changed).
func ClampConsole(cr *operatorv1.Console, opts *Options) (*operatorv1.Console, []string) {
	if !Enabled(opts) || cr == nil {
		return cr, nil
	}

	out := cr.DeepCopy()
	var reasons []string

	// the guest downloads URL override, before the platform default fill:
	// the no-TLS-proxy clamp below must clear a guest-set value, not a
	// platform flag value that startup validation already keeps empty
	guestDownloadsURL := out.Spec.Ingress.ClientDownloadsURL

	if out.Spec.ManagementState != operatorv1.Managed {
		// Removed is acted on in ~11 controllers and Unmanaged freezes
		// reconciliation of a management-side workload; the HostedCluster
		// spec is the lifecycle owner. Report Managed and clamp per
		// controller is untenable.
		out.Spec.ManagementState = operatorv1.Managed
		reasons = append(reasons, clampManagementState)
	}
	if out.Spec.Route.Hostname != "" {
		// spec.route.hostname is legacy custom-hostname configuration:
		// in placement mode the host derives from the effective console
		// URL. spec.route.secret is KEPT — it is the guest custom-certificate
		// carry source (see customcert.go), the one piece of the legacy
		// convention placement mode honors.
		out.Spec.Route.Hostname = ""
		reasons = append(reasons, clampLegacyRouteHostname)
	}
	// URL precedence, user override first: a non-empty guest value wins
	// (custom-hostname support), the operator flag supplies the platform
	// default when the guest field is empty (not a clamp — nothing the
	// guest admin set changes), and a malformed guest value is replaced by
	// the operator value (counted: the guest admin set something the
	// operator could not honor). Downstream consumers read the effective
	// values off the sanitized copy.
	if out.Spec.Ingress.ConsoleURL == "" {
		out.Spec.Ingress.ConsoleURL = opts.ConsoleURL
	} else if out.Spec.Ingress.ConsoleURL != opts.ConsoleURL {
		if err := validateHTTPSURL("spec.ingress.consoleURL", out.Spec.Ingress.ConsoleURL, true); err != nil {
			out.Spec.Ingress.ConsoleURL = opts.ConsoleURL
			reasons = append(reasons, clampConsoleURL)
		}
	}
	if out.Spec.Ingress.ClientDownloadsURL == "" {
		out.Spec.Ingress.ClientDownloadsURL = opts.DownloadsURL
	} else if out.Spec.Ingress.ClientDownloadsURL != opts.DownloadsURL {
		if err := validateHTTPSURL("spec.ingress.clientDownloadsURL", out.Spec.Ingress.ClientDownloadsURL, false); err != nil {
			out.Spec.Ingress.ClientDownloadsURL = opts.DownloadsURL
			reasons = append(reasons, clampClientDownloadsURL)
		}
	}
	// A guest downloads URL override needs the oauth-proxy TLS sidecar to
	// terminate it; without OAUTH_PROXY_IMAGE the downloads pod serves
	// plain HTTP and nothing can honor an https URL, so the override is
	// clamped to empty (no ConsoleCLIDownload CR, no downloads Route). The
	// platform flag cannot reach this state: startup validation rejects
	// --downloads-url without OAUTH_PROXY_IMAGE, so only a guest-set value
	// is cleared.
	if guestDownloadsURL != "" && !opts.DownloadsTLSProxy && out.Spec.Ingress.ClientDownloadsURL != "" {
		out.Spec.Ingress.ClientDownloadsURL = ""
		reasons = append(reasons, clampDownloadsURLNoTLSProxy)
	}
	if len(out.Spec.UnsupportedConfigOverrides.Raw) != 0 {
		out.Spec.UnsupportedConfigOverrides.Raw = nil
		reasons = append(reasons, clampUnsupportedConfig)
	}

	return out, reasons
}

// ClampIngress returns a copy of the Ingress CR with the console/downloads
// componentRoutes stripped from spec and status. Component routes are
// guest-side custom-domain configuration; in placement mode exposure is
// platform-owned and TLS terminates at the bridge pod, so honoring them
// would produce wrong hostnames and an unusable console-redirect service.
func ClampIngress(in *configv1.Ingress, opts *Options) (*configv1.Ingress, []string) {
	if !Enabled(opts) || in == nil {
		return in, nil
	}
	if !hasManagedComponentRoutes(in.Spec.ComponentRoutes) {
		// no console/downloads componentRoute in the spec: nothing this
		// operator acts on — other components' entries and observed status
		// entries are not the operator's business
		return in, nil
	}

	out := in.DeepCopy()
	out.Spec.ComponentRoutes = withoutManagedComponentRoutes(out.Spec.ComponentRoutes)
	out.Status.ComponentRoutes = withoutManagedComponentRouteStatuses(out.Status.ComponentRoutes)
	return out, []string{clampIngressComponentRoutes}
}

// managed componentRoute names: the console operator's operands
const (
	consoleComponentRoute   = "console"
	downloadsComponentRoute = "downloads"
)

// hasManagedComponentRoute reports whether the spec carries a console or
// downloads componentRoute — the entries whose custom hostnames would
// produce wrong exposure for a management-side workload.
func hasManagedComponentRoutes(routes []configv1.ComponentRouteSpec) bool {
	for _, r := range routes {
		if r.Name == consoleComponentRoute || r.Name == downloadsComponentRoute {
			return true
		}
	}
	return false
}

// withoutManagedComponentRoutes strips the console/downloads entries,
// leaving other components' componentRoutes untouched.
func withoutManagedComponentRoutes(routes []configv1.ComponentRouteSpec) []configv1.ComponentRouteSpec {
	out := make([]configv1.ComponentRouteSpec, 0, len(routes))
	for _, r := range routes {
		if r.Name != consoleComponentRoute && r.Name != downloadsComponentRoute {
			out = append(out, r)
		}
	}
	return out
}

// withoutManagedComponentRouteStatuses is the status-side counterpart.
func withoutManagedComponentRouteStatuses(routes []configv1.ComponentRouteStatus) []configv1.ComponentRouteStatus {
	out := make([]configv1.ComponentRouteStatus, 0, len(routes))
	for _, r := range routes {
		if r.Name != consoleComponentRoute && r.Name != downloadsComponentRoute {
			out = append(out, r)
		}
	}
	return out
}
