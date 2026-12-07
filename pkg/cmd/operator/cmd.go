package operator

import (
	// golang
	"context"
	// 3rd party
	"github.com/spf13/cobra"
	"k8s.io/utils/clock"

	// kube / openshift
	"github.com/openshift/library-go/pkg/controller/controllercmd"
	// us
	"github.com/openshift/console-operator/pkg/console/starter"
	"github.com/openshift/console-operator/pkg/console/version"
)

func NewOperator() *cobra.Command {

	var configKubeconfig, deploymentKubeconfig, operandNamespace string

	cmd := controllercmd.
		NewControllerCommandConfig(
			"console-operator",
			version.Get(),
			// forward the dual-API flags to the starter while preserving
			// library-go's RunOperator callback signature
			func(ctx context.Context, controllerContext *controllercmd.ControllerContext) error {
				return starter.RunOperator(ctx, controllerContext, starter.DualAPIOptions{
					ConfigKubeconfig:     configKubeconfig,
					DeploymentKubeconfig: deploymentKubeconfig,
					OperandNamespace:     operandNamespace,
				})
			},
			clock.RealClock{}).
		NewCommandWithContext(context.TODO())
	cmd.Use = "operator"
	cmd.Short = "Start the Console Operator"
	// TODO: better docs on this
	// should probably give example usage, etc
	// https://github.com/spf13/cobra#create-rootcmd
	cmd.Long = `An Operator for a web console for OpenShift.
				`
	cmd.Flags().StringVar(&configKubeconfig, "config-kubeconfig", "",
		"Path to a kubeconfig file for the API server serving custom resources and cluster configuration. Empty uses the in-cluster configuration.")
	cmd.Flags().StringVar(&deploymentKubeconfig, "deployment-kubeconfig", "",
		"Path to a kubeconfig file for the API server receiving the console operand workloads. Empty uses the in-cluster configuration.")
	cmd.Flags().StringVar(&operandNamespace, "operand-namespace", "",
		"Namespace the console operand workloads are applied to. Empty falls back to the OPERAND_NAMESPACE environment variable, then to openshift-console. Identity references (Authentication.status.oidcClients) stay pinned to openshift-console on the config cluster; OAuthClient is cluster-scoped and has no namespace.")
	return cmd
}
