package controllers

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/go-logr/logr"
	"github.com/kuadrant/policy-machinery/controller"
	"github.com/kuadrant/policy-machinery/machinery"
	"github.com/samber/lo"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/util/retry"

	kuadrantv1beta1 "github.com/kuadrant/kuadrant-operator/api/v1beta1"
	"github.com/kuadrant/kuadrant-operator/internal/kuadrant"
)

// The operator honours a single Kuadrant CR. It used to pick the oldest one in
// the cluster, from any namespace, and created Authorino, Limitador and the
// AuthConfigs of every tenant in that CR's namespace. Anyone allowed to create
// a Kuadrant CR in their own namespace (for example through OLMv0 role
// aggregation) could therefore take over the data plane.
//
// The operator now only honours Kuadrant CRs in a trusted namespace:
//
//   - the namespace in the KUADRANT_NAMESPACE environment variable, if set;
//   - otherwise the namespace recorded in the kuadrant-trusted-namespace
//     ConfigMap in the operator namespace. Only subjects that can write to the
//     operator namespace can change it.
//
// If neither exists, the namespace of the Kuadrant CR the operator would have
// selected before (the oldest one) is recorded in the ConfigMap, once, so that
// existing installations keep working when they upgrade.

const (
	// EnvKuadrantNamespace pins the namespace whose Kuadrant CR the operator honours.
	EnvKuadrantNamespace = "KUADRANT_NAMESPACE"

	// TrustedKuadrantNamespaceConfigMapName is the ConfigMap, in the operator
	// namespace, that records the trusted namespace when EnvKuadrantNamespace is unset.
	TrustedKuadrantNamespaceConfigMapName = "kuadrant-trusted-namespace"

	// trustedKuadrantNamespaceConfigMapKey is the ConfigMap data key holding the namespace.
	trustedKuadrantNamespaceConfigMapKey = "namespace"
)

// pinnedKuadrantNamespace holds the pinned namespace. nil means nothing is
// pinned yet, in which case the oldest Kuadrant CR is selected and pinned.
var pinnedKuadrantNamespace atomic.Pointer[string]

// pinnedKuadrantNamespacePersisted reports whether the pinned namespace is
// stored in the ConfigMap (or comes from the environment), so that a failed
// write is retried on the next reconciliation.
var pinnedKuadrantNamespacePersisted atomic.Bool

// pinnedKuadrantNamespaceFromEnv reports whether the pinned namespace comes
// from EnvKuadrantNamespace, in which case the ConfigMap is not used.
var pinnedKuadrantNamespaceFromEnv atomic.Bool

// trustAnyKuadrantNamespace restores the previous selection of the oldest
// Kuadrant CR from any namespace, without pinning. Only the integration test
// environment sets it, because its suites create a Kuadrant CR in a fresh
// namespace for every test.
var trustAnyKuadrantNamespace atomic.Bool

// pinMutex serialises pinning, so concurrent reconciliations pin a single namespace.
var pinMutex sync.Mutex

// trustedKuadrantNamespace returns the pinned namespace, if any.
func trustedKuadrantNamespace() (string, bool) {
	ns := pinnedKuadrantNamespace.Load()
	if ns == nil {
		return "", false
	}
	return *ns, true
}

func setTrustedKuadrantNamespace(namespace string, persisted bool) {
	pinnedKuadrantNamespace.Store(&namespace)
	pinnedKuadrantNamespacePersisted.Store(persisted)
}

// isTrustedKuadrant reports whether a Kuadrant CR in namespace may be honoured.
func isTrustedKuadrant(namespace string) bool {
	if trustAnyKuadrantNamespace.Load() {
		return true
	}
	trusted, pinned := trustedKuadrantNamespace()
	return !pinned || namespace == trusted
}

