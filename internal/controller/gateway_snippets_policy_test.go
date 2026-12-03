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
	"reflect"
	"sort"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/fiksn/ingress-doperator/internal/utils"
)

const pqTemplate = "pq-tls-groups"

func snippetsPolicyTemplate(name string, annotations map[string]string) *unstructured.Unstructured {
	policy := &unstructured.Unstructured{}
	policy.SetGroupVersionKind(schema.GroupVersionKind{
		Group: utils.NginxGatewayGroup, Version: "v1alpha1", Kind: utils.SnippetsPolicyKind,
	})
	policy.SetNamespace(testGatewayNamespace)
	policy.SetName(name)
	policy.SetAnnotations(annotations)
	policy.Object["spec"] = map[string]interface{}{
		"targetRefs": []interface{}{map[string]interface{}{
			"group": gatewayv1.GroupName, "kind": "Gateway", "name": "template",
		}},
		"snippets": []interface{}{map[string]interface{}{"context": "http", "value": "ssl_ecdh_curve " + pqCurves + ";"}},
	}
	return policy
}

func snippetsPolicyCRD() *apiextensionsv1.CustomResourceDefinition {
	return &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: utils.SnippetsPolicyCRDName},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{Versions: []apiextensionsv1.CustomResourceDefinitionVersion{
			{Name: "v1alpha1", Served: true, Storage: true},
		}},
	}
}

func newGatewaySnippetsPolicyReconciler(t *testing.T, objs ...client.Object) *GatewaySnippetsPolicyReconciler {
	t.Helper()
	base := newTranslationReconciler(t, append(objs, snippetsPolicyCRD())...)
	return &GatewaySnippetsPolicyReconciler{
		Client:           base.Client,
		Scheme:           base.Scheme,
		GatewayNamespace: testGatewayNamespace,
		Templates: []utils.IngressClassSnippetsFilter{
			{Pattern: "public*", Name: pqTemplate},
		},
	}
}

func hasSnippetsPolicy(t *testing.T, r *GatewaySnippetsPolicyReconciler, name string) bool {
	t.Helper()
	policy := snippetsPolicyTemplate(name, nil)
	return r.Get(context.Background(), types.NamespacedName{Namespace: testGatewayNamespace, Name: name}, policy) == nil
}

func reconcileGateway(t *testing.T, r *GatewaySnippetsPolicyReconciler, name string) {
	t.Helper()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: testGatewayNamespace, Name: name}}
	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("Reconcile(%s) error: %v", name, err)
	}
}

func TestGatewaySnippetsPolicyReconciler_CopiesForManagedMatchingGateways(t *testing.T) {
	r := newGatewaySnippetsPolicyReconciler(t,
		snippetsPolicyTemplate(pqTemplate, nil),
		testGateway("public-2", true, "a.example.com"),
		testGateway("public-foreign", false, "b.example.com"),
		testGateway("private", true, "c.example.com"),
	)

	for _, name := range []string{"public-2", "public-foreign", "private", "missing"} {
		reconcileGateway(t, r, name)
	}

	for name, want := range map[string]bool{
		pqTemplate + "-public-2":       true,
		pqTemplate + "-public-foreign": false,
		pqTemplate + "-private":        false,
	} {
		if got := hasSnippetsPolicy(t, r, name); got != want {
			t.Errorf("SnippetsPolicy %s exists = %v, want %v", name, got, want)
		}
	}
}

func requestedGateways(requests []reconcile.Request) []string {
	names := make([]string, 0, len(requests))
	for _, req := range requests {
		names = append(names, req.Name)
	}
	sort.Strings(names)
	return names
}

func TestGatewaySnippetsPolicyReconciler_MapsPolicyChangesToGateways(t *testing.T) {
	r := newGatewaySnippetsPolicyReconciler(t,
		testGateway("public", true, "a.example.com"),
		testGateway("public-2", true, "b.example.com"),
		testGateway("public-foreign", false, "c.example.com"),
		testGateway("private", true, "d.example.com"),
	)
	ctx := context.Background()

	tests := []struct {
		name   string
		policy *unstructured.Unstructured
		want   []string
	}{
		{name: "template", policy: snippetsPolicyTemplate(pqTemplate, nil), want: []string{"public", "public-2"}},
		{name: "unrelated policy", policy: snippetsPolicyTemplate("other", nil), want: []string{}},
		{name: "copy", want: []string{"public-2"}, policy: snippetsPolicyTemplate(pqTemplate+"-public-2", map[string]string{
			utils.ManagedByAnnotation: utils.ManagedByValue, utils.GatewaySnippetsPolicyAnnotation: "public-2",
		})},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := requestedGateways(r.gatewaysForSnippetsPolicy(ctx, tt.policy)); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("gatewaysForSnippetsPolicy() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestGatewaySnippetsPolicyReconciler_RestoresDeletedCopy(t *testing.T) {
	r := newGatewaySnippetsPolicyReconciler(t, snippetsPolicyTemplate(pqTemplate, nil), testGateway("public", true, "a.example.com"))
	reconcileGateway(t, r, "public")
	copied := snippetsPolicyTemplate(pqTemplate+"-public", nil)
	if err := r.Delete(context.Background(), copied); err != nil {
		t.Fatalf("failed to delete copy: %v", err)
	}

	for _, req := range r.gatewaysForSnippetsPolicy(context.Background(), copiedWithAnnotations("public")) {
		reconcileGateway(t, r, req.Name)
	}

	if !hasSnippetsPolicy(t, r, pqTemplate+"-public") {
		t.Error("deleted copy was not restored")
	}
}

// copiedWithAnnotations is the copy of pqTemplate for gateway as a delete event carries it.
func copiedWithAnnotations(gateway string) *unstructured.Unstructured {
	return snippetsPolicyTemplate(pqTemplate+"-"+gateway, map[string]string{
		utils.ManagedByAnnotation: utils.ManagedByValue, utils.GatewaySnippetsPolicyAnnotation: gateway,
	})
}
