package controlplane

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/kuadrant/policy-machinery/controller"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
)

const (
	// EnvKuadrantNamespace pins the namespace whose Kuadrant CR the operator honours.
	EnvKuadrantNamespace = "KUADRANT_NAMESPACE"

	// TrustedKuadrantNamespaceConfigMapName is the ConfigMap, in the operator
	// namespace, that records the trusted namespace when EnvKuadrantNamespace is unset.
	TrustedKuadrantNamespaceConfigMapName = "kuadrant-trusted-namespace"

	// TrustedKuadrantNamespaceConfigMapKey is the ConfigMap data key holding the namespace.
	TrustedKuadrantNamespaceConfigMapKey = "namespace"

	// authorinoClusterWideNamespacesEnvVar restricts the namespaces in which
	// authorino-operator honours spec.clusterWide: true, besides its own.
	authorinoClusterWideNamespacesEnvVar = "CLUSTER_WIDE_NAMESPACES"
)

// ConfiguredTrustedKuadrantNamespace returns the namespace set in EnvKuadrantNamespace, if any.
func ConfiguredTrustedKuadrantNamespace() string {
	return strings.TrimSpace(os.Getenv(EnvKuadrantNamespace))
}

// ReadTrustedKuadrantNamespace returns the namespace recorded in the
// TrustedKuadrantNamespaceConfigMapName ConfigMap in operatorNamespace.
// found is false if the ConfigMap does not exist or holds no namespace (the
// entry is missing or empty), in which case a namespace is recorded again.
func ReadTrustedKuadrantNamespace(ctx context.Context, client dynamic.Interface, operatorNamespace string) (namespace string, found bool, err error) {
	obj, err := client.Resource(controller.ConfigMapsResource).Namespace(operatorNamespace).Get(ctx, TrustedKuadrantNamespaceConfigMapName, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("failed to read ConfigMap %s/%s: %w", operatorNamespace, TrustedKuadrantNamespaceConfigMapName, err)
	}
	ns := TrustedKuadrantNamespaceFromConfigMap(obj)
	return ns, ns != "", nil
}

// TrustedKuadrantNamespaceFromConfigMap returns the namespace recorded in the
// TrustedKuadrantNamespaceConfigMapName ConfigMap obj, or "" if none is.
func TrustedKuadrantNamespaceFromConfigMap(obj *unstructured.Unstructured) string {
	ns, _, _ := unstructured.NestedString(obj.Object, "data", TrustedKuadrantNamespaceConfigMapKey)
	return strings.TrimSpace(ns)
}

// trustedKuadrantNamespace returns the namespace whose Kuadrant CR the
// operator honours, or "" if it is not known yet (no Kuadrant CR has been
// created and EnvKuadrantNamespace is unset).
func (d *Deployer) trustedKuadrantNamespace(ctx context.Context) (string, error) {
	if ns := ConfiguredTrustedKuadrantNamespace(); ns != "" {
		return ns, nil
	}
	ns, _, err := ReadTrustedKuadrantNamespace(ctx, d.client, d.namespace)
	return ns, err
}

// patchTrustedNamespace sets component.TrustedNamespaceEnvVar, if any, on the
// component's Deployment in resources to the trusted Kuadrant namespace. While
// that namespace is unknown the variable is left out, which for
// authorino-operator keeps the previous behaviour of allowing every namespace.
func (d *Deployer) patchTrustedNamespace(ctx context.Context, component Component, resources []*unstructured.Unstructured) error {
	if component.TrustedNamespaceEnvVar == "" {
		return nil
	}
	namespace, err := d.trustedKuadrantNamespace(ctx)
	if err != nil {
		return fmt.Errorf("resolving the trusted Kuadrant namespace for %s: %w", component.Name, err)
	}
	if err := PatchContainerEnvVars(resources, component.DeploymentName, map[string]string{component.TrustedNamespaceEnvVar: namespace}); err != nil {
		return fmt.Errorf("patching %s for %s: %w", component.TrustedNamespaceEnvVar, component.Name, err)
	}
	return nil
}
