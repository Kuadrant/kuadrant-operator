//go:build unit

package controllers

import (
	"context"
	"strings"
	"testing"

	authorinov1beta3 "github.com/kuadrant/authorino/api/v1beta3"
	"github.com/kuadrant/policy-machinery/machinery"
	k8score "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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
