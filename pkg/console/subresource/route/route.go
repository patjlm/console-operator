package route

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"net/url"
	"strings"
	"time"

	// kube
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/klog/v2"

	configv1 "github.com/openshift/api/config/v1"
	operatorv1 "github.com/openshift/api/operator/v1"
	routev1 "github.com/openshift/api/route/v1"
	routeclient "github.com/openshift/client-go/route/clientset/versioned/typed/route/v1"
	routev1listers "github.com/openshift/client-go/route/listers/route/v1"
	"github.com/openshift/library-go/pkg/operator/resource/resourcemerge"
	"github.com/openshift/library-go/pkg/operator/resource/resourceread"
	"github.com/openshift/library-go/pkg/route/routeapihelpers"

	"github.com/openshift/console-operator/bindata"
	"github.com/openshift/console-operator/pkg/api"
	"github.com/openshift/console-operator/pkg/console/placement"
)

const AdditionalRouteLabel = "console.openshift.io/additional-route"

// operatorManagedLabels are labels set by the operator itself (not by the
// admin via ComponentRouteSpec.Labels). These are preserved during label
// reconciliation and never removed.
var operatorManagedLabels = map[string]struct{}{
	"app":                {},
	AdditionalRouteLabel: {},
}

// holds information about custom TLS certificate and its key
type CustomTLSCert struct {
	Certificate string
	Key         string
}

type RouteConfig struct {
	defaultRoute RouteControllerSpec
	customRoute  RouteControllerSpec
	domain       string
	routeName    string
}

type RouteControllerSpec struct {
	Hostname   string
	SecretName string
}

func getComponentRouteSpec(ingressConfig *configv1.Ingress, componentName string) *configv1.ComponentRouteSpec {
	for i, componentRoute := range ingressConfig.Spec.ComponentRoutes {
		if componentRoute.Name == componentName && componentRoute.Namespace == api.OperandNamespace() {
			return ingressConfig.Spec.ComponentRoutes[i].DeepCopy()
		}
	}
	return nil
}

func getComponentRouteStatus(ingressConfig *configv1.Ingress, componentName string) *configv1.ComponentRouteStatus {
	for i, componentRoute := range ingressConfig.Status.ComponentRoutes {
		if componentRoute.Name == componentName && componentRoute.Namespace == api.OperandNamespace() {
			return ingressConfig.Status.ComponentRoutes[i].DeepCopy()
		}
	}
	return nil
}

func NewRouteConfig(operatorConfig *operatorv1.Console, ingressConfig *configv1.Ingress, routeName string) *RouteConfig {
	defaultRoute := RouteControllerSpec{
		Hostname: GetDefaultRouteHost(routeName, ingressConfig),
	}
	var customRoute RouteControllerSpec
	var isIngressConfigCustomHostnameSet bool

	// Custom Hostname in ingress config takes precedent over console operator's config
	componentRouteSpec := getComponentRouteSpec(ingressConfig, routeName)
	if componentRouteSpec != nil {
		customRoute.Hostname = string(componentRouteSpec.Hostname)
		if componentRouteSpec.ServingCertKeyPairSecret.Name != "" {
			customRoute.SecretName = componentRouteSpec.ServingCertKeyPairSecret.Name
		}
		isIngressConfigCustomHostnameSet = true
	}

	// Legacy behaviour, operatorConfig only configures custom hostname for "console" route.
	// The custom route hostname doesn't have to be set if admin just wants to set the custom
	// TLS for the default route.
	if !isIngressConfigCustomHostnameSet && routeName == api.OpenShiftConsoleRouteName {
		if len(operatorConfig.Spec.Route.Secret.Name) != 0 {
			customRoute.SecretName = operatorConfig.Spec.Route.Secret.Name
		}
		customRoute.Hostname = operatorConfig.Spec.Route.Hostname
	}

	// if Hostname for custom route is the same as the Hostname for the default route
	// OR if the custom route Hostname is not set:
	// - if the custom route TLS secret is set and set it for the default route
	// - unset Hostname and TLS secret for the custom route
	if defaultRoute.Hostname == customRoute.Hostname || len(customRoute.Hostname) == 0 {
		if len(customRoute.SecretName) != 0 {
			defaultRoute.SecretName = customRoute.SecretName
		}
		customRoute.Hostname = ""
		customRoute.SecretName = ""
	}

	routeConfig := &RouteConfig{
		defaultRoute: defaultRoute,
		customRoute:  customRoute,
		domain:       ingressConfig.Spec.Domain,
		routeName:    routeName,
	}

	return routeConfig
}

