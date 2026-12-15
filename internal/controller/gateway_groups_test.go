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
	"strings"
	"testing"

	networkingv1 "k8s.io/api/networking/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/fiksn/ingress-doperator/internal/translator"
	"github.com/fiksn/ingress-doperator/internal/utils"
)

const (
	instanceLabel   = "app.kubernetes.io/instance"
	groupNginxProxy = "review-nginx-proxy"
)

func reviewGroups() []GatewayGroup {
	return []GatewayGroup{{
		Name: "review", Patterns: []string{"review-apps/*", "preview/*"},
		FromLabel: true, Key: instanceLabel, NginxProxy: groupNginxProxy,
	}}
}

func TestParseGatewayGroup(t *testing.T) {
	group, err := ParseGatewayGroup("review; review-apps/*, preview/* ;label:" + instanceLabel + ";" + groupNginxProxy)
	if err != nil {
		t.Fatalf("ParseGatewayGroup() error: %v", err)
	}
	want := GatewayGroup{Name: "review", Patterns: []string{"review-apps/*", "preview/*"},
		FromLabel: true, Key: instanceLabel, NginxProxy: groupNginxProxy}
	if group.Name != want.Name || strings.Join(group.Patterns, ",") != strings.Join(want.Patterns, ",") ||
		group.FromLabel != want.FromLabel || group.Key != want.Key || group.NginxProxy != want.NginxProxy {
		t.Errorf("ParseGatewayGroup() = %+v, want %+v", group, want)
	}
	if group, err := ParseGatewayGroup("qa;qa/*;annotation:example.com/branch"); err != nil || group.FromLabel ||
		group.NginxProxy != "" {
		t.Errorf("ParseGatewayGroup() without NginxProxy = %+v, %v", group, err)
	}
	if group, err := ParseGatewayGroup("dedicated;prod/api-*;ingress"); err != nil || !group.ByIngress || group.Key != "" ||
		group.KeepGateways {
		t.Errorf("ParseGatewayGroup() by ingress = %+v, %v", group, err)
	}
	if group, err := ParseGatewayGroup("dedicated;prod/api-*;ingress;;keep"); err != nil || !group.KeepGateways ||
		group.NginxProxy != "" {
		t.Errorf("ParseGatewayGroup() with keep = %+v, %v", group, err)
	}
	if group, err := ParseGatewayGroup("dedicated;prod/api-*;ingress;" + groupNginxProxy + ";"); err != nil ||
		group.KeepGateways || group.NginxProxy != groupNginxProxy {
		t.Errorf("ParseGatewayGroup() with an empty keep field = %+v, %v", group, err)
	}

	for _, raw := range []string{
		"review;review-apps/*",                                // no group-by
		"Review;review-apps/*;label:" + instanceLabel,         // name not a DNS label
		"review;review-apps;label:" + instanceLabel,           // pattern without namespace/name
		"review;;label:" + instanceLabel,                      // no pattern
		"review;review-apps/*;tag:" + instanceLabel,           // unknown source
		"review;review-apps/*;label:not a key",                // invalid key
		"review;review-apps/*;label:" + instanceLabel + ";A_", // invalid NginxProxy name
		"review;review-apps/[;label:" + instanceLabel,         // invalid glob
		"review;review-apps/*;ingress;;yes",                   // keep field other than keep
		"review;review-apps/*;ingress;;keep;extra",            // too many fields
	} {
		if _, err := ParseGatewayGroup(raw); err == nil {
			t.Errorf("ParseGatewayGroup(%q) accepted an invalid group", raw)
		}
	}
	if err := ValidateGatewayGroups([]GatewayGroup{{Name: "a"}, {Name: "a"}}); err == nil {
		t.Error("ValidateGatewayGroups() accepted duplicate names")
	}
}

