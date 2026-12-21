// OLM migration cleanup, like olm_cleanup.go — remove with it.

package controlplane

import (
	"context"
	"errors"
	"fmt"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
)

// OLMv0 creates "<crd>-<version>-admin|edit|view" ClusterRoles for every CRD
// that a CSV declares as owned. They are owned by the CRD, not the CSV, and
// carry the aggregate-to-admin/edit/view labels while OLMv0 role aggregation
// is enabled. Their rules are therefore part of the default admin and edit
// ClusterRoles, which namespace administrators and editors hold.
//
// After the migration off the pre-consolidation install, the authorino-operator
// and dns-operator CRDs stay but no CSV owns them anymore, so OLM never
// reconciles these ClusterRoles again: they keep granting every namespace
// administrator and editor full access to Authorino, AuthConfig, DNSRecord and
// DNSHealthCheckProbe resources, which are control-plane resources. They are
// deleted here.
//
// The list is fixed so that the operator only needs RBAC for these names. It
// covers the versions that the authorino-operator and dns-operator CSVs
// declared for these CRDs. The "<crd>-<version>-crdview" ClusterRoles only
// grant get on the CRD itself and are left alone.

//+kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=clusterroles,resourceNames=authorinos.operator.authorino.kuadrant.io-v1beta1-admin;authorinos.operator.authorino.kuadrant.io-v1beta1-edit;authorinos.operator.authorino.kuadrant.io-v1beta1-view;authconfigs.authorino.kuadrant.io-v1beta1-admin;authconfigs.authorino.kuadrant.io-v1beta1-edit;authconfigs.authorino.kuadrant.io-v1beta1-view;authconfigs.authorino.kuadrant.io-v1beta2-admin;authconfigs.authorino.kuadrant.io-v1beta2-edit;authconfigs.authorino.kuadrant.io-v1beta2-view;authconfigs.authorino.kuadrant.io-v1beta3-admin;authconfigs.authorino.kuadrant.io-v1beta3-edit;authconfigs.authorino.kuadrant.io-v1beta3-view;dnsrecords.kuadrant.io-v1alpha1-admin;dnsrecords.kuadrant.io-v1alpha1-edit;dnsrecords.kuadrant.io-v1alpha1-view;dnshealthcheckprobes.kuadrant.io-v1alpha1-admin;dnshealthcheckprobes.kuadrant.io-v1alpha1-edit;dnshealthcheckprobes.kuadrant.io-v1alpha1-view,verbs=get;delete

// Listing CSVs in every namespace tells a live OLM install of these CRDs,
// anywhere in the cluster, from a retired one.
//+kubebuilder:rbac:groups=operators.coreos.com,resources=clusterserviceversions,verbs=list

var clusterRoleGVR = schema.GroupVersionResource{
	Group:    "rbac.authorization.k8s.io",
	Version:  "v1",
	Resource: "clusterroles",
}

// staleOLMCRDVersions lists, per CRD, the versions a pre-consolidation CSV
// declared it with. Keep in sync with the kubebuilder RBAC marker above.
var staleOLMCRDVersions = []struct {
	pkg      string
	crd      string
	versions []string
}{
	{"authorino-operator", "authorinos.operator.authorino.kuadrant.io", []string{"v1beta1"}},
	{"authorino-operator", "authconfigs.authorino.kuadrant.io", []string{"v1beta1", "v1beta2", "v1beta3"}},
	{"dns-operator", "dnsrecords.kuadrant.io", []string{"v1alpha1"}},
	{"dns-operator", "dnshealthcheckprobes.kuadrant.io", []string{"v1alpha1"}},
}

var olmPerCRDClusterRoleSuffixes = []string{"admin", "edit", "view"}

// staleOLMClusterRoleNames returns the names of the ClusterRoles that OLMv0
// may have generated for crd.
func staleOLMClusterRoleNames(crd string, versions []string) []string {
	names := make([]string, 0, len(versions)*len(olmPerCRDClusterRoleSuffixes))
	for _, version := range versions {
		for _, suffix := range olmPerCRDClusterRoleSuffixes {
			names = append(names, fmt.Sprintf("%s-%s-%s", crd, version, suffix))
		}
	}
	return names
}