// ResolveTrustedKuadrantNamespace determines the trusted namespace at start-up,
// before any reconciliation runs. It only fails if the ConfigMap cannot be read,
// because the operator could then honour a Kuadrant CR other than the recorded
// one. It does not fail because no Kuadrant CR exists yet, because the Kuadrant
// CRs cannot be listed, or because the ConfigMap cannot be written: the
// namespace is then pinned, or its write retried, by the init workflow.
func ResolveTrustedKuadrantNamespace(ctx context.Context, client dynamic.Interface, operatorNamespace string, logger logr.Logger) error {
	if ns := strings.TrimSpace(os.Getenv(EnvKuadrantNamespace)); ns != "" {
		setTrustedKuadrantNamespace(ns, true)
		pinnedKuadrantNamespaceFromEnv.Store(true)
		logger.Info("honouring Kuadrant CRs only in the configured namespace", "namespace", ns, "source", EnvKuadrantNamespace)
		return nil
	}

	ns, found, err := readTrustedKuadrantNamespace(ctx, client, operatorNamespace)
	if err != nil {
		return err
	}
	if found {
		setTrustedKuadrantNamespace(ns, true)
		logger.Info("honouring Kuadrant CRs only in the recorded namespace", "namespace", ns, "source", fmt.Sprintf("%s/%s", operatorNamespace, TrustedKuadrantNamespaceConfigMapName))
		return nil
	}

	list, err := client.Resource(kuadrantv1beta1.KuadrantsResource).Namespace(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
	if err != nil {
		if !apierrors.IsNotFound(err) { // NotFound: Kuadrant CRD not installed yet
			logger.Error(err, "failed to list Kuadrant CRs; the trusted namespace will be recorded by the init workflow")
		}
		return nil
	}
	// Same selection as GetKuadrantFromTopology without a pin: the oldest CR not being deleted.
	candidates := lo.FilterMap(list.Items, func(item unstructured.Unstructured, _ int) (controller.Object, bool) {
		return &item, item.GetDeletionTimestamp() == nil
	})
	if len(candidates) == 0 {
		logger.Info("no Kuadrant CR found; the namespace of the first one created will be trusted")
		return nil
	}
	sort.Sort(controller.ObjectsByCreationTimestamp(candidates))

	candidate := candidates[0].GetNamespace()
	ns, err = pinTrustedKuadrantNamespace(ctx, client, operatorNamespace, candidate)
	if err != nil {
		// Keep honouring the candidate in this process; the init workflow retries the write.
		setTrustedKuadrantNamespace(candidate, false)
		logger.Error(err, "failed to record the trusted Kuadrant namespace; will retry", "namespace", candidate)
		return nil
	}
	logger.Info("recorded the namespace of the existing Kuadrant CR as trusted", "namespace", ns, "configmap", fmt.Sprintf("%s/%s", operatorNamespace, TrustedKuadrantNamespaceConfigMapName))
	return nil
}

// trustedKuadrantNamespacePinner pins the trusted namespace when the first
// Kuadrant CR appears, and retries writing the ConfigMap if an earlier write failed.
type trustedKuadrantNamespacePinner struct {
	client            dynamic.Interface
	operatorNamespace string
	// writeFailureLogged keeps a persistently failing write from logging an
	// error on every reconciliation.
	writeFailureLogged atomic.Bool
	// missingKuadrantLogged keeps a trusted namespace without a Kuadrant CR from
	// being logged on every reconciliation; it is reset once one appears.
	missingKuadrantLogged atomic.Bool
}

func newTrustedKuadrantNamespacePinner(client dynamic.Interface, operatorNamespace string) *trustedKuadrantNamespacePinner {
	return &trustedKuadrantNamespacePinner{client: client, operatorNamespace: operatorNamespace}
}

func (p *trustedKuadrantNamespacePinner) Reconcile(ctx context.Context, _ []controller.ResourceEvent, topology *machinery.Topology, _ error, state *sync.Map) error {
	if trustAnyKuadrantNamespace.Load() {
		return nil
	}
	if pinnedKuadrantNamespacePersisted.Load() {
		p.restoreTrustedNamespaceConfigMap(ctx, topology)
		p.reportMissingTrustedKuadrant(ctx, topology, state)
		return nil
	}

	pinMutex.Lock()
	defer pinMutex.Unlock()
	if pinnedKuadrantNamespacePersisted.Load() {
		return nil
	}

	logger := controller.LoggerFromContext(ctx).WithName("trustedKuadrantNamespacePinner")

	candidate, pinned := trustedKuadrantNamespace()
	if !pinned {
		// Do not pass the state: the selection must not be cached before the pin is set.
		kuadrant := GetKuadrantFromTopology(topology, nil)
		if kuadrant == nil {
			return nil
		}
		candidate = kuadrant.GetNamespace()
	}

	ns, err := pinTrustedKuadrantNamespace(ctx, p.client, p.operatorNamespace, candidate)
	if err != nil {
		// Keep honouring the candidate in this process; the write is retried.
		setTrustedKuadrantNamespace(candidate, false)
		if p.writeFailureLogged.CompareAndSwap(false, true) {
			logger.Error(err, "failed to record the trusted Kuadrant namespace; will retry", "namespace", candidate)
		} else {
			logger.V(1).Info("still failing to record the trusted Kuadrant namespace", "namespace", candidate, "error", err.Error())
		}
		return nil
	}
	logger.Info("recorded the trusted Kuadrant namespace", "namespace", ns, "configmap", fmt.Sprintf("%s/%s", p.operatorNamespace, TrustedKuadrantNamespaceConfigMapName))
	return nil
}

// restoreTrustedNamespaceConfigMap recreates the ConfigMap from the pinned
// namespace if it is deleted while the operator runs. Otherwise the next start
// would record the namespace of the oldest Kuadrant CR, which may be a
// tenant's. Changes to the ConfigMap still only take effect after a restart.
func (p *trustedKuadrantNamespacePinner) restoreTrustedNamespaceConfigMap(ctx context.Context, topology *machinery.Topology) {
	if pinnedKuadrantNamespaceFromEnv.Load() {
		return
	}
	trusted, pinned := trustedKuadrantNamespace()
	if !pinned || len(topology.Objects().Items(func(o machinery.Object) bool {
		return o.GroupVersionKind().GroupKind() == ConfigMapGroupKind && o.GetNamespace() == p.operatorNamespace && o.GetName() == TrustedKuadrantNamespaceConfigMapName
	})) > 0 {
		return
	}

	logger := controller.LoggerFromContext(ctx).WithName("trustedKuadrantNamespacePinner")
	configMaps := p.client.Resource(controller.ConfigMapsResource).Namespace(p.operatorNamespace)
	obj, err := newTrustedNamespaceConfigMap(p.operatorNamespace, trusted)
	if err == nil {
		_, err = configMaps.Create(ctx, obj, metav1.CreateOptions{})
	}
	switch {
	case err == nil:
		logger.Info("recreated the deleted trusted Kuadrant namespace ConfigMap", "namespace", trusted, "configmap", fmt.Sprintf("%s/%s", p.operatorNamespace, TrustedKuadrantNamespaceConfigMapName))
	case apierrors.IsAlreadyExists(err):
		// It exists but is not watched yet: created by an administrator or an
		// earlier version without the topology label, or not in the cache yet.
		// Label it so that its deletion is noticed; leave its data alone.
		patch := fmt.Sprintf(`{"metadata":{"labels":{%q:"true"}}}`, kuadrant.TopologyLabel)
		if _, err := configMaps.Patch(ctx, TrustedKuadrantNamespaceConfigMapName, types.MergePatchType, []byte(patch), metav1.PatchOptions{}); err != nil && !apierrors.IsNotFound(err) {
			logger.V(1).Info("failed to label the trusted Kuadrant namespace ConfigMap", "error", err.Error())
		}
	default:
		logger.Error(err, "failed to recreate the trusted Kuadrant namespace ConfigMap; the namespace of the oldest Kuadrant CR will be recorded on the next start", "namespace", trusted)
	}
}

// reportMissingTrustedKuadrant logs, once, that the trusted namespace has no
// Kuadrant CR. The operator then honours no Kuadrant CR at all, so the data
// plane configuration is removed and policies are not enforced. Kuadrant CRs
// in other namespaces are not in the topology, so they are listed to tell a
// misconfigured trusted namespace from one whose CR is not created yet.
func (p *trustedKuadrantNamespacePinner) reportMissingTrustedKuadrant(ctx context.Context, topology *machinery.Topology, state *sync.Map) {
	trusted, pinned := trustedKuadrantNamespace()
	if !pinned || GetKuadrantFromTopology(topology, state) != nil {
		p.missingKuadrantLogged.Store(false)
		return
	}
	if !p.missingKuadrantLogged.CompareAndSwap(false, true) {
		return
	}

	logger := controller.LoggerFromContext(ctx).WithName("trustedKuadrantNamespacePinner")
	list, err := p.client.Resource(kuadrantv1beta1.KuadrantsResource).Namespace(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
	if err != nil {
		// Without the list, it is unknown whether Kuadrant CRs are ignored:
		// report on a later reconciliation instead.
		p.missingKuadrantLogged.Store(false)
		logger.V(1).Info("failed to list Kuadrant CRs", "error", err.Error())
		return
	}
	ignored := lo.Uniq(lo.FilterMap(list.Items, func(item unstructured.Unstructured, _ int) (string, bool) {
		return item.GetNamespace(), item.GetNamespace() != trusted && item.GetDeletionTimestamp() == nil
	}))
	sort.Strings(ignored)
	if len(ignored) > 0 {
		logger.Error(fmt.Errorf("no Kuadrant CR in the trusted namespace %q", trusted),
			"ignoring Kuadrant CRs in other namespaces; policies are not enforced until a Kuadrant CR exists in the trusted namespace or the trusted namespace is changed",
			"trustedNamespace", trusted, "ignoredNamespaces", ignored, "envVar", EnvKuadrantNamespace, "configmap", fmt.Sprintf("%s/%s", p.operatorNamespace, TrustedKuadrantNamespaceConfigMapName))
		return
	}
	logger.Info("no Kuadrant CR in the trusted namespace; policies are not enforced until one is created there", "trustedNamespace", trusted)
}

// pinTrustedKuadrantNamespace records namespace in the ConfigMap unless another
// value is already recorded, and pins whichever value the ConfigMap holds.
func pinTrustedKuadrantNamespace(ctx context.Context, client dynamic.Interface, operatorNamespace, namespace string) (string, error) {
	obj, err := newTrustedNamespaceConfigMap(operatorNamespace, namespace)
	if err != nil {
		return "", err
	}

	_, err = client.Resource(controller.ConfigMapsResource).Namespace(operatorNamespace).Create(ctx, obj, metav1.CreateOptions{})
	if err == nil {
		setTrustedKuadrantNamespace(namespace, true)
		return namespace, nil
	}
	if !apierrors.IsAlreadyExists(err) {
		return "", fmt.Errorf("failed to create ConfigMap %s/%s: %w", operatorNamespace, TrustedKuadrantNamespaceConfigMapName, err)
	}

	// Another replica, or an administrator, recorded a namespace first: that one
	// wins. If the ConfigMap holds no namespace (the entry is missing or empty),
	// record this one in it.
	recorded, err := fillTrustedKuadrantNamespace(ctx, client, operatorNamespace, namespace)
	if err != nil {
		return "", err
	}
	setTrustedKuadrantNamespace(recorded, true)
	return recorded, nil
}

// newTrustedNamespaceConfigMap builds the ConfigMap recording namespace. The
// topology label makes the operator watch it, so that it notices a deletion.
func newTrustedNamespaceConfigMap(operatorNamespace, namespace string) (*unstructured.Unstructured, error) {
	cm := &corev1.ConfigMap{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      TrustedKuadrantNamespaceConfigMapName,
			Namespace: operatorNamespace,
			Labels: map[string]string{
				"app.kubernetes.io/managed-by": "kuadrant-operator",
				"app.kubernetes.io/part-of":    "kuadrant",
				kuadrant.TopologyLabel:         "true",
			},
		},
		Data: map[string]string{trustedKuadrantNamespaceConfigMapKey: namespace},
	}
	obj, err := runtime.DefaultUnstructuredConverter.ToUnstructured(cm)
	if err != nil {
		return nil, err
	}
	return &unstructured.Unstructured{Object: obj}, nil
}

// fillTrustedKuadrantNamespace returns the namespace recorded in the existing
// ConfigMap, after recording namespace in it if it holds none.
func fillTrustedKuadrantNamespace(ctx context.Context, client dynamic.Interface, operatorNamespace, namespace string) (string, error) {
	configMaps := client.Resource(controller.ConfigMapsResource).Namespace(operatorNamespace)
	recorded := ""
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		obj, err := configMaps.Get(ctx, TrustedKuadrantNamespaceConfigMapName, metav1.GetOptions{})
		if err != nil {
			return err
		}
		if ns := trustedKuadrantNamespaceFromConfigMap(obj); ns != "" {
			recorded = ns
			return nil
		}
		if err := unstructured.SetNestedField(obj.Object, namespace, "data", trustedKuadrantNamespaceConfigMapKey); err != nil {
			return err
		}
		if _, err := configMaps.Update(ctx, obj, metav1.UpdateOptions{}); err != nil {
			return err
		}
		recorded = namespace
		return nil
	})
	if err != nil {
		return "", fmt.Errorf("failed to record the trusted Kuadrant namespace in ConfigMap %s/%s: %w", operatorNamespace, TrustedKuadrantNamespaceConfigMapName, err)
	}
	return recorded, nil
}

// readTrustedKuadrantNamespace returns the namespace recorded in the ConfigMap.
// found is false if the ConfigMap does not exist or holds no namespace (the
// entry is missing or empty), in which case a namespace is recorded again.
func readTrustedKuadrantNamespace(ctx context.Context, client dynamic.Interface, operatorNamespace string) (string, bool, error) {
	obj, err := client.Resource(controller.ConfigMapsResource).Namespace(operatorNamespace).Get(ctx, TrustedKuadrantNamespaceConfigMapName, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("failed to read ConfigMap %s/%s: %w", operatorNamespace, TrustedKuadrantNamespaceConfigMapName, err)
	}
	ns := trustedKuadrantNamespaceFromConfigMap(obj)
	return ns, ns != "", nil
}

func trustedKuadrantNamespaceFromConfigMap(obj *unstructured.Unstructured) string {
	ns, _, _ := unstructured.NestedString(obj.Object, "data", trustedKuadrantNamespaceConfigMapKey)
	return strings.TrimSpace(ns)
}
