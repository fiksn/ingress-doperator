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
	"maps"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
	gatewayv1beta1 "sigs.k8s.io/gateway-api/apis/v1beta1"

	"github.com/fiksn/ingress-doperator/internal/metrics"
	"github.com/fiksn/ingress-doperator/internal/translator"
	"github.com/fiksn/ingress-doperator/internal/utils"
)

// HTTPRouteReconciler reconciles HTTPRoute resources and manages Gateway listeners
type HTTPRouteReconciler struct {
	client.Client
	Scheme                    *runtime.Scheme
	GatewayNamespace          string
	GatewayName               string
	GatewayClassName          string
	HostnameRewriteFrom       string
	HostnameRewriteTo         string
	IngressPostProcessingMode IngressPostProcessingMode
	// DefaultGatewayAnnotations are set on every managed Gateway's metadata (--gateway-annotations)
	DefaultGatewayAnnotations map[string]string
	// GatewayInfrastructureAnnotations are set on every managed Gateway's spec.infrastructure
	// (--gateway-infrastructure-annotations)
	GatewayInfrastructureAnnotations map[string]string
	// InfrastructureAnnotationsByClass are set on spec.infrastructure of Gateways whose source
	// Ingress class matches (--annotations-by-class)
	InfrastructureAnnotationsByClass []translator.IngressClassAnnotationsRule
	// IngressClassEmpty is the class assumed for Ingresses without one (--ingress-class-empty)
	IngressClassEmpty string
	// WildcardListeners group hostnames into one wildcard listener each (--wildcard-listeners)
	WildcardListeners []WildcardListener
	// HTTPRedirect adds a catch-all port 80 listener redirecting to HTTPS (--http-redirect)
	HTTPRedirect bool
	// KeepSharedGateways keeps the shared Gateways (per class, and their shards) instead of deleting
	// them once no HTTPRoute uses them, so their load balancer and its address stay
	// (--keep-shared-gateways); group Gateways follow their group's KeepGateways
	KeepSharedGateways bool
	// GatewayGroups mark their Gateways and set their NginxProxy parameters (--gateway-group)
	GatewayGroups []GatewayGroup
	// NginxProxyByClass gives shared Gateways (and their shards) the NginxProxy of their Ingresses'
	// class as parameters (--nginx-proxy-by-class)
	NginxProxyByClass []translator.IngressClassAnnotationsRule
	// ListenerTLSOptions are set as tls.options on every HTTPS listener ingress-doperator manages
	// (--gateway-listener-tls-options)
	ListenerTLSOptions map[string]string
	// ListenerTLSOptionsByClass add to and override ListenerTLSOptions on the Gateways whose
	// Ingress class matches (--gateway-listener-tls-options-by-class)
	ListenerTLSOptionsByClass []translator.IngressClassAnnotationsRule

	// Debouncing state
	gatewayUpdateDebouncer *gatewayUpdateDebouncer
}

const (
	HTTPRouteFinalizerName     = "ingress-doperator.fiction.si/httproute-finalizer"
	labelSelectorNamespaceKey  = "kubernetes.io/metadata.name"
	gatewayUpdateDebounceDelay = 2 * time.Second
)

// gatewayUpdateDebouncer batches rapid Gateway update requests
type gatewayUpdateDebouncer struct {
	mu             sync.Mutex
	pendingUpdates map[string]*time.Timer // gateway name -> timer
	reconciler     *HTTPRouteReconciler
}

func newGatewayUpdateDebouncer(r *HTTPRouteReconciler) *gatewayUpdateDebouncer {
	return &gatewayUpdateDebouncer{
		pendingUpdates: make(map[string]*time.Timer),
		reconciler:     r,
	}
}

// scheduleGatewayUpdate debounces Gateway updates by delaying execution
func (d *gatewayUpdateDebouncer) scheduleGatewayUpdate(ctx context.Context, gatewayName string) {
	d.mu.Lock()
	defer d.mu.Unlock()

	logger := log.FromContext(ctx)

	// Cancel existing timer if present
	if timer, exists := d.pendingUpdates[gatewayName]; exists {
		timer.Stop()
		logger.V(1).Info("Debouncing Gateway update (extending delay)", "gateway", gatewayName)
	}

	// Schedule new update after debounce delay
	d.pendingUpdates[gatewayName] = time.AfterFunc(gatewayUpdateDebounceDelay, func() {
		d.executeGatewayUpdate(ctx, gatewayName)
	})
}

// executeGatewayUpdate performs the actual Gateway reconciliation
func (d *gatewayUpdateDebouncer) executeGatewayUpdate(ctx context.Context, gatewayName string) {
	d.mu.Lock()
	delete(d.pendingUpdates, gatewayName)
	d.mu.Unlock()

	logger := log.FromContext(ctx).WithValues("gateway", gatewayName)
	logger.Info("Executing debounced Gateway update")

	// List all HTTPRoutes for this Gateway
	routes, err := d.reconciler.listHTTPRoutesForGateway(ctx, gatewayName, "")
	if err != nil {
		logger.Error(err, "failed to list HTTPRoutes for debounced Gateway update")
		return
	}

	// Reconcile Gateway listeners based on all routes
	updated, err := d.reconciler.reconcileGatewayListeners(ctx, gatewayName, routes)
	if err != nil {
		logger.Error(err, "failed to reconcile Gateway listeners in debounced update")
		return
	}

	// Gateway successfully updated - now safe to disable external-dns on source Ingresses
	if updated {
		// Track which Ingresses we've already processed to avoid duplicates
		processedIngresses := make(map[string]bool)

		for i := range routes {
			route := &routes[i]
			ingress, sourceKey, err := d.reconciler.resolveIngressForHTTPRoute(ctx, route)
			if err != nil {
				logger.V(1).Info("Skipping external-dns disable for HTTPRoute (no valid source Ingress)",
					"httproute", fmt.Sprintf("%s/%s", route.Namespace, route.Name),
					"source", sourceKey,
					"error", err.Error())
				continue
			}

			ingressKey := fmt.Sprintf("%s/%s", ingress.Namespace, ingress.Name)
			if processedIngresses[ingressKey] {
				continue
			}
			processedIngresses[ingressKey] = true

			waiting, err := d.reconciler.disableExternalDNSIfCutOver(ctx, ingress)
			if err != nil {
				logger.Error(err, "failed to disable external-dns on source Ingress after Gateway update",
					"ingress", ingressKey)
				// Don't fail - continue with other Ingresses
			} else if waiting != "" {
				logger.Info("Keeping external-dns on source Ingress until its HTTPRoutes are accepted",
					"ingress", ingressKey, "reason", waiting)
			}
		}
	}
}

// Reconcile manages Gateway listeners based on HTTPRoute changes
func (r *HTTPRouteReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	// Fetch the HTTPRoute
	httpRoute := &gatewayv1.HTTPRoute{}
	err := r.Get(ctx, req.NamespacedName, httpRoute)
	if err != nil {
		if apierrors.IsNotFound(err) {
			// HTTPRoute was deleted (finalizer already removed or none existed)
			logger.V(1).Info("HTTPRoute not found, already deleted")
			return ctrl.Result{}, nil
		}
		logger.Error(err, "unable to fetch HTTPRoute")
		return ctrl.Result{}, err
	}

	// Check if this HTTPRoute is managed by ingress-doperator
	if !r.isManagedByUs(httpRoute) {
		logger.V(1).Info("Skipping HTTPRoute not managed by ingress-doperator")
		return ctrl.Result{}, nil
	}

	// Handle deletion with finalizer
	if !httpRoute.DeletionTimestamp.IsZero() {
		// HTTPRoute is being deleted
		if utils.ContainsString(httpRoute.Finalizers, HTTPRouteFinalizerName) {
			// Our finalizer is present - do cleanup
			logger.Info("HTTPRoute being deleted, cleaning up Gateway listeners", "namespace", req.Namespace, "name", req.Name)
			if err := r.handleHTTPRouteDelete(ctx, httpRoute); err != nil {
				logger.Error(err, "failed to cleanup Gateway for deleted HTTPRoute, removing finalizer anyway")
			}

			// Remove our finalizer
			httpRoute.Finalizers = utils.RemoveString(httpRoute.Finalizers, HTTPRouteFinalizerName)
			if err := r.Update(ctx, httpRoute); err != nil {
				logger.Error(err, "failed to remove finalizer")
				return ctrl.Result{}, err
			}
		}
		return ctrl.Result{}, nil
	}

	// Add finalizer if not present
	if !utils.ContainsString(httpRoute.Finalizers, HTTPRouteFinalizerName) {
		httpRoute.Finalizers = append(httpRoute.Finalizers, HTTPRouteFinalizerName)
		if err := r.Update(ctx, httpRoute); err != nil {
			logger.Error(err, "failed to add finalizer")
			return ctrl.Result{}, err
		}
		logger.V(1).Info("Added finalizer to HTTPRoute")
	}

	// HTTPRoute created/updated - add/update listener on Gateway
	logger.V(1).Info("HTTPRoute created/updated, updating Gateway listener")
	return r.handleHTTPRouteCreateOrUpdate(ctx, httpRoute)
}