func (rc *RouteConfig) GetRouteName() string {
	return rc.routeName
}

func (rc *RouteConfig) GetDefaultRoute() RouteControllerSpec {
	return rc.defaultRoute
}

func (rc *RouteConfig) GetCustomRoute() RouteControllerSpec {
	return rc.customRoute
}

func (rc *RouteConfig) HostnameMatch() bool {
	return rc.customRoute.Hostname == rc.defaultRoute.Hostname
}

func (rc *RouteConfig) IsCustomHostnameSet() bool {
	return len(rc.customRoute.Hostname) != 0
}

func (rc *RouteConfig) GetCustomRouteHostname() string {
	return rc.customRoute.Hostname
}

func (rc *RouteConfig) IsCustomTLSSecretSet() bool {
	return len(rc.customRoute.SecretName) != 0
}

func (rc *RouteConfig) IsDefaultTLSSecretSet() bool {
	return len(rc.defaultRoute.SecretName) != 0
}

func (rc *RouteConfig) GetCustomTLSSecretName() string {
	return rc.customRoute.SecretName
}

func (rc *RouteConfig) GetDefaultTLSSecretName() string {
	return rc.defaultRoute.SecretName
}

func (rc *RouteConfig) GetDomain() string {
	return rc.domain
}

// Default `console` route points by default to the `console` service.
// If custom Hostname for the console is set, then the default route
// should point to the redirect `console-redirect` service and the
// created custom route should be pointing to the `console` service.
func (rc *RouteConfig) DefaultRoute(tlsConfig *CustomTLSCert, ingressConfig *configv1.Ingress) *routev1.Route {
	route := resourceread.ReadRouteV1OrDie(bindata.MustAsset(fmt.Sprintf("assets/routes/%s-route.yaml", rc.routeName)))
	// the manifest carries the default operand namespace; follow the
	// parameterized one
	route.Namespace = api.OperandNamespace()
	route.Spec.Host = GetDefaultRouteHost(rc.routeName, ingressConfig)
	setTLS(tlsConfig, route)
	return route
}

func (rc *RouteConfig) CustomRoute(tlsConfig *CustomTLSCert, routeName string) *routev1.Route {
	route := resourceread.ReadRouteV1OrDie(bindata.MustAsset(fmt.Sprintf("assets/routes/%s-custom-route.yaml", rc.routeName)))
	// the manifest carries the default operand namespace; follow the
	// parameterized one
	route.Namespace = api.OperandNamespace()
	route.Spec.Host = rc.customRoute.Hostname
	setTLS(tlsConfig, route)
	return route
}

// PlacementConsoleCustomRoute returns the custom console Route the
// operator manages in control-plane placement mode: upstream's two-route
// model — upstream's name (console-custom), upstream's manifest
// (console-custom-route.yaml, targeting the console Service's https
// port), created while a custom hostname is active and DELETED on
// reversion (see the placement route controller). The DEFAULT console
// Route is platform-owned in placement (CPO creates and manages it,
// targeting the operator's Services); the operator never writes it.
// The hypershift-specific settings — the TLS termination policy and any
// annotations the HCP router needs — come from the CPO-rendered
// customRoutes contract in the scheduling template
// (placement.CustomRoutes), not from the operator. No owner references
// are set: the operand is applied to the deployment cluster, which does
// not host the Console CR. The route-visibility label is set by the
// placement route controller at creation.
func PlacementConsoleCustomRoute(hostname string, customRoutes *placement.CustomRoutes) *routev1.Route {
	route := resourceread.ReadRouteV1OrDie(bindata.MustAsset("assets/routes/console-custom-route.yaml"))
	// the manifest carries the default operand namespace; follow the
	// parameterized one
	route.Namespace = api.OperandNamespace()
	route.Spec.Host = hostname
	applyCustomRouteSettings(route, customRoutes.Name, customRoutes)
	return route
}

