package controllers

import (
	"fmt"
	"os"
	"reflect"
	"strings"
	"sync"
	"unicode/utf8"

	authorinov1beta3 "github.com/kuadrant/authorino/api/v1beta3"
	"github.com/kuadrant/policy-machinery/machinery"
	k8score "k8s.io/api/core/v1"
	gatewayapiv1alpha2 "sigs.k8s.io/gateway-api/apis/v1alpha2"

	"github.com/kuadrant/kuadrant-operator/internal/policymachinery"
)

// AuthConfigs are created in the Kuadrant namespace, and Authorino resolves the
// Secrets they reference by name in that namespace. An AuthPolicy in another
// namespace could therefore make Authorino read a Secret of the Kuadrant
// namespace and send it to an endpoint of its choosing, for example as the
// sharedSecretRef of an HTTP metadata source.
//
// Rules that reference Secrets by name are therefore only copied to the
// AuthConfig if their AuthPolicy is in the Kuadrant namespace or in the
// namespace of a Gateway in the path of the AuthConfig. Creating Gateways is
// a platform-level permission; with namespace-level permissions alone, only
// routes can be created.
//
// Other rules that reference Secrets are not copied to the AuthConfig. Instead,
// the AuthConfig denies every request, so that the route fails closed rather
// than running with part of its auth rules missing. Administrators can allow
// such rules for selected namespaces with EnvAuthPolicySecretRefNamespaces.
//
// Label selectors (API keys, client certificate CAs) are not affected: they let
// a route accept credentials, but do not disclose the Secrets they match.

const (
	// EnvAuthPolicySecretRefNamespaces is a comma-separated list of namespaces whose
	// AuthPolicies may reference Secrets by name, in addition to the Kuadrant
	// namespace and the namespaces of Gateways. "*" allows every namespace.
	EnvAuthPolicySecretRefNamespaces = "AUTHPOLICY_SECRET_REF_NAMESPACES" //nolint:gosec // name of an environment variable, not a credential

	// rejectedAuthRulesAuthorizationName is the authorization rule added to an
	// AuthConfig whose rules were rejected. It denies every request.
	rejectedAuthRulesAuthorizationName = "kuadrant-rejected-auth-rules"
)

// secretReferenceTypes are the types of Authorino's AuthConfig API that name a
// Secret, resolved in the namespace of the AuthConfig: sharedSecretRef and
// clientSecretRef (SecretKeyReference), credentialsRef (LocalObjectReference)
// and wristband signingKeyRefs (WristbandSigningKeyRef). Matching by type
// rather than by JSON key leaves label selectors, static JSON values and
// user-named properties alone, whatever their keys are.
var secretReferenceTypes = map[reflect.Type]struct{}{
	reflect.TypeFor[authorinov1beta3.SecretKeyReference]():     {},
	reflect.TypeFor[k8score.LocalObjectReference]():            {},
	reflect.TypeFor[authorinov1beta3.WristbandSigningKeyRef](): {},
}

// authRuleFilter decides which rules of an effective AuthPolicy are copied to
// the AuthConfig, and records the rules it rejects.
type authRuleFilter struct {
	trust authRuleTrust
	// trusted are the namespaces whose AuthPolicies may reference Secrets in
	// this AuthConfig: the AuthConfig namespace and the namespaces of the
	// Gateways in its path.
	trusted  map[string]struct{}
	rejected []rejectedAuthRule
}

type rejectedAuthRule struct {
	section string
	name    string
	source  string
}

func (r rejectedAuthRule) String() string {
	return r.section + "." + r.name
}

func newAuthRuleFilter(authConfigNamespace string, path []machinery.Targetable) *authRuleFilter {
	trusted := map[string]struct{}{authConfigNamespace: {}}
	for _, targetable := range path {
		if gateway, ok := targetable.(*machinery.Gateway); ok {
			trusted[gateway.GetNamespace()] = struct{}{}
		}
	}
	return &authRuleFilter{trust: authRuleTrustFromEnv(), trusted: trusted}
}

func (f *authRuleFilter) keep(section, name, source string, spec any) bool {
	if f.allows(source, spec) {
		return true
	}
	f.rejected = append(f.rejected, rejectedAuthRule{section: section, name: name, source: source})
	return false
}

// allows reports whether a rule from the policy identified by source may be
// copied to the AuthConfig.
func (f *authRuleFilter) allows(source string, spec any) bool {
	if f.trust.allowAll {
		return true
	}
	if policy, err := policymachinery.NamespacedNameFromLocator(source); err == nil && policy.Namespace != "" {
		if _, ok := f.trusted[policy.Namespace]; ok {
			return true
		}
		if _, ok := f.trust.namespaces[policy.Namespace]; ok {
			return true
		}
	}
	return !referencesSecret(spec)
}

// filterAuthRules returns the specs of the rules the filter keeps, or nil if it
// keeps none.
func filterAuthRules[R, T any](f *authRuleFilter, section string, rules map[string]R, source func(R) string, spec func(R) T) map[string]T {
	specs := make(map[string]T, len(rules))
	for name, rule := range rules {
		s := spec(rule)
		if f.keep(section, name, source(rule), s) {
			specs[name] = s
		}
	}
	if len(specs) == 0 {
		return nil
	}
	return specs
}

