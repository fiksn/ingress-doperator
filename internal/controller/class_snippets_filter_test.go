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
	"slices"
	"testing"

	networkingv1 "k8s.io/api/networking/v1"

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
