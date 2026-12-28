/*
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
*/

package controller

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlbuilder "sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/fiksn/ingress-doperator/internal/metrics"
	"github.com/fiksn/ingress-doperator/internal/translator"
	"github.com/fiksn/ingress-doperator/internal/utils"
)

const (
	IngressClassAnnotation                   = "kubernetes.io/ingress.class"
	IngressDisabledAnnotation                = "ingress-doperator.fiction.si/disabled"
	IngressRemovedAnnotation                 = "ingress-doperator.fiction.si/removed"
	IgnoreIngressAnnotation                  = "ingress-doperator.fiction.si/ignore-ingress"
	ShadowExternalDNSAnnotation              = "ingress-doperator.fiction.si/shadow-external-dns"
	GatewayShardAnnotation                   = "ingress-doperator.fiction.si/gateway-shard"
	annotationTrue                           = "true"
	OriginalIngressClassAnnotation           = "ingress-doperator.fiction.si/original-ingress-class"
	OriginalIngressClassNameAnnotation       = "ingress-doperator.fiction.si/original-ingress-classname"
	OriginalExternalDNSHostname              = "ingress-doperator.fiction.si/original-external-dns-hostname"
	OriginalExternalDNSIngressHostnameSource = "ingress-doperator.fiction.si/original-external-dns-ingress-hostname-source"
	OriginalExternalDNSGatewayHostnameSource = "ingress-doperator.fiction.si/original-external-dns-gateway-hostname-source"
	ExternalDNSHostnameSourceAnnotationOnly  = "annotation-only"
	FinalizerName                            = "ingress-doperator.fiction.si/finalizer"
	HTTPRouteSnippetsFilterAnnotation        = "ingress-doperator.fiction.si/httproute-snippets-filter"
	HTTPRouteAuthenticationAnnotation        = "ingress-doperator.fiction.si/httproute-authentication-filter"
	HTTPRouteRequestHeaderAnnotation         = "ingress-doperator.fiction.si/httproute-request-header-modifier-filter"
	AuthProxySetHeadersAnnotation            = "nginx.ingress.kubernetes.io/auth-proxy-set-headers"
	DisabledIngressClassName                 = "ingress-doperator-disabled"
	DisabledIngressClassController           = "dummy.io/no-controller"
	IngressDisabledReasonNormal              = "normal"
	IngressDisabledReasonExternalDNS         = "external-dns"
	DefaultGatewayAnnotationFilters          = "ingress.kubernetes.io," +
		"nginx.ingress.kubernetes.io,kubectl.kubernetes.io,kubernetes.io/ingress.class," +
		"traefik.ingress.kubernetes.io,ingress-doperator.fiction.si," +
		DefaultExternalDNSAnnotationPrefix + "," + LegacyExternalDNSAnnotationPrefix
	DefaultHTTPRouteAnnotationFilters = "ingress.kubernetes.io," +
		"nginx.ingress.kubernetes.io,kubectl.kubernetes.io,kubernetes.io/ingress.class," +
		"traefik.ingress.kubernetes.io,ingress-doperator.fiction.si"
)

const (
	DefaultExternalDNSAnnotationPrefix = "external-dns.kubernetes.io"
	LegacyExternalDNSAnnotationPrefix  = "external-dns.alpha.kubernetes.io"
)

// external-dns annotation keys; use SetExternalDNSAnnotationPrefix to switch prefixes.
var (
	ExternalDNSIngressHostnameSource string
	ExternalDNSGatewayHostnameSource string
	ExternalDNSHostnameAnnotation    string
)

func init() {
	SetExternalDNSAnnotationPrefix(DefaultExternalDNSAnnotationPrefix)
}

// SetExternalDNSAnnotationPrefix sets the prefix (e.g. "external-dns.kubernetes.io") used for
// the external-dns annotations the operator reads and writes. Call it before starting controllers.
func SetExternalDNSAnnotationPrefix(prefix string) {
	ExternalDNSIngressHostnameSource = prefix + "/ingress-hostname-source"
	ExternalDNSGatewayHostnameSource = prefix + "/gateway-hostname-source"
	ExternalDNSHostnameAnnotation = prefix + "/hostname"
}

// ingressPostProcessing
type IngressPostProcessingMode string

const (
	// IngressPostProcessingModeNone leaves the source Ingress unchanged
	IngressPostProcessingModeNone IngressPostProcessingMode = "none"
	// IngressPostProcessingModeDisable removes the ingress class to disable processing
	IngressPostProcessingModeDisable IngressPostProcessingMode = "disable"
	// IngressPostProcessingModeRemove deletes the source Ingress resource
	IngressPostProcessingModeRemove IngressPostProcessingMode = "remove"
	// IngressPostProcessingModeDisableExternalDNS forces external-dns to only read annotations
	IngressPostProcessingModeDisableExternalDNS IngressPostProcessingMode = "disable-external-dns"
	// IngressPostProcessingModeShadowExternalDNS leaves the source Ingress unchanged and hides the
	// generated HTTPRoutes from external-dns, so DNS keeps following the Ingress
	IngressPostProcessingModeShadowExternalDNS IngressPostProcessingMode = "shadow-external-dns"
)

const requeueAfterError = 30 * time.Second
const selfDeletedIngressTTL = 10 * time.Minute

type IngressReconciler struct {
	client.Client
	APIReader           client.Reader
	Scheme              *runtime.Scheme
	Recorder            events.EventRecorder
	GatewayNamespace    string
	GatewayName         string
	GatewayClassName    string
	WatchNamespaces     []string // empty means all namespaces
	IgnoreNamespaces    []string // never translated, even when watched
	GatewaySharding     bool     // spread shared Gateways over <name>, <name>-2, ...
	WildcardListeners   []WildcardListener
	HTTPRedirect        bool // catch-all port 80 listener redirecting to HTTPS
	TrustForwardedProto bool // serve redirected hosts on port 80 to X-Forwarded-Proto: https requests
	KeepSharedGateways  bool // keep shared Gateways without HTTPRoutes (--keep-shared-gateways)
	// GatewayGroups give the Ingresses matching a group one Gateway per label/annotation value (--gateway-group)
	GatewayGroups []GatewayGroup
	// NginxProxyByClass: see HTTPRouteReconciler (--nginx-proxy-by-class)
	NginxProxyByClass                []translator.IngressClassAnnotationsRule
	AllowExternalNameServices        bool // translate Ingresses with ExternalName backends (--external-name-services=allow)
	EnableDeletion                   bool
	HostnameRewriteFrom              string
	HostnameRewriteTo                string
	IngressPostProcessingMode        IngressPostProcessingMode
	GatewayAnnotationFilters         []string
	HTTPRouteAnnotationFilters       []string
	DefaultGatewayAnnotations        map[string]string
	GatewayInfrastructureAnnotations map[string]string
	InfrastructureAnnotationsByClass []translator.IngressClassAnnotationsRule
	// ListenerTLSOptions and ListenerTLSOptionsByClass: see HTTPRouteReconciler.
	ListenerTLSOptions              map[string]string
	ListenerTLSOptionsByClass       []translator.IngressClassAnnotationsRule
	IngressClassFilters             []string
	IngressClassIgnoreFilters       []string
	IngressClassEmpty               string
	UseIngress2Gateway              bool
	Ingress2GatewayProvider         string
	Ingress2GatewayIngressClass     string
	HTTPRouteManager                *utils.HTTPRouteManager
	IngressClassSnippetsFilters     []utils.IngressClassSnippetsFilter
	IngressNameSnippetsFilters      []utils.IngressClassSnippetsFilter
	IngressAnnotationSnippetsAdd    []utils.IngressAnnotationSnippetsRule
	IngressAnnotationSnippetsRemove []utils.IngressAnnotationSnippetsRule
	ClearIngressStatusOnDisable     bool
	ReconcileCache                  map[string]utils.ReconcileCacheEntry
	ReconcileCacheNamespace         string
	ReconcileCacheBaseName          string
	ReconcileCacheShards            int
	ReconcileCachePersist           bool
	ReconcileCacheMaxEntries        int
	SelfDeletedIngresses            map[string]time.Time
	SelfDeletedIngressesMu          sync.Mutex
	reconcileCacheMu                sync.Mutex
	namedPortBackoff                namedPortBackoff
	errorLogMu                      sync.Mutex
	errorLogLast                    map[string]time.Time
}

// getTranslator creates a translator instance with the reconciler's configuration
func (r *IngressReconciler) getTranslator() *translator.Translator {
	gatewayClassName := r.GatewayClassName
	if gatewayClassName == "" {
		gatewayClassName = "nginx"
	}
	return translator.New(translator.Config{
		GatewayNamespace:                 r.GatewayNamespace,
		GatewayName:                      r.GatewayName,
		GatewayClassName:                 gatewayClassName,
		HostnameRewriteFrom:              r.HostnameRewriteFrom,
		HostnameRewriteTo:                r.HostnameRewriteTo,
		DefaultGatewayAnnotations:        r.DefaultGatewayAnnotations,
		GatewayInfrastructureAnnotations: r.GatewayInfrastructureAnnotations,
		InfrastructureAnnotationsByClass: r.InfrastructureAnnotationsByClass,
		GatewayAnnotationFilters:         r.GatewayAnnotationFilters,
		HTTPRouteAnnotationFilters:       r.HTTPRouteAnnotationFilters,
		UseIngress2Gateway:               r.UseIngress2Gateway,
		Ingress2GatewayProvider:          r.Ingress2GatewayProvider,
		Ingress2GatewayIngressClass:      r.Ingress2GatewayIngressClass,
	})
}

func (r *IngressReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	logger.Info("Reconciling Ingress", "namespace", req.Namespace, "name", req.Name)

	// Get the specific Ingress that triggered this reconciliation
	var ingress networkingv1.Ingress
	if err := r.Get(ctx, req.NamespacedName, &ingress); err != nil {
		if apierrors.IsNotFound(err) {
			// Ingress was deleted - this is normal, no error
			logger.V(1).Info("Ingress not found, likely deleted")
			r.namedPortBackoff.reset(req.NamespacedName)
			return ctrl.Result{}, nil
		}
		logger.Error(err, "unable to fetch Ingress")
		return ctrl.Result{RequeueAfter: requeueAfterError}, nil
	}

	if r.shouldSkipIngress(&ingress, logger) {
		return ctrl.Result{}, nil
	}

	// Handle deletion
	if !ingress.DeletionTimestamp.IsZero() {
		r.namedPortBackoff.reset(req.NamespacedName)
		return r.handleDeletion(ctx, &ingress)
	}

	// Add finalizer if deletion is enabled and not already present
	if r.EnableDeletion && !utils.ContainsString(ingress.Finalizers, FinalizerName) {
		ingress.Finalizers = append(ingress.Finalizers, FinalizerName)
		if err := r.Update(ctx, &ingress); err != nil {
			logger.Error(err, "failed to add finalizer")
			return ctrl.Result{RequeueAfter: requeueAfterError}, nil
		}
		logger.V(1).Info("Added finalizer to Ingress")
	}

	// Translate this Ingress to HTTPRoute (Gateway listeners are managed by HTTPRoute controller)
	result, err := r.reconcileIngressToHTTPRoute(ctx, &ingress)
	r.maybeRecordReconcile(&ingress, result, err)
	return result, err
}

