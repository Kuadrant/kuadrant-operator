//go:build unit

package controllers

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"github.com/kuadrant/policy-machinery/controller"
	"github.com/kuadrant/policy-machinery/machinery"
	"github.com/samber/lo"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/event"

	kuadrantv1beta1 "github.com/kuadrant/kuadrant-operator/api/v1beta1"
	"github.com/kuadrant/kuadrant-operator/internal/kuadrant"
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
		Data:       map[string]string{trustedKuadrantNamespaceConfigMapKey: namespace},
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
	pinnedKuadrantNamespace.Store(nil)
	pinnedKuadrantNamespacePersisted.Store(false)
	pinnedKuadrantNamespaceFromEnv.Store(false)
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
		if ns, pinned := trustedKuadrantNamespace(); !pinned || ns != "configured" {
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
		if ns, pinned := trustedKuadrantNamespace(); !pinned || ns != "kuadrant-system" {
			t.Errorf("pinned %q (%v), want %q", ns, pinned, "kuadrant-system")
		}
	})

	t.Run("upgrade: the namespace of the currently selected Kuadrant CR is recorded", func(t *testing.T) {
		resetPin(t)
		client := newTestDynamicClient(t, newTestKuadrant("tenant", 20), newTestKuadrant("kuadrant-system", 10))

		if err := ResolveTrustedKuadrantNamespace(ctx, client, testOperatorNamespace, logr.Discard()); err != nil {
			t.Fatal(err)
		}
		if ns, pinned := trustedKuadrantNamespace(); !pinned || ns != "kuadrant-system" {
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
		if ns, _ := trustedKuadrantNamespace(); ns != "kuadrant-system" {
			t.Errorf("pinned %q, want %q", ns, "kuadrant-system")
		}
	})

	t.Run("fresh install: nothing is pinned until a Kuadrant CR exists", func(t *testing.T) {
		resetPin(t)
		client := newTestDynamicClient(t)

		if err := ResolveTrustedKuadrantNamespace(ctx, client, testOperatorNamespace, logr.Discard()); err != nil {
			t.Fatal(err)
		}
		if _, pinned := trustedKuadrantNamespace(); pinned {
			t.Error("expected no pin")
		}
		if _, found := recordedTrustedNamespace(t, client); found {
			t.Error("expected no ConfigMap")
		}
	})

	// The ConfigMap may be written without a namespace, for example by hand.
	// That must not stop the operator from starting: it is treated as if
	// nothing were recorded, and a namespace is recorded in it again.
	emptyConfigMaps := map[string]func() *corev1.ConfigMap{
		"empty entry": func() *corev1.ConfigMap { return newTestTrustedNamespaceConfigMap("") },
		"blank entry": func() *corev1.ConfigMap { return newTestTrustedNamespaceConfigMap("  ") },
		"no entry":    func() *corev1.ConfigMap { cm := newTestTrustedNamespaceConfigMap(""); cm.Data = nil; return cm },
		"other entry only": func() *corev1.ConfigMap {
			cm := newTestTrustedNamespaceConfigMap("")
			cm.Data = map[string]string{"other": "x"}
			return cm
		},
	}
	for name, newConfigMap := range emptyConfigMaps {
		t.Run("ConfigMap with "+name+": the namespace of the existing Kuadrant CR is recorded", func(t *testing.T) {
			resetPin(t)
			client := newTestDynamicClient(t, newConfigMap(), newTestKuadrant("tenant", 20), newTestKuadrant("kuadrant-system", 10))

			if err := ResolveTrustedKuadrantNamespace(ctx, client, testOperatorNamespace, logr.Discard()); err != nil {
				t.Fatalf("operator would not start: %v", err)
			}
			if ns, pinned := trustedKuadrantNamespace(); !pinned || ns != "kuadrant-system" {
				t.Errorf("pinned %q (%v), want %q", ns, pinned, "kuadrant-system")
			}
			if ns, found := recordedTrustedNamespace(t, client); !found || ns != "kuadrant-system" {
				t.Errorf("recorded %q (%v), want %q", ns, found, "kuadrant-system")
			}
		})

		t.Run("ConfigMap with "+name+" and no Kuadrant CR: nothing is pinned", func(t *testing.T) {
			resetPin(t)
			client := newTestDynamicClient(t, newConfigMap())

			if err := ResolveTrustedKuadrantNamespace(ctx, client, testOperatorNamespace, logr.Discard()); err != nil {
				t.Fatalf("operator would not start: %v", err)
			}
			if _, pinned := trustedKuadrantNamespace(); pinned {
				t.Error("expected no pin")
			}
		})
	}
}

