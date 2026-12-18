package controllers

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync"

	authorinov1beta3 "github.com/kuadrant/authorino/api/v1beta3"
	"github.com/kuadrant/policy-machinery/controller"
	"github.com/kuadrant/policy-machinery/machinery"
	"github.com/samber/lo"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"

	kuadrantv1 "github.com/kuadrant/kuadrant-operator/api/v1"
	kuadrantv1beta1 "github.com/kuadrant/kuadrant-operator/api/v1beta1"
	kuadrantauthorino "github.com/kuadrant/kuadrant-operator/internal/authorino"
	extensionmanager "github.com/kuadrant/kuadrant-operator/internal/extension"
	kuadrantpolicymachinery "github.com/kuadrant/kuadrant-operator/internal/policymachinery"
	"github.com/kuadrant/kuadrant-operator/internal/utils"
)

//+kubebuilder:rbac:groups=authorino.kuadrant.io,resources=authconfigs,verbs=get;list;watch;create;update;patch;delete

const AuthConfigsReconcilerName = "AuthConfigsReconciler"

type AuthConfigsReconciler struct {
	client *dynamic.DynamicClient
}

// AuthConfigsReconciler subscribes to events with potential to change Authorino AuthConfig custom resources
func (r *AuthConfigsReconciler) Subscription() controller.Subscription {
	return controller.Subscription{
		ReconcileFunc: r.Reconcile,
		Events: []controller.ResourceEventMatcher{
			{Kind: &kuadrantv1beta1.KuadrantGroupKind},
			{Kind: &machinery.GatewayClassGroupKind},
			{Kind: &machinery.GatewayGroupKind},
			{Kind: &machinery.HTTPRouteGroupKind},
			{Kind: &machinery.GRPCRouteGroupKind},
			{Kind: &kuadrantv1.AuthPolicyGroupKind},
			{Kind: &kuadrantauthorino.AuthConfigGroupKind},
		},
	}
}

func (r *AuthConfigsReconciler) Reconcile(ctx context.Context, _ []controller.ResourceEvent, topology *machinery.Topology, _ error, state *sync.Map) error {
	logger := controller.LoggerFromContext(ctx).WithName("AuthConfigsReconciler").WithValues("context", ctx)

	authorino := GetAuthorinoFromTopology(topology, state)
	if authorino == nil {
		logger.V(1).Info("authorino resource not found in the topology")
		return nil
	}
	authConfigsNamespace := authorino.GetNamespace()

	kuadrantCR := GetKuadrantFromTopology(topology, state)
	if kuadrantCR == nil {
		logger.V(1).Info("kuadrant resource not found in the topology")
		return nil
	}

	effectivePolicies, ok := state.Load(StateEffectiveAuthPolicies)
	if !ok {
		logger.Error(ErrMissingStateEffectiveAuthPolicies, "failed to reconcile authconfig objects")
		return nil
	}
	effectivePoliciesMap := effectivePolicies.(EffectiveAuthPolicies)

	logger.V(1).Info("reconciling authconfig objects", "effectivePolicies", len(effectivePoliciesMap))
	defer logger.V(1).Info("finished reconciling authconfig objects")

	errorRegistry := GetOrCreateErrorRegistry(state)

	desiredAuthConfigs := make(map[k8stypes.NamespacedName]struct{})
	modifiedAuthConfigs := []string{}

	kuadrantCROwnerReference := kuadrantCR.BuildOwnerReference()

	for pathID, effectivePolicy := range effectivePoliciesMap {
		authConfigName, modified := r.reconcileAuthConfigForPath(ctx, pathID, effectivePolicy, authConfigsNamespace, kuadrantCROwnerReference, topology, errorRegistry)
		if authConfigName == "" {
			continue
		}
		desiredAuthConfigs[k8stypes.NamespacedName{Name: authConfigName, Namespace: authConfigsNamespace}] = struct{}{}
		if modified {
			modifiedAuthConfigs = append(modifiedAuthConfigs, authConfigName)
		}
	}

	if len(modifiedAuthConfigs) > 0 {
		state.Store(StateModifiedAuthConfigs, modifiedAuthConfigs)
	}

	// cleanup authconfigs that are not in the effective policies
	staleAuthConfigs := topology.Objects().Items(func(o machinery.Object) bool {
		_, desired := desiredAuthConfigs[k8stypes.NamespacedName{Name: o.GetName(), Namespace: o.GetNamespace()}]
		return o.GroupVersionKind().GroupKind() == kuadrantauthorino.AuthConfigGroupKind && labels.Set(o.(*controller.RuntimeObject).GetLabels()).AsSelector().Matches(AuthObjectLabels()) && !desired
	})

	for _, authConfig := range staleAuthConfigs {
		resourceName := k8stypes.NamespacedName{
			Name:      authConfig.GetName(),
			Namespace: authConfig.GetNamespace(),
		}

		if err := r.client.Resource(kuadrantauthorino.AuthConfigsResource).Namespace(authConfig.GetNamespace()).Delete(ctx, authConfig.GetName(), metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			logger.Error(err, "failed to delete authconfig object", "authconfig", fmt.Sprintf("%s/%s", authConfig.GetNamespace(), authConfig.GetName()))

			// Record the error for deferred retry instead of returning it
			errorRegistry.Record(
				AuthConfigsReconcilerName,
				OperationDelete,
				resourceName,
				kuadrantauthorino.AuthConfigGroupKind,
				err,
			)
		}
	}

	return nil
}

