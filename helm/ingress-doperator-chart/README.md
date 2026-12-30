# Ingress Operator Helm Chart

This Helm chart deploys the ingress-doperator, a Kubernetes operator that translates Ingress resources to Gateway API resources (Gateway and HTTPRoute).

## Prerequisites

- Kubernetes 1.19+
- Helm 3.0+
- Gateway API CRDs installed in your cluster
- A Gateway namespace (default: `nginx-fabric`)

## Installing Gateway API CRDs

Before installing this chart, ensure the Gateway API CRDs are installed:

```bash
kubectl apply -f https://github.com/kubernetes-sigs/gateway-api/releases/download/v1.7.1/standard-install.yaml
```

## Installing the Chart

First, create the Gateway namespace:

```bash
kubectl create namespace nginx-fabric
```

Install the chart:

```bash
helm install ingress-doperator ./helm/ingress-doperator
```

Or with custom values:

```bash
helm install ingress-doperator ./helm/ingress-doperator \
  --set operator.gatewayNamespace=my-gateway-namespace \
  --set operator.enableDeletion=true
```

## Uninstalling the Chart

```bash
helm uninstall ingress-doperator
```

## Configuration

The following table lists the configurable parameters of the ingress-doperator chart and their default values.

### General Configuration

| Parameter | Description | Default |
|-----------|-------------|---------|
| `replicaCount` | Number of operator replicas | `1` |
| `image.repository` | Operator image repository | `fiksn/ingress-doperator` |
| `image.pullPolicy` | Image pull policy | `IfNotPresent` |
| `image.tag` | Image tag (overrides chart appVersion) | `latest` |
| `imagePullSecrets` | Image pull secrets | `[]` |
| `nameOverride` | Override chart name | `""` |
| `fullnameOverride` | Override full chart name | `""` |

### Service Account

| Parameter | Description | Default |
|-----------|-------------|---------|
| `serviceAccount.create` | Create service account | `true` |
| `serviceAccount.annotations` | Service account annotations | `{}` |
| `serviceAccount.name` | Service account name | `""` |

### Security

| Parameter | Description | Default |
|-----------|-------------|---------|
| `podSecurityContext.runAsNonRoot` | Run as non-root user | `true` |
| `podSecurityContext.runAsUser` | User ID to run as | `65532` |
| `podSecurityContext.fsGroup` | Filesystem group | `65532` |
| `securityContext.allowPrivilegeEscalation` | Allow privilege escalation | `false` |
| `securityContext.capabilities.drop` | Dropped capabilities | `["ALL"]` |
| `securityContext.readOnlyRootFilesystem` | Read-only root filesystem | `true` |

### Resources

| Parameter | Description | Default |
|-----------|-------------|---------|
| `resources.limits.cpu` | CPU limit | `500m` |
| `resources.limits.memory` | Memory limit | `128Mi` |
| `resources.requests.cpu` | CPU request | `10m` |
| `resources.requests.memory` | Memory request | `64Mi` |

### Operator Configuration

