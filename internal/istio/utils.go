package istio

import (
	"encoding/json"
	"fmt"
	"maps"

	"github.com/kuadrant/policy-machinery/controller"
	"github.com/kuadrant/policy-machinery/machinery"
	"github.com/samber/lo"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
	istioapimetav1alpha1 "istio.io/api/meta/v1alpha1"
	istioapinetworkingv1alpha3 "istio.io/api/networking/v1alpha3"
	istioclientgoextensionv1alpha1 "istio.io/client-go/pkg/apis/extensions/v1alpha1"
	istioclientgonetworkingv1alpha3 "istio.io/client-go/pkg/apis/networking/v1alpha3"
	istiosecurityv1 "istio.io/client-go/pkg/apis/security/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	gatewayapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	kuadrantv1beta1 "github.com/kuadrant/kuadrant-operator/api/v1beta1"
	"github.com/kuadrant/kuadrant-operator/internal/utils"
	"github.com/kuadrant/kuadrant-operator/internal/wasm"
)

const GatewayNameLabel = "gateway.networking.k8s.io/gateway-name"

// Retry policy for the remote wasm module fetch. Without it Envoy gives up
// after a single quick retry; when the wasm server is briefly unreachable at
// gateway start (operator restarting, Service without endpoints) the filter
// then fails closed for the lifetime of the proxy while the pod reports Ready.
// While Envoy retries, the listener stays warming and the pod is not Ready, so
// the total retry time must exceed the gateway startup probe window (Istio
// default 30 x 1s): the probe then restarts the proxy until the module loads.
// Envoy's backoff is jittered, so the effective total is much lower than the
// sum of the maximum intervals.
const (
	wasmFetchNumRetries     = 40
	wasmFetchBaseInterval   = "1s"
	wasmFetchMaxInterval    = "15s"
	wasmFetchRequestTimeout = "10s"
)

var (
	EnvoyFiltersResource       = istioclientgonetworkingv1alpha3.SchemeGroupVersion.WithResource("envoyfilters")
	WasmPluginsResource        = istioclientgoextensionv1alpha1.SchemeGroupVersion.WithResource("wasmplugins")
	PeerAuthenticationResource = istiosecurityv1.SchemeGroupVersion.WithResource("peerauthentications")

	EnvoyFilterGroupKind        = schema.GroupKind{Group: istioclientgonetworkingv1alpha3.GroupName, Kind: "EnvoyFilter"}
	PeerAuthenticationGroupKind = schema.GroupKind{Group: istiosecurityv1.GroupName, Kind: "PeerAuthentication"}
)

// BuildEnvoyFilterClusterPatch returns an envoy config patch that adds a cluster to the gateway.
func BuildEnvoyFilterClusterPatch(host string, port int, mtls bool, clusterPatchBuilder func(string, int, bool) map[string]any) ([]*istioapinetworkingv1alpha3.EnvoyFilter_EnvoyConfigObjectPatch, error) {
	patchRaw, _ := json.Marshal(map[string]any{"operation": "ADD", "value": clusterPatchBuilder(host, port, mtls)})
	patch := &istioapinetworkingv1alpha3.EnvoyFilter_Patch{}
	if err := patch.UnmarshalJSON(patchRaw); err != nil {
		return nil, err
	}

	return []*istioapinetworkingv1alpha3.EnvoyFilter_EnvoyConfigObjectPatch{
		{
			ApplyTo: istioapinetworkingv1alpha3.EnvoyFilter_CLUSTER,
			Match: &istioapinetworkingv1alpha3.EnvoyFilter_EnvoyConfigObjectMatch{
				ObjectTypes: &istioapinetworkingv1alpha3.EnvoyFilter_EnvoyConfigObjectMatch_Cluster{
					Cluster: &istioapinetworkingv1alpha3.EnvoyFilter_ClusterMatch{
						Service: host,
					},
				},
			},
			Patch: patch,
		},
	}, nil
}