func (r *IngressReconciler) shouldSkipIngress(
	ingress *networkingv1.Ingress,
	logger logr.Logger,
) bool {
	if ingress == nil {
		return true
	}

	if ingress.Annotations != nil && ingress.Annotations[IgnoreIngressAnnotation] == fmt.Sprintf("%t", true) {
		logger.Info("Ingress has ignore annotation, skipping reconciliation")
		return true
	}

	if inIgnoredNamespaces(r.IgnoreNamespaces, ingress.Namespace) {
		logger.V(1).Info("Ingress namespace matches --ignore-namespace, skipping reconciliation")
		metrics.IngressReconcileSkipsTotal.WithLabelValues("namespace-ignore", ingress.Namespace, ingress.Name).Inc()
		return true
	}

	if r.matchesIngressClassIgnoreFilter(ingress) {
		ingressClass := r.getIngressClass(ingress)
		logger.V(1).Info("Ingress class matches ignore filter, skipping reconciliation",
			"ingressClass", ingressClass,
			"ignoreFilter", strings.Join(r.IngressClassIgnoreFilters, ","))
		metrics.IngressReconcileSkipsTotal.WithLabelValues("class-ignore", ingress.Namespace, ingress.Name).Inc()
		return true
	}

	if !r.matchesIngressClassFilter(ingress) {
		ingressClass := r.getIngressClass(ingress)
		logger.V(1).Info("Ingress class does not match filter, skipping reconciliation",
			"ingressClass", ingressClass,
			"filter", strings.Join(r.IngressClassFilters, ","))
		metrics.IngressReconcileSkipsTotal.WithLabelValues("class-filter", ingress.Namespace, ingress.Name).Inc()
		return true
	}

	if ingress.Annotations != nil && ingress.Annotations[IngressRemovedAnnotation] == fmt.Sprintf("%t", true) {
		logger.Info("Ingress marked for removal by ingress-doperator, skipping reconciliation",
			"namespace", ingress.Namespace,
			"name", ingress.Name)
		metrics.IngressReconcileSkipsTotal.WithLabelValues("removed", ingress.Namespace, ingress.Name).Inc()
		return true
	}

	if r.getIngressClass(ingress) == DisabledIngressClassName {
		logger.Info("Ingress uses disabled class, skipping reconciliation",
			"namespace", ingress.Namespace,
			"name", ingress.Name)
		metrics.IngressReconcileSkipsTotal.WithLabelValues("disabled-class", ingress.Namespace, ingress.Name).Inc()
		return true
	}

	if r.wasSelfDeleted(ingress) {
		logger.Info("Ingress was deleted by ingress-doperator, skipping reconciliation",
			"namespace", ingress.Namespace,
			"name", ingress.Name)
		metrics.IngressReconcileSkipsTotal.WithLabelValues("self-deleted", ingress.Namespace, ingress.Name).Inc()
		return true
	}

	if r.shouldSkipReconcile(ingress) {
		logger.V(3).Info("Ingress resourceVersion unchanged, skipping reconciliation",
			"namespace", ingress.Namespace,
			"name", ingress.Name,
			"resourceVersion", ingress.ResourceVersion)
		metrics.IngressReconcileSkipsTotal.WithLabelValues("cache", ingress.Namespace, ingress.Name).Inc()
		return true
	}

	return false
}

// reconcileIngressToHTTPRoute translates a single Ingress to HTTPRoute
// Gateway listeners are managed separately by the HTTPRoute controller
func (r *IngressReconciler) reconcileIngressToHTTPRoute(
	ctx context.Context,
	ingress *networkingv1.Ingress,
) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	// Check if this Ingress should be processed
	if !r.shouldIncludeIngressForSynthesis(ingress, logger) {
		logger.V(1).Info("Skipping Ingress synthesis", "namespace", ingress.Namespace, "name", ingress.Name)
		return ctrl.Result{}, nil
	}

	// Skip Ingresses with no hostnames - Gateway API requires explicit hostnames
	if !hasHostnames(ingress) {
		logger.Info("Skipping Ingress with no hostnames - Gateway API requires explicit host rules",
			"namespace", ingress.Namespace, "name", ingress.Name)
		r.recordWarning(ingress, "NoHostnames",
			"Ingress has no hostname rules and cannot be translated to Gateway API. Add spec.rules[].host fields.")
		metrics.IngressReconcileSkipsTotal.WithLabelValues("no-hostnames", ingress.Namespace, ingress.Name).Inc()
		return ctrl.Result{}, nil
	}

	for _, warning := range translator.UnsupportedAnnotationWarnings(ingress) {
		logger.Info("Ingress annotation is not translated", "warning", warning,
			"namespace", ingress.Namespace, "name", ingress.Name)
		r.recordWarning(ingress, "UnsupportedAnnotation", warning)
	}

	// Handle source Ingress post-processing mode
	effectiveMode := resolveIngressPostProcessingMode(r.IngressPostProcessingMode, ingress)

	// Get translator
	trans := r.getTranslator()

	// Canary Ingresses do not produce their own HTTPRoute; their backend is folded
	// into the primary Ingress's HTTPRoute. Reconcile the primary sibling instead.
	if translator.IsCanary(ingress) {
		return r.reconcileCanaryPrimaries(ctx, ingress)
	}

	gatewayName, groupRetry := r.resolveGatewayName(ctx, ingress)

	// Override gateway name in translator config
	transConfig := trans.Config
	transConfig.GatewayName = gatewayName
	singleTrans := translator.New(transConfig)

	if skipped, err := r.skipForExternalNameBackends(ctx, ingress); err != nil || skipped {
		return skippedResult(err, externalNameRetryInterval)
	}
	basicAuthFilter, skipped, err := r.prepareBasicAuth(ctx, ingress)
	if err != nil || skipped {
		return skippedResult(err, basicAuthRetryInterval)
	}

	// Translate to HTTPRoutes (we no longer create Gateway here)
	routes, unresolvedPorts := r.translateIngressRoutes(ctx, ingress, singleTrans)
	ingressKey := types.NamespacedName{Namespace: ingress.Namespace, Name: ingress.Name}
	if len(unresolvedPorts) > 0 {
		// Existing HTTPRoutes keep their last correct ports. Requeueing keeps the Ingress out of the
		// reconcile cache; retries back off from 1s to 30s, and the Service watch triggers one as
		// soon as the Service changes.
		logger.Info("Not updating HTTPRoutes: named Service ports cannot be resolved",
			"namespace", ingress.Namespace, "name", ingress.Name, "ports", unresolvedPorts)
		r.recordWarning(ingress, "NamedPortUnresolved", fmt.Sprintf(
			"named Service ports %s could not be resolved (Service or port missing); "+
				"the HTTPRoutes are not created or updated until they are",
			strings.Join(unresolvedPorts, ", ")))
		return ctrl.Result{RequeueAfter: r.namedPortBackoff.next(ingressKey)}, nil
	}
	r.namedPortBackoff.reset(ingressKey)
	requireBasicAuth(routes, basicAuthFilter)
	shadowExternalDNSIfRequested(routes, effectiveMode)

	gatewayName, err = r.applyGatewaySharding(ctx, ingress, gatewayName, routes)
	if err != nil {
		logger.Error(err, "failed to select Gateway shard")
		return ctrl.Result{}, err
	}

	// Split HTTPRoutes that exceed the Gateway API limit on rules
	var httpRoutes []*gatewayv1.HTTPRoute
	for _, route := range routes {
		httpRoutes = append(httpRoutes, r.HTTPRouteManager.SplitHTTPRouteIfNeeded(route)...)
	}

	if skipped, err := r.skipForFullGateway(ctx, gatewayName, ingress, httpRoutes); err != nil || skipped {
		return skippedResult(err, requeueAfterError)
	}

	// Apply all HTTPRoute(s) with proper cleanup of obsolete split routes
	metricRecorder := func(operation, namespace, name string) {
		metrics.HTTPRouteResourcesTotal.WithLabelValues(operation, namespace, name).Inc()
	}
	if err := r.HTTPRouteManager.ApplyHTTPRoutes(ctx, ingress, httpRoutes, metricRecorder); err != nil {
		logger.Error(err, "failed to apply HTTPRoutes")
		r.logErrorRateLimited(err, "apply-httproutes", "failed to apply HTTPRoutes")
		return ctrl.Result{}, err
	}

	logger.V(1).Info("HTTPRoutes applied successfully", "namespace", ingress.Namespace, "count", len(httpRoutes))

	if err := r.reconcileBackendTLSPolicies(ctx, ingress); err != nil {
		logger.Error(err, "failed to reconcile BackendTLSPolicies")
		return ctrl.Result{}, err
	}
	r.warnBackendTLSSettings(ingress)

	// Ensure Gateway listeners are updated from this Ingress change before post-processing
	listenerReconciler := r.newGatewayListenerReconciler()

	gateway, canManageGateway, gatewayExists, err := r.ensureGatewayForListenerUpdate(ctx, gatewayName, ingress)
	if err != nil {
		logger.Error(err, "failed to ensure Gateway for listener update")
		return ctrl.Result{}, err
	}
	if !canManageGateway {
		logger.Info("Skipping Gateway listener update - Gateway is not managed by us",
			"namespace", r.GatewayNamespace,
			"name", gatewayName)
		return ctrl.Result{}, nil
	}

	// Ensure ReferenceGrant exists before updating Gateway listeners (cross-namespace secrets)
	for _, route := range httpRoutes {
		if route.Namespace != r.GatewayNamespace {
			if err := listenerReconciler.ensureReferenceGrant(ctx, route); err != nil {
				logger.Error(err, "failed to ensure ReferenceGrant for HTTPRoute",
					"namespace", route.Namespace,
					"name", route.Name)
			}
		}
	}

	if result, err := r.writeGatewayListeners(ctx, gateway, gatewayExists, ingress, httpRoutes); err != nil ||
		!result.IsZero() {
		return result, err
	}

	// Handle post-processing based on mode
	switch effectiveMode {
	case IngressPostProcessingModeRemove:
		if err := r.removeIngress(ctx, ingress); err != nil {
			logger.Error(err, "failed to remove source Ingress")
			return ctrl.Result{}, err
		}
		logger.Info("Removed source Ingress", "namespace", ingress.Namespace, "name", ingress.Name)
	case IngressPostProcessingModeDisable:
		if err := r.disableIngress(ctx, ingress); err != nil {
			logger.Error(err, "failed to disable source Ingress")
			return ctrl.Result{}, err
		}
		logger.Info("Disabled source Ingress", "namespace", ingress.Namespace, "name", ingress.Name)
	case IngressPostProcessingModeDisableExternalDNS:
		// External-DNS disabling is now handled by HTTPRouteReconciler after Gateway is updated
		// This ensures the Gateway has the listener ready before external-dns processing stops
		logger.V(1).Info("External-DNS will be disabled by HTTPRouteReconciler after Gateway update")
	case IngressPostProcessingModeNone, IngressPostProcessingModeShadowExternalDNS:
		// Do nothing
	}

	r.recordNormal(ingress, "ReconcileSuccess", "Ingress reconciled to HTTPRoute successfully")
	if groupRetry {
		return ctrl.Result{RequeueAfter: gatewayGroupRetryInterval}, nil
	}
	return ctrl.Result{}, nil
}

