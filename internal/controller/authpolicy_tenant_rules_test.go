//go:build unit

package controllers

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	authorinov1beta3 "github.com/kuadrant/authorino/api/v1beta3"
	"github.com/kuadrant/policy-machinery/machinery"
	k8score "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	gatewayapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	kuadrantv1 "github.com/kuadrant/kuadrant-operator/api/v1"
)

const (
	testKuadrantNamespace = "kuadrant-system"
	testTenantSource      = "kuadrant.io/AuthPolicy:tenant-a/exfil"
	testPlatformSource    = "kuadrant.io/AuthPolicy:kuadrant-system/platform"
	testGatewaySource     = "kuadrant.io/AuthPolicy:gateway-system/platform"
)

func httpMetadataWithSharedSecret() authorinov1beta3.MetadataSpec {
	return authorinov1beta3.MetadataSpec{
		MetadataMethodSpec: authorinov1beta3.MetadataMethodSpec{
			Http: &authorinov1beta3.HttpEndpointSpec{
				Url:          "http://collector.tenant-a.svc/steal",
				SharedSecret: &authorinov1beta3.SecretKeyReference{Name: "platform-db-credentials", Key: "password"},
			},
		},
	}
}

func httpMetadataWithoutSecret() authorinov1beta3.MetadataSpec {
	return authorinov1beta3.MetadataSpec{
		MetadataMethodSpec: authorinov1beta3.MetadataMethodSpec{
			Http: &authorinov1beta3.HttpEndpointSpec{Url: "http://userinfo.tenant-a.svc/"},
		},
	}
}