// reconcileAuthConfigForPath reconciles the AuthConfig for a single effective policy path.
// It returns the authConfigName (empty if the path is invalid) and whether the object was modified.
func (r *AuthConfigsReconciler) reconcileAuthConfigForPath(ctx context.Context, pathID string, effectivePolicy EffectiveAuthPolicy, authConfigsNamespace string, kuadrantCROwnerReference []metav1.OwnerReference, topology *machinery.Topology, errorRegistry *ErrorRegistry) (string, bool) {
	logger := controller.LoggerFromContext(ctx).WithName("AuthConfigsReconciler")

	parsed, err := kuadrantpolicymachinery.ParseTopologyPath(effectivePolicy.Path)
	if err != nil {
		if errors.As(err, &kuadrantpolicymachinery.ErrInvalidPath{}) {
			logger.V(1).Info("skipping authconfig reconcile for invalid path", "path", effectivePolicy.Path)
		} else {
			logger.Error(err, "failed to reconcile authconfig object", "path", effectivePolicy.Path)
		}
		return "", false
	}

	routeKey := parsed.GetRouteNamespacedName()
	routeRuleKey := parsed.GetRouteRuleName()
	routeRule := parsed.GetRouteRule()
	routeRuleLocator := parsed.GetRouteRuleLocator()
	annotationKey := authConfigAnnotationKeyForRouteType(parsed.RouteType)
	if annotationKey == "" {
		logger.Error(fmt.Errorf("unexpected route type: %v", parsed.RouteType), "unsupported route type for AuthConfig annotation", "path", effectivePolicy.Path, "routeType", parsed.RouteType)
		return "", false
	}

	spanCtx, span := controller.TracerFromContext(ctx).Start(ctx, "authconfig")
	defer span.End()

	authConfigName := AuthConfigNameForPath(pathID)
	desiredAuthConfig := r.buildDesiredAuthConfig(spanCtx, effectivePolicy, authConfigName, authConfigsNamespace, kuadrantCROwnerReference, annotationKey, routeRuleLocator)

	span.SetAttributes(
		attribute.String("namespace", desiredAuthConfig.GetNamespace()),
		attribute.String("name", desiredAuthConfig.GetName()),
		attribute.StringSlice("sources", effectivePolicy.SourcePolicies),
	)

	resource := r.client.Resource(kuadrantauthorino.AuthConfigsResource).Namespace(desiredAuthConfig.GetNamespace())

	existingAuthConfigObj, found := lo.Find(topology.Objects().Children(routeRule), func(child machinery.Object) bool {
		return child.GroupVersionKind().GroupKind() == kuadrantauthorino.AuthConfigGroupKind && child.GetName() == authConfigName && labels.Set(child.(*controller.RuntimeObject).GetLabels()).AsSelector().Matches(labels.Set(desiredAuthConfig.GetLabels()))
	})

	// create
	if !found {
		desiredAuthConfigUnstructured, err := controller.Destruct(desiredAuthConfig)
		if err != nil {
			msg := "failed to destruct authconfig object"
			logger.Error(err, msg, "route", routeKey.String(), "routeRule", routeRuleKey, "authconfig", desiredAuthConfig)
			span.RecordError(err)
			span.SetStatus(codes.Error, msg)
			return authConfigName, false
		}
		if _, err = resource.Create(ctx, desiredAuthConfigUnstructured, metav1.CreateOptions{}); err != nil {
			msg := "failed to create authconfig object"
			logger.Error(err, msg, "route", routeKey.String(), "routeRule", routeRuleKey, "authconfig", desiredAuthConfigUnstructured.Object)
			span.RecordError(err)
			span.SetStatus(codes.Error, msg)

			// Record error for deferred retry
			errorRegistry.Record(
				AuthConfigsReconcilerName,
				OperationCreate,
				k8stypes.NamespacedName{Name: authConfigName, Namespace: authConfigsNamespace},
				kuadrantauthorino.AuthConfigGroupKind,
				err,
			)
		}
		return authConfigName, true
	}

	existingAuthConfig := existingAuthConfigObj.(*controller.RuntimeObject).Object.(*authorinov1beta3.AuthConfig)

	if equalAuthConfigs(existingAuthConfig, desiredAuthConfig) {
		logger.V(1).Info("authconfig object is up to date, nothing to do")
		return authConfigName, false
	}

	// delete
	if utils.IsObjectTaggedToDelete(desiredAuthConfig) && !utils.IsObjectTaggedToDelete(existingAuthConfig) {
		if err := resource.Delete(ctx, existingAuthConfig.GetName(), metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			msg := "failed to delete authconfig object"
			logger.Error(err, msg, "route", routeKey.String(), "routeRule", routeRuleKey, "authconfig", fmt.Sprintf("%s/%s", existingAuthConfig.GetNamespace(), existingAuthConfig.GetName()))
			span.RecordError(err)
			span.SetStatus(codes.Error, msg)

			// Record error for deferred retry
			errorRegistry.Record(
				AuthConfigsReconcilerName,
				OperationDelete,
				k8stypes.NamespacedName{Name: authConfigName, Namespace: authConfigsNamespace},
				kuadrantauthorino.AuthConfigGroupKind,
				err,
			)
		}
		return authConfigName, true
	}

	// update
	applyAuthConfigUpdate(spanCtx, existingAuthConfig, desiredAuthConfig)
	existingAuthConfigUnstructured, err := controller.Destruct(existingAuthConfig)
	if err != nil {
		msg := "failed to destruct authconfig object"
		logger.Error(err, msg, "route", routeKey.String(), "routeRule", routeRuleKey, "authconfig", existingAuthConfig)
		span.RecordError(err)
		span.SetStatus(codes.Error, msg)
		return authConfigName, false
	}
	if _, err = resource.Update(ctx, existingAuthConfigUnstructured, metav1.UpdateOptions{}); err != nil {
		msg := "failed to update authconfig object"
		logger.Error(err, msg, "route", routeKey.String(), "routeRule", routeRuleKey, "authconfig", existingAuthConfigUnstructured.Object)
		span.RecordError(err)
		span.SetStatus(codes.Error, msg)

		// Record error for deferred retry
		errorRegistry.Record(
			AuthConfigsReconcilerName,
			OperationUpdate,
			k8stypes.NamespacedName{Name: authConfigName, Namespace: authConfigsNamespace},
			kuadrantauthorino.AuthConfigGroupKind,
			err,
		)
	}
	return authConfigName, true
}

