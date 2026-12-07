package service

import (
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	coreinformersv1 "k8s.io/client-go/informers/core/v1"
	coreclientv1 "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/klog/v2"

	operatorsv1 "github.com/openshift/api/operator/v1"
	configclientv1 "github.com/openshift/client-go/config/clientset/versioned/typed/config/v1"
	configinformer "github.com/openshift/client-go/config/informers/externalversions"
	configlistersv1 "github.com/openshift/client-go/config/listers/config/v1"
	operatorinformersv1 "github.com/openshift/client-go/operator/informers/externalversions/operator/v1"
	operatorv1listers "github.com/openshift/client-go/operator/listers/operator/v1"
	"github.com/openshift/console-operator/bindata"
	"github.com/openshift/console-operator/pkg/api"
	"github.com/openshift/console-operator/pkg/console/controllers/util"
	"github.com/openshift/console-operator/pkg/console/placement"
	"github.com/openshift/console-operator/pkg/console/status"
	deploymentsub "github.com/openshift/console-operator/pkg/console/subresource/deployment"
	routesub "github.com/openshift/console-operator/pkg/console/subresource/route"
	"github.com/openshift/library-go/pkg/controller/factory"
	"github.com/openshift/library-go/pkg/operator/events"
	"github.com/openshift/library-go/pkg/operator/resource/resourceapply"
	"github.com/openshift/library-go/pkg/operator/resource/resourceread"
	"github.com/openshift/library-go/pkg/operator/v1helpers"
)

// servingCertSecretNameAnnotation is the service-CA serving-cert request
// annotation; the "-"-suffixed form removes it. Removing the plain key from
// the map never takes effect through EnsureObjectMeta's merge-on-update,
// while the "-"" suffix key is honored on both create and update.
const servingCertSecretNameAnnotation = "service.beta.openshift.io/serving-cert-secret-name"

// ctrl just needs the clients so it can make requests
// the informers will automatically notify it of changes
// and kick the sync loop
type ServiceSyncController struct {
	serviceName    string
	operatorClient v1helpers.OperatorClient
	serviceClient  coreclientv1.ServicesGetter

	operatorConfigLister       operatorv1listers.ConsoleLister
	ingressConfigLister        configlistersv1.IngressLister
	infrastructureConfigLister configlistersv1.InfrastructureLister
	clusterVersionLister       configlistersv1.ClusterVersionLister

	// placement mode (nil leaves the default behavior unchanged)
	placement *placement.Options
}

// factory func needs clients and informers
// informers to start them up, clients to pass
func NewServiceSyncController(
	serviceName string,
	// top level config
	configClient configclientv1.ConfigV1Interface,
	configInformer configinformer.SharedInformerFactory,
	// clients
	operatorClient v1helpers.OperatorClient,
	corev1Client coreclientv1.CoreV1Interface,
	// informers
	operatorConfigInformer operatorinformersv1.ConsoleInformer,
	serviceInformer coreinformersv1.ServiceInformer,
	// placement mode (nil leaves the default behavior unchanged)
	placementOpts *placement.Options,
	// events
	recorder events.Recorder,
) factory.Controller {

	ctrl := &ServiceSyncController{
		serviceName:                serviceName,
		operatorClient:             operatorClient,
		operatorConfigLister:       operatorConfigInformer.Lister(),
		ingressConfigLister:        configInformer.Config().V1().Ingresses().Lister(),
		serviceClient:              corev1Client,
		infrastructureConfigLister: configInformer.Config().V1().Infrastructures().Lister(),
		clusterVersionLister:       configInformer.Config().V1().ClusterVersions().Lister(),

		placement: placementOpts,
	}

	configV1Informers := configInformer.Config().V1()

	return factory.New().
		WithFilteredEventsInformers( // configs
			util.IncludeNamesFilter(api.ConfigResourceName),
			operatorConfigInformer.Informer(),
			configV1Informers.Ingresses().Informer(),
		).WithFilteredEventsInformers( // console resources
		util.IncludeNamesFilter(serviceName, ctrl.getRedirectServiceName()),
		serviceInformer.Informer(),
	).ResyncEvery(time.Minute).WithSync(ctrl.Sync).
		ToController("ConsoleServiceController", recorder.WithComponentSuffix("console-service-controller"))
}

