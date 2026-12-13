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

package translator

import (
	"reflect"
	"strings"
	"testing"

	networkingv1 "k8s.io/api/networking/v1"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// translatedMatches translates the Ingress and returns "<match type> <path>" -> backend Service for
// every rule of every route.
func translatedMatches(t *testing.T, ingress *networkingv1.Ingress) map[string]string {
	t.Helper()
	trans := New(Config{GatewayName: "shared", GatewayNamespace: "gateways"})
	got := make(map[string]string)
	for _, route := range trans.TranslateToHTTPRoutesWithCanaries(ingress, nil) {
		for _, rule := range route.Spec.Rules {
			for _, match := range rule.Matches {
				key := string(*match.Path.Type) + " " + *match.Path.Value
				if _, dup := got[key]; dup {
					t.Errorf("%s has more than one rule", key)
				}
				got[key] = string(rule.BackendRefs[0].Name)
			}
		}
	}
	return got
}

func exactServicePath(path, service string) networkingv1.HTTPIngressPath {
	exact := networkingv1.PathTypeExact
	p := servicePath(path, service)
	p.PathType = &exact
	return p
}

func TestRegexPaths(t *testing.T) {
	const (
		regex  = string(gatewayv1.PathMatchRegularExpression)
		prefix = string(gatewayv1.PathMatchPathPrefix)
		exact  = string(gatewayv1.PathMatchExact)
	)
	tests := []struct {
		name        string
		annotations map[string]string
		paths       []networkingv1.HTTPIngressPath
		want        map[string]string
	}{
		{name: "without use-regex paths stay literal",
			paths: []networkingv1.HTTPIngressPath{servicePath("/api/v3/companies/(.*)/view-file/", "download")},
			want:  map[string]string{prefix + " /api/v3/companies/(.*)/view-file/": "download"}},
		{name: "use-regex: the download paths of envelopes-main",
			annotations: map[string]string{UseRegexAnnotation: "true"},
			paths: []networkingv1.HTTPIngressPath{
				servicePath("/api/v3/companies/(.*)/view-file/", "download"),
				servicePath("/api/v3/companies/(.*)/envelopes/(.*)/", "download"),
				servicePath("/api/", "core"),
				exactServicePath("/health", "core"),
			},
			want: map[string]string{
				regex + " /api/v3/companies/(.*)/view-file/":      "download",
				regex + " /api/v3/companies/(.*)/envelopes/(.*)/": "download",
				regex + " /api/":   "core",
				regex + " /health": "core",
			}},
		{name: "rewrite-target different from a path implies regex",
			annotations: map[string]string{RewriteTargetAnnotation: "/$2"},
			paths:       []networkingv1.HTTPIngressPath{servicePath("/something(/|$)(.*)", "web")},
			want:        map[string]string{regex + " /something(/|$)(.*)": "web"}},
		{name: "rewrite-target equal to the path does not",
			annotations: map[string]string{RewriteTargetAnnotation: "/app"},
			paths:       []networkingv1.HTTPIngressPath{servicePath("/app", "web")},
			want:        map[string]string{prefix + " /app": "web"}},
		{name: "use-regex false",
			annotations: map[string]string{UseRegexAnnotation: "false"},
			paths:       []networkingv1.HTTPIngressPath{exactServicePath("/x", "web")},
			want:        map[string]string{exact + " /x": "web"}},
		{name: "paths NGINX Gateway Fabric rejects as regex stay prefixes",
			annotations: map[string]string{UseRegexAnnotation: "true"},
			paths: []networkingv1.HTTPIngressPath{
				servicePath("/v[0-9]{2}/", "braces"),
				servicePath("/broken[", "invalid"),
				servicePath("/ok/.*", "ok"),
			},
			want: map[string]string{
				prefix + " /v[0-9]{2}/": "braces",
				prefix + " /broken[":    "invalid",
				regex + " /ok/.*":       "ok",
			}},
		{name: "exact and prefix of one path are the same regex",
			annotations: map[string]string{UseRegexAnnotation: "true"},
			paths:       []networkingv1.HTTPIngressPath{servicePath("/x", "prefix"), exactServicePath("/x", "exact")},
			want:        map[string]string{regex + " /x": "prefix"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ingress := groupedIngress(rule("a.example.com", tt.paths...), rule("b.example.com", tt.paths...))
			ingress.Annotations = tt.annotations

			if got := translatedMatches(t, ingress); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("matches = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestRegexPathWarnings(t *testing.T) {
	ingress := groupedIngress(rule("a.example.com",
		servicePath("/v[0-9]{2}/", "braces"), servicePath("/broken[", "invalid"), servicePath("/ok/.*", "ok")))
	ingress.Annotations = map[string]string{UseRegexAnnotation: "true"}

	warnings := UnsupportedAnnotationWarnings(ingress)

	joined := strings.Join(warnings, "\n")
	for _, path := range []string{`"/v[0-9]{2}/"`, `"/broken["`} {
		if !strings.Contains(joined, path) {
			t.Errorf("no warning for %s:\n%s", path, joined)
		}
	}
	if strings.Contains(joined, "/ok/") || len(warnings) != 2 {
		t.Errorf("unexpected warnings:\n%s", joined)
	}
	ingress.Annotations = nil
	if warnings := UnsupportedAnnotationWarnings(ingress); len(warnings) != 0 {
		t.Errorf("warnings without use-regex: %v", warnings)
	}
}