// isManagedByUs checks if the HTTPRoute is managed by ingress-doperator
func (r *HTTPRouteReconciler) isManagedByUs(httpRoute *gatewayv1.HTTPRoute) bool {
	if httpRoute.Annotations == nil {
		return false
	}
	managedBy, ok := httpRoute.Annotations[translator.ManagedByAnnotation]
	return ok && managedBy == translator.ManagedByValue
}

// handleHTTPRouteCreateOrUpdate adds or updates Gateway listener for the HTTPRoute
func (r *HTTPRouteReconciler) handleHTTPRouteCreateOrUpdate(ctx context.Context, httpRoute *gatewayv1.HTTPRoute) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	// Get the Gateway name from HTTPRoute's parent refs
	gatewayName := r.getGatewayNameFromHTTPRoute(httpRoute)
	if gatewayName == "" {
		logger.V(1).Info("HTTPRoute has no parent gateway reference, skipping")
		return ctrl.Result{}, nil
	}

	ingress, sourceKey, err := r.resolveIngressForHTTPRoute(ctx, httpRoute)
	if err != nil {
		logger.Error(err, "Invalid or missing source Ingress for HTTPRoute, skipping Gateway update",
			"namespace", httpRoute.Namespace,
			"name", httpRoute.Name,
			"source", sourceKey)
		return ctrl.Result{}, nil
	}

	// Ensure the Gateway exists (create if not exists, fetch if exists)
	gatewayNN := types.NamespacedName{
		Namespace: r.GatewayNamespace,
		Name:      gatewayName,
	}
	gateway := &gatewayv1.Gateway{}
	err = r.Get(ctx, gatewayNN, gateway)
	gatewayExists := true
	if err != nil {
		if apierrors.IsNotFound(err) {
			gatewayExists = false
			gateway = r.createInitialGateway(ctx, gatewayName, ingress)
		} else {
			logger.Error(err, "unable to fetch Gateway")
			return ctrl.Result{}, err
		}
	}

	// Check if we can manage this Gateway (only for existing gateways)
	if gatewayExists {
		canManage, err := utils.CanUpdateResource(ctx, r.Client, gateway, gatewayNN)
		if err != nil {
			logger.Error(err, "error checking Gateway resource")
			return ctrl.Result{}, err
		}
		if !canManage {
			logger.V(1).Info("Cannot manage Gateway (not owned by us)", "gateway", gatewayNN)
			return ctrl.Result{}, nil
		}
	}

	// Ensure ReferenceGrant exists if HTTPRoute is in a different namespace than Gateway
	// This must be done BEFORE updating the Gateway
	if httpRoute.Namespace != r.GatewayNamespace {
		if err := r.ensureReferenceGrant(ctx, httpRoute); err != nil {
			logger.Error(err, "failed to ensure ReferenceGrant")
			// Don't fail the reconcile, just log the error
		}
	}

	// Merge this HTTPRoute into existing Gateway listeners (no removals here)
	updated, _ := r.updateGatewayListeners(ctx, gateway, httpRoute, ingress)
	if r.applyConfiguredGatewayAnnotations(ctx, gateway, ingress) {
		updated = true
	}

	if gatewayExists {
		if updated {
			// Use debounced update to batch rapid concurrent changes
			logger.V(1).Info("Scheduling debounced Gateway update", "gateway", gatewayName)
			r.gatewayUpdateDebouncer.scheduleGatewayUpdate(ctx, gatewayName)
		} else {
			// The Gateway already has this route's listeners, e.g. after a shadow-external-dns phase.
			waiting, err := r.disableExternalDNSIfCutOver(ctx, ingress)
			if err != nil {
				// Requeue: until the Ingress is hidden, both it and the route publish the hostname.
				logger.Error(err, "failed to disable external-dns on source Ingress")
				return ctrl.Result{}, err
			}
			if waiting != "" {
				// The route's status update triggers a reconcile; the requeue is a fallback.
				logger.Info("Keeping external-dns on source Ingress until its HTTPRoutes are accepted",
					"reason", waiting)
				return ctrl.Result{RequeueAfter: requeueAfterError}, nil
			}
		}
	} else if updated && len(gateway.Spec.Listeners) > 0 {
		// For Gateway creation, don't debounce - create immediately
		logger.Info("Creating new Gateway", "gateway", gatewayNN)
		if err := r.Create(ctx, gateway); err != nil {
			if apierrors.IsAlreadyExists(err) {
				logger.V(1).Info("Gateway already exists (race), retrying")
				return ctrl.Result{RequeueAfter: time.Second}, nil
			}
			logger.Error(err, "failed to create Gateway")
			return ctrl.Result{}, err
		}
		metrics.GatewayResourcesTotal.WithLabelValues("create", gateway.Namespace, gateway.Name).Inc()
		if err := r.syncGatewayCompanions(ctx, gateway); err != nil {
			logger.Error(err, "failed to sync ReferenceGrants and redirect HTTPRoute of Gateway")
		}

		// Gateway created. The Gateway controller has not accepted the route yet, so this normally
		// waits; the route's status update triggers the reconcile that completes the cut-over.
		waiting, err := r.disableExternalDNSIfCutOver(ctx, ingress)
		if err != nil {
			logger.Error(err, "failed to disable external-dns on source Ingress after Gateway creation")
			// Don't fail the reconcile - Gateway is already created
		} else if waiting != "" {
			logger.Info("Keeping external-dns on source Ingress until its HTTPRoutes are accepted",
				"reason", waiting)
		}
	}

	if err := r.releasePreviousGateway(ctx, httpRoute, gatewayName); err != nil {
		logger.Error(err, "failed to release previous Gateway")
		return ctrl.Result{}, err
	}

	return ctrl.Result{}, nil
}

// disableExternalDNSIfCutOver hides the source Ingress from external-dns when its effective
// post-processing mode (see resolveIngressPostProcessingMode) is disable-external-dns and every
// HTTPRoute generated from it is accepted by its Gateways. external-dns only publishes accepted
// routes, so hiding the Ingress earlier would leave its hostnames without DNS records. When the
// routes are not accepted yet, waiting says why and the Ingress is left unchanged. Ignored
// Ingresses are left alone: the IngressReconciler no longer updates their HTTPRoute, so it may
// still be shadowed and hiding the Ingress too would drop the DNS record.
func (r *HTTPRouteReconciler) disableExternalDNSIfCutOver(
	ctx context.Context,
	ingress *networkingv1.Ingress,
) (waiting string, err error) {
	if ingress != nil && ingress.Annotations[IgnoreIngressAnnotation] == annotationTrue {
		return "", nil
	}
	mode := resolveIngressPostProcessingMode(r.IngressPostProcessingMode, ingress)
	if mode != IngressPostProcessingModeDisableExternalDNS {
		return "", nil
	}
	accepted, reason, err := IngressRoutesAccepted(ctx, r.Client, ingress)
	if err != nil {
		return "", err
	}
	if !accepted {
		return reason, nil
	}
	return "", DisableExternalDNS(ctx, r.Client, ingress)
}

