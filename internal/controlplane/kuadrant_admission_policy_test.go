//go:build unit

package controlplane

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func admissionPolicyClientBuilder(t *testing.T) *fake.ClientBuilder {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := admissionregistrationv1.AddToScheme(scheme); err != nil {
		t.Fatalf("adding scheme: %v", err)
	}
	return fake.NewClientBuilder().WithScheme(scheme)
}

func admissionPolicyRunnable(c client.Client, disabled bool) *KuadrantAdmissionPolicyRunnable {
	return &KuadrantAdmissionPolicyRunnable{client: c, logger: logr.Discard(), disabled: disabled}
}

func getAdmissionPolicy(t *testing.T, c client.Client) (*admissionregistrationv1.ValidatingAdmissionPolicy, *admissionregistrationv1.ValidatingAdmissionPolicyBinding) {
	t.Helper()
	key := client.ObjectKey{Name: KuadrantAdmissionPolicyName}
	policy := &admissionregistrationv1.ValidatingAdmissionPolicy{}
	if err := c.Get(context.Background(), key, policy); err != nil {
		t.Fatalf("getting policy: %v", err)
	}
	binding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}
	if err := c.Get(context.Background(), key, binding); err != nil {
		t.Fatalf("getting binding: %v", err)
	}
	return policy, binding
}

func TestKuadrantAdmissionPolicy_CreatesPolicyAndBinding(t *testing.T) {
	c := admissionPolicyClientBuilder(t).Build()

	if err := admissionPolicyRunnable(c, false).reconcile(context.Background()); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	policy, binding := getAdmissionPolicy(t, c)
	rules := policy.Spec.MatchConstraints.ResourceRules
	if len(rules) != 1 || rules[0].Resources[0] != "kuadrants" || rules[0].APIGroups[0] != "kuadrant.io" {
		t.Fatalf("policy does not match Kuadrant resources: %+v", rules)
	}
	if ops := rules[0].Operations; len(ops) != 1 || ops[0] != admissionregistrationv1.Create {
		t.Fatalf("policy must only match CREATE, got %v", ops)
	}
	if got := policy.Spec.Validations[0].Expression; got != "authorizer.group('kuadrant.io').resource('kuadrants').check('create').allowed()" {
		t.Fatalf("unexpected expression %q", got)
	}
	if binding.Spec.PolicyName != KuadrantAdmissionPolicyName || len(binding.Spec.ValidationActions) != 1 || binding.Spec.ValidationActions[0] != admissionregistrationv1.Deny {
		t.Fatalf("unexpected binding spec: %+v", binding.Spec)
	}
}

func TestKuadrantAdmissionPolicy_NoUpdateWhenUnchanged(t *testing.T) {
	updates := 0
	c := admissionPolicyClientBuilder(t).WithInterceptorFuncs(interceptor.Funcs{
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			updates++
			return c.Update(ctx, obj, opts...)
		},
	}).Build()
	r := admissionPolicyRunnable(c, false)

	for range 3 {
		if err := r.reconcile(context.Background()); err != nil {
			t.Fatalf("reconcile: %v", err)
		}
	}
	if updates != 0 {
		t.Fatalf("expected no updates for an unchanged policy, got %d", updates)
	}
}

func TestKuadrantAdmissionPolicy_RestoresDrift(t *testing.T) {
	weakened := desiredKuadrantAdmissionPolicy()
	weakened.Spec.Validations[0].Expression = "true"
	weakened.Labels = nil
	audit := desiredKuadrantAdmissionPolicyBinding()
	audit.Spec.ValidationActions = []admissionregistrationv1.ValidationAction{admissionregistrationv1.Audit}
	c := admissionPolicyClientBuilder(t).WithObjects(weakened, audit).Build()

	if err := admissionPolicyRunnable(c, false).reconcile(context.Background()); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	policy, binding := getAdmissionPolicy(t, c)
	if policy.Spec.Validations[0].Expression != desiredKuadrantAdmissionPolicy().Spec.Validations[0].Expression {
		t.Fatalf("policy expression not restored: %q", policy.Spec.Validations[0].Expression)
	}
	if policy.Labels["app.kubernetes.io/managed-by"] != "kuadrant-operator" {
		t.Fatalf("policy labels not restored: %v", policy.Labels)
	}
	if binding.Spec.ValidationActions[0] != admissionregistrationv1.Deny {
		t.Fatalf("binding actions not restored: %v", binding.Spec.ValidationActions)
	}
}