// rejectedAuthRules returns the rules of an effective AuthPolicy that are not
// copied to its AuthConfig in authConfigNamespace, as rule keys (for example
// "metadata#leak") mapped to the locator of the policy that defines them.
func rejectedAuthRules(effectivePolicy EffectiveAuthPolicy, authConfigNamespace string) map[string]string {
	filter := newAuthRuleFilter(authConfigNamespace, effectivePolicy.Path)
	rejected := map[string]string{}
	for key, rule := range effectivePolicy.Spec.Rules() {
		if !filter.allows(rule.GetSource(), rule.GetSpec()) {
			rejected[key] = rule.GetSource()
		}
	}
	return rejected
}

// errSecretReferencesNotAllowed is the Enforced condition error of an
// AuthPolicy whose rules were rejected by an authRuleFilter.
type errSecretReferencesNotAllowed struct {
	rules []string
}

// maxListedRejectedRulesLength bounds the length of the rule names listed in
// the condition message, which the AuthPolicy CRD limits to 32768 characters.
// Rule names have no length limit of their own.
const maxListedRejectedRulesLength = 4096

func (e errSecretReferencesNotAllowed) Error() string {
	return fmt.Sprintf("rules %s reference Secrets, which is only allowed for AuthPolicies in the Kuadrant namespace, "+
		"in the namespace of the Gateway, or in a namespace listed in %s; all requests to the affected routes are denied",
		listRejectedRules(e.rules, maxListedRejectedRulesLength), EnvAuthPolicySecretRefNamespaces)
}

// listRejectedRules joins rules, keeping the result within about maxLength
// characters: names that do not fit are counted as "and N more", and a first
// name that alone is too long is cut.
func listRejectedRules(rules []string, maxLength int) string {
	var b strings.Builder
	listed := 0
	for _, rule := range rules {
		sep := ""
		if listed > 0 {
			sep = ", "
		}
		if b.Len()+len(sep)+len(rule) > maxLength {
			if listed == 0 {
				cut := rule[:maxLength]
				for !utf8.ValidString(cut) { // do not split a multi-byte character
					cut = cut[:len(cut)-1]
				}
				b.WriteString(cut + "...")
				listed = 1
			}
			break
		}
		b.WriteString(sep + rule)
		listed++
	}
	if omitted := len(rules) - listed; omitted > 0 {
		fmt.Fprintf(&b, " and %d more", omitted)
	}
	return b.String()
}

func (e errSecretReferencesNotAllowed) Reason() gatewayapiv1alpha2.PolicyConditionReason {
	return "SecretReferenceNotAllowed"
}

type authRuleTrust struct {
	allowAll   bool
	namespaces map[string]struct{}
}

var authRuleTrustFromEnv = sync.OnceValue(func() authRuleTrust {
	return newAuthRuleTrust(os.Getenv(EnvAuthPolicySecretRefNamespaces))
})

func newAuthRuleTrust(allowed string) authRuleTrust {
	t := authRuleTrust{namespaces: map[string]struct{}{}}
	for _, ns := range strings.Split(allowed, ",") {
		switch ns = strings.TrimSpace(ns); ns {
		case "":
		case "*":
			t.allowAll = true
		default:
			t.namespaces[ns] = struct{}{}
		}
	}
	return t
}

// referencesSecret reports whether an AuthConfig rule references a Secret by
// name, that is, holds a non-zero value of one of the secretReferenceTypes.
func referencesSecret(spec any) bool {
	return containsSecretReference(reflect.ValueOf(spec))
}

func containsSecretReference(v reflect.Value) bool {
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface:
		return !v.IsNil() && containsSecretReference(v.Elem())
	case reflect.Struct:
		if _, ok := secretReferenceTypes[v.Type()]; ok {
			return !v.IsZero()
		}
		for i := range v.NumField() {
			if v.Type().Field(i).IsExported() && containsSecretReference(v.Field(i)) {
				return true
			}
		}
	case reflect.Slice, reflect.Array:
		if v.Type().Elem().Kind() == reflect.Uint8 {
			return false // raw JSON or bytes
		}
		for i := range v.Len() {
			if containsSecretReference(v.Index(i)) {
				return true
			}
		}
	case reflect.Map:
		for iter := v.MapRange(); iter.Next(); {
			if containsSecretReference(iter.Value()) {
				return true
			}
		}
	}
	return false
}

// denyAllAuthorization denies every request to the AuthConfig.
func denyAllAuthorization() authorinov1beta3.AuthorizationSpec {
	return authorinov1beta3.AuthorizationSpec{
		AuthorizationMethodSpec: authorinov1beta3.AuthorizationMethodSpec{
			PatternMatching: &authorinov1beta3.PatternMatchingAuthorizationSpec{
				Patterns: []authorinov1beta3.PatternExpressionOrRef{
					{CelPredicate: authorinov1beta3.CelPredicate{Predicate: "false"}},
				},
			},
		},
	}
}