// Unusual configured or recorded values must neither stop the operator from
// starting nor fall back to trusting the oldest Kuadrant CR, which may be a
// tenant's.
func TestResolveTrustedKuadrantNamespaceUnusualValues(t *testing.T) {
	ctx := context.Background()

	t.Run("surrounding whitespace in the environment variable is trimmed", func(t *testing.T) {
		resetPin(t)
		t.Setenv(EnvKuadrantNamespace, " kuadrant-system\n")
		client := newTestDynamicClient(t)

		if err := ResolveTrustedKuadrantNamespace(ctx, client, testOperatorNamespace, logr.Discard()); err != nil {
			t.Fatal(err)
		}
		if ns, pinned := trustedKuadrantNamespace(); !pinned || ns != "kuadrant-system" {
			t.Errorf("pinned %q (%v), want %q", ns, pinned, "kuadrant-system")
		}
	})

	t.Run("a blank environment variable is treated as unset", func(t *testing.T) {
		resetPin(t)
		t.Setenv(EnvKuadrantNamespace, "   ")
		client := newTestDynamicClient(t, newTestTrustedNamespaceConfigMap("kuadrant-system"))

		if err := ResolveTrustedKuadrantNamespace(ctx, client, testOperatorNamespace, logr.Discard()); err != nil {
			t.Fatal(err)
		}
		if ns, pinned := trustedKuadrantNamespace(); !pinned || ns != "kuadrant-system" {
			t.Errorf("pinned %q (%v), want the recorded %q", ns, pinned, "kuadrant-system")
		}
	})

	t.Run("surrounding whitespace in the recorded namespace is trimmed", func(t *testing.T) {
		resetPin(t)
		client := newTestDynamicClient(t, newTestTrustedNamespaceConfigMap(" kuadrant-system\n"), newTestKuadrant("tenant", 1), newTestKuadrant("kuadrant-system", 2))

		if err := ResolveTrustedKuadrantNamespace(ctx, client, testOperatorNamespace, logr.Discard()); err != nil {
			t.Fatal(err)
		}
		if ns, pinned := trustedKuadrantNamespace(); !pinned || ns != "kuadrant-system" {
			t.Errorf("pinned %q (%v), want %q", ns, pinned, "kuadrant-system")
		}
	})

	// A namespace with no Kuadrant CR (deleted, mistyped or not a valid name)
	// stays pinned: the operator starts and honours no Kuadrant CR at all,
	// rather than trusting the oldest one.
	for name, ns := range map[string]string{
		"a namespace without a Kuadrant CR": "gone",
		"an invalid namespace name":         "Not_A_Namespace",
	} {
		for source, configure := range map[string]func(t *testing.T) *dynamicfake.FakeDynamicClient{
			"recorded": func(t *testing.T) *dynamicfake.FakeDynamicClient {
				return newTestDynamicClient(t, newTestTrustedNamespaceConfigMap(ns), newTestKuadrant("tenant", 1))
			},
			"configured": func(t *testing.T) *dynamicfake.FakeDynamicClient {
				t.Setenv(EnvKuadrantNamespace, ns)
				return newTestDynamicClient(t, newTestKuadrant("tenant", 1))
			},
		} {
			t.Run(source+" "+name+": no Kuadrant CR is honoured", func(t *testing.T) {
				resetPin(t)
				client := configure(t)

				if err := ResolveTrustedKuadrantNamespace(ctx, client, testOperatorNamespace, logr.Discard()); err != nil {
					t.Fatalf("operator would not start: %v", err)
				}
				if got, pinned := trustedKuadrantNamespace(); !pinned || got != ns {
					t.Errorf("pinned %q (%v), want %q", got, pinned, ns)
				}

				topology := newTestKuadrantTopology(t, newTestKuadrant("tenant", 1))
				pinner := newTrustedKuadrantNamespacePinner(client, testOperatorNamespace)
				if err := pinner.Reconcile(ctx, nil, topology, nil, nil); err != nil {
					t.Fatal(err)
				}
				if got, _ := trustedKuadrantNamespace(); got != ns {
					t.Errorf("pinner re-pinned to %q", got)
				}
				if got := GetKuadrantFromTopology(topology, nil); got != nil {
					t.Errorf("selected %s/%s, want no Kuadrant CR", got.GetNamespace(), got.GetName())
				}
			})
		}
	}
}

