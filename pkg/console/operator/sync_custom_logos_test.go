package operator

import (
	"context"
	"testing"
	"time"

	configv1 "github.com/openshift/api/config/v1"
	operatorv1 "github.com/openshift/api/operator/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"
	corev1listers "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"

	"github.com/openshift/console-operator/pkg/api"
	"github.com/openshift/console-operator/pkg/console/placement"
)

// newLogoTestOperator builds a consoleOperator whose config-namespace
// (openshift-config) ConfigMap lister serves the given guest ConfigMaps,
// with an operand ConfigMap informer (watch-fed, so client writes are
// observed) and fake client serving the given operand ConfigMaps, in the
// given placement shape (placement mode or nil for cluster mode).
func newLogoTestOperator(t *testing.T, guestConfigMaps, operandConfigMaps []*corev1.ConfigMap, placementOpts *placement.Options) (*consoleOperator, *fake.Clientset) {
	t.Helper()
	guestIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	for _, cm := range guestConfigMaps {
		if err := guestIndexer.Add(cm); err != nil {
			t.Fatal(err)
		}
	}
	kubeClient := fake.NewSimpleClientset()
	for _, cm := range operandConfigMaps {
		if _, err := kubeClient.CoreV1().ConfigMaps(cm.Namespace).Create(context.Background(), cm, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	operandInformer := informers.NewSharedInformerFactoryWithOptions(kubeClient, 0, informers.WithNamespace(api.OperandNamespace())).Core().V1().ConfigMaps()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go operandInformer.Informer().Run(ctx.Done())
	if !cache.WaitForCacheSync(ctx.Done(), operandInformer.Informer().HasSynced) {
		t.Fatal("operand configmap informer failed to sync")
	}
	co := &consoleOperator{
		configNSConfigMapLister: corev1listers.NewConfigMapLister(guestIndexer),
		targetNSConfigMapLister: operandInformer.Lister(),
		configMapClient:         kubeClient.CoreV1(),
		placement:               placementOpts,
	}
	return co, kubeClient
}

func logoCR(logos []operatorv1.Logo) *operatorv1.Console {
	cr := &operatorv1.Console{
		ObjectMeta: metav1.ObjectMeta{Name: api.ConfigResourceName},
		Spec: operatorv1.ConsoleSpec{
			OperatorSpec:  operatorv1.OperatorSpec{ManagementState: operatorv1.Managed},
			Customization: operatorv1.ConsoleCustomization{Logos: logos},
		},
	}
	return cr
}

func logoTheme(mode operatorv1.ThemeMode, configMapName string) operatorv1.Theme {
	return operatorv1.Theme{
		Mode: mode,
		Source: operatorv1.FileReferenceSource{
			From:      "ConfigMap",
			ConfigMap: &operatorv1.ConfigMapFileReference{Name: configMapName, Key: "logo.svg"},
		},
	}
}

// operandConfigMap reads a ConfigMap from the fake clientset, nil when
// absent.
func operandConfigMap(t *testing.T, kubeClient *fake.Clientset, name string) *corev1.ConfigMap {
	t.Helper()
	cm, err := kubeClient.CoreV1().ConfigMaps(api.OperandNamespace()).Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		return nil
	}
	return cm
}

// TestSyncCustomLogosPlacementCopyNames asserts the placement-mode copy
// destinations: every guest logo ConfigMap lands under its fixed slot
// name (never the guest-chosen name), the copies mirror the guest
// content, and a cleared reference removes them.
func TestSyncCustomLogosPlacementCopyNames(t *testing.T) {
	mastheadCM := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "guest-masthead", Namespace: api.OpenShiftConfigNamespace},
		Data:       map[string]string{"logo.svg": "MASTHEAD"},
	}
	faviconCM := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "guest-favicon", Namespace: api.OpenShiftConfigNamespace},
		Data:       map[string]string{"logo.svg": "FAVICON"},
	}
	co, kubeClient := newLogoTestOperator(t, []*corev1.ConfigMap{mastheadCM, faviconCM}, nil, placementOptions())

	cr := logoCR([]operatorv1.Logo{
		{Type: operatorv1.LogoTypeMasthead, Themes: []operatorv1.Theme{logoTheme(operatorv1.ThemeModeDark, "guest-masthead")}},
		{Type: operatorv1.LogoTypeFavicon, Themes: []operatorv1.Theme{logoTheme(operatorv1.ThemeModeLight, "guest-favicon")}},
	})

	if err, reason := co.SyncCustomLogos(context.Background(), cr); err != nil || reason != "" {
		t.Fatalf("SyncCustomLogos failed: %v (%s)", err, reason)
	}

	// each logo lands under its fixed per-type name; the guest-chosen
	// names are never operand object names
	for source, destination := range map[string]string{
		"guest-masthead": "console-custom-logo-masthead",
		"guest-favicon":  "console-custom-logo-favicon",
	} {
		copy := operandConfigMap(t, kubeClient, destination)
		if copy == nil {
			t.Fatalf("expected the %s copy under the fixed name %q", source, destination)
		}
		if copy.Data["logo.svg"] == "" || operandConfigMap(t, kubeClient, source) != nil {
			t.Errorf("the %s copy must carry the guest content under the fixed name only", source)
		}
	}

	// the watch-fed lister must observe the created copies before the
	// removal path can see them
	waitForLogoCopy(t, co, "console-custom-logo-masthead", true)
	waitForLogoCopy(t, co, "console-custom-logo-favicon", true)

	// clearing the references removes the fixed-name copies
	if err, reason := co.SyncCustomLogos(context.Background(), logoCR(nil)); err != nil || reason != "" {
		t.Fatalf("SyncCustomLogos failed: %v (%s)", err, reason)
	}
	for _, destination := range []string{"console-custom-logo-masthead", "console-custom-logo-favicon"} {
		if operandConfigMap(t, kubeClient, destination) != nil {
			t.Errorf("expected the copy %q removed on reference clear", destination)
		}
	}
}

