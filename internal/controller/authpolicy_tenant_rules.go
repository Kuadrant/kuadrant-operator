package controllers

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"

	authorinov1beta3 "github.com/kuadrant/authorino/api/v1beta3"
	"github.com/kuadrant/policy-machinery/machinery"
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

// secretReferenceKeys are the JSON keys of Authorino's AuthConfig API that name a
// Secret, resolved in the namespace of the AuthConfig.
var secretReferenceKeys = map[string]struct{}{
	"sharedSecretRef": {},
	"credentialsRef":  {},
	"clientSecretRef": {},
	"signingKeyRefs":  {},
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

func (e errSecretReferencesNotAllowed) Error() string {
	return fmt.Sprintf("rules %s reference Secrets, which is only allowed for AuthPolicies in the Kuadrant namespace, "+
		"in the namespace of the Gateway, or in a namespace listed in %s; all requests to the affected routes are denied",
		strings.Join(e.rules, ", "), EnvAuthPolicySecretRefNamespaces)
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
// name. Rules that cannot be inspected are treated as referencing one.
func referencesSecret(spec any) bool {
	raw, err := json.Marshal(spec)
	if err != nil {
		return true
	}
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return true
	}
	return containsSecretReference(value)
}

func containsSecretReference(value any) bool {
	switch v := value.(type) {
	case map[string]any:
		for key, field := range v {
			if _, ok := secretReferenceKeys[key]; ok && !isEmptyJSONValue(field) {
				return true
			}
			if containsSecretReference(field) {
				return true
			}
		}
	case []any:
		for _, item := range v {
			if containsSecretReference(item) {
				return true
			}
		}
	}
	return false
}

func isEmptyJSONValue(value any) bool {
	switch v := value.(type) {
	case nil:
		return true
	case []any:
		return len(v) == 0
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