// skippedResult is the reconcile result for an Ingress a guard did not translate: the guard's error,
// or a retry after retryAfter.
// shadowExternalDNSIfRequested applies ShadowExternalDNS to the routes in the shadow-external-dns mode.
func shadowExternalDNSIfRequested(routes []*gatewayv1.HTTPRoute, mode IngressPostProcessingMode) {
	if mode != IngressPostProcessingModeShadowExternalDNS {
		return
	}
	for _, route := range routes {
		ShadowExternalDNS(route)
	}
}

func skippedResult(err error, retryAfter time.Duration) (ctrl.Result, error) {
	if err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: retryAfter}, nil
}

// translateIngressRoutes translates the Ingress, with its canary siblings folded in, into the
// HTTPRoutes it needs before sharding and splitting: one per group of hosts with identical paths
// (see TranslateToHTTPRoutesWithCanaries), plus the plain HTTP routes of --http-redirect. Named
// Service ports are resolved per path before translating, so paths using the same Service on
// different named ports keep their own port. If any cannot be resolved (Service or port missing),
// nothing is translated and unresolvedPorts lists them as "service:port".
func (r *IngressReconciler) translateIngressRoutes(
	ctx context.Context,
	ingress *networkingv1.Ingress,
	trans *translator.Translator,
) (routes []*gatewayv1.HTTPRoute, unresolvedPorts []string) {
	canaries := r.findCanarySiblings(ctx, ingress)
	resolvedCanaries := make([]*networkingv1.Ingress, 0, len(canaries))
	for _, canary := range canaries {
		resolvedCanary, unresolved := r.HTTPRouteManager.WithResolvedNamedPorts(ctx, canary)
		resolvedCanaries = append(resolvedCanaries, resolvedCanary)
		unresolvedPorts = append(unresolvedPorts, unresolved...)
	}
	resolved, unresolved := r.HTTPRouteManager.WithResolvedNamedPorts(ctx, ingress)
	unresolvedPorts = append(unresolvedPorts, unresolved...)
	if len(unresolvedPorts) > 0 {
		return nil, unresolvedPorts
	}

	translated := trans.TranslateToHTTPRoutesWithCanaries(resolved, resolvedCanaries)
	routes = make([]*gatewayv1.HTTPRoute, 0, len(translated))
	for _, httpRoute := range translated {
		setHTTPRouteOwnerReference(httpRoute, ingress)

		// Apply extension refs (snippets, auth, headers)
		r.applyHTTPRouteExtensionRefs(ctx, ingress, httpRoute)
		applyWildcardSectionNames(httpRoute, r.WildcardListeners)
		routes = append(routes, r.withForwardedProtoFilter(ctx, ingress, r.httpListenerRoutes(ingress, trans, httpRoute))...)
	}
	return routes, unresolvedPorts
}

// listSiblingIngresses returns the Ingresses in the same namespace as the given Ingress.
func (r *IngressReconciler) listSiblingIngresses(
	ctx context.Context,
	namespace string,
) ([]networkingv1.Ingress, error) {
	list := &networkingv1.IngressList{}
	if err := r.List(ctx, list, client.InNamespace(namespace)); err != nil {
		return nil, err
	}
	return list.Items, nil
}

// findCanarySiblings returns active canary Ingresses that share a host+path with the
// primary Ingress. Canaries being deleted are excluded so their backends are dropped.
func (r *IngressReconciler) findCanarySiblings(
	ctx context.Context,
	primary *networkingv1.Ingress,
) []*networkingv1.Ingress {
	siblings, err := r.listSiblingIngresses(ctx, primary.Namespace)
	if err != nil {
		log.FromContext(ctx).Error(err, "failed to list Ingresses for canary lookup",
			"namespace", primary.Namespace)
		return nil
	}
	var canaries []*networkingv1.Ingress
	for i := range siblings {
		sibling := &siblings[i]
		if sibling.Name == primary.Name || !translator.IsCanary(sibling) {
			continue
		}
		if !sibling.DeletionTimestamp.IsZero() {
			continue
		}
		if r.matchesIngressClassIgnoreFilter(sibling) || !r.matchesIngressClassFilter(sibling) {
			continue
		}
		// ingress-nginx only merges a canary with a primary of the same ingress class.
		if r.getIngressClass(sibling) != r.getIngressClass(primary) {
			continue
		}
		if sharesHostPath(primary, sibling) {
			canaries = append(canaries, sibling)
		}
	}
	return canaries
}

// reconcileCanaryPrimaries reconciles the primary Ingresses that a canary contributes
// to, so their HTTPRoutes are (re)built with the canary's backend folded in.
func (r *IngressReconciler) reconcileCanaryPrimaries(
	ctx context.Context,
	canary *networkingv1.Ingress,
) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	siblings, err := r.listSiblingIngresses(ctx, canary.Namespace)
	if err != nil {
		logger.Error(err, "failed to list Ingresses for canary primary lookup",
			"namespace", canary.Namespace)
		return ctrl.Result{RequeueAfter: requeueAfterError}, nil
	}
	for i := range siblings {
		primary := &siblings[i]
		if primary.Name == canary.Name || translator.IsCanary(primary) {
			continue
		}
		if !primary.DeletionTimestamp.IsZero() {
			continue
		}
		// Match ingress-nginx: canary and primary must share the same ingress class.
		if r.getIngressClass(primary) != r.getIngressClass(canary) {
			continue
		}
		if !sharesHostPath(primary, canary) {
			continue
		}
		if _, err := r.reconcileIngressToHTTPRoute(ctx, primary); err != nil {
			logger.Error(err, "failed to reconcile primary Ingress for canary",
				"primary", primary.Name, "canary", canary.Name)
			return ctrl.Result{}, err
		}
	}
	return ctrl.Result{}, nil
}

// sharesHostPath reports whether two Ingresses serve at least one identical host+path,
// which is how ingress-nginx associates a canary Ingress with its primary.
func sharesHostPath(a, b *networkingv1.Ingress) bool {
	paths := make(map[string]struct{})
	for _, rule := range a.Spec.Rules {
		if rule.HTTP == nil {
			continue
		}
		for _, path := range rule.HTTP.Paths {
			paths[rule.Host+"\x00"+path.Path] = struct{}{}
		}
	}
	for _, rule := range b.Spec.Rules {
		if rule.HTTP == nil {
			continue
		}
		for _, path := range rule.HTTP.Paths {
			if _, ok := paths[rule.Host+"\x00"+path.Path]; ok {
				return true
			}
		}
	}
	return false
}

// detectSnippetConflicts resolves cross-Ingress conflicts for the snippets generated from
// nginx annotations. Multiple Ingresses can serve the same (transformed) hostname and thus
// share a single nginx server block. Server-scoped directives (e.g. ssl_ciphers) would
// duplicate in that block, so the oldest Ingress owning such a directive on a shared host
// wins and the rest suppress it. Overlapping host+path pairs get a warning only, since
// NGINX Gateway Fabric already applies older-route-wins resolution. Scope is same-namespace.
func (r *IngressReconciler) detectSnippetConflicts(
	ctx context.Context,
	ingress *networkingv1.Ingress,
) map[string]struct{} {
	suppress := make(map[string]struct{})
	if ingress == nil || len(ingress.Annotations) == 0 {
		return suppress
	}
	siblings, err := r.listSiblingIngresses(ctx, ingress.Namespace)
	if err != nil {
		log.FromContext(ctx).Error(err, "failed to list Ingresses for snippet conflict detection",
			"namespace", ingress.Namespace)
		return suppress
	}
	trans := r.getTranslator()
	myHosts := transformedHostSet(trans, ingress)
	if len(myHosts) == 0 {
		return suppress
	}
	myHostPaths := transformedHostPathSet(trans, ingress)

	for i := range siblings {
		sibling := &siblings[i]
		if !r.isConflictCandidate(sibling, ingress) {
			continue
		}
		if !sharesAnyHost(myHosts, trans, sibling) {
			continue
		}
		r.suppressServerOnlyConflicts(ingress, sibling, suppress)
		if overlap := firstSharedHostPath(myHostPaths, trans, sibling); overlap != "" {
			r.recordWarning(ingress, "HostPathOverlap",
				fmt.Sprintf("host+path %q is also served by older Ingress %s/%s; "+
					"NGINX Gateway Fabric older-route-wins resolution applies",
					overlap, sibling.Namespace, sibling.Name))
		}
	}
	return suppress
}

// isConflictCandidate reports whether sibling is an older, active, in-scope Ingress that
// can win a conflict against the given Ingress.
func (r *IngressReconciler) isConflictCandidate(sibling, ingress *networkingv1.Ingress) bool {
	if sibling.Name == ingress.Name || translator.IsCanary(sibling) {
		return false
	}
	if !sibling.DeletionTimestamp.IsZero() {
		return false
	}
	if r.matchesIngressClassIgnoreFilter(sibling) || !r.matchesIngressClassFilter(sibling) {
		return false
	}
	return isOlderIngress(sibling, ingress)
}

// suppressServerOnlyConflicts records suppression + a warning for each server-scoped nginx
// directive that both Ingresses declare, letting the older sibling own it.
func (r *IngressReconciler) suppressServerOnlyConflicts(
	ingress, sibling *networkingv1.Ingress,
	suppress map[string]struct{},
) {
	for _, key := range utils.ServerOnlySnippetAnnotationKeys() {
		if _, mine := ingress.Annotations[key]; !mine {
			continue
		}
		if _, theirs := sibling.Annotations[key]; !theirs {
			continue
		}
		suffix, ok := utils.ServerOnlySnippetSuffix(key)
		if !ok {
			continue
		}
		if _, already := suppress[suffix]; already {
			continue
		}
		suppress[suffix] = struct{}{}
		r.recordWarning(ingress, "SnippetsDirectiveOverridden",
			fmt.Sprintf("nginx annotation %s on a shared host is owned by older Ingress %s/%s; "+
				"ignoring here to avoid duplicate server directives", key, sibling.Namespace, sibling.Name))
	}
}

// isOlderIngress reports whether a should win over b (older creationTimestamp, name tiebreak).
func isOlderIngress(a, b *networkingv1.Ingress) bool {
	at := a.CreationTimestamp.Time
	bt := b.CreationTimestamp.Time
	if at.Equal(bt) {
		return a.Name < b.Name
	}
	return at.Before(bt)
}

