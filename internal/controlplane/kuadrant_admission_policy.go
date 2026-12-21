package controlplane

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/go-logr/logr"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/env"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

//+kubebuilder:rbac:groups=admissionregistration.k8s.io,resources=validatingadmissionpolicies;validatingadmissionpolicybindings,verbs=create
//+kubebuilder:rbac:groups=admissionregistration.k8s.io,resources=validatingadmissionpolicies;validatingadmissionpolicybindings,resourceNames=kuadrant-restrict-kuadrant-creation,verbs=get;update;delete

const (
	// KuadrantAdmissionPolicyName names both the ValidatingAdmissionPolicy and its binding.
	KuadrantAdmissionPolicyName = "kuadrant-restrict-kuadrant-creation"

	// EnvDisableKuadrantAdmissionPolicy turns the policy off when set to "true".
	// The operator then removes the policy and its binding.
	EnvDisableKuadrantAdmissionPolicy = "DISABLE_KUADRANT_ADMISSION_POLICY"

	kuadrantAdmissionPolicyResyncInterval = 5 * time.Minute
	kuadrantAdmissionPolicyRetryBackoff   = time.Second
)

// KuadrantAdmissionPolicyRunnable keeps a ValidatingAdmissionPolicy in place that
// only lets principals with cluster-wide permission to create Kuadrant resources
// create one. A namespace admin or editor who can create Kuadrant resources only
// through a RoleBinding (for example through ClusterRoles that OLM aggregates into
// admin and edit) is denied. Existing Kuadrant resources are not affected, and
// updates are not checked.
//
// OLM bundles cannot ship a ValidatingAdmissionPolicy, so the operator creates it
// at runtime and restores it if it is changed or deleted.
type KuadrantAdmissionPolicyRunnable struct {
	client   client.Client
	logger   logr.Logger
	interval time.Duration
	// retryBackoff is the first delay after a failed reconcile; it doubles on
	// each further failure, up to interval.
	retryBackoff time.Duration
	disabled     bool
}

func NewKuadrantAdmissionPolicyRunnable(c client.Client, logger logr.Logger) *KuadrantAdmissionPolicyRunnable {
	return &KuadrantAdmissionPolicyRunnable{
		client:       c,
		logger:       logger.WithName("kuadrant-admission-policy"),
		interval:     kuadrantAdmissionPolicyResyncInterval,
		retryBackoff: kuadrantAdmissionPolicyRetryBackoff,
		disabled:     strings.EqualFold(strings.TrimSpace(env.GetString(EnvDisableKuadrantAdmissionPolicy, "")), "true"),
	}
}

// Start reconciles every interval. After a failure it retries sooner, so a
// transient API error does not leave the policy missing for a whole interval.
func (r *KuadrantAdmissionPolicyRunnable) Start(ctx context.Context) error {
	backoff := r.retryBackoff
	for {
		delay := r.interval
		if err := r.reconcile(ctx); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			r.logger.Error(err, "failed to reconcile the Kuadrant admission policy, retrying", "after", backoff.String())
			delay = backoff
			backoff = min(backoff*2, r.interval)
		} else {
			backoff = r.retryBackoff
		}

		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
	}
}

func (r *KuadrantAdmissionPolicyRunnable) NeedLeaderElection() bool {
	return true
}

func (r *KuadrantAdmissionPolicyRunnable) reconcile(ctx context.Context) error {
	if r.disabled {
		return r.remove(ctx)
	}
	if err := ensureObject(ctx, r.client, r.logger, desiredKuadrantAdmissionPolicy(), &admissionregistrationv1.ValidatingAdmissionPolicy{}); err != nil {
		return err
	}
	return ensureObject(ctx, r.client, r.logger, desiredKuadrantAdmissionPolicyBinding(), &admissionregistrationv1.ValidatingAdmissionPolicyBinding{})
}

func (r *KuadrantAdmissionPolicyRunnable) remove(ctx context.Context) error {
	for _, obj := range []client.Object{
		&admissionregistrationv1.ValidatingAdmissionPolicyBinding{ObjectMeta: metav1.ObjectMeta{Name: KuadrantAdmissionPolicyName}},
		&admissionregistrationv1.ValidatingAdmissionPolicy{ObjectMeta: metav1.ObjectMeta{Name: KuadrantAdmissionPolicyName}},
	} {
		err := r.client.Delete(ctx, obj)
		if err == nil {
			r.logger.Info("removed Kuadrant admission policy object", "kind", fmt.Sprintf("%T", obj), "name", obj.GetName(), "reason", EnvDisableKuadrantAdmissionPolicy)
			continue
		}
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			continue
		}
		return fmt.Errorf("deleting %T %s: %w", obj, obj.GetName(), err)
	}
	return nil
}