// PlacementDownloadsCustomRoute is the downloads-side counterpart:
// upstream's downloads-custom manifest with the placement target port —
// 8443 by number, because the Service's port name follows the TLS
// sidecar's presence while the port does not — and the CPO-rendered
// customRoutes settings (see PlacementConsoleCustomRoute). The DEFAULT
// downloads Route is platform-owned in placement; the operator manages
// only this custom one.
func PlacementDownloadsCustomRoute(hostname string, customRoutes *placement.CustomRoutes) *routev1.Route {
	route := resourceread.ReadRouteV1OrDie(bindata.MustAsset("assets/routes/downloads-custom-route.yaml"))
	// the manifest carries the default operand namespace; follow the
	// parameterized one
	route.Namespace = api.OperandNamespace()
	route.Spec.Host = hostname
	// passthrough routing reaches the operand's own TLS listener; the
	// Service's https port is 8443 in placement mode whatever its name
	route.Spec.Port = &routev1.RoutePort{
		TargetPort: intstr.FromInt32(api.ConsoleContainerTargetPort),
	}
	applyCustomRouteSettings(route, customRoutes.DownloadsName, customRoutes)
	return route
}

// applyCustomRouteSettings writes the CPO-rendered customRoutes contract
// onto a required custom Route, verbatim: the rendered NAME, the TLS
// termination policy (the manifest's cluster-mode termination is replaced
// — TLS terminates at the operand from the carried certificate) and the
// contract LABELS (the complete hypershift label set — router admission
// plus the external-dns exclusion — merged over the manifest's app label
// so a Route built here is created already-admittable). A nil contract
// leaves the manifest values: the placement route controller fails closed
// before building, so nil never reaches an applied Route in practice.
func applyCustomRouteSettings(route *routev1.Route, name string, customRoutes *placement.CustomRoutes) {
	if customRoutes == nil {
		return
	}
	if name != "" {
		route.Name = name
	}
	route.Spec.TLS = &routev1.TLSConfig{
		Termination: routev1.TLSTerminationType(customRoutes.TLSTermination),
	}
	for k, v := range customRoutes.Labels {
		if route.Labels == nil {
			route.Labels = map[string]string{}
		}
		route.Labels[k] = v
	}
}

func (rc *RouteConfig) UnsetTLS() {
	rc.defaultRoute.SecretName = ""
	rc.customRoute.SecretName = ""
}

func GetDefaultRouteHost(routeName string, ingressConfig *configv1.Ingress) string {
	return fmt.Sprintf("%s-%s.%s", routeName, api.OperandNamespace(), ingressConfig.Spec.Domain)
}

func ApplyRoute(client routeclient.RoutesGetter, required *routev1.Route) (*routev1.Route, bool, error) {
	existing, err := client.Routes(required.Namespace).Get(context.TODO(), required.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		requiredCopy := required.DeepCopy()
		actual, err := client.Routes(requiredCopy.Namespace).Create(context.TODO(), resourcemerge.WithCleanLabelsAndAnnotations(requiredCopy).(*routev1.Route), metav1.CreateOptions{})
		return actual, true, err
	}
	if err != nil {
		return nil, false, err
	}

	existingCopy := existing.DeepCopy()
	modified := resourcemerge.BoolPtr(false)
	resourcemerge.EnsureObjectMeta(modified, &existingCopy.ObjectMeta, required.ObjectMeta)
	specSame := equality.Semantic.DeepEqual(existingCopy.Spec, required.Spec)

	if specSame && !*modified {
		klog.V(4).Infof("%s route exists and is in the correct state", existingCopy.ObjectMeta.Name)
		return existingCopy, false, nil
	}

	existingCopy.Spec = required.Spec
	actual, err := client.Routes(required.Namespace).Update(context.TODO(), existingCopy, metav1.UpdateOptions{})
	return actual, true, err
}

