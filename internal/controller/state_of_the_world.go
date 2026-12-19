package controllers

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"sync"

	istiosecurity "istio.io/client-go/pkg/apis/security/v1"

	certmanagerv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	egv1alpha1 "github.com/envoyproxy/gateway/api/v1alpha1"
	"github.com/go-logr/logr"
	authorinooperatorv1beta1 "github.com/kuadrant/authorino-operator/api/v1beta1"
	authorinov1beta3 "github.com/kuadrant/authorino/api/v1beta3"
	kuadrantdnsv1alpha1 "github.com/kuadrant/dns-operator/api/v1alpha1"
	limitadorv1alpha1 "github.com/kuadrant/limitador-operator/api/v1alpha1"
	"github.com/kuadrant/policy-machinery/controller"
	"github.com/kuadrant/policy-machinery/machinery"
	configv1 "github.com/openshift/api/config/v1"
	consolev1 "github.com/openshift/api/console/v1"
	monitoringv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
	"github.com/samber/lo"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	istioclientnetworkingv1alpha3 "istio.io/client-go/pkg/apis/networking/v1alpha3"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/env"
	ctrlruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/event"
	ctrlruntimepredicate "sigs.k8s.io/controller-runtime/pkg/predicate"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	kuadrantv1 "github.com/kuadrant/kuadrant-operator/api/v1"
	kuadrantv1alpha1 "github.com/kuadrant/kuadrant-operator/api/v1alpha1"
	kuadrantv1beta1 "github.com/kuadrant/kuadrant-operator/api/v1beta1"
	"github.com/kuadrant/kuadrant-operator/internal/authorino"
	"github.com/kuadrant/kuadrant-operator/internal/envoygateway"
	"github.com/kuadrant/kuadrant-operator/internal/extension"
	kuadrantgatewayapi "github.com/kuadrant/kuadrant-operator/internal/gatewayapi"
	"github.com/kuadrant/kuadrant-operator/internal/istio"
	"github.com/kuadrant/kuadrant-operator/internal/kuadrant"
	"github.com/kuadrant/kuadrant-operator/internal/log"
	operatormetrics "github.com/kuadrant/kuadrant-operator/internal/metrics"
	"github.com/kuadrant/kuadrant-operator/internal/observability"
	"github.com/kuadrant/kuadrant-operator/internal/openshift"
	"github.com/kuadrant/kuadrant-operator/internal/openshift/consoleplugin"
	"github.com/kuadrant/kuadrant-operator/internal/utils"
)

var (
	operatorNamespace       = env.GetString("OPERATOR_NAMESPACE", "kuadrant-system")
	kuadrantManagedLabelKey = "kuadrant.io/managed"

	ConfigMapGroupKind = schema.GroupKind{Group: corev1.GroupName, Kind: "ConfigMap"}
)

// gateway-api permissions
//+kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=gatewayclasses,verbs=get;list;watch
//+kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=gateways,verbs=get;list;watch;update;patch
//+kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=gateways/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=gateways/finalizers,verbs=update
//+kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=grpcroutes,verbs=get;list;watch
//+kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=grpcroutes/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=httproutes,verbs=get;list;watch;update;patch
//+kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=httproutes/status,verbs=get;update;patch

// kuadrant permissions
//+kubebuilder:rbac:groups=kuadrant.io,resources=kuadrants,verbs=get;list;watch;update;patch
//+kubebuilder:rbac:groups=kuadrant.io,resources=kuadrants/finalizers,verbs=update
//+kubebuilder:rbac:groups=kuadrant.io,resources=kuadrants/status,verbs=get;update;patch

// core, apps, coordination.k8s,io permissions
//+kubebuilder:rbac:groups=core,resources=serviceaccounts;configmaps;services,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=coordination.k8s.io,resources=configmaps;leases,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups="",resources=events,verbs=create;patch
//+kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch
//+kubebuilder:rbac:groups="",resources=leases,verbs=get;list;watch;create;update;patch;delete

