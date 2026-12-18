package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"reflect"
	"slices"
	"strings"

	authorinov1beta3 "github.com/kuadrant/authorino/api/v1beta3"
	"github.com/kuadrant/policy-machinery/machinery"
	"github.com/samber/lo"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	gatewayapiv1 "sigs.k8s.io/gateway-api/apis/v1"
	gatewayapiv1alpha2 "sigs.k8s.io/gateway-api/apis/v1alpha2"

	kuadrantv1 "github.com/kuadrant/kuadrant-operator/api/v1"
	"github.com/kuadrant/kuadrant-operator/cmd/extensions/oidc-policy/api/v1alpha1"
	"github.com/kuadrant/kuadrant-operator/internal/kuadrant"
	"github.com/kuadrant/kuadrant-operator/internal/utils"
	extcontroller "github.com/kuadrant/kuadrant-operator/pkg/extension/controller"
	"github.com/kuadrant/kuadrant-operator/pkg/extension/types"
)

type OIDCPolicyReconciler struct {
	types.ExtensionBase
	kCtx types.KuadrantCtx
}

type ingressGatewayInfo struct {
	Hostname  string                    `json:"hostname"`
	Name      string                    `json:"name"`
	Namespace string                    `json:"namespace"`
	Protocol  gatewayapiv1.ProtocolType `json:"protocol"`
	Port      int32                     `json:"port"`
	url       *url.URL

	// ListenerHostnames has the hostname of every HTTP and HTTPS listener, empty for listeners without one.
	ListenerHostnames []string `json:"listenerHostnames"`
}

const ingressGatewayExpression = `{"protocol": self.findGateways()[0].spec.listeners[0].protocol,
		"hostname": self.findGateways()[0].spec.listeners[0].hostname,
		"port": self.findGateways()[0].spec.listeners[0].port,
		"name": self.findGateways()[0].metadata.name,
		"namespace": self.findGateways()[0].metadata.namespace,
		"listenerHostnames": self.findGateways()[0].spec.listeners.filter(l, l.protocol in ['HTTP', 'HTTPS']).map(l, l.hostname)}`

// isExactHost reports whether h is a real host name, not empty and not a wildcard pattern
// like "*.example.com" (which is valid on a Gateway listener but not in a URL or cookie).
func isExactHost(h string) bool {
	return h != "" && !strings.Contains(h, "*")
}

// publicHost returns the host used for cookie domains and the callback route.
// An exact listener hostname is kept as is. A wildcard or empty one is replaced by
// the host of spec.provider.redirectURI, lowercased because Gateway API hostnames
// must be lowercase. It returns an ErrInvalid when no exact host is available.
func publicHost(pol *v1alpha1.OIDCPolicy, igw *ingressGatewayInfo) (string, error) {
	var redirectHost string
	if redirectURI := pol.Spec.Provider.RedirectURI; redirectURI != "" {
		u, err := url.Parse(redirectURI)
		if err != nil {
			return "", err
		}
		if !isExactHost(u.Hostname()) {
			return "", kuadrant.NewErrInvalid("OIDCPolicy", fmt.Errorf("spec.provider.redirectURI %q must use an exact hostname", redirectURI))
		}
		redirectHost = strings.ToLower(u.Hostname())
	}
	if isExactHost(igw.Hostname) {
		return igw.Hostname, nil
	}
	if redirectHost == "" {
		return "", kuadrant.NewErrInvalid("OIDCPolicy", fmt.Errorf("gateway %s/%s listener hostname %q is not an exact host, set spec.provider.redirectURI", igw.Namespace, igw.Name, igw.Hostname))
	}
	// The host ends up in HTTPRoute.spec.hostnames, which only accepts DNS-1123 names.
	if errs := validation.IsDNS1123Subdomain(redirectHost); len(errs) > 0 {
		return "", kuadrant.NewErrInvalid("OIDCPolicy", fmt.Errorf("spec.provider.redirectURI host %q is not a valid route hostname: %s", redirectHost, strings.Join(errs, ", ")))
	}
	// The callback route can attach to any HTTP or HTTPS listener of the gateway, not just the first one.
	if !slices.ContainsFunc(igw.ListenerHostnames, func(h string) bool {
		return h == "" || utils.Name(redirectHost).SubsetOf(utils.Name(h))
	}) {
		return "", kuadrant.NewErrInvalid("OIDCPolicy", fmt.Errorf("spec.provider.redirectURI host %q does not match any HTTP or HTTPS listener of gateway %s/%s", redirectHost, igw.Namespace, igw.Name))
	}
	return redirectHost, nil
}