// releasePreviousGateway cleans up the Gateway this HTTPRoute was attached to before its parentRef
// changed (e.g. its Ingress moved between a shared and a group Gateway), then records the
// current Gateway in ListenerGatewayAnnotation. The annotation is only advanced after cleanup
// succeeds, so a failed cleanup is retried on the next reconcile.
func (r *HTTPRouteReconciler) releasePreviousGateway(
	ctx context.Context,
	httpRoute *gatewayv1.HTTPRoute,
	gatewayName string,
) error {
	previous := httpRoute.Annotations[utils.ListenerGatewayAnnotation]
	if previous == gatewayName {
		return nil
	}
	if previous != "" {
		log.FromContext(ctx).Info("HTTPRoute moved to another Gateway, cleaning up previous Gateway",
			"previousGateway", previous, "gateway", gatewayName)
		if err := r.pruneGateway(ctx, previous); err != nil {
			return fmt.Errorf("failed to clean up previous Gateway %s/%s of HTTPRoute %s/%s: %w",
				r.GatewayNamespace, previous, httpRoute.Namespace, httpRoute.Name, err)
		}
	}

	patch := client.MergeFrom(httpRoute.DeepCopy())
	httpRoute.Annotations[utils.ListenerGatewayAnnotation] = gatewayName
	if err := r.Patch(ctx, httpRoute, patch); err != nil {
		return fmt.Errorf("failed to record Gateway %s on HTTPRoute %s/%s: %w",
			gatewayName, httpRoute.Namespace, httpRoute.Name, err)
	}
	return nil
}

// pruneGateway drops our listeners that no HTTPRoute references anymore; a managed Gateway left
// without any listeners is deleted.
func (r *HTTPRouteReconciler) pruneGateway(ctx context.Context, gatewayName string) error {
	routes, err := r.listHTTPRoutesForGateway(ctx, gatewayName, "")
	if err != nil {
		return err
	}
	_, err = r.reconcileGatewayListeners(ctx, gatewayName, routes)
	return err
}

// handleGatewayWithoutListeners deals with a Gateway whose desired state has no listeners at all
// (neither ours nor ones added by others).
// Gateway API requires at least one listener, so such a Gateway cannot be updated: it is
// deleted when no HTTPRoutes are attached, otherwise left unchanged until a listener can be
// built for its routes (e.g. once their TLS configuration resolves).
func (r *HTTPRouteReconciler) handleGatewayWithoutListeners(
	ctx context.Context,
	gateway *gatewayv1.Gateway,
	routeCount int,
) (bool, error) {
	logger := log.FromContext(ctx).WithValues("gateway", client.ObjectKeyFromObject(gateway))
	if routeCount > 0 {
		logger.Info("No listener can be built yet for Gateway with HTTPRoutes, leaving it unchanged",
			"routes", routeCount)
		return false, nil
	}
	if keepsWhenEmpty(gateway, r.GatewayGroups, r.KeepSharedGateways) {
		// Gateway API requires a listener, so its last ones stay until an HTTPRoute needs it again.
		logger.Info("Keeping Gateway with no remaining HTTPRoutes unchanged (kept by configuration)")
		return false, nil
	}
	logger.Info("Deleting Gateway with no remaining HTTPRoutes")
	if err := r.Delete(ctx, gateway); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	metrics.GatewayResourcesTotal.WithLabelValues("delete", gateway.Namespace, gateway.Name).Inc()
	return true, r.syncWildcardReferenceGrants(ctx, gateway)
}

// handleHTTPRouteDelete removes listeners/namespaces from Gateway when HTTPRoute is deleted
// With finalizer, we still have access to HTTPRoute spec for surgical cleanup
func (r *HTTPRouteReconciler) handleHTTPRouteDelete(ctx context.Context, httpRoute *gatewayv1.HTTPRoute) error {
	logger := log.FromContext(ctx)

	// Clean up ReferenceGrant for this HTTPRoute's namespace
	if httpRoute.Namespace != r.GatewayNamespace {
		if err := r.cleanupReferenceGrant(ctx, httpRoute.Namespace, httpRoute.Name); err != nil {
			logger.Error(err, "failed to cleanup ReferenceGrant", "namespace", httpRoute.Namespace, "name", httpRoute.Name)
			// Don't fail - continue with Gateway cleanup
		}
	}

	// Get the Gateway name from the HTTPRoute (we can still read spec!)
	gatewayName := r.getGatewayNameFromHTTPRoute(httpRoute)
	if gatewayName == "" {
		logger.V(1).Info("HTTPRoute has no parent gateway reference, nothing to clean up")
		return nil
	}

	// Fetch the Gateway
	gatewayNN := types.NamespacedName{
		Namespace: r.GatewayNamespace,
		Name:      gatewayName,
	}
	gateway := &gatewayv1.Gateway{}
	if err := r.Get(ctx, gatewayNN, gateway); err != nil {
		if apierrors.IsNotFound(err) {
			logger.V(1).Info("Gateway not found, nothing to clean up", "gateway", gatewayNN)
			return nil
		}
		// If the CRD doesn't exist (e.g., Gateway API was uninstalled), treat as success
		if isNoMatchError(err) {
			logger.V(1).Info("Gateway CRD not found (likely uninstalled), skipping cleanup", "gateway", gatewayNN)
			return nil
		}
		return err
	}

	// Check if we can manage this Gateway
	canManage, err := utils.CanUpdateResource(ctx, r.Client, gateway, gatewayNN)
	if err != nil {
		return err
	}
	if !canManage {
		logger.V(1).Info("Cannot manage Gateway, skipping cleanup", "gateway", gatewayNN)
		return nil
	}

	// Schedule debounced Gateway update to handle listener cleanup
	// This batches rapid delete operations (e.g., helm uninstall deleting multiple HTTPRoutes)
	logger.V(1).Info("Scheduling debounced Gateway cleanup", "gateway", gatewayName)
	r.gatewayUpdateDebouncer.scheduleGatewayUpdate(ctx, gatewayName)

	return nil
}

