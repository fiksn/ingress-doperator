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

package utils

import (
	"context"
	"fmt"
	"path/filepath"
	"sort"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// GatewaySnippetsPolicyAnnotation names the Gateway a SnippetsPolicy copy was made for.
const GatewaySnippetsPolicyAnnotation = "ingress-doperator.fiction.si/gateway"

// GatewaySnippetsPolicyName returns the name of the copy of a SnippetsPolicy template for a Gateway.
func GatewaySnippetsPolicyName(template, gateway string) string {
	return truncateK8sName(template + "-" + gateway)
}

// MatchingTemplates returns the sorted, distinct names of the rules whose glob pattern matches name.
func MatchingTemplates(rules []IngressClassSnippetsFilter, name string) []string {
	seen := make(map[string]bool)
	var names []string
	for _, rule := range rules {
		if ok, err := filepath.Match(rule.Pattern, name); err != nil || !ok || seen[rule.Name] {
			continue
		}
		seen[rule.Name] = true
		names = append(names, rule.Name)
	}
	sort.Strings(names)
	return names
}

// SyncGatewaySnippetsPolicies keeps, for each SnippetsPolicy template in the Gateway's namespace,
// a copy named <template>-<gateway> whose targetRefs is only the Gateway and which the Gateway
// owns, so it is deleted with it. Copies made for the Gateway from templates no longer listed are
// deleted. Missing templates are logged and skipped. Nothing is done when the SnippetsPolicy CRD
// is not installed.
func SyncGatewaySnippetsPolicies(
	ctx context.Context,
	c client.Client,
	scheme *runtime.Scheme,
	gateway *gatewayv1.Gateway,
	templates []string,
) error {
	version, ok, err := getCRDVersion(ctx, c, SnippetsPolicyCRDName)
	if err != nil || !ok {
		return err
	}
	gvk := schema.GroupVersionKind{Group: NginxGatewayGroup, Version: version, Kind: SnippetsPolicyKind}
	desired := make(map[string]bool, len(templates))
	for _, template := range templates {
		name, err := applyGatewaySnippetsPolicy(ctx, c, scheme, gvk, gateway, template)
		if err != nil {
			return err
		}
		if name != "" {
			desired[name] = true
		}
	}
	return deleteStaleGatewaySnippetsPolicies(ctx, c, gvk, gateway, desired)
}

func applyGatewaySnippetsPolicy(
	ctx context.Context,
	c client.Client,
	scheme *runtime.Scheme,
	gvk schema.GroupVersionKind,
	gateway *gatewayv1.Gateway,
	template string,
) (string, error) {
	source := &unstructured.Unstructured{}
	source.SetGroupVersionKind(gvk)
	err := c.Get(ctx, types.NamespacedName{Namespace: gateway.Namespace, Name: template}, source)
	if apierrors.IsNotFound(err) {
		log.FromContext(ctx).Info("SnippetsPolicy template not found, skipping",
			"namespace", gateway.Namespace, "name", template, "gateway", gateway.Name)
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if IsManagedByUs(source) {
		log.FromContext(ctx).Info("SnippetsPolicy template is a copy made by ingress-doperator, skipping",
			"namespace", gateway.Namespace, "name", template)
		return "", nil
	}
	spec, _, _ := unstructured.NestedMap(source.Object, "spec")
	if spec == nil {
		spec = make(map[string]interface{})
	}
	spec["targetRefs"] = []interface{}{map[string]interface{}{
		"group": gatewayv1.GroupName,
		"kind":  "Gateway",
		"name":  gateway.Name,
	}}

	name := GatewaySnippetsPolicyName(template, gateway.Name)
	desired := &unstructured.Unstructured{}
	desired.SetGroupVersionKind(gvk)
	desired.SetNamespace(gateway.Namespace)
	desired.SetName(name)
	desired.SetAnnotations(map[string]string{GatewaySnippetsPolicyAnnotation: gateway.Name})
	desired.Object["spec"] = spec
	applied, err := applyManagedResource(ctx, c, scheme, gateway, desired, gateway.Namespace+"/"+template)
	if err != nil || !applied {
		return "", err
	}
	return name, nil
}

func deleteStaleGatewaySnippetsPolicies(
	ctx context.Context,
	c client.Client,
	gvk schema.GroupVersionKind,
	gateway *gatewayv1.Gateway,
	desired map[string]bool,
) error {
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(gvk.GroupVersion().WithKind(gvk.Kind + "List"))
	if err := c.List(ctx, list, client.InNamespace(gateway.Namespace)); err != nil {
		return fmt.Errorf("failed to list SnippetsPolicies: %w", err)
	}
	for i := range list.Items {
		policy := &list.Items[i]
		if desired[policy.GetName()] || !IsManagedByUs(policy) ||
			policy.GetAnnotations()[GatewaySnippetsPolicyAnnotation] != gateway.Name {
			continue
		}
		log.FromContext(ctx).Info("Deleting SnippetsPolicy copy no longer configured for the Gateway",
			"namespace", policy.GetNamespace(), "name", policy.GetName(), "gateway", gateway.Name)
		if err := c.Delete(ctx, policy); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("failed to delete SnippetsPolicy %s/%s: %w", policy.GetNamespace(), policy.GetName(), err)
		}
	}
	return nil
}