// checkAppHost returns an ErrInvalid when the cookies set for the redirectURI host
// can't reach every hostname of the target HTTPRoute, because login can't finish on the others.
func (r *OIDCPolicyReconciler) checkAppHost(ctx context.Context, pol *v1alpha1.OIDCPolicy, igw *ingressGatewayInfo) error {
	if isExactHost(igw.Hostname) || pol.Spec.TargetRef.Kind != gatewayapiv1.Kind(machinery.HTTPRouteGroupKind.Kind) {
		return nil
	}
	host, err := publicHost(pol, igw)
	if err != nil {
		return err
	}
	route := &gatewayapiv1.HTTPRoute{}
	if err := r.Client.Get(ctx, client.ObjectKey{Namespace: pol.Namespace, Name: string(pol.Spec.TargetRef.Name)}, route); err != nil {
		return err
	}
	i := slices.IndexFunc(route.Spec.Hostnames, func(h gatewayapiv1.Hostname) bool {
		return string(h) != host && !strings.HasSuffix(string(h), "."+host)
	})
	if i < 0 {
		return nil
	}
	return kuadrant.NewErrInvalid("OIDCPolicy", fmt.Errorf("cookies for spec.provider.redirectURI host %q can't reach hostname %q of HTTPRoute %s/%s, every route hostname must be that host or one of its subdomains", host, route.Spec.Hostnames[i], route.Namespace, route.Name))
}

func (g *ingressGatewayInfo) GetURL() *url.URL {
	if g.url == nil {
		host := g.Hostname
		// Include port if it's not the standard port for the protocol
		if (g.Protocol == gatewayapiv1.HTTPProtocolType && g.Port != 80) ||
			(g.Protocol == gatewayapiv1.HTTPSProtocolType && g.Port != 443) {
			host = fmt.Sprintf("%s:%d", g.Hostname, g.Port)
		}
		g.url = &url.URL{
			Scheme: strings.ToLower(string(g.Protocol)),
			Host:   host,
		}
	}
	return g.url
}

func NewOIDCPolicyReconciler() *OIDCPolicyReconciler {
	return &OIDCPolicyReconciler{}
}

func (r *OIDCPolicyReconciler) WithKuadrantCtx(kCtx types.KuadrantCtx) *OIDCPolicyReconciler {
	r.kCtx = kCtx
	return r
}

// extension permissions
//+kubebuilder:rbac:groups=extensions.kuadrant.io,resources=oidcpolicies,verbs=get;list;watch;update;patch
//+kubebuilder:rbac:groups=extensions.kuadrant.io,resources=oidcpolicies/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=extensions.kuadrant.io,resources=oidcpolicies/finalizers,verbs=update

// kuadrant permissions
//+kubebuilder:rbac:groups=kuadrant.io,resources=authpolicies,verbs=get;create;list;watch;update;patch
//+kubebuilder:rbac:groups=kuadrant.io,resources=authpolicies/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=kuadrant.io,resources=authpolicies/finalizers,verbs=update

// gateway-api permissions
//+kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=httproutes,verbs=get;create;list;watch;update;patch
//+kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=httproutes/status,verbs=get;update;patch

// TODO: Current OIDC Workflow works only for Browser apps and Native apps that manage the Auth via browser
// TODO: It only implements Authentication using the Authorization Code Flow (Recommended). Missing Implicit and Hybrid Flow
// TODO: Expand TokenSource to work with credentials other than cookie

func (r *OIDCPolicyReconciler) Reconcile(ctx context.Context, request reconcile.Request, kCtx types.KuadrantCtx) (reconcile.Result, error) {
	if err := r.Configure(ctx); err != nil {
		return reconcile.Result{}, fmt.Errorf("failed to configure extension: %w", err)
	}
	r.WithKuadrantCtx(kCtx)

	r.Logger.Info("Reconciling OIDCPolicy")

	oidcPolicy := &v1alpha1.OIDCPolicy{}
	if err := r.Client.Get(ctx, request.NamespacedName, oidcPolicy); err != nil {
		if errors.IsNotFound(err) {
			r.Logger.Error(err, "OIDCPolicy not found")
			return reconcile.Result{}, nil
		}
		r.Logger.Error(err, "Failed to get OIDCPolicy")
		return reconcile.Result{}, err
	}

	if oidcPolicy.GetDeletionTimestamp() != nil {
		r.Logger.Info("OIDCPolicy marked to be deleted")
		return ctrl.Result{}, nil
	}

	ingressGatewayData, err := extcontroller.Resolve[ingressGatewayInfo](
		ctx,
		kCtx,
		oidcPolicy,
		ingressGatewayExpression,
		true)

	if err != nil {
		r.Logger.Error(err, "Failed to resolve ingress gateway info")
		return reconcile.Result{}, err
	}

	r.Logger.V(1).Info("Resolving ingress gateway info", "ingressGatewayData", ingressGatewayData)

	oidcPolicyStatus, specErr := r.reconcileSpec(ctx, oidcPolicy, &ingressGatewayData)
	statusResult, statusErr := r.reconcileStatus(ctx, oidcPolicy, oidcPolicyStatus)

	if specErr != nil {
		return ctrl.Result{}, specErr
	}

	if statusErr != nil {
		return ctrl.Result{}, statusErr
	}

	if statusResult.RequeueAfter > 0 {
		r.Logger.Info("Reconciling status not finished. Requeueing.")
		return statusResult, nil
	}

	r.Logger.Info("successfully reconciled")
	return reconcile.Result{}, nil
}

