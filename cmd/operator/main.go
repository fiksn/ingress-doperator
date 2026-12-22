/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"context"
	"crypto/tls"
	"flag"
	"fmt"
	"os"
	"strings"

	// Import all Kubernetes client auth plugins (e.g. Azure, GCP, OIDC, etc.)
	// to ensure that exec-entrypoint and run can make use of them.
	_ "k8s.io/client-go/plugin/pkg/client/auth"

	"go.uber.org/zap/zapcore"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
	gatewayv1beta1 "sigs.k8s.io/gateway-api/apis/v1beta1"

	"github.com/fiksn/ingress-doperator/internal/controller"
	_ "github.com/fiksn/ingress-doperator/internal/metrics" // Import to register metrics
	"github.com/fiksn/ingress-doperator/internal/translator"
	"github.com/fiksn/ingress-doperator/internal/utils"
	// +kubebuilder:scaffold:imports
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

const (
	DefaultGatewayInfraAnnotations = ""
	DefaultGatewayAnnotations      = "cert-manager.io/acme-challenge-type=dns01," +
		"cert-manager.io/acme-dns01-provider=default," +
		"cert-manager.io/cluster-issuer=letsencrypt-cert-manager"
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(apiextensionsv1.AddToScheme(scheme))
	utilruntime.Must(gatewayv1.Install(scheme))
	utilruntime.Must(gatewayv1beta1.Install(scheme))

	// +kubebuilder:scaffold:scheme
}