// reconcileGatewayListeners ensures a Gateway has exactly the listeners needed for the given routes
// This is an incremental operation: it only adds/removes what's necessary
func (r *HTTPRouteReconciler) reconcileGatewayListeners(
	ctx context.Context,
	gatewayName string,
	routes []gatewayv1.HTTPRoute,
) (bool, error) {
	logger := log.FromContext(ctx)

	gatewayNN := types.NamespacedName{
		Namespace: r.GatewayNamespace,
		Name:      gatewayName,
	}
	for attempt := 0; attempt < 3; attempt++ {
		gateway := &gatewayv1.Gateway{}
		if err := r.Get(ctx, gatewayNN, gateway); err != nil {
			if apierrors.IsNotFound(err) {
				// Gateway doesn't exist, nothing to do
				return false, nil
			}
			return false, err
		}

		// Check if we can manage this Gateway
		canManage, err := utils.CanUpdateResource(ctx, r.Client, gateway, gatewayNN)
		if err != nil {
			return false, err
		}
		if !canManage {
			logger.V(1).Info("Cannot manage Gateway, skipping reconciliation", "gateway", gatewayNN)
			return false, nil
		}

		// Build desired state: which hostnames should have listeners with which namespaces
		desiredState := r.calculateDesiredListenerState(routes)

		// Update Gateway listeners to match desired state (incremental updates)
		desiredTLS, certMismatches, tlsUnknown := r.buildDesiredListenerTLS(ctx, desiredState, routes)
		source := r.firstSourceIngress(ctx, routes)
		options := r.listenerTLSOptions(source)
		for hostname, tls := range desiredTLS {
			desiredTLS[hostname] = withTLSOptions(tls, options)
		}

		updated := r.removeStaleListeners(gateway, desiredState, logger)
		// The HTTP listener goes before new hostname listeners, so it is not the one left out at the limit.
		if r.ensureHTTPListener(gateway, r.httpListenerNamespaces(routes), logger) {
			updated = true
		}
		if r.applyDesiredListeners(gateway, desiredState, desiredTLS, tlsUnknown, logger) {
			updated = true
		}
		if r.applyConfiguredGatewayAnnotations(ctx, gateway, source) {
			updated = true
		}
		if len(routes) == 0 && onlyHTTPListener(gateway) &&
			!keepsWhenEmpty(gateway, r.GatewayGroups, r.KeepSharedGateways) {
			return r.handleGatewayWithoutListeners(ctx, gateway, 0)
		}
		if len(gateway.Spec.Listeners) == 0 {
			return r.handleGatewayWithoutListeners(ctx, gateway, len(routes))
		}

		desiredMismatch := ""
		if len(certMismatches) > 0 {
			desiredMismatch = strings.Join(certMismatches, "; ")
		}
		if gateway.Annotations == nil {
			gateway.Annotations = make(map[string]string)
		}
		if gateway.Annotations[translator.MismatchedCertAnnotation] != desiredMismatch {
			updated = true
			if desiredMismatch == "" {
				delete(gateway.Annotations, translator.MismatchedCertAnnotation)
			} else {
				gateway.Annotations[translator.MismatchedCertAnnotation] = desiredMismatch
			}
		}

		if updated {
			if err := r.Update(ctx, gateway); err != nil {
				if apierrors.IsConflict(err) {
					backoff := time.Duration(attempt+1) * 200 * time.Millisecond
					logger.V(1).Info("Gateway update conflict, retrying",
						"namespace", gateway.Namespace,
						"name", gateway.Name,
						"backoff", backoff.String())
					time.Sleep(backoff)
					continue
				}
				return false, err
			}
			logger.Info("Reconciled Gateway listeners", "gateway", gatewayNN, "listenerCount", len(gateway.Spec.Listeners))
		}
		if err := r.syncGatewayCompanions(ctx, gateway); err != nil {
			return updated, err
		}

		return updated, nil
	}

	return false, fmt.Errorf("failed to update Gateway after retries")
}

// calculateDesiredListenerState computes which listeners should exist based on HTTPRoutes
func (r *HTTPRouteReconciler) calculateDesiredListenerState(routes []gatewayv1.HTTPRoute) map[string]map[string]bool {
	// hostname -> set of namespaces that need access
	state := make(map[string]map[string]bool)

	for _, route := range routes {
		if attachesToHTTPListener(&route) {
			continue
		}
		for _, hostname := range listenerHostnames(r.WildcardListeners, route.Spec.Hostnames) {
			hostnameStr := string(hostname)
			if _, exists := state[hostnameStr]; !exists {
				state[hostnameStr] = make(map[string]bool)
			}
			state[hostnameStr][route.Namespace] = true
		}
	}

	return state
}

// removeStaleListeners removes our hostname listeners no route needs anymore; listeners added by
// others are kept as is. Returns true if the Gateway was modified.
func (r *HTTPRouteReconciler) removeStaleListeners(
	gateway *gatewayv1.Gateway,
	desiredState map[string]map[string]bool,
	logger logr.Logger,
) bool {
	updated := false
	newListeners := make([]gatewayv1.Listener, 0, len(gateway.Spec.Listeners))
	for _, listener := range gateway.Spec.Listeners {
		if !translator.IsOperatorListener(listener) {
			newListeners = append(newListeners, listener)
			continue
		}
		hostname := string(*listener.Hostname)

		// Keep listener if it's in desired state
		if _, shouldExist := desiredState[hostname]; shouldExist {
			newListeners = append(newListeners, listener)
		} else {
			// Remove listener
			logger.Info("Removing listener (no routes reference it)", "listener", listener.Name, "hostname", hostname)
			updated = true
		}
	}
	gateway.Spec.Listeners = newListeners
	return updated
}

// applyDesiredListeners updates our existing hostname listeners and adds missing ones. Hostnames
// are sorted so that, at the listener limit, the same hostnames are left out on every reconcile.
// Returns true if the Gateway was modified.
func (r *HTTPRouteReconciler) applyDesiredListeners(
	gateway *gatewayv1.Gateway,
	desiredState map[string]map[string]bool,
	desiredTLS map[string]*gatewayv1.ListenerTLSConfig,
	tlsUnknown map[string]bool,
	logger logr.Logger,
) bool {
	updated := false
	hostnames := make([]string, 0, len(desiredState))
	for hostname := range desiredState {
		hostnames = append(hostnames, hostname)
	}
	sort.Strings(hostnames)
	for _, hostname := range hostnames {
		namespaces := desiredState[hostname]
		listenerIdx, blocked := findListenerForHostname(gateway, hostname)
		if blocked {
			logger.Info("Hostname is served by a listener not managed by ingress-doperator, leaving it",
				"hostname", hostname)
			continue
		}

		// Convert namespace set to sorted slice
		namespaceList := make([]string, 0, len(namespaces))
		for ns := range namespaces {
			namespaceList = append(namespaceList, ns)
		}
		sort.Strings(namespaceList)

		if listenerIdx >= 0 {
			// Update existing listener's allowed namespaces
			if r.updateListenerNamespaces(&gateway.Spec.Listeners[listenerIdx], namespaceList) {
				logger.Info("Updated listener namespaces", "listener", gateway.Spec.Listeners[listenerIdx].Name, "namespaces", namespaceList)
				updated = true
			}
			if !tlsUnknown[hostname] {
				if r.updateListenerTLS(&gateway.Spec.Listeners[listenerIdx], desiredTLS[hostname]) {
					logger.Info("Updated listener TLS", "listener", gateway.Spec.Listeners[listenerIdx].Name)
					updated = true
				}
			}
		} else {
			// Add new listener only when TLS is known (safe)
			if !tlsUnknown[hostname] {
				if len(gateway.Spec.Listeners) >= MaxGatewayListeners {
					logListenerLimit(logger, gateway, hostname)
					continue
				}
				listener := r.createListenerWithNamespaces(hostname, namespaceList, desiredTLS[hostname])
				gateway.Spec.Listeners = append(gateway.Spec.Listeners, listener)
				logger.Info("Added new listener", "listener", listener.Name, "hostname", hostname, "namespaces", namespaceList)
				updated = true
			}
		}
	}

	return updated
}

