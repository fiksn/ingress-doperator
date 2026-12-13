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
	"fmt"
	"regexp"
	"strings"

	networkingv1 "k8s.io/api/networking/v1"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// ingress-nginx annotations that make an Ingress's paths regular expressions.
const (
	UseRegexAnnotation      = "nginx.ingress.kubernetes.io/use-regex"
	RewriteTargetAnnotation = "nginx.ingress.kubernetes.io/rewrite-target"
)

// usesRegexPaths reports whether ingress-nginx serves the Ingress's paths as regular expressions
// anchored at the start (location ~* "^<path>"): with use-regex "true", or with a rewrite-target
// that differs from one of its paths (ingress-nginx's enforceRegexModifier). ingress-nginx then
// treats every path of the host that way, Exact ones included; here it applies to the Ingress's
// own paths.
func usesRegexPaths(ingress *networkingv1.Ingress) bool {
	if strings.EqualFold(strings.TrimSpace(ingress.Annotations[UseRegexAnnotation]), "true") {
		return true
	}
	target := strings.TrimSpace(ingress.Annotations[RewriteTargetAnnotation])
	if target == "" {
		return false
	}
	for _, rule := range ingress.Spec.Rules {
		if rule.HTTP == nil {
			continue
		}
		for _, path := range rule.HTTP.Paths {
			if path.Path != target {
				return true
			}
		}
	}
	return false
}

// regexPathProblem returns why path cannot be an NGINX Gateway Fabric RegularExpression path match,
// or "" when it can: NGINX Gateway Fabric rejects regular expressions that do not start with "/",
// contain whitespace, "{", "}" or ";", or do not compile as RE2. A route with such a match is not
// accepted, so the path is translated as a prefix instead.
func regexPathProblem(path string) string {
	if !strings.HasPrefix(path, "/") {
		return "it does not start with /"
	}
	if strings.ContainsAny(path, " \t\r\n{};") {
		return "NGINX Gateway Fabric does not accept whitespace, {, } or ; in it"
	}
	if _, err := regexp.Compile(path); err != nil {
		return fmt.Sprintf("it is not a valid regular expression: %v", err)
	}
	return ""
}

// pathMatchType returns the Gateway API match type of an Ingress path: a regular expression when
// the Ingress uses regex paths and the path is a valid one, otherwise Exact for Exact paths and a
// prefix for Prefix and ImplementationSpecific paths.
func pathMatchType(path networkingv1.HTTPIngressPath, regex bool) gatewayv1.PathMatchType {
	if regex && path.Path != "" && regexPathProblem(path.Path) == "" {
		return gatewayv1.PathMatchRegularExpression
	}
	if path.PathType != nil && *path.PathType == networkingv1.PathTypeExact {
		return gatewayv1.PathMatchExact
	}
	return gatewayv1.PathMatchPathPrefix
}

// regexPathWarnings explains the paths of an Ingress using regex paths that are translated as
// prefixes because NGINX Gateway Fabric would not accept them as regular expressions.
func regexPathWarnings(ingress *networkingv1.Ingress) []string {
	if !usesRegexPaths(ingress) {
		return nil
	}
	var warnings []string
	seen := make(map[string]bool)
	for _, rule := range ingress.Spec.Rules {
		if rule.HTTP == nil {
			continue
		}
		for _, path := range rule.HTTP.Paths {
			if path.Path == "" || seen[path.Path] {
				continue
			}
			seen[path.Path] = true
			if problem := regexPathProblem(path.Path); problem != "" {
				warnings = append(warnings, fmt.Sprintf("path %q is not translated as a regular expression, as "+
					"%s: it is matched as a prefix", path.Path, problem))
			}
		}
	}
	return warnings
}
