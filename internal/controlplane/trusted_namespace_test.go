//go:build unit

package controlplane

import (
	"context"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"
)

const testOperatorNamespace = "kuadrant-operators"

func trustedNamespaceConfigMap(namespace, value string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata": map[string]any{
			"name":      TrustedKuadrantNamespaceConfigMapName,
			"namespace": namespace,
		},
		"data": map[string]any{TrustedKuadrantNamespaceConfigMapKey: value},
	}}
}

func authorinoOperatorDeployment(env ...any) *unstructured.Unstructured {
	container := map[string]any{"name": "manager", "image": "quay.io/kuadrant/authorino-operator:latest"}
	if len(env) > 0 {
		container["env"] = env
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1",
		"kind":       "Deployment",
		"metadata":   map[string]any{"name": "authorino-operator", "namespace": testOperatorNamespace},
		"spec": map[string]any{"template": map[string]any{"spec": map[string]any{
			"containers": []any{container},
		}}},
	}}
}

func containerEnv(t *testing.T, deployment *unstructured.Unstructured) map[string]string {
	t.Helper()
	containers, _, err := unstructured.NestedSlice(deployment.Object, "spec", "template", "spec", "containers")
	if err != nil || len(containers) == 0 {
		t.Fatalf("reading containers: %v", err)
	}
	env, _, err := unstructured.NestedSlice(containers[0].(map[string]any), "env")
	if err != nil {
		t.Fatalf("reading env: %v", err)
	}
	result := make(map[string]string, len(env))
	for _, e := range env {
		entry := e.(map[string]any)
		value, _ := entry["value"].(string)
		result[entry["name"].(string)] = value
	}
	return result
}

func authorinoOperatorComponent(t *testing.T) Component {
	t.Helper()
	component, ok := (&Deployer{components: allComponents()}).ComponentByName("authorino-operator")
	if !ok {
		t.Fatal("authorino-operator component not registered")
	}
	return component
}

func TestAuthorinoOperatorComponentTrustsKuadrantNamespace(t *testing.T) {
	if got := authorinoOperatorComponent(t).TrustedNamespaceEnvVar; got != "CLUSTER_WIDE_NAMESPACES" {
		t.Fatalf("TrustedNamespaceEnvVar = %q, want CLUSTER_WIDE_NAMESPACES", got)
	}
	for _, c := range allComponents() {
		if c.Name != "authorino-operator" && c.TrustedNamespaceEnvVar != "" {
			t.Errorf("component %s unexpectedly sets TrustedNamespaceEnvVar %q", c.Name, c.TrustedNamespaceEnvVar)
		}
	}
}