// transformedHostSet returns the set of transformed hostnames served by the Ingress.
func transformedHostSet(trans *translator.Translator, ingress *networkingv1.Ingress) map[string]struct{} {
	hosts := make(map[string]struct{})
	for _, rule := range ingress.Spec.Rules {
		if rule.Host == "" {
			continue
		}
		hosts[trans.TransformHostname(rule.Host)] = struct{}{}
	}
	return hosts
}

// transformedHostPathSet returns the set of transformed host+path pairs served by the Ingress,
// keyed as "<transformedHost>\x00<path>".
func transformedHostPathSet(trans *translator.Translator, ingress *networkingv1.Ingress) map[string]struct{} {
	pairs := make(map[string]struct{})
	for _, rule := range ingress.Spec.Rules {
		if rule.Host == "" || rule.HTTP == nil {
			continue
		}
		host := trans.TransformHostname(rule.Host)
		for _, path := range rule.HTTP.Paths {
			pairs[host+"\x00"+path.Path] = struct{}{}
		}
	}
	return pairs
}

// sharesAnyHost reports whether the Ingress serves any transformed hostname in hosts.
func sharesAnyHost(hosts map[string]struct{}, trans *translator.Translator, ingress *networkingv1.Ingress) bool {
	for _, rule := range ingress.Spec.Rules {
		if rule.Host == "" {
			continue
		}
		if _, ok := hosts[trans.TransformHostname(rule.Host)]; ok {
			return true
		}
	}
	return false
}

// firstSharedHostPath returns a human-readable "host path" for the first transformed host+path
// the Ingress shares with pairs, or "" if none overlap.
func firstSharedHostPath(
	pairs map[string]struct{},
	trans *translator.Translator,
	ingress *networkingv1.Ingress,
) string {
	for _, rule := range ingress.Spec.Rules {
		if rule.Host == "" || rule.HTTP == nil {
			continue
		}
		host := trans.TransformHostname(rule.Host)
		for _, path := range rule.HTTP.Paths {
			if _, ok := pairs[host+"\x00"+path.Path]; ok {
				return host + " " + path.Path
			}
		}
	}
	return ""
}

// newGatewayListenerReconciler returns an HTTPRouteReconciler sharing this reconciler's Gateway
// settings, used to create and update Gateway listeners directly from Ingress reconciles.
func (r *IngressReconciler) newGatewayListenerReconciler() *HTTPRouteReconciler {
	return &HTTPRouteReconciler{
		Client:                           r.Client,
		GatewayNamespace:                 r.GatewayNamespace,
		GatewayClassName:                 r.GatewayClassName,
		HostnameRewriteFrom:              r.HostnameRewriteFrom,
		HostnameRewriteTo:                r.HostnameRewriteTo,
		DefaultGatewayAnnotations:        r.DefaultGatewayAnnotations,
		GatewayInfrastructureAnnotations: r.GatewayInfrastructureAnnotations,
		InfrastructureAnnotationsByClass: r.InfrastructureAnnotationsByClass,
		IngressClassEmpty:                r.IngressClassEmpty,
		WildcardListeners:                r.WildcardListeners,
		HTTPRedirect:                     r.HTTPRedirect,
		ListenerTLSOptions:               r.ListenerTLSOptions,
		ListenerTLSOptionsByClass:        r.ListenerTLSOptionsByClass,
		KeepSharedGateways:               r.KeepSharedGateways,
		GatewayGroups:                    r.GatewayGroups,
		NginxProxyByClass:                r.NginxProxyByClass,
	}
}

// writeGatewayListeners merges the listeners for httpRoutes into gateway and creates or updates
// the Gateway. Hostnames left out at the listener limit are reported as a warning event on the
// Ingress.
func (r *IngressReconciler) writeGatewayListeners(
	ctx context.Context,
	gateway *gatewayv1.Gateway,
	gatewayExists bool,
	ingress *networkingv1.Ingress,
	httpRoutes []*gatewayv1.HTTPRoute,
) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	listenerReconciler := r.newGatewayListenerReconciler()

	updated := listenerReconciler.applyConfiguredGatewayAnnotations(ctx, gateway, ingress)
	var dropped []string
	for _, route := range httpRoutes {
		routeUpdated, routeDropped := listenerReconciler.updateGatewayListeners(ctx, gateway, route, ingress)
		if routeUpdated {
			updated = true
		}
		dropped = append(dropped, routeDropped...)
	}
	if len(dropped) > 0 {
		r.recordWarning(ingress, "GatewayListenerLimit",
			fmt.Sprintf("Gateway %s/%s has reached the limit of %d listeners; no listener for: %s. "+
				"Enable --gateway-sharding or move Ingresses to other Gateways.",
				gateway.Namespace, gateway.Name, MaxGatewayListeners, strings.Join(dropped, ", ")))
	}
	if updated {
		if gatewayExists {
			if err := r.Update(ctx, gateway); err != nil {
				logger.Error(err, "failed to update Gateway after listener changes")
				return ctrl.Result{}, err
			}
			metrics.GatewayResourcesTotal.WithLabelValues("update", gateway.Namespace, gateway.Name).Inc()
		} else if len(gateway.Spec.Listeners) > 0 {
			if err := r.Create(ctx, gateway); err != nil {
				if apierrors.IsAlreadyExists(err) {
					return ctrl.Result{RequeueAfter: requeueAfterError}, nil
				}
				logger.Error(err, "failed to create Gateway after listener changes")
				return ctrl.Result{}, err
			}
			metrics.GatewayResourcesTotal.WithLabelValues("create", gateway.Namespace, gateway.Name).Inc()
		}
		logger.Info("Updated Gateway listeners from Ingress", "gateway", gateway.Name)
	}
	if gatewayExists || len(gateway.Spec.Listeners) > 0 {
		if err := listenerReconciler.syncGatewayCompanions(ctx, gateway); err != nil {
			logger.Error(err, "failed to sync ReferenceGrants and redirect HTTPRoute of Gateway")
		}
	}
	return ctrl.Result{}, nil
}

func (r *IngressReconciler) ensureGatewayForListenerUpdate(
	ctx context.Context,
	gatewayName string,
	ingress *networkingv1.Ingress,
) (*gatewayv1.Gateway, bool, bool, error) {
	gatewayNN := types.NamespacedName{
		Namespace: r.GatewayNamespace,
		Name:      gatewayName,
	}
	gateway := &gatewayv1.Gateway{}
	if err := r.Get(ctx, gatewayNN, gateway); err != nil {
		if !apierrors.IsNotFound(err) {
			return nil, false, false, err
		}
		// Return a new Gateway object without creating it yet
		gateway = r.newGatewayListenerReconciler().createInitialGateway(ctx, gatewayName, ingress)
		return gateway, true, false, nil
	}

	canManage, err := utils.CanUpdateResource(ctx, r.Client, gateway, gatewayNN)
	if err != nil {
		return nil, false, true, err
	}
	if !canManage {
		return gateway, false, true, nil
	}
	return gateway, true, true, nil
}

func (r *IngressReconciler) shouldIncludeIngressForSynthesis(
	ingress *networkingv1.Ingress,
	logger logr.Logger,
) bool {
	if ingress == nil {
		return false
	}

	if ingress.Annotations != nil && ingress.Annotations[IgnoreIngressAnnotation] == fmt.Sprintf("%t", true) {
		logger.V(1).Info("Ingress has ignore annotation, skipping synthesis",
			"namespace", ingress.Namespace,
			"name", ingress.Name)
		return false
	}

	if r.matchesIngressClassIgnoreFilter(ingress) {
		ingressClass := r.getIngressClass(ingress)
		logger.V(1).Info("Ingress class matches ignore filter, skipping synthesis",
			"ingressClass", ingressClass,
			"ignoreFilter", strings.Join(r.IngressClassIgnoreFilters, ","))
		metrics.IngressReconcileSkipsTotal.WithLabelValues("class-ignore", ingress.Namespace, ingress.Name).Inc()
		return false
	}

	if !r.matchesIngressClassFilter(ingress) {
		ingressClass := r.getIngressClass(ingress)
		logger.V(1).Info("Ingress class does not match filter, skipping synthesis",
			"ingressClass", ingressClass,
			"filter", strings.Join(r.IngressClassFilters, ","))
		metrics.IngressReconcileSkipsTotal.WithLabelValues("class-filter", ingress.Namespace, ingress.Name).Inc()
		return false
	}

	if ingress.Annotations != nil && ingress.Annotations[IngressRemovedAnnotation] == fmt.Sprintf("%t", true) {
		logger.V(1).Info("Ingress marked for removal by ingress-doperator, skipping synthesis",
			"namespace", ingress.Namespace,
			"name", ingress.Name)
		metrics.IngressReconcileSkipsTotal.WithLabelValues("removed", ingress.Namespace, ingress.Name).Inc()
		return false
	}

	if r.getIngressClass(ingress) == DisabledIngressClassName {
		logger.V(1).Info("Ingress uses disabled class, skipping synthesis",
			"namespace", ingress.Namespace,
			"name", ingress.Name)
		metrics.IngressReconcileSkipsTotal.WithLabelValues("disabled-class", ingress.Namespace, ingress.Name).Inc()
		return false
	}

	if r.wasSelfDeleted(ingress) {
		logger.V(1).Info("Ingress was deleted by ingress-doperator, skipping synthesis",
			"namespace", ingress.Namespace,
			"name", ingress.Name)
		metrics.IngressReconcileSkipsTotal.WithLabelValues("self-deleted", ingress.Namespace, ingress.Name).Inc()
		return false
	}

	return true
}

// resolveIngressPostProcessingMode returns the post-processing mode for one Ingress: its
// IngressDisabledAnnotation overrides the globally configured mode, then its
// ShadowExternalDNSAnnotation does. The disabled marker wins so an Ingress that was already cut
// over is not silently flipped back; that takes the reenabler with --restore-external-dns.
func resolveIngressPostProcessingMode(
	global IngressPostProcessingMode,
	ingress *networkingv1.Ingress,
) IngressPostProcessingMode {
	if ingress == nil || ingress.Annotations == nil {
		return global
	}
	switch ingress.Annotations[IngressDisabledAnnotation] {
	case IngressDisabledReasonNormal:
		return IngressPostProcessingModeDisable
	case IngressDisabledReasonExternalDNS:
		return IngressPostProcessingModeDisableExternalDNS
	}
	if ingress.Annotations[ShadowExternalDNSAnnotation] == annotationTrue {
		return IngressPostProcessingModeShadowExternalDNS
	}
	return global
}