// BuildEnvoyFilterWasmPatch returns an envoy config patch that adds a wasm HTTP filter to the gateway.
func BuildEnvoyFilterWasmPatch(wasmURL, imagePullSecret, imageSHA, clusterName string, pluginConfig *structpb.Struct) ([]*istioapinetworkingv1alpha3.EnvoyFilter_EnvoyConfigObjectPatch, error) {
	wasmFilterConfig, err := buildWasmFilterConfig(wasmURL, imagePullSecret, imageSHA, clusterName, pluginConfig)
	if err != nil {
		return nil, err
	}

	patchValue := map[string]any{
		"name": "envoy.filters.http.wasm",
		"typed_config": map[string]any{
			"@type":    "type.googleapis.com/udpa.type.v1.TypedStruct",
			"type_url": "type.googleapis.com/envoy.extensions.filters.http.wasm.v3.Wasm",
			"value":    wasmFilterConfig,
		},
	}

	patchRaw, _ := json.Marshal(map[string]any{
		"operation": "INSERT_BEFORE",
		"value":     patchValue,
	})
	patch := &istioapinetworkingv1alpha3.EnvoyFilter_Patch{}
	if err := patch.UnmarshalJSON(patchRaw); err != nil {
		return nil, err
	}

	return []*istioapinetworkingv1alpha3.EnvoyFilter_EnvoyConfigObjectPatch{
		{
			ApplyTo: istioapinetworkingv1alpha3.EnvoyFilter_HTTP_FILTER,
			Match: &istioapinetworkingv1alpha3.EnvoyFilter_EnvoyConfigObjectMatch{
				Context: istioapinetworkingv1alpha3.EnvoyFilter_GATEWAY,
				ObjectTypes: &istioapinetworkingv1alpha3.EnvoyFilter_EnvoyConfigObjectMatch_Listener{
					Listener: &istioapinetworkingv1alpha3.EnvoyFilter_ListenerMatch{
						FilterChain: &istioapinetworkingv1alpha3.EnvoyFilter_ListenerMatch_FilterChainMatch{
							Filter: &istioapinetworkingv1alpha3.EnvoyFilter_ListenerMatch_FilterMatch{
								Name: "envoy.filters.network.http_connection_manager",
								SubFilter: &istioapinetworkingv1alpha3.EnvoyFilter_ListenerMatch_SubFilterMatch{
									Name: "envoy.filters.http.router",
								},
							},
						},
					},
				},
			},
			Patch: patch,
		},
	}, nil
}

// buildWasmFilterConfig builds the Envoy wasm filter configuration
func buildWasmFilterConfig(wasmURL, imagePullSecret, imageSHA, clusterName string, pluginConfig *structpb.Struct) (map[string]any, error) {
	config := map[string]any{
		"name":    "kuadrant-wasm-shim",
		"root_id": "kuadrant_wasm_shim",
		"vm_config": map[string]any{
			// vm_id is derived from the wasm content SHA so that a content change
			// forces a new Envoy Wasm VM (vm_key = hash(vm_id, config, code)) even
			// when the code isn't yet in the remote cache. Prevents the stale-VM
			// reuse bug on in-place SHA updates (kuadrant-operator#2351).
			"vm_id":   imageSHA,
			"runtime": "envoy.wasm.runtime.v8",
			"code": map[string]any{
				"remote": map[string]any{
					"http_uri": map[string]any{
						"uri":     wasmURL,
						"timeout": wasmFetchRequestTimeout,
						"cluster": clusterName,
					},
					"sha256": imageSHA,
					"retry_policy": map[string]any{
						"retry_back_off": map[string]any{
							"base_interval": wasmFetchBaseInterval,
							"max_interval":  wasmFetchMaxInterval,
						},
						"num_retries": wasmFetchNumRetries,
					},
				},
			},
			"allow_precompiled": true,
		},
		"failure_policy": "FAIL_RELOAD",
	}

	if pluginConfig != nil {
		configJSON, err := pluginConfig.MarshalJSON()
		if err != nil {
			return nil, fmt.Errorf("failed to marshal plugin config: %w", err)
		}
		config["configuration"] = map[string]any{
			"@type": "type.googleapis.com/google.protobuf.StringValue",
			"value": string(configJSON),
		}
	}

	// Add image pull secret if provided
	if imagePullSecret != "" {
		if vmConfig, ok := config["vm_config"].(map[string]any); ok {
			if code, ok := vmConfig["code"].(map[string]any); ok {
				if remote, ok := code["remote"].(map[string]any); ok {
					remote["image_pull_secret"] = imagePullSecret
				}
			}
		}
	}

	return map[string]any{
		"config": config,
	}, nil
}

