//go:build unit

package controllers

import (
	"context"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/kuadrant/policy-machinery/controller"
	"github.com/kuadrant/policy-machinery/machinery"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	kuadrantv1beta1 "github.com/kuadrant/kuadrant-operator/api/v1beta1"
)

const testOperatorNamespace = "openshift-operators"

func newTestKuadrant(namespace string, created int64) *kuadrantv1beta1.Kuadrant {
	return &kuadrantv1beta1.Kuadrant{
		TypeMeta: metav1.TypeMeta{Kind: "Kuadrant", APIVersion: kuadrantv1beta1.GroupVersion.String()},
		ObjectMeta: metav1.ObjectMeta{
			Name:              "kuadrant",
			Namespace:         namespace,
			CreationTimestamp: metav1.Time{Time: time.Unix(created, 0)},
		},
	}
}

func newTestTrustedNamespaceConfigMap(namespace string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		TypeMeta:   metav1.TypeMeta{Kind: "ConfigMap", APIVersion: "v1"},
		ObjectMeta: metav1.ObjectMeta{Name: TrustedKuadrantNamespaceConfigMapName, Namespace: testOperatorNamespace},
		Data:       map[string]string{TrustedKuadrantNamespaceConfigMapKey: namespace},
	}
}

func newTestDynamicClient(t *testing.T, objs ...runtime.Object) *dynamicfake.FakeDynamicClient {
	t.Helper()
	s := runtime.NewScheme()
	if err := kuadrantv1beta1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(s, map[schema.GroupVersionResource]string{
		kuadrantv1beta1.KuadrantsResource: "KuadrantList",
		controller.ConfigMapsResource:     "ConfigMapList",
	}, objs...)
}

func newTestKuadrantTopology(t *testing.T, kuadrants ...*kuadrantv1beta1.Kuadrant) *machinery.Topology {
	t.Helper()
	topology, err := machinery.NewTopology(machinery.WithObjects(kuadrants...))
	if err != nil {
		t.Fatalf("failed to create topology: %v", err)
	}
	return topology
}

func recordedTrustedNamespace(t *testing.T, client *dynamicfake.FakeDynamicClient) (string, bool) {
	t.Helper()
	ns, found, err := readTrustedKuadrantNamespace(context.Background(), client, testOperatorNamespace)
	if err != nil {
		t.Fatalf("failed to read the trusted namespace ConfigMap: %v", err)
	}
	return ns, found
}

func resetTrustedKuadrantNamespace() {
	trustedKuadrantNamespace.Store(nil)
	trustedKuadrantNamespacePersisted.Store(false)
}

func resetPin(t *testing.T) {
	t.Helper()
	resetTrustedKuadrantNamespace()
	t.Cleanup(resetTrustedKuadrantNamespace)
}

func TestGetKuadrantFromTopologyHonoursTrustedNamespace(t *testing.T) {
	platform := newTestKuadrant("kuadrant-system", 20)
	tenant := newTestKuadrant("tenant", 10) // older: would win without a pin

	t.Run("without a pin the oldest Kuadrant CR is selected", func(t *testing.T) {
		resetPin(t)
		if got := GetKuadrantFromTopology(newTestKuadrantTopology(t, platform, tenant), nil); got != tenant {
			t.Errorf("got %v, want the oldest Kuadrant CR", got)
		}
	})

	t.Run("with a pin Kuadrant CRs in other namespaces are ignored", func(t *testing.T) {
		resetPin(t)
		setTrustedKuadrantNamespace("kuadrant-system", true)
		topology := newTestKuadrantTopology(t, platform, tenant)
		if got := GetKuadrantFromTopology(topology, nil); got != platform {
			t.Errorf("got %v, want the Kuadrant CR in the trusted namespace", got)
		}
		if got := GetKuadrantFromTopologyDuringDeletion(topology); got != platform {
			t.Errorf("during deletion: got %v, want the Kuadrant CR in the trusted namespace", got)
		}
	})

	t.Run("with a pin and no Kuadrant CR in the trusted namespace nothing is selected", func(t *testing.T) {
		resetPin(t)
		setTrustedKuadrantNamespace("kuadrant-system", true)
		topology := newTestKuadrantTopology(t, tenant)
		if got := GetKuadrantFromTopology(topology, nil); got != nil {
			t.Errorf("got %v, want nil", got)
		}
		if got := GetKuadrantFromTopologyDuringDeletion(topology); got != nil {
			t.Errorf("during deletion: got %v, want nil", got)
		}
	})
}