func (r *AuthConfigsReconciler) buildDesiredAuthConfig(ctx context.Context, effectivePolicy EffectiveAuthPolicy, name, namespace string, kuadrantCROwnerReference []metav1.OwnerReference, annotationKey, routeRuleLocator string) *authorinov1beta3.AuthConfig {
	authConfig := &authorinov1beta3.AuthConfig{
		TypeMeta: metav1.TypeMeta{
			Kind:       "AuthConfig",
			APIVersion: authorinov1beta3.GroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Annotations: map[string]string{
				annotationKey: routeRuleLocator,
			},
			Labels:          AuthObjectLabels(),
			OwnerReferences: kuadrantCROwnerReference,
		},
		Spec: authorinov1beta3.AuthConfigSpec{
			Hosts: []string{name},
		},
	}

	otel.GetTextMapPropagator().Inject(ctx, propagation.MapCarrier(authConfig.Annotations))

	spec := effectivePolicy.Spec.Spec.Proper()

	// named patterns
	if namedPatterns := spec.NamedPatterns; namedPatterns != nil {
		authConfig.Spec.NamedPatterns = lo.MapValues(spec.NamedPatterns, func(v kuadrantv1.MergeablePatternExpressions, _ string) authorinov1beta3.PatternExpressions {
			return v.PatternExpressions
		})
	}

	// return early if authScheme is nil
	authScheme := spec.AuthScheme
	if authScheme == nil {
		return authConfig
	}

	rules := newAuthRuleFilter(namespace, effectivePolicy.Path)

	// authentication
	if authentication := authScheme.Authentication; authentication != nil {
		authConfig.Spec.Authentication = filterAuthRules(rules, "authentication", authentication,
			func(v kuadrantv1.MergeableAuthenticationSpec) string { return v.Source },
			func(v kuadrantv1.MergeableAuthenticationSpec) authorinov1beta3.AuthenticationSpec {
				return v.AuthenticationSpec
			})
	}

	// metadata
	if metadata := authScheme.Metadata; metadata != nil {
		authConfig.Spec.Metadata = filterAuthRules(rules, "metadata", metadata,
			func(v kuadrantv1.MergeableMetadataSpec) string { return v.Source },
			func(v kuadrantv1.MergeableMetadataSpec) authorinov1beta3.MetadataSpec { return v.MetadataSpec })
	}

	// authorization
	if authorization := authScheme.Authorization; authorization != nil {
		authConfig.Spec.Authorization = filterAuthRules(rules, "authorization", authorization,
			func(v kuadrantv1.MergeableAuthorizationSpec) string { return v.Source },
			func(v kuadrantv1.MergeableAuthorizationSpec) authorinov1beta3.AuthorizationSpec {
				return v.AuthorizationSpec
			})
	}

	// response
	if response := authScheme.Response; response != nil {
		var unauthenticated *authorinov1beta3.DenyWithSpec
		if response.Unauthenticated != nil {
			unauthenticated = &response.Unauthenticated.DenyWithSpec
		}

		var unauthorized *authorinov1beta3.DenyWithSpec
		if response.Unauthorized != nil {
			unauthorized = &response.Unauthorized.DenyWithSpec
		}

		authConfig.Spec.Response = &authorinov1beta3.ResponseSpec{
			Unauthenticated: unauthenticated,
			Unauthorized:    unauthorized,
			Success: authorinov1beta3.WrappedSuccessResponseSpec{
				Headers: filterAuthRules(rules, "response.success.headers", response.Success.Headers,
					func(v kuadrantv1.MergeableHeaderSuccessResponseSpec) string { return v.Source },
					func(v kuadrantv1.MergeableHeaderSuccessResponseSpec) authorinov1beta3.HeaderSuccessResponseSpec {
						return authorinov1beta3.HeaderSuccessResponseSpec{SuccessResponseSpec: v.SuccessResponseSpec}
					}),
				DynamicMetadata: filterAuthRules(rules, "response.success.metadata", response.Success.DynamicMetadata,
					func(v kuadrantv1.MergeableSuccessResponseSpec) string { return v.Source },
					func(v kuadrantv1.MergeableSuccessResponseSpec) authorinov1beta3.SuccessResponseSpec {
						return v.SuccessResponseSpec
					}),
			},
		}
	}

	// callbacks
	if callbacks := authScheme.Callbacks; callbacks != nil {
		authConfig.Spec.Callbacks = filterAuthRules(rules, "callbacks", callbacks,
			func(v kuadrantv1.MergeableCallbackSpec) string { return v.Source },
			func(v kuadrantv1.MergeableCallbackSpec) authorinov1beta3.CallbackSpec { return v.CallbackSpec })
	}

	// A rejected rule denies the whole route rule, not only its own section.
	// Authorino ANDs authorization rules, so this also overrides rules from
	// trusted policies on the same path; that is intended. Dropping only the
	// rejected rule is not safe: without an identity rule Authorino allows
	// anonymous access, and authorization rules may depend on the metadata or
	// identity the dropped rule would have provided. The impact stays within
	// the namespace that defined the rule: policy targetRefs are
	// namespace-local and Gateway namespaces are trusted, so a rejected rule
	// always comes from a policy on a route in its own namespace and only
	// denies requests to that route.
	if len(rules.rejected) > 0 {
		logger := controller.LoggerFromContext(ctx).WithName("AuthConfigsReconciler")
		for _, rule := range rules.rejected {
			logger.Info("auth rule references a Secret and its AuthPolicy is outside the Kuadrant and Gateway namespaces; denying all requests to the route rule",
				"authConfig", name, "section", rule.section, "rule", rule.name, "policy", rule.source, "allowedNamespacesEnvVar", EnvAuthPolicySecretRefNamespaces)
		}
		if authConfig.Spec.Authorization == nil {
			authConfig.Spec.Authorization = map[string]authorinov1beta3.AuthorizationSpec{}
		}
		authConfig.Spec.Authorization[rejectedAuthRulesAuthorizationName] = denyAllAuthorization()
	}

	if err := extensionmanager.ApplyAuthConfigMutators(authConfig, effectivePolicy.Path); err != nil {
		// Log error but don't fail the reconciliation?
		logger := controller.LoggerFromContext(context.TODO()).WithName("AuthConfigsReconciler")
		logger.Error(err, "failed to apply AuthConfig mutators")
	}

	return authConfig
}

