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
	"github.com/openshift/console-operator/pkg/console/placement"
	"github.com/openshift/console-operator/pkg/console/starter"
	"github.com/openshift/console-operator/pkg/console/version"
)

func NewOperator() *cobra.Command {

	var configKubeconfig, deploymentKubeconfig, operandNamespace string
	var placementMode, servingCertSecret, downloadsServingCertSecret, consoleURL, downloadsURL string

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
					Placement: placement.Options{
						Mode:                           placement.Mode(placementMode),
						ServingCertSecretName:          servingCertSecret,
						DownloadsServingCertSecretName: downloadsServingCertSecret,
						ConsoleURL:                     consoleURL,
						DownloadsURL:                   downloadsURL,
					},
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
	cmd.Flags().StringVar(&placementMode, "placement", "cluster",
		"Operand placement mode: cluster (default) or control-plane (HyperShift control-plane component on the management cluster; requires --config-kubeconfig).")
	cmd.Flags().StringVar(&servingCertSecret, "serving-cert-secret", "",
		"control-plane placement: name of the kubernetes.io/tls secret (tls.crt/tls.key) in the operand namespace that provides the bridge serving certificate (covering only the console hostname).")
	cmd.Flags().StringVar(&downloadsServingCertSecret, "downloads-serving-cert-secret", "",
		"control-plane placement: name of the kubernetes.io/tls secret (tls.crt/tls.key) in the operand namespace that provides the downloads TLS sidecar's certificate (covering only the downloads hostname). Empty derives console-downloads-serving-cert.")
	cmd.Flags().StringVar(&consoleURL, "console-url", "",
		"control-plane placement: externally visible console URL, absolute https with no path (an explicit port is allowed and preserved — the bridge derives its OAuth redirect URI from it).")
	cmd.Flags().StringVar(&downloadsURL, "downloads-url", "",
		"control-plane placement: externally visible CLI downloads URL, absolute https with no port and no path. Optional; without it no ConsoleCLIDownload CR is synced.")
	return cmd
}