func (c *ServiceSyncController) Sync(ctx context.Context, controllerContext factory.SyncContext) error {
	operatorConfig, err := c.operatorConfigLister.Get(api.ConfigResourceName)
	if err != nil {
		return err
	}
	updatedOperatorConfig := operatorConfig.DeepCopy()

	switch updatedOperatorConfig.Spec.ManagementState {
	case operatorsv1.Managed:
		klog.V(4).Infof("console-operator is in a managed state: syncing %q service", c.serviceName)
	case operatorsv1.Unmanaged:
		klog.V(4).Infof("console-operator is in an unmanaged state: skipping service %q sync", c.serviceName)
		return nil
	case operatorsv1.Removed:
		klog.V(4).Infof("console-operator is in a removed state: deleting %q service", c.serviceName)
		if err = c.removeService(ctx, c.getRedirectServiceName()); err != nil {
			return err
		}
		return c.removeService(ctx, c.serviceName)
	default:
		return fmt.Errorf("unknown state: %v", updatedOperatorConfig.Spec.ManagementState)
	}

	statusHandler := status.NewStatusHandler(c.operatorClient)

	ingressConfig, err := c.ingressConfigLister.Get(api.ConfigResourceName)
	if err != nil {
		return statusHandler.FlushAndReturn(ctx, err)
	}
	// placement mode: componentRoutes stripped, so no custom-hostname
	// console-redirect service is derived from guest configuration
	ingressConfig, _ = placement.ClampIngress(ingressConfig, c.placement)
	infrastructureConfig, err := c.infrastructureConfigLister.Get(api.ConfigResourceName)
	if err != nil {
		return statusHandler.FlushAndReturn(ctx, err)
	}
	clusterVersionConfig, err := c.clusterVersionLister.Get("version")
	if err != nil {
		return statusHandler.FlushAndReturn(ctx, err)
	}

	// Change the type of the service to NodePort if the ingress capability is disabled.
	ingressDisabled := util.IsExternalControlPlaneWithIngressDisabled(infrastructureConfig, clusterVersionConfig)

	// Service name matches the Route's so it can be used as well, for creating RouteConfig
	routeConfig := routesub.NewRouteConfig(updatedOperatorConfig, ingressConfig, c.serviceName)

	requiredSvc := c.getDefaultService(ingressDisabled)
	svcErr := util.RetryOnTransientError(func() error {
		_, _, err := resourceapply.ApplyService(ctx, c.serviceClient, controllerContext.Recorder(), requiredSvc)
		return err
	})
	statusHandler.AddConditions(status.HandleProgressingOrDegraded("ServiceSync", "FailedApply", svcErr))
	if svcErr != nil {
		return statusHandler.FlushAndReturn(ctx, svcErr)
	}

	// we are only creating redirect service for the `console` route
	if c.serviceName == api.OpenShiftConsoleServiceName {
		redirectSvcErrReason, svcErr := c.SyncRedirectService(ctx, routeConfig, controllerContext)
		statusHandler.AddConditions(status.HandleProgressingOrDegraded("RedirectServiceSync", redirectSvcErrReason, svcErr))
	}

	return statusHandler.FlushAndReturn(ctx, svcErr)
}

