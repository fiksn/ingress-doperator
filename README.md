# ingress-doperator
Ingress deprecation operator is a way to transition from
[ingress-nginx](https://github.com/kubernetes/ingress-nginx) to
[nginx-gateway-fabric](https://github.com/nginx/nginx-gateway-fabric) and get
started with the
[Gateway API](https://gateway-api.sigs.k8s.io/guides/getting-started/)

It can transparently create `Gateway`, `Httproute` (and possibly
`ReferenceGrant` to allow access to TLS secrets in other namespaces or
`SnippetsFilter` to translate known `nginx.ingress.kubernetes.io`
annotations) from `Ingress` resources.
Depending on `--ingress-postprocessing` it can either ("disable") disable the
original ingress, disable DNS records using external-dns ("disable-external-dns"),
remove it completely ("remove"), keep DNS on the ingress while hiding the new `Httproute` from
external-dns ("shadow-external-dns") or just leave it (for future reference).

If you use [external-dns](https://github.com/kubernetes-sigs/external-dns) on your cluster the simplest
option is `--ingress-postprocessing disable-external-dns` to just "move" DNS records from `Ingress` to `Httproute`.
In case anything goes wrong you can stop the operator and use [reenabler](#re-enabling-disabled-ingresses)
CLI tool to get old state back with `--restore-external-dns` flag.
Note that this last option depends on fairly recent version of `external-dns` that understands
`external-dns.kubernetes.io/gateway-hostname-source` annotation. Else you will still have to remove `Httproute`
for proper DNS changes.

Very important:
`kubectl delete --cascade=orphan` should be used when removing ingresses as there is an `ownerReference` on
automatically generated objects. Thus if you just remove `Ingres` it will also delete `HttpRoute`

!!! Nginx ingress controller is [deprecated](https://kubernetes.io/blog/2025/11/11/ingress-nginx-retirement/) and
will not get security updates after March 2026 !!!

If you want to prevent an Ingress to be converted use
```
ingress-doperator.fiction.si/ignore-ingress: "true"
```
annotation on it.

## Related tools

* [Ingress2Gateway](https://github.com/kubernetes-sigs/ingress2gateway) is a
  similar tool if you have control over your YAML files and want to update them.
  Unfortunately that is not always the case and an `Ingress` might be
  provisioned without your control. Ingress-doperator includes the mentioned
  tool as a library so you can benefit from all translation quirks implemented
  there.

However this tool is primarily meant for `ingress-nginx` audience and comes with a few opinionated (but sane) defaults.

For instance operator enables a "shared mode" (except for Ingresses you put into a
`--gateway-group`) which means you do not need a new `Gateway` for
each `Ingress` but can aggregate multiple vhosts in one thereby save cluster
resources. This way you just get one (or if you change the `NginxProxy` resource
as described in [Multiple replicas](#multiple-replicas), also more) Nginx
instance(s) which is consistent with previous behaviour. Of course you get less
isolation which depending on your case might also be bad for security.

## Build

```bash
nix-shell -p operator-sdk kubebuilder

# Build operator
CGO_ENABLED=0 go build -o bin/operator ./cmd/operator/main.go

# Build webhook
CGO_ENABLED=0 go build -o bin/webhook ./cmd/webhook/main.go
```

Or use the Makefile:
```bash
make build          # Build bin/operator
make build-webhook  # Build bin/webhook
```

## Features

### Cluster-Wide Ingress Watching
The operator monitors all Ingress resources across all namespaces and
aggregates them into a unified Gateway configuration.

### Resource Management with Annotations
All synthesized resources are annotated with:
```yaml
annotations:
  ingress-doperator.fiction.si/managed-by: ingress-doperator
```

**Important:** The operator will NOT overwrite existing Gateway or HTTPRoute
resources unless they have this annotation. This prevents conflicts with
manually created resources.

### Resource Placement
- **Gateway**: Created in the configured namespace (default: `nginx-fabric`)
- **HTTPRoutes**: Created in the same namespace as their source Ingress

### TLS Configuration
The operator reuses TLS configurations from Ingress resources:
- Hostnames from Ingress rules
- Certificate references from Ingress TLS specs

## Webhook Mode

### Overview

The ingress-doperator includes an **admission webhook** that intercepts Ingress creation requests and:
1. Translates the Ingress to Gateway + HTTPRoute resources
2. Creates the Gateway and HTTPRoute in the cluster
3. **Rejects the Ingress** by default (prevents it from being stored)

This mode is useful when you want to completely block Ingress resources from
being created while automatically creating the equivalent Gateway API resources.
However it is not best practice since creating other resources is a side-effect
- if possible stay with operator approach.

### Why Use Webhook Mode?

- **Prevent Ingress creation entirely**: No Ingress resources in your cluster
- **Automatic translation**: Happens synchronously during admission
- **No operator watching**: Webhook is stateless, no reconciliation loop needed
- **Migration enforcement**: Forces users to use Gateway API by blocking Ingress

### Deploying the Webhook

#### Step 1: Build the Webhook Binary

```bash
CGO_ENABLED=0 go build -o bin/webhook ./cmd/webhook/main.go
```

#### Step 2: Create TLS Certificates

The webhook requires TLS certificates. You can use cert-manager:

```yaml
apiVersion: cert-manager.io/v1
kind: Certificate
metadata:
  name: ingress-webhook-cert
  namespace: ingress-doperator-system
spec:
  secretName: ingress-webhook-tls
  dnsNames:
    - ingress-webhook.ingress-doperator-system.svc
    - ingress-webhook.ingress-doperator-system.svc.cluster.local
  issuerRef:
    name: selfsigned-issuer
    kind: ClusterIssuer
---
apiVersion: cert-manager.io/v1
kind: ClusterIssuer
metadata:
  name: selfsigned-issuer
spec:
  selfSigned: {}
```

#### Step 3: Deploy the Webhook Server

```yaml
apiVersion: apps/v1
kind: Deployment
metadata:
  name: ingress-webhook
  namespace: ingress-doperator-system
spec:
  replicas: 2
  selector:
    matchLabels:
      app: ingress-webhook
  template:
    metadata:
      labels:
        app: ingress-webhook
    spec:
      containers:
      - name: webhook
        image: fiksn/ingress-doperator-webhook:v0.1.14
        imagePullPolicy: Always
        command:
          - /webhook
        args:
          - --gateway-namespace=nginx-fabric
          - --gateway-name=ingress-gateway
          - --webhook-port=9443
          - --cert-dir=/tmp/k8s-webhook-server/serving-certs
          - --use-ingress2gateway=false
          - --hostname-rewrite-from=
          - --hostname-rewrite-to=
        ports:
        - containerPort: 9443
          name: webhook
          protocol: TCP
        - containerPort: 8080
          name: metrics
          protocol: TCP
        volumeMounts:
        - name: cert
          mountPath: /tmp/k8s-webhook-server/serving-certs
          readOnly: true
        resources:
          limits:
            cpu: 500m
            memory: 256Mi
          requests:
            cpu: 100m
            memory: 128Mi
      volumes:
      - name: cert
        secret:
          secretName: ingress-webhook-tls
---
apiVersion: v1
kind: Service
metadata:
  name: ingress-webhook
  namespace: ingress-doperator-system
spec:
  ports:
  - name: webhook
    port: 443
    targetPort: 9443
  - name: metrics
    port: 8080
    targetPort: 8080
  selector:
    app: ingress-webhook
```

#### Step 4: Create the ValidatingWebhookConfiguration

```yaml
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingWebhookConfiguration
metadata:
  name: ingress-to-gateway-webhook
  annotations:
    cert-manager.io/inject-ca-from: ingress-doperator-system/ingress-webhook-cert
webhooks:
  - name: vingress.fiction.si
    admissionReviewVersions: ["v1"]
    clientConfig:
      service:
        name: ingress-webhook
        namespace: ingress-doperator-system
        path: /mutate-v1-ingress
      # CA bundle will be injected by cert-manager
    rules:
      - operations: ["CREATE", "UPDATE"]
        apiGroups: ["networking.k8s.io"]
        apiVersions: ["v1"]
        resources: ["ingresses"]
        scope: "*"
    failurePolicy: Fail
    sideEffects: None
    timeoutSeconds: 10
    namespaceSelector:
      matchExpressions:
        # Exclude kube-system and ingress-doperator-system namespaces
        - key: kubernetes.io/metadata.name
          operator: NotIn
          values: ["kube-system", "ingress-doperator-system"]
```

### Webhook Configuration Flags

```bash
--gateway-namespace string                  Namespace where Gateway resources will be created (default: "default")
--gateway-name string                       Name of the Gateway resource (default: "ingress-gateway")
--gateway-class-name string                 GatewayClass for created Gateway resources (default: "nginx")
--webhook-port int                          The port the webhook server binds to (default: 9443)
--cert-dir string                           Directory containing TLS certificates
                                             (default: "/tmp/k8s-webhook-server/serving-certs")
--metrics-bind-address string               Metrics endpoint address (default: ":8080")
--health-probe-bind-address string          Health probe endpoint address (default: ":8081")
--hostname-rewrite-from string              Comma-separated list of domain suffixes to match
--hostname-rewrite-to string                Comma-separated list of replacement domain suffixes
--gateway-annotations string                Comma-separated key=value pairs for Gateway annotations
                                            (write a comma, semicolon or backslash in a value as \, \; or \\)
--gateway-annotation-filters string         Comma-separated list of annotation prefixes to exclude from Gateway
--httproute-annotation-filters string       Comma-separated list of annotation prefixes to exclude from HTTPRoute
--ingress-class-filter string               Comma-separated list of glob patterns to filter which ingress classes to process
                                            (default: "*")
--ingress-class-ignore string               Comma-separated list of glob patterns for ingress classes to ignore
                                            (default: "")
--ingress-class-empty string                Value to use when an Ingress has no class set
                                            (default: "none")
--ingress-class-snippets-filter string      Comma-separated list of pattern:snippetsFilterName entries
                                            ("!glob" matches the classes glob does not)
--ingress-name-snippets-filter string       Comma-separated list of pattern:snippetsFilterName entries
--ingress-annotation-snippets-add string    Semicolon-separated list of key=value:filter1,filter2 entries
--ingress-annotation-snippets-remove string Semicolon-separated list of key=value:filter1,filter2 entries
--use-ingress2gateway                       Use ingress2gateway library for translation (default: false)
--ingress2gateway-provider string           Provider for ingress2gateway (default: "ingress-nginx")
--ingress2gateway-ingress-class string      Ingress class for ingress2gateway filtering (default: "nginx")
-v int                                      Log verbosity (0 = info, higher = more verbose)
```

### Translation Modes

The webhook supports two translation modes:

#### Built-in Translation (default)
```bash
--use-ingress2gateway=false
--hostname-rewrite-from=domain.cc
--hostname-rewrite-to=migration.domain.cc
```

- Uses custom translation logic
- Supports hostname rewriting for migration
- Supports certificate mangling for transformed hostnames
- Full control over Gateway/HTTPRoute structure

#### ingress2gateway Library Mode
```bash
--use-ingress2gateway=true
--ingress2gateway-provider=ingress-nginx
--ingress2gateway-ingress-class=nginx
```

- Uses the official [ingress2gateway](https://github.com/kubernetes-sigs/ingress2gateway) library
- Provider-specific translation (ingress-nginx, istio, kong, etc.)
- **NO hostname rewriting** - uses translation as-is
- **NO certificate mangling** - preserves original TLS configuration
- Annotation copying still works (filters and defaults applied)
- Infrastructure annotations still applied

**When to use ingress2gateway mode:**
- You want standardized, provider-specific translation
- You don't need hostname rewriting
- You want to leverage upstream ingress2gateway logic
- You need provider-specific features not handled by the built-in translator (e.g., istio virtualservice)

### External authentication (`auth_request`)

ingress-nginx implements external/forward auth (e.g. oauth2-proxy) with the
NGINX `ngx_http_auth_request_module`. NGINX Gateway Fabric has no native
forward-auth filter, so ingress-doperator emulates the same flow by emitting an
NGINX `auth_request` configuration into the automatically generated
`SnippetsFilter` (the `automatic-<ingress>-annotations` filter referenced by the
HTTPRoute). NGF ships the same NGINX modules, so the translated config behaves
like ingress-nginx.

Supported `nginx.ingress.kubernetes.io/*` annotations:

| Annotation | Effect |
|------------|--------|
| `auth-url` | **Required.** External auth endpoint (`http`/`https`). Forms the internal `auth_request` subrequest location. |
| `auth-signin` | Redirect target on `401`; emitted as `error_page 401` → a `return 302` location. |
| `auth-signin-redirect-param` | Query param appended to `auth-signin` carrying the original URI (default behaviour matches ingress-nginx `rd`). |
| `auth-method` | HTTP method for the auth subrequest (`proxy_method`). |
| `auth-response-headers` | Comma-separated headers copied from the auth response onto the upstream request (`auth_request_set` + `proxy_set_header`). |
| `auth-request-redirect` | Value of `X-Auth-Request-Redirect` (default `$request_uri`). |
| `auth-cache-key` | Enables response caching of the auth subrequest (`proxy_cache_key`). |
| `auth-cache-duration` | `proxy_cache_valid` value (e.g. `200 202 5m`). |
| `auth-keepalive` | Keepalive connection count to the auth service; generates an `upstream` block. |
| `auth-proxy-set-headers` | Name of a ConfigMap (in the Ingress namespace) whose data is forwarded to the auth service as request headers. |

```yaml
apiVersion: networking.k8s.io/v1
kind: Ingress
metadata:
  name: protected-app
  annotations:
    nginx.ingress.kubernetes.io/auth-url: "https://auth.example.com/oauth2/auth"
    nginx.ingress.kubernetes.io/auth-signin: "https://auth.example.com/oauth2/start?rd=$escaped_request_uri"
    nginx.ingress.kubernetes.io/auth-response-headers: "X-Auth-Request-User, X-Auth-Request-Email"
```

Notes and limitations:

- The `/_doperator_auth_*` subrequest and `@doperator_signin_*` locations always use `proxy_buffer_size 64k`,
  `proxy_buffers 4 64k` and `proxy_busy_buffers_size 128k`, so auth responses that
  return access/ID tokens or session cookies as headers fit. `proxy-buffer-size` and
  `proxy-buffers-number` apply only to the app location.
- `$escaped_request_uri` (defined by ingress-nginx, not core NGINX) is rewritten
  to the built-in `$request_uri`. The original query string is not re-escaped;
  this matches the common oauth2-proxy `rd=` case.
- Annotation values are sanitized: URLs must use `http`/`https`, header/method
  names are validated, and values containing `;`, `{`, `}`, or newlines are
  rejected with a logged warning (no partial/invalid NGINX config is emitted).
- Caching writes to a path inside the NGF NGINX container; if that directory is
  not writable NGF will reject the config. Caching is off unless `auth-cache-key`
  is set.
- `auth-proxy-set-headers` is resolved by the operator (the webhook fast-path
  does not read the ConfigMap). Editing the referenced ConfigMap does not by
  itself re-trigger reconciliation — touch the Ingress to apply header changes.

### Header annotations

These ingress-doperator annotations become Gateway API header filters on every rule of the
Ingress's HTTPRoutes:

| Annotation | Filter |
|------------|--------|
| `ingress-doperator.fiction.si/request-header-add` / `request-header-set` / `request-header-remove` | `RequestHeaderModifier` `add` / `set` / `remove` |
| `ingress-doperator.fiction.si/response-header-add` / `response-header-set` / `response-header-remove` | `ResponseHeaderModifier` `add` / `set` / `remove` |

`add` and `set` take comma-separated `Name=Value` entries (only the first `=` separates name and
value, so base64 padding is kept); `remove` takes comma-separated names. A value containing commas
goes in double quotes, with `\"` and `\\` escaping a quote and a backslash:

```yaml
ingress-doperator.fiction.si/response-header-set: 'X-Robots-Tag="noindex, nofollow",X-Env=prod'
```

NGINX Gateway Fabric rejects header values containing a double quote, and the request header names
`Host`, `Connection` and `Upgrade`.

### Upstream Host header (`upstream-vhost`)

`nginx.ingress.kubernetes.io/upstream-vhost` becomes a `URLRewrite` filter with `hostname` on
every rule of the Ingress's HTTPRoutes, so the backends receive that `Host` header:

```yaml
filters:
- type: URLRewrite
  urlRewrite:
    hostname: backend.internal.example
```

Only a plain hostname can be translated. Values with NGINX variables (e.g. `$host`), a port or a
wildcard are skipped with an `UnsupportedAnnotation` warning event on the Ingress, and the
backends receive the original `Host` header.

This sets only the `Host` header. TLS to the backend is configured separately, see
[Backend TLS](#backend-tls-backend-protocol-https).

### Backend TLS (`backend-protocol: HTTPS`)

For an Ingress with `nginx.ingress.kubernetes.io/backend-protocol: HTTPS` the operator generates a
`BackendTLSPolicy` for each backend Service, named `ingress-doperator-<service>` in the Service's
namespace. It attaches to the Service, so it applies whichever Gateway (shared, shard or group)
routes to it:

```yaml
apiVersion: gateway.networking.k8s.io/v1
kind: BackendTLSPolicy
metadata:
  name: ingress-doperator-kibana-kb-http
  annotations:
    ingress-doperator.fiction.si/managed-by: ingress-doperator
    ingress-doperator.fiction.si/source: monitoring/kibana     # every Ingress using it
    # from ingress-doperator.fiction.si/backend-tls-ca: "ConfigMap/kibana-kb-http-ca"
spec:
  targetRefs:
  - group: ""
    kind: Service
    name: kibana-kb-http
    sectionName: https                                      # the Service port name, if it has one
  validation:
    hostname: kibana-kb-http.monitoring.svc
    caCertificateRefs:
    - group: ""
      kind: ConfigMap
      name: kibana-kb-http-ca
```

Gateway API always verifies the backend certificate, so the policy needs a hostname and a CA:

| Field | Taken from, in order |
|-------|----------------------|
| `validation.hostname` (SNI and certificate name) | `nginx.ingress.kubernetes.io/proxy-ssl-name`, `upstream-vhost`, `<service>.<namespace>.svc` |
| CA (key `ca.crt`, same namespace) | `ingress-doperator.fiction.si/backend-tls-ca: "Secret/<name>"` or `"ConfigMap/<name>"`, `nginx.ingress.kubernetes.io/proxy-ssl-secret`, the system CAs (`wellKnownCACertificates: System`) |

With the system CAs, backends with self-signed certificates fail with a 5xx; set
`backend-tls-ca` for them.

Prefer a ConfigMap. NGINX Gateway Fabric (v2.0+; 1.x supports ConfigMaps only) accepts a `Secret`
CA only of type `kubernetes.io/tls`, i.e. with a valid `tls.crt`/`tls.key` pair. An `Opaque` Secret
holding just `ca.crt`, such as ECK's `<name>-kb-http-certs-public`, is rejected with
`unsupported secret type "Opaque"`. Reference a ConfigMap with the CA instead, or a
`kubernetes.io/tls` Secret that also holds the CA in `ca.crt`.

`BackendTLSSetting` warning events on the Ingress report what the policy cannot express:
`proxy-ssl-verify: "off"` (the policy always verifies), a client certificate in `proxy-ssl-secret`
(not sent), a `proxy-ssl-secret` in another namespace, and falling back to the system CAs.

The policy is shared by all Ingresses using the Service. When their settings differ, it keeps the
settings it already has (or those of the first Ingress by name) and the others get a
`BackendTLSPolicyConflict` warning. It is updated as Ingresses stop using the Service and deleted
when none does. A `BackendTLSPolicy` for the Service that ingress-doperator does not manage is left
in charge (`BackendTLSPolicyNotManaged` warning). Without the BackendTLSPolicy CRD the operator
records `BackendTLSPolicyUnavailable` and generates nothing.

### ExternalName backends

NGINX Gateway Fabric only proxies to Services of type `ExternalName` when its `NginxProxy` has a DNS
resolver (`spec.dnsResolver`). Without one, the route's backend is invalid and NGINX rejects the
configuration of the whole Gateway (`host not found in upstream "invalid-backend-ref"`), so no
route on that Gateway gets updated.

By default (`--external-name-services=skip`) the operator therefore does not translate an Ingress
whose backends (including those of its canary Ingresses) include an `ExternalName` Service. It
records an `ExternalNameBackendUnsupported` warning event, deletes the HTTPRoutes it generated for
the Ingress earlier and checks again every five minutes. In shadow mode ingress-nginx keeps serving
the Ingress.

Once NGINX Gateway Fabric has a resolver, e.g. the cluster DNS in its Helm values:

```yaml
nginx:
  config:
    dnsResolver:
      addresses:
      - type: IPAddress
        value: 10.100.0.10   # kubectl get svc -n kube-system kube-dns -o jsonpath='{.spec.clusterIP}'
```

run the operator with `--external-name-services=allow` (Helm: `operator.externalNameServices: allow`).
The setting then means "NGINX Gateway Fabric has a DNS resolver" and also enables request mirroring
(see below).

### Request mirroring (`mirror-target`)

With `--external-name-services=allow`, `nginx.ingress.kubernetes.io/mirror-target` (an `http(s)` URL
with a plain host, e.g. `https://mirror.example.com$request_uri`) and `mirror-request-body: "off"`
are translated into the Ingress's SnippetsFilter, like ingress-nginx does it:

```nginx
# location
mirror /_doperator_mirror_<id>;
# server
location = /_doperator_mirror_<id> {
    internal;
    set $doperator_mirror_<id> https://mirror.example.com$request_uri;
    proxy_set_header Host mirror.example.com;
    proxy_ssl_server_name on;
    proxy_ssl_name mirror.example.com;
    proxy_pass $doperator_mirror_<id>;
}
```

The target is proxied through a variable, so NGINX resolves its host per request with NGINX Gateway
Fabric's resolver instead of when loading the configuration, where an unresolvable host would
reject the whole Gateway's configuration. Without the resolver (the default `skip`), and for targets
with a variable host, quotes or `;`, the annotations are ignored with a `SnippetAnnotationWarning`
event.

### Regular expression paths (`use-regex`)

When ingress-nginx serves an Ingress's paths as regular expressions (with `use-regex: "true"`,
or with a `rewrite-target` that differs from one of its paths), its paths become Gateway API
`RegularExpression` matches. NGINX Gateway Fabric renders them as `location ~ ^<path>`, anchored
at the start like ingress-nginx's `location ~* "^<path>"`, and orders them longest first, so
`/api/v3/companies/(.*)/view-file/` is chosen over `/api/` as with ingress-nginx. Differences:

- matching is case-sensitive (ingress-nginx uses `~*`): NGINX Gateway Fabric only accepts
  regular expressions starting with `/`, so `(?i)` cannot be prepended;
- paths NGINX Gateway Fabric does not accept as regular expressions (not starting with `/`,
  containing whitespace, `{`, `}` or `;`, e.g. `/v[0-9]{2}/`, or not valid RE2) stay prefixes,
  with an `UnsupportedAnnotation` warning event;
- ingress-nginx also treats the paths of every other Ingress for the same host as regular
  expressions; here only the Ingress's own paths are;
- `rewrite-target` capture references (`$1`, `$2`) are not taken from the path's regular
  expression.

### Basic authentication (`auth-type: basic`)

`nginx.ingress.kubernetes.io/auth-type: basic` with `auth-secret` and the optional `auth-realm`
becomes an NGINX Gateway Fabric `AuthenticationFilter` (NGINX Gateway Fabric 2.4+), generated by the
operator as `automatic-<ingress>-basic-auth` in the Ingress's namespace and referenced by every rule
of its HTTPRoutes:

```yaml
apiVersion: gateway.nginx.org/v1alpha1
kind: AuthenticationFilter
metadata:
  name: automatic-app-basic-auth
spec:
  type: Basic
  basic:
    secretRef:
      name: basic-auth          # from auth-secret
    realm: Authentication Required
```

The Secret is used as it is: NGINX Gateway Fabric accepts an `Opaque` Secret whose `auth` key holds
an htpasswd file, which is the ingress-nginx `auth-file` format (`htpasswd -c auth user` and
`kubectl create secret generic basic-auth --from-file=auth`).

An Ingress whose authentication cannot be translated gets **no HTTPRoutes** (existing ones are
deleted) and a `BasicAuthUnsupported` warning event, so its hosts are never served without
authentication. Those cases are:

- `auth-type: digest`;
- `auth-secret` naming a Secret in another namespace, which the filter cannot reference;
- `auth-secret-type: auth-map`;
- an `auth-realm` with quotes, backslashes or `$`;
- a missing `AuthenticationFilter` CRD, or an `AuthenticationFilter` of that name not managed by
  ingress-doperator.

The operator checks again every 5 minutes, and right away when the Ingress changes. An
`ingress-doperator.fiction.si/httproute-authentication-filter` annotation takes precedence over the
basic auth annotations. The webhook lets Ingresses with `auth-type` through untranslated, for the
operator to translate.

### CORS (`enable-cors`)

`nginx.ingress.kubernetes.io/enable-cors: "true"` and `cors-allow-origin`, `cors-allow-methods`,
`cors-allow-headers`, `cors-allow-credentials`, `cors-expose-headers` and `cors-max-age` are
translated into the Ingress's SnippetsFilter with the ingress-nginx defaults and value checks:

- An allowed `Origin` gets the CORS response headers, and its preflight (`OPTIONS`) request is
  answered with `204` without reaching the backend.
- `cors-allow-origin` takes a comma-separated list where `https://*.example.com` stands for one
  subdomain label; `*` (the default) allows any origin.
- The CORS headers replace those the backend sends. Requests from other origins get none.

ingress-nginx sets the headers with `more_set_headers`, which NGINX Gateway Fabric lacks. The
emulation uses `add_header` with per-Ingress variables that stay empty unless the origin is
allowed, and NGINX omits headers with empty values. The variables are http-context `map`s keyed
by the `Origin` header, so they have a value even when a request ends before the location's
rewrite phase, for example with a `return` in an earlier snippet.

### Rate limiting (`limit-*`)

`limit-rps`, `limit-rpm`, `limit-connections`, `limit-burst-multiplier`, `limit-whitelist`
(alias `limit-allowlist`), `limit-rate` and `limit-rate-after` are translated like ingress-nginx
does it, into the Ingress's SnippetsFilter:

- `limit_req_zone` and `limit_conn_zone` (5 MB) per Ingress, keyed by `$binary_remote_addr`;
- `limit_req ... burst=<limit × multiplier> nodelay` (multiplier 5 by default);
- `limit_conn`;
- `limit_rate` and `limit_rate_after` in kilobytes.

Clients in `limit-whitelist` ranges are not limited. Rejected requests get NGINX's default `503`,
or the status in `limit-status-code` (400–599), which sets `limit_req_status` and
`limit_conn_status`. That annotation is an ingress-doperator extension: ingress-nginx ignores it
and only sets the status globally (ConfigMap `limit-req-status-code` and `limit-conn-status-code`).
The client address is the one NGINX sees, so behind a load balancer configure the NginxProxy
`rewriteClientIP`.

### Redirects (`permanent-redirect`, `temporal-redirect`, `app-root`)

- `permanent-redirect` (status from `permanent-redirect-code`, 300–308, default `301`) and
  `temporal-redirect` (status from `temporal-redirect-code`, 300–307, default `302`) answer every
  request of the Ingress with `return <code> "<url>"`. `temporal-redirect` wins when both are set.
- As in ingress-nginx, the request path is only kept when the URL contains it as a variable, e.g.
  `https://www.example.com$request_uri`.
- `app-root: /app1` redirects requests for `/` on the Ingress's hosts to `/app1` with `302`.
- Invalid URLs (not `http(s)`, or containing quotes, spaces or `;`) and paths are ignored with a
  `SnippetAnnotationWarning` event.

CORS, rate limiting and redirects are translated by the operator; like the other annotations
emulated with snippets, the webhook does not translate them. Snippets require NGINX Gateway Fabric
to run with snippets enabled.

### Canary traffic splitting

ingress-nginx implements canary deployments as a **second Ingress** that shares a
host+path with a primary Ingress and carries
`nginx.ingress.kubernetes.io/canary: "true"`. ingress-doperator's built-in
translator folds that canary backend into the primary Ingress's HTTPRoute, using
native Gateway API features (NGINX Gateway Fabric implements all of them).

Supported `nginx.ingress.kubernetes.io/*` annotations on the canary Ingress:

| Annotation | Effect in the generated HTTPRoute |
|------------|-----------------------------------|
| `canary` | **Required** (`"true"`). Marks the Ingress as a canary; it produces no HTTPRoute of its own. |
| `canary-weight` | Weight-based split: the primary path becomes a rule with two `backendRefs` weighted `total-weight` / `weight`. |
| `canary-weight-total` | Denominator for the weight (default `100`). |
| `canary-by-header` | Adds a higher-priority rule matching that header `Exact "always"` → canary; `"never"` → primary. |
| `canary-by-header-value` | Overrides the matched value (`Exact <value>` instead of `always`/`never`). |
| `canary-by-header-pattern` | Matches the header as a `RegularExpression`. |
| `canary-by-cookie` | Adds a rule matching the `Cookie` header `RegularExpression` for `<name>=always` → canary. |

Precedence follows ingress-nginx (header > cookie > weight): header/cookie rules
carry an extra header match, so they are more specific than the weight-split rule
and win. The weight split is always emitted (default `0/100`, i.e. the canary
receives no traffic until a weight or header/cookie rule matches).

```yaml
# Primary
apiVersion: networking.k8s.io/v1
kind: Ingress
metadata:
  name: prod
spec:
  rules:
    - host: app.example.com
      http:
        paths:
          - path: /
            pathType: Prefix
            backend: { service: { name: prod, port: { number: 80 } } }
---
# Canary: 20% of traffic, or all traffic with header X-Canary: always
apiVersion: networking.k8s.io/v1
kind: Ingress
metadata:
  name: prod-canary
  annotations:
    nginx.ingress.kubernetes.io/canary: "true"
    nginx.ingress.kubernetes.io/canary-weight: "20"
    nginx.ingress.kubernetes.io/canary-by-header: "X-Canary"
spec:
  rules:
    - host: app.example.com
      http:
        paths:
          - path: /
            pathType: Prefix
            backend: { service: { name: canary, port: { number: 80 } } }
```

Notes and limitations:

- The canary is associated with its primary by shared **host+path** within the
  same namespace, matching ingress-nginx.
- Deleting the canary Ingress rebuilds the primary's HTTPRoute without the canary
  backend. This requires `--enable-deletion` (so the finalizer observes the
  delete); otherwise the split lingers until the primary is reconciled again.
- Named ports on the canary Service are resolved from the canary Ingress as well
  as the primary.
- This runs in the built-in translation mode of the **operator**. The webhook
  fast-path cannot merge across Ingresses (it only sees the object being
  admitted), so it lets canary Ingresses through untouched for the operator to
  fold in. The ingress2gateway library mode only handles weight-based canary and
  is not wired for it here.

### Special Annotations

The webhook recognizes these annotations on Ingress resources:

#### `ingress-doperator.fiction.si/ignore-ingress: "true"`
Skip all webhook processing - the Ingress is allowed through unchanged.

```yaml
apiVersion: networking.k8s.io/v1
kind: Ingress
metadata:
  name: legacy-app
  annotations:
    ingress-doperator.fiction.si/ignore-ingress: "true"
spec:
  # This Ingress will be created as-is, no Gateway/HTTPRoute created
```

#### `ingress-doperator.fiction.si/allow-ingress: "true"`
Create Gateway/HTTPRoute AND allow the Ingress to be created (for compatibility mode).

```yaml
apiVersion: networking.k8s.io/v1
kind: Ingress
metadata:
  name: hybrid-app
  annotations:
    ingress-doperator.fiction.si/allow-ingress: "true"
spec:
  # Both Ingress and Gateway+HTTPRoute will be created
```

### Behaviour

**Default behaviour (no annotations):**
1. Webhook receives Ingress creation request
2. Translates Ingress → Gateway + HTTPRoute
3. Creates Gateway and HTTPRoute resources
4. **Rejects the Ingress** with message:
   ```
   Error from server: admission webhook "vingress.fiction.si" denied the request:
   Ingress resources are not allowed - Gateway and HTTPRoute have been created instead.
   Use annotation 'ingress-doperator.fiction.si/allow-ingress=true' to allow Ingress creation.
   ```

**With `allow-ingress=true`:**
1. Creates Gateway and HTTPRoute
2. Allows the Ingress to be created
3. Both resource types exist in the cluster

**With `ignore-ingress=true`:**
1. No translation occurs
2. Ingress is created as-is
3. No Gateway or HTTPRoute created

### Testing the Webhook

```bash
# This will be rejected (Gateway/HTTPRoute created instead)
kubectl apply -f - <<EOF
apiVersion: networking.k8s.io/v1
kind: Ingress
metadata:
  name: test-ingress
  namespace: default
spec:
  ingressClassName: nginx
  rules:
  - host: test.example.com
    http:
      paths:
      - path: /
        pathType: Prefix
        backend:
          service:
            name: test-service
            port:
              number: 80
EOF

# Check that Gateway and HTTPRoute were created
kubectl get gateway -n nginx-fabric
kubectl get httproute -n default

# This will be allowed (compatibility mode)
kubectl apply -f - <<EOF
apiVersion: networking.k8s.io/v1
kind: Ingress
metadata:
  name: test-ingress-allowed
  namespace: default
  annotations:
    ingress-doperator.fiction.si/allow-ingress: "true"
spec:
  ingressClassName: nginx
  rules:
  - host: test.example.com
    http:
      paths:
      - path: /
        pathType: Prefix
        backend:
          service:
            name: test-service
            port:
              number: 80
EOF
```

### Webhook vs Operator Mode

| Feature | Webhook Mode | Operator Mode |
|---------|-------------|---------------|
| Blocks Ingress creation | ✅ Yes (default) | ❌ No |
| Synchronous | ✅ Yes | ❌ No (async reconciliation) |
| Stateless | ✅ Yes | ❌ No (watches resources) |
| Supports deletion | ❌ No | ✅ Yes (with `--enable-deletion`) |
| Shared Gateways | ❌ No | ✅ Yes |
| Requires certificates | ✅ Yes | ❌ No |
| Failure handling | Blocks on failure | Retries on failure |

### Troubleshooting

**Webhook not being called:**
- Check webhook service is running: `kubectl get pods -n ingress-doperator-system`
- Verify service endpoints: `kubectl get endpoints -n ingress-doperator-system`
- Check ValidatingWebhookConfiguration exists: `kubectl get validatingwebhookconfiguration`
- Verify CA bundle injected:
  `kubectl get validatingwebhookconfigurations ingress-to-gateway-webhook -o yaml | grep caBundle`

**Certificate errors:**
- Check cert-manager is installed: `kubectl get pods -n cert-manager`
- Verify certificate is ready: `kubectl get certificate -n ingress-doperator-system`
- Check secret created: `kubectl get secret ingress-webhook-tls -n ingress-doperator-system`

**Webhook rejecting everything:**
- Check logs: `kubectl logs -n ingress-doperator-system -l app=ingress-webhook`
- Verify gateway namespace exists: `kubectl get namespace nginx-fabric`
- Check RBAC permissions for creating Gateway/HTTPRoute

## Operator Configuration

The operator accepts the following command-line flags:

```bash
--gateway-namespace string                    Namespace where the Gateway resource will be created
                                              (default: "nginx-fabric")
--gateway-name string                         Name of the Gateway resource when not using ingressClassName
                                              (default: "ingress-gateway")
--gateway-class-name string                   GatewayClass for created Gateway resources (default: "nginx")
--watch-namespace string                      Comma-separated list of namespace glob patterns to watch for Ingresses
                                              (default: watch all namespaces)
--ignore-namespace string                     Comma-separated list of namespace glob patterns whose Ingresses are
                                              never translated; wins over --watch-namespace (default: none)
--ingress-class-filter string                 Comma-separated list of glob patterns to filter which ingress classes to process
                                              (default: "*")
--ingress-class-ignore string                 Comma-separated list of glob patterns for ingress classes to ignore
                                              (default: "")
--ingress-class-empty string                  Value to use when an Ingress has no class set
                                              (default: "none")
                                              Without a value (or =true) all Ingresses match ('*/*').
                                              (default: "" - all Ingresses use shared Gateways)
--gateway-sharding                            Spill shared Gateways over to <name>-2, <name>-3, ... when they
                                              reach the 64-listener limit (default: false)
--external-name-services string               allow once NGINX Gateway Fabric has a DNS resolver: translates
                                              ExternalName backends and mirror-target; see "ExternalName
                                              backends" (default: "skip")
--http-redirect                               Add a catch-all port 80 listener redirecting HTTP to HTTPS; hosts
                                              served over plain HTTP by ingress-nginx are served on it
                                              (default: false)
--gateway-group value                         Repeatable '<name>;<namespace/name>,...;label:<key>|annotation:<key>|
                                              ingress[;<NginxProxy>[;keep]]': one Gateway per label/annotation
                                              value (or per Ingress) of matching Ingresses
--gateway-group-annotations value             Repeatable '<group>={"key":"value",...}': annotations of that
                                              group's Gateways (placeholders ${value} and ${gateway})
--gateway-group-infrastructure-annotations value
                                              Repeatable '<group>={"key":"value",...}': spec.infrastructure.
                                              annotations of that group's Gateways (same placeholders)
--nginx-proxy-by-class string                 Semicolon-separated ingressClassPattern:nginxProxy entries; the shared
                                              Gateways (and shards) of matching classes use that NginxProxy
--keep-shared-gateways                        Keep the shared Gateways (per ingress class, and their shards) once
                                              no HTTPRoute uses them, so their load balancer and address stay
                                              (default: false; group Gateways follow their group's keep field)
--http-redirect-trust-forwarded-proto         With --http-redirect, serve plain HTTP requests carrying
                                              'X-Forwarded-Proto: https' instead of redirecting them
                                              (default: false)
--wildcard-listeners string                   Comma-separated '*.<domain>=<namespace>/<secret>' entries; hostnames
                                              one label below <domain> share one listener with that certificate
                                              (default: "")
--enable-deletion                             Delete HTTPRoute (and empty managed Gateways) when Ingress is deleted
                                              (default: false)
--hostname-rewrite-from string                Domain suffix to match for rewriting (e.g., 'domain.cc')
--hostname-rewrite-to string                  Replacement domain suffix (e.g., 'foo.domain.cc').
                                              Transforms 'a.b.domain.cc' to 'a.b.foo.domain.cc'
--ingress-postprocessing string               Post processing mode: none, disable, remove, disable-external-dns,
                                              or shadow-external-dns
                                              (default: "none")
--external-dns-annotation-prefix string       Annotation prefix understood by external-dns; use
                                              'external-dns.alpha.kubernetes.io' for older external-dns
                                              (default: "external-dns.kubernetes.io")
--gateway-annotation-filters string           Comma-separated list of annotation prefixes to exclude from Gateway
                                              (default: "ingress.kubernetes.io,nginx.ingress.kubernetes.io,
                                              kubectl.kubernetes.io,kubernetes.io/ingress.class,
                                              traefik.ingress.kubernetes.io,ingress-doperator.fiction.si,
                                              external-dns.kubernetes.io,external-dns.alpha.kubernetes.io";
                                              the Helm chart also excludes cert-manager.io)
--httproute-annotation-filters string         Comma-separated list of annotation prefixes to exclude from HTTPRoute
                                              (default: "ingress.kubernetes.io,nginx.ingress.kubernetes.io,
                                              kubectl.kubernetes.io,kubernetes.io/ingress.class,
                                              traefik.ingress.kubernetes.io,ingress-doperator.fiction.si";
                                              the Helm chart also excludes cert-manager.io)
--ingress-class-snippets-filter string        Comma-separated list of pattern:snippetsFilterName entries
                                              ("!glob" matches the classes glob does not)
--ingress-name-snippets-filter string         Comma-separated list of pattern:snippetsFilterName entries
--ingress-annotation-snippets-add string      Semicolon-separated list of key=value:filter1,filter2 entries
--ingress-annotation-snippets-remove string   Semicolon-separated list of key=value:filter1,filter2 entries
--use-ingress2gateway                         Use ingress2gateway library for translation
                                              (disables hostname/certificate mangling) (default: false)
--ingress2gateway-provider string             Provider to use with ingress2gateway (e.g., ingress-nginx, istio, kong)
                                              (default: "ingress-nginx")
--ingress2gateway-ingress-class string        Ingress class name for provider-specific filtering in ingress2gateway
                                              (default: "nginx")
--gateway-annotations string                  Comma-separated key=value pairs for Gateway metadata annotations
--gateway-infrastructure-annotations string   Comma-separated key=value pairs for Gateway infrastructure annotations
--annotations-by-class string                 Semicolon-separated ingressClassPattern:key=value pairs for Gateway
                                              infrastructure annotations (e.g., '*private*:k=v,k2=v2;*:k3=v3;!:k4=v4')
--gateway-listener-tls-options string         Comma-separated key=value pairs set as tls.options on every managed
                                              HTTPS listener (e.g., 'nginx.org/ssl-ecdh-curve=X25519MLKEM768:X25519')
--gateway-listener-tls-options-by-class string
                                              Semicolon-separated ingressClassPattern:key=value,key=value entries
                                              added to --gateway-listener-tls-options ('!' as fallback)
                                              (in the five flags above, write a comma, semicolon or backslash
                                              inside a value as \, \; or \\)
--gateway-snippets-policy string              Comma-separated gatewayNamePattern:snippetsPolicyName entries; the
                                              SnippetsPolicy is copied as <name>-<gateway> for matching Gateways
--reconcile-cache-persist                     Persist reconcile cache to ConfigMaps (default: true)
--reconcile-cache-max-entries int             Max entries in reconcile cache (0 = unlimited)
--clear-ingress-status-on-disable             Clear status.loadBalancer when disabling an Ingress (default: true)
-v int                                        Log verbosity (0 = info, higher = more verbose)
```

### Translation Modes in Operator

The operator supports the same two translation modes as the webhook:

**Built-in mode (default):** Full control with hostname rewriting and certificate mangling
**ingress2gateway mode:** Uses upstream library, no hostname/cert mangling, annotation copying still works

Example using ingress2gateway mode:
```bash
./bin/operator \
  --use-ingress2gateway=true \
  --ingress2gateway-provider=ingress-nginx \
  --ingress2gateway-ingress-class=nginx \
  --gateway-namespace=nginx-fabric
```

## Operating Modes

### Mode 1: Shared Gateways by IngressClass (Default)

Multiple Ingresses share Gateways based on their `ingressClassName` (or annotation):

```bash
./bin/operator
```

**Behaviour:**
- Ingresses with the same `spec.ingressClassName` (or `kubernetes.io/ingress.class` annotation) share a Gateway
- Gateway name is determined by the IngressClass name
- If no IngressClass is specified, uses the `--gateway-name` value
- Example: All Ingresses with `ingressClassName: nginx` → Gateway named `nginx`

### Mode 2: Gateway Groups

`--gateway-group` (repeatable; Helm `operator.gatewayGroups`) gives the Ingresses matching
`namespace/name` patterns (globs; `*` does not match across the `/`) Gateways of their own instead of
the shared Gateway of their class: one per value of a label or annotation, e.g. one per review
environment identified by its Helm release label, or one per Ingress (`groupBy: ingress`):

```yaml
operator:
  gatewayGroups:
    - name: review
      ingresses: ["review-apps/*", "preview/*"]
      groupBy: label:app.kubernetes.io/instance     # or annotation:<key>
      nginxProxy: review-nginx-proxy               # optional
      gatewayAnnotations:                          # optional
        external-dns.kubernetes.io/target: ${value}.review.example.com
      infrastructureAnnotations:                   # optional
        external-dns.kubernetes.io/hostname: ${value}.review.example.com
        external-dns.kubernetes.io/ttl: "60"
    - name: dedicated
      ingresses: ["prod/api-*"]
      groupBy: ingress                             # one Gateway per Ingress
      keepGateways: true                           # keep them when no HTTPRoute uses them
```

(rendered as `--gateway-group='review;review-apps/*,preview/*;label:app.kubernetes.io/instance;review-nginx-proxy;'`
and `--gateway-group='dedicated;prod/api-*;ingress;;keep'`; the annotations as
`--gateway-group-annotations='review={"external-dns.kubernetes.io/target":"${value}.review.example.com"}'` and
`--gateway-group-infrastructure-annotations='review={...}'`)

- All Ingresses of a group with the same value share the Gateway `<group>-<value>-<hash>` (at most
  63 characters; the value of `groupBy: ingress` is `<namespace>/<name>`), across the group's
  namespaces; the first group whose patterns match an Ingress wins. The HTTPRoute's `parentRefs`
  shows the exact name.
- With `nginxProxy`, the Gateways reference that NginxProxy (in the Gateway namespace) in
  `spec.infrastructure.parametersRef`. NGINX Gateway Fabric merges it over the GatewayClass's
  NginxProxy, so it only needs the differences, e.g. a ClusterIP Service and one replica:

  ```yaml
  apiVersion: gateway.nginx.org/v1alpha2
  kind: NginxProxy
  metadata:
    name: review-nginx-proxy
    namespace: nginx-gateway
  spec:
    kubernetes:
      service:
        type: ClusterIP
      deployment:
        replicas: 1
        autoscaling:
          enable: false
          maxReplicas: 1        # required by the CRD even when disabled
        podDisruptionBudget:
          minAvailable: 0       # a minAvailable of 1 inherited for a single replica blocks node drains
  ```

- The NginxProxy must exist: without it, NGINX Gateway Fabric would provision the Gateway with the
  GatewayClass's parameters (e.g. a load balancer). Until it exists, the group's Ingresses stay on
  their class's Gateway with a `GatewayGroupNginxProxyMissing` warning and are checked again every
  minute. The operator needs `get` on `nginxproxies` (included in the chart and kustomize RBAC).
- An Ingress matching a group without the label or annotation stays on its class's Gateway with a
  `GatewayGroupValueMissing` warning.
- `gatewayAnnotations` are set on the group's Gateways, `infrastructureAnnotations` in their
  `spec.infrastructure.annotations`, which NGINX Gateway Fabric copies to the NGINX Service and
  Deployment (e.g. for external-dns on a ClusterIP Service). Both are optional. Only the configured keys
  are managed and they replace `--gateway-annotations`, `--gateway-infrastructure-annotations` and
  `--annotations-by-class` values for the same keys; other annotations are left alone.
  In values:
  - `${value}` is the group value as a DNS label: lowercased, other characters than letters and
    digits replaced by `-` (release `Feature_X` gives `feature-x.review.example.com`). Shards of a
    group Gateway share it.
  - `${gateway}` is the Gateway's own name, unique per value and per shard.

  Two values can give the same `${value}` (`feature.x` and `feature-x`), so their Gateways would
  claim the same DNS name. When a group uses `${value}`, the Gateway that exists first keeps it: the
  Ingresses of the other value stay on their class's Gateway with a `GatewayGroupValueCollision`
  warning and are checked again every minute. The original value is stored in the
  `ingress-doperator.fiction.si/gateway-group-value` annotation of each group Gateway.
- With `--gateway-sharding`, a full group Gateway spills over to `<group Gateway>-2`, `-3`, … like a
  shared Gateway; the shards carry the group and its NginxProxy too. (Group Gateway names leave room
  for that suffix.) Group Gateways are deleted once no HTTPRoute uses them, unless their
  group has `keepGateways: true`; a Gateway whose group is no longer configured is deleted too.
  The shared Gateways (per class, and their shards) are kept instead with `--keep-shared-gateways`
  (Helm `operator.keepSharedGateways`).
- When an Ingress moves between a shared and a group Gateway (e.g. after changing the groups), its
  HTTPRoute is re-parented and the listeners it used are removed from the previous Gateway. The
  Gateway an HTTPRoute's listeners live on is tracked in the
  `ingress-doperator.fiction.si/listener-gateway` annotation.
- With a ClusterIP Service, the Gateway's address is its cluster IP, which external-dns publishes
  for the hostnames like any other Gateway address.

### Listener Limit and Gateway Sharding

Gateway API allows at most 64 listeners per Gateway, and the operator creates one listener per
hostname. Before updating an Ingress's HTTPRoutes, the operator checks that the Gateway can take
every listener they need. If it cannot, the HTTPRoutes are not created or updated (existing ones
keep working as they are), the Ingress gets a `GatewayListenerLimit` warning event listing the
hostnames without room, and it is retried every 30 seconds.

With `--gateway-sharding`, shared (and group) Gateways spill over instead:

```bash
./bin/operator --gateway-sharding
```

**Behaviour:**
- Shards of the shared Gateway `<name>` are named `<name>-2`, `<name>-3`, ...
- All hostnames of an Ingress go to one shard. A hostname already served by a shard (from
  another Ingress) keeps the Ingress on that shard.
- An HTTPRoute whose shard already has listeners for its hostnames stays on that shard, so
  hostnames keep their Gateway and address. New hostnames that do not fit there get the
  `GatewayListenerLimit` warning instead of moving the route.
- A route without listeners yet goes to the first shard with room, or a new one.
- Each shard is a separate Gateway with its own load balancer and address. An HTTPRoute that
  moves to another shard changes the address its hostnames resolve to.
- Gateways named like a shard but not managed by ingress-doperator are skipped.
- Group Gateways (`--gateway-group`) are sharded the same way, with `<group Gateway>-<N>` shards that
  carry the group and its NginxProxy.

**Moving an Ingress to a shard manually:** annotate it with the Gateway to use, which must be the
Ingress's own shared Gateway or one of its shards (it is created if it does not exist yet). This
works with and without `--gateway-sharding` and bypasses the automatic selection; any other value
is ignored with a `GatewayShardIgnored` warning:

```yaml
metadata:
  annotations:
    ingress-doperator.fiction.si/gateway-shard: public-2
```

The hostnames then move to that Gateway and its load balancer address. The
`ingress-doperator.fiction.si/listener-gateway` annotation on HTTPRoutes is internal bookkeeping;
changing it does not move a route.

### NginxProxy per ingress class

`--nginx-proxy-by-class` (Helm `operator.nginxProxyByClass`) gives the shared Gateways of an
ingress class, and their shards, an NginxProxy of their own, e.g. a smaller one for private
Gateways:

```bash
./bin/operator --nginx-proxy-by-class='*private*:private-nginx-proxy'
```

- Entries are `ingressClassPattern:nginxProxy`, separated by `;`, with the pattern syntax of
  `--annotations-by-class` (globs, `!glob` for the classes the glob does not match, `!` alone as the
  fallback; later rules win).
- The Gateways reference the NginxProxy (in the Gateway namespace) in
  `spec.infrastructure.parametersRef`; NGINX Gateway Fabric merges it over the GatewayClass's
  NginxProxy, so it only needs the differences. A new Gateway gets the reference when it is created.
- The NginxProxy is only referenced once it exists; until then the Gateway uses the GatewayClass's
  parameters (it is applied on the next listener reconcile, e.g. on an HTTPRoute change or at
  operator start). The operator needs `get` on `nginxproxies` (in the chart and kustomize RBAC).
- Changing the Service type of an existing Gateway this way (e.g. to `ClusterIP`, or between load
  balancer types) replaces its Service and load balancer, so its address changes.
- Without the flag, the operator leaves the `parametersRef` of shared Gateways alone. Group Gateways
  use their group's `nginxProxy` instead.

### Listener TLS options

`--gateway-listener-tls-options` sets `tls.options` on every HTTPS listener ingress-doperator
manages. `--gateway-listener-tls-options-by-class` adds or overrides options for the Gateways
whose Ingress class matches a pattern, with the same `pattern:key=value,key=value;...` format
as `--annotations-by-class`: `!` alone is the fallback for classes no other pattern matches, and
`!` before a glob matches the classes the glob does not (e.g. `!*wildcard*`). NGINX Gateway Fabric 2.7+ reads
`nginx.org/ssl-protocols`, `ssl-ciphers`, `ssl-prefer-server-ciphers`, `ssl-session-cache`,
`ssl-session-timeout`, `ssl-ecdh-curve` and `ssl-certificate-cache`, e.g. post-quantum key
exchange for the public Gateways:

```bash
./bin/operator --gateway-listener-tls-options-by-class='*public*:nginx.org/ssl-ecdh-curve=X25519MLKEM768:X25519:prime256v1'
```

```yaml
listeners:
  - name: app-example-com
    protocol: HTTPS
    tls:
      options:
        nginx.org/ssl-ecdh-curve: X25519MLKEM768:X25519:prime256v1
```

Keys and the limit of 16 options are checked at startup, because the API server rejects a
Gateway that breaks them. NGINX Gateway Fabric checks the values. NGINX itself still rejects
the whole Gateway configuration when its OpenSSL does not know a curve (`X25519MLKEM768` needs
OpenSSL 3.5+), so try a new value on one Gateway class first. The options are flags, so changing
them restarts the operator; at start it reconciles every HTTPRoute and brings the `tls.options`
of all its existing listeners in line, removing options that are no longer configured. Options
set by hand on listeners ingress-doperator manages are replaced.

### Per-Gateway SnippetsPolicies

For NGINX configuration that has no listener option, `--gateway-snippets-policy` copies a
SnippetsPolicy template from the Gateway namespace to every managed Gateway whose name matches
a glob pattern, e.g. `--gateway-snippets-policy='*:pq-tls-groups'`:

```yaml
apiVersion: gateway.nginx.org/v1alpha1
kind: SnippetsPolicy
metadata:
  name: pq-tls-groups
  namespace: nginx-gateway
spec:
  targetRefs:                 # required by the CRD; point it at a Gateway that does not exist
    - group: gateway.networking.k8s.io
      kind: Gateway
      name: template
  snippets:
    - context: http
      value: ssl_ecdh_curve X25519MLKEM768:X25519:prime256v1;
```

Each copy is named `<template>-<gateway>`, targets only its Gateway and is owned by it, so it
is deleted with the Gateway. Copies whose template is no longer matched or no longer exists are
deleted, and a template that is itself a copy is ignored. Removing the flag altogether leaves the
copies in place; delete them by the `ingress-doperator.fiction.si/gateway` annotation. Shards (`<base>-N`) and group Gateways
match by name like any other Gateway. The operator watches the templates and the copies: a
created Gateway, an edited or deleted template, and an edited or deleted copy are synced right
away. Snippets need NGINX Gateway Fabric with snippets enabled. As with any
snippet, an invalid one makes NGINX reject the Gateway's whole configuration.

### Wildcard Listeners

By default every hostname gets its own listener. Use `--wildcard-listeners` to serve all
hostnames under a domain from one listener with a wildcard certificate:

```bash
./bin/operator --wildcard-listeners='*.review.example.com=nginx-gateway/review-wildcard-tls'
```

**Behaviour:**
- Hostnames exactly one label below the domain (`foo.review.example.com`) share a listener
  with hostname `*.review.example.com`, named `wildcard-review-example-com` (listener names
  cannot contain `*`). Deeper hostnames (`a.b.review.example.com`) are not covered by a
  wildcard certificate and keep their own listener.
- The listener serves the configured Secret; the `tls` section of the matching Ingresses is
  not used for these hostnames. The operator only references the Secret, so it can be issued
  by cert-manager or managed in any other way.
- A Secret outside `--gateway-namespace` gets the `ingress-doperator-gateway-secrets`
  ReferenceGrant in its namespace, which is removed when no Gateway has the listener anymore.
- The listener allows routes from all namespaces of the matching HTTPRoutes. HTTPRoutes keep
  their exact hostnames and point their `sectionName` at the wildcard listener.
- Existing per-hostname listeners for matching hostnames are replaced by the wildcard listener
  on the next reconcile; the Gateway and its address stay the same.
- Several wildcards can be given, separated by commas.

### HTTP and Redirect to HTTPS

By default the operator only creates HTTPS listeners on port 443. Use `--http-redirect` to also
serve port 80:

```bash
./bin/operator --http-redirect
```

**Behaviour:**
- Every managed Gateway (shards included) gets one listener `http` on port 80 without a hostname,
  and an HTTPRoute `<gateway>-https-redirect` in the Gateway namespace that redirects every
  request on it to HTTPS (301). The route is owned by the Gateway, names no hostnames and is set
  to `gateway-hostname-source: annotation-only`, so external-dns ignores it.
- The `http` listener is one listener per Gateway, whatever the number of hostnames; it is added
  before new hostname listeners, so it is never the one left out at the 64-listener limit.
- Hostnames follow ingress-nginx:

  | Ingress | Served |
  |---|---|
  | host with TLS | HTTPS; HTTP redirects |
  | host with TLS, `nginx.ingress.kubernetes.io/ssl-redirect: "false"` | HTTPS and plain HTTP |
  | host without TLS | plain HTTP only (no HTTPS listener) |
  | host without TLS, `nginx.ingress.kubernetes.io/force-ssl-redirect: "true"` | HTTPS; HTTP redirects |

  A host covered by `--wildcard-listeners` counts as having TLS. Hostnames served over plain HTTP
  go into a second HTTPRoute `<ingress>-http` attached to the `http` listener; a route with a
  hostname takes precedence over the redirect route, which has none. The `http` listener only
  allows the Gateway namespace and the namespaces of those routes.
- A Gateway left with only the `http` listener and no HTTPRoutes is deleted, unless it is kept
  (`--keep-shared-gateways` for the shared Gateways, `keepGateways` for a group's).
- An existing listener named `http` of another shape, or an HTTPRoute `<gateway>-https-redirect`
  the operator did not create, is left alone.
- Turning `--http-redirect` off again leaves the `http` listener and redirect routes in place;
  remove them manually.

#### Behind a proxy that talks plain HTTP to the origin (`--http-redirect-trust-forwarded-proto`)

A proxy such as Cloudflare in its Flexible SSL mode accepts HTTPS from clients but connects to the
origin over plain HTTP, marking the request with `X-Forwarded-Proto: https`. The redirect route
answers that request with a redirect to HTTPS, the client goes back to the proxy over HTTPS, and
the redirect loops. With `--http-redirect-trust-forwarded-proto` (Helm:
`operator.httpRedirectTrustForwardedProto`), every Ingress whose hostnames are redirected also
gets an HTTPRoute `<route>-http-forwarded` on the `http` listener for those hostnames:

- its rules are the HTTPS route's rules (paths, backends, filters, snippets) with the same path-only
  matches, so every path keeps a single NGINX location with all of the Ingress's snippets (e.g.
  `client_max_body_size`); header matches, or two rules for one path, make NGINX Gateway Fabric
  route through a match location without them;
- every rule first references the generated SnippetsFilter `automatic-<ingress>-forwarded-proto`,
  which redirects requests without `X-Forwarded-Proto: https` to HTTPS
  (`if ($http_x_forwarded_proto != "https") { return 301 https://$host$request_uri; }`), and sets
  `X-Forwarded-Proto: https` towards the backend, which NGINX Gateway Fabric would otherwise replace
  with `http`;
- when no rule covers every path (no `/` prefix), a last rule redirects the other paths of the
  hostnames to HTTPS, as the redirect route did before;
- the `force-ssl-redirect` snippet also accepts the header.

When that SnippetsFilter cannot be applied (no SnippetsFilter CRD, or one of that name the
operator does not manage), the route is not created and the Ingress gets a
`ForwardedProtoRouteSkipped` warning; its hostnames keep being redirected.

Any client that reaches port 80 directly can send the header and is then served over plain HTTP
instead of redirected, so only enable it when port 80 is reachable through the proxy only.
Switching the proxy to end-to-end TLS (Cloudflare: Full (strict)) avoids the loop without it.

### Adding Your Own Listeners (TCPRoute, UDPRoute, ...)

The operator only manages the listeners it creates itself: HTTPS listeners on port 443
named after their hostname. Any other listener on a managed Gateway is left untouched, so
you can add, for example, a TCP listener and attach a `TCPRoute` to it:

```bash
kubectl -n nginx-fabric patch gateway <gateway> --type=json -p='[{"op":"add","path":"/spec/listeners/-","value":
  {"name":"postgres","port":5432,"protocol":"TCP",
   "allowedRoutes":{"namespaces":{"from":"All"},"kinds":[{"kind":"TCPRoute"}]}}}]'
```

```yaml
apiVersion: gateway.networking.k8s.io/v1
kind: TCPRoute
metadata:
  name: postgres
  namespace: app
spec:
  parentRefs:
    - name: <gateway>
      namespace: nginx-fabric
      sectionName: postgres
  rules:
    - backendRefs:
        - name: postgres
          port: 5432
```

**Behaviour:**
- Your listeners are never removed or changed by the operator
- A managed Gateway that still has your listeners is kept when its last HTTPRoute goes away
  (also by the reenabler); delete it yourself when you no longer need it
- If your listener uses a hostname's listener name or its HTTPS/443/hostname combination, the
  operator does not add its own listener for that hostname (Gateway API requires both to be
  unique); the HTTPRoute then attaches only if your listener allows it
- Your Gateway controller must support the route kind (check its docs for `TCPRoute`)

### Namespace Filtering

By default, the operator watches Ingresses in **all namespaces**. You can
restrict it to specific namespaces, given as names or glob patterns
(`*`, `?`, `[...]`). Namespaces created later that match a pattern are picked up
automatically:

```bash
# Watch test-namespace and every namespace starting with staging-
./bin/operator --watch-namespace=test-namespace,staging-*
```

This is useful for:
- Testing the operator on a subset of Ingresses
- Gradual rollout in production
- Multi-tenant clusters where different operators manage different namespaces

To exclude namespaces instead, use `--ignore-namespace` with the same pattern syntax. Ingresses in a
matching namespace are never translated, even when `--watch-namespace` also matches:

```bash
# Everything except kube-* and review-* namespaces
./bin/operator --ignore-namespace=kube-*,review-*
```

HTTPRoutes and Gateways the operator generated for such Ingresses before are left in place; delete
them (or use the reenabler) if they are no longer wanted.

## Migration Strategy

### DNS Conflict Avoidance

When migrating from nginx-ingress to nginx-fabric (Gateway API), you'll face a
DNS conflict issue: both the Ingress and Gateway resources will try to claim
the same hostnames, and external-dns will be confused.

**Solution: Hostname Rewriting**

Use `--hostname-rewrite-from` and `--hostname-rewrite-to` to transform hostnames in Gateway and HTTPRoute resources:

```bash
./bin/operator \
  --hostname-rewrite-from=domain.cc \
  --hostname-rewrite-to=migration.domain.cc
```

**Example transformation:**
- Original Ingress hostname: `api.service.domain.cc`
- Gateway listener hostname: `api.service.migration.domain.cc`
- HTTPRoute hostname: `api.service.migration.domain.cc`

**Certificate Handling:**

When hostname rewriting is enabled, the operator automatically handles TLS certificates:

1. **Certificate Match Check**: Verifies if the original certificate covers the transformed hostname
2. **Wildcard Support**: Recognizes wildcard certificates (e.g., `*.domain.cc` matches `foo.domain.cc`)
3. **Auto Secret Rename**: If the certificate doesn't match the transformed hostname:
   - Generates a new secret name: `<transformed-hostname>-tls` (e.g., `api-service-migration-domain-cc-tls`)
   - Adds annotation `ingress-doperator.fiction.si/certificate-mismatch` with details
   - cert-manager will detect the new secret reference and issue a certificate for the transformed hostname

**Example:**
- Original hostname: `api.domain.cc` with certificate in secret `api-tls`
- Transformed to: `api.migration.domain.cc`
- Certificate in `api-tls` doesn't cover `api.migration.domain.cc`
- Gateway references new secret: `api-migration-domain-cc-tls`
- cert-manager issues new certificate for `api.migration.domain.cc`

This allows you to:
1. Run both nginx-ingress and nginx-fabric side-by-side
2. Test the Gateway setup without DNS conflicts
3. Let cert-manager automatically issue certificates for transformed hostnames
4. Point DNS to the new Gateway when ready

### Disabling Source Ingress

Use `--ingress-postprocessing=disable` to automatically disable the original Ingress:

```bash
./bin/operator --ingress-postprocessing=disable
```

This will:
- Save the original `spec.ingressClassName` to annotation `ingress-doperator.fiction.si/original-ingress-classname`
- Remove `spec.ingressClassName` from the Ingress
- Save the original `kubernetes.io/ingress.class` annotation to `ingress-doperator.fiction.si/original-ingress-class`
- Remove `kubernetes.io/ingress.class` annotation
- Add `ingress-doperator.fiction.si/disabled: "true"` annotation

This prevents nginx-ingress from processing the Ingress while keeping it in the cluster for reference.

### Disabling external-dns on Source Ingress

Use `--ingress-postprocessing=disable-external-dns` to disable  external-dns 
for migrated ingresses.

```bash
./bin/operator --ingress-postprocessing=disable-external-dns
```

This will:
- Set `external-dns.kubernetes.io/ingress-hostname-source=annotation-only`
- If `external-dns.kubernetes.io/hostname` exists, save it to
  `ingress-doperator.fiction.si/original-external-dns-hostname` and emit a warning

The annotation prefix defaults to `external-dns.kubernetes.io`. Older external-dns versions only
understand `external-dns.alpha.kubernetes.io`; select it with
`--external-dns-annotation-prefix=external-dns.alpha.kubernetes.io` (pass the same flag to the
reenabler).

### Shadowing HTTPRoutes from external-dns

Use `--ingress-postprocessing=shadow-external-dns` to create the `Gateway` and `HTTPRoute`
resources while DNS keeps pointing at the old ingress controller:

```bash
./bin/operator --ingress-postprocessing=shadow-external-dns
```

The source Ingress is left unchanged (as with `none`). Every generated HTTPRoute:
- Gets `external-dns.kubernetes.io/gateway-hostname-source=annotation-only`
- Has all `external-dns.kubernetes.io/*` and `external-dns.alpha.kubernetes.io/*` annotations
  copied from the Ingress removed

so external-dns (with the `gateway-httproute` source) publishes no records for it.

To cut over, switch to `--ingress-postprocessing=disable-external-dns`: the next reconcile drops
the shadow annotations from the HTTPRoutes and sets the Ingress to `annotation-only`. During one
external-dns sync interval both may be published, so the record can briefly carry both targets.

The Ingress is only set to `annotation-only` once every HTTPRoute generated from it reports
`Accepted=True` from its Gateways for its current generation, because external-dns only publishes
accepted routes. Until then the Ingress keeps publishing and the operator logs why it is waiting,
e.g. `NoMatchingParent` when the route's listener could not be added to a full Gateway (see
[Listener Limit and Gateway Sharding](#listener-limit-and-gateway-sharding)).

To cut over a single Ingress instead, keep the flag and annotate that Ingress:

```bash
kubectl annotate ingress <name> -n <namespace> ingress-doperator.fiction.si/disabled=external-dns
```

Its HTTPRoute is no longer shadowed and, once the route is accepted, the Ingress is set to
`annotation-only`, exactly as with `disable-external-dns`; all other Ingresses stay shadowed.

To cut over all but a few Ingresses, run with `--ingress-postprocessing=disable-external-dns` and
annotate the exceptions **before** switching the flag (otherwise they are cut over on the first
reconcile):

```bash
kubectl annotate ingress <name> -n <namespace> ingress-doperator.fiction.si/shadow-external-dns=true
```

Such an Ingress keeps its DNS and its HTTPRoute is shadowed, but still follows changes to the
Ingress. An existing `ingress-doperator.fiction.si/disabled` marker takes precedence, so an
Ingress that was already cut over is not flipped back; use the reenabler's
[`--dns-target=ingress`](#moving-dns-records-for-selected-ingresses) for that.

The operator never hides an Ingress marked `ingress-doperator.fiction.si/ignore-ingress: "true"`
from external-dns, since its HTTPRoute is no longer updated and may still be shadowed.

Ingresses already marked `ingress-doperator.fiction.si/disabled: external-dns` keep the
`disable-external-dns` behaviour and are not shadowed. To move such an Ingress back, run the
reenabler with [`--dns-target=ingress`](#moving-dns-records-for-selected-ingresses).

## Deletion behaviour

By default (`--enable-deletion=false`), the operator **does NOT delete** Gateway
and HTTPRoute resources when an Ingress is deleted. This is the safe default to
prevent accidental deletion of resources that might be in use.

When `--enable-deletion=true`:
- **HTTPRoute Deletion**: Always deleted when the corresponding Ingress is deleted
- **Gateway Deletion**: when the HTTPRoute is removed, its listeners are removed from
  the Gateway, and a managed Gateway is deleted once no listeners remain, unless it is kept
  (`--keep-shared-gateways` for the shared Gateways, `keepGateways` for a group's). A group
  Gateway therefore goes away with its last Ingress, unless you added your own listeners to it (see
  [Adding Your Own Listeners](#adding-your-own-listeners-tcproute-udproute-)); a shared Gateway
  stays as long as other Ingresses use it.
- **Finalizers**: When deletion is enabled, a finalizer is added to Ingresses to ensure cleanup happens properly

**Example:**
```bash
# Deletion disabled (default) - resources remain after Ingress deletion
./bin/operator

# Deletion enabled - resources are cleaned up when Ingress is deleted
./bin/operator --enable-deletion
```

## Multiple replicas

You need to change `NginxProxy` resource to add multiple replicas and anti-affinity rules.

```yaml
apiVersion: gateway.nginx.org/v1alpha2
kind: NginxProxy
metadata:
  annotations:
    meta.helm.sh/release-name: nginx-gateway
    meta.helm.sh/release-namespace: nginx-gateway
  labels:
    app.kubernetes.io/instance: nginx-gateway
    app.kubernetes.io/managed-by: Helm
    app.kubernetes.io/name: nginx-gateway-fabric
    app.kubernetes.io/version: 2.4.1
    helm.sh/chart: nginx-gateway-fabric-2.4.1
  name: nginx-gateway-proxy-config
  namespace: nginx-gateway
spec:
  ipFamily: dual
  kubernetes:
    deployment:
      container:
        image:
          pullPolicy: IfNotPresent
          repository: ghcr.io/nginx/nginx-gateway-fabric/nginx
          tag: 2.4.1
      patches:
      - type: StrategicMerge
        value:
          spec:
            template:
              spec:
                affinity:
                  podAntiAffinity:
                    requiredDuringSchedulingIgnoredDuringExecution:
                    - labelSelector:
                        matchExpressions:
                        - key: app
                          operator: In
                          values:
                          - nginx-gateway
                      topologyKey: kubernetes.io/hostname
      replicas: 3
    service:
      externalTrafficPolicy: Local
      type: LoadBalancer
```

## Re-enabling disabled Ingresses

The `reenabler` CLI tool can restore Ingresses that were disabled via
operator.

Build and run:

```bash
go build -o bin/reenabler ./cmd/reenabler
./bin/reenabler
```

Limit to a namespace:

```bash
./bin/reenabler --namespace=testing
```

Remove managed HTTPRoutes and automatic SnippetsFilters:

```bash
./bin/reenabler --remove-derived-resources
```

Restore DNS:

```bash
./bin/reenabler --restore-external-dns=true
```

Delete disabled Ingresses managed by ingress-doperator:

```bash
./bin/reenabler --dangerously-delete-ingresses
```

### Moving DNS records for selected Ingresses

`--dns-target` chooses which resource external-dns publishes an Ingress's hostnames from,
whatever the operator's `--ingress-postprocessing` mode. Select Ingresses with `--namespace`
and `--ingress-name`:

```bash
# Publish from the generated HTTPRoute(s)
./bin/reenabler --namespace=app --ingress-name='api,web-*' --dns-target=httproute

# Publish from the Ingress again
./bin/reenabler --namespace=app --ingress-name='api,web-*' --dns-target=ingress
```

- `httproute` sets `ingress-doperator.fiction.si/disabled=external-dns` and removes
  `ingress-doperator.fiction.si/shadow-external-dns`, un-shadows the HTTPRoutes, then sets the
  Ingress to `annotation-only` (saving the original values).
- `ingress` restores the Ingress's external-dns annotations, removes the `disabled` marker and
  sets `ingress-doperator.fiction.si/shadow-external-dns=true` in one update, then shadows the
  HTTPRoutes.

The annotations override the operator's mode, so it keeps the result; the reenabler also applies
it directly, so it works while the operator is stopped. Each step makes the new source publish
before the old one stops, so the record always has a source (both may briefly be published).
Gateways are not changed.

The switch is refused, per Ingress, when the Ingress was disabled with
`--ingress-postprocessing=disable` (re-enable it with `--restore-class` first), and for
`httproute` when the Ingress has `ignore-ingress: "true"`, no HTTPRoute was generated for it yet,
or one of its HTTPRoutes is not accepted by its Gateway (the error gives the Gateway's reason).
These checks run before anything is changed. `--dns-target` cannot be combined with the other
reenabler actions.

## Behaviour

The operator:
1. **Watches** Ingress resources (all namespaces or filtered)
2. **Prints** synthesized Gateway and HTTPRoute resources to stdout
3. **Creates/Updates** the actual Gateway and HTTPRoute resources in the cluster
4. **Respects** existing resources without the `managed-by` annotation
5. **Copies annotations** from Ingress to Gateway and HTTPRoute (excluding filtered prefixes)
6. **Converts PathType** ImplementationSpecific to PathPrefix with a warning
7. **Groups Ingresses** by IngressClass (in shared mode) or creates individual Gateways (in one-per-ingress mode)
8. **Adds finalizers** when deletion is enabled to ensure proper cleanup

## Getting Started

### Prerequisites
- go version v1.24.6+
- docker version 17.03+.
- kubectl version v1.11.3+.
- Access to a Kubernetes v1.11.3+ cluster.

### Releasing

```sh
make release VERSION=vX.Y.Z
```

This:
1. Sets the version everywhere it is pinned (`hack/bump-version.sh`): `IMG` in the Makefile,
   the Helm chart (`version`, `appVersion` and `image.tag`), `config/manager/kustomization.yaml`,
   the e2e test image and the README. If any of them is not at the current version, nothing is changed.
2. Builds and pushes `fiksn/ingress-doperator:vX.Y.Z` and `fiksn/ingress-doperator-webhook:vX.Y.Z`
   for `PLATFORMS` with `docker buildx`, with the version stamped into the binaries.
3. Packages the chart and pushes it to `HELM_REPO` (default `oci://registry-1.docker.io/fiksn`),
   installable with
   `helm install ingress-doperator oci://registry-1.docker.io/fiksn/ingress-doperator-chart --version vX.Y.Z`.

Log in first (`docker login`, `helm registry login registry-1.docker.io`). The version bump is
left uncommitted; commit and tag it yourself.

### To Deploy on the cluster
**Build and push your image to the location specified by `IMG`:**

```sh
make docker-build docker-push IMG=fiksn/ingress-doperator:v0.1.14
```

**NOTE:** This image ought to be published in the personal registry you specified.
And it is required to have access to pull the image from the working environment.
Make sure you have the proper permission to the registry if the above commands don’t work.

**Install the CRDs into the cluster:**

```sh
make install
```

**Deploy the Manager to the cluster with the image specified by `IMG`:**

```sh
make deploy IMG=fiksn/ingress-doperator:tag
```

> **NOTE**: If you encounter RBAC errors, you may need to grant yourself cluster-admin
privileges or be logged in as admin.

**Create instances of your solution**
You can apply the samples (examples) from the config/sample:

```sh
kubectl apply -k config/samples/
```

>**NOTE**: Ensure that the samples has default values to test it out.

### To Uninstall
**Delete the instances (CRs) from the cluster:**

```sh
kubectl delete -k config/samples/
```

**Delete the APIs(CRDs) from the cluster:**

```sh
make uninstall
```

**UnDeploy the controller from the cluster:**

```sh
make undeploy
```

## Project Distribution

Following the options to release and provide this solution to the users.

### By providing a bundle with all YAML files

1. Build the installer for the image built and published in the registry:

```sh
make build-installer IMG=fiksn/ingress-doperator:v0.1.14
```

**NOTE:** The makefile target mentioned above generates an 'install.yaml'
file in the dist directory. This file contains all the resources built
with Kustomize, which are necessary to install this project without its
dependencies.

2. Using the installer

Users can just run 'kubectl apply -f <URL for YAML BUNDLE>' to install
the project, i.e.:

```sh
kubectl apply -f https://raw.githubusercontent.com/fiksn/ingress-doperator/master/dist/install.yaml
```

### By providing a Helm Chart

1. Build the chart using the optional helm plugin

```sh
kubebuilder edit --plugins=helm/v2-alpha
```

2. See that a chart was generated under 'dist/chart', and users
can obtain this solution from there.

**NOTE:** If you change the project, you need to update the Helm Chart
using the same command above to sync the latest changes. Furthermore,
if you create webhooks, you need to use the above command with
the '--force' flag and manually ensure that any custom configuration
previously added to 'dist/chart/values.yaml' or 'dist/chart/manager/manager.yaml'
is manually re-applied afterwards.

## Contributing

Feel free to contribute pull requests.

**NOTE:** Run `make help` for more information on all potential `make` targets

More information can be found via the [Kubebuilder Documentation](https://book.kubebuilder.io/introduction.html)

## License

Copyright Gregor Pogacnik 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
