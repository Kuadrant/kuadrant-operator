//go:build unit

package extension

import (
	"context"
	"testing"

	"github.com/go-logr/logr"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	kuadrantv1beta1 "github.com/kuadrant/kuadrant-operator/api/v1beta1"
)

func TestTriggerReconciliationOnlyAnnotatesHonouredKuadrant(t *testing.T) {
	s := runtime.NewScheme()
	if err := kuadrantv1beta1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	newKuadrant := func(namespace string) *kuadrantv1beta1.Kuadrant {
		return &kuadrantv1beta1.Kuadrant{
			TypeMeta:   metav1.TypeMeta{Kind: "Kuadrant", APIVersion: kuadrantv1beta1.GroupVersion.String()},
			ObjectMeta: metav1.ObjectMeta{Name: "kuadrant", Namespace: namespace},
		}
	}
	// "a-tenant" sorts first, so it is listed before the trusted CR.
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(s,
		map[schema.GroupVersionResource]string{kuadrantv1beta1.KuadrantsResource: "KuadrantList"},
		newKuadrant("a-tenant"), newKuadrant("kuadrant-system"))

	m := &Manager{logger: logr.Discard(), client: client}
	m.SetKuadrantFilter(func(namespace string) bool { return namespace == "kuadrant-system" })

	if err := m.TriggerReconciliation("mutator registered for policy other-team/secret-policy"); err != nil {
		t.Fatalf("TriggerReconciliation() error = %v", err)
	}

	annotations := func(namespace string) map[string]string {
		obj, err := client.Resource(kuadrantv1beta1.KuadrantsResource).Namespace(namespace).Get(context.Background(), "kuadrant", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return obj.GetAnnotations()
	}
	if got := annotations("kuadrant-system")[TriggerReasonAnnotation]; got == "" {
		t.Error("expected the trusted Kuadrant CR to be annotated")
	}
	if got := annotations("a-tenant"); len(got) != 0 {
		t.Errorf("the untrusted Kuadrant CR must not be annotated, got %v", got)
	}

	// Only untrusted CRs: nothing is annotated and the caller is told.
	m.SetKuadrantFilter(func(string) bool { return false })
	if err := m.TriggerReconciliation("reason"); err == nil {
		t.Error("expected an error when no honoured Kuadrant CR exists")
	}
}