// TestSyncCustomLogosPlacementSplitThemeSources asserts the split case:
// when the two theme modes of a logo type reference different ConfigMaps,
// each mode's source gets its own suffixed copy.
func TestSyncCustomLogosPlacementSplitThemeSources(t *testing.T) {
	darkCM := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "guest-dark", Namespace: api.OpenShiftConfigNamespace},
		Data:       map[string]string{"logo.svg": "DARK"},
	}
	lightCM := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "guest-light", Namespace: api.OpenShiftConfigNamespace},
		Data:       map[string]string{"logo.svg": "LIGHT"},
	}
	co, kubeClient := newLogoTestOperator(t, []*corev1.ConfigMap{darkCM, lightCM}, nil, placementOptions())

	cr := logoCR([]operatorv1.Logo{
		{
			Type:   operatorv1.LogoTypeMasthead,
			Themes: []operatorv1.Theme{logoTheme(operatorv1.ThemeModeDark, "guest-dark"), logoTheme(operatorv1.ThemeModeLight, "guest-light")},
		},
	})

	if err, reason := co.SyncCustomLogos(context.Background(), cr); err != nil || reason != "" {
		t.Fatalf("SyncCustomLogos failed: %v (%s)", err, reason)
	}
	if copy := operandConfigMap(t, kubeClient, "console-custom-logo-masthead-dark"); copy == nil || copy.Data["logo.svg"] != "DARK" {
		t.Errorf("expected the dark source copied under console-custom-logo-masthead-dark, got %+v", copy)
	}
	if copy := operandConfigMap(t, kubeClient, "console-custom-logo-masthead-light"); copy == nil || copy.Data["logo.svg"] != "LIGHT" {
		t.Errorf("expected the light source copied under console-custom-logo-masthead-light, got %+v", copy)
	}
	if operandConfigMap(t, kubeClient, "console-custom-logo-masthead") != nil {
		t.Error("the unsuffixed masthead name must not be used when the themes split their sources")
	}
}