// ApplyAdditionalRoute applies a route with full label reconciliation.
// Unlike ApplyRoute which only merges labels additively, this function
// removes stale user-specified labels from the existing route that are
// no longer present in the required route.
func ApplyAdditionalRoute(ctx context.Context, client routeclient.RoutesGetter, required *routev1.Route) (*routev1.Route, bool, error) {
	existing, err := client.Routes(required.Namespace).Get(ctx, required.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		requiredCopy := required.DeepCopy()
		actual, err := client.Routes(requiredCopy.Namespace).Create(ctx, resourcemerge.WithCleanLabelsAndAnnotations(requiredCopy).(*routev1.Route), metav1.CreateOptions{})
		if err != nil {
			return nil, false, fmt.Errorf("failed to create additional route %s: %w", requiredCopy.Name, err)
		}
		return actual, true, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("failed to get additional route %s: %w", required.Name, err)
	}

	existingCopy := existing.DeepCopy()

	// Remove user-specified labels that are no longer in the required spec.
	// Operator-managed labels are never removed.
	labelsRemoved := false
	for k := range existingCopy.Labels {
		if _, managed := operatorManagedLabels[k]; managed {
			continue
		}
		if _, ok := required.Labels[k]; !ok {
			delete(existingCopy.Labels, k)
			labelsRemoved = true
		}
	}

	modified := resourcemerge.BoolPtr(false)
	resourcemerge.EnsureObjectMeta(modified, &existingCopy.ObjectMeta, required.ObjectMeta)
	specSame := equality.Semantic.DeepEqual(existingCopy.Spec, required.Spec)

	if specSame && !*modified && !labelsRemoved {
		klog.V(4).Infof("%s route exists and is in the correct state", existingCopy.ObjectMeta.Name)
		return existingCopy, false, nil
	}

	existingCopy.Spec = required.Spec
	actual, err := client.Routes(required.Namespace).Update(ctx, existingCopy, metav1.UpdateOptions{})
	if err != nil {
		return nil, false, fmt.Errorf("failed to update additional route %s: %w", required.Name, err)
	}
	return actual, true, nil
}

func GetActiveRouteInfo(routeClient routev1listers.RouteLister, activeRouteName string) (route *routev1.Route, routeURL *url.URL, reason string, err error) {
	route, routeErr := routeClient.Routes(api.OperandNamespace()).Get(activeRouteName)
	if routeErr != nil {
		return nil, nil, "FailedGet", routeErr
	}
	uri, _, uriErr := routeapihelpers.IngressURI(route, route.Spec.Host)
	if uriErr != nil {
		return nil, nil, "FailedIngress", uriErr
	}

	return route, uri, "", nil
}

func GetCustomTLS(customCertSecret *corev1.Secret) (*CustomTLSCert, error) {
	customTLS := &CustomTLSCert{}
	cert, certExist := customCertSecret.Data["tls.crt"]
	if !certExist {
		return nil, fmt.Errorf("custom cert secret data doesn't contain 'tls.crt' entry")
	}
	certificateVerifyErr := certificateVerifier(cert)
	if certificateVerifyErr != nil {
		return nil, fmt.Errorf("failed to verify custom certificate PEM: %w", certificateVerifyErr)
	}
	customTLS.Certificate = string(cert)

	key, keyExist := customCertSecret.Data["tls.key"]
	if !keyExist {
		return nil, fmt.Errorf("custom cert secret data doesn't contain 'tls.key' entry")
	}

	privateKeyVerifyErr := privateKeyVerifier(key)
	if privateKeyVerifyErr != nil {
		return nil, fmt.Errorf("failed to verify custom key PEM: %w", privateKeyVerifyErr)
	}
	customTLS.Key = string(key)

	return customTLS, nil
}

func certificateVerifier(customCert []byte) error {
	block, _ := pem.Decode([]byte(customCert))
	if block == nil {
		return fmt.Errorf("failed to decode certificate PEM")
	}
	certificate, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return err
	}
	now := time.Now()
	if now.After(certificate.NotAfter) {
		return fmt.Errorf("custom TLS certificate is expired")
	}
	if now.Before(certificate.NotBefore) {
		return fmt.Errorf("custom TLS certificate is not valid yet")
	}
	return nil
}

