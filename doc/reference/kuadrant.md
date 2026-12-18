# The Kuadrant Custom Resource Definition (CRD)

## Which Kuadrant CR is used

The operator uses a single `Kuadrant` CR, and creates Authorino, Limitador and the AuthConfigs in its namespace. It only uses a `Kuadrant` CR in the trusted namespace, and ignores `Kuadrant` CRs in any other namespace:

- the namespace in the `KUADRANT_NAMESPACE` environment variable of the operator, if set;
- otherwise the namespace recorded in the `kuadrant-trusted-namespace` ConfigMap, under the `namespace` key, in the operator's namespace.

If neither is set (including when the ConfigMap's `namespace` entry is missing or empty), the operator records the namespace of the oldest `Kuadrant` CR in that ConfigMap: on upgrade, the CR that was already in use; on a new install, the first one created. Create your `Kuadrant` CR before giving other users access to the cluster, or set `KUADRANT_NAMESPACE`. After upgrading, check that the ConfigMap names your namespace (`kubectl get configmap kuadrant-trusted-namespace -n <operator-namespace> -o jsonpath='{.data.namespace}'`); if another `Kuadrant` CR was older than yours, its namespace is recorded instead.

If the trusted namespace has no `Kuadrant` CR, the operator uses none: `Kuadrant` CRs in other namespaces are ignored, the gateways' Kuadrant configuration is removed, and policies are not enforced (they report `Enforced=False`). The operator logs an error naming the ignored namespaces.

To move Kuadrant to another namespace, set `KUADRANT_NAMESPACE` (with OLM, in the Subscription's `spec.config.env`), or edit the ConfigMap and restart the operator. If the ConfigMap is deleted while the operator runs, the operator recreates it with the namespace in use.

Once the trusted namespace is known, the operator also sets `CLUSTER_WIDE_NAMESPACES` to it on the authorino-operator Deployment that it deploys. authorino-operator then honours `spec.clusterWide: true` only for `Authorino` CRs in that namespace and in its own namespace. A cluster-wide `Authorino` CR anywhere else gets no cluster-wide permissions, is not reconciled further, and reports `Ready=False` with reason `ClusterWideNotPermitted`. authorino-operator versions without this setting ignore the variable. authorino-operator follows an edit of the ConfigMap straight away, while the operator only reads it at start-up, so restart the operator right after editing it.

## kuadrant

| **Field** | **Type**                          | **Required** | **Description**                      |
|-----------|-----------------------------------|:------------:|--------------------------------------|
| `spec`    | [KuadrantSpec](#kuadrantspec)     |      No      | Blank specification                  |
| `status`  | [KuadrantStatus](#kuadrantstatus) |      No      | The status for the custom resources. |

### KuadrantSpec

| **Field** | **Type**                          | **Required** | **Description**                      |
|-----------|-----------------------------------|:------------:|--------------------------------------|
| `observability`    | [Observability](#observability)     | No | Kuadrant observability configuration. |
| `mtls`  | [mTLS](#mtls) |      No      | Two way authentication between kuadrant components. |
| `tokenRateLimiting` | [TokenRateLimiting](#tokenratelimiting) | No | Cluster-wide behavior for TokenRateLimitPolicy enforcement. |
| `components`  | [Components](#components) |      No      | **Deprecated:** ignored. Kept only for backwards compatibility. |

#### TokenRateLimiting

Configures cluster-wide behavior for every `TokenRateLimitPolicy` in the cluster.

| **Field** | **Type** | **Required** | **Description**                      |
|-----------|----------|:------------:|--------------------------------------|
| `mode`    | String   | No | Enforcement mode for token limits. One of `Reservation` (default) or `Optimistic`. |

- **`Reservation`** (default): On request arrival the gateway *reserves* an estimated token amount from Limitador and, once the upstream responds, *commits* the actual usage (releasing the difference). This closes the race window that exists between checking and reporting under concurrency. See [RFC 0021](https://github.com/Kuadrant/architecture/blob/main/rfcs/0021-token-rate-limit-reservations.md). Reservation behavior per limit is tuned with [`spec.limits.<name>.reservation`](tokenratelimitpolicy.md#reservation) on the `TokenRateLimitPolicy`. **The reserved amount defaults to `0` (no capacity held) when not set explicitly** — this makes Reservation mode behave like Optimistic for policies that don't opt in, so upgrading is behavior-neutral; see [`reservation`](tokenratelimitpolicy.md#reservation) for details.
- **`Optimistic`**: On request arrival the gateway checks the limit with `hits_addend=0` and, once the upstream responds, reports the actual usage. Simpler, but two concurrent requests can both pass the check before either reports, so the limit can be briefly overshot.

The mode is cluster-wide: it is not settable per policy. When `spec.tokenRateLimiting` is omitted, `Reservation` is used.

#### mTLS

| **Field** | **Type**                          | **Required** | **Description**                      |
|-----------|-----------------------------------|:------------:|--------------------------------------|
| `enable`    | Boolean     |  No | Enable mutual authentication communication between the gateway and the kuadrant data plane components. Default: `false`|
| `limitador` | Boolean     |  No | Enable mutual authentication communication between the gateway and Limitador. Default: `not set`|
| `authorino` | Boolean     |  No | Enable mutual authentication communication between the gateway and Authorino. Default: `not set`|

The truth table for limitador component is as follows:

| Spec |  Limtador mTLS enabled |
| --- | ---  |
| `{Enable: false, limitador: null}` | false |
| `{Enable: true, limitador: null}` | true |
| `{Enable: false, limitador: false}` | false |
| `{Enable: false, limitador: true}` | false |
| `{Enable: true, limitador: false}` | false |
| `{Enable: true, limitador: true}` | true |

The truth table for authorino component is as follows:

| Spec |  Authorino mTLS enabled |
| --- | ---  |
| `{Enable: false, authorino: null}` | false |
| `{Enable: true, authorino: null}` | true |
| `{Enable: false, authorino: false}` | false |
| `{Enable: false, authorino: true}` | false |
| `{Enable: true, authorino: false}` | false |
| `{Enable: true, authorino: true}` | true |

#### Observability

Configures telemetry and monitoring settings for Kuadrant components. When enabled, it configures logging, tracing, and other observability features for both the control plane and data plane components.

| **Field** | **Type**                          | **Required** | **Description**                      |
|-----------|-----------------------------------|:------------:|--------------------------------------|
| `enable`    | Boolean     |  No | Enable observability on kuadrant. Default: `false` |
| `dataPlane` | [DataPlane](#dataplane) | No | Configures observability settings for the data plane components. |
| `tracing` | [Tracing](#tracing) | No | Configures distributed tracing for request flows through the system. |

##### DataPlane

Configures observability for data plane components (WASM filters). Controls OpenTelemetry trace filtering and request correlation features.

| **Field** | **Type**                          | **Required** | **Description**                      |
|-----------|-----------------------------------|:------------:|--------------------------------------|
| `defaultLevels` | [][LogLevel](#loglevel) | No | Specifies the OpenTelemetry trace filtering levels for WASM modules. Controls which trace spans are exported to your observability backend (Jaeger, Tempo, etc.). The highest priority level set determines the filter level. **Important:** This controls trace span filtering, not gateway pod log verbosity. To control logs visible via `kubectl logs`, configure Envoy's log level separately. |
| `httpHeaderIdentifier` | String | No | Specifies the HTTP header name used to identify and correlate requests in traces (e.g., "x-request-id", "x-correlation-id"). If set, this header value will be included in trace spans for request correlation across components. |

###### LogLevel

Defines a trace filtering level. The highest priority level set (DEBUG > INFO > WARN > ERROR) determines the OTEL trace filter. Only one field should be set per LogLevel entry.

| **Field** | **Type**                          | **Required** | **Description**                      |
|-----------|-----------------------------------|:------------:|--------------------------------------|
| `debug` | String | No | Debug level for trace filtering - highest verbosity, most spans exported. **Current implementation (MVP):** Set to `"true"` to enable. **Future:** Will support CEL expressions for dynamic request-time evaluation. |
| `info` | String | No | Info level for trace filtering. **Current implementation (MVP):** Set to `"true"` to enable. **Future:** Will support CEL expressions. |
| `warn` | String | No | Warn level for trace filtering. **Current implementation (MVP):** Set to `"true"` to enable. **Future:** Will support CEL expressions. |
| `error` | String | No | Error level for trace filtering - lowest verbosity, minimal spans exported. **Current implementation (MVP):** Set to `"true"` to enable. **Future:** Will support CEL expressions. |

**Example:**
```yaml
dataPlane:
  defaultLevels:
    - debug: "true"  # Enable DEBUG level trace filtering
  httpHeaderIdentifier: x-request-id
```

##### Tracing

Configures distributed tracing integration for request flows. It enables tracing spans to be exported to external tracing systems (e.g., Jaeger, Zipkin, Tempo).

| **Field** | **Type**                          | **Required** | **Description**                      |
|-----------|-----------------------------------|:------------:|--------------------------------------|
| `defaultEndpoint` | String | No | The default URL of the tracing collector backend where spans should be sent. This endpoint is used by Auth (Authorino), RateLimiting (Limitador) and WASM services for exporting trace data. If tracing endpoints have been configured directly in Authorino or Limitador CRs, those take precedence over this default value. Note: Per-gateway overrides are not currently supported. |
| `insecure` | Boolean | No | Controls whether to skip TLS certificate verification. Default: `false` |

#### Components

> **Deprecated:** This section is kept only for backwards compatibility and is ignored by the operator. The developer portal is now enabled by default (GA) and cannot be turned off.

| **Field** | **Type**                          | **Required** | **Description**                      |
|-----------|-----------------------------------|:------------:|--------------------------------------|
| `developerPortal`    | [DeveloperPortal](#developerportal)     |  No | **Deprecated:** ignored no-op, kept only for backwards compatibility. |

##### DeveloperPortal

> **Deprecated:** This field is ignored. The developer portal (including the APIProduct and APIKeyRequest CRDs) is always enabled as of GA. The field is retained only for backwards compatibility and has no effect regardless of its value.

| **Field** | **Type**                          | **Required** | **Description**                      |
|-----------|-----------------------------------|:------------:|--------------------------------------|
| `enabled`    | Boolean     |  No | **Deprecated:** ignored. The developer portal is always enabled; setting this to `true` or `false` has no effect. |

### KuadrantStatus

| **Field**            | **Type**                                                                                     | **Description**                                                                                                                     |
|----------------------|----------------------------------------------------------------------------------------------|-------------------------------------------------------------------------------------------------------------------------------------|
| `observedGeneration` | String                                                                                       | Number of the last observed generation of the resource. Use it to check if the status info is up to date with latest resource spec. |
| `conditions`         | [][ConditionSpec](https://pkg.go.dev/k8s.io/apimachinery@v0.28.4/pkg/apis/meta/v1#Condition) | List of conditions that define that status of the resource.                                                                         |
| `mtlsLimitador` | Boolean | Limitador mTLS enabled. |
| `mtlsAuthorino` | Boolean | Authorino mTLS enabled. |