// updateGatewayListeners merges this HTTPRoute into existing Gateway listeners (no removals).
// Hostnames that need a new listener on a Gateway already at MaxGatewayListeners are left out and
// returned as dropped.
func (r *HTTPRouteReconciler) updateGatewayListeners(
	ctx context.Context,
	gateway *gatewayv1.Gateway,
	httpRoute *gatewayv1.HTTPRoute,
	ingress *networkingv1.Ingress,
) (updated bool, dropped []string) {
	logger := log.FromContext(ctx)

	if ingress == nil {
		return false, nil
	}
	if r.HTTPRedirect {
		namespace := r.GatewayNamespace
		if attachesToHTTPListener(httpRoute) {
			namespace = httpRoute.Namespace
		}
		updated = r.addHTTPListenerNamespace(gateway, namespace, logger)
	}
	if attachesToHTTPListener(httpRoute) {
		return updated, nil
	}

	desiredTLS, certMismatches := r.buildTLSForRouteFromIngress(httpRoute, ingress)
	options := r.listenerTLSOptions(ingress)

	for _, hostname := range listenerHostnames(r.WildcardListeners, httpRoute.Spec.Hostnames) {
		hostnameStr := string(hostname)
		tlsConfig := desiredTLS[hostnameStr]
		if wildcard, ok := wildcardTLS(r.WildcardListeners, hostnameStr); ok {
			tlsConfig = wildcard
		}
		tlsConfig = withTLSOptions(tlsConfig, options)
		listenerIdx, blocked := findListenerForHostname(gateway, hostnameStr)
		if blocked {
			logger.Info("Hostname is served by a listener not managed by ingress-doperator, leaving it",
				"hostname", hostnameStr)
			continue
		}

		if listenerIdx >= 0 {
			if r.addNamespaceToListener(&gateway.Spec.Listeners[listenerIdx], httpRoute.Namespace) {
				updated = true
			}
			// Only set TLS if listener doesn't have it yet; keep its tls.options in line with the
			// configured ones, so changed options also reach existing listeners.
			listener := &gateway.Spec.Listeners[listenerIdx]
			if listener.TLS == nil && tlsConfig != nil {
				listener.TLS = tlsConfig
				updated = true
			} else if listener.TLS != nil && !maps.Equal(listener.TLS.Options, options) {
				listener.TLS = withTLSOptions(listener.TLS, options)
				updated = true
			}
		} else {
			if len(gateway.Spec.Listeners) >= MaxGatewayListeners {
				logListenerLimit(logger, gateway, hostnameStr)
				dropped = append(dropped, hostnameStr)
				continue
			}
			listener := r.createListenerWithNamespaces(hostnameStr, []string{httpRoute.Namespace}, tlsConfig)
			gateway.Spec.Listeners = append(gateway.Spec.Listeners, listener)
			updated = true
			logger.Info("Added new listener", "listener", listener.Name, "hostname", hostname)
		}
	}

	if len(certMismatches) > 0 {
		desiredMismatch := strings.Join(certMismatches, "; ")
		if gateway.Annotations == nil {
			gateway.Annotations = make(map[string]string)
		}
		current := gateway.Annotations[translator.MismatchedCertAnnotation]
		merged := translator.MergeCertificateMismatchAnnotation(current, desiredMismatch)
		if merged != current {
			gateway.Annotations[translator.MismatchedCertAnnotation] = merged
			updated = true
		}
	}

	return updated, dropped
}

// MaxGatewayListeners is the Gateway API limit on spec.listeners (MaxItems=64); the API server
// rejects a Gateway update with more.
const MaxGatewayListeners = 64

func logListenerLimit(logger logr.Logger, gateway *gatewayv1.Gateway, hostname string) {
	logger.Info("Gateway is at the listener limit, not adding listener",
		"gateway", gateway.Namespace+"/"+gateway.Name,
		"hostname", hostname,
		"limit", MaxGatewayListeners)
}

// findListenerByHostname finds a listener index by hostname, returns -1 if not found
// findListenerForHostname returns the index of ingress-doperator's listener for hostname, or -1.
// blocked reports that a listener not managed by ingress-doperator already uses the listener name
// or the HTTPS/443/hostname combination ours would need; Gateway API requires both to be unique,
// so in that case ours can neither be updated nor added.
func findListenerForHostname(gateway *gatewayv1.Gateway, hostname string) (idx int, blocked bool) {
	idx = -1
	for i, listener := range gateway.Spec.Listeners {
		if translator.IsOperatorListener(listener) {
			if string(*listener.Hostname) == hostname {
				idx = i
			}
			continue
		}
		sameName := string(listener.Name) == translator.ListenerNameForHostname(hostname)
		sameSlot := listener.Protocol == gatewayv1.HTTPSProtocolType && listener.Port == 443 &&
			listener.Hostname != nil && string(*listener.Hostname) == hostname
		if sameName || sameSlot {
			blocked = true
		}
	}
	return idx, blocked
}

// updateListenerNamespaces updates a listener's allowed namespaces, returns true if changed
func (r *HTTPRouteReconciler) updateListenerNamespaces(listener *gatewayv1.Listener, namespaces []string) bool {
	if listener.AllowedRoutes == nil ||
		listener.AllowedRoutes.Namespaces == nil ||
		listener.AllowedRoutes.Namespaces.Selector == nil {
		return false
	}

	selector := listener.AllowedRoutes.Namespaces.Selector

	if selector.MatchLabels != nil {
		current, ok := selector.MatchLabels[labelSelectorNamespaceKey]
		if len(namespaces) == 1 {
			if !ok || current != namespaces[0] {
				if selector.MatchLabels == nil {
					selector.MatchLabels = make(map[string]string)
				}
				selector.MatchLabels[labelSelectorNamespaceKey] = namespaces[0]
				return true
			}
			return false
		}

		// Convert MatchLabels to MatchExpressions for multiple namespaces
		selector.MatchLabels = nil
		selector.MatchExpressions = []metav1.LabelSelectorRequirement{
			{
				Key:      labelSelectorNamespaceKey,
				Operator: metav1.LabelSelectorOpIn,
				Values:   namespaces,
			},
		}
		return true
	}

	for i := range listener.AllowedRoutes.Namespaces.Selector.MatchExpressions {
		expr := &listener.AllowedRoutes.Namespaces.Selector.MatchExpressions[i]
		if expr.Key == labelSelectorNamespaceKey && expr.Operator == metav1.LabelSelectorOpIn {
			// Check if namespaces changed
			if !stringSlicesEqual(expr.Values, namespaces) {
				expr.Values = namespaces
				return true
			}
			return false
		}
	}

	return false
}

func (r *HTTPRouteReconciler) updateListenerTLS(listener *gatewayv1.Listener, desiredTLS *gatewayv1.ListenerTLSConfig) bool {
	if reflect.DeepEqual(listener.TLS, desiredTLS) {
		return false
	}
	listener.TLS = desiredTLS
	return true
}

// stringSlicesEqual checks if two string slices are equal (assuming both are sorted)
func stringSlicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// createListenerWithNamespaces creates a listener with multiple allowed namespaces
func (r *HTTPRouteReconciler) createListenerWithNamespaces(
	hostname string,
	namespaces []string,
	tlsConfig *gatewayv1.ListenerTLSConfig,
) gatewayv1.Listener {
	from := gatewayv1.NamespacesFromSelector
	return gatewayv1.Listener{
		Name:     gatewayv1.SectionName(translator.ListenerNameForHostname(hostname)),
		Hostname: (*gatewayv1.Hostname)(&hostname),
		Port:     gatewayv1.PortNumber(443),
		Protocol: gatewayv1.HTTPSProtocolType,
		TLS:      tlsConfig,
		AllowedRoutes: &gatewayv1.AllowedRoutes{
			Namespaces: &gatewayv1.RouteNamespaces{
				From: &from,
				Selector: &metav1.LabelSelector{
					MatchExpressions: []metav1.LabelSelectorRequirement{
						{
							Key:      labelSelectorNamespaceKey,
							Operator: metav1.LabelSelectorOpIn,
							Values:   namespaces,
						},
					},
				},
			},
		},
	}
}

// addNamespaceToListener adds a namespace to the listener's allowed routes if not present
func (r *HTTPRouteReconciler) addNamespaceToListener(listener *gatewayv1.Listener, namespace string) bool {
	if listener.AllowedRoutes == nil ||
		listener.AllowedRoutes.Namespaces == nil ||
		listener.AllowedRoutes.Namespaces.Selector == nil {
		return false
	}

	for i := range listener.AllowedRoutes.Namespaces.Selector.MatchExpressions {
		expr := &listener.AllowedRoutes.Namespaces.Selector.MatchExpressions[i]
		if expr.Key == labelSelectorNamespaceKey && expr.Operator == metav1.LabelSelectorOpIn {
			// Check if namespace already exists
			for _, ns := range expr.Values {
				if ns == namespace {
					return false // Already present
				}
			}
			// Add namespace
			expr.Values = append(expr.Values, namespace)
			sort.Strings(expr.Values) // Keep sorted
			return true
		}
	}

	return false
}

// getGatewayNameFromHTTPRoute extracts the Gateway name from HTTPRoute parent refs
func (r *HTTPRouteReconciler) getGatewayNameFromHTTPRoute(httpRoute *gatewayv1.HTTPRoute) string {
	for _, parentRef := range httpRoute.Spec.ParentRefs {
		// Check if namespace matches (or is unset, defaulting to route namespace)
		ns := httpRoute.Namespace
		if parentRef.Namespace != nil {
			ns = string(*parentRef.Namespace)
		}
		if ns == r.GatewayNamespace {
			return string(parentRef.Name)
		}
	}
	return ""
}