func EqualEnvoyFilters(a, b *istioclientgonetworkingv1alpha3.EnvoyFilter) bool {
	if a.Spec.Priority != b.Spec.Priority || !maps.Equal(a.Spec.WorkloadSelector.GetLabels(), b.Spec.WorkloadSelector.GetLabels()) {
		return false
	}

	aConfigPatches := a.Spec.ConfigPatches
	bConfigPatches := b.Spec.ConfigPatches
	if len(aConfigPatches) != len(bConfigPatches) {
		return false
	}
	return lo.EveryBy(aConfigPatches, func(aConfigPatch *istioapinetworkingv1alpha3.EnvoyFilter_EnvoyConfigObjectPatch) bool {
		return lo.SomeBy(bConfigPatches, func(bConfigPatch *istioapinetworkingv1alpha3.EnvoyFilter_EnvoyConfigObjectPatch) bool {
			if aConfigPatch == nil && bConfigPatch == nil {
				return true
			}
			if (aConfigPatch == nil && bConfigPatch != nil) || (aConfigPatch != nil && bConfigPatch == nil) {
				return false
			}

			// apply_to
			if aConfigPatch.ApplyTo != bConfigPatch.ApplyTo {
				return false
			}

			// match comparison depends on patch type
			switch aConfigPatch.ApplyTo {
			case istioapinetworkingv1alpha3.EnvoyFilter_HTTP_FILTER:
				// HTTP_FILTER uses listener match
				aListener := aConfigPatch.Match.GetListener()
				bListener := bConfigPatch.Match.GetListener()
				if (aListener == nil) != (bListener == nil) {
					return false
				}
				// For HTTP_FILTER patches, compare the match structure using protobuf equality
				if aListener != nil && bListener != nil {
					if !proto.Equal(aConfigPatch.Match, bConfigPatch.Match) {
						return false
					}
				}
			case istioapinetworkingv1alpha3.EnvoyFilter_CLUSTER:
				// CLUSTER uses cluster match
				aCluster := aConfigPatch.Match.GetCluster()
				bCluster := bConfigPatch.Match.GetCluster()
				if aCluster == nil || bCluster == nil {
					return false
				}
				if aCluster.Service != bCluster.Service || aCluster.PortNumber != bCluster.PortNumber || aCluster.Subset != bCluster.Subset {
					return false
				}
			default:
				// For other patch types, compare the match structure using protobuf equality
				if !proto.Equal(aConfigPatch.Match, bConfigPatch.Match) {
					return false
				}
			}

			// patch
			aPatch := aConfigPatch.Patch
			bPatch := bConfigPatch.Patch

			if aPatch.Operation != bPatch.Operation || aPatch.FilterClass != bPatch.FilterClass {
				return false
			}

			// For HTTP_FILTER patches, the patch value embeds the Kuadrant wasm-shim
			// config as an opaque string that may use different on-wire encodings
			// (plain JSON or the gzip+base64 envelope). proto.Equal compares that
			// string byte-for-byte and cannot see through the encoding, so a mere
			// encoding difference - e.g. right after an operator upgrade that reads a
			// pre-existing plain-JSON config - would be reported as a change. Compare
			// the embedded config semantically instead, and the rest of the patch
			// value structurally.
			if aConfigPatch.ApplyTo == istioapinetworkingv1alpha3.EnvoyFilter_HTTP_FILTER {
				return equalWasmHTTPFilterPatchValues(aPatch.Value, bPatch.Value)
			}

			// Use protobuf equality for patch values to handle non-deterministic map ordering.
			return proto.Equal(aPatch.Value, bPatch.Value)
		})
	})
}