func NewPolicyMachineryController(manager ctrlruntime.Manager, client *dynamic.DynamicClient, logger logr.Logger, opts ...controller.ControllerOption) (*KuadrantController, error) {
	// Create error tracker for non-blocking error handling
	errorTracker := NewPersistentErrorTracker(logger)

	// Base options
	controllerOpts := []controller.ControllerOption{
		controller.ManagedBy(manager),
		controller.WithLogger(logger),
		controller.WithClient(client),
		controller.WithRunnable("kuadrant watcher", controller.Watch(
			&kuadrantv1beta1.Kuadrant{},
			kuadrantv1beta1.KuadrantsResource,
			metav1.NamespaceAll,
			controller.WithPredicates(getKuadrantWatcherPredicate()),
		)),
		controller.WithRunnable("dnspolicy watcher", controller.Watch(
			&kuadrantv1.DNSPolicy{},
			kuadrantv1.DNSPoliciesResource,
			metav1.NamespaceAll,
			controller.WithPredicates(&ctrlruntimepredicate.TypedGenerationChangedPredicate[*kuadrantv1.DNSPolicy]{}),
		)),
		controller.WithRunnable("tlspolicy watcher", controller.Watch(
			&kuadrantv1.TLSPolicy{},
			kuadrantv1.TLSPoliciesResource,
			metav1.NamespaceAll,
			controller.WithPredicates(&ctrlruntimepredicate.TypedGenerationChangedPredicate[*kuadrantv1.TLSPolicy]{}),
		)),
		controller.WithRunnable("authpolicy watcher", controller.Watch(
			&kuadrantv1.AuthPolicy{},
			kuadrantv1.AuthPoliciesResource,
			metav1.NamespaceAll,
			controller.WithPredicates(&ctrlruntimepredicate.TypedGenerationChangedPredicate[*kuadrantv1.AuthPolicy]{}),
		)),
		controller.WithRunnable("ratelimitpolicy watcher", controller.Watch(
			&kuadrantv1.RateLimitPolicy{},
			kuadrantv1.RateLimitPoliciesResource,
			metav1.NamespaceAll,
			controller.WithPredicates(&ctrlruntimepredicate.TypedGenerationChangedPredicate[*kuadrantv1.RateLimitPolicy]{}),
		)),
		controller.WithRunnable("tokenratelimitpolicy watcher", controller.Watch(
			&kuadrantv1alpha1.TokenRateLimitPolicy{},
			kuadrantv1alpha1.TokenRateLimitPoliciesResource,
			metav1.NamespaceAll,
			controller.WithPredicates(&ctrlruntimepredicate.TypedGenerationChangedPredicate[*kuadrantv1alpha1.TokenRateLimitPolicy]{}),
		)),
		controller.WithRunnable("topology configmap watcher", controller.Watch(
			&corev1.ConfigMap{},
			controller.ConfigMapsResource,
			operatorNamespace,
			controller.WithPredicates(&ctrlruntimepredicate.TypedGenerationChangedPredicate[*corev1.ConfigMap]{}),
			controller.FilterResourcesByLabel[*corev1.ConfigMap](fmt.Sprintf("%s=true", kuadrant.TopologyLabel)),
		)),
		controller.WithRunnable("limitador deployment watcher", controller.Watch(
			&appsv1.Deployment{},
			kuadrantv1beta1.DeploymentsResource,
			metav1.NamespaceAll,
			controller.WithPredicates(&ctrlruntimepredicate.TypedGenerationChangedPredicate[*appsv1.Deployment]{}),
			// the key of the label ("limitador-resource") is hardcoded. This deployment is owned by the limitador operator.
			// labels propagation pattern would be more reliable as the kuadrant operator would be owning these labels
			controller.FilterResourcesByLabel[*appsv1.Deployment](fmt.Sprintf("limitador-resource=%s", kuadrant.LimitadorName)),
			// the key and value of the label are hardcoded. This deployment is owned by the limitador operator.
			// labels propagation pattern would be more reliable as the kuadrant operator would be owning these labels
			controller.FilterResourcesByLabel[*appsv1.Deployment]("app=limitador"),
		)),
		controller.WithRunnable("authorino deployment watcher", controller.Watch(
			&appsv1.Deployment{},
			kuadrantv1beta1.DeploymentsResource,
			metav1.NamespaceAll,
			controller.WithPredicates(&ctrlruntimepredicate.TypedGenerationChangedPredicate[*appsv1.Deployment]{}),
			controller.FilterResourcesByField[*appsv1.Deployment]("metadata.name=authorino"),
		)),
		controller.WithRunnable("kuadrant-operator deployment watcher", controller.Watch(
			&appsv1.Deployment{},
			kuadrantv1beta1.DeploymentsResource,
			metav1.NamespaceAll,
			controller.WithPredicates(&ctrlruntimepredicate.TypedGenerationChangedPredicate[*appsv1.Deployment]{}),
			controller.FilterResourcesByLabel[*appsv1.Deployment]("app=kuadrant"),
		)),
		controller.WithRunnable("dns-operator deployment watcher", controller.Watch(
			&appsv1.Deployment{},
			kuadrantv1beta1.DeploymentsResource,
			metav1.NamespaceAll,
			controller.WithPredicates(&ctrlruntimepredicate.TypedGenerationChangedPredicate[*appsv1.Deployment]{}),
			controller.FilterResourcesByLabel[*appsv1.Deployment]("control-plane=dns-operator-controller-manager"),
		)),
		controller.WithRunnable("authorino-operator deployment watcher", controller.Watch(
			&appsv1.Deployment{},
			kuadrantv1beta1.DeploymentsResource,
			metav1.NamespaceAll,
			controller.WithPredicates(&ctrlruntimepredicate.TypedGenerationChangedPredicate[*appsv1.Deployment]{}),
			controller.FilterResourcesByField[*appsv1.Deployment]("metadata.name=authorino-operator"),
		)),
		controller.WithRunnable("limitador-operator deployment watcher", controller.Watch(
			&appsv1.Deployment{},
			kuadrantv1beta1.DeploymentsResource,
			metav1.NamespaceAll,
			controller.WithPredicates(&ctrlruntimepredicate.TypedGenerationChangedPredicate[*appsv1.Deployment]{}),
			controller.FilterResourcesByField[*appsv1.Deployment]("metadata.name=limitador-operator-controller-manager"),
		)),
		controller.WithRunnable("mcp-gateway controller deployment watcher", controller.Watch(
			&appsv1.Deployment{},
			kuadrantv1beta1.DeploymentsResource,
			metav1.NamespaceAll,
			controller.WithPredicates(&ctrlruntimepredicate.TypedGenerationChangedPredicate[*appsv1.Deployment]{}),
			controller.FilterResourcesByField[*appsv1.Deployment]("metadata.name=mcp-gateway-controller"),
		)),
		controller.WithRunnable("networkPolicy watcher", controller.Watch(
			&networkingv1.NetworkPolicy{},
			kuadrantv1beta1.NetworkPolicyResource,
			metav1.NamespaceAll,
			controller.WithPredicates(&ctrlruntimepredicate.TypedGenerationChangedPredicate[*networkingv1.NetworkPolicy]{}),
			controller.FilterResourcesByLabel[*networkingv1.NetworkPolicy]("app.kubernetes.io/managed-by=kuadrant-operator"),
		)),
		controller.WithPolicyKinds(
			kuadrantv1.DNSPolicyGroupKind,
			kuadrantv1.TLSPolicyGroupKind,
			kuadrantv1.AuthPolicyGroupKind,
			kuadrantv1.RateLimitPolicyGroupKind,
			kuadrantv1alpha1.TokenRateLimitPolicyGroupKind,
		),
		controller.WithObjectKinds(
			kuadrantv1beta1.KuadrantGroupKind,
			ConfigMapGroupKind,
			kuadrantv1beta1.DeploymentGroupKind,
			kuadrantv1beta1.NetworkPolicyGroupKind,
		),
		controller.WithObjectLinks(
			kuadrantv1beta1.LinkKuadrantToGatewayClasses,
			kuadrantv1beta1.LinkDeploymentToNetworkPolicy,
			kuadrantv1beta1.LinkSubDeploymentsToKuadrantDeployment,
		),
	}

	controllerOpts = append(controllerOpts, opts...)

	// Boot options and reconciler based on detected dependencies
	bootOptions := NewBootOptionsBuilder(manager, client, logger)
	bootOptions.errorTracker = errorTracker

	// Create KuadrantController wrapper first so we can pass its ScheduleRetry method to the error handler
	// We'll set the actual policy-machinery controller later
	kuadrantController := &KuadrantController{
		errorTracker: errorTracker,
		logger:       logger.WithName("KuadrantController"),
	}

	// Now create the error handler with the retry scheduler callback
	bootOptions.retryScheduler = kuadrantController.ScheduleRetry

	options, err := bootOptions.getOptions()
	if err != nil {
		return nil, err
	}
	controllerOpts = append(controllerOpts, options...)
	controllerOpts = append(controllerOpts, controller.WithReconcile(bootOptions.Reconciler()))

	policyMachineryController := controller.NewController(controllerOpts...)

	// Set the controller in the wrapper
	kuadrantController.Controller = policyMachineryController

	return kuadrantController, nil
}