func TestTrustedKuadrantNamespacePinner(t *testing.T) {
	ctx := context.Background()

	t.Run("pins the first Kuadrant CR and keeps it when an older one appears elsewhere", func(t *testing.T) {
		resetPin(t)
		client := newTestDynamicClient(t)
		pinner := newTrustedKuadrantNamespacePinner(client, testOperatorNamespace)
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

		if err := newTrustedKuadrantNamespacePinner(client, testOperatorNamespace).Reconcile(ctx, nil, newTestKuadrantTopology(t), nil, nil); err != nil {
			t.Fatal(err)
		}
		if _, pinned := trustedKuadrantNamespace(); pinned {
			t.Error("expected no pin")
		}
	})

	t.Run("adopts a namespace recorded concurrently by another replica", func(t *testing.T) {
		resetPin(t)
		client := newTestDynamicClient(t, newTestTrustedNamespaceConfigMap("kuadrant-system"))

		if err := newTrustedKuadrantNamespacePinner(client, testOperatorNamespace).Reconcile(ctx, nil, newTestKuadrantTopology(t, newTestKuadrant("tenant", 1)), nil, nil); err != nil {
			t.Fatal(err)
		}
		if ns, _ := trustedKuadrantNamespace(); ns != "kuadrant-system" {
			t.Errorf("pinned %q, want %q", ns, "kuadrant-system")
		}
	})
}