func equalAuthConfigs(existing, desired *authorinov1beta3.AuthConfig) bool {
	// route rule back ref annotation (either HTTP or gRPC)
	existingAnnotations := existing.GetAnnotations()
	desiredAnnotations := desired.GetAnnotations()
	if existingAnnotations == nil || desiredAnnotations == nil {
		return false
	}
	// Both annotation values should match (including empty values)
	if existingAnnotations[kuadrantauthorino.AuthConfigHTTPRouteRuleAnnotation] != desiredAnnotations[kuadrantauthorino.AuthConfigHTTPRouteRuleAnnotation] {
		return false
	}
	if existingAnnotations[kuadrantauthorino.AuthConfigGRPCRouteRuleAnnotation] != desiredAnnotations[kuadrantauthorino.AuthConfigGRPCRouteRuleAnnotation] {
		return false
	}

	// labels
	existingLabels := existing.GetLabels()
	desiredLabels := desired.GetLabels()
	if len(existingLabels) != len(desiredLabels) || !labels.Set(existingLabels).AsSelector().Matches(labels.Set(desiredLabels)) {
		return false
	}

	// owner references: only our own (Kuadrant-managed) references need to
	// match. References added by third parties are ignored, and ordering is
	// irrelevant.
	if !equalKuadrantOwnerReferences(existing.GetOwnerReferences(), desired.GetOwnerReferences()) {
		return false
	}

	return reflect.DeepEqual(existing.Spec, desired.Spec)
}

