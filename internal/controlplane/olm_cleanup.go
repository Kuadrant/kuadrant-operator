// OLM migration cleanup — remove this entire file after 2-3 releases.
// It handles one-off cleanup of orphaned child-operator Subscription/CSV
// resources left behind when upgrading from the pre-consolidation
// multi-operator OLM installation. Once all users have upgraded past
// the consolidated release, this code is dead.
//
// Each component gets its own explicit migrateXxx function. There are only
// ever four components to migrate, and in practice each one's CSV-owned
// resources reduce to the same shape: a Deployment and its CRDs, plus for
// dns-operator a chart-templated ConfigMap. The live-traffic Services that
// Envoy actually calls for auth/rate-limiting are created later by
// authorino-operator/limitador-operator reconciling their own CRs, not by
// OLM from the CSV, so they never carry a CSV ownerReference and are never
// at cascade-delete risk from this cleanup.

package controlplane

import (
	"context"
	"fmt"
	"strings"

	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/util/retry"
)

var (
	subscriptionGVR = schema.GroupVersionResource{
		Group:    "operators.coreos.com",
		Version:  "v1alpha1",
		Resource: "subscriptions",
	}

	csvGVR = schema.GroupVersionResource{
		Group:    "operators.coreos.com",
		Version:  "v1alpha1",
		Resource: "clusterserviceversions",
	}

	deploymentGVR = schema.GroupVersionResource{
		Group:    "apps",
		Version:  "v1",
		Resource: "deployments",
	}

	crdGVR = schema.GroupVersionResource{
		Group:    "apiextensions.k8s.io",
		Version:  "v1",
		Resource: "customresourcedefinitions",
	}

	configMapGVR = schema.GroupVersionResource{
		Group:    "",
		Version:  "v1",
		Resource: "configmaps",
	}
)

// OLMCleaner holds the shared low-level primitives (get/strip/update a
// resource, delete a Subscription/CSV for a given package) used by each
// component's explicit migration function. Which specific resources belong
// to which component is hardcoded directly in that component's function
// — see the package doc comment above.
type OLMCleaner struct {
	client    dynamic.Interface
	discovery discovery.DiscoveryInterface
	namespace string
	logger    logr.Logger
	cleaned   bool
}

type OLMCleanupResult struct {
	Skipped    bool
	Summary    string
	Error      string
	Components []ComponentCleanupResult
}

// ComponentCleanupResult reports the OLM resources removed for a single
// component's package. There is at most one Subscription and one CSV
// per component in the pre-consolidation install layout this cleanup targets.
type ComponentCleanupResult struct {
	Package          string
	Namespace        string
	SubscriptionName string
	CSVName          string
}

// RunOLMCleanup is a one-time startup function called from bootstrap.
// It is NOT called during reconciliation.
func RunOLMCleanup(ctx context.Context, client dynamic.Interface, disc discovery.DiscoveryInterface, namespace string, logger logr.Logger) OLMCleanupResult {
	return NewOLMCleaner(client, disc, namespace, logger).Cleanup(ctx)
}

func NewOLMCleaner(client dynamic.Interface, disc discovery.DiscoveryInterface, namespace string, logger logr.Logger) *OLMCleaner {
	return &OLMCleaner{
		client:    client,
		discovery: disc,
		namespace: namespace,
		logger:    logger.WithName("olm-cleanup"),
	}
}

