package placement

import (
	"context"

	operatorv1 "github.com/openshift/api/operator/v1"

	"github.com/openshift/library-go/pkg/operator/v1helpers"
)

// NewClampedOperatorClient wraps an operator client so its READS observe
// the placement-mode clamps: managementState reported Managed,
// unsupportedConfigOverrides cleared — the same sanitization
// ClampConsole applies to the Console CR. The status-writing controllers
// that read the guest CR through the generic operator client (management
// state, unsupported-config-overrides, log level) would otherwise mirror
// the RAW guest values into the ClusterOperator status, undoing the
// clamps: a guest admin's Removed state would set ManagementStateDegraded
// and leftover unsupportedConfigOverrides would pin Upgradeable=False,
// even though every workload decision sees the clamped CR.
//
// Writes pass through unchanged (observedConfig and status updates keep
// their raw-CR field-manager ownership); only GetOperatorState and
// GetOperatorStateWithQuorum are sanitized. Outside placement mode the
// inner client is returned as is.
func NewClampedOperatorClient(inner v1helpers.OperatorClientWithFinalizers, opts *Options) v1helpers.OperatorClientWithFinalizers {
	if !Enabled(opts) {
		return inner
	}
	return &clampedOperatorClient{OperatorClientWithFinalizers: inner}
}

type clampedOperatorClient struct {
	v1helpers.OperatorClientWithFinalizers
}

var _ v1helpers.OperatorClientWithFinalizers = (*clampedOperatorClient)(nil)

func (c *clampedOperatorClient) GetOperatorState() (*operatorv1.OperatorSpec, *operatorv1.OperatorStatus, string, error) {
	spec, status, rv, err := c.OperatorClientWithFinalizers.GetOperatorState()
	return clampOperatorSpec(spec), status, rv, err
}

func (c *clampedOperatorClient) GetOperatorStateWithQuorum(ctx context.Context) (*operatorv1.OperatorSpec, *operatorv1.OperatorStatus, string, error) {
	spec, status, rv, err := c.OperatorClientWithFinalizers.GetOperatorStateWithQuorum(ctx)
	return clampOperatorSpec(spec), status, rv, err
}

// clampOperatorSpec returns a copy of the spec with the placement-mode
// clamps applied. A nil spec (the not-found case) passes through.
func clampOperatorSpec(spec *operatorv1.OperatorSpec) *operatorv1.OperatorSpec {
	if spec == nil {
		return nil
	}
	out := spec.DeepCopy()
	if out.ManagementState != operatorv1.Managed {
		out.ManagementState = operatorv1.Managed
	}
	if len(out.UnsupportedConfigOverrides.Raw) != 0 {
		out.UnsupportedConfigOverrides.Raw = nil
	}
	return out
}
