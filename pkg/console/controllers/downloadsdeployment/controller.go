package downloadsdeployment

import (
	"context"
	"fmt"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	appsinformersv1 "k8s.io/client-go/informers/apps/v1"
	appsclientv1 "k8s.io/client-go/kubernetes/typed/apps/v1"
	"k8s.io/klog/v2"

	configv1 "github.com/openshift/api/config/v1"
	operatorv1 "github.com/openshift/api/operator/v1"
	configinformer "github.com/openshift/client-go/config/informers/externalversions"
	configlistersv1 "github.com/openshift/client-go/config/listers/config/v1"
	operatorinformerv1 "github.com/openshift/client-go/operator/informers/externalversions/operator/v1"
	operatorlistersv1 "github.com/openshift/client-go/operator/listers/operator/v1"
	"github.com/openshift/console-operator/pkg/api"
	"github.com/openshift/console-operator/pkg/console/placement"
	"github.com/openshift/console-operator/pkg/console/status"
	"github.com/openshift/library-go/pkg/controller/factory"
	"github.com/openshift/library-go/pkg/operator/events"
	"github.com/openshift/library-go/pkg/operator/resource/resourceapply"
	"github.com/openshift/library-go/pkg/operator/resource/resourcemerge"
	"github.com/openshift/library-go/pkg/operator/v1helpers"
	coreinformersv1 "k8s.io/client-go/informers/core/v1"
	corev1listers "k8s.io/client-go/listers/core/v1"

	"github.com/openshift/console-operator/pkg/console/controllers/util"
	deploymentsub "github.com/openshift/console-operator/pkg/console/subresource/deployment"
)

type DownloadsDeploymentSyncController struct {
	operatorClient v1helpers.OperatorClient
	// configs
	consoleOperatorLister operatorlistersv1.ConsoleLister
	infrastructureLister  configlistersv1.InfrastructureLister
	// core kube
	deploymentClient appsclientv1.DeploymentsGetter
	// placement mode (nil leaves the default behavior unchanged)
	placement        *placement.Options
	schedulingLister corev1listers.ConfigMapLister
	// operand-namespace secret lister (placement mode): the carried guest
	// custom-certificate secret, read fail-soft
	operandSecretsLister corev1listers.SecretLister
}

func NewDownloadsDeploymentSyncController(
	// clients
	operatorClient v1helpers.OperatorClient,
	// informer
	configInformer configinformer.SharedInformerFactory,
	operatorConfigInformer operatorinformerv1.ConsoleInformer,
	// core kube
	deploymentClient appsclientv1.DeploymentsGetter,
	deploymentInformer appsinformersv1.DeploymentInformer,
	// placement mode: scheduling template ConfigMap (operand namespace)
	placementOpts *placement.Options,
	configMapInformer coreinformersv1.ConfigMapInformer,
	// operand-namespace secrets (placement mode: the guest custom-cert
	// carry; watched by name so a landing or renewed certificate re-emits
	// the deployment)
	operandSecretsInformer coreinformersv1.SecretInformer,
	// events
	recorder events.Recorder,
) factory.Controller {
	configV1Informers := configInformer.Config().V1()

	ctrl := &DownloadsDeploymentSyncController{
		// configs
		operatorClient:        operatorClient,
		consoleOperatorLister: operatorConfigInformer.Lister(),
		infrastructureLister:  configInformer.Config().V1().Infrastructures().Lister(),
		// clients
		deploymentClient: deploymentClient,

		placement:            placementOpts,
		schedulingLister:     configMapInformer.Lister(),
		operandSecretsLister: operandSecretsInformer.Lister(),
	}

	configNameFilter := util.IncludeNamesFilter(api.ConfigResourceName)
	downloadsNameFilter := util.IncludeNamesFilter(api.OpenShiftConsoleDownloadsDeploymentName)

	factoryBuilder := factory.New().
		WithFilteredEventsInformers( // infrastructure configs
			configNameFilter,
			operatorConfigInformer.Informer(),
			configV1Informers.Infrastructures().Informer(),
		).WithFilteredEventsInformers( // downloads deployment
		downloadsNameFilter,
		deploymentInformer.Informer(),
	)
	if placement.Enabled(placementOpts) {
		factoryBuilder = factoryBuilder.WithFilteredEventsInformers(
			util.IncludeNamesFilter(placement.SchedulingConfigMapName),
			configMapInformer.Informer(),
		).WithFilteredEventsInformers(
			// the carried guest custom-certificate secret: its arrival or
			// renewal flips the effective downloads certificate (and the
			// custom-hostname retraction)
			util.IncludeNamesFilter(placement.CustomCertSecretName, placement.DownloadsCustomCertSecretName),
			operandSecretsInformer.Informer(),
		)
	}
	return factoryBuilder.ResyncEvery(time.Minute).WithSync(ctrl.Sync).
		ToController("ConsoleDownloadsDeploymentSyncController", recorder.WithComponentSuffix("console-downloads-deployment-controller"))
}