// The operator must start even if the ConfigMap cannot be written (for example
// because a quota or an admission policy rejects it) or the Kuadrant CRs cannot
// be listed. Otherwise an upgrade would leave it crash-looping.
func TestResolveTrustedKuadrantNamespaceWriteAndListFailures(t *testing.T) {
	ctx := context.Background()

	t.Run("a failed ConfigMap write pins the namespace in memory and the pinner retries it", func(t *testing.T) {
		resetPin(t)
		client := newTestDynamicClient(t, newTestKuadrant("tenant", 20), newTestKuadrant("kuadrant-system", 10))
		failWrites := true
		client.PrependReactor("create", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
			if failWrites {
				return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "configmaps"}, TrustedKuadrantNamespaceConfigMapName, nil)
			}
			return false, nil, nil
		})

		if err := ResolveTrustedKuadrantNamespace(ctx, client, testOperatorNamespace, logr.Discard()); err != nil {
			t.Fatalf("operator would not start: %v", err)
		}
		if ns, pinned := trustedKuadrantNamespace(); !pinned || ns != "kuadrant-system" || pinnedKuadrantNamespacePersisted.Load() {
			t.Errorf("pinned %q (%v, persisted %v), want %q not persisted", ns, pinned, pinnedKuadrantNamespacePersisted.Load(), "kuadrant-system")
		}
		topology := newTestKuadrantTopology(t, newTestKuadrant("tenant", 20), newTestKuadrant("kuadrant-system", 10), newTestKuadrant("other", 1))
		if got := GetKuadrantFromTopology(topology, nil); got == nil || got.GetNamespace() != "kuadrant-system" {
			t.Errorf("selected %v, want the Kuadrant CR in kuadrant-system", got)
		}

		failWrites = false
		if err := newTrustedKuadrantNamespacePinner(client, testOperatorNamespace).Reconcile(ctx, nil, topology, nil, nil); err != nil {
			t.Fatal(err)
		}
		if ns, found := recordedTrustedNamespace(t, client); !found || ns != "kuadrant-system" {
			t.Errorf("recorded %q (%v), want %q", ns, found, "kuadrant-system")
		}
		if ns, _ := trustedKuadrantNamespace(); ns != "kuadrant-system" || !pinnedKuadrantNamespacePersisted.Load() {
			t.Errorf("pinned %q (persisted %v), want %q persisted", ns, pinnedKuadrantNamespacePersisted.Load(), "kuadrant-system")
		}
	})

	t.Run("a failed Kuadrant CR list leaves pinning to the init workflow", func(t *testing.T) {
		resetPin(t)
		client := newTestDynamicClient(t, newTestKuadrant("kuadrant-system", 10))
		client.PrependReactor("list", "kuadrants", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewServiceUnavailable("unavailable")
		})

		if err := ResolveTrustedKuadrantNamespace(ctx, client, testOperatorNamespace, logr.Discard()); err != nil {
			t.Fatalf("operator would not start: %v", err)
		}
		if _, pinned := trustedKuadrantNamespace(); pinned {
			t.Error("expected no pin")
		}
	})

	t.Run("a failed ConfigMap read still stops the operator", func(t *testing.T) {
		resetPin(t)
		client := newTestDynamicClient(t, newTestKuadrant("tenant", 1))
		client.PrependReactor("get", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewServiceUnavailable("unavailable")
		})

		if err := ResolveTrustedKuadrantNamespace(ctx, client, testOperatorNamespace, logr.Discard()); err == nil {
			t.Error("expected an error: without the recorded namespace a tenant's Kuadrant CR could be honoured")
		}
	})
}

func TestTrustedKuadrantNamespacePinnerFillsEmptyConfigMap(t *testing.T) {
	resetPin(t)
	client := newTestDynamicClient(t, newTestTrustedNamespaceConfigMap(""))

	if err := newTrustedKuadrantNamespacePinner(client, testOperatorNamespace).Reconcile(context.Background(), nil, newTestKuadrantTopology(t, newTestKuadrant("kuadrant-system", 1)), nil, nil); err != nil {
		t.Fatal(err)
	}
	if ns, pinned := trustedKuadrantNamespace(); !pinned || ns != "kuadrant-system" || !pinnedKuadrantNamespacePersisted.Load() {
		t.Errorf("pinned %q (%v, persisted %v), want %q persisted", ns, pinned, pinnedKuadrantNamespacePersisted.Load(), "kuadrant-system")
	}
	if ns, found := recordedTrustedNamespace(t, client); !found || ns != "kuadrant-system" {
		t.Errorf("recorded %q (%v), want %q", ns, found, "kuadrant-system")
	}
}