func (c *OLMCleaner) Cleanup(ctx context.Context) OLMCleanupResult {
	if c.cleaned {
		return OLMCleanupResult{Skipped: true}
	}

	// Record which CRDs OLM manages before the migrations below strip that
	// metadata; removeStaleOLMClusterRoles needs it to tell a retired OLM
	// install from a live one.
	olmManaged, snapshotErr := c.olmManagedStaleRoleCRDs(ctx)

	var results []ComponentCleanupResult
	var errs []string
	retired := map[string]bool{}
	cleanedCount := 0
	olmInstalled := c.isOLMInstalled()
	if olmInstalled {
		// Add component migrate functions here once it's consolidated.
		migrations := []func(context.Context) (ComponentCleanupResult, error){
			c.migrateDNSOperator,
			c.migrateMCPGateway,
			c.migrateAuthorinoOperator,
			c.migrateLimitadorOperator,
		}

		for _, migrate := range migrations {
			result, err := migrate(ctx)
			if err != nil {
				errs = append(errs, fmt.Sprintf("%s: %v", result.Package, err))
				continue
			}
			if result.CSVName != "" {
				retired[result.Package] = true
			}
			if result.SubscriptionName == "" && result.CSVName == "" {
				continue
			}
			results = append(results, result)
			cleanedCount++
		}
	} else {
		c.logger.V(1).Info("OLM not detected, skipping migration")
	}

	// Runs on every start-up, also without OLM and when no CSV was migrated
	// above: the ClusterRoles are aggregated by Kubernetes RBAC, not by OLM,
	// and clusters may have migrated with an earlier release.
	if snapshotErr != nil {
		errs = append(errs, fmt.Sprintf("stale OLM ClusterRoles: %v", snapshotErr))
	} else {
		deletedRoles, err := c.removeStaleOLMClusterRoles(ctx, olmManaged, retired)
		if err != nil {
			errs = append(errs, fmt.Sprintf("stale OLM ClusterRoles: %v", err))
		}
		if len(deletedRoles) > 0 {
			c.logger.Info("deleted stale OLM ClusterRoles", "names", deletedRoles)
		}
	}

	c.cleaned = true

	if len(errs) > 0 {
		return OLMCleanupResult{Error: fmt.Sprintf("partial cleanup: %s", strings.Join(errs, "; "))}
	}
	if !olmInstalled {
		return OLMCleanupResult{Summary: "OLM not detected, no migration needed"}
	}
	return OLMCleanupResult{
		Summary:    fmt.Sprintf("migrated %d component(s) off OLM", cleanedCount),
		Components: results,
	}
}

func (c *OLMCleaner) isOLMInstalled() bool {
	_, resources, err := c.discovery.ServerGroupsAndResources()
	if err != nil && resources == nil {
		c.logger.V(1).Info("discovery failed, assuming OLM not installed", "error", err)
		return false
	}
	for _, list := range resources {
		if strings.HasPrefix(list.GroupVersion, "operators.coreos.com/") {
			return true
		}
	}
	return false
}

// migrateDNSOperator strips OLM ownership from dns-operator's resources so
// they survive its Subscription/CSV deletion, then deletes the  Subscription
// and CSV. In order:
//
//  1. Strip OLM ownerReferences and labels from the Deployment
//     "dns-operator-controller-manager" in this namespace, so it isn't
//     garbage-collected when the CSV is deleted.
//  2. Strip OLM ownerReferences and labels from the cluster-scoped CRDs
//     "dnsrecords.kuadrant.io" and "dnshealthcheckprobes.kuadrant.io" —
//     deleting a CRD also deletes every custom resource of that type
//     cluster-wide.
//  3. Strip OLM ownerReferences and labels from the ConfigMap
//     "dns-operator-controller-env" in this namespace. The chart renders
//     it empty as a user-editable extension point for extra env vars; if
//     it's cascade-deleted and recreated, any user customization is lost.
//  4. If any strip above fails, stop and return the error without touching
//     the Subscription/CSV — deleting them first would cascade-delete the
//     resources the previous steps were protecting.
//  5. Delete the "dns-operator" Subscription in this namespace, if
//     one exists. Matched by its spec.name field, since Subscription
//     object names are catalog-generated, not predictable.
//  6. Delete the dns-operator ClusterServiceVersion in this
//     namespace, if one exists (matched by the "dns-operator." CSV name
//     prefix convention).
//
// Everything else OLM created for dns-operator (ServiceAccount, RBAC, the
// metrics Service) is left alone: it's safe to let OLM garbage-collect,
// since the deployer recreates it from the embedded chart on its own
// reconcile. RBAC deletion/re-creation may cause a momentary permission gap
// for the dns-operator pod, but that's not a concern here since it isn't a
// live-traffic dependency.
func (c *OLMCleaner) migrateDNSOperator(ctx context.Context) (ComponentCleanupResult, error) {
	const pkg = "dns-operator"
	result := ComponentCleanupResult{Package: pkg, Namespace: c.namespace}

	// 1. Deployments
	if err := c.stripResource(ctx, deploymentGVR, c.namespace, "dns-operator-controller-manager"); err != nil {
		return result, fmt.Errorf("stripping dns-operator-controller-manager: %w", err)
	}
	// 2. CRDs
	for _, crd := range []string{"dnsrecords.kuadrant.io", "dnshealthcheckprobes.kuadrant.io"} {
		if err := c.stripResource(ctx, crdGVR, "", crd); err != nil {
			return result, fmt.Errorf("stripping CRD %s: %w", crd, err)
		}
	}
	// 3. ConfigMaps
	if err := c.stripResource(ctx, configMapGVR, c.namespace, "dns-operator-controller-env"); err != nil {
		return result, fmt.Errorf("stripping dns-operator-controller-env: %w", err)
	}

	// 4. Subscription
	subName, err := c.deleteSubscriptionForPackage(ctx, c.namespace, pkg)
	if err != nil {
		return result, fmt.Errorf("deleting Subscription: %w", err)
	}
	result.SubscriptionName = subName

	// 5. CSV
	csvName, err := c.deleteCSVForPackage(ctx, c.namespace, pkg)
	if err != nil {
		return result, fmt.Errorf("deleting CSV: %w", err)
	}
	result.CSVName = csvName

	return result, nil
}