// equalWasmHTTPFilterPatchValues compares two HTTP_FILTER patch values that embed
// the Kuadrant wasm-shim configuration. The embedded config is compared
// semantically via wasm.Config.EqualTo (encoding-agnostic: it decodes both plain
// JSON and the gzip+base64 envelope), while the remainder of the patch value
// (filter name, vm_config/SHA, failure policy, etc.) is compared structurally via
// proto.Equal.
func equalWasmHTTPFilterPatchValues(a, b *structpb.Struct) bool {
	aCfgStr, aRest := splitWasmPluginConfig(a)
	bCfgStr, bRest := splitWasmPluginConfig(b)

	// Compare the embedded wasm config semantically - never by its encoded bytes.
	// The on-wire encoding (gzip output, key ordering) is an implementation detail
	// and not a reliable equality signal, so if a present config cannot be decoded
	// we treat it as changed rather than falling back to a byte comparison.
	switch {
	case aCfgStr == "" && bCfgStr == "":
		// no embedded config on either side; nothing extra to compare
	case aCfgStr == "" || bCfgStr == "":
		// embedded config present on only one side
		return false
	default:
		// The config string (envelope) is blanked in aRest/bRest, so its
		// maxDecompressedBytes is not covered by the proto.Equal below. Compare it
		// explicitly so a change to the limit triggers an update.
		if wasm.ConfigMaxDecompressedBytes([]byte(aCfgStr)) != wasm.ConfigMaxDecompressedBytes([]byte(bCfgStr)) {
			return false
		}
		aCfg, err := wasm.ConfigFromJSON(&apiextensionsv1.JSON{Raw: []byte(aCfgStr)})
		if err != nil {
			return false
		}
		bCfg, err := wasm.ConfigFromJSON(&apiextensionsv1.JSON{Raw: []byte(bCfgStr)})
		if err != nil {
			return false
		}
		if !aCfg.EqualTo(bCfg) {
			return false
		}
	}

	// Compare the remainder of the patch structurally. splitWasmPluginConfig has
	// blanked the config string on both sides, so the encoded bytes are never
	// compared here.
	return proto.Equal(aRest, bRest)
}

// splitWasmPluginConfig returns the wasm-shim config string embedded in an
// HTTP_FILTER patch value (typed_config.value.config.configuration.value) and a
// deep clone of the patch value with that config string blanked out, so the
// remainder can be compared independently of the config encoding. If the config
// string is not present, it returns "" and a clone of the input.
func splitWasmPluginConfig(v *structpb.Struct) (string, *structpb.Struct) {
	if v == nil {
		return "", nil
	}
	clone := proto.Clone(v).(*structpb.Struct)
	configuration := clone.GetFields()["typed_config"].GetStructValue().
		GetFields()["value"].GetStructValue().
		GetFields()["config"].GetStructValue().
		GetFields()["configuration"].GetStructValue()
	if configuration == nil {
		return "", clone
	}
	valField, ok := configuration.GetFields()["value"]
	if !ok {
		return "", clone
	}
	configuration.GetFields()["value"] = structpb.NewStringValue("")
	return valField.GetStringValue(), clone
}

func ConditionToProperConditionFunc(istioCondition *istioapimetav1alpha1.IstioCondition, _ int) metav1.Condition {
	return metav1.Condition{
		Type:    istioCondition.GetType(),
		Status:  metav1.ConditionStatus(istioCondition.GetStatus()),
		Reason:  istioCondition.GetReason(),
		Message: istioCondition.GetMessage(),
	}
}