func (r *OIDCPolicyReconciler) reconcileSpec(ctx context.Context, pol *v1alpha1.OIDCPolicy, igw *ingressGatewayInfo) (*v1alpha1.OIDCPolicyStatus, error) {
	if err := r.checkAppHost(ctx, pol, igw); err != nil {
		r.Logger.Error(err, "Failed to check the app host")
		return calculateErrorStatus(pol, err), err
	}

	// Reconcile AuthPolicy for the oidc policy http route
	mainAuthPol, err := r.reconcileMainAuthPolicy(ctx, pol, igw)
	if err != nil {
		r.Logger.Error(err, "Failed to reconcile main AuthPolicy")
		return calculateErrorStatus(pol, err), err
	}

	// Reconcile HTTPRoute for the callback for exchanging code/token
	if err = r.reconcileCallbackHTTPRoute(ctx, pol, igw); err != nil {
		r.Logger.Error(err, "Failed to reconcile callback HTTPRoute")
		return calculateErrorStatus(pol, err), err
	}
	// Reconcile AuthPolicy for the Token exchange flow with metadata http call
	callbackPol, err := r.reconcileCallbackAuthPolicy(ctx, pol, igw)
	if err != nil {
		r.Logger.Error(err, "Failed to reconcile callback AuthPolicy")
		return calculateErrorStatus(pol, err), err
	}

	// Check if AuthPolicies are enforced
	for _, enforcedErr := range []error{
		isAuthPolicyEnforced(mainAuthPol),
		isAuthPolicyEnforced(callbackPol),
	} {
		if enforcedErr != nil {
			return calculateEnforcedStatus(pol, enforcedErr), nil
		}
	}

	return calculateEnforcedStatus(pol, nil),
		nil
}

func (r *OIDCPolicyReconciler) reconcileStatus(ctx context.Context, pol *v1alpha1.OIDCPolicy, newStatus *v1alpha1.OIDCPolicyStatus) (ctrl.Result, error) {
	equalStatus := pol.Status.Equals(newStatus, r.Logger)
	r.Logger.Info("Status", "status is different", !equalStatus)
	r.Logger.Info("Status", "generation is different", pol.Generation != pol.Status.ObservedGeneration)
	if equalStatus && pol.Generation == pol.Status.ObservedGeneration {
		// Steady state
		r.Logger.Info("Status was not updated")
		return reconcile.Result{}, nil
	}

	r.Logger.V(1).Info("Updating Status", "sequence no:", fmt.Sprintf("sequence No: %v->%v", pol.Status.ObservedGeneration, newStatus.ObservedGeneration))

	pol.Status = *newStatus
	updateErr := r.Client.Status().Update(ctx, pol)
	if updateErr != nil {
		// Ignore conflicts, resource might just be outdated.
		if errors.IsConflict(updateErr) {
			r.Logger.Info("Failed to update status: resource might just be outdated")
			//nolint:staticcheck
			return reconcile.Result{Requeue: true}, nil
		}

		return reconcile.Result{}, fmt.Errorf("failed to update status: %w", updateErr)
	}
	return ctrl.Result{}, nil
}

func (r *OIDCPolicyReconciler) reconcileMainAuthPolicy(ctx context.Context, pol *v1alpha1.OIDCPolicy, igw *ingressGatewayInfo) (*kuadrantv1.AuthPolicy, error) {
	desiredAuthPol, err := buildMainAuthPolicy(pol, igw)
	if err != nil {
		r.Logger.Error(err, "Failed to build main AuthPolicy")
		return nil, err
	}
	err = controllerutil.SetControllerReference(pol, desiredAuthPol, r.Scheme)
	if err != nil {
		r.Logger.Error(err, "Error setting OwnerReference on AuthPolicy")
		return nil, err
	}
	authPolicyMutators := make([]authPolicyMutateFn, 0, 1)
	authPolicyMutators = append(authPolicyMutators, authPolicySpecMutator)
	policyMutator := authPolicyMutator(authPolicyMutators...)

	reconciledPol, err := r.reconcileAuthPolicy(ctx, desiredAuthPol, policyMutator)
	if err != nil {
		r.Logger.Error(err, "Error reconciling OIDC Main AuthPolicy")
		return nil, err
	}

	r.Logger.Info("Successfully reconciled OIDC Main AuthPolicy")
	return reconciledPol, nil
}