func (c *DownloadsDeploymentSyncController) Sync(ctx context.Context, controllerContext factory.SyncContext) error {
	operatorConfig, err := c.consoleOperatorLister.Get(api.ConfigResourceName)
	if err != nil {
		return err
	}
	operatorConfigCopy := operatorConfig.DeepCopy()

	switch operatorConfigCopy.Spec.ManagementState {
	case operatorv1.Managed:
		klog.V(4).Infoln("console is in a managed state: syncing downloads deployment")
	case operatorv1.Unmanaged:
		klog.V(4).Infoln("console is in an unmanaged state: skipping downloads deployment sync")
		return nil
	case operatorv1.Removed:
		klog.V(4).Infoln("console is in an removed state: removing synced downloads deployment")
		return c.removeDownloadsDeployment(ctx)
	default:
		return fmt.Errorf("unknown state: %v", operatorConfigCopy.Spec.ManagementState)
	}
	statusHandler := status.NewStatusHandler(c.operatorClient)

	infrastructureConfig, err := c.infrastructureLister.Get(api.ConfigResourceName)
	statusHandler.AddCondition(status.HandleDegraded("DownloadsDeploymentSync", "FailedInfrastructureConfigGet", err))
	if err != nil {
		return statusHandler.FlushAndReturn(ctx, err)
	}

	actualDownloadsDownloadsDeployment, _, downloadsDeploymentErr := c.SyncDownloadsDeployment(ctx, operatorConfigCopy, infrastructureConfig, controllerContext)
	statusHandler.AddConditions(status.HandleProgressingOrDegraded("DownloadsDeploymentSync", "FailedApply", downloadsDeploymentErr))
	if downloadsDeploymentErr != nil {
		return statusHandler.FlushAndReturn(ctx, downloadsDeploymentErr)
	}
	statusHandler.UpdateDeploymentGeneration(actualDownloadsDownloadsDeployment)

	return statusHandler.FlushAndReturn(ctx, nil)
}

func (c *DownloadsDeploymentSyncController) SyncDownloadsDeployment(ctx context.Context, operatorConfigCopy *operatorv1.Console, infrastructureConfig *configv1.Infrastructure, controllerContext factory.SyncContext) (*appsv1.Deployment, bool, error) {

	scheduling, err := c.getPlacementScheduling()
	if err != nil {
		return nil, false, err
	}
	// the carried guest downloads custom-certificate secret, read
	// fail-soft: absent (the guest has not created the source secret, or
	// the carry has not landed) means the platform downloads certificate
	// stays in effect
	downloadsCertSecret, _ := c.operandSecretsLister.Secrets(api.OperandNamespace()).Get(placement.DownloadsCustomCertSecretName)
	requiredDownloadsDeployment := deploymentsub.DefaultDownloadsDeployment(operatorConfigCopy, infrastructureConfig, c.placement, scheduling, downloadsCertSecret)

	var actualDeployment *appsv1.Deployment
	var deploymentChanged bool
	deploymentErr := util.RetryOnTransientError(func() error {
		var e error
		actualDeployment, deploymentChanged, e = resourceapply.ApplyDeployment(ctx,
			c.deploymentClient,
			controllerContext.Recorder(),
			requiredDownloadsDeployment,
			resourcemerge.ExpectedDeploymentGeneration(requiredDownloadsDeployment, operatorConfigCopy.Status.Generations),
		)
		return e
	})
	return actualDeployment, deploymentChanged, deploymentErr
}

func (c *DownloadsDeploymentSyncController) removeDownloadsDeployment(ctx context.Context) error {
	err := c.deploymentClient.Deployments(api.OperandNamespace()).Delete(ctx, api.OpenShiftConsoleDownloadsDeploymentName, metav1.DeleteOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

// getPlacementScheduling reads the scheduling/sidecar template ConfigMap
// from the operand (HCP) namespace; a missing ConfigMap yields nil and the
// placement defaults apply.
func (c *DownloadsDeploymentSyncController) getPlacementScheduling() (*placement.Scheduling, error) {
	if !placement.Enabled(c.placement) {
		return nil, nil
	}
	cm, err := c.schedulingLister.ConfigMaps(api.OperandNamespace()).Get(placement.SchedulingConfigMapName)
	if err != nil {
		if apierrors.IsNotFound(err) {
			// the konnectivity sidecar is mandatory in placement mode: a
			// missing template degrades the sync instead of silently
			// emitting a bridge whose service proxies dial the management
			// cluster's DNS
			return nil, placement.KonnectivityRequired(placement.SchedulingConfigMapName, api.OperandNamespace())
		}
		return nil, err
	}
	scheduling, err := placement.ParseScheduling(cm)
	if err != nil {
		return nil, err
	}
	if scheduling == nil {
		return nil, placement.KonnectivityRequired(placement.SchedulingConfigMapName, api.OperandNamespace())
	}
	return scheduling, nil
}