// migrateAuthorinoOperator strips OLM ownership from authorino-operator's
// resources so they survive its Subscription/CSV deletion, then deletes the
// Subscription and CSV. In order:
//
//  1. Strip OLM ownerReferences and labels from the Deployment
//     "authorino-operator" in this namespace, so it isn't garbage-collected
//     when the CSV is deleted.
//  2. Strip OLM ownerReferences and labels from the cluster-scoped CRDs
//     "authconfigs.authorino.kuadrant.io" and
//     "authorinos.operator.authorino.kuadrant.io" — deleting a CRD also
//     deletes every custom resource of that type cluster-wide, including
//     any live Authorino instance.
//  3. If any step above fails, stop and return the error without touching
//     the Subscription/CSV — deleting them first would cascade-delete the
//     resources the previous steps were protecting.
//  4. Delete the "authorino-operator" Subscription in this namespace, if
//     one exists. Matched by its spec.name field, since Subscription object
//     names are catalog-generated, not predictable.
//  5. Delete the authorino-operator ClusterServiceVersion in this
//     namespace, if one exists (matched by the "authorino-operator." CSV
//     name prefix convention).
func (c *OLMCleaner) migrateAuthorinoOperator(ctx context.Context) (ComponentCleanupResult, error) {
	const pkg = "authorino-operator"
	result := ComponentCleanupResult{Package: pkg, Namespace: c.namespace}

	// 1. Deployments
	if err := c.stripResource(ctx, deploymentGVR, c.namespace, "authorino-operator"); err != nil {
		return result, fmt.Errorf("stripping authorino-operator: %w", err)
	}
	// 2. CRDs
	for _, crd := range []string{"authconfigs.authorino.kuadrant.io", "authorinos.operator.authorino.kuadrant.io"} {
		if err := c.stripResource(ctx, crdGVR, "", crd); err != nil {
			return result, fmt.Errorf("stripping CRD %s: %w", crd, err)
		}
	}

	// 3. Subscription
	subName, err := c.deleteSubscriptionForPackage(ctx, c.namespace, pkg)
	if err != nil {
		return result, fmt.Errorf("deleting Subscription: %w", err)
	}
	result.SubscriptionName = subName

	// 4. CSV
	csvName, err := c.deleteCSVForPackage(ctx, c.namespace, pkg)
	if err != nil {
		return result, fmt.Errorf("deleting CSV: %w", err)
	}
	result.CSVName = csvName

	return result, nil
}