func privateKeyVerifier(customKey []byte) error {
	block, _ := pem.Decode([]byte(customKey))
	if block == nil {
		return fmt.Errorf("failed to decode key PEM")
	}
	if _, err := x509.ParsePKCS8PrivateKey(block.Bytes); err != nil {
		if _, err = x509.ParsePKCS1PrivateKey(block.Bytes); err != nil {
			if _, err = x509.ParseECPrivateKey(block.Bytes); err != nil {
				return fmt.Errorf("block %s is not valid key PEM", block.Type)
			}
		}
	}
	return nil
}

func setTLS(tlsConfig *CustomTLSCert, route *routev1.Route) {
	if tlsConfig != nil {
		route.Spec.TLS.Certificate = tlsConfig.Certificate
		route.Spec.TLS.Key = tlsConfig.Key
	}
}

func GetCustomRouteName(routeName string) string {
	return fmt.Sprintf("%s-custom", routeName)
}

var knownConsoleRouteNames = map[string]struct{}{
	api.OpenShiftConsoleRouteName:          {},
	api.OpenShiftConsoleDownloadsRouteName: {},
	api.OpenshiftConsoleCustomRouteName:    {},
	api.OpenshiftDownloadsCustomRouteName:  {},
}

func GetAdditionalComponentRouteSpecs(ingressConfig *configv1.Ingress) []configv1.ComponentRouteSpec {
	var additional []configv1.ComponentRouteSpec
	for _, cr := range ingressConfig.Spec.ComponentRoutes {
		if cr.Namespace != api.OperandNamespace() {
			continue
		}
		if _, known := knownConsoleRouteNames[string(cr.Name)]; known {
			continue
		}
		additional = append(additional, *cr.DeepCopy())
	}
	return additional
}

// GetComponentRouteSpecsByPrefix returns componentRoutes in the openshift-console
// namespace whose name starts with the given prefix, excluding the primary route
// and its *-custom variant (those are handled by SyncDefaultRoute/SyncCustomRoute).
func GetComponentRouteSpecsByPrefix(ingressConfig *configv1.Ingress, routeName string) []configv1.ComponentRouteSpec {
	customName := GetCustomRouteName(routeName)
	var specs []configv1.ComponentRouteSpec
	for _, cr := range ingressConfig.Spec.ComponentRoutes {
		if cr.Namespace != api.OperandNamespace() {
			continue
		}
		if !strings.HasPrefix(string(cr.Name), routeName) {
			continue
		}
		if string(cr.Name) == routeName || string(cr.Name) == customName {
			continue
		}
		specs = append(specs, *cr.DeepCopy())
	}
	return specs
}

func GetAdditionalRouteHostnames(ingressConfig *configv1.Ingress) []string {
	specs := GetAdditionalComponentRouteSpecs(ingressConfig)
	hostnames := make([]string, 0, len(specs))
	for _, spec := range specs {
		hostnames = append(hostnames, string(spec.Hostname))
	}
	return hostnames
}

func MakeAdditionalRoute(spec configv1.ComponentRouteSpec, customTLSCert *CustomTLSCert) *routev1.Route {
	route := resourceread.ReadRouteV1OrDie(bindata.MustAsset("assets/routes/console-route.yaml"))
	// the manifest carries the default operand namespace; follow the
	// parameterized one
	route.Namespace = api.OperandNamespace()
	route.Name = string(spec.Name)
	route.Spec.Host = string(spec.Hostname)
	if route.Labels == nil {
		route.Labels = make(map[string]string)
	}
	for k, v := range spec.Labels {
		route.Labels[k] = string(v)
	}
	// Set operator-managed labels after user labels so they can't be
	// overridden. The API rejects openshift.io/ prefixed keys anyway,
	// but this ordering makes the intent explicit.
	route.Labels[AdditionalRouteLabel] = "true"
	setTLS(customTLSCert, route)
	return route
}