// NewBootOptionsBuilder is used to return a list of controller.ControllerOption and a controller.ReconcileFunc that depend
// on if external dependent CRDs are installed at boot time
func NewBootOptionsBuilder(manager ctrlruntime.Manager, client *dynamic.DynamicClient, logger logr.Logger) *BootOptionsBuilder {
	return &BootOptionsBuilder{
		manager:  manager,
		client:   client,
		logger:   logger,
		recorder: manager.GetEventRecorder("kuadrant-dependency-detection"),
	}
}

type BootOptionsBuilder struct {
	logger   logr.Logger
	manager  ctrlruntime.Manager
	client   *dynamic.DynamicClient
	recorder events.EventRecorder

	// Internal configurations
	isGatewayAPIInstalled            bool
	isEnvoyGatewayInstalled          bool
	isIstioInstalled                 bool
	isCertManagerInstalled           bool
	isConsolePluginInstalled         bool
	isClusterVersionInstalled        bool
	consolePluginImageOverride       consoleplugin.Image
	isDNSOperatorInstalled           bool
	isLimitadorOperatorInstalled     bool
	isAuthorinoOperatorInstalled     bool
	isPrometheusOperatorInstalled    bool
	isOpenShiftServerConfigInstalled bool
	isUsingExtensions                bool

	// Error tracking for non-blocking errors
	errorTracker   *PersistentErrorTracker
	retryScheduler RetryScheduler
}

// emitDependencyNotFoundEvent records a warning event against the singleton
// KuadrantControlPlane, surfacing at-boot dependency detection failures that
// otherwise only appear in operator logs.
func (b *BootOptionsBuilder) emitDependencyNotFoundEvent(reason, message string) {
	if b.recorder == nil {
		return
	}
	ref := &corev1.ObjectReference{
		APIVersion: kuadrantv1alpha1.GroupVersion.String(),
		Kind:       "KuadrantControlPlane",
		Name:       kuadrantv1alpha1.KuadrantControlPlaneDefaultName,
	}
	b.recorder.Eventf(ref, ref, corev1.EventTypeWarning, reason, "DependencyDetection", message)
}

func (b *BootOptionsBuilder) getOptions() ([]controller.ControllerOption, error) {
	var (
		opts      []controller.ControllerOption
		optionErr error
	)

	gwapiOpts, optionErr := b.getGatewayAPIOptions()
	if optionErr != nil {
		return opts, optionErr
	}
	opts = append(opts, gwapiOpts...)

	istioOpts, optionErr := b.getIstioOptions()
	if optionErr != nil {
		return opts, optionErr
	}
	opts = append(opts, istioOpts...)

	envoyGatewayOpts, optionErr := b.getEnvoyGatewayOptions()
	if optionErr != nil {
		return opts, optionErr
	}
	opts = append(opts, envoyGatewayOpts...)

	certManagerOpts, optionErr := b.getCertManagerOptions()
	if optionErr != nil {
		return opts, optionErr
	}
	opts = append(opts, certManagerOpts...)

	consoleOpts, optionErr := b.getConsolePluginOptions()
	if optionErr != nil {
		return opts, optionErr
	}
	opts = append(opts, consoleOpts...)

	openShiftServerConfigOpts, optionErr := b.getOpenShiftServerConfigOptions()
	if optionErr != nil {
		return opts, optionErr
	}
	opts = append(opts, openShiftServerConfigOpts...)

	opts = append(opts, b.getExtensionsOptions()...)

	dnsOpts, optionErr := b.getDNSOperatorOptions()
	if optionErr != nil {
		return opts, optionErr
	}
	opts = append(opts, dnsOpts...)

	limitadorOpts, optionErr := b.getLimitadorOperatorOptions()
	if optionErr != nil {
		return opts, optionErr
	}
	opts = append(opts, limitadorOpts...)

	authorinoOpts, optionErr := b.getAuthorinoOperatorOptions()
	if optionErr != nil {
		return opts, optionErr
	}
	opts = append(opts, authorinoOpts...)

	observabilityOpts, optionErr := b.getObservabilityOptions()
	if optionErr != nil {
		return opts, optionErr
	}
	opts = append(opts, observabilityOpts...)

	return opts, nil
}

func (b *BootOptionsBuilder) getGatewayAPIOptions() ([]controller.ControllerOption, error) {
	opts := make([]controller.ControllerOption, 0, 4)
	var err error
	b.isGatewayAPIInstalled, err = kuadrantgatewayapi.IsGatewayAPIInstalled(b.manager.GetRESTMapper())
	if err != nil {
		return nil, err
	}
	if !b.isGatewayAPIInstalled {
		b.logger.Info("gateway api is not installed, skipping watches and reconcilers")
		return opts, nil
	}

	opts = append(opts,
		controller.WithRunnable("gatewayclass watcher", controller.Watch(
			&gwapiv1.GatewayClass{},
			controller.GatewayClassesResource,
			metav1.NamespaceAll,
		)),
		controller.WithRunnable("gateway watcher", controller.Watch(
			&gwapiv1.Gateway{},
			controller.GatewaysResource,
			metav1.NamespaceAll,
		)),
		controller.WithRunnable("httproute watcher", controller.Watch(
			&gwapiv1.HTTPRoute{},
			controller.HTTPRoutesResource,
			metav1.NamespaceAll,
		)),
		controller.WithRunnable("grpcroute watcher", controller.Watch(
			&gwapiv1.GRPCRoute{},
			controller.GRPCRoutesResource,
			metav1.NamespaceAll,
		)),
	)

	return opts, nil
}