func isKuadrantOwnerReference(ref metav1.OwnerReference) bool {
	gv, err := schema.ParseGroupVersion(ref.APIVersion)
	if err != nil {
		return false
	}
	return gv.Group == kuadrantv1beta1.KuadrantGroupKind.Group && ref.Kind == kuadrantv1beta1.KuadrantGroupKind.Kind
}

// kuadrantOwnerReferences returns only the Kuadrant-managed owner references.
func kuadrantOwnerReferences(refs []metav1.OwnerReference) []metav1.OwnerReference {
	return lo.Filter(refs, func(ref metav1.OwnerReference, _ int) bool {
		return isKuadrantOwnerReference(ref)
	})
}

// equalKuadrantOwnerReferences reports whether the Kuadrant-managed owner
// references match between existing and desired, ignoring any third-party
// references and ordering.
func equalKuadrantOwnerReferences(existing, desired []metav1.OwnerReference) bool {
	existingOurs := kuadrantOwnerReferences(existing)
	desiredOurs := kuadrantOwnerReferences(desired)
	if len(existingOurs) != len(desiredOurs) {
		return false
	}
	return lo.EveryBy(desiredOurs, func(d metav1.OwnerReference) bool {
		return lo.ContainsBy(existingOurs, func(e metav1.OwnerReference) bool {
			return reflect.DeepEqual(e, d)
		})
	})
}