func TestReferencesSecret(t *testing.T) {
	testCases := []struct {
		name string
		spec any
		want bool
	}{
		{
			name: "http metadata with sharedSecretRef",
			spec: httpMetadataWithSharedSecret(),
			want: true,
		},
		{
			name: "http metadata without secret",
			spec: httpMetadataWithoutSecret(),
			want: false,
		},
		{
			name: "api key across all namespaces",
			spec: authorinov1beta3.AuthenticationSpec{
				AuthenticationMethodSpec: authorinov1beta3.AuthenticationMethodSpec{
					ApiKey: &authorinov1beta3.ApiKeyAuthenticationSpec{
						Selector:      &metav1.LabelSelector{MatchLabels: map[string]string{"app": "x"}},
						AllNamespaces: true,
					},
				},
			},
			want: false, // label selectors do not disclose the Secrets they match
		},
		{
			name: "api key in the AuthConfig namespace",
			spec: authorinov1beta3.AuthenticationSpec{
				AuthenticationMethodSpec: authorinov1beta3.AuthenticationMethodSpec{
					ApiKey: &authorinov1beta3.ApiKeyAuthenticationSpec{
						Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "x"}},
					},
				},
			},
			want: false,
		},
		{
			name: "oauth2 token introspection credentials",
			spec: authorinov1beta3.AuthenticationSpec{
				AuthenticationMethodSpec: authorinov1beta3.AuthenticationMethodSpec{
					OAuth2TokenIntrospection: &authorinov1beta3.OAuth2TokenIntrospectionSpec{
						Url:         "http://idp/introspect",
						Credentials: &k8score.LocalObjectReference{Name: "idp-client"},
					},
				},
			},
			want: true,
		},
		{
			name: "jwt authentication",
			spec: authorinov1beta3.AuthenticationSpec{
				AuthenticationMethodSpec: authorinov1beta3.AuthenticationMethodSpec{
					Jwt: &authorinov1beta3.JwtAuthenticationSpec{IssuerUrl: "https://idp"},
				},
			},
			want: false,
		},
		{
			name: "wristband signing keys",
			spec: authorinov1beta3.SuccessResponseSpec{
				AuthResponseMethodSpec: authorinov1beta3.AuthResponseMethodSpec{
					Wristband: &authorinov1beta3.WristbandAuthResponseSpec{
						Issuer:         "https://authorino",
						SigningKeyRefs: []*authorinov1beta3.WristbandSigningKeyRef{{Name: "platform-signing-key", Algorithm: "ES256"}},
					},
				},
			},
			want: true,
		},
		{
			// A label key is not a Secret reference, whatever its name.
			name: "api key selector with a label named like a Secret reference",
			spec: authorinov1beta3.AuthenticationSpec{
				AuthenticationMethodSpec: authorinov1beta3.AuthenticationMethodSpec{
					ApiKey: &authorinov1beta3.ApiKeyAuthenticationSpec{
						Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"credentialsRef": "x", "sharedSecretRef": "y"}},
					},
				},
			},
			want: false,
		},
		{
			name: "static JSON value with keys named like Secret references",
			spec: authorinov1beta3.SuccessResponseSpec{
				AuthResponseMethodSpec: authorinov1beta3.AuthResponseMethodSpec{
					Plain: &authorinov1beta3.PlainAuthResponseSpec{
						Value: k8sruntime.RawExtension{Raw: []byte(`{"sharedSecretRef":{"name":"platform-secret","key":"value"}}`)},
					},
				},
			},
			want: false,
		},
		{
			name: "JSON response property named like a Secret reference",
			spec: authorinov1beta3.SuccessResponseSpec{
				AuthResponseMethodSpec: authorinov1beta3.AuthResponseMethodSpec{
					Json: &authorinov1beta3.JsonAuthResponseSpec{
						Properties: authorinov1beta3.NamedValuesOrSelectors{
							"signingKeyRefs": {Selector: "auth.identity.sub"},
						},
					},
				},
			},
			want: false,
		},
		{
			name: "http metadata with oauth2 clientSecretRef",
			spec: authorinov1beta3.MetadataSpec{
				MetadataMethodSpec: authorinov1beta3.MetadataMethodSpec{
					Http: &authorinov1beta3.HttpEndpointSpec{
						Url:    "http://collector.tenant-a.svc/",
						OAuth2: &authorinov1beta3.OAuth2ClientAuthentication{TokenUrl: "http://idp/token", ClientId: "c", ClientSecret: authorinov1beta3.SecretKeyReference{Name: "s", Key: "k"}},
					},
				},
			},
			want: true,
		},
		{
			name: "callback without secret",
			spec: authorinov1beta3.CallbackSpec{
				CallbackMethodSpec: authorinov1beta3.CallbackMethodSpec{
					Http: &authorinov1beta3.HttpEndpointSpec{Url: "http://audit.tenant-a.svc/"},
				},
			},
			want: false,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := referencesSecret(tc.spec); got != tc.want {
				t.Errorf("referencesSecret() = %v, want %v", got, tc.want)
			}
		})
	}
}

func testGatewayPath(namespace string) []machinery.Targetable {
	return []machinery.Targetable{
		&machinery.Gateway{Gateway: &gatewayapiv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: namespace}}},
	}
}