func (r *OIDCPolicyReconciler) reconcileCallbackAuthPolicy(ctx context.Context, pol *v1alpha1.OIDCPolicy, igw *ingressGatewayInfo) (*kuadrantv1.AuthPolicy, error) {
	desiredAuthPol, err := buildCallbackAuthPolicy(pol, igw)
	if err != nil {
		return nil, err
	}
	err = controllerutil.SetControllerReference(pol, desiredAuthPol, r.Scheme)
	if err != nil {
		r.Logger.Error(err, "Error setting OwnerReference on callback AuthPolicy")
		return nil, err
	}

	authPolicyMutators := make([]authPolicyMutateFn, 0, 1)
	authPolicyMutators = append(authPolicyMutators, authPolicySpecMutator)
	policyMutator := authPolicyMutator(authPolicyMutators...)

	reconciledPol, err := r.reconcileAuthPolicy(ctx, desiredAuthPol, policyMutator)
	if err != nil {
		r.Logger.Error(err, "Error reconciling OIDC Callback AuthPolicy")
		return nil, err
	}

	r.Logger.Info("Successfully reconciled OIDC Callback AuthPolicy")
	return reconciledPol, nil
}

func (r *OIDCPolicyReconciler) reconcileCallbackHTTPRoute(ctx context.Context, pol *v1alpha1.OIDCPolicy, igw *ingressGatewayInfo) error {
	desiredHTTPRoute := buildCallbackHTTPRoute(pol, igw)

	err := controllerutil.SetControllerReference(pol, desiredHTTPRoute, r.Scheme)
	if err != nil {
		r.Logger.Error(err, "Error setting OwnerReference on callback HTTPRoute")
		return err
	}

	httpRouteMutators := make([]httpRouteMutateFn, 0, 2)
	httpRouteMutators = append(httpRouteMutators, httpObjectMetaRouteMutator, httpSpecRouteMutator)
	routeMutator := httpRouteMutator(httpRouteMutators...)

	if err = r.reconcileHTTPRoute(ctx, desiredHTTPRoute, routeMutator); err != nil {
		r.Logger.Error(err, "Error reconciling OIDC Callback HTTPRoute")
		return err
	}

	r.Logger.Info("Successfully reconciled OIDC Callback HTTPRoute")
	return nil
}

func (r *OIDCPolicyReconciler) reconcileAuthPolicy(ctx context.Context, desired *kuadrantv1.AuthPolicy, mutatefn types.MutateFn) (*kuadrantv1.AuthPolicy, error) {
	obj, err := r.kCtx.ReconcileObject(ctx, &kuadrantv1.AuthPolicy{}, desired, mutatefn)
	return obj.(*kuadrantv1.AuthPolicy), err
}

func (r *OIDCPolicyReconciler) reconcileHTTPRoute(ctx context.Context, desired *gatewayapiv1.HTTPRoute, mutatefn types.MutateFn) error {
	_, err := r.kCtx.ReconcileObject(ctx, &gatewayapiv1.HTTPRoute{}, desired, mutatefn)
	return err
}

// claimPredicate builds the CEL predicate that matches a configured claim against
// the JWT identity. A scalar claim (the common case, e.g. email, sub, email_verified)
// is matched by equality; a list-valued claim (e.g. groups, roles) is matched by
// membership. The combined expression covers both because CEL `==` between mismatched
// types yields false rather than erroring, so the `in` branch only applies when the
// claim is actually a list.
//
// Accessing a missing field with dot notation raises a no_such_field error in CEL
// rather than yielding false, so the predicate is guarded with has() on the identity
// and the claim key; a token that lacks the claim then evaluates to false instead of
// failing the whole authorization expression.
func claimPredicate(k, v string) string {
	return fmt.Sprintf(`has(auth.identity) && has(auth.identity.%s) && (auth.identity.%s == "%s" || (type(auth.identity.%s) == list && "%s" in auth.identity.%s))`, k, k, v, k, v, k)
}

func buildTargetCookieExpression(hostname string, protocol gatewayapiv1.ProtocolType) string {
	return fmt.Sprintf(`
"target=" + request.url_path + (has(request.query) && request.query != "" ? "?" + request.query : "") + "; domain=%s; HttpOnly; %s SameSite=Lax; Path=/; Max-Age=3600"`, hostname, getSecureFlag(protocol))
}

