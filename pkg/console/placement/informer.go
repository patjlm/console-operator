package placement

import (
	"k8s.io/apimachinery/pkg/labels"

	operatorv1 "github.com/openshift/api/operator/v1"

	operatorinformersv1 "github.com/openshift/client-go/operator/informers/externalversions/operator/v1"
	operatorlistersv1 "github.com/openshift/client-go/operator/listers/operator/v1"
)

// NewConsoleInformerWrapper wraps the Console (operator CR) informer so every
// controller reading the CR through it observes the placement-mode
// sanitization: one place to clamp, no edits to per-controller logic. The
// underlying informer and its events are passed through unchanged; only
// lister reads are sanitized. Clamp reasons are not recorded here — the
// main sync loop computes them fresh from the raw CR each sync (see
// consoleOperator.Sync), so a guest admin cleaning the CR clears the
// ConfigClamped condition instead of it sticking forever.
func NewConsoleInformerWrapper(
	inner operatorinformersv1.ConsoleInformer,
	opts *Options,
) operatorinformersv1.ConsoleInformer {
	if !Enabled(opts) {
		return inner
	}
	return &consoleInformerWrapper{
		ConsoleInformer: inner,
		opts:            opts,
	}
}

type consoleInformerWrapper struct {
	operatorinformersv1.ConsoleInformer
	opts *Options
}

func (w *consoleInformerWrapper) Lister() operatorlistersv1.ConsoleLister {
	return &consoleListerWrapper{
		ConsoleLister: w.ConsoleInformer.Lister(),
		opts:          w.opts,
	}
}

type consoleListerWrapper struct {
	operatorlistersv1.ConsoleLister
	opts *Options
}

func (l *consoleListerWrapper) Get(name string) (*operatorv1.Console, error) {
	cr, err := l.ConsoleLister.Get(name)
	if err != nil {
		return nil, err
	}
	out, _ := ClampConsole(cr, l.opts)
	return out, nil
}

func (l *consoleListerWrapper) List(selector labels.Selector) ([]*operatorv1.Console, error) {
	items, err := l.ConsoleLister.List(selector)
	if err != nil {
		return nil, err
	}
	out := make([]*operatorv1.Console, 0, len(items))
	for _, item := range items {
		clamped, _ := ClampConsole(item, l.opts)
		out = append(out, clamped)
	}
	return out, nil
}