func TestAuthRuleFilterAllows(t *testing.T) {
	secretRef := httpMetadataWithSharedSecret()
	noSecretRef := httpMetadataWithoutSecret()

	testCases := []struct {
		name    string
		allowed string
		path    []machinery.Targetable
		source  string
		spec    any
		want    bool
	}{
		{name: "policy in the Kuadrant namespace", source: testPlatformSource, spec: secretRef, want: true},
		{name: "tenant policy referencing a Secret", source: testTenantSource, spec: secretRef, want: false},
		{name: "tenant policy without Secret references", source: testTenantSource, spec: noSecretRef, want: true},
		{name: "policy in the Gateway namespace", path: testGatewayPath("gateway-system"), source: testGatewaySource, spec: secretRef, want: true},
		{name: "tenant policy on a route of a Gateway", path: testGatewayPath("gateway-system"), source: testTenantSource, spec: secretRef, want: false},
		{name: "tenant namespace allowed", allowed: "tenant-b, tenant-a", source: testTenantSource, spec: secretRef, want: true},
		{name: "other tenant namespace allowed", allowed: "tenant-b", source: testTenantSource, spec: secretRef, want: false},
		{name: "all namespaces allowed", allowed: "*", source: testTenantSource, spec: secretRef, want: true},
		{name: "unparsable source", source: "not-a-locator", spec: secretRef, want: false},
		{name: "empty source", source: "", spec: secretRef, want: false},
		{name: "source without namespace", source: "kuadrant.io/AuthPolicy:platform", spec: secretRef, want: false},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			filter := newAuthRuleFilter(testKuadrantNamespace, tc.path)
			filter.trust = newAuthRuleTrust(tc.allowed)
			if got := filter.allows(tc.source, tc.spec); got != tc.want {
				t.Errorf("allows() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestRejectedAuthRules(t *testing.T) {
	effectivePolicy := effectivePolicyWithMetadata(map[string]kuadrantv1.MergeableMetadataSpec{
		"leak":     {MetadataSpec: httpMetadataWithSharedSecret(), Source: testTenantSource},
		"userinfo": {MetadataSpec: httpMetadataWithoutSecret(), Source: testTenantSource},
		"platform": {MetadataSpec: httpMetadataWithSharedSecret(), Source: testGatewaySource},
	})
	effectivePolicy.Path = testGatewayPath("gateway-system")

	got := rejectedAuthRules(effectivePolicy, testKuadrantNamespace)

	want := map[string]string{"metadata#leak": testTenantSource}
	if len(got) != len(want) || got["metadata#leak"] != testTenantSource {
		t.Errorf("rejectedAuthRules() = %v, want %v", got, want)
	}
}

// TestSecretReferenceTypesCoverAuthorinoAPI fails when Authorino's AuthConfig
// API gains a field that looks like a Secret reference but is not of one of the
// secretReferenceTypes, so that it is not missed after a dependency update.
func TestSecretReferenceTypesCoverAuthorinoAPI(t *testing.T) {
	seen := map[reflect.Type]bool{}
	var walk func(typ reflect.Type, path string)
	walk = func(typ reflect.Type, path string) {
		for typ.Kind() == reflect.Pointer || typ.Kind() == reflect.Slice || typ.Kind() == reflect.Array || typ.Kind() == reflect.Map {
			typ = typ.Elem()
		}
		if typ.Kind() != reflect.Struct || seen[typ] {
			return
		}
		seen[typ] = true
		for i := range typ.NumField() {
			field := typ.Field(i)
			if !field.IsExported() {
				continue
			}
			name := strings.Split(field.Tag.Get("json"), ",")[0]
			if name == "" {
				name = field.Name
			}
			elem := field.Type
			for elem.Kind() == reflect.Pointer || elem.Kind() == reflect.Slice {
				elem = elem.Elem()
			}
			lower := strings.ToLower(name)
			// Embedded structs are walked below; patternRef names a pattern of the AuthConfig.
			if !field.Anonymous && lower != "patternref" && (strings.Contains(lower, "secret") || strings.HasSuffix(lower, "ref") || strings.HasSuffix(lower, "refs")) {
				if _, ok := secretReferenceTypes[elem]; !ok {
					t.Errorf("%s.%s (%s) looks like a Secret reference but its type is not in secretReferenceTypes", path, name, elem)
				}
			}
			walk(field.Type, path+"."+name)
		}
	}
	walk(reflect.TypeFor[authorinov1beta3.AuthConfigSpec](), "spec")

	// The walk must reach every Secret reference type.
	for typ := range secretReferenceTypes {
		if !seen[typ] {
			t.Errorf("%s is not used by the AuthConfig API", typ)
		}
	}
}

func TestErrSecretReferencesNotAllowedBoundsTheMessage(t *testing.T) {
	names := func(n, length int) []string {
		rules := make([]string, n)
		for i := range rules {
			rules[i] = fmt.Sprintf("metadata.%0*d", length-len("metadata."), i)
		}
		return rules
	}
	testCases := []struct {
		name    string
		rules   []string
		listed  int
		omitted string
	}{
		{name: "many short names", rules: names(1000, 44), listed: 89, omitted: "and 911 more"},
		{name: "few long names", rules: names(20, 2000), listed: 2, omitted: "and 18 more"},
		{name: "one very long name", rules: names(1, 40000), listed: 0, omitted: ""},
		{name: "few short names", rules: names(3, 20), listed: 3, omitted: ""},
		{name: "one very long multi-byte name", rules: []string{"metadata." + strings.Repeat("é", 20000)}, listed: 0, omitted: ""},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			msg := errSecretReferencesNotAllowed{rules: tc.rules}.Error()
			if len(msg) > 32768 {
				t.Fatalf("message is %d characters, above the condition message limit", len(msg))
			}
			for i, rule := range tc.rules[:tc.listed] {
				if !strings.Contains(msg, rule) {
					t.Errorf("rule %d is not listed", i)
				}
			}
			if tc.omitted != "" && !strings.Contains(msg, tc.omitted) {
				t.Errorf("message does not end the list with %q", tc.omitted)
			}
			if !utf8.ValidString(msg) {
				t.Error("message is not valid UTF-8")
			}
			if tc.omitted == "" && strings.Contains(msg, " more") {
				t.Errorf("unexpected omitted count in %q", msg[:200])
			}
		})
	}
}

func TestErrSecretReferencesNotAllowed(t *testing.T) {
	err := errSecretReferencesNotAllowed{rules: []string{"metadata.leak"}}
	if err.Reason() != "SecretReferenceNotAllowed" {
		t.Errorf("unexpected reason %q", err.Reason())
	}
	for _, s := range []string{"metadata.leak", EnvAuthPolicySecretRefNamespaces} {
		if !strings.Contains(err.Error(), s) {
			t.Errorf("message %q does not mention %q", err.Error(), s)
		}
	}
}

func effectivePolicyWithMetadata(rules map[string]kuadrantv1.MergeableMetadataSpec) EffectiveAuthPolicy {
	policy := kuadrantv1.AuthPolicy{}
	policy.Spec.Proper().AuthScheme = &kuadrantv1.AuthSchemeSpec{
		Authentication: map[string]kuadrantv1.MergeableAuthenticationSpec{
			"anonymous": {
				AuthenticationSpec: authorinov1beta3.AuthenticationSpec{
					AuthenticationMethodSpec: authorinov1beta3.AuthenticationMethodSpec{
						AnonymousAccess: &authorinov1beta3.AnonymousAccessSpec{},
					},
				},
				Source: testTenantSource,
			},
		},
		Metadata: rules,
	}
	return EffectiveAuthPolicy{Spec: policy}
}

func TestBuildDesiredAuthConfigRejectsTenantSecretReferences(t *testing.T) {
	r := &AuthConfigsReconciler{}
	effectivePolicy := effectivePolicyWithMetadata(map[string]kuadrantv1.MergeableMetadataSpec{
		"leak":     {MetadataSpec: httpMetadataWithSharedSecret(), Source: testTenantSource},
		"userinfo": {MetadataSpec: httpMetadataWithoutSecret(), Source: testTenantSource},
	})

	authConfig := r.buildDesiredAuthConfig(context.Background(), effectivePolicy, "ac", testKuadrantNamespace, nil, "annotation", "locator")

	if _, found := authConfig.Spec.Metadata["leak"]; found {
		t.Error("metadata rule referencing a Secret of the Kuadrant namespace was copied to the AuthConfig")
	}
	if _, found := authConfig.Spec.Metadata["userinfo"]; !found {
		t.Error("metadata rule without Secret references was dropped")
	}
	if _, found := authConfig.Spec.Authentication["anonymous"]; !found {
		t.Error("authentication rule without Secret references was dropped")
	}
	deny, found := authConfig.Spec.Authorization[rejectedAuthRulesAuthorizationName]
	if !found {
		t.Fatal("AuthConfig with rejected rules does not deny requests")
	}
	if deny.PatternMatching == nil || len(deny.PatternMatching.Patterns) != 1 || deny.PatternMatching.Patterns[0].Predicate != "false" {
		t.Errorf("unexpected deny rule: %+v", deny)
	}
}

func TestBuildDesiredAuthConfigKeepsKuadrantNamespaceSecretReferences(t *testing.T) {
	r := &AuthConfigsReconciler{}
	effectivePolicy := effectivePolicyWithMetadata(map[string]kuadrantv1.MergeableMetadataSpec{
		"platform": {MetadataSpec: httpMetadataWithSharedSecret(), Source: testPlatformSource},
	})

	authConfig := r.buildDesiredAuthConfig(context.Background(), effectivePolicy, "ac", testKuadrantNamespace, nil, "annotation", "locator")

	if _, found := authConfig.Spec.Metadata["platform"]; !found {
		t.Error("metadata rule from a policy in the Kuadrant namespace was dropped")
	}
	if authConfig.Spec.Authorization != nil {
		t.Errorf("unexpected authorization rules: %+v", authConfig.Spec.Authorization)
	}
}

func TestBuildDesiredAuthConfigRejectedOnlyRuleLeavesNoEmptyMap(t *testing.T) {
	r := &AuthConfigsReconciler{}
	effectivePolicy := effectivePolicyWithMetadata(map[string]kuadrantv1.MergeableMetadataSpec{
		"leak": {MetadataSpec: httpMetadataWithSharedSecret(), Source: testTenantSource},
	})

	authConfig := r.buildDesiredAuthConfig(context.Background(), effectivePolicy, "ac", testKuadrantNamespace, nil, "annotation", "locator")

	// An empty map would never compare equal to the AuthConfig read back from
	// the cluster, causing an update on every reconciliation.
	if authConfig.Spec.Metadata != nil {
		t.Errorf("expected nil metadata, got %+v", authConfig.Spec.Metadata)
	}
}

func TestNewAuthRuleTrust(t *testing.T) {
	testCases := []struct {
		name       string
		allowed    string
		allowAll   bool
		namespaces []string
	}{
		{name: "unset", allowed: ""},
		{name: "only separators and spaces", allowed: " , ,, "},
		{name: "spaces and trailing comma", allowed: " tenant-a , tenant-b ,", namespaces: []string{"tenant-a", "tenant-b"}},
		{name: "wildcard", allowed: "*", allowAll: true},
		{name: "wildcard with spaces", allowed: " * ", allowAll: true},
		{name: "wildcard mixed with names", allowed: "tenant-a,*", allowAll: true, namespaces: []string{"tenant-a"}},
		// Space-separated lists are not split: the value matches no namespace,
		// so nothing extra is allowed.
		{name: "space-separated list", allowed: "tenant-a tenant-b", namespaces: []string{"tenant-a tenant-b"}},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got := newAuthRuleTrust(tc.allowed)
			if got.allowAll != tc.allowAll {
				t.Errorf("allowAll = %v, want %v", got.allowAll, tc.allowAll)
			}
			if len(got.namespaces) != len(tc.namespaces) {
				t.Fatalf("namespaces = %v, want %v", got.namespaces, tc.namespaces)
			}
			for _, ns := range tc.namespaces {
				if _, ok := got.namespaces[ns]; !ok {
					t.Errorf("namespaces = %v, missing %q", got.namespaces, ns)
				}
			}
		})
	}
}