func TestDeployerTrustedKuadrantNamespace(t *testing.T) {
	tests := []struct {
		name    string
		env     string
		objects []runtime.Object
		want    string
		wantErr bool
	}{
		{
			name: "unknown until a namespace is recorded",
			want: "",
		},
		{
			name:    "recorded in the ConfigMap",
			objects: []runtime.Object{trustedNamespaceConfigMap(testOperatorNamespace, "kuadrant-system")},
			want:    "kuadrant-system",
		},
		{
			name:    "environment variable takes precedence over the ConfigMap",
			env:     "platform",
			objects: []runtime.Object{trustedNamespaceConfigMap(testOperatorNamespace, "kuadrant-system")},
			want:    "platform",
		},
		{
			name:    "ConfigMap in another namespace is ignored",
			objects: []runtime.Object{trustedNamespaceConfigMap("tenant", "tenant")},
			want:    "",
		},
		{
			name:    "empty ConfigMap entry is not a recorded namespace",
			objects: []runtime.Object{trustedNamespaceConfigMap(testOperatorNamespace, " ")},
			want:    "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(EnvKuadrantNamespace, tt.env)
			d := &Deployer{
				client:    dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), tt.objects...),
				namespace: testOperatorNamespace,
			}
			got, err := d.trustedKuadrantNamespace(context.Background())
			if (err != nil) != tt.wantErr {
				t.Fatalf("error = %v, wantErr %v", err, tt.wantErr)
			}
			if got != tt.want {
				t.Fatalf("namespace = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestDeployerPatchTrustedNamespace(t *testing.T) {
	t.Run("sets CLUSTER_WIDE_NAMESPACES to the trusted namespace", func(t *testing.T) {
		t.Setenv(EnvKuadrantNamespace, "")
		d := &Deployer{
			client:    dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), trustedNamespaceConfigMap(testOperatorNamespace, "kuadrant-system")),
			namespace: testOperatorNamespace,
		}
		deployment := authorinoOperatorDeployment(map[string]any{"name": "RELATED_IMAGE_AUTHORINO", "value": "quay.io/kuadrant/authorino:latest"})
		if err := d.patchTrustedNamespace(context.Background(), authorinoOperatorComponent(t), []*unstructured.Unstructured{deployment}); err != nil {
			t.Fatalf("patchTrustedNamespace: %v", err)
		}
		env := containerEnv(t, deployment)
		if env["CLUSTER_WIDE_NAMESPACES"] != "kuadrant-system" {
			t.Errorf("CLUSTER_WIDE_NAMESPACES = %q, want kuadrant-system", env["CLUSTER_WIDE_NAMESPACES"])
		}
		if env["RELATED_IMAGE_AUTHORINO"] != "quay.io/kuadrant/authorino:latest" {
			t.Errorf("RELATED_IMAGE_AUTHORINO changed to %q", env["RELATED_IMAGE_AUTHORINO"])
		}
	})

	t.Run("leaves CLUSTER_WIDE_NAMESPACES unset while the trusted namespace is unknown", func(t *testing.T) {
		t.Setenv(EnvKuadrantNamespace, "")
		d := &Deployer{
			client:    dynamicfake.NewSimpleDynamicClient(runtime.NewScheme()),
			namespace: testOperatorNamespace,
		}
		deployment := authorinoOperatorDeployment()
		if err := d.patchTrustedNamespace(context.Background(), authorinoOperatorComponent(t), []*unstructured.Unstructured{deployment}); err != nil {
			t.Fatalf("patchTrustedNamespace: %v", err)
		}
		if _, set := containerEnv(t, deployment)["CLUSTER_WIDE_NAMESPACES"]; set {
			t.Error("CLUSTER_WIDE_NAMESPACES set although the trusted namespace is unknown")
		}
	})

	t.Run("leaves CLUSTER_WIDE_NAMESPACES unset if the ConfigMap entry is empty", func(t *testing.T) {
		t.Setenv(EnvKuadrantNamespace, "")
		d := &Deployer{
			client:    dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), trustedNamespaceConfigMap(testOperatorNamespace, "")),
			namespace: testOperatorNamespace,
		}
		deployment := authorinoOperatorDeployment()
		if err := d.patchTrustedNamespace(context.Background(), authorinoOperatorComponent(t), []*unstructured.Unstructured{deployment}); err != nil {
			t.Fatalf("patchTrustedNamespace: %v", err)
		}
		if _, set := containerEnv(t, deployment)["CLUSTER_WIDE_NAMESPACES"]; set {
			t.Error("CLUSTER_WIDE_NAMESPACES set from an empty ConfigMap entry")
		}
	})

	t.Run("ignores components without TrustedNamespaceEnvVar", func(t *testing.T) {
		d := &Deployer{namespace: testOperatorNamespace} // no client: must not be used
		if err := d.patchTrustedNamespace(context.Background(), Component{Name: "other", DeploymentName: "authorino-operator"}, []*unstructured.Unstructured{authorinoOperatorDeployment()}); err != nil {
			t.Fatalf("patchTrustedNamespace: %v", err)
		}
	})
}

func TestTrustedNamespaceConfigMapPredicate(t *testing.T) {
	r := &Reconciler{deployer: &Deployer{namespace: testOperatorNamespace}}
	p := r.trustedNamespaceConfigMapPredicate()

	tests := []struct {
		name      string
		namespace string
		cmName    string
		want      bool
	}{
		{"trusted namespace ConfigMap", testOperatorNamespace, TrustedKuadrantNamespaceConfigMapName, true},
		{"same name in another namespace", "tenant", TrustedKuadrantNamespaceConfigMapName, false},
		{"other ConfigMap in the operator namespace", testOperatorNamespace, "other", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			obj := trustedNamespaceConfigMap(tt.namespace, "kuadrant-system")
			obj.SetName(tt.cmName)
			if got := p.Create(event.CreateEvent{Object: obj}); got != tt.want {
				t.Fatalf("predicate = %v, want %v", got, tt.want)
			}
		})
	}
}