func (b *BootOptionsBuilder) getEnvoyGatewayOptions() ([]controller.ControllerOption, error) {
	opts := make([]controller.ControllerOption, 0, 4)
	var err error
	b.isEnvoyGatewayInstalled, err = envoygateway.IsEnvoyGatewayInstalled(b.manager.GetRESTMapper())
	if err != nil {
		return nil, err
	}

	operatormetrics.SetDependencyDetected("envoygateway", b.isEnvoyGatewayInstalled)

	if !b.isEnvoyGatewayInstalled {
		b.logger.Info("envoygateway is not installed, skipping related watches and reconcilers")
		operatormetrics.SetControllerRegistered("envoygateway_integration", false)
		return opts, nil
	}

	operatormetrics.SetControllerRegistered("envoygateway_integration", true)
	opts = append(opts,
		controller.WithRunnable("envoypatchpolicy watcher", controller.Watch(
			&egv1alpha1.EnvoyPatchPolicy{},
			envoygateway.EnvoyPatchPoliciesResource,
			metav1.NamespaceAll,
			controller.FilterResourcesByLabel[*egv1alpha1.EnvoyPatchPolicy](fmt.Sprintf("%s=true", kuadrantManagedLabelKey)),
		)),
		controller.WithRunnable("envoyextensionpolicy watcher", controller.Watch(
			&egv1alpha1.EnvoyExtensionPolicy{},
			envoygateway.EnvoyExtensionPoliciesResource,
			metav1.NamespaceAll,
			controller.FilterResourcesByLabel[*egv1alpha1.EnvoyExtensionPolicy](fmt.Sprintf("%s=true", kuadrantManagedLabelKey)),
		)),
		controller.WithObjectKinds(
			envoygateway.EnvoyPatchPolicyGroupKind,
			envoygateway.EnvoyExtensionPolicyGroupKind,
		),
		controller.WithObjectLinks(
			envoygateway.LinkGatewayToEnvoyPatchPolicy,
			envoygateway.LinkGatewayToEnvoyExtensionPolicy,
		),
	)

	return opts, nil
}

func (b *BootOptionsBuilder) getIstioOptions() ([]controller.ControllerOption, error) {
	opts := make([]controller.ControllerOption, 0, 5)
	var err error
	b.isIstioInstalled, err = istio.IsIstioInstalled(b.manager.GetRESTMapper())
	if err != nil {
		return nil, err
	}

	operatormetrics.SetDependencyDetected("istio", b.isIstioInstalled)

	if !b.isIstioInstalled {
		b.logger.Info("istio is not installed. skipping related watches and reconcilers")
		operatormetrics.SetControllerRegistered("istio_integration", false)
		return opts, nil
	}

	operatormetrics.SetControllerRegistered("istio_integration", true)
	opts = append(opts,
		controller.WithRunnable("envoyfilter watcher", controller.Watch(
			&istioclientnetworkingv1alpha3.EnvoyFilter{},
			istio.EnvoyFiltersResource,
			metav1.NamespaceAll,
			controller.FilterResourcesByLabel[*istioclientnetworkingv1alpha3.EnvoyFilter](fmt.Sprintf("%s=true", kuadrantManagedLabelKey)),
		)),
		controller.WithRunnable("peerauthentication watcher", controller.Watch(
			&istiosecurity.PeerAuthentication{},
			istio.PeerAuthenticationResource,
			metav1.NamespaceAll,
			controller.FilterResourcesByLabel[*istiosecurity.PeerAuthentication](fmt.Sprintf("%s=true", kuadrantManagedLabelKey)),
		)),
		controller.WithObjectKinds(
			istio.EnvoyFilterGroupKind,
			istio.PeerAuthenticationGroupKind,
		),
		controller.WithObjectLinks(
			istio.LinkGatewayToEnvoyFilter,
			istio.LinkKuadrantToPeerAuthentication,
		),
		controller.WithRunnable("wasm server", wasmServerRunnable(b.logger)),
	)

	return opts, nil
}

func (b *BootOptionsBuilder) getCertManagerOptions() ([]controller.ControllerOption, error) {
	opts := make([]controller.ControllerOption, 0, 1)
	var err error
	b.isCertManagerInstalled, err = kuadrantgatewayapi.IsCertManagerInstalled(b.manager.GetRESTMapper(), b.logger)
	if err != nil {
		return nil, err
	}

	operatormetrics.SetDependencyDetected("cert-manager", b.isCertManagerInstalled)

	if !b.isCertManagerInstalled {
		b.logger.Info("cert manager is not installed, skipping related watches and reconcilers")
		operatormetrics.SetControllerRegistered("tls_policies", false)
		b.emitDependencyNotFoundEvent("CertManagerNotFound", "cert-manager is not installed; TLSPolicy will not be reconciled")
		return opts, nil
	}

	operatormetrics.SetControllerRegistered("tls_policies", true)

	opts = append(opts, certManagerControllerOpts()...)

	return opts, nil
}