func buildMainAuthPolicy(pol *v1alpha1.OIDCPolicy, igw *ingressGatewayInfo) (*kuadrantv1.AuthPolicy, error) {
	host, err := publicHost(pol, igw)
	if err != nil {
		return nil, err
	}
	authorizeURL, err := pol.GetAuthorizeURL(igw.GetURL())
	if err != nil {
		return nil, err
	}
	serializedAuthorizeURL, err := json.Marshal(authorizeURL)
	if err != nil {
		return nil, err
	}

	setCookie := buildTargetCookieExpression(host, igw.Protocol)

	var authorization = map[string]kuadrantv1.MergeableAuthorizationSpec{}
	var authPatterns []authorinov1beta3.PatternExpressionOrRef
	claims := pol.GetClaims()

	if len(claims) > 0 {
		for k, v := range claims {
			authPatterns = append(authPatterns, authorinov1beta3.PatternExpressionOrRef{
				CelPredicate: authorinov1beta3.CelPredicate{
					Predicate: claimPredicate(k, v),
				},
			})
		}
		authorization = map[string]kuadrantv1.MergeableAuthorizationSpec{
			"oidc": {
				AuthorizationSpec: authorinov1beta3.AuthorizationSpec{
					CommonEvaluatorSpec: authorinov1beta3.CommonEvaluatorSpec{
						Conditions: []authorinov1beta3.PatternExpressionOrRef{
							{
								CelPredicate: authorinov1beta3.CelPredicate{},
							},
						},
					},
					AuthorizationMethodSpec: authorinov1beta3.AuthorizationMethodSpec{
						PatternMatching: &authorinov1beta3.PatternMatchingAuthorizationSpec{
							Patterns: authPatterns,
						},
					},
				},
			},
		}
		if pol.Spec.Provider.IssuerURL != "" {
			authorization["oidc"].Conditions[0].Predicate = fmt.Sprintf(`auth.identity.iss == "%s"`, pol.Spec.Provider.IssuerURL)
		}
	}

	p := &kuadrantv1.AuthPolicy{
		TypeMeta: metav1.TypeMeta{
			Kind:       "AuthPolicy",
			APIVersion: kuadrantv1.GroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      pol.Name,
			Namespace: pol.Namespace,
		},
		Spec: kuadrantv1.AuthPolicySpec{
			TargetRef: pol.Spec.TargetRef,
			Overrides: &kuadrantv1.MergeableAuthPolicySpec{
				Strategy: "merge",
				AuthPolicySpecProper: kuadrantv1.AuthPolicySpecProper{
					AuthScheme: &kuadrantv1.AuthSchemeSpec{
						Authentication: map[string]kuadrantv1.MergeableAuthenticationSpec{
							"oidc": {
								AuthenticationSpec: authorinov1beta3.AuthenticationSpec{
									AuthenticationMethodSpec: authorinov1beta3.AuthenticationMethodSpec{
										Jwt: &authorinov1beta3.JwtAuthenticationSpec{},
									},
									Credentials: credentialsSource(pol.GetTokenSource()),
								},
							},
						},
						Authorization: authorization,
						Response: &kuadrantv1.MergeableResponseSpec{
							Unauthenticated: &kuadrantv1.MergeableDenyWithSpec{
								DenyWithSpec: authorinov1beta3.DenyWithSpec{
									Code: 302,
									Headers: map[string]authorinov1beta3.ValueOrSelector{
										"location": {
											Value: runtime.RawExtension{
												Raw: serializedAuthorizeURL,
											},
										},
										"set-cookie": {
											Expression: authorinov1beta3.CelExpression(setCookie),
										},
									},
								},
							},
						},
					},
				},
			},
		},
	}
	if pol.Spec.Provider.IssuerURL != "" {
		p.Spec.Overrides.AuthScheme.Authentication["oidc"].Jwt.IssuerUrl = pol.Spec.Provider.IssuerURL
	} else {
		p.Spec.Overrides.AuthScheme.Authentication["oidc"].Jwt.JwksUrl = pol.Spec.Provider.JwksURL
	}

	return p, nil
}