func (r *IngressReconciler) applyHTTPRouteExtensionRefs(
	ctx context.Context,
	ingress *networkingv1.Ingress,
	httpRoute *gatewayv1.HTTPRoute,
) {
	logger := log.FromContext(ctx)
	if ingress == nil || httpRoute == nil {
		return
	}

	r.applyAnnotationExtensionRefs(
		ctx,
		ingress,
		httpRoute,
		HTTPRouteAuthenticationAnnotation,
		utils.AuthenticationFilterKind,
		"AuthenticationFilter",
	)
	r.applyAnnotationExtensionRefs(
		ctx,
		ingress,
		httpRoute,
		HTTPRouteRequestHeaderAnnotation,
		utils.RequestHeaderModifierFilterKind,
		"RequestHeaderModifierFilter",
	)
	r.applySnippetsFilters(ctx, ingress, httpRoute, logger)
}

func (r *IngressReconciler) applyAnnotationExtensionRefs(
	ctx context.Context,
	ingress *networkingv1.Ingress,
	httpRoute *gatewayv1.HTTPRoute,
	annotation string,
	kind string,
	logName string,
) {
	logger := log.FromContext(ctx)
	names := utils.ParseCommaSeparatedAnnotation(ingress.Annotations, annotation)
	if len(names) == 0 {
		return
	}

	available := make([]string, 0, len(names))
	for _, name := range names {
		ok, err := utils.EnsureExtensionResource(
			ctx,
			r.Client,
			kind,
			name,
			r.GatewayNamespace,
			ingress.Namespace,
			ingress.Namespace,
			ingress.Name,
			nil,
		)
		if err != nil {
			logger.Error(err, "failed to apply extension resource copy",
				"kind", logName,
				"name", name,
				"namespace", ingress.Namespace)
			continue
		}
		if ok {
			available = append(available, name)
		}
	}

	if len(available) > 0 {
		utils.AddExtensionRefFilters(httpRoute, utils.NginxGatewayGroup, kind, available)
	}
}

func (r *IngressReconciler) applySnippetsFilters(
	ctx context.Context,
	ingress *networkingv1.Ingress,
	httpRoute *gatewayv1.HTTPRoute,
	logger logr.Logger,
) {
	snippetsOrder := make([]string, 0)
	snippetsSet := make(map[string]struct{})
	addSnippet := func(name string) {
		if name == "" {
			return
		}
		if _, ok := snippetsSet[name]; ok {
			return
		}
		snippetsSet[name] = struct{}{}
		snippetsOrder = append(snippetsOrder, name)
	}

	ingressClass := r.getIngressClass(ingress)
	for _, mapping := range r.IngressClassSnippetsFilters {
		if mapping.Pattern == "" {
			continue
		}
		matched, err := translator.MatchClassPattern(mapping.Pattern, ingressClass)
		if err != nil {
			logger.Error(err, "invalid ingress class pattern for snippets filter", "pattern", mapping.Pattern)
			continue
		}
		if matched {
			addSnippet(mapping.Name)
		}
	}
	for _, mapping := range r.IngressNameSnippetsFilters {
		if mapping.Pattern == "" {
			continue
		}
		matched, err := filepath.Match(mapping.Pattern, ingress.Name)
		if err != nil {
			logger.Error(err, "invalid ingress name pattern for snippets filter", "pattern", mapping.Pattern)
			continue
		}
		if matched {
			addSnippet(mapping.Name)
		}
	}
	for _, name := range utils.ParseCommaSeparatedAnnotation(ingress.Annotations, HTTPRouteSnippetsFilterAnnotation) {
		addSnippet(name)
	}
	for _, name := range utils.MatchIngressAnnotationSnippetsRules(
		ingress.Annotations,
		r.IngressAnnotationSnippetsAdd,
	) {
		addSnippet(name)
	}

	removeSet := make(map[string]struct{})
	for _, name := range utils.MatchIngressAnnotationSnippetsRules(
		ingress.Annotations,
		r.IngressAnnotationSnippetsRemove,
	) {
		removeSet[name] = struct{}{}
	}
	if len(removeSet) > 0 && len(snippetsOrder) > 0 {
		filtered := make([]string, 0, len(snippetsOrder))
		for _, name := range snippetsOrder {
			if _, ok := removeSet[name]; ok {
				delete(snippetsSet, name)
				continue
			}
			filtered = append(filtered, name)
		}
		snippetsOrder = filtered
	}

	for _, name := range snippetsOrder {
		ok, err := utils.EnsureSnippetsFilterCopyForHTTPRoute(
			ctx,
			r.Client,
			r.Scheme,
			r.GatewayNamespace,
			httpRoute.Namespace,
			ingress.Namespace,
			ingress.Name,
			name,
			httpRoute.Name,
		)
		if err != nil {
			logger.Error(err, "failed to apply SnippetsFilter copy", "name", name, "namespace", ingress.Namespace)
			r.recordWarning(ingress, "SnippetsFilterCopyFailed",
				fmt.Sprintf("failed to copy SnippetsFilter %s from %s", name, r.GatewayNamespace))
			continue
		}
		if ok {
			utils.AddExtensionRefFilterAfterExistingKind(httpRoute, utils.NginxGatewayGroup, utils.SnippetsFilterKind, name)
		} else {
			logger.Info("SnippetsFilter not found, skipping", "name", name, "sourceNamespace", r.GatewayNamespace)
			r.recordWarning(ingress, "SnippetsFilterNotFound",
				fmt.Sprintf("SnippetsFilter %s not found in namespace %s", name, r.GatewayNamespace))
		}
	}

	if ingress.Annotations != nil {
		for _, fullKey := range utils.NginxIngressSnippetWarningAnnotations(ingress.Annotations) {
			logger.Info("Ignoring nginx ingress annotation; use ingress-doperator.fiction.si/httproute-snippets-filter instead",
				"annotation", fullKey,
				"namespace", ingress.Namespace,
				"name", ingress.Name)
		}
	}
	authInputs := r.buildAuthInputs(ctx, ingress)
	suppress := r.detectSnippetConflicts(ctx, ingress)
	snippets, warnings, ok := utils.BuildNginxIngressSnippets(ingress.Annotations, authInputs, suppress)
	if !ok {
		return
	}
	for _, warning := range warnings {
		logger.Info("nginx ingress annotation warning",
			"warning", warning,
			"namespace", ingress.Namespace,
			"name", ingress.Name)
		r.recordWarning(ingress, "SnippetAnnotationWarning", warning)
	}
	filterName := utils.AutomaticSnippetsFilterName(ingress.Name)
	var owner client.Object = ingress
	if r.IngressPostProcessingMode == IngressPostProcessingModeRemove {
		owner = nil
	}
	ready, err := utils.EnsureSnippetsFilterForIngress(
		ctx,
		r.Client,
		r.Scheme,
		httpRoute,
		owner,
		ingress.Namespace,
		ingress.Name,
		filterName,
		snippets,
	)
	if err != nil {
		logger.Error(err, "failed to apply annotation SnippetsFilter", "name", filterName, "namespace", httpRoute.Namespace)
		r.recordWarning(ingress, "AnnotationSnippetsFilterFailed",
			fmt.Sprintf("failed to apply annotation SnippetsFilter %s", filterName))
		return
	}
	if ready {
		utils.AddExtensionRefFilterAfterExistingKind(httpRoute, utils.NginxGatewayGroup, utils.SnippetsFilterKind, filterName)
	}
}

// reader returns an uncached reader for objects we deliberately do not cache
// cluster-wide (e.g. ConfigMaps). Falls back to the cached client when unset.
func (r *IngressReconciler) reader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

// buildAuthInputs assembles inputs for external-auth (auth_request) emulation:
// a stable per-Ingress identifier for naming generated NGINX objects, and the
// headers resolved from the auth-proxy-set-headers ConfigMap (if referenced).
func (r *IngressReconciler) buildAuthInputs(
	ctx context.Context,
	ingress *networkingv1.Ingress,
) utils.AuthInputs {
	inputs := utils.AuthInputs{
		Identifier:          utils.AuthIdentifier(ingress.Namespace, ingress.Name),
		DNSResolver:         r.AllowExternalNameServices,
		TrustForwardedProto: r.TrustForwardedProto,
	}
	if ingress.Annotations == nil {
		return inputs
	}
	cmName := strings.TrimSpace(ingress.Annotations[AuthProxySetHeadersAnnotation])
	if cmName == "" {
		return inputs
	}

	logger := log.FromContext(ctx)
	reader := r.reader()
	configMap := &corev1.ConfigMap{}
	key := types.NamespacedName{Namespace: ingress.Namespace, Name: cmName}
	if err := reader.Get(ctx, key, configMap); err != nil {
		if apierrors.IsNotFound(err) {
			logger.Info("auth-proxy-set-headers ConfigMap not found, skipping",
				"namespace", ingress.Namespace, "name", cmName)
			r.recordWarning(ingress, "AuthProxyConfigMapNotFound",
				fmt.Sprintf("auth-proxy-set-headers ConfigMap %s/%s not found", ingress.Namespace, cmName))
		} else {
			logger.Error(err, "failed to read auth-proxy-set-headers ConfigMap",
				"namespace", ingress.Namespace, "name", cmName)
		}
		return inputs
	}
	inputs.ProxySetHeaders = configMap.Data
	return inputs
}

func (r *IngressReconciler) handleDeletion(ctx context.Context, ingress *networkingv1.Ingress) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	logger.V(1).Info("Handling Ingress deletion", "namespace", ingress.Namespace, "name", ingress.Name)

	if r.shouldSkipDeletionCleanup(ctx, ingress, logger) {
		return ctrl.Result{}, nil
	}

	// A canary Ingress owns no HTTPRoute of its own; rebuild the primaries it fed so
	// its backend is removed, then release the finalizer.
	if translator.IsCanary(ingress) {
		if _, err := r.reconcileCanaryPrimaries(ctx, ingress); err != nil {
			return ctrl.Result{}, err
		}
		return r.finalizeDeletion(ctx, ingress)
	}

	if !r.EnableDeletion {
		logger.V(1).Info("Deletion disabled - HTTPRoute and Gateway will not be deleted")
		return r.finalizeDeletion(ctx, ingress)
	}

	if err := r.deleteManagedHTTPRoutes(ctx, ingress, logger); err != nil {
		return ctrl.Result{}, err
	}
	// The Ingress is being deleted, so it no longer counts towards any BackendTLSPolicy.
	if err := r.reconcileBackendTLSPolicies(ctx, ingress); err != nil {
		return ctrl.Result{}, err
	}

	return r.finalizeDeletion(ctx, ingress)
}

func (r *IngressReconciler) shouldSkipDeletionCleanup(
	ctx context.Context,
	ingress *networkingv1.Ingress,
	logger logr.Logger,
) bool {
	if ingress.Annotations != nil && ingress.Annotations[IngressRemovedAnnotation] == fmt.Sprintf("%t", true) {
		logger.Info("Ingress deleted by ingress-doperator, skipping derived resource cleanup",
			"namespace", ingress.Namespace,
			"name", ingress.Name)
		_, _ = r.finalizeDeletion(ctx, ingress)
		return true
	}

	if r.wasSelfDeleted(ingress) {
		logger.Info("Ingress deleted by ingress-doperator (cached), skipping derived resource cleanup",
			"namespace", ingress.Namespace,
			"name", ingress.Name)
		_, _ = r.finalizeDeletion(ctx, ingress)
		return true
	}

	return false
}

