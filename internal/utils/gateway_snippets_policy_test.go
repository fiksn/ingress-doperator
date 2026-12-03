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
	"reflect"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

const policyNamespace = "nginx-gateway"

var snippetsPolicyGVK = schema.GroupVersionKind{Group: NginxGatewayGroup, Version: "v1alpha1", Kind: SnippetsPolicyKind}

func snippetsPolicy(name, value string, annotations map[string]string) *unstructured.Unstructured {
	policy := &unstructured.Unstructured{}
	policy.SetGroupVersionKind(snippetsPolicyGVK)
	policy.SetNamespace(policyNamespace)
	policy.SetName(name)
	policy.SetAnnotations(annotations)
	policy.Object["spec"] = map[string]interface{}{
		"targetRefs": []interface{}{map[string]interface{}{
			"group": gatewayv1.GroupName, "kind": "Gateway", "name": "placeholder",
		}},
		"snippets": []interface{}{map[string]interface{}{"context": "http", "value": value}},
	}
	return policy
}

// publicGateway is the Gateway the SnippetsPolicy copies are made for.
func publicGateway() *gatewayv1.Gateway {
	return &gatewayv1.Gateway{ObjectMeta: metav1.ObjectMeta{Namespace: policyNamespace, Name: "public", UID: "public-uid"}}
}

func newPolicyClient(t *testing.T, withCRD bool, objs ...client.Object) (client.Client, *runtime.Scheme) {
	t.Helper()
	crdVersionCache.Delete(SnippetsPolicyCRDName)
	t.Cleanup(func() { crdVersionCache.Delete(SnippetsPolicyCRDName) })
	scheme := runtime.NewScheme()
	if err := gatewayv1.Install(scheme); err != nil {
		t.Fatal(err)
	}
	if err := apiextensionsv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if withCRD {
		objs = append(objs, &apiextensionsv1.CustomResourceDefinition{
			ObjectMeta: metav1.ObjectMeta{Name: SnippetsPolicyCRDName},
			Spec: apiextensionsv1.CustomResourceDefinitionSpec{Versions: []apiextensionsv1.CustomResourceDefinitionVersion{
				{Name: "v1alpha1", Served: true, Storage: true},
			}},
		})
	}
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build(), scheme
}

func getPolicy(t *testing.T, c client.Client, name string) (*unstructured.Unstructured, bool) {
	t.Helper()
	policy := &unstructured.Unstructured{}
	policy.SetGroupVersionKind(snippetsPolicyGVK)
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: policyNamespace, Name: name}, policy); err != nil {
		return nil, false
	}
	return policy, true
}

func policySnippet(t *testing.T, policy *unstructured.Unstructured) string {
	t.Helper()
	snippets, _, _ := unstructured.NestedSlice(policy.Object, "spec", "snippets")
	if len(snippets) != 1 {
		t.Fatalf("snippets = %v, want one", snippets)
	}
	return snippets[0].(map[string]interface{})["value"].(string)
}

func TestSyncGatewaySnippetsPolicies_CopiesTemplatePerGateway(t *testing.T) {
	gateway := publicGateway()
	c, scheme := newPolicyClient(t, true, snippetsPolicy("pq-tls-groups", "ssl_ecdh_curve X25519MLKEM768:X25519;", nil))

	if err := SyncGatewaySnippetsPolicies(context.Background(), c, scheme, gateway, []string{"pq-tls-groups"}); err != nil {
		t.Fatalf("SyncGatewaySnippetsPolicies() error: %v", err)
	}

	copied, ok := getPolicy(t, c, "pq-tls-groups-public")
	if !ok {
		t.Fatal("SnippetsPolicy copy pq-tls-groups-public was not created")
	}
	targets, _, _ := unstructured.NestedSlice(copied.Object, "spec", "targetRefs")
	want := []interface{}{map[string]interface{}{"group": gatewayv1.GroupName, "kind": "Gateway", "name": "public"}}
	if !reflect.DeepEqual(targets, want) {
		t.Errorf("targetRefs = %v, want only the Gateway", targets)
	}
	if got := policySnippet(t, copied); got != "ssl_ecdh_curve X25519MLKEM768:X25519;" {
		t.Errorf("snippet = %q, want the template's", got)
	}
	owners := copied.GetOwnerReferences()
	if !IsManagedByUs(copied) || copied.GetAnnotations()[GatewaySnippetsPolicyAnnotation] != "public" ||
		len(owners) != 1 || owners[0].UID != gateway.UID {
		t.Errorf("copy not managed by and owned by the Gateway: %v %v", copied.GetAnnotations(), owners)
	}
	template, _ := getPolicy(t, c, "pq-tls-groups")
	if targets, _, _ := unstructured.NestedSlice(template.Object, "spec", "targetRefs"); len(targets) != 1 ||
		targets[0].(map[string]interface{})["name"] != "placeholder" {
		t.Errorf("template was modified: %v", targets)
	}
}