func buildCallbackHTTPRoute(pol *v1alpha1.OIDCPolicy, igw *ingressGatewayInfo) *gatewayapiv1.HTTPRoute {
	pathMatch := gatewayapiv1.PathMatchPathPrefix
	path := v1alpha1.DefaultCallbackPath
	gwName := gatewayapiv1.ObjectName(igw.Name)
	gwNamespace := gatewayapiv1.Namespace(igw.Namespace)

	// With a wildcard or empty listener hostname the route would inherit "*.example.com".
	// Gateways like Istio then only serve it on hosts that have no route of their own,
	// so the callback 404s on the app host. Pin it to the app host instead.
	var hostnames []gatewayapiv1.Hostname
	if !isExactHost(igw.Hostname) {
		if host, err := publicHost(pol, igw); err == nil {
			hostnames = []gatewayapiv1.Hostname{gatewayapiv1.Hostname(host)}
		}
	}

	return &gatewayapiv1.HTTPRoute{
		TypeMeta: metav1.TypeMeta{
			Kind:       machinery.HTTPRouteGroupKind.Kind,
			APIVersion: gatewayapiv1.GroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      pol.Name + "-callback",
			Namespace: pol.Namespace,
		},
		Spec: gatewayapiv1.HTTPRouteSpec{
			CommonRouteSpec: gatewayapiv1.CommonRouteSpec{
				ParentRefs: []gatewayapiv1.ParentReference{
					{
						Name:      gwName,
						Namespace: &gwNamespace,
					},
				},
			},
			Hostnames: hostnames,
			Rules: []gatewayapiv1.HTTPRouteRule{
				{
					Matches: []gatewayapiv1.HTTPRouteMatch{
						{
							Path: ptr.To(gatewayapiv1.HTTPPathMatch{
								Type:  &pathMatch,
								Value: &path,
							}),
						},
					},
				},
			},
		},
	}
}

func buildOpaAuthorizationRule(baseURL *url.URL, igwURL *url.URL, authorizeURL string) string {
	return fmt.Sprintf(`cookies := { name: value | raw_cookies := input.request.headers.cookie; cookie_parts := split(raw_cookies, ";"); part := cookie_parts[_]; trimmed := trim(part, " "); eq_idx := indexof(trimmed, "="); eq_idx != -1; name := trim(substring(trimmed, 0, eq_idx), " "); value := trim(substring(trimmed, eq_idx + 1, -1), " ")}
location := concat("", ["%s", cookies.target]) { input.auth.metadata.token.id_token; cookies.target }
location := "%s" { input.auth.metadata.token.id_token; not cookies.target }
location := "%s" { not input.auth.metadata.token.id_token }
allow = true`, baseURL, igwURL, authorizeURL)
}

func buildCallbackAuthPolicy(pol *v1alpha1.OIDCPolicy, igw *ingressGatewayInfo) (*kuadrantv1.AuthPolicy, error) {
	host, err := publicHost(pol, igw)
	if err != nil {
		return nil, err
	}
	igwURL := igw.GetURL()
	tokenRequestURL, err := pol.GetTokenRequestURL()
	if err != nil {
		return nil, err
	}
	authorizeURL, err := pol.GetAuthorizeURL(igwURL)
	if err != nil {
		return nil, err
	}

	callBodyCelExpression, err := pol.GetTokenRequestBodyCelExpression(igwURL, nil) // Not passing any, but open to
	if err != nil {
		return nil, err
	}

	// Get the base URL for post-auth redirects (respects custom redirectURI if set)
	baseURL, err := pol.GetBaseURL(igwURL)
	if err != nil {
		return nil, err
	}

	callbackRoute := gatewayapiv1alpha2.LocalPolicyTargetReference{
		Group: gatewayapiv1alpha2.GroupName,
		Kind:  gatewayapiv1alpha2.Kind("HTTPRoute"),
		Name:  gatewayapiv1alpha2.ObjectName(pol.Name + "-callback"),
	}

	callbackMethod := authorinov1beta3.HttpMethod("POST")

	callbackBody := authorinov1beta3.ValueOrSelector{
		Expression: authorinov1beta3.CelExpression(callBodyCelExpression),
	}

	// The gateway URL is the default landing page after login. It is only a usable URL
	// when the listener hostname is exact, so fall back to the redirectURI base otherwise.
	landingURL := igwURL
	if !isExactHost(igw.Hostname) {
		landingURL = baseURL
	}

	opaAuthorizationRule := buildOpaAuthorizationRule(baseURL, landingURL, authorizeURL)

	return &kuadrantv1.AuthPolicy{
		TypeMeta: metav1.TypeMeta{
			Kind:       "AuthPolicy",
			APIVersion: kuadrantv1.GroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      pol.Name + "-callback",
			Namespace: pol.Namespace,
		},
		Spec: kuadrantv1.AuthPolicySpec{
			TargetRef: gatewayapiv1alpha2.LocalPolicyTargetReferenceWithSectionName{
				LocalPolicyTargetReference: callbackRoute,
			},
			Overrides: &kuadrantv1.MergeableAuthPolicySpec{
				Strategy: "merge",
				AuthPolicySpecProper: kuadrantv1.AuthPolicySpecProper{
					AuthScheme: &kuadrantv1.AuthSchemeSpec{
						Metadata: map[string]kuadrantv1.MergeableMetadataSpec{
							"token": {
								MetadataSpec: authorinov1beta3.MetadataSpec{
									CommonEvaluatorSpec: authorinov1beta3.CommonEvaluatorSpec{
										Conditions: []authorinov1beta3.PatternExpressionOrRef{
											{
												CelPredicate: authorinov1beta3.CelPredicate{
													Predicate: `request.query.split("&").map(entry, entry.split("=")).filter(pair, pair[0] == "code").map(pair, pair[1]).size() > 0`,
												},
											},
										},
									},
									MetadataMethodSpec: authorinov1beta3.MetadataMethodSpec{
										Http: &authorinov1beta3.HttpEndpointSpec{
											Url:    tokenRequestURL,
											Method: &callbackMethod,
											Body:   &callbackBody,
										},
									},
								},
							},
						},
						Authorization: map[string]kuadrantv1.MergeableAuthorizationSpec{
							"location": {
								AuthorizationSpec: authorinov1beta3.AuthorizationSpec{
									AuthorizationMethodSpec: authorinov1beta3.AuthorizationMethodSpec{
										Opa: &authorinov1beta3.OpaAuthorizationSpec{
											Rego:      opaAuthorizationRule,
											AllValues: true,
										},
									},
									CommonEvaluatorSpec: authorinov1beta3.CommonEvaluatorSpec{
										Priority: 1,
									},
								},
							},
							"deny": {
								AuthorizationSpec: authorinov1beta3.AuthorizationSpec{
									AuthorizationMethodSpec: authorinov1beta3.AuthorizationMethodSpec{
										Opa: &authorinov1beta3.OpaAuthorizationSpec{
											Rego: "allow = false",
										},
									},
									CommonEvaluatorSpec: authorinov1beta3.CommonEvaluatorSpec{
										Priority: 2,
									},
								},
							},
						},
						Response: &kuadrantv1.MergeableResponseSpec{
							Unauthorized: &kuadrantv1.MergeableDenyWithSpec{
								DenyWithSpec: authorinov1beta3.DenyWithSpec{
									Code:    302,
									Headers: credentialsHeader(pol.GetTokenSource(), host, igw.Protocol),
								},
							},
						},
					},
				},
			},
		},
	}, nil
}