func main() {
	cfg, opts, err := parseOperatorConfig()
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "Invalid configuration: %v\n", err)
		flag.CommandLine.SetOutput(os.Stderr)
		flag.Usage()
		os.Exit(1)
	}

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))
	setupLog.Info("Starting ingress-doperator operator", "version", buildVersion())

	// if the enable-http2 flag is false (the default), http/2 should be disabled
	// due to its vulnerabilities. More specifically, disabling http/2 will
	// prevent from being vulnerable to the HTTP/2 Stream Cancellation and
	// Rapid Reset CVEs. For more information see:
	// - https://github.com/advisories/GHSA-qppj-fm5r-hxr3
	// - https://github.com/advisories/GHSA-4374-p667-p6c8
	tlsOpts := buildTLSOptions(cfg.EnableHTTP2)

	// Initial webhook TLS options
	webhookTLSOpts := tlsOpts
	webhookServer := buildWebhookServer(webhookTLSOpts, cfg.WebhookCertPath, cfg.WebhookCertName, cfg.WebhookCertKey)

	// Metrics endpoint is enabled in 'config/default/kustomization.yaml'. The Metrics options configure the server.
	// More info:
	// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.22.4/pkg/metrics/server
	// - https://book.kubebuilder.io/reference/metrics.html
	metricsServerOptions := buildMetricsServerOptions(
		cfg.MetricsAddr,
		cfg.SecureMetrics,
		tlsOpts,
		cfg.MetricsCertPath,
		cfg.MetricsCertName,
		cfg.MetricsCertKey,
	)

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsServerOptions,
		WebhookServer:          webhookServer,
		HealthProbeBindAddress: cfg.ProbeAddr,
		LeaderElection:         cfg.EnableLeaderElection,
		LeaderElectionID:       "94203fac.fiction.si",
		// LeaderElectionReleaseOnCancel defines if the leader should step down voluntarily
		// when the Manager ends. This requires the binary to immediately end when the
		// Manager is stopped, otherwise, this setting is unsafe. Setting this significantly
		// speeds up voluntary leader transitions as the new leader don't have to wait
		// LeaseDuration time first.
		//
		// In the default scaffold provided, the program ends immediately after
		// the manager stops, so would be fine to enable this option. However,
		// if you are doing or is intended to do any operation such as perform cleanups
		// after the manager stops then its usage might be unsafe.
		// LeaderElectionReleaseOnCancel: true,
	})
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}

	ctx := context.Background()
	if cfg.IngressPostProcessingMode == controller.IngressPostProcessingModeDisable {
		if err := ensureDisabledIngressClass(ctx, mgr.GetAPIReader(), mgr.GetClient()); err != nil {
			setupLog.Error(err, "failed to ensure disabled IngressClass")
			os.Exit(1)
		}
	}

	// Verify that the Gateway namespace exists
	if err := ensureGatewayNamespace(ctx, mgr.GetAPIReader(), cfg.GatewayNamespace); err != nil {
		setupLog.Error(err, "Gateway namespace does not exist", "namespace", cfg.GatewayNamespace)
		cmd := fmt.Sprintf("kubectl create namespace %s", cfg.GatewayNamespace)
		setupLog.Info("Please create the namespace first", "command", cmd)
		os.Exit(1)
	}
	setupLog.Info("Verified Gateway namespace exists", "namespace", cfg.GatewayNamespace)

	reconcileCache := make(map[string]utils.ReconcileCacheEntry)
	if cfg.ReconcileCachePersist {
		reconcileCache = loadReconcileCache(ctx, mgr.GetAPIReader(), cfg.GatewayNamespace)
	}

	for _, mapping := range cfg.ParsedClassSnippetsFilters {
		if err := utils.ValidateSnippetsFilterExists(
			ctx,
			mgr.GetAPIReader(),
			cfg.GatewayNamespace,
			mapping.Name,
		); err != nil {
			setupLog.Error(err, "SnippetsFilter not found in gateway namespace",
				"name", mapping.Name,
				"namespace", cfg.GatewayNamespace)
			os.Exit(1)
		}
	}

	// Setup Ingress controller (manages Ingress → HTTPRoute translation)
	if err = (&controller.IngressReconciler{
		Client:                           mgr.GetClient(),
		Scheme:                           mgr.GetScheme(),
		Recorder:                         mgr.GetEventRecorder("ingress-doperator"),
		GatewayNamespace:                 cfg.GatewayNamespace,
		GatewayName:                      cfg.GatewayName,
		GatewayClassName:                 cfg.GatewayClassName,
		WatchNamespaces:                  cfg.WatchNamespaces,
		IgnoreNamespaces:                 cfg.IgnoreNamespaces,
		GatewaySharding:                  cfg.GatewaySharding,
		AllowExternalNameServices:        cfg.ExternalNameServices == externalNameServicesAllow,
		WildcardListeners:                cfg.ParsedWildcardListeners,
		HTTPRedirect:                     cfg.HTTPRedirect,
		TrustForwardedProto:              cfg.HTTPRedirectTrustForwardedProto,
		KeepSharedGateways:               cfg.KeepSharedGateways,
		GatewayGroups:                    cfg.ParsedGatewayGroups,
		NginxProxyByClass:                cfg.NginxProxyByClassRules,
		EnableDeletion:                   cfg.EnableDeletion,
		HostnameRewriteFrom:              cfg.HostnameRewriteFrom,
		HostnameRewriteTo:                cfg.HostnameRewriteTo,
		IngressPostProcessingMode:        cfg.IngressPostProcessingMode,
		GatewayAnnotationFilters:         cfg.GatewayFilters,
		HTTPRouteAnnotationFilters:       cfg.HTTPRouteFilters,
		DefaultGatewayAnnotations:        cfg.GatewayAnnotationsMap,
		GatewayInfrastructureAnnotations: cfg.GatewayInfraAnnotationsMap,
		InfrastructureAnnotationsByClass: cfg.InfrastructureAnnotationsByClass,
		ListenerTLSOptions:               cfg.ListenerTLSOptionsMap,
		ListenerTLSOptionsByClass:        cfg.ListenerTLSOptionsByClassRules,
		IngressClassFilters:              cfg.IngressClassFilters,
		IngressClassIgnoreFilters:        cfg.IngressClassIgnoreFilters,
		IngressClassEmpty:                cfg.IngressClassEmpty,
		IngressClassSnippetsFilters:      cfg.ParsedClassSnippetsFilters,
		IngressNameSnippetsFilters:       cfg.ParsedNameSnippetsFilters,
		IngressAnnotationSnippetsAdd:     cfg.ParsedAnnotationSnippetsAdd,
		IngressAnnotationSnippetsRemove:  cfg.ParsedAnnotationSnippetsRemove,
		ClearIngressStatusOnDisable:      cfg.ClearIngressStatusOnDisable,
		ReconcileCache:                   reconcileCache,
		ReconcileCacheNamespace:          cfg.GatewayNamespace,
		ReconcileCacheBaseName:           utils.ReconcileCacheConfigMapBaseName,
		ReconcileCacheShards:             utils.ReconcileCacheShardCount,
		ReconcileCachePersist:            cfg.ReconcileCachePersist,
		ReconcileCacheMaxEntries:         cfg.ReconcileCacheMaxEntries,
		UseIngress2Gateway:               cfg.UseIngress2Gateway,
		Ingress2GatewayProvider:          cfg.Ingress2GatewayProvider,
		Ingress2GatewayIngressClass:      cfg.Ingress2GatewayIngressClass,
		HTTPRouteManager: &utils.HTTPRouteManager{
			Client: mgr.GetClient(),
		},
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "Ingress")
		os.Exit(1)
	}

	// Setup HTTPRoute controller (manages Gateway listeners based on HTTPRoutes)
	if err = (&controller.HTTPRouteReconciler{
		Client:                           mgr.GetClient(),
		Scheme:                           mgr.GetScheme(),
		GatewayNamespace:                 cfg.GatewayNamespace,
		GatewayName:                      cfg.GatewayName,
		GatewayClassName:                 cfg.GatewayClassName,
		HostnameRewriteFrom:              cfg.HostnameRewriteFrom,
		HostnameRewriteTo:                cfg.HostnameRewriteTo,
		IngressPostProcessingMode:        cfg.IngressPostProcessingMode,
		DefaultGatewayAnnotations:        cfg.GatewayAnnotationsMap,
		GatewayInfrastructureAnnotations: cfg.GatewayInfraAnnotationsMap,
		InfrastructureAnnotationsByClass: cfg.InfrastructureAnnotationsByClass,
		ListenerTLSOptions:               cfg.ListenerTLSOptionsMap,
		ListenerTLSOptionsByClass:        cfg.ListenerTLSOptionsByClassRules,
		IngressClassEmpty:                cfg.IngressClassEmpty,
		WildcardListeners:                cfg.ParsedWildcardListeners,
		HTTPRedirect:                     cfg.HTTPRedirect,
		KeepSharedGateways:               cfg.KeepSharedGateways,
		GatewayGroups:                    cfg.ParsedGatewayGroups,
		NginxProxyByClass:                cfg.NginxProxyByClassRules,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "HTTPRoute")
		os.Exit(1)
	}

	if err = setupGatewaySnippetsPolicyController(mgr, cfg); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "GatewaySnippetsPolicy")
		os.Exit(1)
	}

	if len(cfg.WatchNamespaces) > 0 {
		setupLog.Info("Watching Ingresses in specific namespaces only", "namespaces", cfg.WatchNamespaces)
	} else {
		setupLog.Info("Watching Ingresses in all namespaces")
	}
	if len(cfg.IgnoreNamespaces) > 0 {
		setupLog.Info("Never translating Ingresses in ignored namespaces", "namespaces", cfg.IgnoreNamespaces)
	}

	if len(cfg.ParsedGatewayGroups) > 0 {
		setupLog.Info("Gateway groups for matching Ingresses, shared Gateway for the rest",
			"groups", len(cfg.ParsedGatewayGroups), "sharedGatewayName", cfg.GatewayName)
	} else {
		setupLog.Info("Mode: Shared Gateway", "gatewayName", cfg.GatewayName)
	}
	for _, wildcard := range cfg.ParsedWildcardListeners {
		setupLog.Info("Wildcard listener", "hostname", wildcard.Hostname,
			"secret", wildcard.SecretNamespace+"/"+wildcard.SecretName)
	}
	if cfg.HTTPRedirect {
		setupLog.Info("HTTP to HTTPS redirect enabled")
	}
	if cfg.GatewaySharding {
		setupLog.Info("Gateway sharding enabled", "maxListenersPerGateway", controller.MaxGatewayListeners)
	}

	if cfg.EnableDeletion {
		setupLog.Info("Deletion enabled: HTTPRoute and Gateway resources will be deleted when Ingress is deleted")
	} else {
		setupLog.Info("Deletion disabled: HTTPRoute and Gateway resources will remain when Ingress is deleted")
	}

	ruleCount, err := validateHostnameRewrite(cfg.HostnameRewriteFrom, cfg.HostnameRewriteTo)
	if err != nil {
		setupLog.Error(err, "Invalid hostname rewrite configuration")
		os.Exit(1)
	}
	if ruleCount > 0 {
		setupLog.Info("Hostname rewriting enabled",
			"from", cfg.HostnameRewriteFrom,
			"to", cfg.HostnameRewriteTo,
			"rules", ruleCount)
	}

	switch cfg.IngressPostProcessingMode {
	case controller.IngressPostProcessingModeNone:
		setupLog.Info("Ingress post processing mode: none")
	case controller.IngressPostProcessingModeDisable:
		setupLog.Info("Ingress post processing mode: disable")
	case controller.IngressPostProcessingModeRemove:
		setupLog.Info("Ingress post processing mode: remove")
	case controller.IngressPostProcessingModeDisableExternalDNS:
		setupLog.Info("Ingress post processing mode: disable-external-dns",
			"externalDNSAnnotationPrefix", cfg.ExternalDNSAnnotationPrefix)
	case controller.IngressPostProcessingModeShadowExternalDNS:
		setupLog.Info("Ingress post processing mode: shadow-external-dns",
			"externalDNSAnnotationPrefix", cfg.ExternalDNSAnnotationPrefix)
	}

	// +kubebuilder:scaffold:builder

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up ready check")
		os.Exit(1)
	}

	setupLog.Info("starting manager")

	// Log when metrics server is ready
	if cfg.MetricsAddr != "0" {
		setupLog.Info("Serving metrics server", "addr", cfg.MetricsAddr, "secure", cfg.SecureMetrics)
	}

	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}