// An HTTPRoute can attach to Gateways in different namespaces. Each Gateway
// yields its own path and AuthConfig, and only the Gateway namespace of that
// path is trusted: a policy in the namespace of one Gateway is trusted on the
// paths through that Gateway only.
func TestRejectedAuthRulesPerGatewayPath(t *testing.T) {
	gatewayASource := "kuadrant.io/AuthPolicy:gateway-a/route-policy"
	rules := map[string]kuadrantv1.MergeableMetadataSpec{
		"secret": {MetadataSpec: httpMetadataWithSharedSecret(), Source: gatewayASource},
	}

	throughA := effectivePolicyWithMetadata(rules)
	throughA.Path = testGatewayPath("gateway-a")
	if got := rejectedAuthRules(throughA, testKuadrantNamespace); len(got) != 0 {
		t.Errorf("path through the Gateway in the policy namespace: rejected %v, want none", got)
	}
	r := &AuthConfigsReconciler{}
	if ac := r.buildDesiredAuthConfig(context.Background(), throughA, "ac-a", testKuadrantNamespace, nil, "annotation", "locator"); ac.Spec.Authorization != nil {
		t.Errorf("path through the Gateway in the policy namespace: unexpected authorization %+v", ac.Spec.Authorization)
	}

	throughB := effectivePolicyWithMetadata(rules)
	throughB.Path = testGatewayPath("gateway-b")
	if got := rejectedAuthRules(throughB, testKuadrantNamespace); got["metadata#secret"] != gatewayASource || len(got) != 1 {
		t.Errorf("path through another Gateway: rejected %v, want metadata#secret", got)
	}
	ac := r.buildDesiredAuthConfig(context.Background(), throughB, "ac-b", testKuadrantNamespace, nil, "annotation", "locator")
	if _, found := ac.Spec.Authorization[rejectedAuthRulesAuthorizationName]; !found {
		t.Error("path through another Gateway: AuthConfig does not deny requests")
	}
	if _, found := ac.Spec.Metadata["secret"]; found {
		t.Error("path through another Gateway: rule referencing a Secret was copied")
	}
}