// ensureReferenceGrant creates or updates a ReferenceGrant for the HTTPRoute's namespace
// Tracks the HTTPRoute in the source annotation (no ownerReference to avoid premature deletion)
func (r *HTTPRouteReconciler) ensureReferenceGrant(ctx context.Context, httpRoute *gatewayv1.HTTPRoute) error {
	return r.ensureReferenceGrantSource(ctx, httpRoute.Namespace, fmt.Sprintf("%s/%s", httpRoute.Namespace, httpRoute.Name))
}

// ensureReferenceGrantSource makes sure the managed ReferenceGrant letting Gateways read Secrets in
// namespace exists and lists sourceKey among the sources that need it.
func (r *HTTPRouteReconciler) ensureReferenceGrantSource(ctx context.Context, namespace, sourceKey string) error {
	logger := log.FromContext(ctx)

	refGrantName := translator.ReferenceGrantName
	refGrant := &gatewayv1beta1.ReferenceGrant{}
	refGrantNN := types.NamespacedName{
		Namespace: namespace,
		Name:      refGrantName,
	}

	err := r.Get(ctx, refGrantNN, refGrant)
	if err != nil {
		if !apierrors.IsNotFound(err) {
			return err
		}

		// Create new ReferenceGrant
		newRefGrant := &gatewayv1beta1.ReferenceGrant{
			ObjectMeta: metav1.ObjectMeta{
				Name:      refGrantName,
				Namespace: namespace,
				Annotations: map[string]string{
					translator.ManagedByAnnotation: translator.ManagedByValue,
					translator.SourceAnnotation:    sourceKey,
				},
			},
			Spec: gatewayv1beta1.ReferenceGrantSpec{
				From: []gatewayv1beta1.ReferenceGrantFrom{
					{
						Group:     gatewayv1.GroupName,
						Kind:      gatewayKind,
						Namespace: gatewayv1.Namespace(r.GatewayNamespace),
					},
				},
				To: []gatewayv1beta1.ReferenceGrantTo{
					{
						Group: "",
						Kind:  "Secret",
					},
				},
			},
		}

		logger.Info("Creating ReferenceGrant", "namespace", namespace, "name", refGrantName, "source", sourceKey)
		if err := r.Create(ctx, newRefGrant); err != nil {
			if apierrors.IsAlreadyExists(err) {
				// Race condition - retry to update it
				return r.ensureReferenceGrantSource(ctx, namespace, sourceKey)
			}
			return err
		}
		return nil
	}

	// Skip ReferenceGrant not managed by us
	if refGrant.Annotations == nil || refGrant.Annotations[translator.ManagedByAnnotation] != translator.ManagedByValue {
		logger.V(1).Info("ReferenceGrant not managed by us, skipping update", "namespace", namespace, "name", refGrantName)
		return nil
	}

	if refGrant.Annotations == nil {
		refGrant.Annotations = make(map[string]string)
	}

	// ReferenceGrant exists - add this HTTPRoute to sources if not present
	sources := getSourcesFromAnnotation(refGrant.Annotations[translator.SourceAnnotation])
	if !utils.ContainsString(sources, sourceKey) {
		sources = append(sources, sourceKey)
		sort.Strings(sources)
		refGrant.Annotations[translator.SourceAnnotation] = strings.Join(sources, ",")

		logger.Info("Updating ReferenceGrant sources", "namespace", namespace, "name", refGrantName, "addedSource", sourceKey)
		if err := r.Update(ctx, refGrant); err != nil {
			return err
		}
	}

	return nil
}

// cleanupReferenceGrant removes the HTTPRoute from ReferenceGrant sources and deletes if empty
func (r *HTTPRouteReconciler) cleanupReferenceGrant(ctx context.Context, namespace, name string) error {
	return r.removeReferenceGrantSource(ctx, namespace, fmt.Sprintf("%s/%s", namespace, name))
}

// removeReferenceGrantSource removes sourceKey from the sources of the managed ReferenceGrant in
// namespace and deletes the ReferenceGrant once no source is left.
func (r *HTTPRouteReconciler) removeReferenceGrantSource(ctx context.Context, namespace, sourceKey string) error {
	logger := log.FromContext(ctx)

	refGrantName := translator.ReferenceGrantName
	refGrant := &gatewayv1beta1.ReferenceGrant{}
	refGrantNN := types.NamespacedName{
		Namespace: namespace,
		Name:      refGrantName,
	}

	err := r.Get(ctx, refGrantNN, refGrant)
	if err != nil {
		if apierrors.IsNotFound(err) {
			// Already deleted, nothing to do
			return nil
		}
		// If the CRD doesn't exist (e.g., Gateway API was uninstalled), treat as success
		if isNoMatchError(err) {
			logger.V(1).Info("ReferenceGrant CRD not found (likely uninstalled), skipping cleanup", "namespace", namespace)
			return nil
		}
		return err
	}

	// Check if managed by us
	if refGrant.Annotations == nil || refGrant.Annotations[translator.ManagedByAnnotation] != translator.ManagedByValue {
		logger.V(1).Info("ReferenceGrant not managed by us, skipping cleanup", "namespace", namespace)
		return nil
	}

	// Remove this source
	sources := getSourcesFromAnnotation(refGrant.Annotations[translator.SourceAnnotation])
	newSources := utils.RemoveString(sources, sourceKey)

	if len(newSources) == 0 {
		// No more HTTPRoutes use this ReferenceGrant - delete it
		logger.Info("Deleting ReferenceGrant (no HTTPRoutes remain)", "namespace", namespace, "name", refGrantName)
		if err := r.Delete(ctx, refGrant); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
		return nil
	}

	if len(newSources) != len(sources) {
		// Update sources annotation
		refGrant.Annotations[translator.SourceAnnotation] = strings.Join(newSources, ",")
		logger.Info("Updating ReferenceGrant sources", "namespace", namespace, "name", refGrantName, "removedSource", sourceKey)
		if err := r.Update(ctx, refGrant); err != nil {
			return err
		}
	}

	return nil
}

// getSourcesFromAnnotation parses the comma-separated source annotation
func getSourcesFromAnnotation(annotation string) []string {
	if annotation == "" {
		return []string{}
	}
	parts := strings.Split(annotation, ",")
	result := make([]string, 0, len(parts))
	for _, part := range parts {
		trimmed := strings.TrimSpace(part)
		if trimmed != "" {
			result = append(result, trimmed)
		}
	}
	return result
}

// isNoMatchError checks if an error is a NoMatchError (CRD doesn't exist)
func isNoMatchError(err error) bool {
	if err == nil {
		return false
	}
	// Check if it's a NoKindMatchError or NoResourceMatchError
	return apierrors.IsNotFound(err) || strings.Contains(err.Error(), "no matches for kind")
}

func (r *HTTPRouteReconciler) listHTTPRoutesForGateway(
	ctx context.Context,
	gatewayName string,
	excludeKey string,
) ([]gatewayv1.HTTPRoute, error) {
	allRoutes := &gatewayv1.HTTPRouteList{}
	if err := r.List(ctx, allRoutes); err != nil {
		return nil, err
	}

	routes := make([]gatewayv1.HTTPRoute, 0, len(allRoutes.Items))
	for _, route := range allRoutes.Items {
		if !route.DeletionTimestamp.IsZero() || isHTTPSRedirectRoute(&route) {
			continue
		}
		if excludeKey != "" && fmt.Sprintf("%s/%s", route.Namespace, route.Name) == excludeKey {
			continue
		}
		if r.getGatewayNameFromHTTPRoute(&route) != gatewayName {
			continue
		}
		routes = append(routes, route)
	}

	return routes, nil
}

type tlsCandidate struct {
	ingressKey       string
	ingressNamespace string
	originalHost     string
	transformedHost  string
	tlsConfig        *networkingv1.IngressTLS
}