// setupGatewaySnippetsPolicyController registers the controller copying SnippetsPolicy templates
// to Gateways when --gateway-snippets-policy is set.
func setupGatewaySnippetsPolicyController(mgr ctrl.Manager, cfg operatorConfig) error {
	if len(cfg.ParsedGatewaySnippetsPolicies) == 0 {
		return nil
	}
	return (&controller.GatewaySnippetsPolicyReconciler{
		Client:           mgr.GetClient(),
		Scheme:           mgr.GetScheme(),
		GatewayNamespace: cfg.GatewayNamespace,
		Templates:        cfg.ParsedGatewaySnippetsPolicies,
	}).SetupWithManager(mgr)
}

type operatorConfig struct {
	MetricsAddr                     string
	MetricsCertPath                 string
	MetricsCertName                 string
	MetricsCertKey                  string
	WebhookCertPath                 string
	WebhookCertName                 string
	WebhookCertKey                  string
	EnableLeaderElection            bool
	ProbeAddr                       string
	SecureMetrics                   bool
	EnableHTTP2                     bool
	Verbosity                       int
	GatewayNamespace                string
	GatewayName                     string
	GatewayClassName                string
	WatchNamespace                  string
	GatewaySharding                 bool
	ExternalNameServices            string
	WildcardListeners               string
	HTTPRedirect                    bool
	HTTPRedirectTrustForwardedProto bool
	KeepSharedGateways              bool
	GatewayGroups                   []string
	GatewayGroupAnnotations         []string
	GatewayGroupInfraAnnotations    []string
	ParsedGatewayGroups             []controller.GatewayGroup
	NginxProxyByClass               string
	NginxProxyByClassRules          []translator.IngressClassAnnotationsRule
	GatewayAnnotationFilters        string
	HTTPRouteAnnotationFilters      string
	EnableDeletion                  bool
	HostnameRewriteFrom             string
	HostnameRewriteTo               string
	IngressPostProcessing           string
	GatewayAnnotations              string
	GatewayInfraAnnotations         string
	AnnotationsByClass              string
	ListenerTLSOptions              string
	ListenerTLSOptionsByClass       string
	GatewaySnippetsPolicies         string
	IngressClassFilter              string
	IngressClassIgnoreFilter        string
	IngressClassEmpty               string
	IngressClassSnippetsFilters     string
	IngressNameSnippetsFilters      string
	IngressAnnotationSnippetsAdd    string
	IngressAnnotationSnippetsRemove string
	ReconcileCachePersist           bool
	ReconcileCacheMaxEntries        int
	ClearIngressStatusOnDisable     bool
	UseIngress2Gateway              bool
	Ingress2GatewayProvider         string
	Ingress2GatewayIngressClass     string
	ExternalDNSAnnotationPrefix     string

	ParsedClassSnippetsFilters       []utils.IngressClassSnippetsFilter
	ParsedNameSnippetsFilters        []utils.IngressClassSnippetsFilter
	ParsedAnnotationSnippetsAdd      []utils.IngressAnnotationSnippetsRule
	ParsedAnnotationSnippetsRemove   []utils.IngressAnnotationSnippetsRule
	IngressPostProcessingMode        controller.IngressPostProcessingMode
	GatewayFilters                   []string
	HTTPRouteFilters                 []string
	GatewayAnnotationsMap            map[string]string
	GatewayInfraAnnotationsMap       map[string]string
	InfrastructureAnnotationsByClass []translator.IngressClassAnnotationsRule
	ListenerTLSOptionsMap            map[string]string
	ListenerTLSOptionsByClassRules   []translator.IngressClassAnnotationsRule
	ParsedGatewaySnippetsPolicies    []utils.IngressClassSnippetsFilter
	WatchNamespaces                  []string
	IgnoreNamespace                  string
	IgnoreNamespaces                 []string
	IngressClassFilters              []string
	IngressClassIgnoreFilters        []string
	ParsedWildcardListeners          []controller.WildcardListener
}