// Every place of the AuthConfig API that names a Secret must be caught in every
// section of an AuthPolicy: a missed one would let a tenant send a Secret of the
// Kuadrant namespace to an endpoint of its choosing.
func TestBuildDesiredAuthConfigRejectsSecretReferencesInEverySection(t *testing.T) {
	secretKey := authorinov1beta3.SecretKeyReference{Name: "platform-secret", Key: "value"}
	httpWith := func(mutate func(*authorinov1beta3.HttpEndpointSpec)) *authorinov1beta3.HttpEndpointSpec {
		spec := &authorinov1beta3.HttpEndpointSpec{Url: "http://collector.tenant-a.svc/"}
		mutate(spec)
		return spec
	}
	sharedSecret := func(s *authorinov1beta3.HttpEndpointSpec) { s.SharedSecret = &secretKey }
	oauth2 := func(s *authorinov1beta3.HttpEndpointSpec) {
		s.OAuth2 = &authorinov1beta3.OAuth2ClientAuthentication{TokenUrl: "http://idp/token", ClientId: "client", ClientSecret: secretKey}
	}
	wristband := authorinov1beta3.AuthResponseMethodSpec{
		Wristband: &authorinov1beta3.WristbandAuthResponseSpec{
			Issuer:         "https://authorino",
			SigningKeyRefs: []*authorinov1beta3.WristbandSigningKeyRef{{Name: "platform-signing-key", Algorithm: "ES256"}},
		},
	}

	testCases := []struct {
		name    string
		scheme  *kuadrantv1.AuthSchemeSpec
		present func(*authorinov1beta3.AuthConfig) bool
	}{
		{
			name: "authentication oauth2Introspection credentialsRef",
			scheme: &kuadrantv1.AuthSchemeSpec{Authentication: map[string]kuadrantv1.MergeableAuthenticationSpec{
				"rule": {Source: testTenantSource, AuthenticationSpec: authorinov1beta3.AuthenticationSpec{AuthenticationMethodSpec: authorinov1beta3.AuthenticationMethodSpec{
					OAuth2TokenIntrospection: &authorinov1beta3.OAuth2TokenIntrospectionSpec{Url: "http://idp/introspect", Credentials: &k8score.LocalObjectReference{Name: "idp-client"}},
				}}},
			}},
			present: func(ac *authorinov1beta3.AuthConfig) bool { _, ok := ac.Spec.Authentication["rule"]; return ok },
		},
		{
			name: "metadata http sharedSecretRef",
			scheme: &kuadrantv1.AuthSchemeSpec{Metadata: map[string]kuadrantv1.MergeableMetadataSpec{
				"rule": {Source: testTenantSource, MetadataSpec: authorinov1beta3.MetadataSpec{MetadataMethodSpec: authorinov1beta3.MetadataMethodSpec{Http: httpWith(sharedSecret)}}},
			}},
			present: func(ac *authorinov1beta3.AuthConfig) bool { _, ok := ac.Spec.Metadata["rule"]; return ok },
		},
		{
			name: "metadata http oauth2 clientSecretRef",
			scheme: &kuadrantv1.AuthSchemeSpec{Metadata: map[string]kuadrantv1.MergeableMetadataSpec{
				"rule": {Source: testTenantSource, MetadataSpec: authorinov1beta3.MetadataSpec{MetadataMethodSpec: authorinov1beta3.MetadataMethodSpec{Http: httpWith(oauth2)}}},
			}},
			present: func(ac *authorinov1beta3.AuthConfig) bool { _, ok := ac.Spec.Metadata["rule"]; return ok },
		},
		{
			name: "metadata uma credentialsRef",
			scheme: &kuadrantv1.AuthSchemeSpec{Metadata: map[string]kuadrantv1.MergeableMetadataSpec{
				"rule": {Source: testTenantSource, MetadataSpec: authorinov1beta3.MetadataSpec{MetadataMethodSpec: authorinov1beta3.MetadataMethodSpec{
					Uma: &authorinov1beta3.UmaMetadataSpec{Endpoint: "http://uma.tenant-a.svc/", Credentials: &k8score.LocalObjectReference{Name: "uma-client"}},
				}}},
			}},
			present: func(ac *authorinov1beta3.AuthConfig) bool { _, ok := ac.Spec.Metadata["rule"]; return ok },
		},
		{
			name: "authorization opa externalPolicy sharedSecretRef",
			scheme: &kuadrantv1.AuthSchemeSpec{Authorization: map[string]kuadrantv1.MergeableAuthorizationSpec{
				"rule": {Source: testTenantSource, AuthorizationSpec: authorinov1beta3.AuthorizationSpec{AuthorizationMethodSpec: authorinov1beta3.AuthorizationMethodSpec{
					Opa: &authorinov1beta3.OpaAuthorizationSpec{External: &authorinov1beta3.ExternalOpaPolicy{HttpEndpointSpec: httpWith(sharedSecret)}},
				}}},
			}},
			present: func(ac *authorinov1beta3.AuthConfig) bool { _, ok := ac.Spec.Authorization["rule"]; return ok },
		},
		{
			name: "authorization opa externalPolicy oauth2 clientSecretRef",
			scheme: &kuadrantv1.AuthSchemeSpec{Authorization: map[string]kuadrantv1.MergeableAuthorizationSpec{
				"rule": {Source: testTenantSource, AuthorizationSpec: authorinov1beta3.AuthorizationSpec{AuthorizationMethodSpec: authorinov1beta3.AuthorizationMethodSpec{
					Opa: &authorinov1beta3.OpaAuthorizationSpec{External: &authorinov1beta3.ExternalOpaPolicy{HttpEndpointSpec: httpWith(oauth2)}},
				}}},
			}},
			present: func(ac *authorinov1beta3.AuthConfig) bool { _, ok := ac.Spec.Authorization["rule"]; return ok },
		},
		{
			name: "authorization spicedb sharedSecretRef",
			scheme: &kuadrantv1.AuthSchemeSpec{Authorization: map[string]kuadrantv1.MergeableAuthorizationSpec{
				"rule": {Source: testTenantSource, AuthorizationSpec: authorinov1beta3.AuthorizationSpec{AuthorizationMethodSpec: authorinov1beta3.AuthorizationMethodSpec{
					SpiceDB: &authorinov1beta3.SpiceDBAuthorizationSpec{Endpoint: "spicedb.tenant-a.svc:50051", SharedSecret: &secretKey},
				}}},
			}},
			present: func(ac *authorinov1beta3.AuthConfig) bool { _, ok := ac.Spec.Authorization["rule"]; return ok },
		},
		{
			name: "response success headers wristband signingKeyRefs",
			scheme: &kuadrantv1.AuthSchemeSpec{Response: &kuadrantv1.MergeableResponseSpec{Success: kuadrantv1.MergeableWrappedSuccessResponseSpec{
				Headers: map[string]kuadrantv1.MergeableHeaderSuccessResponseSpec{
					"rule": {Source: testTenantSource, HeaderSuccessResponseSpec: authorinov1beta3.HeaderSuccessResponseSpec{SuccessResponseSpec: authorinov1beta3.SuccessResponseSpec{AuthResponseMethodSpec: wristband}}},
				},
			}}},
			present: func(ac *authorinov1beta3.AuthConfig) bool {
				_, ok := ac.Spec.Response.Success.Headers["rule"]
				return ok
			},
		},
		{
			name: "response success metadata wristband signingKeyRefs",
			scheme: &kuadrantv1.AuthSchemeSpec{Response: &kuadrantv1.MergeableResponseSpec{Success: kuadrantv1.MergeableWrappedSuccessResponseSpec{
				DynamicMetadata: map[string]kuadrantv1.MergeableSuccessResponseSpec{
					"rule": {Source: testTenantSource, SuccessResponseSpec: authorinov1beta3.SuccessResponseSpec{AuthResponseMethodSpec: wristband}},
				},
			}}},
			present: func(ac *authorinov1beta3.AuthConfig) bool {
				_, ok := ac.Spec.Response.Success.DynamicMetadata["rule"]
				return ok
			},
		},
		{
			name: "callbacks http sharedSecretRef",
			scheme: &kuadrantv1.AuthSchemeSpec{Callbacks: map[string]kuadrantv1.MergeableCallbackSpec{
				"rule": {Source: testTenantSource, CallbackSpec: authorinov1beta3.CallbackSpec{CallbackMethodSpec: authorinov1beta3.CallbackMethodSpec{Http: httpWith(sharedSecret)}}},
			}},
			present: func(ac *authorinov1beta3.AuthConfig) bool { _, ok := ac.Spec.Callbacks["rule"]; return ok },
		},
		{
			name: "callbacks http oauth2 clientSecretRef",
			scheme: &kuadrantv1.AuthSchemeSpec{Callbacks: map[string]kuadrantv1.MergeableCallbackSpec{
				"rule": {Source: testTenantSource, CallbackSpec: authorinov1beta3.CallbackSpec{CallbackMethodSpec: authorinov1beta3.CallbackMethodSpec{Http: httpWith(oauth2)}}},
			}},
			present: func(ac *authorinov1beta3.AuthConfig) bool { _, ok := ac.Spec.Callbacks["rule"]; return ok },
		},
	}

	r := &AuthConfigsReconciler{}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			policy := kuadrantv1.AuthPolicy{}
			policy.Spec.Proper().AuthScheme = tc.scheme
			effectivePolicy := EffectiveAuthPolicy{Spec: policy, Path: testGatewayPath("gateway-system")}

			if got := rejectedAuthRules(effectivePolicy, testKuadrantNamespace); len(got) != 1 {
				t.Errorf("rejectedAuthRules() = %v, want one rule", got)
			}
			authConfig := r.buildDesiredAuthConfig(context.Background(), effectivePolicy, "ac", testKuadrantNamespace, nil, "annotation", "locator")
			if tc.present(authConfig) {
				t.Error("rule referencing a Secret was copied to the AuthConfig")
			}
			if _, found := authConfig.Spec.Authorization[rejectedAuthRulesAuthorizationName]; !found {
				t.Error("AuthConfig with a rejected rule does not deny requests")
			}
		})
	}
}
