package route

import (
	"testing"

	routev1 "github.com/openshift/api/route/v1"

	"github.com/openshift/console-operator/pkg/api"
	"github.com/openshift/console-operator/pkg/console/placement"
)

// customRoutesContract is the CPO-rendered customRoutes contract the
// placement custom Routes are built from: names included (whitelisted in
// CPO's operand-route list), the TLS termination, and the complete
// hypershift label set (router admission plus the external-dns exclusion).
func customRoutesContract() *placement.CustomRoutes {
	return &placement.CustomRoutes{
		Name:           "console-custom",
		DownloadsName:  "downloads-custom",
		TLSTermination: "passthrough",
		Labels: map[string]string{
			"hypershift.openshift.io/route-visibility":     "private",
			"hypershift.openshift.io/hosted-control-plane": "hcp-namespace",
		},
	}
}

// TestPlacementConsoleCustomRoute asserts the placement-mode custom console
// Route shape: upstream's console-custom manifest (targeting the ClusterIP
// console service's https port) with EVERY hypershift-specific setting —
// the rendered name, the TLS termination policy and the label set — taken
// verbatim from the CPO-rendered customRoutes contract, not hardcoded in
// the operator, and no owner references (the deployment cluster does not
// host the Console CR).
func TestPlacementConsoleCustomRoute(t *testing.T) {
	route := PlacementConsoleCustomRoute("custom.example.com", customRoutesContract())

	if route.Name != "console-custom" {
		t.Errorf("expected the contract's rendered name, got %q", route.Name)
	}
	if route.Namespace != api.OperandNamespace() {
		t.Errorf("expected route namespace %q, got %q", api.OperandNamespace(), route.Namespace)
	}
	if route.Spec.Host != "custom.example.com" {
		t.Errorf("expected the custom hostname, got %q", route.Spec.Host)
	}
	if route.Spec.TLS == nil || route.Spec.TLS.Termination != routev1.TLSTerminationPassthrough {
		t.Errorf("expected the contract's TLS termination (passthrough), got %+v", route.Spec.TLS)
	}
	if route.Spec.TLS != nil && (route.Spec.TLS.Certificate != "" || route.Spec.TLS.Key != "") {
		t.Errorf("a passthrough route must carry no certificate: %+v", route.Spec.TLS)
	}
	if route.Spec.To.Kind != "Service" || route.Spec.To.Name != api.OpenShiftConsoleServiceName {
		t.Errorf("expected the console service target, got %+v", route.Spec.To)
	}
	if route.Spec.Port == nil || route.Spec.Port.TargetPort.String() != "https" {
		t.Errorf("expected the service's https port (8443 in placement mode), got %+v", route.Spec.Port)
	}
	if len(route.OwnerReferences) != 0 {
		t.Errorf("expected no owner references, got %v", route.OwnerReferences)
	}
	// the manifest's own label survives under the rendered set
	if route.Labels["app"] != api.OpenShiftConsoleName {
		t.Errorf("expected the app label, got %v", route.Labels)
	}
	// the rendered labels are applied verbatim (router admission and the
	// external-dns exclusion)
	if got := route.Labels["hypershift.openshift.io/route-visibility"]; got != "private" {
		t.Errorf("expected the rendered route-visibility label, got %q", got)
	}
	if got := route.Labels["hypershift.openshift.io/hosted-control-plane"]; got != "hcp-namespace" {
		t.Errorf("expected the rendered admission label, got %q", got)
	}
}