func TestGroupGatewayName(t *testing.T) {
	name := groupGatewayName("review", "Feature/X_1")
	if !strings.HasPrefix(name, "review-feature-x-1-") || len(name) != len("review-feature-x-1-")+gatewayNameHashLength {
		t.Errorf("groupGatewayName() = %q, want review-feature-x-1-<hash>", name)
	}
	if groupGatewayName("review", "Feature/X_1") != name {
		t.Error("groupGatewayName() is not stable")
	}
	if groupGatewayName("review", "feature-x-1") == name {
		t.Error("values that sanitize alike must get different names")
	}
	if long := groupGatewayName("review", strings.Repeat("branch", 20)); len(long) > maxGatewayNameLength {
		t.Errorf("groupGatewayName() = %q is longer than %d", long, maxGatewayNameLength)
	}
}

func nginxProxyCRD() *apiextensionsv1.CustomResourceDefinition {
	return &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: nginxProxyCRDName},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{Versions: []apiextensionsv1.CustomResourceDefinitionVersion{
			{Name: "v1alpha2", Served: true, Storage: true},
		}},
	}
}

// groupProxy is the NginxProxy the review group references.
func groupProxy() *unstructured.Unstructured {
	proxy := &unstructured.Unstructured{}
	proxy.SetGroupVersionKind(schema.GroupVersionKind{Group: utils.NginxGatewayGroup, Version: "v1alpha2", Kind: nginxProxyKind})
	proxy.SetNamespace(testGatewayNamespace)
	proxy.SetName(groupNginxProxy)
	return proxy
}

func groupIngress(namespace, name, instance string) *networkingv1.Ingress {
	ingress := multiHostIngress(hostRule(name+".example.com", ingressPath("/", networkingv1.PathTypePrefix, "web", numberedPort(80))))
	ingress.Namespace, ingress.Name = namespace, name
	ingress.UID = k8stypes.UID("uid-" + namespace + "-" + name)
	if instance != "" {
		ingress.Labels = map[string]string{instanceLabel: instance}
	}
	return ingress
}

func parentGatewayOf(t *testing.T, r *IngressReconciler, ingress *networkingv1.Ingress) string {
	t.Helper()
	return string(ingressRoutes(t, r, ingress)[0].Spec.ParentRefs[0].Name)
}

func TestGatewayGroups_OneGatewayPerValueAcrossNamespaces(t *testing.T) {
	webX := groupIngress("review-apps", "web", "feature-x")
	apiX := groupIngress("preview", "api", "feature-x")
	webY := groupIngress("review-apps", "web-y", "feature-y")
	r := newTranslationReconciler(t, webX, apiX, webY, nginxProxyCRD(), groupProxy())
	r.GatewayGroups = reviewGroups()

	for _, ingress := range []*networkingv1.Ingress{webX, apiX, webY} {
		if result := reconcileIngress(t, r, ingress); result.RequeueAfter != 0 {
			t.Errorf("Ingress %s requeued after %v, want no retry", ingress.Name, result.RequeueAfter)
		}
	}

	gatewayX := groupGatewayName("review", "feature-x")
	if got := parentGatewayOf(t, r, webX); got != gatewayX {
		t.Errorf("review-apps/web attaches to %s, want %s", got, gatewayX)
	}
	if got := parentGatewayOf(t, r, apiX); got != gatewayX {
		t.Errorf("preview/api attaches to %s, want the same group Gateway %s", got, gatewayX)
	}
	if got, want := parentGatewayOf(t, r, webY), groupGatewayName("review", "feature-y"); got != want {
		t.Errorf("review-apps/web-y attaches to %s, want %s", got, want)
	}

	gateway, ok := getGatewayFrom(t, r.Client, gatewayX)
	if !ok {
		t.Fatalf("group Gateway %s was not created", gatewayX)
	}
	if gateway.Annotations[GatewayGroupAnnotation] != "review" {
		t.Errorf("Gateway annotations = %v, want the group marker", gateway.Annotations)
	}
	ref := gateway.Spec.Infrastructure.ParametersRef
	if ref == nil || ref.Kind != nginxProxyKind || ref.Name != groupNginxProxy || ref.Group != utils.NginxGatewayGroup {
		t.Errorf("parametersRef = %+v, want NginxProxy %s", ref, groupNginxProxy)
	}
}