func TestResolveTrustedKuadrantNamespace(t *testing.T) {
	ctx := context.Background()

	t.Run("environment variable wins and nothing is recorded", func(t *testing.T) {
		resetPin(t)
		t.Setenv(EnvKuadrantNamespace, "configured")
		client := newTestDynamicClient(t, newTestKuadrant("other", 1), newTestTrustedNamespaceConfigMap("recorded"))

		if err := ResolveTrustedKuadrantNamespace(ctx, client, testOperatorNamespace, logr.Discard()); err != nil {
			t.Fatal(err)
		}
		if ns, pinned := TrustedKuadrantNamespace(); !pinned || ns != "configured" {
			t.Errorf("pinned %q (%v), want %q", ns, pinned, "configured")
		}
		if ns, _ := recordedTrustedNamespace(t, client); ns != "recorded" {
			t.Errorf("ConfigMap changed to %q", ns)
		}
	})

	t.Run("recorded namespace wins over an older Kuadrant CR elsewhere", func(t *testing.T) {
		resetPin(t)
		client := newTestDynamicClient(t, newTestKuadrant("tenant", 1), newTestKuadrant("kuadrant-system", 2), newTestTrustedNamespaceConfigMap("kuadrant-system"))

		if err := ResolveTrustedKuadrantNamespace(ctx, client, testOperatorNamespace, logr.Discard()); err != nil {
			t.Fatal(err)
		}
		if ns, pinned := TrustedKuadrantNamespace(); !pinned || ns != "kuadrant-system" {
			t.Errorf("pinned %q (%v), want %q", ns, pinned, "kuadrant-system")
		}
	})

	t.Run("upgrade: the namespace of the currently selected Kuadrant CR is recorded", func(t *testing.T) {
		resetPin(t)
		client := newTestDynamicClient(t, newTestKuadrant("tenant", 20), newTestKuadrant("kuadrant-system", 10))

		if err := ResolveTrustedKuadrantNamespace(ctx, client, testOperatorNamespace, logr.Discard()); err != nil {
			t.Fatal(err)
		}
		if ns, pinned := TrustedKuadrantNamespace(); !pinned || ns != "kuadrant-system" {
			t.Errorf("pinned %q (%v), want %q", ns, pinned, "kuadrant-system")
		}
		if ns, found := recordedTrustedNamespace(t, client); !found || ns != "kuadrant-system" {
			t.Errorf("recorded %q (%v), want %q", ns, found, "kuadrant-system")
		}
	})

	t.Run("Kuadrant CRs being deleted are not recorded", func(t *testing.T) {
		resetPin(t)
		deleting := newTestKuadrant("old", 1)
		deleting.DeletionTimestamp = &metav1.Time{Time: time.Unix(5, 0)}
		deleting.Finalizers = []string{"kuadrant.io/finalizer"}
		client := newTestDynamicClient(t, deleting, newTestKuadrant("kuadrant-system", 2))

		if err := ResolveTrustedKuadrantNamespace(ctx, client, testOperatorNamespace, logr.Discard()); err != nil {
			t.Fatal(err)
		}
		if ns, _ := TrustedKuadrantNamespace(); ns != "kuadrant-system" {
			t.Errorf("pinned %q, want %q", ns, "kuadrant-system")
		}
	})

	t.Run("fresh install: nothing is pinned until a Kuadrant CR exists", func(t *testing.T) {
		resetPin(t)
		client := newTestDynamicClient(t)

		if err := ResolveTrustedKuadrantNamespace(ctx, client, testOperatorNamespace, logr.Discard()); err != nil {
			t.Fatal(err)
		}
		if _, pinned := TrustedKuadrantNamespace(); pinned {
			t.Error("expected no pin")
		}
		if _, found := recordedTrustedNamespace(t, client); found {
			t.Error("expected no ConfigMap")
		}
	})

	t.Run("an empty recorded namespace is an error", func(t *testing.T) {
		resetPin(t)
		client := newTestDynamicClient(t, newTestTrustedNamespaceConfigMap(" "))

		if err := ResolveTrustedKuadrantNamespace(ctx, client, testOperatorNamespace, logr.Discard()); err == nil {
			t.Error("expected an error")
		}
	})
}

func TestTrustedKuadrantNamespacePinner(t *testing.T) {
	ctx := context.Background()

	t.Run("pins the first Kuadrant CR and keeps it when an older one appears elsewhere", func(t *testing.T) {
		resetPin(t)
		client := newTestDynamicClient(t)
		pinner := NewTrustedKuadrantNamespacePinner(client, testOperatorNamespace)
		platform := newTestKuadrant("kuadrant-system", 20)

		if err := pinner.Reconcile(ctx, nil, newTestKuadrantTopology(t, platform), nil, nil); err != nil {
			t.Fatal(err)
		}
		if ns, found := recordedTrustedNamespace(t, client); !found || ns != "kuadrant-system" {
			t.Errorf("recorded %q (%v), want %q", ns, found, "kuadrant-system")
		}

		// A tenant CR with an older creationTimestamp (e.g. a namespace restored from backup).
		topology := newTestKuadrantTopology(t, platform, newTestKuadrant("tenant", 10))
		if err := pinner.Reconcile(ctx, nil, topology, nil, nil); err != nil {
			t.Fatal(err)
		}
		if got := GetKuadrantFromTopology(topology, nil); got != platform {
			t.Errorf("got %v, want the Kuadrant CR in the trusted namespace", got)
		}
	})

	t.Run("does nothing without a Kuadrant CR", func(t *testing.T) {
		resetPin(t)
		client := newTestDynamicClient(t)

		if err := NewTrustedKuadrantNamespacePinner(client, testOperatorNamespace).Reconcile(ctx, nil, newTestKuadrantTopology(t), nil, nil); err != nil {
			t.Fatal(err)
		}
		if _, pinned := TrustedKuadrantNamespace(); pinned {
			t.Error("expected no pin")
		}
	})

	t.Run("adopts a namespace recorded concurrently by another replica", func(t *testing.T) {
		resetPin(t)
		client := newTestDynamicClient(t, newTestTrustedNamespaceConfigMap("kuadrant-system"))

		if err := NewTrustedKuadrantNamespacePinner(client, testOperatorNamespace).Reconcile(ctx, nil, newTestKuadrantTopology(t, newTestKuadrant("tenant", 1)), nil, nil); err != nil {
			t.Fatal(err)
		}
		if ns, _ := TrustedKuadrantNamespace(); ns != "kuadrant-system" {
			t.Errorf("pinned %q, want %q", ns, "kuadrant-system")
		}
	})
}