type authPolicyMutateFn func(existing, desired *kuadrantv1.AuthPolicy) bool

func authPolicyMutator(opts ...authPolicyMutateFn) types.MutateFn {
	return func(desiredObj, existingObj client.Object) (bool, error) {
		existing, ok := existingObj.(*kuadrantv1.AuthPolicy)
		if !ok {
			return false, fmt.Errorf("%T is not a *kuadrantv1.AuthPolicy", existingObj)
		}
		desired, ok := desiredObj.(*kuadrantv1.AuthPolicy)
		if !ok {
			return false, fmt.Errorf("%T is not a *kuadrantv1.AuthPolicy", desiredObj)
		}

		update := false

		// Loop through each option
		for _, opt := range opts {
			tmpUpdate := opt(desired, existing)
			update = update || tmpUpdate
		}

		return update, nil
	}
}

func authPolicySpecMutator(existing, desired *kuadrantv1.AuthPolicy) bool {
	update := false

	if !reflect.DeepEqual(existing.Spec, desired.Spec) {
		existing.Spec = desired.Spec
		update = true
	}

	return update
}

type httpRouteMutateFn func(existing, desired *gatewayapiv1.HTTPRoute) bool

func httpRouteMutator(opts ...httpRouteMutateFn) types.MutateFn {
	return func(desiredObj, existingObj client.Object) (bool, error) {
		existing, ok := existingObj.(*gatewayapiv1.HTTPRoute)
		if !ok {
			return false, fmt.Errorf("%T is not a *gatewayapiv1.HTTPRoute", existingObj)
		}
		desired, ok := desiredObj.(*gatewayapiv1.HTTPRoute)
		if !ok {
			return false, fmt.Errorf("%T is not a *gatewayapiv1.HTTPRoute", desiredObj)
		}
		update := false
		for _, opt := range opts {
			tmpUpdate := opt(desired, existing)
			update = update || tmpUpdate
		}
		return update, nil
	}
}

func httpObjectMetaRouteMutator(existing, desired *gatewayapiv1.HTTPRoute) bool {
	update := false

	if !reflect.DeepEqual(existing.ObjectMeta, desired.ObjectMeta) {
		existing.ObjectMeta = desired.ObjectMeta
		update = true
	}

	return update
}

func httpSpecRouteMutator(existing, desired *gatewayapiv1.HTTPRoute) bool {
	update := false

	if !reflect.DeepEqual(existing.Spec, desired.Spec) {
		existing.Spec = desired.Spec
		update = true
	}

	return update
}