func TestGatewayGroups_FallbackToClassGateway(t *testing.T) {
	tests := []struct {
		name      string
		ingress   *networkingv1.Ingress
		objs      []client.Object
		wantRetry bool
		warning   string
	}{
		{name: "label missing", ingress: groupIngress("review-apps", "web", ""),
			objs: []client.Object{nginxProxyCRD(), groupProxy()}, warning: "GatewayGroupValueMissing"},
		{name: "NginxProxy missing", ingress: groupIngress("review-apps", "web", "feature-x"),
			objs: []client.Object{nginxProxyCRD()}, wantRetry: true, warning: "GatewayGroupNginxProxyMissing"},
		{name: "not in a group", ingress: groupIngress("production", "web", "feature-x"),
			objs: []client.Object{nginxProxyCRD(), groupProxy()}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			recorder := events.NewFakeRecorder(20)
			r := newTranslationReconciler(t, append([]client.Object{tt.ingress}, tt.objs...)...)
			r.Recorder = recorder
			r.GatewayGroups = reviewGroups()

			result := reconcileIngress(t, r, tt.ingress)

			if got, want := parentGatewayOf(t, r, tt.ingress), r.gatewayNameFor(tt.ingress); got != want {
				t.Errorf("attaches to %s, want the class Gateway %s", got, want)
			}
			if (result.RequeueAfter == gatewayGroupRetryInterval) != tt.wantRetry {
				t.Errorf("RequeueAfter = %v, want retry %v", result.RequeueAfter, tt.wantRetry)
			}
			got := drainEvents(recorder)
			if tt.warning != "" && !strings.Contains(got, "Warning "+tt.warning) {
				t.Errorf("no %s warning:\n%s", tt.warning, got)
			}
			if tt.warning == "" && strings.Contains(got, "GatewayGroup") {
				t.Errorf("unexpected group warning:\n%s", got)
			}
		})
	}
}

func TestGatewayGroups_WithoutNginxProxyNoParametersRef(t *testing.T) {
	ingress := groupIngress("qa", "web", "feature-x")
	r := newTranslationReconciler(t, ingress)
	r.GatewayGroups = []GatewayGroup{{Name: "qa", Patterns: []string{"qa/*"}, FromLabel: true, Key: instanceLabel}}

	reconcileIngress(t, r, ingress)

	gateway, ok := getGatewayFrom(t, r.Client, groupGatewayName("qa", "feature-x"))
	if !ok {
		t.Fatal("group Gateway was not created")
	}
	if gateway.Spec.Infrastructure != nil && gateway.Spec.Infrastructure.ParametersRef != nil {
		t.Errorf("parametersRef = %+v, want none for a group without NginxProxy", gateway.Spec.Infrastructure.ParametersRef)
	}
}

func TestGatewayGroups_ByIngressGivesEachIngressItsGateway(t *testing.T) {
	api := groupIngress("prod", "api-a", "")
	other := groupIngress("prod", "api-b", "")
	r := newTranslationReconciler(t, api, other)
	r.GatewayGroups = []GatewayGroup{{Name: "dedicated", Patterns: []string{"prod/api-*"}, ByIngress: true}}

	reconcileIngress(t, r, api)
	reconcileIngress(t, r, other)

	gatewayA, gatewayB := parentGatewayOf(t, r, api), parentGatewayOf(t, r, other)
	if gatewayA != groupGatewayName("dedicated", "prod/api-a") || gatewayB != groupGatewayName("dedicated", "prod/api-b") {
		t.Errorf("Gateways = %s, %s; want one per Ingress", gatewayA, gatewayB)
	}
	if !strings.HasPrefix(gatewayA, "dedicated-prod-api-a-") {
		t.Errorf("Gateway name %s, want dedicated-prod-api-a-<hash>", gatewayA)
	}
}