func TestKuadrantWatcherPredicateDropsUntrustedNamespaces(t *testing.T) {
	resetPin(t)
	p := getKuadrantWatcherPredicate()
	trusted := newTestKuadrant("kuadrant-system", 1)
	tenant := newTestKuadrant("tenant", 1)
	tenantChanged := tenant.DeepCopy()
	tenantChanged.Generation = 2

	// Without a pin every namespace is let through, so the first CR can be pinned.
	if !p.Create(event.TypedCreateEvent[*kuadrantv1beta1.Kuadrant]{Object: tenant}) {
		t.Error("unpinned: create must pass")
	}

	setTrustedKuadrantNamespace("kuadrant-system", true)
	if !p.Create(event.TypedCreateEvent[*kuadrantv1beta1.Kuadrant]{Object: trusted}) {
		t.Error("create in the trusted namespace must pass")
	}
	if p.Create(event.TypedCreateEvent[*kuadrantv1beta1.Kuadrant]{Object: tenant}) {
		t.Error("create in an untrusted namespace must be dropped")
	}
	if p.Update(event.TypedUpdateEvent[*kuadrantv1beta1.Kuadrant]{ObjectOld: tenant, ObjectNew: tenantChanged}) {
		t.Error("update in an untrusted namespace must be dropped")
	}
	if p.Generic(event.TypedGenericEvent[*kuadrantv1beta1.Kuadrant]{Object: tenant}) {
		t.Error("generic event in an untrusted namespace must be dropped")
	}
	if !p.Delete(event.TypedDeleteEvent[*kuadrantv1beta1.Kuadrant]{Object: tenant}) {
		t.Error("delete must pass so the CR leaves the topology")
	}
}

type capturedLog struct {
	error bool
	msg   string
}

func captureLogs(ctx context.Context, logs *[]capturedLog) context.Context {
	sink := funcr.New(func(prefix, args string) {
		*logs = append(*logs, capturedLog{error: strings.Contains(args, `"error"`), msg: args})
	}, funcr.Options{})
	return controller.LoggerIntoContext(ctx, sink)
}