func (b *BootOptionsBuilder) getConsolePluginOptions() ([]controller.ControllerOption, error) {
	opts := make([]controller.ControllerOption, 0, 3)
	var err error
	b.isConsolePluginInstalled, err = openshift.IsConsolePluginInstalled(b.manager.GetRESTMapper())
	if err != nil {
		return nil, err
	}

	b.isClusterVersionInstalled, err = openshift.IsClusterVersionInstalled(b.manager.GetRESTMapper())
	if err != nil {
		return nil, err
	}

	b.consolePluginImageOverride, err = openshift.GetConsolePluginImageOverride(
		env.GetString(openshift.ConsolePluginImageOverrideEnvVar, ""),
		env.GetString(openshift.ConsolePluginRuntimeOverrideEnvVar, ""),
	)
	if err != nil {
		return nil, err
	}

	if !b.isConsolePluginInstalled {
		b.logger.Info("console plugin API is not installed, skipping related watches and reconcilers")
		return opts, nil
	}

	opts = append(opts,
		controller.WithRunnable("consoleplugin watcher", controller.Watch(
			&consolev1.ConsolePlugin{}, openshift.ConsolePluginsResource, metav1.NamespaceAll,
			controller.FilterResourcesByLabel[*consolev1.ConsolePlugin](fmt.Sprintf("%s=%s", consoleplugin.AppLabelKey, consoleplugin.AppLabelValue)))),
		controller.WithObjectKinds(openshift.ConsolePluginGVK.GroupKind()),
		// Filter by name, not labels, so removing a managed label still triggers repair.
		controller.WithRunnable("consoleplugin networkpolicy watcher", controller.Watch(
			&networkingv1.NetworkPolicy{}, kuadrantv1beta1.NetworkPolicyResource, operatorNamespace,
			controller.FilterResourcesByField[*networkingv1.NetworkPolicy]("metadata.name="+consoleplugin.NetworkPolicyName()))),
	)
	if b.isClusterVersionInstalled {
		opts = append(opts, controller.WithRunnable("cluster version watcher", controller.Watch(
			&configv1.ClusterVersion{},
			openshift.ClusterVersionResource,
			metav1.NamespaceAll,
		)), controller.WithObjectKinds(openshift.ClusterVersionGroupKind.GroupKind()))
	}

	return opts, nil
}

func (b *BootOptionsBuilder) getOpenShiftServerConfigOptions() ([]controller.ControllerOption, error) {
	opts := make([]controller.ControllerOption, 0, 3)
	var err error
	b.isOpenShiftServerConfigInstalled, err = openshift.IsOpenShiftServerConfigInstalled(b.manager.GetRESTMapper())
	if err != nil {
		return nil, err
	}

	if !b.isOpenShiftServerConfigInstalled {
		b.logger.Info("openshift apiserver CRD is not installed, skipping TLS profile watch")
		return opts, nil
	}

	opts = append(opts,
		controller.WithRunnable("apiserver watcher", controller.Watch(
			&configv1.APIServer{},
			openshift.APIServersResource,
			metav1.NamespaceAll,
		)),
		controller.WithObjectKinds(openshift.APIServerGroupKind),
		controller.WithObjectLinks(openshift.LinkKuadrantToAPIServer),
	)

	return opts, nil
}

func (b *BootOptionsBuilder) getDNSOperatorOptions() ([]controller.ControllerOption, error) {
	opts := make([]controller.ControllerOption, 0, 3)
	var err error
	b.isDNSOperatorInstalled, err = utils.IsCRDInstalled(b.manager.GetRESTMapper(), DNSRecordGroupKind.Group, DNSRecordGroupKind.Kind, kuadrantdnsv1alpha1.GroupVersion.Version)
	if err != nil {
		return nil, err
	}

	operatormetrics.SetDependencyDetected("dns-operator", b.isDNSOperatorInstalled)

	if !b.isDNSOperatorInstalled {
		b.logger.Info("dns operator is not installed, skipping related watches and reconcilers")
		operatormetrics.SetControllerRegistered("dns_policies", false)
		b.emitDependencyNotFoundEvent("DNSOperatorNotFound", "dns-operator is not installed; DNSPolicy will not be reconciled")
		return opts, nil
	}

	operatormetrics.SetControllerRegistered("dns_policies", true)

	opts = append(opts,
		controller.WithRunnable("dnsrecord watcher", controller.Watch(
			&kuadrantdnsv1alpha1.DNSRecord{}, DNSRecordResource, metav1.NamespaceAll,
			controller.FilterResourcesByLabel[*kuadrantdnsv1alpha1.DNSRecord](fmt.Sprintf("%s=%s", AppLabelKey, AppLabelValue)))),
		controller.WithObjectKinds(
			DNSRecordGroupKind,
		),
		controller.WithObjectLinks(
			LinkListenerToDNSRecord,
			LinkDNSPolicyToDNSRecord,
		),
	)

	return opts, nil
}

func (b *BootOptionsBuilder) getLimitadorOperatorOptions() ([]controller.ControllerOption, error) {
	opts := make([]controller.ControllerOption, 0, 3)
	var err error
	b.isLimitadorOperatorInstalled, err = utils.IsCRDInstalled(b.manager.GetRESTMapper(), kuadrantv1beta1.LimitadorGroupKind.Group, kuadrantv1beta1.LimitadorGroupKind.Kind, limitadorv1alpha1.GroupVersion.Version)
	if err != nil {
		return nil, err
	}

	operatormetrics.SetDependencyDetected("limitador-operator", b.isLimitadorOperatorInstalled)

	if !b.isLimitadorOperatorInstalled {
		b.logger.Info("limitador operator is not installed, skipping related watches and reconcilers")
		operatormetrics.SetControllerRegistered("rate_limit_policies", false)
		b.emitDependencyNotFoundEvent("LimitadorOperatorNotFound", "limitador-operator is not installed; RateLimitPolicy will not be reconciled")
		return nil, err
	}

	operatormetrics.SetControllerRegistered("rate_limit_policies", true)

	opts = append(opts,
		controller.WithRunnable("limitador watcher", controller.Watch(
			&limitadorv1alpha1.Limitador{},
			kuadrantv1beta1.LimitadorsResource,
			metav1.NamespaceAll,
		)),
		controller.WithObjectKinds(
			kuadrantv1beta1.LimitadorGroupKind,
		),
		controller.WithObjectLinks(
			kuadrantv1beta1.LinkKuadrantToLimitador,
			kuadrantv1beta1.LinkLimitadorToDeployment,
			kuadrantv1beta1.LinkLimitadorToNetworkPolicy,
		),
	)

	return opts, nil
}