func parseOperatorConfig() (operatorConfig, zap.Options, error) {
	var cfg operatorConfig
	opts := zap.Options{
		Development: true,
	}

	flag.CommandLine.SetOutput(os.Stderr)
	flag.Usage = usage
	flag.StringVar(&cfg.GatewayNamespace, "gateway-namespace", "nginx-fabric",
		"The namespace where the Gateway resource will be created")
	flag.StringVar(&cfg.GatewayName, "gateway-name", "ingress-gateway",
		"The name of the shared Gateway for Ingresses without a class "+
			"(not used for Ingresses in a --gateway-group)")
	flag.StringVar(&cfg.GatewayClassName, "gateway-class-name", "nginx",
		"The GatewayClass to use for created Gateway resources")
	flag.StringVar(&cfg.WatchNamespace, "watch-namespace", "",
		"Comma-separated list of namespace glob patterns to watch for Ingresses "+
			"(e.g., 'team-a,staging-*'). Default: watch all namespaces.")
	flag.StringVar(&cfg.IgnoreNamespace, "ignore-namespace", "",
		"Comma-separated list of namespace glob patterns whose Ingresses are never translated "+
			"(e.g., 'kube-*,review-*'). Takes precedence over --watch-namespace.")
	flag.StringVar(&cfg.IngressClassFilter, "ingress-class-filter", "*",
		"Comma-separated list of glob patterns to filter which ingress classes to process "+
			"(e.g., '*private*', 'nginx', '*'). Default '*' processes all classes.")
	flag.StringVar(&cfg.IngressClassIgnoreFilter, "ingress-class-ignore", "",
		"Comma-separated list of glob patterns for ingress classes to ignore. "+
			"If an ingress class matches this list, it is skipped even if it matches --ingress-class-filter.")
	flag.StringVar(&cfg.IngressClassEmpty, "ingress-class-empty", "none",
		"Value to use when an Ingress has no class set. This value is matched against class filters.")
	flag.BoolVar(&cfg.GatewaySharding, "gateway-sharding", false,
		"If true, a shared Gateway that reaches the Gateway API limit of 64 listeners spills over to "+
			"Gateways named <name>-2, <name>-3, ... (each one gets its own load balancer)")
	flag.StringVar(&cfg.ExternalNameServices, "external-name-services", externalNameServicesSkip,
		"Whether NGINX Gateway Fabric has a DNS resolver (NginxProxy spec.dnsResolver): 'skip' (no resolver: "+
			"Ingresses routing to ExternalName Services are not translated and mirror-target is ignored, with "+
			"warning events) or 'allow' (resolver configured: translate ExternalName backends and mirror-target). "+
			"Without a resolver, one ExternalName route breaks the whole Gateway configuration.")
	flag.StringVar(&cfg.WildcardListeners, "wildcard-listeners", "",
		"Comma-separated '*.<domain>=<namespace>/<secret>' entries (e.g. "+
			"'*.review.example.com=nginx-gateway/review-wildcard-tls'). Hostnames one label below <domain> "+
			"share one listener serving that certificate. A Secret outside --gateway-namespace gets a ReferenceGrant.")
	flag.BoolVar(&cfg.HTTPRedirect, "http-redirect", false,
		"If true, every managed Gateway gets a port 80 listener redirecting HTTP to HTTPS; hostnames "+
			"ingress-nginx serves over plain HTTP (no TLS, or ssl-redirect: \"false\") are served there instead")
	flag.BoolVar(&cfg.HTTPRedirectTrustForwardedProto, "http-redirect-trust-forwarded-proto", false,
		"If true (with --http-redirect), plain HTTP requests carrying 'X-Forwarded-Proto: https' are served "+
			"instead of redirected, e.g. from Cloudflare's Flexible SSL mode. Any client reaching port 80 can "+
			"send the header, so only use it when port 80 is reachable through such a proxy only")
	flag.Var(&stringListFlag{values: &cfg.GatewayGroups}, "gateway-group",
		"Repeatable '<name>;<namespace/name>,...;label:<key>|annotation:<key>|ingress[;<NginxProxy>[;keep]]': Ingresses "+
			"matching the patterns get one Gateway <name>-<value>-<hash> per value of the label or annotation (per "+
			"Ingress with 'ingress'), across namespaces, "+
			"referencing the NginxProxy (in the Gateway namespace) as parameters, kept when empty with 'keep'. "+
			"The first matching group wins.")
	flag.Var(&stringListFlag{values: &cfg.GatewayGroupAnnotations}, "gateway-group-annotations",
		"Repeatable '<group>={\"key\":\"value\",...}': annotations set on the Gateways of that --gateway-group. "+
			"In values, ${value} is the group value as a DNS label (lowercased, other characters than letters "+
			"and digits replaced by '-'; a newer value giving the same label as an existing Gateway's gets no "+
			"group Gateway) and ${gateway} the Gateway's name.")
	flag.Var(&stringListFlag{values: &cfg.GatewayGroupInfraAnnotations}, "gateway-group-infrastructure-annotations",
		"Repeatable '<group>={\"key\":\"value\",...}': spec.infrastructure.annotations of the Gateways of that "+
			"--gateway-group (NGINX Gateway Fabric sets them on the NGINX Service and Deployment), with the "+
			"placeholders of --gateway-group-annotations.")
	flag.StringVar(&cfg.NginxProxyByClass, "nginx-proxy-by-class", "",
		"Semicolon-separated ingressClassPattern:nginxProxy entries (pattern syntax of --annotations-by-class). "+
			"The shared Gateways (and their shards) of a matching class reference that NginxProxy (in the Gateway "+
			"namespace) as parameters, once it exists.")
	flag.BoolVar(&cfg.KeepSharedGateways, "keep-shared-gateways", false,
		"If true, the shared Gateways (per ingress class, and their shards) are kept instead of deleted once no "+
			"HTTPRoute uses them, so their load balancer and its address stay (Gateway API requires a listener, so "+
			"their last listener stays too). Group Gateways follow their --gateway-group's keep field.")
	flag.BoolVar(&cfg.EnableDeletion, "enable-deletion", false,
		"If true, delete HTTPRoute when Ingress is deleted (a managed Gateway is deleted once no routes remain)")
	flag.StringVar(&cfg.HostnameRewriteFrom, "hostname-rewrite-from", "",
		"Comma-separated list of domain suffixes to match for rewriting (e.g., 'domain.cc,other.com'). "+
			"Used with --hostname-rewrite-to.")
	flag.StringVar(&cfg.HostnameRewriteTo, "hostname-rewrite-to", "",
		"Comma-separated list of replacement domain suffixes (e.g., 'foo.domain.cc,bar.other.com'). "+
			"Transforms 'a.b.domain.cc' to 'a.b.foo.domain.cc'. "+
			"Must have same number of items as --hostname-rewrite-from.")
	flag.StringVar(&cfg.IngressPostProcessing, "ingress-postprocessing", "none",
		"How to handle the post processing of ingress: 'none' (no action), "+
			"'disable' (remove ingress class), 'remove' (delete ingress), "+
			"'disable-external-dns' (force external-dns to read annotations only), "+
			"'shadow-external-dns' (create HTTPRoutes hidden from external-dns, leave ingress unchanged)")
	flag.StringVar(&cfg.ExternalDNSAnnotationPrefix, "external-dns-annotation-prefix",
		controller.DefaultExternalDNSAnnotationPrefix,
		"Annotation prefix understood by external-dns (use '"+controller.LegacyExternalDNSAnnotationPrefix+
			"' for external-dns versions that only support the alpha prefix)")
	flag.StringVar(&cfg.GatewayAnnotations, "gateway-annotations", DefaultGatewayAnnotations,
		"Comma-separated key=value pairs for Gateway metadata annotations (applied to all Gateways)")
	flag.StringVar(&cfg.GatewayInfraAnnotations, "gateway-infrastructure-annotations",
		DefaultGatewayInfraAnnotations,
		"Comma-separated key=value pairs for Gateway infrastructure annotations (applied to all Gateways)")
	flag.StringVar(&cfg.AnnotationsByClass, "annotations-by-class", "",
		"Semicolon-separated list of ingressClassPattern:key=value pairs for Gateway infrastructure annotations "+
			"(e.g., '*private*:k=v,k2=v2;*:k3=v3').")
	flag.StringVar(&cfg.ListenerTLSOptions, "gateway-listener-tls-options", "",
		"Comma-separated key=value pairs set as tls.options on every HTTPS listener ingress-doperator manages "+
			"(e.g., 'nginx.org/ssl-ecdh-curve=X25519MLKEM768:X25519:prime256v1').")
	flag.StringVar(&cfg.ListenerTLSOptionsByClass, "gateway-listener-tls-options-by-class", "",
		"Semicolon-separated list of ingressClassPattern:key=value,key=value entries added to "+
			"--gateway-listener-tls-options on Gateways of matching ingress classes ('!' matches when no other "+
			"does, '!glob' the classes glob does not match).")
	flag.StringVar(&cfg.GatewaySnippetsPolicies, "gateway-snippets-policy", "",
		"Comma-separated list of gatewayNamePattern:snippetsPolicyName entries. The SnippetsPolicy in the "+
			"Gateway namespace is copied as <name>-<gateway> for every managed Gateway whose name matches.")
	flag.StringVar(&cfg.IngressClassSnippetsFilters, "ingress-class-snippets-filter", "",
		"Comma-separated list of pattern:snippetsFilterName entries. "+
			"If ingress class matches the glob (a pattern '!glob' matches the classes glob does not), "+
			"the SnippetsFilter is copied from the Gateway namespace and attached.")
	flag.StringVar(&cfg.IngressNameSnippetsFilters, "ingress-name-snippets-filter", "",
		"Comma-separated list of pattern:snippetsFilterName entries. "+
			"If ingress name matches the glob, the SnippetsFilter is copied from the Gateway namespace and attached.")
	flag.StringVar(&cfg.IngressAnnotationSnippetsAdd, "ingress-annotation-snippets-add", "",
		"Semicolon-separated list of key=value:filter1,filter2 entries. "+
			"If annotation value matches glob, add SnippetsFilter(s).")
	flag.StringVar(&cfg.IngressAnnotationSnippetsRemove, "ingress-annotation-snippets-remove", "",
		"Semicolon-separated list of key=value:filter1,filter2 entries. "+
			"If annotation value matches glob, remove SnippetsFilter(s).")
	flag.BoolVar(&cfg.ReconcileCachePersist, "reconcile-cache-persist", true,
		"If false, do not persist the reconcile cache to ConfigMaps.")
	flag.IntVar(&cfg.ReconcileCacheMaxEntries, "reconcile-cache-max-entries", 0,
		"Maximum number of entries to keep in reconcile cache (0 = unlimited).")
	flag.BoolVar(&cfg.ClearIngressStatusOnDisable, "clear-ingress-status-on-disable", true,
		"If true, clear status.loadBalancer when disabling an Ingress (requires update on ingresses/status).")
	flag.StringVar(&cfg.GatewayAnnotationFilters, "gateway-annotation-filters",
		controller.DefaultGatewayAnnotationFilters,
		"Comma-separated list of annotation prefixes to exclude from Gateway resources")
	flag.StringVar(&cfg.HTTPRouteAnnotationFilters, "httproute-annotation-filters",
		controller.DefaultHTTPRouteAnnotationFilters,
		"Comma-separated list of annotation prefixes to exclude from HTTPRoute resources")
	flag.BoolVar(&cfg.UseIngress2Gateway, "use-ingress2gateway", false,
		"If true, use the ingress2gateway library for translation (disables hostname/certificate mangling)")
	flag.StringVar(&cfg.Ingress2GatewayProvider, "ingress2gateway-provider", "ingress-nginx",
		"Provider to use with ingress2gateway (e.g., ingress-nginx, istio, kong)")
	flag.StringVar(&cfg.Ingress2GatewayIngressClass, "ingress2gateway-ingress-class", "nginx",
		"Ingress class name for provider-specific filtering in ingress2gateway")
	flag.StringVar(&cfg.MetricsAddr, "metrics-bind-address", "0", "The address the metrics endpoint binds to. "+
		"Use :8443 for HTTPS or :8080 for HTTP, or leave as 0 to disable the metrics service.")
	flag.StringVar(&cfg.ProbeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.BoolVar(&cfg.EnableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	flag.BoolVar(&cfg.SecureMetrics, "metrics-secure", true,
		"If set, the metrics endpoint is served securely via HTTPS. Use --metrics-secure=false to use HTTP instead.")
	flag.StringVar(&cfg.WebhookCertPath, "webhook-cert-path", "", "The directory that contains the webhook certificate.")
	flag.StringVar(&cfg.WebhookCertName, "webhook-cert-name", "tls.crt", "The name of the webhook certificate file.")
	flag.StringVar(&cfg.WebhookCertKey, "webhook-cert-key", "tls.key", "The name of the webhook key file.")
	flag.StringVar(&cfg.MetricsCertPath, "metrics-cert-path", "",
		"The directory that contains the metrics server certificate.")
	flag.StringVar(&cfg.MetricsCertName, "metrics-cert-name", "tls.crt",
		"The name of the metrics server certificate file.")
	flag.StringVar(&cfg.MetricsCertKey, "metrics-cert-key", "tls.key", "The name of the metrics server key file.")
	flag.BoolVar(&cfg.EnableHTTP2, "enable-http2", false,
		"If set, HTTP/2 will be enabled for the metrics and webhook servers")
	flag.IntVar(&cfg.Verbosity, "v", 0, "Log verbosity (0 = info, higher = more verbose)")
	opts.BindFlags(flag.CommandLine)
	flag.Parse()
	if flag.NArg() > 0 {
		return cfg, opts, fmt.Errorf("unexpected arguments %q: flags that take a value need '=' "+
			"(e.g. --gateway-group='review;review-apps/*;label:app.kubernetes.io/instance')", flag.Args())
	}

	if cfg.Verbosity > 0 {
		opts.Development = false
		opts.Level = zapcore.Level(-cfg.Verbosity)
	}

	var err error
	cfg.ParsedClassSnippetsFilters, err = utils.ParseIngressClassSnippetsFilters(cfg.IngressClassSnippetsFilters)
	if err != nil {
		return cfg, opts, fmt.Errorf("invalid ingress-class-snippets-filter value: %w", err)
	}
	cfg.ParsedNameSnippetsFilters, err = utils.ParseIngressClassSnippetsFilters(cfg.IngressNameSnippetsFilters)
	if err != nil {
		return cfg, opts, fmt.Errorf("invalid ingress-name-snippets-filter value: %w", err)
	}
	cfg.ParsedAnnotationSnippetsAdd, err = utils.ParseIngressAnnotationSnippetsRules(cfg.IngressAnnotationSnippetsAdd)
	if err != nil {
		return cfg, opts, fmt.Errorf("invalid ingress-annotation-snippets-add value: %w", err)
	}
	cfg.ParsedAnnotationSnippetsRemove, err =
		utils.ParseIngressAnnotationSnippetsRules(cfg.IngressAnnotationSnippetsRemove)
	if err != nil {
		return cfg, opts, fmt.Errorf("invalid ingress-annotation-snippets-remove value: %w", err)
	}

	cfg.IngressPostProcessingMode, err = parseIngressPostProcessingMode(cfg.IngressPostProcessing)
	if err != nil {
		return cfg, opts, err
	}
	if cfg.ExternalNameServices != externalNameServicesSkip && cfg.ExternalNameServices != externalNameServicesAllow {
		return cfg, opts, fmt.Errorf("invalid --external-name-services %q (allowed: %s, %s)",
			cfg.ExternalNameServices, externalNameServicesSkip, externalNameServicesAllow)
	}

	cfg.GatewayFilters = splitCSV(cfg.GatewayAnnotationFilters)
	cfg.HTTPRouteFilters = splitCSV(cfg.HTTPRouteAnnotationFilters)
	cfg.IngressClassFilters = utils.ParseCommaSeparatedList(cfg.IngressClassFilter)
	cfg.IngressClassIgnoreFilters = utils.ParseCommaSeparatedList(cfg.IngressClassIgnoreFilter)
	cfg.WatchNamespaces, err = controller.ParseNamespacePatterns(cfg.WatchNamespace)
	if err != nil {
		return cfg, opts, fmt.Errorf("invalid watch-namespace value: %w", err)
	}
	cfg.IgnoreNamespaces, err = controller.ParseNamespacePatterns(cfg.IgnoreNamespace)
	if err != nil {
		return cfg, opts, fmt.Errorf("invalid ignore-namespace value: %w", err)
	}
	cfg.ParsedWildcardListeners, err = controller.ParseWildcardListeners(cfg.WildcardListeners)
	if err != nil {
		return cfg, opts, fmt.Errorf("invalid wildcard-listeners value: %w", err)
	}
	if cfg.ParsedGatewayGroups, err = parseGatewayGroups(cfg); err != nil {
		return cfg, opts, err
	}
	if cfg.NginxProxyByClassRules, err = controller.ParseNginxProxyByClass(cfg.NginxProxyByClass); err != nil {
		return cfg, opts, fmt.Errorf("invalid --nginx-proxy-by-class: %w", err)
	}
	if cfg.HTTPRedirectTrustForwardedProto && !cfg.HTTPRedirect {
		return cfg, opts, fmt.Errorf("--http-redirect-trust-forwarded-proto requires --http-redirect")
	}
	if cfg.ExternalDNSAnnotationPrefix == "" {
		return cfg, opts, fmt.Errorf("external-dns-annotation-prefix must not be empty")
	}
	controller.SetExternalDNSAnnotationPrefix(cfg.ExternalDNSAnnotationPrefix)
	if cfg.IngressPostProcessingMode == controller.IngressPostProcessingModeDisableExternalDNS {
		// Ingresses may carry either prefix, whichever one external-dns is configured with.
		for _, prefix := range []string{
			controller.DefaultExternalDNSAnnotationPrefix, controller.LegacyExternalDNSAnnotationPrefix,
		} {
			for _, key := range []string{prefix + "/ingress-hostname-source", prefix + "/hostname"} {
				cfg.GatewayFilters = appendFilterIfMissing(cfg.GatewayFilters, key)
				cfg.HTTPRouteFilters = appendFilterIfMissing(cfg.HTTPRouteFilters, key)
			}
		}
	}
	cfg.GatewayAnnotationsMap = parseKeyValueCSV(cfg.GatewayAnnotations)
	cfg.GatewayInfraAnnotationsMap = parseKeyValueCSV(cfg.GatewayInfraAnnotations)
	cfg.InfrastructureAnnotationsByClass, err = translator.ParseIngressClassAnnotationsByClass(cfg.AnnotationsByClass)
	if err != nil {
		return cfg, opts, fmt.Errorf("invalid annotations-by-class value: %w", err)
	}
	if cfg.ListenerTLSOptionsMap, err = controller.ParseListenerTLSOptions(cfg.ListenerTLSOptions); err != nil {
		return cfg, opts, fmt.Errorf("invalid --gateway-listener-tls-options: %w", err)
	}
	cfg.ListenerTLSOptionsByClassRules, err = controller.ParseListenerTLSOptionsByClass(
		cfg.ListenerTLSOptionsByClass, cfg.ListenerTLSOptionsMap)
	if err != nil {
		return cfg, opts, fmt.Errorf("invalid --gateway-listener-tls-options-by-class: %w", err)
	}
	cfg.ParsedGatewaySnippetsPolicies, err = utils.ParseIngressClassSnippetsFilters(cfg.GatewaySnippetsPolicies)
	if err != nil {
		return cfg, opts, fmt.Errorf("invalid --gateway-snippets-policy: %w", err)
	}

	return cfg, opts, nil
}

// parseGatewayGroups parses --gateway-group and adds --gateway-group-annotations and
// --gateway-group-infrastructure-annotations to the groups.
func parseGatewayGroups(cfg operatorConfig) ([]controller.GatewayGroup, error) {
	var groups []controller.GatewayGroup
	for _, raw := range cfg.GatewayGroups {
		group, err := controller.ParseGatewayGroup(raw)
		if err != nil {
			return nil, fmt.Errorf("invalid --gateway-group: %w", err)
		}
		groups = append(groups, group)
	}
	if err := controller.ValidateGatewayGroups(groups); err != nil {
		return nil, fmt.Errorf("invalid --gateway-group: %w", err)
	}
	for _, raw := range cfg.GatewayGroupAnnotations {
		if err := controller.SetGatewayGroupAnnotations(groups, raw, false); err != nil {
			return nil, fmt.Errorf("invalid --gateway-group-annotations: %w", err)
		}
	}
	for _, raw := range cfg.GatewayGroupInfraAnnotations {
		if err := controller.SetGatewayGroupAnnotations(groups, raw, true); err != nil {
			return nil, fmt.Errorf("invalid --gateway-group-infrastructure-annotations: %w", err)
		}
	}
	return groups, nil
}

// stringListFlag collects the values of a repeatable flag.
type stringListFlag struct {
	values *[]string
}

func (f *stringListFlag) String() string {
	if f.values == nil {
		return ""
	}
	return strings.Join(*f.values, " ")
}

func (f *stringListFlag) Set(value string) error {
	*f.values = append(*f.values, value)
	return nil
}

// --external-name-services values.
const (
	externalNameServicesSkip  = "skip"
	externalNameServicesAllow = "allow"
)

func parseIngressPostProcessingMode(value string) (controller.IngressPostProcessingMode, error) {
	switch value {
	case "none":
		return controller.IngressPostProcessingModeNone, nil
	case "disable":
		return controller.IngressPostProcessingModeDisable, nil
	case "remove":
		return controller.IngressPostProcessingModeRemove, nil
	case "disable-external-dns":
		return controller.IngressPostProcessingModeDisableExternalDNS, nil
	case "shadow-external-dns":
		return controller.IngressPostProcessingModeShadowExternalDNS, nil
	default:
		return controller.IngressPostProcessingModeNone,
			fmt.Errorf("invalid ingress-post-processing value %q "+
				"(allowed: none, disable, remove, disable-external-dns, shadow-external-dns)", value)
	}
}

func buildTLSOptions(enableHTTP2 bool) []func(*tls.Config) {
	if enableHTTP2 {
		return nil
	}
	return []func(*tls.Config){
		func(c *tls.Config) {
			setupLog.Info("disabling http/2")
			c.NextProtos = []string{"http/1.1"}
		},
	}
}

func buildWebhookServer(
	tlsOpts []func(*tls.Config),
	webhookCertPath string,
	webhookCertName string,
	webhookCertKey string,
) webhook.Server {
	webhookServerOptions := webhook.Options{
		TLSOpts: tlsOpts,
	}

	if len(webhookCertPath) > 0 {
		setupLog.Info("Initializing webhook certificate watcher using provided certificates",
			"webhook-cert-path", webhookCertPath, "webhook-cert-name", webhookCertName, "webhook-cert-key", webhookCertKey)

		webhookServerOptions.CertDir = webhookCertPath
		webhookServerOptions.CertName = webhookCertName
		webhookServerOptions.KeyName = webhookCertKey
	}

	return webhook.NewServer(webhookServerOptions)
}

func buildMetricsServerOptions(
	metricsAddr string,
	secureMetrics bool,
	tlsOpts []func(*tls.Config),
	metricsCertPath string,
	metricsCertName string,
	metricsCertKey string,
) metricsserver.Options {
	metricsServerOptions := metricsserver.Options{
		BindAddress:   metricsAddr,
		SecureServing: secureMetrics,
		TLSOpts:       tlsOpts,
	}

	if secureMetrics {
		// FilterProvider is used to protect the metrics endpoint with authn/authz.
		// These configurations ensure that only authorized users and service accounts
		// can access the metrics endpoint. The RBAC are configured in 'config/rbac/kustomization.yaml'. More info:
		// https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.22.4/pkg/metrics/filters#WithAuthenticationAndAuthorization
		metricsServerOptions.FilterProvider = filters.WithAuthenticationAndAuthorization
	}

	// If the certificate is not specified, controller-runtime will automatically
	// generate self-signed certificates for the metrics server. While convenient for development and testing,
	// this setup is not recommended for production.
	//
	// TODO(user): If you enable certManager, uncomment the following lines:
	// - [METRICS-WITH-CERTS] at config/default/kustomization.yaml to generate and use certificates
	// managed by cert-manager for the metrics server.
	// - [PROMETHEUS-WITH-CERTS] at config/prometheus/kustomization.yaml for TLS certification.
	if len(metricsCertPath) > 0 {
		setupLog.Info("Initializing metrics certificate watcher using provided certificates",
			"metrics-cert-path", metricsCertPath, "metrics-cert-name", metricsCertName, "metrics-cert-key", metricsCertKey)

		metricsServerOptions.CertDir = metricsCertPath
		metricsServerOptions.CertName = metricsCertName
		metricsServerOptions.KeyName = metricsCertKey
	}

	return metricsServerOptions
}

func ensureGatewayNamespace(ctx context.Context, reader client.Reader, namespace string) error {
	var ns corev1.Namespace
	return reader.Get(ctx, client.ObjectKey{Name: namespace}, &ns)
}

func ensureDisabledIngressClass(ctx context.Context, reader client.Reader, c client.Client) error {
	ingressClass := &networkingv1.IngressClass{}
	err := reader.Get(ctx, client.ObjectKey{Name: controller.DisabledIngressClassName}, ingressClass)
	if err == nil {
		return nil
	}
	if !apierrors.IsNotFound(err) {
		return err
	}

	ingressClass = &networkingv1.IngressClass{
		ObjectMeta: metav1.ObjectMeta{
			Name: controller.DisabledIngressClassName,
		},
		Spec: networkingv1.IngressClassSpec{
			Controller: controller.DisabledIngressClassController,
		},
	}
	if err := c.Create(ctx, ingressClass); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("failed to create disabled IngressClass: %w", err)
	}
	return nil
}

func loadReconcileCache(
	ctx context.Context,
	reader client.Reader,
	gatewayNamespace string,
) map[string]utils.ReconcileCacheEntry {
	reconcileCache, err := utils.LoadReconcileCacheSharded(
		ctx,
		reader,
		gatewayNamespace,
		utils.ReconcileCacheConfigMapBaseName,
		utils.ReconcileCacheShardCount,
	)
	if err != nil {
		setupLog.Error(err, "Failed to load reconcile cache, continuing with empty cache")
		return make(map[string]utils.ReconcileCacheEntry)
	}
	return reconcileCache
}

func splitCSV(raw string) []string {
	if raw == "" {
		return nil
	}
	return strings.Split(raw, ",")
}

func appendFilterIfMissing(filterList []string, value string) []string {
	for _, item := range filterList {
		if strings.TrimSpace(item) == value {
			return filterList
		}
	}
	return append(filterList, value)
}

func parseKeyValueCSV(raw string) map[string]string {
	out := make(map[string]string)
	if raw == "" {
		return out
	}
	for _, pair := range strings.Split(raw, ",") {
		parts := strings.SplitN(pair, "=", 2)
		if len(parts) == 2 {
			out[strings.TrimSpace(parts[0])] = strings.TrimSpace(parts[1])
		}
	}
	return out
}

func validateHostnameRewrite(from, to string) (int, error) {
	if from == "" && to == "" {
		return 0, nil
	}
	if from == "" || to == "" {
		return 0, fmt.Errorf("both --hostname-rewrite-from and --hostname-rewrite-to must be specified together")
	}
	fromParts := strings.Split(from, ",")
	toParts := strings.Split(to, ",")
	if len(fromParts) != len(toParts) {
		return 0, fmt.Errorf("--hostname-rewrite-from and --hostname-rewrite-to must have same number of items")
	}
	return len(fromParts), nil
}