func TestTrustedKuadrantNamespacePinnerReportsMissingTrustedKuadrant(t *testing.T) {
	t.Run("Kuadrant CRs only in other namespaces: one error naming them", func(t *testing.T) {
		resetPin(t)
		setTrustedKuadrantNamespace("kuadrant-system", true)
		// CRs outside the trusted namespace are filtered out of the topology.
		client := newTestDynamicClient(t, newTestTrustedNamespaceConfigMap("kuadrant-system"), newTestKuadrant("tenant-b", 2), newTestKuadrant("tenant-a", 1))
		pinner := newTrustedKuadrantNamespacePinner(client, testOperatorNamespace)
		var logs []capturedLog
		ctx := captureLogs(context.Background(), &logs)

		for range 3 {
			if err := pinner.Reconcile(ctx, nil, newTestKuadrantTopology(t), nil, nil); err != nil {
				t.Fatal(err)
			}
		}
		if len(logs) != 1 {
			t.Fatalf("got %d log lines, want 1: %v", len(logs), logs)
		}
		if !logs[0].error || !strings.Contains(logs[0].msg, `"ignoredNamespaces"=["tenant-a" "tenant-b"]`) {
			t.Errorf("unexpected log: %s", logs[0].msg)
		}
	})

	t.Run("no Kuadrant CR anywhere: one info line", func(t *testing.T) {
		resetPin(t)
		setTrustedKuadrantNamespace("kuadrant-system", true)
		pinner := newTrustedKuadrantNamespacePinner(newTestDynamicClient(t, newTestTrustedNamespaceConfigMap("kuadrant-system")), testOperatorNamespace)
		var logs []capturedLog
		ctx := captureLogs(context.Background(), &logs)

		for range 2 {
			if err := pinner.Reconcile(ctx, nil, newTestKuadrantTopology(t), nil, nil); err != nil {
				t.Fatal(err)
			}
		}
		if len(logs) != 1 || logs[0].error {
			t.Fatalf("got %v, want one info line", logs)
		}
	})

	t.Run("logged again after the Kuadrant CR is recreated and deleted", func(t *testing.T) {
		resetPin(t)
		setTrustedKuadrantNamespace("kuadrant-system", true)
		pinner := newTrustedKuadrantNamespacePinner(newTestDynamicClient(t, newTestTrustedNamespaceConfigMap("kuadrant-system")), testOperatorNamespace)
		var logs []capturedLog
		ctx := captureLogs(context.Background(), &logs)

		for _, topology := range []*machinery.Topology{
			newTestKuadrantTopology(t),
			newTestKuadrantTopology(t, newTestKuadrant("kuadrant-system", 1)),
			newTestKuadrantTopology(t),
		} {
			if err := pinner.Reconcile(ctx, nil, topology, nil, nil); err != nil {
				t.Fatal(err)
			}
		}
		if len(logs) != 2 {
			t.Fatalf("got %d log lines, want 2: %v", len(logs), logs)
		}
	})

	t.Run("a failed list is retried and then reported", func(t *testing.T) {
		resetPin(t)
		setTrustedKuadrantNamespace("kuadrant-system", true)
		client := newTestDynamicClient(t, newTestTrustedNamespaceConfigMap("kuadrant-system"), newTestKuadrant("tenant-a", 1))
		failures := 1
		client.PrependReactor("list", "kuadrants", func(k8stesting.Action) (bool, runtime.Object, error) {
			if failures > 0 {
				failures--
				return true, nil, apierrors.NewServiceUnavailable("try again")
			}
			return false, nil, nil
		})
		pinner := newTrustedKuadrantNamespacePinner(client, testOperatorNamespace)
		var logs []capturedLog
		ctx := captureLogs(context.Background(), &logs)

		for range 2 {
			if err := pinner.Reconcile(ctx, nil, newTestKuadrantTopology(t), nil, nil); err != nil {
				t.Fatal(err)
			}
		}
		reported := lo.Filter(logs, func(l capturedLog, _ int) bool {
			return strings.Contains(l.msg, "no Kuadrant CR in the trusted namespace")
		})
		if len(reported) != 1 || !reported[0].error || !strings.Contains(reported[0].msg, `"ignoredNamespaces"=["tenant-a"]`) {
			t.Errorf("got %v, want one error naming tenant-a", reported)
		}
	})

	t.Run("Kuadrant CR in the trusted namespace: nothing logged", func(t *testing.T) {
		resetPin(t)
		setTrustedKuadrantNamespace("kuadrant-system", true)
		pinner := newTrustedKuadrantNamespacePinner(newTestDynamicClient(t, newTestTrustedNamespaceConfigMap("kuadrant-system"), newTestKuadrant("tenant", 1)), testOperatorNamespace)
		var logs []capturedLog
		ctx := captureLogs(context.Background(), &logs)

		if err := pinner.Reconcile(ctx, nil, newTestKuadrantTopology(t, newTestKuadrant("kuadrant-system", 2)), nil, nil); err != nil {
			t.Fatal(err)
		}
		if len(logs) != 0 {
			t.Errorf("unexpected logs: %v", logs)
		}
	})
}

func newTestTopologyWithConfigMap(t *testing.T, cm *corev1.ConfigMap, kuadrants ...*kuadrantv1beta1.Kuadrant) *machinery.Topology {
	t.Helper()
	objects := []machinery.Object{&controller.RuntimeObject{Object: cm}}
	for _, k := range kuadrants {
		objects = append(objects, k)
	}
	topology, err := machinery.NewTopology(machinery.WithObjects(objects...))
	if err != nil {
		t.Fatalf("failed to create topology: %v", err)
	}
	return topology
}

