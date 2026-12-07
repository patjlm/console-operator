package placement

import (
	configv1 "github.com/openshift/api/config/v1"
	operatorv1 "github.com/openshift/api/operator/v1"
)

// Clamp reasons, surfaced through the ConfigClamped condition and events.
const (
	clampManagementState        = "managementState forced to Managed"
	clampLegacyRoute            = "legacy spec.route cleared"
	clampConsoleURL             = "spec.ingress.consoleURL replaced by the operator value"
	clampClientDownloadsURL     = "spec.ingress.clientDownloadsURL replaced by the operator value"
	clampUnsupportedConfig      = "unsupportedConfigOverrides cleared"
	clampIngressComponentRoutes = "ingress componentRoutes stripped"
)

// ClampConsole returns a sanitized copy of the Console CR for placement
// mode: managementState reported Managed, legacy spec.route cleared,
// spec.ingress replaced by the operator-side values (the external URLs come
// from flags, not from the guest CR), and unsupportedConfigOverrides
// cleared. The guest Console CR is user-facing configuration for a
// management-side workload; without the clamp a guest cluster-admin could
// rewrite servingInfo, consoleBaseAddress and the off-cluster endpoint
// settings on a workload they do not own. The second return value lists the
// clamps that fired (empty when nothing changed).
func ClampConsole(cr *operatorv1.Console, opts *Options) (*operatorv1.Console, []string) {
	if !Enabled(opts) || cr == nil {
		return cr, nil
	}

	out := cr.DeepCopy()
	var reasons []string

	if out.Spec.ManagementState != operatorv1.Managed {
		// Removed is acted on in ~11 controllers and Unmanaged freezes
		// reconciliation of a management-side workload; the HostedCluster
		// spec is the lifecycle owner. Report Managed and clamp per
		// controller is untenable.
		out.Spec.ManagementState = operatorv1.Managed
		reasons = append(reasons, clampManagementState)
	}
	if out.Spec.Route.Hostname != "" || out.Spec.Route.Secret.Name != "" {
		out.Spec.Route = operatorv1.ConsoleConfigRoute{}
		reasons = append(reasons, clampLegacyRoute)
	}
	// a URL clamp is counted only when the guest carried a value of its
	// own: an empty guest field is a default, not a clamp the guest admin
	// can see. The operator value is written either way (downstream
	// consumers read it off the sanitized copy).
	if out.Spec.Ingress.ConsoleURL != opts.ConsoleURL {
		if out.Spec.Ingress.ConsoleURL != "" {
			reasons = append(reasons, clampConsoleURL)
		}
		out.Spec.Ingress.ConsoleURL = opts.ConsoleURL
	}
	if out.Spec.Ingress.ClientDownloadsURL != opts.DownloadsURL {
		if out.Spec.Ingress.ClientDownloadsURL != "" {
			reasons = append(reasons, clampClientDownloadsURL)
		}
		out.Spec.Ingress.ClientDownloadsURL = opts.DownloadsURL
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
