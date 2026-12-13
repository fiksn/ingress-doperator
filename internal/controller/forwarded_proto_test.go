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
	"net/http"
	"slices"
	"strings"
	"testing"

	networkingv1 "k8s.io/api/networking/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/fiksn/ingress-doperator/internal/translator"
	"github.com/fiksn/ingress-doperator/internal/utils"
)

func pathPrefix(value string) *gatewayv1.HTTPPathMatch {
	return &gatewayv1.HTTPPathMatch{Type: ptr.To(gatewayv1.PathMatchPathPrefix), Value: ptr.To(value)}
}

func backendRef(service string) []gatewayv1.HTTPBackendRef {
	return []gatewayv1.HTTPBackendRef{{BackendRef: gatewayv1.BackendRef{BackendObjectReference: gatewayv1.BackendObjectReference{
		Name: gatewayv1.ObjectName(service), Port: ptr.To(gatewayv1.PortNumber(80)),
	}}}}
}

// appRoute is an HTTPS route with a path rule carrying a header filter and a snippet, and a rule
// without matches.
func appRoute() *gatewayv1.HTTPRoute {
	route := translatedRoute("a.example.com")
	route.Spec.Rules = []gatewayv1.HTTPRouteRule{
		{
			Matches: []gatewayv1.HTTPRouteMatch{{Path: pathPrefix("/api")}},
			Filters: []gatewayv1.HTTPRouteFilter{
				{Type: gatewayv1.HTTPRouteFilterRequestHeaderModifier, RequestHeaderModifier: &gatewayv1.HTTPHeaderFilter{
					Set:    []gatewayv1.HTTPHeader{{Name: "X-Team", Value: "a"}, {Name: "x-forwarded-proto", Value: "http"}},
					Add:    []gatewayv1.HTTPHeader{{Name: "X-Forwarded-Proto", Value: "x"}},
					Remove: []string{"X-Forwarded-Proto", "X-Debug"},
				}},
				{Type: gatewayv1.HTTPRouteFilterExtensionRef, ExtensionRef: &gatewayv1.LocalObjectReference{
					Group: utils.NginxGatewayGroup, Kind: utils.SnippetsFilterKind, Name: "automatic-web-annotations",
				}},
			},
			BackendRefs: backendRef("api"),
		},
		{BackendRefs: backendRef("web")},
	}
	return route
}

const forwardedFilter = "automatic-web-forwarded-proto"

func TestForwardedProtoRoute(t *testing.T) {
	original := appRoute()
	before := original.DeepCopy()

	route := forwardedProtoRoute(original, []gatewayv1.Hostname{"a.example.com"}, forwardedFilter)

	if route.Name != "web"+forwardedProtoRouteSuffix || !slices.Equal(sectionNames(route), []string{httpListenerName}) ||
		!slices.Equal(hostStrings(route.Spec.Hostnames), []string{"a.example.com"}) {
		t.Errorf("route = %s %v %v, want web-http-forwarded on the http listener for a.example.com",
			route.Name, sectionNames(route), route.Spec.Hostnames)
	}
	// The rule without matches covers every path, so no fallback redirect rule is added.
	if len(route.Spec.Rules) != 2 {
		t.Fatalf("rules = %d, want only the 2 app rules", len(route.Spec.Rules))
	}
	for i, rule := range route.Spec.Rules {
		assertForwardedRule(t, i, rule, before.Spec.Rules[i])
	}
	api := route.Spec.Rules[0]
	if !slices.ContainsFunc(api.Filters, func(f gatewayv1.HTTPRouteFilter) bool {
		return f.ExtensionRef != nil && f.ExtensionRef.Name == "automatic-web-annotations"
	}) || !slices.ContainsFunc(headerModifier(api).Set, func(h gatewayv1.HTTPHeader) bool { return h.Name == "X-Team" }) ||
		!slices.Contains(headerModifier(api).Remove, "X-Debug") {
		t.Errorf("app rule lost its snippet or other headers: %+v", api.Filters)
	}
	if !equalRoutes(original, before) {
		t.Error("forwardedProtoRoute modified the HTTPS route")
	}
}