// ensureObject creates desired if missing, or overwrites its spec and labels if
// they drifted. existing is an empty object of the same type, used for the read.
func ensureObject(ctx context.Context, c client.Client, logger logr.Logger, desired, existing client.Object) error {
	err := c.Get(ctx, client.ObjectKeyFromObject(desired), existing)
	if meta.IsNoMatchError(err) {
		logger.Info("ValidatingAdmissionPolicy API not available, Kuadrant creation is not restricted")
		return nil
	}
	if apierrors.IsNotFound(err) {
		if err := c.Create(ctx, desired); err != nil {
			return fmt.Errorf("creating %T %s: %w", desired, desired.GetName(), err)
		}
		logger.Info("created Kuadrant admission policy object", "kind", fmt.Sprintf("%T", desired), "name", desired.GetName())
		return nil
	}
	if err != nil {
		return fmt.Errorf("getting %T %s: %w", desired, desired.GetName(), err)
	}

	if !copySpecIfDrifted(desired, existing) {
		return nil
	}
	if err := c.Update(ctx, existing); err != nil {
		return fmt.Errorf("updating %T %s: %w", desired, desired.GetName(), err)
	}
	logger.Info("restored Kuadrant admission policy object", "kind", fmt.Sprintf("%T", desired), "name", desired.GetName())
	return nil
}

// copySpecIfDrifted copies the desired spec and labels onto existing and reports
// whether anything changed.
func copySpecIfDrifted(desired, existing client.Object) bool {
	changed := false
	for k, v := range desired.GetLabels() {
		if existing.GetLabels()[k] != v {
			labels := existing.GetLabels()
			if labels == nil {
				labels = map[string]string{}
			}
			labels[k] = v
			existing.SetLabels(labels)
			changed = true
		}
	}

	switch d := desired.(type) {
	case *admissionregistrationv1.ValidatingAdmissionPolicy:
		e := existing.(*admissionregistrationv1.ValidatingAdmissionPolicy)
		if !equality.Semantic.DeepEqual(d.Spec, e.Spec) {
			e.Spec = d.Spec
			changed = true
		}
	case *admissionregistrationv1.ValidatingAdmissionPolicyBinding:
		e := existing.(*admissionregistrationv1.ValidatingAdmissionPolicyBinding)
		if !equality.Semantic.DeepEqual(d.Spec, e.Spec) {
			e.Spec = d.Spec
			changed = true
		}
	}
	return changed
}

func kuadrantAdmissionPolicyLabels() map[string]string {
	return map[string]string{
		"app.kubernetes.io/managed-by": "kuadrant-operator",
		"app.kubernetes.io/part-of":    "kuadrant",
	}
}

// desiredKuadrantAdmissionPolicy sets every field the API server would default,
// so a policy that has not drifted compares equal and is not rewritten.
func desiredKuadrantAdmissionPolicy() *admissionregistrationv1.ValidatingAdmissionPolicy {
	allScopes := admissionregistrationv1.AllScopes
	equivalent := admissionregistrationv1.Equivalent
	return &admissionregistrationv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:   KuadrantAdmissionPolicyName,
			Labels: kuadrantAdmissionPolicyLabels(),
		},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicySpec{
			FailurePolicy: ptr.To(admissionregistrationv1.Fail),
			MatchConstraints: &admissionregistrationv1.MatchResources{
				NamespaceSelector: &metav1.LabelSelector{},
				ObjectSelector:    &metav1.LabelSelector{},
				MatchPolicy:       &equivalent,
				ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
					RuleWithOperations: admissionregistrationv1.RuleWithOperations{
						Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
						Rule: admissionregistrationv1.Rule{
							APIGroups:   []string{"kuadrant.io"},
							APIVersions: []string{"*"},
							Resources:   []string{"kuadrants"},
							Scope:       &allScopes,
						},
					},
				}},
			},
			Validations: []admissionregistrationv1.Validation{{
				// no namespace on the check: only a ClusterRoleBinding can grant
				// it, a RoleBinding in the request's namespace cannot
				Expression: "authorizer.group('kuadrant.io').resource('kuadrants').check('create').allowed()",
				Message:    "creating a Kuadrant resource requires permission to create Kuadrant resources in all namespaces",
			}},
		},
	}
}

func desiredKuadrantAdmissionPolicyBinding() *admissionregistrationv1.ValidatingAdmissionPolicyBinding {
	return &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:   KuadrantAdmissionPolicyName,
			Labels: kuadrantAdmissionPolicyLabels(),
		},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{
			PolicyName:        KuadrantAdmissionPolicyName,
			ValidationActions: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
		},
	}
}
