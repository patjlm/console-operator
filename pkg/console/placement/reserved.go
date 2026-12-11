package placement

import (
	"strings"

	operatorv1 "github.com/openshift/api/operator/v1"
	"k8s.io/apimachinery/pkg/util/sets"
)

// ProviderCAConfigMapName is the fixed operand-namespace name of the OIDC
// provider CA copy in placement mode.
const ProviderCAConfigMapName = "console-oidc-provider-ca"

// ProviderCACopyName returns the operand-namespace name of the OIDC
// provider CA copy: the fixed console-oidc-provider-ca in placement mode
// (a guest-chosen source name is never an object name in the shared HCP
// namespace), the guest-chosen source name in cluster mode (upstream
// behavior).
func ProviderCACopyName(sourceName string, opts *Options) string {
	if Enabled(opts) {
		return ProviderCAConfigMapName
	}
	return sourceName
}

// logoSourceNames lists the guest ConfigMap names the customization's
// Logos reference.
func logoSourceNames(customization *operatorv1.ConsoleCustomization) []string {
	var names []string
	for _, logo := range customization.Logos {
		for _, theme := range logo.Themes {
			if theme.Source.ConfigMap != nil && theme.Source.ConfigMap.Name != "" {
				names = append(names, theme.Source.ConfigMap.Name)
			}
		}
	}
	return names
}

// logoTypeOrder and themeModeOrder fix the slot enumeration order behind
// LogoCopyDestinations: masthead before favicon, dark before light.
var (
	logoTypeOrder  = []operatorv1.LogoType{operatorv1.LogoTypeMasthead, operatorv1.LogoTypeFavicon}
	themeModeOrder = []operatorv1.ThemeMode{operatorv1.ThemeModeDark, operatorv1.ThemeModeLight}
)

// logoCopyName returns the fixed operand name of the custom-logo copy for
// one logo slot: console-custom-logo-<type>, with a -<mode> suffix when
// the two theme modes of the type carry different ConfigMaps (each mode's
// source needs its own copy).
func logoCopyName(logoType operatorv1.LogoType, mode operatorv1.ThemeMode) string {
	name := "console-custom-logo-" + strings.ToLower(string(logoType))
	if mode != "" {
		name += "-" + strings.ToLower(string(mode))
	}
	return name
}

// LogoCopyDestinations maps every guest custom-logo ConfigMap the
// customization references to its operand-namespace copy destination,
// keyed by the guest source name. Cluster mode (or nil options) maps
// every source to itself: the copies keep the guest-chosen source names,
// the upstream behavior. Placement mode gives every source a FIXED
// destination, so a guest-chosen name is never an object name in the
// shared operand (HCP) namespace:
//
//   - each logo TYPE with references copies under
//     console-custom-logo-<type> (masthead or favicon; the deprecated
//     customLogoFile is the masthead slot), and
//   - when the two theme modes of a type reference different ConfigMaps,
//     each mode's source gets its own copy, suffixed -dark / -light.
//
// A source referenced by several slots (both modes of a type, or both
// types) is copied once, under the destination of its first slot in
// (masthead, favicon) x (dark, light) order.
func LogoCopyDestinations(customization *operatorv1.ConsoleCustomization, opts *Options) map[string]string {
	destinations := map[string]string{}
	if !Enabled(opts) {
		// cluster mode: the copy keeps the source name
		for _, name := range logoSourceNames(customization) {
			destinations[name] = name
		}
		if customization.CustomLogoFile.Name != "" {
			destinations[customization.CustomLogoFile.Name] = customization.CustomLogoFile.Name
		}
		return destinations
	}
	// remember each source's destination once, under the first slot that
	// references it
	assign := func(source, destination string) {
		if source != "" {
			if _, exists := destinations[source]; !exists {
				destinations[source] = destination
			}
		}
	}
	for _, logoType := range logoTypeOrder {
		// the guest ConfigMap each theme mode of this type references
		// (the API allows each type at most once)
		modeSources := map[operatorv1.ThemeMode]string{}
		for _, logo := range customization.Logos {
			if logo.Type != logoType {
				continue
			}
			for _, theme := range logo.Themes {
				if theme.Source.ConfigMap != nil {
					modeSources[theme.Mode] = theme.Source.ConfigMap.Name
				}
			}
		}
		distinct := sets.New[string]()
		for _, mode := range themeModeOrder {
			if modeSources[mode] != "" {
				distinct.Insert(modeSources[mode])
			}
		}
		switch distinct.Len() {
		case 0:
			// no reference for this type
		case 1:
			// one source for the whole type (the common shape, and the
			// shape the deprecated customLogoFile API produces): the
			// unsuffixed per-type name
			assign(distinct.UnsortedList()[0], logoCopyName(logoType, ""))
		default:
			// dark and light carry different ConfigMaps: each mode's
			// source gets its own copy
			for _, mode := range themeModeOrder {
				assign(modeSources[mode], logoCopyName(logoType, mode))
			}
		}
	}
	// the deprecated customLogoFile API is the masthead slot: one source
	// serving both theme modes (see the console-config builder), so the
	// unsuffixed masthead name — unless the (API-forbidden) Logos list
	// already claimed the source
	assign(customization.CustomLogoFile.Name, logoCopyName(operatorv1.LogoTypeMasthead, ""))
	return destinations
}