func TestSyncGatewaySnippetsPolicies_FollowsTemplateChanges(t *testing.T) {
	gateway := publicGateway()
	c, scheme := newPolicyClient(t, true, snippetsPolicy("tls", "ssl_ecdh_curve auto;", nil))
	ctx := context.Background()
	if err := SyncGatewaySnippetsPolicies(ctx, c, scheme, gateway, []string{"tls"}); err != nil {
		t.Fatal(err)
	}
	template, _ := getPolicy(t, c, "tls")
	template.Object["spec"].(map[string]interface{})["snippets"] = []interface{}{
		map[string]interface{}{"context": "http", "value": "ssl_ecdh_curve X25519;"},
	}
	if err := c.Update(ctx, template); err != nil {
		t.Fatal(err)
	}

	if err := SyncGatewaySnippetsPolicies(ctx, c, scheme, gateway, []string{"tls"}); err != nil {
		t.Fatal(err)
	}

	copied, _ := getPolicy(t, c, "tls-public")
	if got := policySnippet(t, copied); got != "ssl_ecdh_curve X25519;" {
		t.Errorf("copy snippet = %q, want the updated template's", got)
	}
}

func TestSyncGatewaySnippetsPolicies_DeletesOnlyStaleCopiesOfTheGateway(t *testing.T) {
	managedFor := func(gateway string) map[string]string {
		return map[string]string{ManagedByAnnotation: ManagedByValue, GatewaySnippetsPolicyAnnotation: gateway}
	}
	c, scheme := newPolicyClient(t, true,
		snippetsPolicy("tls", "a;", nil),
		snippetsPolicy("tls-public", "a;", managedFor("public")),
		snippetsPolicy("old-public", "a;", managedFor("public")),
		snippetsPolicy("old-private", "a;", managedFor("private")),
		snippetsPolicy("hand-written", "a;", nil),
	)

	if err := SyncGatewaySnippetsPolicies(context.Background(), c, scheme, publicGateway(), []string{"tls"}); err != nil {
		t.Fatalf("SyncGatewaySnippetsPolicies() error: %v", err)
	}

	for name, want := range map[string]bool{
		"tls": true, "tls-public": true, "old-public": false, "old-private": true, "hand-written": true,
	} {
		if _, got := getPolicy(t, c, name); got != want {
			t.Errorf("SnippetsPolicy %s exists = %v, want %v", name, got, want)
		}
	}
}

func TestSyncGatewaySnippetsPolicies_SkipsMissingAndCopiedTemplates(t *testing.T) {
	copyOfOther := snippetsPolicy("tls-private", "a;", map[string]string{
		ManagedByAnnotation: ManagedByValue, GatewaySnippetsPolicyAnnotation: "private",
	})
	c, scheme := newPolicyClient(t, true, copyOfOther)

	err := SyncGatewaySnippetsPolicies(context.Background(), c, scheme, publicGateway(),
		[]string{"missing", "tls-private"})
	if err != nil {
		t.Fatalf("SyncGatewaySnippetsPolicies() error: %v", err)
	}

	for _, name := range []string{"missing-public", "tls-private-public"} {
		if _, ok := getPolicy(t, c, name); ok {
			t.Errorf("SnippetsPolicy %s created from a missing or copied template", name)
		}
	}
}

func TestSyncGatewaySnippetsPolicies_NothingWithoutCRD(t *testing.T) {
	c, scheme := newPolicyClient(t, false)

	if err := SyncGatewaySnippetsPolicies(context.Background(), c, scheme, publicGateway(), []string{"tls"}); err != nil {
		t.Errorf("SyncGatewaySnippetsPolicies() without the CRD error: %v, want nil", err)
	}
}

func TestMatchingTemplates(t *testing.T) {
	rules := []IngressClassSnippetsFilter{
		{Pattern: "*", Name: "tls"},
		{Pattern: "public*", Name: "edge"},
		{Pattern: "public", Name: "tls"},
		{Pattern: "[", Name: "broken"},
	}
	if got := MatchingTemplates(rules, "public-2"); !reflect.DeepEqual(got, []string{"edge", "tls"}) {
		t.Errorf("MatchingTemplates(public-2) = %v, want [edge tls]", got)
	}
	if got := MatchingTemplates(rules, "private"); !reflect.DeepEqual(got, []string{"tls"}) {
		t.Errorf("MatchingTemplates(private) = %v, want [tls]", got)
	}
}