// TestPlacementDownloadsCustomRoute asserts the downloads-side shape: the
// downloads-custom manifest with the placement target port (8443 by
// number — the Service's port name follows the TLS sidecar's presence,
// the port does not) and the contract settings, under the rendered
// downloads name.
func TestPlacementDownloadsCustomRoute(t *testing.T) {
	route := PlacementDownloadsCustomRoute("dl.example.com", customRoutesContract())

	if route.Name != "downloads-custom" {
		t.Errorf("expected the contract's rendered downloads name, got %q", route.Name)
	}
	if route.Spec.Host != "dl.example.com" {
		t.Errorf("expected the custom hostname, got %q", route.Spec.Host)
	}
	if route.Spec.TLS == nil || route.Spec.TLS.Termination != routev1.TLSTerminationPassthrough {
		t.Errorf("expected the contract's TLS termination (passthrough), got %+v", route.Spec.TLS)
	}
	if route.Spec.To.Kind != "Service" || route.Spec.To.Name != api.DownloadsResourceName {
		t.Errorf("expected the downloads service target, got %+v", route.Spec.To)
	}
	if route.Spec.Port == nil || route.Spec.Port.TargetPort.IntValue() != 8443 {
		t.Errorf("expected targetPort 8443, got %+v", route.Spec.Port)
	}
	if len(route.OwnerReferences) != 0 {
		t.Errorf("expected no owner references, got %v", route.OwnerReferences)
	}
	if got := route.Labels["hypershift.openshift.io/route-visibility"]; got != "private" {
		t.Errorf("expected the rendered route-visibility label, got %q", got)
	}
}

// TestPlacementCustomRouteContractOptionalLabels asserts a contract without
// labels builds Routes with no hypershift labels (the manifest's own only):
// a missing or empty labels map is "no labels", not an error.
func TestPlacementCustomRouteContractOptionalLabels(t *testing.T) {
	contract := customRoutesContract()
	contract.Labels = nil
	route := PlacementConsoleCustomRoute("custom.example.com", contract)

	if route.Labels["app"] != api.OpenShiftConsoleName {
		t.Errorf("expected the manifest app label to survive, got %v", route.Labels)
	}
	for k := range route.Labels {
		if k != "app" {
			t.Errorf("expected no labels beyond the manifest's, got %q=%q", k, route.Labels[k])
		}
	}
}

// TestEffectiveCustomRoutes asserts the contract validation: the section is
// optional (nil, no error), a present section requires the names and a
// supported TLS termination (the config is the single source — the
// operator invents no defaults), and the labels are optional.
func TestEffectiveCustomRoutes(t *testing.T) {
	// absent section: nil, no error
	if cr, err := (&placement.Scheduling{}).EffectiveCustomRoutes(); cr != nil || err != nil {
		t.Errorf("expected no contract and no error for an absent section, got (%v, %v)", cr, err)
	}
	if cr, err := (*placement.Scheduling)(nil).EffectiveCustomRoutes(); cr != nil || err != nil {
		t.Errorf("expected no contract and no error for a nil scheduling, got (%v, %v)", cr, err)
	}
	// the complete contract validates, labels optional
	s := &placement.Scheduling{CustomRoutes: &placement.CustomRoutes{Name: "console-custom", DownloadsName: "downloads-custom", TLSTermination: "passthrough"}}
	if cr, err := s.EffectiveCustomRoutes(); err != nil || cr == nil || cr.Name != "console-custom" {
		t.Errorf("expected the complete contract to validate, got (%v, %v)", cr, err)
	}
	// each required field missing: an error naming it
	for field, contract := range map[string]*placement.CustomRoutes{
		"name":           {DownloadsName: "downloads-custom", TLSTermination: "passthrough"},
		"downloadsName":  {Name: "console-custom", TLSTermination: "passthrough"},
		"tlsTermination": {Name: "console-custom", DownloadsName: "downloads-custom"},
	} {
		if _, err := (&placement.Scheduling{CustomRoutes: contract}).EffectiveCustomRoutes(); err == nil {
			t.Errorf("expected an error for a customRoutes section without %s", field)
		}
	}
	// unsupported termination: an error naming the supported value
	s = &placement.Scheduling{CustomRoutes: &placement.CustomRoutes{Name: "console-custom", DownloadsName: "downloads-custom", TLSTermination: "edge"}}
	if _, err := s.EffectiveCustomRoutes(); err == nil {
		t.Error("expected an error for an unsupported tlsTermination")
	}
}