func TestKuadrantAdmissionPolicy_RecreatesDeletedBinding(t *testing.T) {
	c := admissionPolicyClientBuilder(t).Build()
	r := admissionPolicyRunnable(c, false)
	if err := r.reconcile(context.Background()); err != nil {
		t.Fatalf("first reconcile: %v", err)
	}

	binding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}
	binding.SetName(KuadrantAdmissionPolicyName)
	if err := c.Delete(context.Background(), binding); err != nil {
		t.Fatalf("deleting binding: %v", err)
	}

	if err := r.reconcile(context.Background()); err != nil {
		t.Fatalf("reconcile after deletion: %v", err)
	}
	getAdmissionPolicy(t, c)
}

func TestKuadrantAdmissionPolicy_DisabledRemovesPolicyAndBinding(t *testing.T) {
	tests := []struct {
		name string
		objs []client.Object
	}{
		{name: "both present", objs: []client.Object{desiredKuadrantAdmissionPolicy(), desiredKuadrantAdmissionPolicyBinding()}},
		{name: "none present"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := admissionPolicyClientBuilder(t).WithObjects(tt.objs...).Build()

			if err := admissionPolicyRunnable(c, true).reconcile(context.Background()); err != nil {
				t.Fatalf("reconcile: %v", err)
			}

			key := client.ObjectKey{Name: KuadrantAdmissionPolicyName}
			if err := c.Get(context.Background(), key, &admissionregistrationv1.ValidatingAdmissionPolicy{}); !apierrors.IsNotFound(err) {
				t.Fatalf("expected policy to be gone, got %v", err)
			}
			if err := c.Get(context.Background(), key, &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}); !apierrors.IsNotFound(err) {
				t.Fatalf("expected binding to be gone, got %v", err)
			}
		})
	}
}

func TestKuadrantAdmissionPolicy_APINotAvailable(t *testing.T) {
	noMatch := &meta.NoKindMatchError{GroupKind: schema.GroupKind{Group: "admissionregistration.k8s.io", Kind: "ValidatingAdmissionPolicy"}}
	creates := 0
	c := admissionPolicyClientBuilder(t).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return noMatch
		},
		Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
			creates++
			return noMatch
		},
	}).Build()

	if err := admissionPolicyRunnable(c, false).reconcile(context.Background()); err != nil {
		t.Fatalf("expected no error when the API is not available, got %v", err)
	}
	if creates != 0 {
		t.Fatalf("expected no create attempts, got %d", creates)
	}
}

func TestKuadrantAdmissionPolicy_GetErrorIsReturned(t *testing.T) {
	boom := errors.New("boom")
	c := admissionPolicyClientBuilder(t).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return boom
		},
	}).Build()

	if err := admissionPolicyRunnable(c, false).reconcile(context.Background()); !errors.Is(err, boom) {
		t.Fatalf("expected the get error, got %v", err)
	}
}

func TestNewKuadrantAdmissionPolicyRunnable_DisableEnv(t *testing.T) {
	tests := []struct {
		value    string
		disabled bool
	}{
		{"", false},
		{"false", false},
		{"true", true},
		{" TRUE ", true},
		{"yes", false},
	}
	for _, tt := range tests {
		t.Run(tt.value, func(t *testing.T) {
			t.Setenv(EnvDisableKuadrantAdmissionPolicy, tt.value)
			r := NewKuadrantAdmissionPolicyRunnable(nil, logr.Discard())
			if r.disabled != tt.disabled {
				t.Fatalf("value %q: disabled = %v, want %v", tt.value, r.disabled, tt.disabled)
			}
		})
	}
}

func TestKuadrantAdmissionPolicy_StartRetriesAfterFailure(t *testing.T) {
	// only the runnable's client fails; the test polls through the base client,
	// so the polling cannot use up the simulated failures
	var failures atomic.Int32
	c := admissionPolicyClientBuilder(t).Build()
	failing := interceptor.NewClient(c, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if failures.Add(1) <= 2 {
				return errors.New("transient")
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	r := &KuadrantAdmissionPolicyRunnable{client: failing, logger: logr.Discard(), interval: time.Hour, retryBackoff: time.Millisecond}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = r.Start(ctx)
	}()

	deadline := time.Now().Add(5 * time.Second)
	for {
		err := c.Get(context.Background(), client.ObjectKey{Name: KuadrantAdmissionPolicyName}, &admissionregistrationv1.ValidatingAdmissionPolicyBinding{})
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatalf("policy not created after transient failures: %v", err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Start did not return after the context was cancelled")
	}
	if got := failures.Load(); got < 3 {
		t.Fatalf("expected the runnable to get past 2 failed reads, got %d reads", got)
	}
}