func (r *HTTPRouteReconciler) buildDesiredListenerTLS(
	ctx context.Context,
	desiredState map[string]map[string]bool,
	routes []gatewayv1.HTTPRoute,
) (map[string]*gatewayv1.ListenerTLSConfig, []string, map[string]bool) {
	desiredTLS := make(map[string]*gatewayv1.ListenerTLSConfig, len(desiredState))
	certMismatches := make([]string, 0)
	tlsUnknown := make(map[string]bool)

	trans := translator.New(translator.Config{
		GatewayNamespace:    r.GatewayNamespace,
		HostnameRewriteFrom: r.HostnameRewriteFrom,
		HostnameRewriteTo:   r.HostnameRewriteTo,
	})

	bestCandidates := make(map[string]tlsCandidate)

	for i := range routes {
		route := &routes[i]
		if !r.isManagedByUs(route) {
			continue
		}

		ingress, _, err := r.resolveIngressForHTTPRoute(ctx, route)
		if err != nil {
			for _, host := range route.Spec.Hostnames {
				tlsUnknown[string(host)] = true
			}
			continue
		}
		ingressNamespace, ingressName := ingress.Namespace, ingress.Name

		routeHosts := make(map[string]bool)
		for _, host := range route.Spec.Hostnames {
			routeHosts[string(host)] = true
		}

		for _, rule := range ingress.Spec.Rules {
			if rule.Host == "" {
				continue
			}
			transformed := trans.TransformHostname(rule.Host)
			if !routeHosts[transformed] {
				continue
			}

			tlsConfig := findTLSConfigForHost(ingress, rule.Host)
			if tlsConfig == nil || tlsConfig.SecretName == "" {
				continue
			}

			candidate := tlsCandidate{
				ingressKey:       fmt.Sprintf("%s/%s", ingressNamespace, ingressName),
				ingressNamespace: ingressNamespace,
				originalHost:     rule.Host,
				transformedHost:  transformed,
				tlsConfig:        tlsConfig,
			}

			existing, exists := bestCandidates[transformed]
			if !exists || candidate.ingressKey < existing.ingressKey {
				bestCandidates[transformed] = candidate
			}
		}
	}

	for hostname := range desiredState {
		if tlsConfig, ok := wildcardTLS(r.WildcardListeners, hostname); ok {
			desiredTLS[hostname] = tlsConfig
			continue
		}
		candidate, ok := bestCandidates[hostname]
		if !ok || tlsUnknown[hostname] {
			desiredTLS[hostname] = nil
			continue
		}

		secretName := candidate.tlsConfig.SecretName
		secretNamespace := candidate.ingressNamespace

		if candidate.originalHost != candidate.transformedHost &&
			!trans.CheckCertificateMatch(candidate.originalHost, candidate.transformedHost, candidate.tlsConfig.Hosts) {
			newSecretName := generateSafeSecretName(candidate.ingressNamespace, candidate.transformedHost)
			certMismatches = append(certMismatches,
				fmt.Sprintf("%s->%s: %s/%s->%s/%s",
					candidate.originalHost, candidate.transformedHost,
					candidate.ingressNamespace, candidate.tlsConfig.SecretName,
					r.GatewayNamespace, newSecretName))
			secretName = newSecretName
			secretNamespace = r.GatewayNamespace
		}

		mode := gatewayv1.TLSModeTerminate
		desiredTLS[hostname] = &gatewayv1.ListenerTLSConfig{
			Mode: &mode,
			CertificateRefs: []gatewayv1.SecretObjectReference{
				{
					Name:      gatewayv1.ObjectName(secretName),
					Namespace: (*gatewayv1.Namespace)(&secretNamespace),
				},
			},
		}
	}

	sort.Strings(certMismatches)
	return desiredTLS, certMismatches, tlsUnknown
}

func findTLSConfigForHost(ingress *networkingv1.Ingress, host string) *networkingv1.IngressTLS {
	for _, tls := range ingress.Spec.TLS {
		for _, tlsHost := range tls.Hosts {
			if tlsHost == host {
				return &tls
			}
		}
	}
	return nil
}

// generateSafeSecretName mirrors translator.generateSafeSecretName.
func generateSafeSecretName(namespace, hostname string) string {
	safeName := fmt.Sprintf("automatic-%s-%s-tls",
		strings.ReplaceAll(namespace, ".", "-"),
		strings.ReplaceAll(hostname, ".", "-"))
	if len(safeName) <= translator.MaxK8sNameLength {
		return safeName
	}
	excess := len(safeName) - translator.MaxK8sNameLength
	if excess <= 0 {
		return safeName
	}
	if excess >= len(hostname) {
		return safeName[:translator.MaxK8sNameLength]
	}
	shortHost := hostname[:len(hostname)-excess]
	shortHost = strings.TrimRight(shortHost, "-")
	safeName = fmt.Sprintf("automatic-%s-%s-tls",
		strings.ReplaceAll(namespace, ".", "-"),
		strings.ReplaceAll(shortHost, ".", "-"))
	if len(safeName) > translator.MaxK8sNameLength {
		return safeName[:translator.MaxK8sNameLength]
	}
	return safeName
}

func (r *HTTPRouteReconciler) buildTLSForRouteFromIngress(
	httpRoute *gatewayv1.HTTPRoute,
	ingress *networkingv1.Ingress,
) (map[string]*gatewayv1.ListenerTLSConfig, []string) {
	desiredTLS := make(map[string]*gatewayv1.ListenerTLSConfig)
	certMismatches := make([]string, 0)

	if !r.isManagedByUs(httpRoute) || ingress == nil {
		return desiredTLS, certMismatches
	}

	ingressNamespace := ingress.Namespace

	trans := translator.New(translator.Config{
		GatewayNamespace:    r.GatewayNamespace,
		HostnameRewriteFrom: r.HostnameRewriteFrom,
		HostnameRewriteTo:   r.HostnameRewriteTo,
	})

	routeHosts := make(map[string]bool)
	for _, host := range httpRoute.Spec.Hostnames {
		routeHosts[string(host)] = true
	}

	for _, rule := range ingress.Spec.Rules {
		if rule.Host == "" {
			continue
		}

		transformed := trans.TransformHostname(rule.Host)
		if !routeHosts[transformed] {
			continue
		}

		tlsConfig := findTLSConfigForHost(ingress, rule.Host)
		if tlsConfig == nil || tlsConfig.SecretName == "" {
			continue
		}

		secretName := tlsConfig.SecretName
		secretNamespace := ingressNamespace

		if rule.Host != transformed && !trans.CheckCertificateMatch(rule.Host, transformed, tlsConfig.Hosts) {
			newSecretName := generateSafeSecretName(ingressNamespace, transformed)
			certMismatches = append(certMismatches,
				fmt.Sprintf("%s->%s: %s/%s->%s/%s",
					rule.Host, transformed,
					ingressNamespace, tlsConfig.SecretName,
					r.GatewayNamespace, newSecretName))
			secretName = newSecretName
			secretNamespace = r.GatewayNamespace
		}

		mode := gatewayv1.TLSModeTerminate
		desiredTLS[transformed] = &gatewayv1.ListenerTLSConfig{
			Mode: &mode,
			CertificateRefs: []gatewayv1.SecretObjectReference{
				{
					Name:      gatewayv1.ObjectName(secretName),
					Namespace: (*gatewayv1.Namespace)(&secretNamespace),
				},
			},
		}
	}

	sort.Strings(certMismatches)
	return desiredTLS, certMismatches
}