func TestGatewayGroups_FirstMatchingGroupWins(t *testing.T) {
	ingress := groupIngress("review-apps", "web", "feature-x")
	r := newTranslationReconciler(t, ingress)
	r.GatewayGroups = []GatewayGroup{
		{Name: "first", Patterns: []string{"review-apps/web"}, ByIngress: true},
		{Name: "second", Patterns: []string{"review-apps/*"}, FromLabel: true, Key: instanceLabel},
	}

	reconcileIngress(t, r, ingress)

	if got, want := parentGatewayOf(t, r, ingress), groupGatewayName("first", "review-apps/web"); got != want {
		t.Errorf("attaches to %s, want the first matching group's Gateway %s", got, want)
	}
}

func TestKeepGateways_FollowGroupAndSharedSettings(t *testing.T) {
	groupGateway := func(name, group string) *gatewayv1.Gateway {
		gateway := testGateway(name, true, name+".example.com")
		gateway.Annotations[GatewayGroupAnnotation] = group
		return gateway
	}
	review := groupGateway("review-feature-x-1a2b3c4d", "review")
	dedicated := groupGateway("dedicated-prod-api-1a2b3c4d", "dedicated")
	removed := groupGateway("old-feature-y-1a2b3c4d", "old")
	shared := testGateway("public", true, "api.example.com")
	shard := testGateway("public-2", true, "www.example.com")
	groups := []GatewayGroup{
		{Name: "review", Patterns: []string{"review-apps/*"}, FromLabel: true, Key: instanceLabel},
		{Name: "dedicated", Patterns: []string{"prod/*"}, ByIngress: true, KeepGateways: true},
	}

	for _, keepShared := range []bool{false, true} {
		r := newReleaseReconciler(t, review, dedicated, removed, shared, shard)
		r.GatewayGroups = groups
		r.KeepSharedGateways = keepShared

		for _, gateway := range []*gatewayv1.Gateway{review, dedicated, removed, shared, shard} {
			if _, err := r.reconcileGatewayListeners(context.Background(), gateway.Name, nil); err != nil {
				t.Fatalf("reconcileGatewayListeners(%s) error: %v", gateway.Name, err)
			}
		}

		for name, wantKept := range map[string]bool{
			review.Name: false, dedicated.Name: true, removed.Name: false, shared.Name: keepShared, shard.Name: keepShared,
		} {
			if _, kept := getGateway(t, r, name); kept != wantKept {
				t.Errorf("keepShared=%v: empty Gateway %s kept = %v, want %v", keepShared, name, kept, wantKept)
			}
		}
	}
}

func getGatewayFrom(t *testing.T, c client.Client, name string) (*gatewayv1.Gateway, bool) {
	t.Helper()
	gateway := &gatewayv1.Gateway{}
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: testGatewayNamespace, Name: name}, gateway); err != nil {
		return nil, false
	}
	return gateway, true
}

func TestGatewayGroups_FullGroupGatewaySpillsOverToShard(t *testing.T) {
	ingress := groupIngress("review-apps", "web", "feature-x")
	base := groupGatewayName("review", "feature-x")
	full := testGateway(base, true, fillerHosts("a", MaxGatewayListeners)...)
	full.Annotations[GatewayGroupAnnotation] = "review"
	r := newTranslationReconciler(t, ingress, full, nginxProxyCRD(), groupProxy())
	r.GatewayGroups = reviewGroups()
	r.GatewaySharding = true

	reconcileIngress(t, r, ingress)

	shard := gatewayShardName(base, 2)
	if got := parentGatewayOf(t, r, ingress); got != shard {
		t.Fatalf("attaches to %s, want the group Gateway's shard %s", got, shard)
	}
	gateway, ok := getGatewayFrom(t, r.Client, shard)
	if !ok {
		t.Fatalf("shard %s was not created", shard)
	}
	ref := gateway.Spec.Infrastructure.ParametersRef
	if gateway.Annotations[GatewayGroupAnnotation] != "review" || ref == nil || ref.Name != groupNginxProxy {
		t.Errorf("shard annotations %v, parametersRef %+v; want the group marker and NginxProxy", gateway.Annotations, ref)
	}
	if len(shard) > maxGatewayNameLength {
		t.Errorf("shard name %s is longer than %d", shard, maxGatewayNameLength)
	}
}

