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

func isForwardedProtoMatch(match gatewayv1.HTTPRouteMatch) bool {
	for _, header := range match.Headers {
		if header.Name == forwardedProtoHeader && header.Value == forwardedProtoHTTPS &&
			header.Type != nil && *header.Type == gatewayv1.HeaderMatchExact {
			return true
		}
	}
	return false
}

func TestForwardedProtoRoute(t *testing.T) {
	original := appRoute()
	before := original.DeepCopy()

	route := forwardedProtoRoute(original, []gatewayv1.Hostname{"a.example.com"})

	if route.Name != "web"+forwardedProtoRouteSuffix || !slices.Equal(sectionNames(route), []string{httpListenerName}) ||
		!slices.Equal(hostStrings(route.Spec.Hostnames), []string{"a.example.com"}) {
		t.Errorf("route = %s %v %v, want web-http-forwarded on the http listener for a.example.com",
			route.Name, sectionNames(route), route.Spec.Hostnames)
	}
	if len(route.Spec.Rules) != 3 {
		t.Fatalf("rules = %d, want the 2 app rules and the redirect rule", len(route.Spec.Rules))
	}
	for i, rule := range route.Spec.Rules[:2] {
		assertForwardedRule(t, i, rule)
	}
	api := route.Spec.Rules[0]
	if len(api.Filters) != 2 || api.Filters[1].ExtensionRef == nil ||
		*api.Matches[0].Path.Value != "/api" || !slices.ContainsFunc(api.Filters[0].RequestHeaderModifier.Set,
		func(h gatewayv1.HTTPHeader) bool { return h.Name == "X-Team" }) ||
		!slices.Contains(api.Filters[0].RequestHeaderModifier.Remove, "X-Debug") {
		t.Errorf("app rule lost its path, snippet or other headers: %+v", api)
	}
	if *route.Spec.Rules[1].Matches[0].Path.Value != "/" {
		t.Errorf("rule without matches should match every path with the header, got %+v", route.Spec.Rules[1].Matches)
	}

	assertRedirectRule(t, route.Spec.Rules[2])

	if !equalRoutes(original, before) {
		t.Error("forwardedProtoRoute modified the HTTPS route")
	}
}

// assertForwardedRule checks that an app rule of the forwarded route keeps its backends, requires
// "X-Forwarded-Proto: https" on every match and has one header filter setting only that value.
func assertForwardedRule(t *testing.T, i int, rule gatewayv1.HTTPRouteRule) {
	t.Helper()
	if len(rule.Matches) == 0 || len(rule.BackendRefs) == 0 {
		t.Fatalf("rule %d lost its matches or backends: %+v", i, rule)
	}
	for _, match := range rule.Matches {
		if !isForwardedProtoMatch(match) {
			t.Errorf("rule %d match %+v does not require X-Forwarded-Proto: https", i, match)
		}
	}
	var modifiers []*gatewayv1.HTTPHeaderFilter
	for _, filter := range rule.Filters {
		if filter.Type == gatewayv1.HTTPRouteFilterRequestHeaderModifier {
			modifiers = append(modifiers, filter.RequestHeaderModifier)
		}
	}
	if len(modifiers) != 1 {
		t.Fatalf("rule %d has %d RequestHeaderModifier filters, want exactly one", i, len(modifiers))
	}
	var protoSets []string
	for _, header := range modifiers[0].Set {
		if strings.EqualFold(string(header.Name), forwardedProtoHeader) {
			protoSets = append(protoSets, string(header.Name)+"="+header.Value)
		}
	}
	if !slices.Equal(protoSets, []string{"X-Forwarded-Proto=https"}) {
		t.Errorf("rule %d sets %v, want only X-Forwarded-Proto=https", i, protoSets)
	}
	for _, header := range modifiers[0].Add {
		if strings.EqualFold(string(header.Name), forwardedProtoHeader) {
			t.Errorf("rule %d still adds %s", i, header.Name)
		}
	}
	if slices.ContainsFunc(modifiers[0].Remove, func(name string) bool { return strings.EqualFold(name, forwardedProtoHeader) }) {
		t.Errorf("rule %d still removes X-Forwarded-Proto", i)
	}
}

// assertRedirectRule checks the forwarded route's last rule redirects every other request to HTTPS.
func assertRedirectRule(t *testing.T, redirect gatewayv1.HTTPRouteRule) {
	t.Helper()
	if len(redirect.BackendRefs) != 0 || len(redirect.Matches) != 1 || len(redirect.Matches[0].Headers) != 0 ||
		*redirect.Matches[0].Path.Value != "/" || len(redirect.Filters) != 1 ||
		redirect.Filters[0].RequestRedirect == nil || *redirect.Filters[0].RequestRedirect.Scheme != "https" ||
		*redirect.Filters[0].RequestRedirect.StatusCode != http.StatusMovedPermanently {
		t.Errorf("last rule = %+v, want every other request redirected to https with 301", redirect)
	}
}

func equalRoutes(a, b *gatewayv1.HTTPRoute) bool {
	return a.Name == b.Name && slices.Equal(sectionNames(a), sectionNames(b)) &&
		len(a.Spec.Rules) == len(b.Spec.Rules) && len(a.Spec.Rules[0].Matches[0].Headers) == len(b.Spec.Rules[0].Matches[0].Headers) &&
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

func TestTrustForwardedProto_ReconciledIngressGetsForwardedRoute(t *testing.T) {
	ingress := multiHostIngress(hostRule(consoleHost, ingressPath("/", networkingv1.PathTypePrefix, "web", numberedPort(80))))
	r := newTranslationReconciler(t, ingress)
	r.HTTPRedirect, r.TrustForwardedProto = true, true

	reconcileIngress(t, r, ingress)

	var forwarded *gatewayv1.HTTPRoute
	for _, route := range ingressRoutes(t, r, ingress) {
		if strings.HasSuffix(route.Name, forwardedProtoRouteSuffix) {
			forwarded = route.DeepCopy()
		}
	}
	if forwarded == nil {
		t.Fatal("no forwarded-proto HTTPRoute created")
	}
	if !slices.Equal(sectionNames(forwarded), []string{httpListenerName}) || len(forwarded.Spec.Rules) < 2 {
		t.Errorf("forwarded route = %v with %d rules, want the http listener and app plus redirect rules",
			sectionNames(forwarded), len(forwarded.Spec.Rules))
	}
	gateways := &gatewayv1.GatewayList{}
	if err := r.List(context.Background(), gateways); err != nil || len(gateways.Items) != 1 {
		t.Fatalf("got Gateways %v (err %v), want one", gateways.Items, err)
	}
	for _, listener := range gateways.Items[0].Spec.Listeners {
		if listener.Protocol == gatewayv1.HTTPSProtocolType && string(*listener.Hostname) != consoleHost {
			t.Errorf("unexpected HTTPS listener %s for the forwarded route", listener.Name)
		}
	}
}