func (r *HTTPRouteReconciler) resolveIngressForHTTPRoute(
	ctx context.Context,
	httpRoute *gatewayv1.HTTPRoute,
) (*networkingv1.Ingress, string, error) {
	if httpRoute == nil {
		return nil, "", fmt.Errorf("HTTPRoute is nil")
	}

	// Prefer ownerReference when present
	for _, ownerRef := range httpRoute.OwnerReferences {
		if ownerRef.Kind != "Ingress" {
			continue
		}
		if !strings.HasPrefix(ownerRef.APIVersion, "networking.k8s.io/") {
			continue
		}
		ingressNN := types.NamespacedName{
			Namespace: httpRoute.Namespace,
			Name:      ownerRef.Name,
		}
		ingress := &networkingv1.Ingress{}
		if err := r.Get(ctx, ingressNN, ingress); err != nil {
			if apierrors.IsNotFound(err) {
				return nil, fmt.Sprintf("%s/%s", ingressNN.Namespace, ingressNN.Name),
					fmt.Errorf("source Ingress %s/%s not found", ingressNN.Namespace, ingressNN.Name)
			}
			return nil, fmt.Sprintf("%s/%s", ingressNN.Namespace, ingressNN.Name), err
		}
		if err := r.validateIngressForHTTPRoute(ingress); err != nil {
			return nil, fmt.Sprintf("%s/%s", ingressNN.Namespace, ingressNN.Name), err
		}
		return ingress, fmt.Sprintf("%s/%s", ingressNN.Namespace, ingressNN.Name), nil
	}

	// Fallback to annotation
	source := ""
	if httpRoute.Annotations != nil {
		source = httpRoute.Annotations[translator.SourceAnnotation]
	}
	if source == "" {
		return nil, "", fmt.Errorf("missing Ingress ownerReference and source annotation")
	}
	parts := strings.SplitN(source, "/", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return nil, source, fmt.Errorf("invalid source annotation %q", source)
	}
	ingressNN := types.NamespacedName{Namespace: parts[0], Name: parts[1]}
	ingress := &networkingv1.Ingress{}
	if err := r.Get(ctx, ingressNN, ingress); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, source, fmt.Errorf("source Ingress %s not found", source)
		}
		return nil, source, err
	}
	if err := r.validateIngressForHTTPRoute(ingress); err != nil {
		return nil, source, err
	}
	return ingress, source, nil
}

func (r *HTTPRouteReconciler) validateIngressForHTTPRoute(ingress *networkingv1.Ingress) error {
	if ingress == nil {
		return fmt.Errorf("source Ingress is nil")
	}
	// Allow ignored/disabled/removed Ingresses - HTTPRoute should continue functioning
	// even if source Ingress is later marked as ignored. The Ingress object is still
	// readable and provides TLS configuration. The IngressController prevents creating
	// NEW resources from ignored Ingresses, but existing HTTPRoutes remain valid.
	return nil
}

// createInitialGateway creates a minimal Gateway resource carrying the configured annotations.
// ingress selects the --annotations-by-class rules and may be nil.
func (r *HTTPRouteReconciler) createInitialGateway(
	ctx context.Context,
	gatewayName string,
	ingress *networkingv1.Ingress,
) *gatewayv1.Gateway {
	gatewayClassName := r.GatewayClassName
	if gatewayClassName == "" {
		gatewayClassName = "nginx" // Default from CLI flag
	}

	gateway := &gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{
			Name:      gatewayName,
			Namespace: r.GatewayNamespace,
			Annotations: map[string]string{
				translator.ManagedByAnnotation: translator.ManagedByValue,
			},
		},
		Spec: gatewayv1.GatewaySpec{
			GatewayClassName: gatewayv1.ObjectName(gatewayClassName),
			Listeners:        []gatewayv1.Listener{}, // Empty, will be populated by reconciler
		},
	}
	r.applyConfiguredGatewayAnnotations(ctx, gateway, ingress)
	return gateway
}

// applyConfiguredGatewayAnnotations sets DefaultGatewayAnnotations on the Gateway metadata, and
// GatewayInfrastructureAnnotations plus the --annotations-by-class rules matching the class of
// ingress on spec.infrastructure. Existing values for the same keys are overwritten; other
// annotations are left untouched. On a group Gateway, the group's annotations replace those for the
// same keys. A nil ingress skips the class rules. Returns true if the Gateway changed.
func (r *HTTPRouteReconciler) applyConfiguredGatewayAnnotations(
	ctx context.Context,
	gateway *gatewayv1.Gateway,
	ingress *networkingv1.Ingress,
) bool {
	changed := false
	var groupAnnotations, groupInfrastructureAnnotations map[string]string
	if group, ok := isGroupGatewayOf(r.GatewayGroups, ingress, gateway.Name); ok {
		groupAnnotations, groupInfrastructureAnnotations = group.GatewayAnnotations, group.InfrastructureAnnotations
	}
	for key, value := range r.DefaultGatewayAnnotations {
		if _, byGroup := groupAnnotations[key]; byGroup {
			continue
		}
		if current, ok := gateway.Annotations[key]; ok && current == value {
			continue
		}
		if gateway.Annotations == nil {
			gateway.Annotations = make(map[string]string)
		}
		gateway.Annotations[key] = value
		changed = true
	}

	for key, value := range r.desiredInfrastructureAnnotations(ingress) {
		if _, byGroup := groupInfrastructureAnnotations[key]; byGroup {
			continue
		}
		annotationKey := gatewayv1.AnnotationKey(key)
		annotationValue := gatewayv1.AnnotationValue(value)
		if gateway.Spec.Infrastructure == nil {
			gateway.Spec.Infrastructure = &gatewayv1.GatewayInfrastructure{}
		}
		infra := gateway.Spec.Infrastructure
		if current, ok := infra.Annotations[annotationKey]; ok && current == annotationValue {
			continue
		}
		if infra.Annotations == nil {
			infra.Annotations = make(map[gatewayv1.AnnotationKey]gatewayv1.AnnotationValue)
		}
		infra.Annotations[annotationKey] = annotationValue
		changed = true
	}
	if r.applyGatewayParameters(ctx, gateway, ingress) {
		changed = true
	}
	return changed
}

// desiredInfrastructureAnnotations merges GatewayInfrastructureAnnotations with the class rules
// matching ingress; class rules win on conflicting keys.
func (r *HTTPRouteReconciler) desiredInfrastructureAnnotations(ingress *networkingv1.Ingress) map[string]string {
	desired := make(map[string]string, len(r.GatewayInfrastructureAnnotations))
	for key, value := range r.GatewayInfrastructureAnnotations {
		desired[key] = value
	}
	if ingress == nil || len(r.InfrastructureAnnotationsByClass) == 0 {
		return desired
	}
	ingressClass := ingressClassOf(ingress, r.IngressClassEmpty)
	for key, value := range translator.ClassInfrastructureAnnotations(r.InfrastructureAnnotationsByClass, ingressClass) {
		desired[key] = value
	}
	return desired
}

// firstSourceIngress returns the source Ingress of the first route that has one, or nil. All
// Ingresses sharing a Gateway have the same class, so any of them selects the class rules.
func (r *HTTPRouteReconciler) firstSourceIngress(
	ctx context.Context,
	routes []gatewayv1.HTTPRoute,
) *networkingv1.Ingress {
	if len(r.InfrastructureAnnotationsByClass) == 0 && len(r.ListenerTLSOptionsByClass) == 0 &&
		len(r.GatewayGroups) == 0 && len(r.NginxProxyByClass) == 0 {
		return nil
	}
	for i := range routes {
		ingress, _, err := r.resolveIngressForHTTPRoute(ctx, &routes[i])
		if err == nil {
			return ingress
		}
	}
	return nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *HTTPRouteReconciler) SetupWithManager(mgr ctrl.Manager) error {
	// Initialize the debouncer
	r.gatewayUpdateDebouncer = newGatewayUpdateDebouncer(r)

	return ctrl.NewControllerManagedBy(mgr).
		For(&gatewayv1.HTTPRoute{}).
		WithEventFilter(ManagedByIngressDoperatorPredicate()).
		Complete(r)
}

// ManagedByIngressDoperatorPredicate filters events to only process HTTPRoutes managed by ingress-doperator
func ManagedByIngressDoperatorPredicate() predicate.Predicate {
	return predicate.NewPredicateFuncs(func(obj client.Object) bool {
		annotations := obj.GetAnnotations()
		if annotations == nil {
			return false
		}
		managedBy, ok := annotations[translator.ManagedByAnnotation]
		return ok && managedBy == translator.ManagedByValue
	})
}