// migrateLimitadorOperator strips OLM ownership from limitador-operator's
// resources so they survive its Subscription/CSV deletion, then deletes the
// Subscription and CSV. In order:
//
//  1. Strip OLM ownerReferences and labels from the Deployment
//     "limitador-operator-controller-manager" in this namespace, so it
//     isn't garbage-collected when the CSV is deleted.
//  2. Strip OLM ownerReferences and labels from the cluster-scoped CRD
//     "limitadors.limitador.kuadrant.io" — deleting it also deletes every
//     Limitador custom resource cluster-wide, including any live instance.
//  3. If any step above fails, stop and return the error without touching
//     the Subscription/CSV — deleting them first would cascade-delete the
//     resources the previous steps were protecting.
//  4. Delete the "limitador-operator" Subscription in this namespace, if
//     one exists. Matched by its spec.name field, since Subscription object
//     names are catalog-generated, not predictable.
//  5. Delete the limitador-operator ClusterServiceVersion in this
//     namespace, if one exists (matched by the "limitador-operator." CSV
//     name prefix convention).
func (c *OLMCleaner) migrateLimitadorOperator(ctx context.Context) (ComponentCleanupResult, error) {
	const pkg = "limitador-operator"
	result := ComponentCleanupResult{Package: pkg, Namespace: c.namespace}

	// 1. Deployments
	if err := c.stripResource(ctx, deploymentGVR, c.namespace, "limitador-operator-controller-manager"); err != nil {
		return result, fmt.Errorf("stripping limitador-operator-controller-manager: %w", err)
	}
	// 2. CRDs
	if err := c.stripResource(ctx, crdGVR, "", "limitadors.limitador.kuadrant.io"); err != nil {
		return result, fmt.Errorf("stripping CRD limitadors.limitador.kuadrant.io: %w", err)
	}

	// 3. Subscription
	subName, err := c.deleteSubscriptionForPackage(ctx, c.namespace, pkg)
	if err != nil {
		return result, fmt.Errorf("deleting Subscription: %w", err)
	}
	result.SubscriptionName = subName

	// 4. CSV
	csvName, err := c.deleteCSVForPackage(ctx, c.namespace, pkg)
	if err != nil {
		return result, fmt.Errorf("deleting CSV: %w", err)
	}
	result.CSVName = csvName

	return result, nil
}

// mcpGatewayNamespace is where mcp-gateway's pre-consolidation OLM install
// lives: unlike dns-operator (and authorino/limitador-operator, once
// migrated), it was installed into its own dedicated namespace ("mcp-system",
// per upstream's config/deploy/olm/kustomization.yaml) rather than alongside
// kuadrant-operator, so its Subscription, CSV, and Deployment are not in
// c.namespace.
const mcpGatewayNamespace = "mcp-system"