func (b *BootOptionsBuilder) getAuthorinoOperatorOptions() ([]controller.ControllerOption, error) {
	opts := make([]controller.ControllerOption, 0, 5)
	var err error
	b.isAuthorinoOperatorInstalled, err = authorino.IsAuthorinoOperatorInstalled(b.manager.GetRESTMapper(), b.logger)
	if err != nil {
		return nil, err
	}

	operatormetrics.SetDependencyDetected("authorino-operator", b.isAuthorinoOperatorInstalled)

	if !b.isAuthorinoOperatorInstalled {
		b.logger.Info("authorino operator is not installed, skipping related watches and reconcilers")
		operatormetrics.SetControllerRegistered("auth_policies", false)
		b.emitDependencyNotFoundEvent("AuthorinoOperatorNotFound", "authorino-operator is not installed; AuthPolicy will not be reconciled")
		return opts, nil
	}

	operatormetrics.SetControllerRegistered("auth_policies", true)

	opts = append(opts,
		controller.WithRunnable("authorino watcher", controller.Watch(
			&authorinooperatorv1beta1.Authorino{},
			kuadrantv1beta1.AuthorinosResource,
			metav1.NamespaceAll,
		)),
		controller.WithRunnable("authconfig watcher", controller.Watch(
			&authorinov1beta3.AuthConfig{},
			authorino.AuthConfigsResource,
			metav1.NamespaceAll,
			controller.FilterResourcesByLabel[*authorinov1beta3.AuthConfig](fmt.Sprintf("%s=true", kuadrantManagedLabelKey)),
		)),
		controller.WithObjectKinds(
			kuadrantv1beta1.AuthorinoGroupKind,
			authorino.AuthConfigGroupKind,
		),
		controller.WithObjectLinks(
			kuadrantv1beta1.LinkKuadrantToAuthorino,
			kuadrantv1beta1.LinkAuthorinoToDeployment,
			kuadrantv1beta1.LinkAuthorinoToNetworkPolicy,
			authorino.LinkHTTPRouteRuleToAuthConfig,
			authorino.LinkGRPCRouteRuleToAuthConfig,
		),
	)

	return opts, nil
}

func (b *BootOptionsBuilder) getObservabilityOptions() ([]controller.ControllerOption, error) {
	opts := make([]controller.ControllerOption, 0, 4)
	var err error

	b.isPrometheusOperatorInstalled, err = utils.IsCRDInstalled(b.manager.GetRESTMapper(), monitoringv1.SchemeGroupVersion.Group, monitoringv1.ServiceMonitorsKind, monitoringv1.SchemeGroupVersion.Version)
	if err != nil {
		return nil, err
	}
	if !b.isPrometheusOperatorInstalled {
		b.logger.Info("prometheus operator is not installed (ServiceMonitor CRD not found), skipping related watches and reconcilers")
		return opts, nil
	}
	b.isPrometheusOperatorInstalled, err = utils.IsCRDInstalled(b.manager.GetRESTMapper(), monitoringv1.SchemeGroupVersion.Group, monitoringv1.PodMonitorsKind, monitoringv1.SchemeGroupVersion.Version)
	if err != nil || !b.isPrometheusOperatorInstalled {
		b.logger.Info("prometheus operator is not installed (PodMonitor CRD not found), skipping related watches and reconcilers", "err", err)
		return opts, err
	}
	opts = append(opts,
		controller.WithRunnable("servicemonitor watcher", controller.Watch(
			&monitoringv1.ServiceMonitor{},
			monitoringv1.SchemeGroupVersion.WithResource("servicemonitors"),
			metav1.NamespaceAll,
			controller.FilterResourcesByLabel[*monitoringv1.ServiceMonitor](kuadrant.ObservabilityLabel),
		)),
		controller.WithRunnable("podmonitor watcher", controller.Watch(
			&monitoringv1.PodMonitor{},
			monitoringv1.SchemeGroupVersion.WithResource("podmonitors"),
			metav1.NamespaceAll,
			controller.FilterResourcesByLabel[*monitoringv1.PodMonitor](kuadrant.ObservabilityLabel),
		)),
		controller.WithObjectKinds(
			observability.ServiceMonitorGroupKind,
			observability.PodMonitorGroupKind,
		),
		controller.WithObjectLinks(
			kuadrantv1beta1.LinkKuadrantToServiceMonitor,
			kuadrantv1beta1.LinkKuadrantToPodMonitor,
		),
	)

	return opts, nil
}

// getExtensionsOptions configures controller options for Kuadrant extensions.
// Extensions are dynamically discovered from the EXTENSIONS_DIR (default: "/extensions").
func (b *BootOptionsBuilder) getExtensionsOptions() []controller.ControllerOption {
	opts := make([]controller.ControllerOption, 0, 1)

	// Disable extensions if WITH_EXTENSIONS is set to false
	b.isUsingExtensions, _ = env.GetBool("WITH_EXTENSIONS", true)
	if !b.isUsingExtensions {
		b.logger.Info("Extensions disabled via WITH_EXTENSIONS environment variable")
		return opts
	}

	extensionsDir := env.GetString("EXTENSIONS_DIR", "/extensions")

	kubeClient, err := kubernetes.NewForConfig(b.manager.GetConfig())
	if err != nil {
		b.logger.Error(err, "failed to create kubernetes client for extensions")
		return opts
	}

	extManager, err := extension.NewManager(extensionsDir, b.logger.WithName("extensions"), log.Sync, b.client, kubeClient)
	if err != nil {
		if errors.Is(err, extension.ErrNoExtensionsFound) {
			b.logger.Info("No extensions found, skipping extension manager", "directory", extensionsDir)
			return opts
		}
		b.logger.Error(err, "failed to create extension manager")
		return opts
	}
	extManager.SetKuadrantFilter(isTrustedKuadrant)
	extManager.SetChangeNotifier(extManager.TriggerReconciliation)

	opts = append(opts, controller.WithRunnable(
		"extension manager",
		func(*controller.Controller) controller.Runnable {
			return &extManager
		},
	))
	return opts
}