| Parameter | Description | Default |
|-----------|-------------|---------|
| `operator.gatewayNamespace` | Namespace where Gateway resources are created | `nginx-fabric` |
| `operator.gatewayName` | Name of the Gateway resource | `ingress-gateway` |
| `operator.gatewayClassName` | GatewayClass to use | `nginx` |
| `operator.watchNamespaces` | Namespaces to watch, names or glob patterns like `team-*` (empty = all namespaces) | `[]` |
| `operator.ignoreNamespaces` | Namespaces whose Ingresses are never translated, names or glob patterns; wins over `watchNamespaces` | `[]` |
| `operator.ingressClassFilter` | Comma-separated glob patterns to filter ingress classes | `"*"` |
| `operator.ingressClassIgnoreFilter` | Comma-separated glob patterns for ingress classes to ignore | `""` |
| `operator.ingressClassEmpty` | Value used when an Ingress has no class set | `"none"` |
| `operator.wildcardListeners` | Comma-separated `*.<domain>=<namespace>/<secret>` entries; matching hostnames share one wildcard listener | `""` |
| `operator.httpRedirect` | Add a port 80 listener redirecting HTTP to HTTPS; HTTP-only hosts are served on it | `false` |
| `operator.gatewayGroups` | One Gateway per label/annotation value (or per Ingress with `groupBy: ingress`) for matching Ingresses (`name`, `ingresses`, `groupBy`, optional `nginxProxy`, optional `keepGateways`, optional `gatewayAnnotations` and `infrastructureAnnotations` with `${value}`/`${gateway}` placeholders) | `[]` |
| `operator.nginxProxyByClass` | NginxProxy per ingress class for the shared Gateways and their shards (`pattern:nginxProxy;...`) | `""` |
| `operator.keepSharedGateways` | Keep the shared Gateways (per ingress class, and their shards) once no HTTPRoute uses them (keeps the load balancer address) | `false` |
| `operator.httpRedirectTrustForwardedProto` | With `httpRedirect`: serve plain HTTP requests carrying `X-Forwarded-Proto: https` instead of redirecting them (proxy in front only) | `false` |
| `operator.gatewaySharding` | Spill shared Gateways over to `<name>-2`, `<name>-3`, ... at the 64-listener limit | `false` |
| `operator.externalNameServices` | `allow` once NGINX Gateway Fabric's `NginxProxy` has a DNS resolver: translates `ExternalName` backends and `mirror-target`; `skip` leaves both out with warnings | `"skip"` |
| `operator.enableDeletion` | Delete resources when Ingress is deleted | `false` |
| `operator.hostnameRewriteFrom` | Comma-separated domain suffixes to match | `""` |
| `operator.hostnameRewriteTo` | Comma-separated replacement domain suffixes | `""` |
| `operator.ingressPostProcessing` | How to postprocess Ingress: `none`, `disable`, `remove`, `disable-external-dns`, or `shadow-external-dns` | `"none"` |
| `operator.externalDNSAnnotationPrefix` | Annotation prefix understood by external-dns (`external-dns.alpha.kubernetes.io` for older versions) | `"external-dns.kubernetes.io"` |
| `operator.ingressClassSnippetsFilter` | SnippetsFilter mappings for ingress class patterns (`pattern:filter,...`; `!glob` matches the classes `glob` does not, e.g. `*public*:a,!*public*:b` gives every class exactly one) | `""` |
| `operator.ingressNameSnippetsFilter` | SnippetsFilter mappings for ingress name patterns | `""` |
| `operator.ingressAnnotationSnippetsAdd` | SnippetsFilter add rules based on ingress annotations | `""` |
| `operator.ingressAnnotationSnippetsRemove` | SnippetsFilter remove rules based on ingress annotations | `""` |
| `operator.annotationsByClass` | Class-based Gateway infrastructure annotations (`pattern:key=value,key=value;pattern2:key=value`; `\,`, `\;` and `\\` for a literal comma, semicolon and backslash in a value) | `""` |
| `operator.gatewayListenerTLSOptions` | `tls.options` on every managed HTTPS listener (`key=value,key=value`) | `""` |
| `operator.gatewayListenerTLSOptionsByClass` | Class-based listener `tls.options` added on top (`pattern:key=value,key=value;pattern2:key=value`) | `""` |
| `operator.gatewaySnippetsPolicy` | SnippetsPolicy templates copied per managed Gateway (`gatewayNamePattern:policyName,...`) | `""` |
| `operator.reconcileCachePersist` | Persist reconcile cache to ConfigMaps | `true` |
| `operator.reconcileCacheMaxEntries` | Max entries in reconcile cache (0 = unlimited) | `0` |
| `operator.clearIngressStatusOnDisable` | Clear status.loadBalancer when disabling an Ingress | `true` |
| `operator.leaderElect` | Enable leader election | `false` |
| `operator.metricsBindAddress` | Metrics server bind address | `"0"` (disabled) |
| `operator.metricsSecure` | Serve metrics over HTTPS | `true` |
| `operator.healthProbeBindAddress` | Health probe bind address | `":8081"` |
| `operator.enableHTTP2` | Enable HTTP/2 | `false` |
| `operator.useIngress2Gateway` | Use ingress2gateway library | `false` |
| `operator.logVerbosity` | Log verbosity (0 = info, higher = more verbose) | `0` |

### Service Configuration

| Parameter | Description | Default |
|-----------|-------------|---------|
| `service.type` | Service type | `ClusterIP` |
| `service.metricsPort` | Metrics service port | `8443` |
| `service.healthPort` | Health service port | `8081` |

## Examples

### Watch Specific Namespaces

```bash
helm install ingress-doperator ./helm/ingress-doperator \
  --set "operator.watchNamespaces={infra,team-*}"
```

### Enable Resource Deletion

```bash
helm install ingress-doperator ./helm/ingress-doperator \
  --set operator.enableDeletion=true
```

### Filter by Ingress Class

```bash
helm install ingress-doperator ./helm/ingress-doperator \
  --set operator.ingressClassFilter="nginx*"
```

### Enable Metrics

```bash
helm install ingress-doperator ./helm/ingress-doperator \
  --set operator.metricsBindAddress=":8080" \
  --set operator.metricsSecure=false
```

### Gateway Groups

Give matching Ingresses their own Gateways instead of the shared Gateway of their ingress class:
one per value of a label (e.g. one per Helm release), or one per Ingress:

```yaml
operator:
  gatewayGroups:
    - name: review
      ingresses: ["review-apps/*"]
      groupBy: label:app.kubernetes.io/instance
      nginxProxy: review-nginx-proxy     # optional, must exist in the Gateway namespace
      gatewayAnnotations:                # optional; ${value} = group value as DNS label
        external-dns.kubernetes.io/target: ${value}.review.example.com
      infrastructureAnnotations:         # optional; NGF copies them to the NGINX Service
        external-dns.kubernetes.io/hostname: ${value}.review.example.com
        external-dns.kubernetes.io/ttl: "60"
    - name: dedicated
      ingresses: ["prod/api-*"]
      groupBy: ingress
      keepGateways: true                 # keep these Gateways when no HTTPRoute uses them
```

## RBAC

The chart creates the following RBAC resources:
- ServiceAccount
- ClusterRole with permissions for:
  - Ingress resources (get, list, watch, update, patch)
  - Gateway API resources (full CRUD)
  - Services (get, list, watch - for port resolution)
  - Namespaces (get, list, watch - for validation)
  - ConfigMaps and Leases (for leader election)
- ClusterRoleBinding

## Troubleshooting

### Check operator logs

```bash
kubectl logs -l app.kubernetes.io/name=ingress-doperator -n <namespace>
```

### Verify Gateway namespace exists

```bash
kubectl get namespace nginx-fabric
```

### Check RBAC permissions

```bash
kubectl auth can-i get ingresses --as=system:serviceaccount:<namespace>:<serviceaccount-name>
```

## License

Apache License 2.0