// liveOLMOwnedCRDVersions returns, per CRD, the versions that an original
// (not copied) CSV owns, in any namespace, unless the CSV is being deleted.
// OLM keeps the per-CRD ClusterRoles of those versions, so they are not stale.
// Without OLM, no CSV owns anything.
func (c *OLMCleaner) liveOLMOwnedCRDVersions(ctx context.Context) (map[string]map[string]bool, error) {
	owned := map[string]map[string]bool{}
	csvs, err := c.client.Resource(csvGVR).List(ctx, metav1.ListOptions{LabelSelector: "!" + olmCopiedCSVLabel})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return owned, nil
		}
		return nil, fmt.Errorf("listing CSVs: %w", err)
	}
	for i := range csvs.Items {
		csv := &csvs.Items[i]
		if _, copied := csv.GetLabels()[olmCopiedCSVLabel]; copied || csv.GetDeletionTimestamp() != nil {
			continue
		}
		crds, _, _ := unstructured.NestedSlice(csv.Object, "spec", "customresourcedefinitions", "owned")
		for _, item := range crds {
			crd, ok := item.(map[string]interface{})
			if !ok {
				continue
			}
			name, _ := crd["name"].(string)
			version, _ := crd["version"].(string)
			if name == "" || version == "" {
				continue
			}
			if owned[name] == nil {
				owned[name] = map[string]bool{}
			}
			owned[name][version] = true
		}
	}
	return owned, nil
}

// removeStaleOLMClusterRoles deletes the OLM-generated per-CRD ClusterRoles of
// the authorino-operator and dns-operator CRDs. The ClusterRoles of a CRD
// version that a live CSV still owns, in any namespace, are kept (see
// liveOLMOwnedCRDVersions); this is checked on every start-up, so a CSV whose
// deletion failed keeps them too. It returns the names of the deleted
// ClusterRoles. A failure on one ClusterRole or CRD does not stop the others
// from being removed; the errors are joined. If the CSVs cannot be listed,
// nothing is deleted.
func (c *OLMCleaner) removeStaleOLMClusterRoles(ctx context.Context) ([]string, error) {
	liveOwned, err := c.liveOLMOwnedCRDVersions(ctx)
	if err != nil {
		return nil, err
	}

	var deleted []string
	var errs []error
	for _, entry := range staleOLMCRDVersions {
		var versions []string
		for _, version := range entry.versions {
			if liveOwned[entry.crd][version] {
				c.logger.V(1).Info("CRD version still owned by a live OLM CSV, keeping its ClusterRoles", "crd", entry.crd, "version", version)
				continue
			}
			versions = append(versions, version)
		}
		if len(versions) == 0 {
			continue
		}

		crd, err := c.client.Resource(crdGVR).Get(ctx, entry.crd, metav1.GetOptions{})
		if err != nil {
			if apierrors.IsNotFound(err) {
				// Without the CRD, its ClusterRoles grant nothing, and they are
				// garbage-collected with it.
				continue
			}
			errs = append(errs, fmt.Errorf("getting CRD %s: %w", entry.crd, err))
			continue
		}

		for _, name := range staleOLMClusterRoleNames(entry.crd, versions) {
			removed, err := c.deleteOLMGeneratedClusterRole(ctx, name, crd)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			if removed {
				deleted = append(deleted, name)
			}
		}
	}
	return deleted, errors.Join(errs...)
}

// deleteOLMGeneratedClusterRole deletes the ClusterRole name if OLM generated
// it for crd: it carries the olm.managed label and crd as an owner.
func (c *OLMCleaner) deleteOLMGeneratedClusterRole(ctx context.Context, name string, crd *unstructured.Unstructured) (bool, error) {
	role, err := c.client.Resource(clusterRoleGVR).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("getting ClusterRole %s: %w", name, err)
	}
	if role.GetLabels()["olm.managed"] != "true" || !isOwnedBy(role, crd) {
		c.logger.Info("not deleting ClusterRole that OLM did not generate", "name", name)
		return false, nil
	}

	c.logger.Info("deleting stale OLM ClusterRole", "name", name, "crd", crd.GetName())
	err = c.client.Resource(clusterRoleGVR).Delete(ctx, name, metav1.DeleteOptions{
		Preconditions: &metav1.Preconditions{UID: ptr.To(role.GetUID())},
	})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("deleting ClusterRole %s: %w", name, err)
	}
	return true, nil
}

// isOwnedBy reports whether obj has owner, a CRD, as an owner. OLM writes the
// owner kind in lower case ("customresourcedefinition").
func isOwnedBy(obj, owner *unstructured.Unstructured) bool {
	for _, ref := range obj.GetOwnerReferences() {
		if strings.EqualFold(ref.Kind, "CustomResourceDefinition") && ref.Name == owner.GetName() && (ref.UID == "" || owner.GetUID() == "" || ref.UID == owner.GetUID()) {
			return true
		}
	}
	return false
}