func TestForwardedProtoRoute_FallbackOnlyWithoutRootPath(t *testing.T) {
	tests := []struct {
		name         string
		matches      []gatewayv1.HTTPRouteMatch
		wantFallback bool
	}{
		{name: "prefix /", matches: []gatewayv1.HTTPRouteMatch{{Path: pathPrefix("/")}}},
		{name: "no matches"},
		{name: "only /api/", matches: []gatewayv1.HTTPRouteMatch{{Path: pathPrefix("/api/")}}, wantFallback: true},
		{name: "exact /", wantFallback: true, matches: []gatewayv1.HTTPRouteMatch{{Path: &gatewayv1.HTTPPathMatch{
			Type: ptr.To(gatewayv1.PathMatchExact), Value: ptr.To("/")}}}},
		{name: "prefix / only with a header", wantFallback: true, matches: []gatewayv1.HTTPRouteMatch{{
			Path: pathPrefix("/"), Headers: []gatewayv1.HTTPHeaderMatch{{Name: "X-Canary", Value: "1"}}}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			original := translatedRoute("a.example.com")
			original.Spec.Rules = []gatewayv1.HTTPRouteRule{{Matches: tt.matches, BackendRefs: backendRef("web")}}

			route := forwardedProtoRoute(original, []gatewayv1.Hostname{"a.example.com"}, forwardedFilter)

			if got := len(route.Spec.Rules) == 2; got != tt.wantFallback {
				t.Fatalf("fallback rule present = %v, want %v (%d rules)", got, tt.wantFallback, len(route.Spec.Rules))
			}
			if tt.wantFallback {
				assertRedirectRule(t, route.Spec.Rules[1])
			}
		})
	}
}

func headerModifier(rule gatewayv1.HTTPRouteRule) *gatewayv1.HTTPHeaderFilter {
	for _, filter := range rule.Filters {
		if filter.Type == gatewayv1.HTTPRouteFilterRequestHeaderModifier {
			return filter.RequestHeaderModifier
		}
	}
	return nil
}

// assertForwardedRule checks that an app rule of the forwarded route keeps the matches and backends
// of the HTTPS rule (no header matches, which would give NGINX Gateway Fabric a match location
// without the snippets), references the redirect SnippetsFilter first, and has one header filter
// setting X-Forwarded-Proto only to https.
func assertForwardedRule(t *testing.T, i int, rule, original gatewayv1.HTTPRouteRule) {
	t.Helper()
	if len(rule.Matches) != len(original.Matches) || len(rule.BackendRefs) == 0 {
		t.Fatalf("rule %d changed its matches or lost its backends: %+v", i, rule)
	}
	for _, match := range rule.Matches {
		if len(match.Headers) != 0 {
			t.Errorf("rule %d match has header matches %+v", i, match.Headers)
		}
	}
	if len(rule.Filters) == 0 || rule.Filters[0].ExtensionRef == nil ||
		string(rule.Filters[0].ExtensionRef.Name) != forwardedFilter ||
		string(rule.Filters[0].ExtensionRef.Kind) != utils.SnippetsFilterKind {
		t.Errorf("rule %d does not reference %s first: %+v", i, forwardedFilter, rule.Filters)
	}
	modifiers := 0
	for _, filter := range rule.Filters {
		if filter.Type == gatewayv1.HTTPRouteFilterRequestHeaderModifier {
			modifiers++
		}
	}
	if modifiers != 1 {
		t.Fatalf("rule %d has %d RequestHeaderModifier filters, want exactly one", i, modifiers)
	}
	modifier := headerModifier(rule)
	var protoSets []string
	for _, header := range modifier.Set {
		if strings.EqualFold(string(header.Name), forwardedProtoHeader) {
			protoSets = append(protoSets, string(header.Name)+"="+header.Value)
		}
	}
	if !slices.Equal(protoSets, []string{"X-Forwarded-Proto=https"}) {
		t.Errorf("rule %d sets %v, want only X-Forwarded-Proto=https", i, protoSets)
	}
	for _, header := range modifier.Add {
		if strings.EqualFold(string(header.Name), forwardedProtoHeader) {
			t.Errorf("rule %d still adds %s", i, header.Name)
		}
	}
	if slices.ContainsFunc(modifier.Remove, func(name string) bool { return strings.EqualFold(name, forwardedProtoHeader) }) {
		t.Errorf("rule %d still removes X-Forwarded-Proto", i)
	}
}