func getKuadrantWatcherPredicate() ctrlruntimepredicate.TypedPredicate[*kuadrantv1beta1.Kuadrant] {
	// Events from Kuadrant CRs in untrusted namespaces are dropped: those CRs are
	// ignored, and their changes must not trigger cluster-wide reconciliations.
	// Deletions are let through so that CRs seen before the namespace was pinned
	// leave the topology.
	return ctrlruntimepredicate.TypedFuncs[*kuadrantv1beta1.Kuadrant]{
		CreateFunc: func(e event.TypedCreateEvent[*kuadrantv1beta1.Kuadrant]) bool {
			return isTrustedKuadrant(e.Object.GetNamespace())
		},
		GenericFunc: func(e event.TypedGenericEvent[*kuadrantv1beta1.Kuadrant]) bool {
			return isTrustedKuadrant(e.Object.GetNamespace())
		},
		UpdateFunc: func(e event.TypedUpdateEvent[*kuadrantv1beta1.Kuadrant]) bool {
			if !isTrustedKuadrant(e.ObjectNew.GetNamespace()) {
				return false
			}
			if e.ObjectOld.GetGeneration() != e.ObjectNew.GetGeneration() {
				return true
			}

			// trigger on extension annotation changes
			oldAnnotations := e.ObjectOld.GetAnnotations()
			newAnnotations := e.ObjectNew.GetAnnotations()
			return extension.AnnotationsChanged(oldAnnotations, newAnnotations)
		},
	}
}

func (b *BootOptionsBuilder) isGatewayProviderInstalled() bool {
	return b.isIstioInstalled || b.isEnvoyGatewayInstalled
}

// additionalAttrsFn returns additional []attribute.KeyValue's derived from the reconciliation parameters to be added to
// the parent span in the traceReconcileFunc
type additionalAttrsFn func(resourceEvents []controller.ResourceEvent, topology *machinery.Topology, err error, state *sync.Map) []attribute.KeyValue

// traceReconcileFunc wraps a ReconcileFunc with OpenTelemetry tracing.
// It uses controller.TraceReconcileFunc from policy-machinery as the base,
// then enhances it with additional custom attributes via functional parameters.
//
// The tracer is automatically retrieved from context (injected via controller.WithTracer).
func traceReconcileFunc(name string, reconcileFunc controller.ReconcileFunc, additionalAttrs ...additionalAttrsFn) controller.ReconcileFunc {
	// First wrap with policy-machinery's TraceReconcileFunc (handles basic tracing)
	baseTraced := controller.TraceReconcileFunc(name, reconcileFunc)

	// If no additional attributes needed, return the base
	if len(additionalAttrs) == 0 {
		return baseTraced
	}

	// Wrap again to add custom attributes
	return func(ctx context.Context, resourceEvents []controller.ResourceEvent, topology *machinery.Topology, err error, state *sync.Map) error {
		span := trace.SpanFromContext(ctx)

		// Add custom attributes before running reconciliation
		for _, attrFn := range additionalAttrs {
			span.SetAttributes(attrFn(resourceEvents, topology, err, state)...)
		}

		// Run the base traced reconcile function
		return baseTraced(ctx, resourceEvents, topology, err, state)
	}
}

func additionalMainTraceAttributes(resourceEvents []controller.ResourceEvent, _ *machinery.Topology, _ error, _ *sync.Map) []attribute.KeyValue {
	attrs := []attribute.KeyValue{
		attribute.Int("event_count", len(resourceEvents)),
	}

	// Add event kinds as attributes
	if len(resourceEvents) > 0 {
		eventKinds := make([]string, 0, len(resourceEvents))
		for _, event := range resourceEvents {
			eventKinds = append(eventKinds, event.Kind.String())
		}
		attrs = append(attrs, attribute.StringSlice("event_kinds", eventKinds))
	}

	return attrs
}

func (b *BootOptionsBuilder) Reconciler() controller.ReconcileFunc {
	mainWorkflow := &controller.Workflow{
		Precondition: traceReconcileFunc("workflow.init", initWorkflow(b.client).Run),
		Tasks: []controller.ReconcileFunc{
			traceReconcileFunc("workflow.dns", NewDNSWorkflow(b.client, b.manager.GetScheme(), b.isGatewayAPIInstalled, b.isDNSOperatorInstalled).Run),
			traceReconcileFunc("workflow.tls", NewTLSWorkflow(b.client, b.manager.GetScheme(), b.isGatewayAPIInstalled, b.isCertManagerInstalled).Run),
			traceReconcileFunc("workflow.data_plane_policies", NewDataPlanePoliciesWorkflow(b.manager, b.client, b.isGatewayAPIInstalled, b.isIstioInstalled, b.isEnvoyGatewayInstalled, b.isLimitadorOperatorInstalled, b.isAuthorinoOperatorInstalled).Run),
			traceReconcileFunc("workflow.observability", NewObservabilityReconciler(b.client, b.manager, operatorNamespace).Subscription().Reconcile),
			traceReconcileFunc("workflow.networkpolicy", NewNetworkPolicyReconciler(b.client).Subscription().Reconcile),
			traceReconcileFunc("workflow.networkpolicyB", NewOperatorNetworkPolicyReconciler(b.client).Subscription().Reconcile),
		},
		Postcondition: traceReconcileFunc("workflow.finalize", b.finalStepsWorkflow().Run),
	}

	if b.isConsolePluginInstalled {
		mainWorkflow.Tasks = append(mainWorkflow.Tasks,
			traceReconcileFunc("workflow.console_plugin", NewConsolePluginReconciler(b.manager, operatorNamespace, b.consolePluginImageOverride).Subscription().Reconcile),
		)
	}

	if b.isLimitadorOperatorInstalled {
		mainWorkflow.Tasks = append(mainWorkflow.Tasks,
			traceReconcileFunc("workflow.limitador", NewLimitadorReconciler(b.client).Subscription().Reconcile),
		)
	}

	if b.isAuthorinoOperatorInstalled {
		mainWorkflow.Tasks = append(mainWorkflow.Tasks,
			traceReconcileFunc("workflow.authorino", NewAuthorinoReconciler(b.client, b.isOpenShiftServerConfigInstalled).Subscription().Reconcile))
	}

	// Wrap the entire main workflow with tracing
	return traceReconcileFunc("reconcile", mainWorkflow.Run, additionalMainTraceAttributes)
}

