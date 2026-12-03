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

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlbuilder "sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/fiksn/ingress-doperator/internal/utils"
)

// GatewaySnippetsPolicyReconciler keeps, for every Gateway ingress-doperator manages, a copy of
// each SnippetsPolicy template that --gateway-snippets-policy maps to the Gateway's name (see
// utils.SyncGatewaySnippetsPolicies). A Gateway is synced when it is created or its spec changes,
// when one of its templates changes or is deleted, and when one of its copies is changed or
// deleted by someone else.
type GatewaySnippetsPolicyReconciler struct {
	client.Client
	Scheme           *runtime.Scheme
	GatewayNamespace string
	// Templates maps Gateway name glob patterns to SnippetsPolicy template names.
	Templates []utils.IngressClassSnippetsFilter
}

// Reconcile syncs the SnippetsPolicy copies of one Gateway.
func (r *GatewaySnippetsPolicyReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	gateway := &gatewayv1.Gateway{}
	if err := r.Get(ctx, req.NamespacedName, gateway); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !gateway.DeletionTimestamp.IsZero() || !utils.IsManagedByUs(gateway) {
		return ctrl.Result{}, nil
	}
	templates := utils.MatchingTemplates(r.Templates, gateway.Name)
	if err := utils.SyncGatewaySnippetsPolicies(ctx, r.Client, r.Scheme, gateway, templates); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to sync SnippetsPolicies of Gateway %s: %w", req.Name, err)
	}
	return ctrl.Result{}, nil
}

// gatewaysForSnippetsPolicy maps a changed SnippetsPolicy to the Gateways to sync: the Gateway a
// copy was made for, or every managed Gateway whose name matches a pattern for the template.
func (r *GatewaySnippetsPolicyReconciler) gatewaysForSnippetsPolicy(
	ctx context.Context,
	policy client.Object,
) []reconcile.Request {
	if utils.IsManagedByUs(policy) {
		gateway := policy.GetAnnotations()[utils.GatewaySnippetsPolicyAnnotation]
		if gateway == "" {
			return nil
		}
		return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: r.GatewayNamespace, Name: gateway}}}
	}
	gateways := &gatewayv1.GatewayList{}
	if err := r.List(ctx, gateways, client.InNamespace(r.GatewayNamespace)); err != nil {
		log.FromContext(ctx).Error(err, "failed to list Gateways for SnippetsPolicy template", "name", policy.GetName())
		return nil
	}
	var requests []reconcile.Request
	for i := range gateways.Items {
		gateway := &gateways.Items[i]
		if !utils.IsManagedByUs(gateway) {
			continue
		}
		for _, template := range utils.MatchingTemplates(r.Templates, gateway.Name) {
			if template == policy.GetName() {
				requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(gateway)})
				break
			}
		}
	}
	return requests
}

// SetupWithManager registers the controller. Without the SnippetsPolicy CRD (NGINX Gateway Fabric
// with SnippetsPolicy support) there is nothing to copy, so the controller is not started.
func (r *GatewaySnippetsPolicyReconciler) SetupWithManager(mgr ctrl.Manager) error {
	ctx := context.Background()
	version, ok, err := utils.GetCRDVersion(ctx, mgr.GetAPIReader(), utils.SnippetsPolicyCRDName)
	if err != nil {
		return fmt.Errorf("failed to look up the SnippetsPolicy CRD: %w", err)
	}
	if !ok {
		log.FromContext(ctx).Info("SnippetsPolicy CRD not installed, --gateway-snippets-policy has no effect")
		return nil
	}
	policy := &unstructured.Unstructured{}
	policy.SetGroupVersionKind(schema.GroupVersionKind{
		Group: utils.NginxGatewayGroup, Version: version, Kind: utils.SnippetsPolicyKind,
	})
	inGatewayNamespace := predicate.NewPredicateFuncs(func(obj client.Object) bool {
		return obj.GetNamespace() == r.GatewayNamespace
	})
	return ctrl.NewControllerManagedBy(mgr).
		Named("gateway-snippets-policy").
		For(&gatewayv1.Gateway{}, ctrlbuilder.WithPredicates(inGatewayNamespace, predicate.GenerationChangedPredicate{})).
		Watches(policy, handler.EnqueueRequestsFromMapFunc(r.gatewaysForSnippetsPolicy),
			ctrlbuilder.WithPredicates(inGatewayNamespace)).
		Complete(r)
}