func (r *IngressReconciler) deleteManagedHTTPRoutes(
	ctx context.Context,
	ingress *networkingv1.Ingress,
	logger logr.Logger,
) error {
	routes, err := r.HTTPRouteManager.GetHTTPRoutesWithPrefix(ctx, ingress.Namespace, ingress.Name)
	if err != nil {
		return err
	}

	for _, route := range routes {
		httpRoute := &route
		if utils.IsManagedByUsForIngress(httpRoute, ingress.Namespace, ingress.Name) {
			logger.V(1).Info("Deleting managed HTTPRoute", "namespace", httpRoute.Namespace, "name", httpRoute.Name)
			if err := r.Delete(ctx, httpRoute); err != nil && !apierrors.IsNotFound(err) {
				logger.Error(err, "failed to delete HTTPRoute")
				return err
			}
			metrics.HTTPRouteResourcesTotal.WithLabelValues("delete", httpRoute.Namespace, httpRoute.Name).Inc()
		} else {
			logger.V(1).Info("HTTPRoute exists but is not managed by us for this Ingress, skipping deletion",
				"namespace", httpRoute.Namespace, "name", httpRoute.Name)
		}
	}
	return nil
}

func (r *IngressReconciler) finalizeDeletion(
	ctx context.Context,
	ingress *networkingv1.Ingress,
) (ctrl.Result, error) {
	if removeErr := r.removeFinalizer(ctx, ingress); removeErr != nil {
		log.FromContext(ctx).Error(removeErr, "failed to remove finalizer")
		return ctrl.Result{}, removeErr
	}
	r.evictReconcileCache(ingress)
	return ctrl.Result{}, nil
}

// evictReconcileCache drops the reconcile cache entries of the Ingresses, so their next reconcile
// is not skipped as unchanged, and persists the cache once.
func (r *IngressReconciler) evictReconcileCache(ingresses ...*networkingv1.Ingress) {
	if r.ReconcileCache == nil {
		return
	}
	r.reconcileCacheMu.Lock()
	evicted := false
	for _, ingress := range ingresses {
		if ingress == nil || ingress.UID == "" {
			continue
		}
		key := utils.ReconcileCacheKey(string(ingress.UID))
		if _, ok := r.ReconcileCache[key]; ok {
			delete(r.ReconcileCache, key)
			evicted = true
		}
	}
	if !evicted {
		r.reconcileCacheMu.Unlock()
		return
	}
	cacheCopyEntries := make(map[string]utils.ReconcileCacheEntry, len(r.ReconcileCache))
	for k, v := range r.ReconcileCache {
		cacheCopyEntries[k] = v
	}
	r.reconcileCacheMu.Unlock()

	if !r.ReconcileCachePersist {
		return
	}
	if r.ReconcileCacheBaseName == "" || r.ReconcileCacheNamespace == "" {
		return
	}
	if err := utils.SaveReconcileCacheSharded(
		context.Background(),
		r.Client,
		r.ReconcileCacheNamespace,
		r.ReconcileCacheBaseName,
		r.ReconcileCacheShards,
		cacheCopyEntries,
	); err != nil {
		log.FromContext(context.Background()).Error(err, "failed to persist reconcile cache eviction")
	}
}

func (r *IngressReconciler) evictOldestCacheEntries() {
	type entry struct {
		key string
		ts  int64
	}
	entries := make([]entry, 0, len(r.ReconcileCache))
	for key, value := range r.ReconcileCache {
		entries = append(entries, entry{key: key, ts: value.UpdatedAtUnix})
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].ts < entries[j].ts
	})
	for len(r.ReconcileCache) > r.ReconcileCacheMaxEntries && len(entries) > 0 {
		oldest := entries[0]
		delete(r.ReconcileCache, oldest.key)
		entries = entries[1:]
	}
}

func (r *IngressReconciler) markSelfDeleted(ingress *networkingv1.Ingress) {
	if ingress == nil || ingress.UID == "" {
		return
	}
	r.SelfDeletedIngressesMu.Lock()
	defer r.SelfDeletedIngressesMu.Unlock()
	if r.SelfDeletedIngresses == nil {
		r.SelfDeletedIngresses = make(map[string]time.Time)
	}
	r.SelfDeletedIngresses[string(ingress.UID)] = time.Now()
}

func (r *IngressReconciler) wasSelfDeleted(ingress *networkingv1.Ingress) bool {
	if ingress == nil || ingress.UID == "" {
		return false
	}
	r.SelfDeletedIngressesMu.Lock()
	defer r.SelfDeletedIngressesMu.Unlock()
	if r.SelfDeletedIngresses == nil {
		return false
	}
	cutoff := time.Now().Add(-selfDeletedIngressTTL)
	for uid, ts := range r.SelfDeletedIngresses {
		if ts.Before(cutoff) {
			delete(r.SelfDeletedIngresses, uid)
		}
	}
	ts, ok := r.SelfDeletedIngresses[string(ingress.UID)]
	if !ok {
		return false
	}
	return ts.After(cutoff)
}

func (r *IngressReconciler) removeFinalizer(ctx context.Context, ingress *networkingv1.Ingress) error {
	if utils.ContainsString(ingress.Finalizers, FinalizerName) {
		ingress.Finalizers = utils.RemoveString(ingress.Finalizers, FinalizerName)
		if err := r.Update(ctx, ingress); err != nil {
			return err
		}
	}
	return nil
}

func (r *IngressReconciler) disableIngress(ctx context.Context, ingress *networkingv1.Ingress) error {
	logger := log.FromContext(ctx)

	// Check if already disabled
	if ingress.Annotations != nil && ingress.Annotations[IngressDisabledAnnotation] == IngressDisabledReasonNormal {
		if r.ClearIngressStatusOnDisable {
			if err := r.clearIngressStatus(ctx, ingress); err != nil {
				return err
			}
		}
		return nil // Already disabled
	}

	if err := r.ensureDisabledIngressClass(ctx); err != nil {
		return err
	}

	modified := false

	// Save original ingressClassName if it exists
	if ingress.Spec.IngressClassName != nil && *ingress.Spec.IngressClassName != fmt.Sprintf("%t", true) {
		if ingress.Annotations == nil {
			ingress.Annotations = make(map[string]string)
		}
		// Save the original value
		if _, exists := ingress.Annotations[OriginalIngressClassNameAnnotation]; !exists {
			ingress.Annotations[OriginalIngressClassNameAnnotation] = *ingress.Spec.IngressClassName
			logger.Info("Saved original ingressClassName", "value", *ingress.Spec.IngressClassName)
		}
	}

	if ingress.Annotations == nil {
		ingress.Annotations = make(map[string]string)
	}

	// Save original ingress.class annotation if it exists
	if class, exists := ingress.Annotations[IngressClassAnnotation]; exists && class != "" {
		if _, saved := ingress.Annotations[OriginalIngressClassAnnotation]; !saved {
			ingress.Annotations[OriginalIngressClassAnnotation] = class
			logger.Info("Saved original ingress.class annotation", "value", class)
		}
	}

	if ingress.Spec.IngressClassName == nil || *ingress.Spec.IngressClassName != DisabledIngressClassName {
		ingress.Spec.IngressClassName = ptr.To(DisabledIngressClassName)
		modified = true
		logger.Info("Set spec.ingressClassName to disable Ingress", "value", DisabledIngressClassName)
	}

	if ingress.Annotations[IngressClassAnnotation] != DisabledIngressClassName {
		ingress.Annotations[IngressClassAnnotation] = DisabledIngressClassName
		modified = true
		logger.Info("Set kubernetes.io/ingress.class annotation to disable Ingress",
			"value", DisabledIngressClassName)
	}

	// Mark as disabled
	if modified {
		ingress.Annotations[IngressDisabledAnnotation] = IngressDisabledReasonNormal

		if err := r.Update(ctx, ingress); err != nil {
			return fmt.Errorf("failed to update Ingress to disable it: %w", err)
		}
		logger.Info("Successfully disabled source Ingress", "namespace", ingress.Namespace, "name", ingress.Name)
	}

	if r.ClearIngressStatusOnDisable {
		if err := r.clearIngressStatus(ctx, ingress); err != nil {
			return err
		}
	}

	return nil
}

// DisableExternalDNS makes external-dns ignore the Ingress's hosts: it sets ingress-hostname-source
// to annotation-only, saving the original values for the reenabler. It updates the latest version
// of the Ingress and retries on conflicts, since the Ingress may be changed concurrently (by the
// IngressReconciler, the reenabler or a user). It is called by the HTTPRouteReconciler and the
// reenabler.
func DisableExternalDNS(ctx context.Context, cli client.Client, ingress *networkingv1.Ingress) error {
	if ingress == nil {
		return nil
	}
	logger := log.FromContext(ctx).WithValues("namespace", ingress.Namespace, "name", ingress.Name)
	key := client.ObjectKeyFromObject(ingress)

	modified := false
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		latest := &networkingv1.Ingress{}
		if err := cli.Get(ctx, key, latest); err != nil {
			return err
		}
		modified = disableExternalDNSAnnotations(latest, logger)
		if !modified {
			return nil
		}
		return cli.Update(ctx, latest)
	})
	if apierrors.IsNotFound(err) {
		logger.V(1).Info("Ingress not found, skipping external-dns disable")
		return nil
	}
	if err != nil {
		return fmt.Errorf("failed to disable external-dns on Ingress %s: %w", key, err)
	}
	if modified {
		logger.Info("Successfully disabled external-dns on Ingress")
	}
	return nil
}

// disableExternalDNSAnnotations applies DisableExternalDNS to the Ingress's annotations and
// reports whether anything changed.
func disableExternalDNSAnnotations(ingress *networkingv1.Ingress, logger logr.Logger) bool {
	if ingress.Annotations == nil {
		ingress.Annotations = make(map[string]string)
	}
	annotations := ingress.Annotations
	modified := false

	if hostname, exists := annotations[ExternalDNSHostnameAnnotation]; exists && hostname != "" {
		if _, saved := annotations[OriginalExternalDNSHostname]; !saved {
			annotations[OriginalExternalDNSHostname] = hostname
			modified = true
			logger.Info("Found external-dns hostname annotation; storing original value", "value", hostname)
		}
	}

	if source, exists := annotations[ExternalDNSIngressHostnameSource]; exists {
		_, saved := annotations[OriginalExternalDNSIngressHostnameSource]
		if !saved && source != ExternalDNSHostnameSourceAnnotationOnly {
			annotations[OriginalExternalDNSIngressHostnameSource] = source
			modified = true
			logger.Info("Found external-dns ingress hostname source annotation; storing original value",
				"value", source)
		}
	}

	if annotations[IngressDisabledAnnotation] != IngressDisabledReasonNormal &&
		annotations[IngressDisabledAnnotation] != IngressDisabledReasonExternalDNS {
		annotations[IngressDisabledAnnotation] = IngressDisabledReasonExternalDNS
		modified = true
	}

	if annotations[ExternalDNSIngressHostnameSource] != ExternalDNSHostnameSourceAnnotationOnly {
		annotations[ExternalDNSIngressHostnameSource] = ExternalDNSHostnameSourceAnnotationOnly
		modified = true
		logger.Info("Set external-dns ingress hostname source to annotation-only",
			"value", ExternalDNSHostnameSourceAnnotationOnly)
	}
	return modified
}

