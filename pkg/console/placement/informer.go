package placement

import (
	"k8s.io/apimachinery/pkg/labels"

	operatorv1 "github.com/openshift/api/operator/v1"

	operatorinformersv1 "github.com/openshift/client-go/operator/informers/externalversions/operator/v1"
	operatorlistersv1 "github.com/openshift/client-go/operator/listers/operator/v1"
)

// CertStateProvider reads the current operand-side custom-certificate
// state (the two guest carries and the two platform secrets); the Console
// informer wrapper evaluates it on every read so the custom-hostname
// retraction tracks a landing or renewed certificate. Listers are
// goroutine-safe, so one provider is shared by every reader.
type CertStateProvider func() CustomCertState

// NewConsoleInformerWrapper wraps the Console (operator CR) informer so every
// controller reading the CR through it observes the placement-mode
// sanitization: one place to clamp, no edits to per-controller logic. The
// underlying informer and its events are passed through unchanged; only
// lister reads are sanitized. Beyond ClampConsole, the wrapper applies the
// custom-hostname certificate clamps (ClampCustomCertHostnames): a custom
// hostname whose covering guest certificate is not available stays
// retracted to the platform hostname, so no controller ever observes the
// custom hostname without its certificate. Clamp reasons are not recorded
// here — the main sync loop computes them fresh from the raw CR each sync
// (see consoleOperator.Sync), so a guest admin cleaning the CR clears the
// ConfigClamped condition instead of it sticking forever.
func NewConsoleInformerWrapper(
	inner operatorinformersv1.ConsoleInformer,
	opts *Options,
	certState CertStateProvider,
) operatorinformersv1.ConsoleInformer {
	if !Enabled(opts) {
		return inner
	}
	if certState == nil {
		certState = func() CustomCertState { return CustomCertState{} }
	}
	return &consoleInformerWrapper{
		ConsoleInformer: inner,
		opts:            opts,
		certState:       certState,
	}
}

type consoleInformerWrapper struct {
	operatorinformersv1.ConsoleInformer
	opts      *Options
	certState CertStateProvider
}

func (w *consoleInformerWrapper) Lister() operatorlistersv1.ConsoleLister {
	return &consoleListerWrapper{
		ConsoleLister: w.ConsoleInformer.Lister(),
		opts:          w.opts,
		certState:     w.certState,
	}
}

type consoleListerWrapper struct {
	operatorlistersv1.ConsoleLister
	opts      *Options
	certState CertStateProvider
}

func (l *consoleListerWrapper) sanitize(cr *operatorv1.Console) *operatorv1.Console {
	out, _ := ClampConsole(cr, l.opts)
	out, _ = ClampCustomCertHostnames(out, l.certState(), l.opts)
	return out
}

func (l *consoleListerWrapper) Get(name string) (*operatorv1.Console, error) {
	cr, err := l.ConsoleLister.Get(name)
	if err != nil {
		return nil, err
	}
	return l.sanitize(cr), nil
}

func (l *consoleListerWrapper) List(selector labels.Selector) ([]*operatorv1.Console, error) {
	items, err := l.ConsoleLister.List(selector)
	if err != nil {
		return nil, err
	}
	out := make([]*operatorv1.Console, 0, len(items))
	for _, item := range items {
		out = append(out, l.sanitize(item))
	}
	return out, nil
}