// migrateMCPGateway deletes mcp-gateway's orphaned OLM Subscription and CSV.
// Unlike dns-operator, its Deployment ("mcp-gateway-controller", in
// mcpGatewayNamespace, a separate namespace from the rest of the operator)
// does not need protecting from the CSV deletion's cascade: the consolidated
// kuadrant-operator deploys its own replacement from the embedded chart into
// its own namespace, and nothing else in the cluster has that old Deployment
// as an owner -- the mcp-gateway operator sets ownerReferences on everything
// it manages (broker/router Deployment, Service, ServiceAccount, HTTPRoute,
// signing-key Secrets) to the MCPGatewayExtension CR it's reconciling, never
// to its own controller Deployment. So letting the old Deployment go away
// with its CSV is safe and correct, not just tolerated.
//
// In order:
//
//  1. Strip OLM ownerReferences and labels from the cluster-scoped CRDs
//     "mcpgatewayextensions.mcp.kuadrant.io",
//     "mcpserverregistrations.mcp.kuadrant.io", and
//     "mcpvirtualservers.mcp.kuadrant.io". OLM likely doesn't actually
//     delete CRDs on CSV removal (they're commonly left behind
//     deliberately, since other CSVs/consumers may still need them), but
//     this strip is cheap insurance against the alternative: deleting a
//     CRD deletes every custom resource of that type cluster-wide,
//     including the live MCPGatewayExtension instance in
//     mcpGatewayNamespace, which would be real data loss.
//  2. If the strip above fails, stop and return the error without touching
//     the Subscription/CSV — deleting them first would cascade-delete the
//     CRDs step 1 was protecting.
//  3. Delete the "mcp-gateway" Subscription in mcpGatewayNamespace, if one
//     exists. Matched by its spec.name field, since Subscription object
//     names are catalog-generated, not predictable.
//  4. Delete the mcp-gateway ClusterServiceVersion in mcpGatewayNamespace,
//     if one exists (matched by the "mcp-gateway." CSV name prefix
//     convention). Deleting it is what allows the old Deployment (and
//     ServiceAccount, RBAC, everything else OLM created for mcp-gateway in
//     mcpGatewayNamespace) to be garbage-collected.
//
// NOTE: steps 3-4 currently require Subscription/CSV RBAC in
// mcpGatewayNamespace, which config/rbac/olm_migration_role.yaml does not
// yet grant (it's namespace-scoped to the operator's own install namespace).
// Until that's resolved, those steps fail with Forbidden here — reported as
// a per-component error by Cleanup() without blocking other components'
// migrations. Step 1 (the one that actually prevents data loss) does not
// depend on that RBAC and works today.
func (c *OLMCleaner) migrateMCPGateway(ctx context.Context) (ComponentCleanupResult, error) {
	const pkg = "mcp-gateway"
	result := ComponentCleanupResult{Package: pkg, Namespace: mcpGatewayNamespace}

	for _, crd := range []string{
		"mcpgatewayextensions.mcp.kuadrant.io",
		"mcpserverregistrations.mcp.kuadrant.io",
		"mcpvirtualservers.mcp.kuadrant.io",
	} {
		if err := c.stripResource(ctx, crdGVR, "", crd); err != nil {
			return result, fmt.Errorf("stripping CRD %s: %w", crd, err)
		}
	}

	subName, err := c.deleteSubscriptionForPackage(ctx, mcpGatewayNamespace, pkg)
	if err != nil {
		return result, fmt.Errorf("deleting Subscription: %w", err)
	}
	result.SubscriptionName = subName

	csvName, err := c.deleteCSVForPackage(ctx, mcpGatewayNamespace, pkg)
	if err != nil {
		return result, fmt.Errorf("deleting CSV: %w", err)
	}
	result.CSVName = csvName

	return result, nil
}

// stripResource removes OLM ownerReferences/labels from a single named
// resource, if present. namespace == "" for cluster-scoped resources.
// Returns nil if the resource doesn't exist or carries no OLM metadata to
// strip. Any other error (including Forbidden) is returned as a failure:
// these are resources a migrateXxx function specifically declared it needs
// to update, so being unable to is a real misconfiguration, not something
// to tolerate silently.
func (c *OLMCleaner) stripResource(ctx context.Context, gvr schema.GroupVersionResource, namespace, name string) error {
	nsResource := c.client.Resource(gvr)
	var res dynamic.ResourceInterface = nsResource
	if namespace != "" {
		res = nsResource.Namespace(namespace)
	}

	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		obj, err := res.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return err
		}

		modified := c.stripCSVOwnerRefs(obj)
		modified = c.stripOLMLabels(obj) || modified
		if !modified {
			return nil
		}

		_, err = res.Update(ctx, obj, metav1.UpdateOptions{})
		return err
	})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("updating %s/%s: %w", gvr.Resource, name, err)
	}

	c.logger.Info("cleaned OLM metadata", "resource", gvr.Resource, "name", name)
	return nil
}

