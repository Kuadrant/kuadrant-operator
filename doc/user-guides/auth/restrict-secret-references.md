# Restrict which namespaces can reference Secrets in AuthPolicies

Kuadrant creates the AuthConfigs for every AuthPolicy in the namespace of the `Kuadrant` custom resource (the Kuadrant namespace), and Authorino reads the Secrets those AuthConfigs reference from that namespace. Any AuthPolicy, in any namespace, can therefore reference a Secret of the Kuadrant namespace by name, including Secrets its author has no permission to read. Some of those fields send the Secret's value to an endpoint the author chooses, for example `sharedSecretRef` on an HTTP metadata source or callback. API key and client certificate (`x509`) authentication with `allNamespaces: true` go further: they make the AuthPolicy's routes accept credentials stored in Secrets of any namespace.

The [ValidatingAdmissionPolicy](https://kubernetes.io/docs/reference/access-authn-authz/validating-admission-policy/) in this guide lets a cluster administrator choose which namespaces may define such rules. AuthPolicies in any other namespace that define them are rejected when they are created or when their spec is changed.

## What the policy covers

AuthPolicy fields in `spec.rules`, `spec.defaults.rules` and `spec.overrides.rules`:

| Section | Field |
|---|---|
| `authentication` | `oauth2Introspection.credentialsRef`, `apiKey.allNamespaces: true`, `x509.allNamespaces: true` |
| `metadata` | `http.sharedSecretRef`, `http.oauth2.clientSecretRef`, `uma.credentialsRef` |
| `authorization` | `opa.externalPolicy.sharedSecretRef`, `opa.externalPolicy.oauth2.clientSecretRef`, `spicedb.sharedSecretRef` |
| `response.success` | `headers.*.wristband.signingKeyRefs`, `filters.*.wristband.signingKeyRefs` |
| `callbacks` | `http.sharedSecretRef`, `http.oauth2.clientSecretRef` |

API key and client certificate authentication without `allNamespaces` select Secrets by label in the Kuadrant namespace and are not affected. Outbound URLs (`url`, `endpoint`) are not restricted by this policy.

## Prerequisites

- **Kubernetes 1.30 or newer** (OpenShift 4.17 or newer), where ValidatingAdmissionPolicy is generally available (`admissionregistration.k8s.io/v1`).
- Permission to create cluster-scoped `ValidatingAdmissionPolicy` and `ValidatingAdmissionPolicyBinding` resources.
- `kubectl` and `jq` 1.6 or newer, for the audit command in step 2.

## 1. Choose the trusted namespaces

Only AuthPolicies in the trusted namespaces may use the fields above. Always include the Kuadrant namespace. Add other namespaces only if everyone who can create, update or patch AuthPolicies in them may use any Secret in the Kuadrant namespace and accept credentials from any namespace, for example a namespace of Gateways that only platform engineers manage.

## 2. Find existing AuthPolicies that reference Secrets

The admission policy does not touch existing resources. List the AuthPolicies outside the trusted namespaces that already use the fields above, replacing the namespaces in `trusted`:

```sh
policies=$(kubectl get authpolicies -A -o json) && printf '%s\n' "$policies" | jq -r --arg trusted "kuadrant-system,gateway-system" '
  def secretRef: type == "object" and has("name");
  def keyRefs:   type == "array"  and length > 0;
  def allNs:     . == true;
  def ruleSets:  (.rules // {}), (.defaults.rules // {}), (.overrides.rules // {});
  def covered:
    (.authentication[]?.oauth2Introspection.credentialsRef       | select(secretRef)),
    (.authentication[]?.apiKey.allNamespaces                     | select(allNs)),
    (.authentication[]?.x509.allNamespaces                       | select(allNs)),
    (.metadata[]?.http.sharedSecretRef                           | select(secretRef)),
    (.metadata[]?.http.oauth2.clientSecretRef                    | select(secretRef)),
    (.metadata[]?.uma.credentialsRef                             | select(secretRef)),
    (.authorization[]?.opa.externalPolicy.sharedSecretRef        | select(secretRef)),
    (.authorization[]?.opa.externalPolicy.oauth2.clientSecretRef | select(secretRef)),
    (.authorization[]?.spicedb.sharedSecretRef                   | select(secretRef)),
    (.response.success.headers[]?.wristband.signingKeyRefs       | select(keyRefs)),
    (.response.success.filters[]?.wristband.signingKeyRefs       | select(keyRefs)),
    (.callbacks[]?.http.sharedSecretRef                          | select(secretRef)),
    (.callbacks[]?.http.oauth2.clientSecretRef                   | select(secretRef));
  .items[]
  | select(.metadata.namespace as $ns | ($trusted | split(",") | map(ltrimstr(" ") | rtrimstr(" "))) | index($ns) | not)
  | select(any(.spec | ruleSets | covered; .))
  | "\(.metadata.namespace)/\(.metadata.name)"'
```

If `kubectl get` fails, the command stops with its error instead of printing an empty list.

Review each result. An AuthPolicy can only target a Gateway or route in its own namespace, so a rule you want to keep cannot simply be moved to a trusted namespace. Either add its namespace to the trusted namespaces, if it meets the condition in step 1, or rewrite the rule without the Secret reference. You remove the AuthPolicies you did not expect in [step 5](#5-remove-unexpected-authpolicies), once the admission policy is in place.

## 3. Create the ValidatingAdmissionPolicy

```sh
kubectl apply -f - <<'EOF'
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicy
metadata:
  name: authpolicy-secret-references
spec:
  failurePolicy: Fail
  matchConstraints:
    resourceRules:
      - apiGroups: ["kuadrant.io"]
        apiVersions: ["*"]
        operations: ["CREATE", "UPDATE"]
        resources: ["authpolicies"]
  variables:
    # spec.rules, spec.defaults.rules and spec.overrides.rules
    - name: ruleSets
      expression: >-
        (has(object.spec.rules) ? [object.spec.rules] : []) +
        (has(object.spec.defaults) && has(object.spec.defaults.rules) ? [object.spec.defaults.rules] : []) +
        (has(object.spec.overrides) && has(object.spec.overrides.rules) ? [object.spec.overrides.rules] : [])
    - name: authenticationRefs
      expression: >-
        variables.ruleSets.exists(r, has(r.authentication) && r.authentication.exists(k,
          has(r.authentication[k].oauth2Introspection) && has(r.authentication[k].oauth2Introspection.credentialsRef)))
    - name: allNamespacesSelectors
      expression: >-
        variables.ruleSets.exists(r, has(r.authentication) && r.authentication.exists(k,
          (has(r.authentication[k].apiKey) && has(r.authentication[k].apiKey.allNamespaces) && r.authentication[k].apiKey.allNamespaces) ||
          (has(r.authentication[k].x509) && has(r.authentication[k].x509.allNamespaces) && r.authentication[k].x509.allNamespaces)))
    - name: metadataRefs
      expression: >-
        variables.ruleSets.exists(r, has(r.metadata) && r.metadata.exists(k,
          (has(r.metadata[k].http) && (has(r.metadata[k].http.sharedSecretRef) || has(r.metadata[k].http.oauth2))) ||
          (has(r.metadata[k].uma) && has(r.metadata[k].uma.credentialsRef))))
    - name: authorizationRefs
      expression: >-
        variables.ruleSets.exists(r, has(r.authorization) && r.authorization.exists(k,
          (has(r.authorization[k].opa) && has(r.authorization[k].opa.externalPolicy) &&
            (has(r.authorization[k].opa.externalPolicy.sharedSecretRef) || has(r.authorization[k].opa.externalPolicy.oauth2))) ||
          (has(r.authorization[k].spicedb) && has(r.authorization[k].spicedb.sharedSecretRef))))
    - name: responseRefs
      expression: >-
        variables.ruleSets.exists(r, has(r.response) && has(r.response.success) && (
          (has(r.response.success.headers) && r.response.success.headers.exists(k,
            has(r.response.success.headers[k].wristband) && has(r.response.success.headers[k].wristband.signingKeyRefs) &&
            size(r.response.success.headers[k].wristband.signingKeyRefs) > 0)) ||
          (has(r.response.success.filters) && r.response.success.filters.exists(k,
            has(r.response.success.filters[k].wristband) && has(r.response.success.filters[k].wristband.signingKeyRefs) &&
            size(r.response.success.filters[k].wristband.signingKeyRefs) > 0))))
    - name: callbackRefs
      expression: >-
        variables.ruleSets.exists(r, has(r.callbacks) && r.callbacks.exists(k,
          has(r.callbacks[k].http) && (has(r.callbacks[k].http.sharedSecretRef) || has(r.callbacks[k].http.oauth2))))
    - name: referencesSecrets
      expression: >-
        variables.authenticationRefs || variables.allNamespacesSelectors || variables.metadataRefs ||
        variables.authorizationRefs || variables.responseRefs || variables.callbackRefs
    # Updates that leave the spec untouched (labels, annotations, finalizers) are always allowed,
    # so existing AuthPolicies keep working and Kuadrant can still manage its finalizer.
    - name: specUnchanged
      expression: "request.operation == 'UPDATE' && object.spec == oldObject.spec"
  validations:
    - expression: "variables.specUnchanged || !variables.referencesSecrets"
      messageExpression: >-
        'AuthPolicies in namespace ' + object.metadata.namespace + ' cannot reference Secrets by name ' +
        '(credentialsRef, sharedSecretRef, oauth2 clientSecretRef, wristband signingKeyRefs) ' +
        'or set allNamespaces on apiKey or x509 authentication. ' +
        'Ask a cluster administrator to define this rule in a trusted namespace.'
      reason: Forbidden
EOF
```

## 4. Bind it to every namespace except the trusted ones

Replace the values with your trusted namespaces. The `kubernetes.io/metadata.name` label is set by the API server to the namespace name and cannot be changed by namespace users.

```sh
kubectl apply -f - <<'EOF'
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicyBinding
metadata:
  name: authpolicy-secret-references
spec:
  policyName: authpolicy-secret-references
  validationActions: ["Deny"]
  matchResources:
    namespaceSelector:
      matchExpressions:
        - key: kubernetes.io/metadata.name
          operator: NotIn
          values: ["kuadrant-system", "gateway-system"]
EOF
```

To change the trusted namespaces later, edit this binding. No restart is needed.

## 5. Remove unexpected AuthPolicies

Run the command from [step 2](#2-find-existing-authpolicies-that-reference-secrets) again. It now also lists any AuthPolicy created or changed between the first audit and the binding; the admission policy does not reject those afterwards. Delete the AuthPolicies you did not expect.

Then rotate the Secrets they referenced, but only after Kuadrant has removed their rules from the AuthConfigs in the Kuadrant namespace. Kuadrant updates the AuthConfigs after the AuthPolicy is deleted, and, until then, a rule that sends a Secret to an endpoint keeps sending the new value. For example, check that the rule's URL no longer appears in any AuthConfig, replacing `kuadrant-system` with your Kuadrant namespace:

```sh
authconfigs=$(kubectl get authconfigs -n kuadrant-system -o yaml) && { printf '%s\n' "$authconfigs" | grep -c 'https://unexpected.example.com' || true; }
```

It should print `0`. If `kubectl get` fails, it prints its error instead of a count.

## 6. Verify

In a namespace that is not trusted, for example `default`, a server-side dry run of an AuthPolicy with a `sharedSecretRef` is rejected. A dry run creates nothing:

```sh
kubectl create --dry-run=server -f - <<'EOF'
apiVersion: kuadrant.io/v1
kind: AuthPolicy
metadata:
  generateName: secret-ref-test-
  namespace: default
spec:
  targetRef:
    group: gateway.networking.k8s.io
    kind: HTTPRoute
    name: some-route
  rules:
    metadata:
      m:
        http:
          url: https://example.com
          sharedSecretRef:
            name: some-secret
            key: token
EOF
# Error from server (Forbidden): ... ValidatingAdmissionPolicy 'authpolicy-secret-references' with binding
# 'authpolicy-secret-references' denied request: AuthPolicies in namespace default cannot reference Secrets by name ...
```

The same AuthPolicy in a trusted namespace is accepted.

## How existing AuthPolicies behave

- AuthPolicies that existed before the admission policy keep working, and changes to their labels, annotations and finalizers are still allowed.
- Any change to the spec of such an AuthPolicy is rejected while it still uses one of the fields above. Removing them is allowed.
- Use the command in [step 2](#2-find-existing-authpolicies-that-reference-secrets) to find them.

## Remove the restriction

```sh
kubectl delete validatingadmissionpolicybinding authpolicy-secret-references
kubectl delete validatingadmissionpolicy authpolicy-secret-references
```