// TestSyncCustomLogosPlacementLegacyCustomLogoFile asserts the deprecated
// customLogoFile API in placement mode: the masthead slot, copied under
// the fixed console-custom-logo-masthead.
func TestSyncCustomLogosPlacementLegacyCustomLogoFile(t *testing.T) {
	guestCM := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "guest-logo", Namespace: api.OpenShiftConfigNamespace},
		Data:       map[string]string{"logo.svg": "GUEST"},
	}
	co, kubeClient := newLogoTestOperator(t, []*corev1.ConfigMap{guestCM}, nil, placementOptions())

	cr := &operatorv1.Console{
		ObjectMeta: metav1.ObjectMeta{Name: api.ConfigResourceName},
		Spec: operatorv1.ConsoleSpec{
			OperatorSpec:  operatorv1.OperatorSpec{ManagementState: operatorv1.Managed},
			Customization: operatorv1.ConsoleCustomization{CustomLogoFile: configv1.ConfigMapFileReference{Name: "guest-logo", Key: "logo.svg"}},
		},
	}

	if err, reason := co.SyncCustomLogos(context.Background(), cr); err != nil || reason != "" {
		t.Fatalf("SyncCustomLogos failed: %v (%s)", err, reason)
	}
	copy := operandConfigMap(t, kubeClient, "console-custom-logo-masthead")
	if copy == nil || copy.Data["logo.svg"] != "GUEST" {
		t.Fatalf("expected the legacy logo copied under console-custom-logo-masthead, got %+v", copy)
	}
	if operandConfigMap(t, kubeClient, "guest-logo") != nil {
		t.Error("the guest-chosen name must not become an operand object name")
	}
}

// TestSyncCustomLogosClusterModeKeepsSourceNames asserts cluster mode is
// untouched: the copies keep the guest-chosen source names, byte-identical
// to the upstream behavior.
func TestSyncCustomLogosClusterModeKeepsSourceNames(t *testing.T) {
	guestCM := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "guest-logo", Namespace: api.OpenShiftConfigNamespace},
		Data:       map[string]string{"logo.svg": "GUEST"},
	}
	co, kubeClient := newLogoTestOperator(t, []*corev1.ConfigMap{guestCM}, nil, nil)

	cr := logoCR([]operatorv1.Logo{
		{Type: operatorv1.LogoTypeMasthead, Themes: []operatorv1.Theme{logoTheme(operatorv1.ThemeModeDark, "guest-logo")}},
	})

	if err, reason := co.SyncCustomLogos(context.Background(), cr); err != nil || reason != "" {
		t.Fatalf("SyncCustomLogos failed: %v (%s)", err, reason)
	}
	copy := operandConfigMap(t, kubeClient, "guest-logo")
	if copy == nil || copy.Data["logo.svg"] != "GUEST" {
		t.Fatalf("expected the copy under the guest source name, got %+v", copy)
	}

	waitForLogoCopy(t, co, "guest-logo", true)

	if err, reason := co.SyncCustomLogos(context.Background(), logoCR(nil)); err != nil || reason != "" {
		t.Fatalf("SyncCustomLogos failed: %v (%s)", err, reason)
	}
	if operandConfigMap(t, kubeClient, "guest-logo") != nil {
		t.Error("expected the copy removed on reference clear")
	}
}

// waitForLogoCopy waits until the operand ConfigMap lister observes the
// named copy's presence (the informer is watch-fed and delivery is
// asynchronous).
func waitForLogoCopy(t *testing.T, co *consoleOperator, name string, present bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		_, err := co.targetNSConfigMapLister.ConfigMaps(api.OperandNamespace()).Get(name)
		if present == (err == nil) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("the operand configmap lister did not observe %q (present=%v)", name, present)
}