func (c *ServiceSyncController) SyncRedirectService(ctx context.Context, routeConfig *routesub.RouteConfig, controllerContext factory.SyncContext) (string, error) {
	if !routeConfig.IsCustomHostnameSet() {
		err := util.RetryOnTransientError(func() error {
			return c.removeService(ctx, c.getRedirectServiceName())
		})
		if err != nil {
			return "FailedDelete", err
		}
		return "", nil
	}
	requiredRedirectService := c.getRedirectService()
	redirectSvcErr := util.RetryOnTransientError(func() error {
		_, _, err := resourceapply.ApplyService(ctx, c.serviceClient, controllerContext.Recorder(), requiredRedirectService)
		return err
	})
	if redirectSvcErr != nil {
		return "FailedApply", redirectSvcErr
	}
	return "", nil
}

func (c *ServiceSyncController) removeService(ctx context.Context, serviceName string) error {
	err := c.serviceClient.Services(api.OperandNamespace()).Delete(ctx, serviceName, metav1.DeleteOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

func (c *ServiceSyncController) getDefaultService(ingressDisabled bool) *corev1.Service {
	var service *corev1.Service
	if placement.Enabled(c.placement) {
		// Third branch: in placement mode the platform router dials the
		// Service's ClusterIP:8443 directly, so the service port must equal
		// the target port (upstream's 443->8443 mapping would leave nothing
		// listening on ClusterIP:8443) and no service-CA-signed serving
		// cert is ever requested (TLS terminates at the bridge pod from a
		// provided secret). The downloads pod is the exception: it listens
		// on plain HTTP :8080 by itself and only the oauth-proxy TLS
		// sidecar (OAUTH_PROXY_IMAGE) serves :8443 — the Service targets
		// whichever port is actually listening.
		port := int32(api.ConsoleContainerTargetPort)
		portName := "https"
		if c.serviceName == api.DownloadsResourceName && !deploymentsub.HasDownloadsTLSProxy() {
			port = int32(api.DownloadsPort)
			portName = api.DownloadsPortName
		}
		service = resourceread.ReadServiceV1OrDie(bindata.MustAsset(fmt.Sprintf("assets/services/%s-service.yaml", c.serviceName)))
		service.Spec.Type = corev1.ServiceTypeClusterIP
		service.Spec.Ports = []corev1.ServicePort{
			{
				Name:       portName,
				Protocol:   corev1.ProtocolTCP,
				Port:       port,
				TargetPort: intstr.FromInt32(port),
			},
		}
		if service.Annotations == nil {
			service.Annotations = map[string]string{}
		}
		// don't request a service-CA-signed cert: on a non-OpenShift
		// management cluster the annotation is inert; on an OpenShift one
		// it would mint a useless (and wrong-cluster) cert. The "-"-suffixed
		// key is honored on both create and update; deleting the plain key
		// is not (EnsureObjectMeta merges annotations).
		delete(service.Annotations, servingCertSecretNameAnnotation)
		service.Annotations[servingCertSecretNameAnnotation+"-"] = ""
		// the manifest carries the default operand namespace; follow the
		// parameterized one
		service.Namespace = api.OperandNamespace()
		return service
	}
	if !ingressDisabled {
		service = resourceread.ReadServiceV1OrDie(bindata.MustAsset(fmt.Sprintf("assets/services/%s-service.yaml", c.serviceName)))
	} else {
		service = resourceread.ReadServiceV1OrDie(bindata.MustAsset(fmt.Sprintf("assets/services/%s-nodeport-service.yaml", c.serviceName)))
	}
	// the manifest carries the default operand namespace; follow the
	// parameterized one
	service.Namespace = api.OperandNamespace()

	return service
}

func (c *ServiceSyncController) getRedirectService() *corev1.Service {
	service := resourceread.ReadServiceV1OrDie(bindata.MustAsset(fmt.Sprintf("assets/services/%s-redirect-service.yaml", c.serviceName)))
	// the manifest carries the default operand namespace; follow the
	// parameterized one
	service.Namespace = api.OperandNamespace()

	return service
}

func (c *ServiceSyncController) getRedirectServiceName() string {
	return fmt.Sprintf("%s-redirect", c.serviceName)
}