func IsEnvoyFilterInstalled(restMapper meta.RESTMapper) (bool, error) {
	return utils.IsCRDInstalled(
		restMapper,
		istioclientgonetworkingv1alpha3.GroupName,
		"EnvoyFilter",
		istioclientgonetworkingv1alpha3.SchemeGroupVersion.Version)
}

func IsWASMPluginInstalled(restMapper meta.RESTMapper) (bool, error) {
	return utils.IsCRDInstalled(
		restMapper,
		istioclientgoextensionv1alpha1.GroupName,
		"WasmPlugin",
		istioclientgoextensionv1alpha1.SchemeGroupVersion.Version)
}

func IsPeerAuthenticationInstalled(restMapper meta.RESTMapper) (bool, error) {
	return utils.IsCRDInstalled(
		restMapper,
		istiosecurityv1.GroupName,
		"PeerAuthentication",
		istiosecurityv1.SchemeGroupVersion.Version)
}

func IsIstioInstalled(restMapper meta.RESTMapper) (bool, error) {
	ok, err := IsWASMPluginInstalled(restMapper)
	if err != nil {
		return false, err
	}
	if !ok {
		return false, nil
	}

	ok, err = IsEnvoyFilterInstalled(restMapper)
	if err != nil {
		return false, err
	}
	if !ok {
		return false, nil
	}

	ok, err = IsPeerAuthenticationInstalled(restMapper)
	if err != nil {
		return false, err
	}
	if !ok {
		return false, nil
	}

	// Istio found
	return true, nil
}

func LinkGatewayToEnvoyFilter(objs controller.Store) machinery.LinkFunc {
	gateways := lo.Map(objs.FilterByGroupKind(machinery.GatewayGroupKind), func(obj controller.Object, _ int) machinery.Object {
		return &machinery.Gateway{Gateway: obj.(*gatewayapiv1.Gateway)}
	})

	return machinery.LinkFunc{
		From: machinery.GatewayGroupKind,
		To:   EnvoyFilterGroupKind,
		Func: func(child machinery.Object) []machinery.Object {
			envoyFilter := child.(*controller.RuntimeObject).Object.(*istioclientgonetworkingv1alpha3.EnvoyFilter)
			gatewayName := envoyFilter.Spec.WorkloadSelector.GetLabels()[GatewayNameLabel]
			if gatewayName == "" {
				// todo(remove): fallback migration of targetRefs to workloadSelector
				for _, ref := range envoyFilter.Spec.TargetRefs {
					group := ref.GetGroup()
					if group == "" {
						group = machinery.GatewayGroupKind.Group
					}
					kind := ref.GetKind()
					if kind == "" {
						kind = machinery.GatewayGroupKind.Kind
					}
					if group == machinery.GatewayGroupKind.Group && kind == machinery.GatewayGroupKind.Kind {
						gatewayName = ref.GetName()
						break
					}
				}
			}
			return lo.Filter(gateways, func(obj machinery.Object, _ int) bool {
				return obj.GetName() == gatewayName && obj.GetNamespace() == envoyFilter.GetNamespace()
			})
		},
	}
}

func LinkKuadrantToPeerAuthentication(objs controller.Store) machinery.LinkFunc {
	kuadrants := lo.Map(objs.FilterByGroupKind(kuadrantv1beta1.KuadrantGroupKind), controller.ObjectAs[machinery.Object])

	return machinery.LinkFunc{
		From: kuadrantv1beta1.KuadrantGroupKind,
		To:   PeerAuthenticationGroupKind,
		Func: func(child machinery.Object) []machinery.Object {
			return lo.Filter(kuadrants, func(k machinery.Object, _ int) bool {
				return k.GetNamespace() == child.GetNamespace() && child.GetName() == "default"
			})
		},
	}
}