// A ConfigMap deleted while the operator runs is recreated from the pinned
// namespace; otherwise the next start would trust the oldest Kuadrant CR.
func TestTrustedKuadrantNamespacePinnerRestoresDeletedConfigMap(t *testing.T) {
	ctx := context.Background()

	t.Run("deleted ConfigMap is recreated with the pinned namespace and the topology label", func(t *testing.T) {
		resetPin(t)
		setTrustedKuadrantNamespace("kuadrant-system", true)
		client := newTestDynamicClient(t, newTestKuadrant("tenant", 1))
		pinner := newTrustedKuadrantNamespacePinner(client, testOperatorNamespace)

		if err := pinner.Reconcile(ctx, nil, newTestKuadrantTopology(t), nil, nil); err != nil {
			t.Fatal(err)
		}
		obj, err := client.Resource(controller.ConfigMapsResource).Namespace(testOperatorNamespace).Get(ctx, TrustedKuadrantNamespaceConfigMapName, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("ConfigMap not recreated: %v", err)
		}
		if ns := trustedKuadrantNamespaceFromConfigMap(obj); ns != "kuadrant-system" {
			t.Errorf("recreated with %q, want %q", ns, "kuadrant-system")
		}
		if obj.GetLabels()[kuadrant.TopologyLabel] != "true" {
			t.Errorf("recreated without the topology label: %v", obj.GetLabels())
		}
		if ns, _ := trustedKuadrantNamespace(); ns != "kuadrant-system" {
			t.Errorf("pin changed to %q", ns)
		}
	})

	t.Run("not recreated when the namespace comes from the environment variable", func(t *testing.T) {
		resetPin(t)
		t.Setenv(EnvKuadrantNamespace, "kuadrant-system")
		client := newTestDynamicClient(t)
		if err := ResolveTrustedKuadrantNamespace(ctx, client, testOperatorNamespace, logr.Discard()); err != nil {
			t.Fatal(err)
		}
		pinner := newTrustedKuadrantNamespacePinner(client, testOperatorNamespace)

		if err := pinner.Reconcile(ctx, nil, newTestKuadrantTopology(t), nil, nil); err != nil {
			t.Fatal(err)
		}
		if _, found := recordedTrustedNamespace(t, client); found {
			t.Error("ConfigMap created although the namespace comes from the environment variable")
		}
	})

	t.Run("an unwatched existing ConfigMap is labelled, not changed", func(t *testing.T) {
		resetPin(t)
		setTrustedKuadrantNamespace("kuadrant-system", true)
		existing := newTestTrustedNamespaceConfigMap("edited")
		client := newTestDynamicClient(t, existing)
		pinner := newTrustedKuadrantNamespacePinner(client, testOperatorNamespace)

		if err := pinner.Reconcile(ctx, nil, newTestKuadrantTopology(t), nil, nil); err != nil {
			t.Fatal(err)
		}
		obj, err := client.Resource(controller.ConfigMapsResource).Namespace(testOperatorNamespace).Get(ctx, TrustedKuadrantNamespaceConfigMapName, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if ns := trustedKuadrantNamespaceFromConfigMap(obj); ns != "edited" {
			t.Errorf("ConfigMap data changed to %q", ns)
		}
		if obj.GetLabels()[kuadrant.TopologyLabel] != "true" {
			t.Errorf("ConfigMap not labelled: %v", obj.GetLabels())
		}
		// Edits take effect on restart only.
		if ns, _ := trustedKuadrantNamespace(); ns != "kuadrant-system" {
			t.Errorf("pin changed to %q", ns)
		}
	})

	t.Run("no API call while the ConfigMap is watched", func(t *testing.T) {
		resetPin(t)
		setTrustedKuadrantNamespace("kuadrant-system", true)
		cm := newTestTrustedNamespaceConfigMap("kuadrant-system")
		client := newTestDynamicClient(t, cm)
		pinner := newTrustedKuadrantNamespacePinner(client, testOperatorNamespace)

		if err := pinner.Reconcile(ctx, nil, newTestTopologyWithConfigMap(t, cm, newTestKuadrant("kuadrant-system", 1)), nil, nil); err != nil {
			t.Fatal(err)
		}
		if actions := client.Actions(); len(actions) != 0 {
			t.Errorf("unexpected API calls: %v", actions)
		}
	})
}
