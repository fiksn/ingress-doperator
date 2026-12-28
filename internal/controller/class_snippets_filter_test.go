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
	"slices"
	"testing"

	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fiksn/ingress-doperator/internal/utils"
)

func routeSnippetsFilters(t *testing.T, r *IngressReconciler, ingress *networkingv1.Ingress) []string {
	t.Helper()
	var names []string
	for _, route := range ingressRoutes(t, r, ingress) {
		for _, rule := range route.Spec.Rules {
			for _, filter := range rule.Filters {
				ref := filter.ExtensionRef
				if ref != nil && string(ref.Kind) == utils.SnippetsFilterKind && !slices.Contains(names, string(ref.Name)) {
					names = append(names, string(ref.Name))
				}
			}
		}
	}
	return names
}

func TestClassSnippetsFilters_NegatedPatternGivesExactlyOne(t *testing.T) {
	rules, err := utils.ParseIngressClassSnippetsFilters("*public*:snippets-a,!*public*:snippets-b")
	if err != nil {
		t.Fatal(err)
	}
	tests := map[string]string{
		"nginx-public":  "snippets-a",
		"nginx-private": "snippets-b",
		"nginx":         "snippets-b",
	}
	for class, want := range tests {
		t.Run(class, func(t *testing.T) {
			ingress := multiHostIngress(hostRule("web.example.com",
				ingressPath("/", networkingv1.PathTypePrefix, "web", numberedPort(80))))
			ingress.Spec.IngressClassName = &class
			r := newTranslationReconciler(t, ingress, snippetsFilterCRD(),
				snippetsFilterObject(testGatewayNamespace, "snippets-a"),
				snippetsFilterObject(testGatewayNamespace, "snippets-b"))
			r.IngressClassSnippetsFilters = rules

			reconcileIngress(t, r, ingress)

			if got := routeSnippetsFilters(t, r, ingress); !slices.Equal(got, []string{want}) {
				t.Errorf("class %s: SnippetsFilters = %v, want [%s]", class, got, want)
			}
		})
	}
}

func snippetsFilterSpec(t *testing.T, filter *unstructured.Unstructured, value string) {
	t.Helper()
	snippets := []interface{}{map[string]interface{}{"context": "http.server.location", "value": value}}
	if err := unstructured.SetNestedSlice(filter.Object, snippets, "spec", "snippets"); err != nil {
		t.Fatal(err)
	}
}

func copiedSnippetsValue(t *testing.T, r *IngressReconciler, namespace, name string) (string, bool) {
	t.Helper()
	filter := snippetsFilterObject(namespace, name)
	err := r.Get(context.Background(), client.ObjectKeyFromObject(filter), filter)
	if apierrors.IsNotFound(err) {
		return "", false
	}
	if err != nil {
		t.Fatal(err)
	}
	snippets, _, _ := unstructured.NestedSlice(filter.Object, "spec", "snippets")
	if len(snippets) != 1 {
		t.Fatalf("copy has snippets %v", snippets)
	}
	value, _ := snippets[0].(map[string]interface{})["value"].(string)
	return value, true
}

// reconcileTemplateEvent runs what the SnippetsFilter watch does for an event on template: it
// reconciles every Ingress the event maps to.
func reconcileTemplateEvent(t *testing.T, r *IngressReconciler, template client.Object) {
	t.Helper()
	for _, req := range r.enqueueIngressesForSnippetsFilter(context.Background(), template) {
		if _, err := r.Reconcile(context.Background(), req); err != nil {
			t.Fatalf("Reconcile(%s) error: %v", req, err)
		}
	}
}

func TestSnippetsFilterTemplate_ChangeAndDeleteReachCopyDespiteReconcileCache(t *testing.T) {
	t.Run("selected by class rule", func(t *testing.T) {
		testTemplateChangeAndDelete(t, func(ingress *networkingv1.Ingress) []utils.IngressClassSnippetsFilter {
			class := "nginx-public"
			ingress.Spec.IngressClassName = &class
			return []utils.IngressClassSnippetsFilter{{Pattern: "*public*", Name: "snippets-a"}}
		})
	})
	t.Run("named in Ingress annotation", func(t *testing.T) {
		testTemplateChangeAndDelete(t, func(ingress *networkingv1.Ingress) []utils.IngressClassSnippetsFilter {
			ingress.Annotations = map[string]string{HTTPRouteSnippetsFilterAnnotation: "snippets-a"}
			return nil
		})
	})
}

// testTemplateChangeAndDelete checks that a change and the deletion of the template reach the
// Ingress's copy with the reconcile cache on; selectTemplate makes the Ingress use the template and
// returns the class rules that does.
func testTemplateChangeAndDelete(
	t *testing.T,
	selectTemplate func(*networkingv1.Ingress) []utils.IngressClassSnippetsFilter,
) {
	t.Helper()
	ingress := multiHostIngress(hostRule("web.example.com",
		ingressPath("/", networkingv1.PathTypePrefix, "web", numberedPort(80))))
	ingress.UID = "uid-web"
	template := snippetsFilterObject(testGatewayNamespace, "snippets-a")
	snippetsFilterSpec(t, template, "deny 192.0.2.1;")
	rules := selectTemplate(ingress)
	r := newTranslationReconciler(t, ingress, snippetsFilterCRD(), template)
	r.IngressClassSnippetsFilters = rules
	r.ReconcileCache = map[string]utils.ReconcileCacheEntry{}

	reconcileIngress(t, r, ingress)
	if got, ok := copiedSnippetsValue(t, r, ingress.Namespace, "snippets-a"); !ok || got != "deny 192.0.2.1;" {
		t.Fatalf("initial copy = %q (exists %v)", got, ok)
	}

	if err := r.Get(context.Background(), client.ObjectKeyFromObject(template), template); err != nil {
		t.Fatal(err)
	}
	snippetsFilterSpec(t, template, "deny 192.0.2.2;")
	if err := r.Update(context.Background(), template); err != nil {
		t.Fatal(err)
	}
	reconcileTemplateEvent(t, r, template)
	if got, _ := copiedSnippetsValue(t, r, ingress.Namespace, "snippets-a"); got != "deny 192.0.2.2;" {
		t.Errorf("copy after template change = %q, want the new snippet", got)
	}

	if err := r.Delete(context.Background(), template); err != nil {
		t.Fatal(err)
	}
	reconcileTemplateEvent(t, r, template)
	if _, ok := copiedSnippetsValue(t, r, ingress.Namespace, "snippets-a"); ok {
		t.Error("copy still exists after the template was deleted")
	}
	if got := routeSnippetsFilters(t, r, ingress); len(got) != 0 {
		t.Errorf("HTTPRoute still references %v after the template was deleted", got)
	}
}
