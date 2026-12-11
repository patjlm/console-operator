package placement

import (
	"testing"

	operatorv1 "github.com/openshift/api/operator/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/tools/cache"

	operatorinformersv1 "github.com/openshift/client-go/operator/informers/externalversions/operator/v1"
	operatorlistersv1 "github.com/openshift/client-go/operator/listers/operator/v1"
)

// fakeConsoleInformer is a ConsoleInformer whose lister serves from a local
// indexer; the vendored openshift/client-go ships no operator fake clientset.
type fakeConsoleInformer struct {
	operatorinformersv1.ConsoleInformer
	lister operatorlistersv1.ConsoleLister
}

func (f *fakeConsoleInformer) Lister() operatorlistersv1.ConsoleLister {
	return f.lister
}

// TestConsoleInformerWrapper asserts the sanitizing lister wrapper: reads
// through the wrapped Lister observe the placement-mode clamps and the
// cache object stays unmutated.
func TestConsoleInformerWrapper(t *testing.T) {
	raw := &operatorv1.Console{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster"},
		Spec: operatorv1.ConsoleSpec{
			OperatorSpec: operatorv1.OperatorSpec{
				ManagementState: operatorv1.Removed,
			},
			Route:   operatorv1.ConsoleConfigRoute{Hostname: "custom.example.com"},
			Ingress: operatorv1.ConsoleIngress{ConsoleURL: "https://guest.example.com"},
		},
	}

	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	if err := indexer.Add(raw); err != nil {
		t.Fatal(err)
	}
	inner := &fakeConsoleInformer{lister: operatorlistersv1.NewConsoleLister(indexer)}

	// disabled placement passes the informer through untouched
	if got := NewConsoleInformerWrapper(inner, nil, nil); got != inner {
		t.Errorf("expected nil options to return the inner informer")
	}

	opts := controlPlaneOptions()
	wrapped := NewConsoleInformerWrapper(inner, opts, nil)

	got, err := wrapped.Lister().Get("cluster")
	if err != nil {
		t.Fatal(err)
	}
	if got.Spec.ManagementState != operatorv1.Managed {
		t.Errorf("expected the wrapper to report Managed, got %q", got.Spec.ManagementState)
	}
	// the custom-hostname retraction: with no carried certificate the
	// override is withheld (the platform hostname stays); with a covering
	// certificate it survives — the wrapper evaluates the certificate
	// state on every read
	if got.Spec.Ingress.ConsoleURL != "https://console.example.com" {
		t.Errorf("expected the uncovered override withheld by the cert clamp, got %q", got.Spec.Ingress.ConsoleURL)
	}
	covered := NewConsoleInformerWrapper(inner, opts, func() CustomCertState {
		return CustomCertState{Console: tlsSecretWithSANs(t, CustomCertSecretName, "guest.example.com")}
	})
	got, err = covered.Lister().Get("cluster")
	if err != nil {
		t.Fatal(err)
	}
	if got.Spec.Ingress.ConsoleURL != "https://guest.example.com" {
		t.Errorf("expected the covered override to survive the cert clamp, got %q", got.Spec.Ingress.ConsoleURL)
	}
	if got.Spec.Route.Hostname != "" {
		t.Errorf("expected the legacy route to be cleared")
	}
	if raw.Spec.ManagementState != operatorv1.Removed {
		t.Errorf("expected the cache object to stay unmutated")
	}

	items, err := wrapped.Lister().List(labels.Everything())
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].Spec.ManagementState != operatorv1.Managed {
		t.Errorf("expected List to sanitize too, got %v", items)
	}
}