func (c *OLMCleaner) stripCSVOwnerRefs(obj *unstructured.Unstructured) bool {
	ownerRefs, found, err := unstructured.NestedSlice(obj.Object, "metadata", "ownerReferences")
	if err != nil || !found || len(ownerRefs) == 0 {
		return false
	}

	modified := false
	var filtered []interface{}
	for _, ref := range ownerRefs {
		refMap, ok := ref.(map[string]interface{})
		if !ok {
			filtered = append(filtered, ref)
			continue
		}
		kind, _ := refMap["kind"].(string)
		if kind == "ClusterServiceVersion" {
			modified = true
			continue
		}
		filtered = append(filtered, ref)
	}

	if !modified {
		return false
	}

	if len(filtered) == 0 {
		unstructured.RemoveNestedField(obj.Object, "metadata", "ownerReferences")
	} else {
		_ = unstructured.SetNestedSlice(obj.Object, filtered, "metadata", "ownerReferences")
	}
	return true
}

func (c *OLMCleaner) stripOLMLabels(obj *unstructured.Unstructured) bool {
	labels := obj.GetLabels()
	if labels == nil {
		return false
	}

	modified := false
	cleaned := make(map[string]string, len(labels))
	for k, v := range labels {
		if strings.HasPrefix(k, "olm.") || strings.HasPrefix(k, "operators.coreos.com/") {
			modified = true
			continue
		}
		cleaned[k] = v
	}

	if modified {
		obj.SetLabels(cleaned)
	}
	return modified
}

// deleteSubscriptionForPackage deletes the Subscription for the given OLM
// package in namespace, if one exists. Returns the deleted Subscription's
// name, or "" if none was found. The object's own name is catalog-generated,
// so it's found by matching its spec.name field instead.
func (c *OLMCleaner) deleteSubscriptionForPackage(ctx context.Context, namespace, pkg string) (string, error) {
	subs, err := c.client.Resource(subscriptionGVR).Namespace(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return "", fmt.Errorf("listing subscriptions: %w", err)
	}

	for i := range subs.Items {
		sub := &subs.Items[i]
		name, found, err := unstructured.NestedString(sub.Object, "spec", "name")
		if err != nil || !found || name != pkg {
			continue
		}
		c.logger.Info("deleting OLM Subscription", "name", sub.GetName(), "package", pkg)
		if err := c.client.Resource(subscriptionGVR).Namespace(namespace).Delete(ctx, sub.GetName(), metav1.DeleteOptions{}); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return "", fmt.Errorf("deleting Subscription %s: %w", sub.GetName(), err)
		}
		return sub.GetName(), nil
	}
	return "", nil
}

// olmCopiedCSVLabel marks the copies OLM makes of a CSV installed for several
// namespaces in each target namespace. Deleting a copy does not uninstall the
// operator: OLM recreates it from the original CSV in its own namespace.
const olmCopiedCSVLabel = "olm.copiedFrom"

// deleteCSVForPackage deletes the ClusterServiceVersion for the given OLM
// package in namespace, if one exists. Copies of a CSV installed in another
// namespace are skipped. Returns the deleted CSV's name, or "" if none was found.
func (c *OLMCleaner) deleteCSVForPackage(ctx context.Context, namespace, pkg string) (string, error) {
	csvs, err := c.client.Resource(csvGVR).Namespace(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return "", fmt.Errorf("listing CSVs: %w", err)
	}

	for i := range csvs.Items {
		name := csvs.Items[i].GetName()
		if !isCSVForPackage(name, pkg) {
			continue
		}
		if from, copied := csvs.Items[i].GetLabels()[olmCopiedCSVLabel]; copied {
			c.logger.V(1).Info("skipping copied OLM CSV", "name", name, "copiedFrom", from)
			continue
		}
		c.logger.Info("deleting OLM CSV", "name", name)
		if err := c.client.Resource(csvGVR).Namespace(namespace).Delete(ctx, name, metav1.DeleteOptions{}); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return "", fmt.Errorf("deleting CSV %s: %w", name, err)
		}
		return name, nil
	}
	return "", nil
}

// isCSVForPackage reports whether csvName is the CSV for pkg, per OLM's
// "<package>.<version>" CSV naming convention (e.g. "dns-operator.v0.8.0"
// belongs to package "dns-operator").
func isCSVForPackage(csvName, pkg string) bool {
	return csvName == pkg || strings.HasPrefix(csvName, pkg+".")
}