func certManagerControllerOpts() []controller.ControllerOption {
	return []controller.ControllerOption{
		controller.WithRunnable("certificate watcher", controller.Watch(
			&certmanagerv1.Certificate{},
			CertManagerCertificatesResource,
			metav1.NamespaceAll,
			controller.FilterResourcesByLabel[*certmanagerv1.Certificate](fmt.Sprintf("%s=%s", AppLabelKey, AppLabelValue))),
		),
		controller.WithRunnable("issuers watcher", controller.Watch(
			&certmanagerv1.Issuer{},
			CertManagerIssuersResource,
			metav1.NamespaceAll,
			controller.WithPredicates(issuerStatusChangedPredicate())),
		),
		controller.WithRunnable("clusterissuers watcher", controller.Watch(
			&certmanagerv1.ClusterIssuer{},
			CertManagerClusterIssuersResource,
			metav1.NamespaceAll,
			controller.WithPredicates(clusterIssuerStatusChangedPredicate())),
		),
		controller.WithObjectKinds(
			CertManagerCertificateKind,
			CertManagerIssuerKind,
			CertManagerClusterIssuerKind,
		),
		controller.WithObjectLinks(
			LinkListenerToCertificateFunc,
			LinkTLSPolicyToIssuerFunc,
			LinkTLSPolicyToClusterIssuerFunc,
		),
	}
}

func issuerStatusChangedPredicate() ctrlruntimepredicate.TypedPredicate[*certmanagerv1.Issuer] {
	return ctrlruntimepredicate.TypedFuncs[*certmanagerv1.Issuer]{
		UpdateFunc: func(e event.TypedUpdateEvent[*certmanagerv1.Issuer]) bool {
			return !reflect.DeepEqual(e.ObjectOld.GetStatus(), e.ObjectNew.GetStatus())
		},
	}
}

func clusterIssuerStatusChangedPredicate() ctrlruntimepredicate.TypedPredicate[*certmanagerv1.ClusterIssuer] {
	return ctrlruntimepredicate.TypedFuncs[*certmanagerv1.ClusterIssuer]{
		UpdateFunc: func(e event.TypedUpdateEvent[*certmanagerv1.ClusterIssuer]) bool {
			return !reflect.DeepEqual(e.ObjectOld.GetStatus(), e.ObjectNew.GetStatus())
		},
	}
}

func initWorkflow(client *dynamic.DynamicClient) *controller.Workflow {
	return &controller.Workflow{
		Precondition: traceReconcileFunc("init.event_logger", NewEventLogger().Log),
		Tasks: []controller.ReconcileFunc{
			traceReconcileFunc("init.topology_reconciler", NewTopologyReconciler(client, operatorNamespace).Reconcile),
			traceReconcileFunc("init.trusted_kuadrant_namespace", newTrustedKuadrantNamespacePinner(client, operatorNamespace).Reconcile),
		},
	}
}

func (b *BootOptionsBuilder) finalStepsWorkflow() *controller.Workflow {
	workflow := &controller.Workflow{
		Tasks: []controller.ReconcileFunc{
			traceReconcileFunc("finalize.kuadrant_status", NewKuadrantStatusUpdater(b.client, b.isGatewayAPIInstalled, b.isGatewayProviderInstalled(), b.isLimitadorOperatorInstalled, b.isAuthorinoOperatorInstalled).Subscription().Reconcile),
			traceReconcileFunc("finalize.policy_metrics", NewPolicyMetricsReconciler().Reconcile),
		},
	}

	if b.isGatewayAPIInstalled {
		workflow.Tasks = append(workflow.Tasks,
			traceReconcileFunc("finalize.gateway_policy_discoverability", NewGatewayPolicyDiscoverabilityReconciler(b.client).Subscription().Reconcile),
			traceReconcileFunc("finalize.route_policy_discoverability", NewRoutePolicyDiscoverabilityReconciler(b.client).Subscription().Reconcile),
		)
	}

	if b.isUsingExtensions {
		workflow.Tasks = append(workflow.Tasks, traceReconcileFunc("finalize.extensions", extension.Reconcile))
	}

	// Add error handler as the final postcondition to collect and process non-blocking errors
	// The scheduleRetry callback is provided by the KuadrantController wrapper
	errorHandler := NewReconciliationErrorHandler(b.errorTracker, b.retryScheduler)
	workflow.Postcondition = traceReconcileFunc("finalize.error_handler", errorHandler.Reconcile)

	return workflow
}

func GetKuadrantFromTopology(topology *machinery.Topology, state *sync.Map) *kuadrantv1beta1.Kuadrant {
	const stateKuadrantKey = "kuadrant"

	//PERF: The lo.FilterMap function is extremely slow.
	//In large topologies it is faster to get the kuadrant CR from the state object
	if state != nil {
		stateKuadrant, ok := state.Load(stateKuadrantKey)
		if ok {
			kuadrant, _ := stateKuadrant.(*kuadrantv1beta1.Kuadrant)
			return kuadrant
		}
	}
	kuadrants := lo.FilterMap(topology.Objects().Roots(), func(root machinery.Object, _ int) (controller.Object, bool) {
		o, isSortable := root.(controller.Object)
		return o, isSortable && root.GroupVersionKind().GroupKind() == kuadrantv1beta1.KuadrantGroupKind && o.GetDeletionTimestamp() == nil && isTrustedKuadrant(o.GetNamespace())
	})
	if len(kuadrants) == 0 {
		return nil
	}
	sort.Sort(controller.ObjectsByCreationTimestamp(kuadrants))
	kuadrant, _ := kuadrants[0].(*kuadrantv1beta1.Kuadrant)
	if state != nil {
		state.Store(stateKuadrantKey, kuadrant)
	}
	return kuadrant
}

func GetKuadrantFromTopologyDuringDeletion(topology *machinery.Topology) *kuadrantv1beta1.Kuadrant {
	kuadrants := lo.FilterMap(topology.Objects().Roots(), func(root machinery.Object, _ int) (controller.Object, bool) {
		o, isSortable := root.(controller.Object)
		return o, isSortable && root.GroupVersionKind().GroupKind() == kuadrantv1beta1.KuadrantGroupKind && isTrustedKuadrant(o.GetNamespace())
	})
	if len(kuadrants) == 0 {
		return nil
	}
	sort.Sort(controller.ObjectsByCreationTimestamp(kuadrants))
	kuadrant, _ := kuadrants[0].(*kuadrantv1beta1.Kuadrant)
	return kuadrant
}

func KuadrantManagedObjectLabels() labels.Set {
	return labels.Set(map[string]string{
		kuadrantManagedLabelKey: "true",
	})
}
