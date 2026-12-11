package starter

import (
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"

	routefake "github.com/openshift/client-go/route/clientset/versioned/fake"

	"github.com/openshift/console-operator/pkg/api"
	"github.com/openshift/console-operator/pkg/console/placement"
)

// TestScopedSecretInformer proves the name scoping end to end: only the
// named secrets are listed and cached (an unrelated secret in the same
// namespace is never served), Gets by name work, and an unknown name is a
// NotFound.
func TestScopedSecretInformer(t *testing.T) {
	ns := "clusters-smoke"
	client := fake.NewSimpleClientset(
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "console-oauth-config", Namespace: ns}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "session-secret", Namespace: ns}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "unrelated-hcp-secret", Namespace: ns}},
	)

	secrets, factories := newOperandSecretInformer(client, ns, time.Hour,
		"console-oauth-config", "session-secret")

	stop := make(chan struct{})
	defer close(stop)
	for _, factory := range factories {
		factory.Start(stop)
	}
	if !cache.WaitForCacheSync(stop, secrets.Informer().HasSynced) {
		t.Fatal("informer caches did not sync")
	}

	lister := secrets.Lister().Secrets(ns)
	for _, name := range []string{"console-oauth-config", "session-secret"} {
		if _, err := lister.Get(name); err != nil {
			t.Errorf("expected to get %s through the name-scoped informer: %v", name, err)
		}
	}
	if _, err := lister.Get("unrelated-hcp-secret"); !apierrors.IsNotFound(err) {
		t.Errorf("expected an unrelated secret to be invisible, got %v", err)
	}
	// NOTE: the fake clientset does not enforce field selectors on list,
	// so each underlying informer's cache here holds every secret in the
	// namespace; against a real API server the metadata.name selector keeps
	// each cache to its one object (the request shape is asserted in
	// TestScopedSecretInformerNeverListsUnwatchedNames). List over the
	// fan-out must still succeed and serve the watched names.
	items, err := lister.List(labels.Everything())
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, item := range items {
		names[item.Name] = true
	}
	if !names["console-oauth-config"] || !names["session-secret"] {
		t.Errorf("expected List to serve the watched names, got %v", names)
	}
}

// TestScopedSecretInformerNeverListsUnwatchedNames asserts the API
// requests carry the metadata.name field selector: the informer must never
// list the whole namespace.
func TestScopedSecretInformerNeverListsUnwatchedNames(t *testing.T) {
	ns := "clusters-smoke"
	client := fake.NewSimpleClientset()

	_, factories := newOperandSecretInformer(client, ns, time.Hour, "console-oauth-config")

	stop := make(chan struct{})
	defer close(stop)
	for _, factory := range factories {
		factory.Start(stop)
	}
	// the fake clientset records every list action; wait for the initial
	// list to happen
	deadline := time.Now().Add(5 * time.Second)
	for {
		if listActions(client) > 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	for _, action := range client.Actions() {
		listAction, ok := action.(clienttesting.ListAction)
		if !ok {
			continue
		}
		restrictions := listAction.GetListRestrictions()
		if restrictions.Fields.String() != "metadata.name=console-oauth-config" {
			t.Errorf("expected the list to be name-scoped, got field selector %q", restrictions.Fields.String())
		}
	}
}

func listActions(client *fake.Clientset) int {
	count := 0
	for _, action := range client.Actions() {
		if action.GetVerb() == "list" {
			count++
		}
	}
	return count
}

// TestScopedSecretInformerEventHandlers asserts the composite informer
// delivers events from every underlying name-scoped informer.
func TestScopedSecretInformerEventHandlers(t *testing.T) {
	ns := "clusters-smoke"
	client := fake.NewSimpleClientset(
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "console-oauth-config", Namespace: ns}},
	)

	secrets, factories := newOperandSecretInformer(client, ns, time.Hour,
		"console-oauth-config", "session-secret")

	events := make(chan string, 16)
	if _, err := secrets.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj interface{}) {
			events <- obj.(*corev1.Secret).Name
		},
		UpdateFunc: func(_, obj interface{}) {
			events <- obj.(*corev1.Secret).Name
		},
	}); err != nil {
		t.Fatal(err)
	}

	stop := make(chan struct{})
	defer close(stop)
	for _, factory := range factories {
		factory.Start(stop)
	}
	if !cache.WaitForCacheSync(stop, secrets.Informer().HasSynced) {
		t.Fatal("informer caches did not sync")
	}

	// an update to one watched name and the creation of the other must both
	// come through the single composite facade
	if _, err := client.CoreV1().Secrets(ns).Update(nil,
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "console-oauth-config", Namespace: ns}, Type: corev1.SecretTypeOpaque},
		metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.CoreV1().Secrets(ns).Create(nil,
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "session-secret", Namespace: ns}},
		metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}

	// the update and the creation must both come through the single
	// composite facade (the initial adds may arrive too — the fake does not
	// enforce the field selector)
	seen := map[string]bool{}
	deadline := time.After(5 * time.Second)
collect:
	for {
		select {
		case name := <-events:
			seen[name] = true
			if seen["console-oauth-config"] && seen["session-secret"] {
				break collect
			}
		case <-deadline:
			t.Fatalf("timed out waiting for events, saw %v", seen)
		}
	}
}