// ShadowExternalDNS hides an HTTPRoute from external-dns: it drops the external-dns annotations
// copied from the Ingress (under both prefixes) and sets gateway-hostname-source to
// annotation-only, so external-dns finds no hostname to publish for the route.
func ShadowExternalDNS(httpRoute *gatewayv1.HTTPRoute) {
	for key := range httpRoute.Annotations {
		if strings.HasPrefix(key, DefaultExternalDNSAnnotationPrefix+"/") ||
			strings.HasPrefix(key, LegacyExternalDNSAnnotationPrefix+"/") {
			delete(httpRoute.Annotations, key)
		}
	}
	if httpRoute.Annotations == nil {
		httpRoute.Annotations = make(map[string]string)
	}
	httpRoute.Annotations[ExternalDNSGatewayHostnameSource] = ExternalDNSHostnameSourceAnnotationOnly
}

func (r *IngressReconciler) ensureDisabledIngressClass(ctx context.Context) error {
	ingressClass := &networkingv1.IngressClass{}
	err := r.Get(ctx, types.NamespacedName{Name: DisabledIngressClassName}, ingressClass)
	if err == nil {
		return nil
	}
	if !apierrors.IsNotFound(err) {
		return err
	}

	ingressClass = &networkingv1.IngressClass{
		ObjectMeta: metav1.ObjectMeta{
			Name: DisabledIngressClassName,
		},
		Spec: networkingv1.IngressClassSpec{
			Controller: DisabledIngressClassController,
		},
	}
	if err := r.Create(ctx, ingressClass); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("failed to create disabled IngressClass: %w", err)
	}
	return nil
}

func (r *IngressReconciler) clearIngressStatus(ctx context.Context, ingress *networkingv1.Ingress) error {
	if ingress == nil {
		return nil
	}
	if len(ingress.Status.LoadBalancer.Ingress) == 0 {
		return nil
	}
	for i := 0; i < 2; i++ {
		updated := ingress.DeepCopy()
		updated.Status.LoadBalancer = networkingv1.IngressLoadBalancerStatus{}
		if err := r.Status().Update(ctx, updated); err != nil {
			if apierrors.IsConflict(err) {
				if err := r.Get(ctx, types.NamespacedName{
					Namespace: ingress.Namespace,
					Name:      ingress.Name,
				}, ingress); err != nil {
					return err
				}
				continue
			}
			return fmt.Errorf("failed to clear Ingress status.loadBalancer: %w", err)
		}
		return nil
	}
	return nil
}

func (r *IngressReconciler) removeIngress(ctx context.Context, ingress *networkingv1.Ingress) error {
	logger := log.FromContext(ctx)

	// Check if already marked for removal to avoid re-deletion
	if ingress.Annotations != nil && ingress.Annotations[IngressRemovedAnnotation] == fmt.Sprintf("%t", true) {
		logger.Info("Ingress already marked for removal, proceeding with deletion")
		r.markSelfDeleted(ingress)
		// Delete the Ingress resource without cascading to dependents
		orphan := metav1.DeletePropagationOrphan
		if err := r.Delete(ctx, ingress, &client.DeleteOptions{PropagationPolicy: &orphan}); err != nil {
			if apierrors.IsNotFound(err) {
				return nil // Already deleted
			}
			return fmt.Errorf("failed to delete source Ingress: %w", err)
		}
		logger.Info("Successfully deleted source Ingress", "namespace", ingress.Namespace, "name", ingress.Name)
		return nil
	}

	// First, mark the Ingress with removal annotation
	if ingress.Annotations == nil {
		ingress.Annotations = make(map[string]string)
	}
	ingress.Annotations[IngressRemovedAnnotation] = fmt.Sprintf("%t", true)

	// Also add ignore annotation to prevent re-reconciliation
	ingress.Annotations[IgnoreIngressAnnotation] = fmt.Sprintf("%t", true)

	if err := r.Update(ctx, ingress); err != nil {
		return fmt.Errorf("failed to mark Ingress for removal: %w", err)
	}
	logger.Info("Marked source Ingress for removal", "namespace", ingress.Namespace, "name", ingress.Name)

	r.markSelfDeleted(ingress)

	// Delete the Ingress resource without cascading to dependents
	orphan := metav1.DeletePropagationOrphan
	if err := r.Delete(ctx, ingress, &client.DeleteOptions{PropagationPolicy: &orphan}); err != nil {
		if apierrors.IsNotFound(err) {
			return nil // Already deleted
		}
		return fmt.Errorf("failed to delete source Ingress: %w", err)
	}
	logger.Info("Successfully deleted source Ingress", "namespace", ingress.Namespace, "name", ingress.Name)

	return nil
}

func (r *IngressReconciler) getGatewayNameForClass(ingressClass string) string {
	if ingressClass == "" || ingressClass == "default" {
		return r.GatewayName
	}
	return ingressClass
}

// getIngressClass returns the ingress class from spec.ingressClassName or the legacy annotation
func (r *IngressReconciler) getIngressClass(ingress *networkingv1.Ingress) string {
	return ingressClassOf(ingress, r.IngressClassEmpty)
}

// ingressClassOf returns the ingress class from spec.ingressClassName or the legacy annotation,
// falling back to emptyClass when neither is set.
func ingressClassOf(ingress *networkingv1.Ingress, emptyClass string) string {
	if ingress.Spec.IngressClassName != nil && *ingress.Spec.IngressClassName != "" {
		return *ingress.Spec.IngressClassName
	}
	if class, ok := ingress.Annotations[IngressClassAnnotation]; ok && class != "" {
		return class
	}
	return emptyClass
}

// matchesIngressClassFilter checks if the Ingress class matches any configured filter pattern
func (r *IngressReconciler) matchesIngressClassFilter(ingress *networkingv1.Ingress) bool {
	return matchIngressClassPatterns(r.IngressClassFilters, r.getIngressClass(ingress), "ingress class filter")
}

func (r *IngressReconciler) matchesIngressClassIgnoreFilter(ingress *networkingv1.Ingress) bool {
	return matchIngressClassPatterns(r.IngressClassIgnoreFilters, r.getIngressClass(ingress), "ingress class ignore filter")
}

func matchIngressClassPatterns(patterns []string, ingressClass, label string) bool {
	if len(patterns) == 0 {
		return false
	}
	for _, pattern := range patterns {
		if pattern == "*" {
			return true
		}
	}
	if ingressClass == "" {
		return false
	}
	for _, pattern := range patterns {
		if pattern == "" || pattern == "*" {
			continue
		}
		matched, err := filepath.Match(pattern, ingressClass)
		if err != nil {
			log.Log.Error(err, "Invalid ingress class filter pattern", "pattern", pattern, "filterType", label)
			continue
		}
		if matched {
			return true
		}
	}
	return false
}

func (r *IngressReconciler) SetupWithManager(mgr ctrl.Manager) error {
	b := ctrl.NewControllerManagedBy(mgr).
		For(&networkingv1.Ingress{}, ctrlbuilder.WithPredicates(IgnoredNamespaceFilter(r.IgnoreNamespaces))).
		Watches(&corev1.Service{}, handler.EnqueueRequestsFromMapFunc(r.enqueueIngressesForService))

	if len(r.WatchNamespaces) > 0 {
		b = b.WithEventFilter(NamespaceFilter(r.WatchNamespaces))
	}

	apiReader := mgr.GetAPIReader()
	if r.APIReader == nil {
		r.APIReader = apiReader
	}
	ctx := context.Background()
	if version, ok, err := utils.GetCRDVersion(ctx, apiReader, utils.SnippetsFilterCRDName); err == nil && ok {
		snippetsGVK := schema.GroupVersionKind{
			Group:   utils.NginxGatewayGroup,
			Version: version,
			Kind:    utils.SnippetsFilterKind,
		}
		snippets := &unstructured.Unstructured{}
		snippets.SetGroupVersionKind(snippetsGVK)
		b = b.Watches(
			snippets,
			handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
				return r.enqueueIngressesForSnippetsFilter(ctx, obj)
			}),
			ctrlbuilder.WithPredicates(predicate.NewPredicateFuncs(func(obj client.Object) bool {
				return obj.GetNamespace() == r.GatewayNamespace
			})),
		)
	} else {
		log.FromContext(ctx).V(1).Info("SnippetsFilter CRD not installed, skipping watch")
	}

	if version, ok, err := utils.GetCRDVersion(ctx, apiReader, utils.AuthenticationFilterCRDName); err == nil && ok {
		authGVK := schema.GroupVersionKind{
			Group:   utils.NginxGatewayGroup,
			Version: version,
			Kind:    utils.AuthenticationFilterKind,
		}
		auth := &unstructured.Unstructured{}
		auth.SetGroupVersionKind(authGVK)
		b = b.Watches(
			auth,
			handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
				return r.enqueueIngressesForExtension(ctx, obj, HTTPRouteAuthenticationAnnotation)
			}),
			ctrlbuilder.WithPredicates(predicate.NewPredicateFuncs(func(obj client.Object) bool {
				return obj.GetNamespace() == r.GatewayNamespace
			})),
		)
	} else {
		log.FromContext(ctx).V(1).Info("AuthenticationFilter CRD not installed, skipping watch")
	}

	if version, ok, err := utils.GetCRDVersion(ctx, apiReader, utils.RequestHeaderModifierCRDName); err == nil && ok {
		headerGVK := schema.GroupVersionKind{
			Group:   utils.NginxGatewayGroup,
			Version: version,
			Kind:    utils.RequestHeaderModifierFilterKind,
		}
		header := &unstructured.Unstructured{}
		header.SetGroupVersionKind(headerGVK)
		b = b.Watches(
			header,
			handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
				return r.enqueueIngressesForExtension(ctx, obj, HTTPRouteRequestHeaderAnnotation)
			}),
			ctrlbuilder.WithPredicates(predicate.NewPredicateFuncs(func(obj client.Object) bool {
				return obj.GetNamespace() == r.GatewayNamespace
			})),
		)
	} else {
		log.FromContext(ctx).V(1).Info("RequestHeaderModifierFilter CRD not installed, skipping watch")
	}

	return b.Complete(r)
}