// assertRedirectRule checks the fallback rule redirects every other path to HTTPS.
func assertRedirectRule(t *testing.T, redirect gatewayv1.HTTPRouteRule) {
	t.Helper()
	if len(redirect.BackendRefs) != 0 || len(redirect.Matches) != 1 || len(redirect.Matches[0].Headers) != 0 ||
		*redirect.Matches[0].Path.Value != "/" || len(redirect.Filters) != 1 ||
		redirect.Filters[0].RequestRedirect == nil || *redirect.Filters[0].RequestRedirect.Scheme != "https" ||
		*redirect.Filters[0].RequestRedirect.StatusCode != http.StatusMovedPermanently {
		t.Errorf("fallback rule = %+v, want every other path redirected to https with 301", redirect)
	}
}

func equalRoutes(a, b *gatewayv1.HTTPRoute) bool {
	return a.Name == b.Name && slices.Equal(sectionNames(a), sectionNames(b)) &&
		len(a.Spec.Rules) == len(b.Spec.Rules) && len(a.Spec.Rules[0].Filters) == len(b.Spec.Rules[0].Filters) &&
		len(a.Spec.Rules[0].Filters[0].RequestHeaderModifier.Set) == len(b.Spec.Rules[0].Filters[0].RequestHeaderModifier.Set) &&
		len(a.Spec.Rules[1].Matches) == len(b.Spec.Rules[1].Matches) && len(a.Spec.Rules[1].Filters) == len(b.Spec.Rules[1].Filters)
}

func routeNames(routes []*gatewayv1.HTTPRoute) []string {
	names := make([]string, len(routes))
	for i, route := range routes {
		names[i] = route.Name
	}
	return names
}

func TestHTTPListenerRoutes_TrustForwardedProto(t *testing.T) {
	trans := translator.New(translator.Config{})
	tests := []struct {
		name          string
		trust         bool
		ingress       *networkingv1.Ingress
		hosts         []string
		want          []string
		wantForwarded []string
	}{
		{name: "redirected host gets the forwarded route", trust: true,
			ingress: redirectIngress(nil, []string{"a.example.com"}, "a.example.com", "b.example.com"),
			hosts:   []string{"a.example.com", "b.example.com"},
			want:    []string{"web", "web-http-forwarded", "web-http"}, wantForwarded: []string{"a.example.com"}},
		{name: "flag off", trust: false,
			ingress: redirectIngress(nil, []string{"a.example.com"}, "a.example.com", "b.example.com"),
			hosts:   []string{"a.example.com", "b.example.com"},
			want:    []string{"web", "web-http"}},
		{name: "ssl-redirect false hosts are already served on port 80", trust: true,
			ingress: redirectIngress(map[string]string{nginxSSLRedirectAnnotation: "false"}, []string{"a.example.com"}, "a.example.com"),
			hosts:   []string{"a.example.com"},
			want:    []string{"web", "web-http"}},
		{name: "host without certificate is not redirected", trust: true,
			ingress: redirectIngress(nil, nil, "b.example.com"),
			hosts:   []string{"b.example.com"},
			want:    []string{"web-http"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &IngressReconciler{HTTPRedirect: true, TrustForwardedProto: tt.trust}

			routes := r.httpListenerRoutes(tt.ingress, trans, translatedRoute(tt.hosts...))

			if got := routeNames(routes); !slices.Equal(got, tt.want) {
				t.Fatalf("routes = %v, want %v", got, tt.want)
			}
			for _, route := range routes {
				if route.Name == "web"+forwardedProtoRouteSuffix &&
					!slices.Equal(hostStrings(route.Spec.Hostnames), tt.wantForwarded) {
					t.Errorf("forwarded route hostnames = %v, want %v", route.Spec.Hostnames, tt.wantForwarded)
				}
			}
		})
	}
}

func snippetsFilterCRD() *apiextensionsv1.CustomResourceDefinition {
	return &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: utils.SnippetsFilterCRDName},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{Versions: []apiextensionsv1.CustomResourceDefinitionVersion{
			{Name: "v1alpha1", Served: true, Storage: true},
		}},
	}
}

func snippetsFilterObject(namespace, name string) *unstructured.Unstructured {
	filter := &unstructured.Unstructured{}
	filter.SetGroupVersionKind(schema.GroupVersionKind{
		Group: utils.NginxGatewayGroup, Version: "v1alpha1", Kind: utils.SnippetsFilterKind,
	})
	filter.SetNamespace(namespace)
	filter.SetName(name)
	return filter
}

func forwardedRouteOf(t *testing.T, r *IngressReconciler, ingress *networkingv1.Ingress) *gatewayv1.HTTPRoute {
	t.Helper()
	for _, route := range ingressRoutes(t, r, ingress) {
		if strings.HasSuffix(route.Name, forwardedProtoRouteSuffix) {
			return route.DeepCopy()
		}
	}
	return nil
}