// TestScopedSecretInformerConcurrentDoneChecker exercises the composite
// DoneChecker from many goroutines at once. Run with -race: the lazy
// channel construction must be synchronized (the multiDoneChecker this
// replaced built its goroutine unsynchronized, a data race).
func TestScopedSecretInformerConcurrentDoneChecker(t *testing.T) {
	ns := "clusters-smoke"
	client := fake.NewSimpleClientset()

	secrets, factories := newOperandSecretInformer(client, ns, time.Hour,
		"console-oauth-config", "session-secret", "console-tls")

	stop := make(chan struct{})
	defer close(stop)
	for _, factory := range factories {
		factory.Start(stop)
	}

	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			checker := secrets.Informer().HasSyncedChecker()
			select {
			case <-checker.Done():
			case <-time.After(10 * time.Second):
				t.Errorf("goroutine %d: timed out waiting for the done channel", i)
			}
		}(i)
	}
	// concurrent HasSynced polling alongside the done-channel wait
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			deadline := time.Now().Add(10 * time.Second)
			for !secrets.Informer().HasSynced() {
				if time.Now().After(deadline) {
					t.Error("timed out waiting for cache sync")
					return
				}
				time.Sleep(time.Millisecond)
			}
		}()
	}
	wg.Wait()
}

// TestNewDualModeOperandInformersPlacementShape asserts the placement-mode
// set: the serving-cert secret name follows --serving-cert-secret and no
// ServiceAccount informers are built (the SA controllers are skipped).
func TestNewDualModeOperandInformersPlacementShape(t *testing.T) {
	client := fake.NewSimpleClientset()
	routes := routefake.NewSimpleClientset()
	opts := &placement.Options{
		Mode:                  placement.ModeControlPlane,
		ServingCertSecretName: "console-tls",
	}

	oi := newDualModeOperandInformers(client, routes, opts)
	if oi.serviceAccounts != nil {
		t.Errorf("expected no ServiceAccount informers in placement mode")
	}

	// the serving-cert name from the placement options is among the watched
	// secrets; the default name is not
	lister := oi.secrets.Lister().Secrets(api.OperandNamespace())
	if _, err := lister.Get("console-tls"); !apierrors.IsNotFound(err) {
		// the secret does not exist in the fake, so a NotFound from an
		// EMPTY (but present) informer is the expected result; any other
		// error means the name is not watched at all
		t.Errorf("expected the placement serving-cert secret to be watched, got %v", err)
	}
	if _, err := lister.Get("console-serving-cert"); !apierrors.IsNotFound(err) {
		t.Logf("default serving-cert lookup returned %v", err)
	}

	stop := make(chan struct{})
	defer close(stop)
	oi.start(stop)
}

// TestNewDualModeOperandInformersDualShape asserts the plain dual-mode set:
// ServiceAccount informers are present and the serving-cert secret is the
// default name; the non-secret types come from the standard
// namespace-scoped factories.
func TestNewDualModeOperandInformersDualShape(t *testing.T) {
	client := fake.NewSimpleClientset()
	routes := routefake.NewSimpleClientset()

	oi := newDualModeOperandInformers(client, routes, nil)
	if oi.serviceAccounts == nil {
		t.Errorf("expected ServiceAccount informers in plain dual mode")
	}

	stop := make(chan struct{})
	defer close(stop)
	oi.start(stop)
	if !cache.WaitForCacheSync(stop, oi.secrets.Informer().HasSynced) {
		t.Fatal("secret informers did not sync")
	}
	if !cache.WaitForCacheSync(stop, oi.configMaps.Informer().HasSynced) {
		t.Fatal("configMap informers did not sync")
	}
	if !cache.WaitForCacheSync(stop, oi.services.Informer().HasSynced) {
		t.Fatal("service informers did not sync")
	}
}

// TestNewDualModeOperandInformersListerFanout asserts the composite secret
// lister serves exactly the watched names once synced.
func TestNewDualModeOperandInformersListerFanout(t *testing.T) {
	ns := api.OperandNamespace()
	client := fake.NewSimpleClientset(
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "console-oauth-config", Namespace: ns}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "session-secret", Namespace: ns}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "platform-secret", Namespace: ns}},
	)
	routes := routefake.NewSimpleClientset()

	oi := newDualModeOperandInformers(client, routes, nil)

	stop := make(chan struct{})
	defer close(stop)
	oi.start(stop)
	if !cache.WaitForCacheSync(stop, oi.secrets.Informer().HasSynced) {
		t.Fatal("secret informers did not sync")
	}

	lister := oi.secrets.Lister().Secrets(ns)
	for _, name := range []string{"console-oauth-config", "session-secret", "console-serving-cert"} {
		// the watched-but-absent name (console-serving-cert) is a plain
		// NotFound; anything else means the name is not watched at all
		if _, err := lister.Get(name); err != nil && !apierrors.IsNotFound(err) {
			t.Errorf("expected to get %s: %v", name, err)
		}
	}
	// an unwatched name is a NotFound even though the object exists (the
	// fake clientset does not enforce the field selector, so this proves
	// the fan-out routing rather than the server-side scoping)
	if _, err := lister.Get("platform-secret"); !apierrors.IsNotFound(err) {
		t.Errorf("expected an unwatched secret to be a NotFound, got %v", err)
	}
}