func TestGroupGatewayName_LeavesRoomForShardSuffix(t *testing.T) {
	name := groupGatewayName("review", strings.Repeat("branch", 20))
	if shard := gatewayShardName(name, 999); len(shard) > maxGatewayNameLength {
		t.Errorf("shard name %s (%d characters) is longer than %d", shard, len(shard), maxGatewayNameLength)
	}
}

func TestNginxProxyByClass(t *testing.T) {
	privateProxy := groupProxy()
	privateProxy.SetName("private-nginx-proxy")
	rules, err := ParseNginxProxyByClass("*private*:private-nginx-proxy;*public*:missing-proxy")
	if err != nil {
		t.Fatalf("ParseNginxProxyByClass() error: %v", err)
	}
	tests := []struct {
		name    string
		class   string
		rules   []translator.IngressClassAnnotationsRule
		wantRef string
	}{
		{name: "matching class", class: "nginx-private", rules: rules, wantRef: "private-nginx-proxy"},
		{name: "NginxProxy missing", class: "nginx-public", rules: rules},
		{name: "no matching class", class: "nginx-internal", rules: rules},
		{name: "not configured", class: "nginx-private"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ingress := groupIngress("app", "web", "")
			ingress.Spec.IngressClassName = &tt.class
			r := newTranslationReconciler(t, ingress, nginxProxyCRD(), privateProxy)
			r.NginxProxyByClass = tt.rules

			reconcileIngress(t, r, ingress)

			gateway, ok := getGatewayFrom(t, r.Client, parentGatewayOf(t, r, ingress))
			if !ok {
				t.Fatal("shared Gateway was not created")
			}
			var got string
			if gateway.Spec.Infrastructure != nil && gateway.Spec.Infrastructure.ParametersRef != nil {
				got = gateway.Spec.Infrastructure.ParametersRef.Name
			}
			if got != tt.wantRef {
				t.Errorf("parametersRef = %q, want %q", got, tt.wantRef)
			}
			if gateway.Annotations[GatewayGroupAnnotation] != "" {
				t.Errorf("shared Gateway marked as a group Gateway: %v", gateway.Annotations)
			}
		})
	}
}

func TestParseNginxProxyByClass_Invalid(t *testing.T) {
	for _, raw := range []string{"private-nginx-proxy", ":proxy", "*private*:Bad_Name"} {
		if _, err := ParseNginxProxyByClass(raw); err == nil {
			t.Errorf("ParseNginxProxyByClass(%q) accepted an invalid entry", raw)
		}
	}
}

// A Gateway of a group that is no longer configured keeps its parameters until it is deleted,
// instead of switching to the NginxProxy of its Ingresses' class.
func TestNginxProxyByClass_LeavesFormerGroupGatewaysAlone(t *testing.T) {
	gateway := testGateway("old-feature-x-1a2b3c4d", true, "web.example.com")
	gateway.Annotations[GatewayGroupAnnotation] = "old"
	setParametersRef(gateway, groupNginxProxy)
	ingress := groupIngress("app", "web", "")
	private := "nginx-private"
	ingress.Spec.IngressClassName = &private
	privateProxy := groupProxy()
	privateProxy.SetName("private-nginx-proxy")
	r := newReleaseReconciler(t)
	r.NginxProxyByClass = []translator.IngressClassAnnotationsRule{
		{Pattern: "*private*", Annotations: map[string]string{nginxProxyRuleKey: "private-nginx-proxy"}},
	}

	if r.applyGatewayParameters(context.Background(), gateway, ingress) {
		t.Error("applyGatewayParameters() changed a former group Gateway")
	}
	if ref := gateway.Spec.Infrastructure.ParametersRef; ref == nil || ref.Name != groupNginxProxy {
		t.Errorf("parametersRef = %+v, want the group's %s kept", ref, groupNginxProxy)
	}
}