// enqueueIngressesForService re-reconciles the Ingresses that use the Service by a named port, so
// their HTTPRoutes pick up the Service's port numbers when it is created (e.g. after the Ingress)
// or its ports change. They are evicted from the reconcile cache, which would otherwise skip them
// as unchanged.
func (r *IngressReconciler) enqueueIngressesForService(ctx context.Context, obj client.Object) []reconcile.Request {
	list := &networkingv1.IngressList{}
	if err := r.List(ctx, list, client.InNamespace(obj.GetNamespace())); err != nil {
		log.FromContext(ctx).Error(err, "failed to list Ingresses for Service change",
			"namespace", obj.GetNamespace(), "service", obj.GetName())
		return nil
	}
	var requests []reconcile.Request
	for i := range list.Items {
		ingress := &list.Items[i]
		if !r.shouldEnqueueIngress(ingress) || !utils.ReferencesServiceByPortName(ingress, obj.GetName()) {
			continue
		}
		r.evictReconcileCache(ingress)
		requests = append(requests, reconcile.Request{
			NamespacedName: types.NamespacedName{Namespace: ingress.Namespace, Name: ingress.Name},
		})
	}
	return requests
}

func (r *IngressReconciler) enqueueAllIngresses(ctx context.Context) []reconcile.Request {
	list := &networkingv1.IngressList{}
	if err := r.List(ctx, list); err != nil {
		log.FromContext(ctx).Error(err, "failed to list Ingresses for extension filter change")
		return nil
	}
	requests := make([]reconcile.Request, 0, len(list.Items))
	var matched []*networkingv1.Ingress
	for i := range list.Items {
		ingress := &list.Items[i]
		if !r.shouldEnqueueIngress(ingress) {
			continue
		}
		matched = append(matched, ingress)
		requests = append(requests, reconcile.Request{
			NamespacedName: types.NamespacedName{Namespace: ingress.Namespace, Name: ingress.Name},
		})
	}
	r.evictReconcileCache(matched...)
	return requests
}

func (r *IngressReconciler) enqueueIngressesForSnippetsFilter(
	ctx context.Context,
	obj client.Object,
) []reconcile.Request {
	if obj == nil {
		return r.enqueueAllIngresses(ctx)
	}
	filterName := obj.GetName()
	if filterName == "" {
		return nil
	}
	return r.enqueueIngressesForSnippetsName(ctx, filterName)
}

func (r *IngressReconciler) enqueueIngressesForExtension(
	ctx context.Context,
	obj client.Object,
	annotationKey string,
) []reconcile.Request {
	if obj == nil {
		return r.enqueueAllIngresses(ctx)
	}
	filterName := obj.GetName()
	if filterName == "" {
		return nil
	}
	return r.enqueueIngressesForAnnotation(ctx, filterName, annotationKey)
}

// enqueueIngressesForSnippetsName re-reconciles the Ingresses that use the SnippetsFilter template
// filterName (by annotation or a class, name or annotation rule), so their copies follow a change
// or deletion of the template. They are evicted from the reconcile cache, which would otherwise
// skip them as unchanged.
func (r *IngressReconciler) enqueueIngressesForSnippetsName(
	ctx context.Context,
	filterName string,
) []reconcile.Request {
	requests := r.enqueueIngressesForAnnotation(ctx, filterName, HTTPRouteSnippetsFilterAnnotation)
	list := &networkingv1.IngressList{}
	if err := r.List(ctx, list); err != nil {
		log.FromContext(ctx).Error(err, "failed to list Ingresses for SnippetsFilter change")
		return requests
	}
	var matched []*networkingv1.Ingress
	for i := range list.Items {
		ingress := &list.Items[i]
		if r.shouldEnqueueIngress(ingress) && r.snippetsRulesSelect(ingress, filterName) {
			matched = append(matched, ingress)
			requests = append(requests, reconcile.Request{
				NamespacedName: types.NamespacedName{Namespace: ingress.Namespace, Name: ingress.Name},
			})
		}
	}
	r.evictReconcileCache(matched...)
	return dedupeReconcileRequests(requests)
}

// snippetsRulesSelect reports whether a class, name or annotation rule gives the Ingress the
// SnippetsFilter filterName.
func (r *IngressReconciler) snippetsRulesSelect(ingress *networkingv1.Ingress, filterName string) bool {
	ingressClass := r.getIngressClass(ingress)
	for _, mapping := range r.IngressClassSnippetsFilters {
		if mapping.Pattern == "" || mapping.Name != filterName {
			continue
		}
		if matched, err := translator.MatchClassPattern(mapping.Pattern, ingressClass); err == nil && matched {
			return true
		}
	}
	for _, mapping := range r.IngressNameSnippetsFilters {
		if mapping.Pattern == "" || mapping.Name != filterName {
			continue
		}
		if matched, err := filepath.Match(mapping.Pattern, ingress.Name); err == nil && matched {
			return true
		}
	}
	return slices.Contains(utils.MatchIngressAnnotationSnippetsRules(ingress.Annotations, r.IngressAnnotationSnippetsAdd),
		filterName)
}

func (r *IngressReconciler) enqueueIngressesForAnnotation(
	ctx context.Context,
	filterName string,
	annotationKey string,
) []reconcile.Request {
	list := &networkingv1.IngressList{}
	if err := r.List(ctx, list); err != nil {
		log.FromContext(ctx).Error(err, "failed to list Ingresses for extension filter change")
		return nil
	}
	requests := make([]reconcile.Request, 0, len(list.Items))
	var matched []*networkingv1.Ingress
	for i := range list.Items {
		ingress := &list.Items[i]
		if !r.shouldEnqueueIngress(ingress) ||
			!slices.Contains(utils.ParseCommaSeparatedAnnotation(ingress.Annotations, annotationKey), filterName) {
			continue
		}
		matched = append(matched, ingress)
		requests = append(requests, reconcile.Request{
			NamespacedName: types.NamespacedName{Namespace: ingress.Namespace, Name: ingress.Name},
		})
	}
	r.evictReconcileCache(matched...)
	return requests
}

func dedupeReconcileRequests(requests []reconcile.Request) []reconcile.Request {
	if len(requests) <= 1 {
		return requests
	}
	seen := make(map[types.NamespacedName]struct{}, len(requests))
	out := make([]reconcile.Request, 0, len(requests))
	for _, req := range requests {
		if _, ok := seen[req.NamespacedName]; ok {
			continue
		}
		seen[req.NamespacedName] = struct{}{}
		out = append(out, req)
	}
	return out
}

func (r *IngressReconciler) shouldSkipReconcile(ingress *networkingv1.Ingress) bool {
	if ingress == nil {
		return false
	}
	if r.ReconcileCache == nil {
		return false
	}
	if ingress.ResourceVersion == "" {
		return false
	}
	key := utils.ReconcileCacheKey(string(ingress.UID))
	r.reconcileCacheMu.Lock()
	defer r.reconcileCacheMu.Unlock()
	last, ok := r.ReconcileCache[key]
	if !ok {
		return false
	}
	if last.ResourceVersion != ingress.ResourceVersion {
		return false
	}
	if time.Since(time.Unix(last.UpdatedAtUnix, 0)) > utils.ReconcileCacheTTL {
		delete(r.ReconcileCache, key)
		return false
	}
	return true
}

func (r *IngressReconciler) shouldEnqueueIngress(ingress *networkingv1.Ingress) bool {
	if ingress == nil {
		return false
	}
	if !namespaceTranslated(r.WatchNamespaces, r.IgnoreNamespaces, ingress.Namespace) {
		return false
	}
	if r.matchesIngressClassIgnoreFilter(ingress) {
		return false
	}
	if !r.matchesIngressClassFilter(ingress) {
		return false
	}
	return true
}

func (r *IngressReconciler) maybeRecordReconcile(
	ingress *networkingv1.Ingress,
	result ctrl.Result,
	err error,
) {
	if ingress == nil {
		return
	}
	if err != nil || result.RequeueAfter != 0 {
		return
	}
	if r.ReconcileCache == nil {
		return
	}
	if ingress.ResourceVersion == "" {
		return
	}
	key := utils.ReconcileCacheKey(string(ingress.UID))
	r.reconcileCacheMu.Lock()
	r.ReconcileCache[key] = utils.ReconcileCacheEntry{
		ResourceVersion: ingress.ResourceVersion,
		UpdatedAtUnix:   time.Now().Unix(),
	}
	if r.ReconcileCacheMaxEntries > 0 && len(r.ReconcileCache) > r.ReconcileCacheMaxEntries {
		r.evictOldestCacheEntries()
	}
	cacheCopyEntries := make(map[string]utils.ReconcileCacheEntry, len(r.ReconcileCache))
	for k, v := range r.ReconcileCache {
		cacheCopyEntries[k] = v
	}
	r.reconcileCacheMu.Unlock()

	if !r.ReconcileCachePersist {
		return
	}
	if r.ReconcileCacheBaseName == "" || r.ReconcileCacheNamespace == "" {
		return
	}
	if err := utils.SaveReconcileCacheSharded(
		context.Background(),
		r.Client,
		r.ReconcileCacheNamespace,
		r.ReconcileCacheBaseName,
		r.ReconcileCacheShards,
		cacheCopyEntries,
	); err != nil {
		log.FromContext(context.Background()).Error(err, "failed to persist reconcile cache")
	}
}

func (r *IngressReconciler) recordWarning(ingress *networkingv1.Ingress, reason, message string) {
	if r.Recorder == nil || ingress == nil {
		return
	}
	r.Recorder.Eventf(ingress, nil, "Warning", reason, "Reconcile", "%s", message)
}

func (r *IngressReconciler) recordNormal(ingress *networkingv1.Ingress, reason, message string) {
	if r.Recorder == nil || ingress == nil {
		return
	}
	r.Recorder.Eventf(ingress, nil, "Normal", reason, "Reconcile", "%s", message)
}

func (r *IngressReconciler) logErrorRateLimited(err error, key, message string) {
	if err == nil {
		return
	}
	now := time.Now()
	r.errorLogMu.Lock()
	if r.errorLogLast == nil {
		r.errorLogLast = make(map[string]time.Time)
	}
	last, ok := r.errorLogLast[key]
	if ok && now.Sub(last) < 30*time.Second {
		r.errorLogMu.Unlock()
		return
	}
	r.errorLogLast[key] = now
	r.errorLogMu.Unlock()

	log.FromContext(context.Background()).Error(err, message)
}

func setHTTPRouteOwnerReference(httpRoute *gatewayv1.HTTPRoute, ingress *networkingv1.Ingress) {
	if httpRoute == nil || ingress == nil {
		return
	}
	controller := true
	blockOwnerDeletion := false
	httpRoute.OwnerReferences = []metav1.OwnerReference{
		{
			APIVersion:         ingress.APIVersion,
			Kind:               ingress.Kind,
			Name:               ingress.Name,
			UID:                ingress.UID,
			Controller:         &controller,
			BlockOwnerDeletion: &blockOwnerDeletion,
		},
	}
}

func hasHostnames(ingress *networkingv1.Ingress) bool {
	if ingress == nil || ingress.Spec.Rules == nil {
		return false
	}
	for _, rule := range ingress.Spec.Rules {
		if rule.Host != "" {
			return true
		}
	}
	return false
}