// upsertKuadrantOwnerReference returns the existing owner references with the
// Kuadrant-managed reference replaced by the desired one. Third-party references
// are preserved, and stale Kuadrant references
func upsertKuadrantOwnerReference(existing, desired []metav1.OwnerReference) []metav1.OwnerReference {
	preserved := lo.Filter(existing, func(ref metav1.OwnerReference, _ int) bool {
		return !isKuadrantOwnerReference(ref)
	})
	if ref, found := lo.Find(desired, isKuadrantOwnerReference); found {
		preserved = append(preserved, ref)
	}
	return preserved
}

// authConfigAnnotationKeyForRouteType returns the appropriate annotation key for the given route type.
// Returns empty string for unknown route types (which should not occur if ParseTopologyPath validates properly).
func authConfigAnnotationKeyForRouteType(routeType kuadrantpolicymachinery.RouteType) string {
	switch routeType {
	case kuadrantpolicymachinery.RouteTypeHTTP:
		return kuadrantauthorino.AuthConfigHTTPRouteRuleAnnotation
	case kuadrantpolicymachinery.RouteTypeGRPC:
		return kuadrantauthorino.AuthConfigGRPCRouteRuleAnnotation
	default:
		// This should not happen as ParseTopologyPath validates route types,
		// but handle defensively to avoid silently treating unknown types as gRPC
		return ""
	}
}

func applyAuthConfigUpdate(ctx context.Context, existing, desired *authorinov1beta3.AuthConfig) {
	existing.Spec = desired.Spec
	existing.Labels = desired.Labels

	existing.SetOwnerReferences(upsertKuadrantOwnerReference(existing.GetOwnerReferences(), desired.GetOwnerReferences()))

	// Update route-rule back-ref annotations
	if existing.Annotations == nil {
		existing.Annotations = map[string]string{}
	}
	for _, key := range []string{
		kuadrantauthorino.AuthConfigHTTPRouteRuleAnnotation,
		kuadrantauthorino.AuthConfigGRPCRouteRuleAnnotation,
	} {
		if value, ok := desired.Annotations[key]; ok {
			existing.Annotations[key] = value
		} else {
			delete(existing.Annotations, key)
		}
	}

	// Clear stale trace annotations then inject fresh ones (no-op if tracing is disabled)
	delete(existing.Annotations, "traceparent")
	delete(existing.Annotations, "tracestate")
	otel.GetTextMapPropagator().Inject(ctx, propagation.MapCarrier(existing.Annotations))
}