func TestTrustForwardedProto_ReconciledIngressGetsForwardedRouteAndFilter(t *testing.T) {
	ingress := multiHostIngress(hostRule(consoleHost, ingressPath("/", networkingv1.PathTypePrefix, "web", numberedPort(80))))
	ingress.TypeMeta = metav1.TypeMeta{APIVersion: "networking.k8s.io/v1", Kind: "Ingress"}
	r := newTranslationReconciler(t, ingress, snippetsFilterCRD())
	r.HTTPRedirect, r.TrustForwardedProto = true, true

	reconcileIngress(t, r, ingress)

	forwarded := forwardedRouteOf(t, r, ingress)
	if forwarded == nil {
		t.Fatal("no forwarded-proto HTTPRoute created")
	}
	if !slices.Equal(sectionNames(forwarded), []string{httpListenerName}) || len(forwarded.Spec.Rules) != 1 {
		t.Errorf("forwarded route = %v with %d rules, want the http listener and the / rule only",
			sectionNames(forwarded), len(forwarded.Spec.Rules))
	}
	filterName := utils.ForwardedProtoSnippetsFilterName(ingress.Name)
	if ref := forwarded.Spec.Rules[0].Filters[0].ExtensionRef; ref == nil || string(ref.Name) != filterName {
		t.Errorf("forwarded rule does not reference %s first: %+v", filterName, forwarded.Spec.Rules[0].Filters)
	}
	filter := snippetsFilterObject(ingress.Namespace, filterName)
	if err := r.Get(context.Background(), types.NamespacedName{Namespace: ingress.Namespace, Name: filterName}, filter); err != nil {
		t.Fatalf("SnippetsFilter %s not created: %v", filterName, err)
	}
	snippets, _, _ := unstructured.NestedSlice(filter.Object, "spec", "snippets")
	if len(snippets) != 1 || !strings.Contains(snippets[0].(map[string]interface{})["value"].(string),
		`if ($http_x_forwarded_proto != "https") { return 301 https://$host$request_uri; }`) {
		t.Errorf("SnippetsFilter snippets = %v, want the conditional redirect", snippets)
	}
	if !utils.IsManagedByUsForIngress(filter, ingress.Namespace, ingress.Name) {
		t.Errorf("SnippetsFilter is not marked as generated for the Ingress: %v", filter.GetAnnotations())
	}
}

func TestTrustForwardedProto_DropsRouteWhenFilterCannotBeApplied(t *testing.T) {
	ingress := multiHostIngress(hostRule(consoleHost, ingressPath("/", networkingv1.PathTypePrefix, "web", numberedPort(80))))
	foreign := snippetsFilterObject(ingress.Namespace, utils.ForwardedProtoSnippetsFilterName(ingress.Name))
	recorder := events.NewFakeRecorder(10)
	r := newTranslationReconciler(t, ingress, snippetsFilterCRD(), foreign)
	r.Recorder = recorder
	r.HTTPRedirect, r.TrustForwardedProto = true, true

	reconcileIngress(t, r, ingress)

	if forwarded := forwardedRouteOf(t, r, ingress); forwarded != nil {
		t.Errorf("forwarded route %s created although its SnippetsFilter is not managed by ingress-doperator", forwarded.Name)
	}
	if got := drainEvents(recorder); !strings.Contains(got, "Warning ForwardedProtoRouteSkipped") {
		t.Errorf("no ForwardedProtoRouteSkipped warning:\n%s", got)
	}
}

func TestForwardedProtoRoute_RegexRootCoversEveryPath(t *testing.T) {
	original := translatedRoute("a.example.com")
	original.Spec.Rules = []gatewayv1.HTTPRouteRule{{
		Matches: []gatewayv1.HTTPRouteMatch{{Path: &gatewayv1.HTTPPathMatch{
			Type: ptr.To(gatewayv1.PathMatchRegularExpression), Value: ptr.To("/")}}},
		BackendRefs: backendRef("web"),
	}}

	route := forwardedProtoRoute(original, []gatewayv1.Hostname{"a.example.com"}, forwardedFilter)

	if len(route.Spec.Rules) != 1 {
		t.Errorf("rules = %d, want no fallback rule next to the regular expression /", len(route.Spec.Rules))
	}
}