func credentialsSource(tokenSource *authorinov1beta3.Credentials) authorinov1beta3.Credentials {
	switch tokenSource.GetType() {
	case authorinov1beta3.AuthorizationHeaderCredentials:
		return authorinov1beta3.Credentials{AuthorizationHeader: &authorinov1beta3.Prefixed{Prefix: tokenSource.AuthorizationHeader.Prefix}}
	case authorinov1beta3.CustomHeaderCredentials:
		return authorinov1beta3.Credentials{CustomHeader: &authorinov1beta3.CustomHeader{Named: authorinov1beta3.Named{Name: tokenSource.CustomHeader.Name}}}
	case authorinov1beta3.QueryStringCredentials:
		return authorinov1beta3.Credentials{QueryString: &authorinov1beta3.Named{Name: tokenSource.QueryString.Name}}
	case authorinov1beta3.CookieCredentials:
		return authorinov1beta3.Credentials{Cookie: &authorinov1beta3.Named{Name: tokenSource.Cookie.Name}}
	default:
		return authorinov1beta3.Credentials{Cookie: &authorinov1beta3.Named{Name: v1alpha1.DefaultTokenSourceName}}
	}
}

func credentialsHeader(tokenSource *authorinov1beta3.Credentials, host string, protocol gatewayapiv1.ProtocolType) map[string]authorinov1beta3.ValueOrSelector {
	headers := make(map[string]authorinov1beta3.ValueOrSelector)
	headers["location"] = authorinov1beta3.ValueOrSelector{Expression: "auth.authorization.location.location"}
	switch tokenSource.GetType() {
	case authorinov1beta3.AuthorizationHeaderCredentials:
		headers["Authorization"] = authorinov1beta3.ValueOrSelector{Expression: authorinov1beta3.CelExpression(fmt.Sprintf(`"%s " + auth.metadata.token.id_token`, tokenSource.AuthorizationHeader.Prefix))}
	case authorinov1beta3.CustomHeaderCredentials:
		headers[tokenSource.CustomHeader.Name] = authorinov1beta3.ValueOrSelector{Expression: "auth.metadata.token.id_token"}
	case authorinov1beta3.CookieCredentials:
		headers["set-cookie"] = cookieHeader(tokenSource.Cookie.Name, host, protocol)
	default:
		headers["set-cookie"] = cookieHeader(v1alpha1.DefaultTokenSourceName, host, protocol)
	}
	return headers
}

func cookieHeader(cookieName, host string, protocol gatewayapiv1.ProtocolType) authorinov1beta3.ValueOrSelector {
	return authorinov1beta3.ValueOrSelector{Expression: authorinov1beta3.CelExpression(fmt.Sprintf(`
"%s=" + auth.metadata.token.id_token + "; domain=%s; HttpOnly; %s SameSite=Lax; Path=/; Max-Age=3600"
`, cookieName, host, getSecureFlag(protocol)))}
}

func getSecureFlag(protocol gatewayapiv1.ProtocolType) string {
	flag := ""
	if protocol == gatewayapiv1.HTTPSProtocolType {
		flag = "Secure;"
	}
	return flag
}

func isAuthPolicyEnforced(authPolicy *kuadrantv1.AuthPolicy) error {
	cond, found := lo.Find(authPolicy.Status.GetConditions(), func(c metav1.Condition) bool {
		return c.Type == string(types.PolicyConditionEnforced)
	})
	if !found || cond.Status == metav1.ConditionFalse {
		return fmt.Errorf("AuthPolicy %s is not enforced", authPolicy.Name)
	}
	return nil
}

func calculateErrorStatus(pol *v1alpha1.OIDCPolicy, specErr error) *v1alpha1.OIDCPolicyStatus {
	newStatus := &v1alpha1.OIDCPolicyStatus{
		ObservedGeneration: pol.Generation,
		// Copy initial conditions. Otherwise, status will always be updated
		Conditions: slices.Clone(pol.Status.Conditions),
	}
	meta.SetStatusCondition(&newStatus.Conditions, *extcontroller.AcceptedCondition(pol, specErr))
	meta.RemoveStatusCondition(&newStatus.Conditions, string(types.PolicyConditionEnforced))
	return newStatus
}

func calculateEnforcedStatus(pol *v1alpha1.OIDCPolicy, enforcedErr error) *v1alpha1.OIDCPolicyStatus {
	newStatus := &v1alpha1.OIDCPolicyStatus{
		ObservedGeneration: pol.Generation,
		// Copy initial conditions. Otherwise, status will always be updated
		Conditions: slices.Clone(pol.Status.Conditions),
	}

	meta.SetStatusCondition(&newStatus.Conditions, *extcontroller.AcceptedCondition(pol, nil))
	meta.SetStatusCondition(&newStatus.Conditions, *extcontroller.EnforcedCondition(pol, enforcedErr, true))
	return newStatus
}
