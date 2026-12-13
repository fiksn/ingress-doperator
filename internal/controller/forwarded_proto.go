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
	"fmt"
	"net/http"
	"strings"

	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/fiksn/ingress-doperator/internal/utils"
)

const (
	// forwardedProtoRouteSuffix names the HTTPRoute serving an Ingress's redirected hostnames on the
	// port 80 listener to requests a proxy in front marked as HTTPS (--http-redirect-trust-forwarded-proto).
	forwardedProtoRouteSuffix = "-http-forwarded"
	// forwardedProtoHeader is the header the proxy sets; NGINX Gateway Fabric sets the same name
	// itself, and a RequestHeaderModifier with this exact name replaces that value.
	forwardedProtoHeader = "X-Forwarded-Proto"
	forwardedProtoHTTPS  = "https"
)

// forwardedProtoRoute returns the HTTPRoute that serves hostnames, which are otherwise redirected
// from HTTP to HTTPS, on the port 80 listener to requests carrying "X-Forwarded-Proto: https", e.g.
// from Cloudflare's Flexible SSL mode, which proxies HTTPS requests to the origin over HTTP.
// Redirecting those requests would send the client back to the proxy over HTTPS in a loop.
//
// The rules are those of httpRoute with the same path-only matches: NGINX Gateway Fabric gives a
// path with header matches, or with several rules, a match location without the rules' snippets
// (e.g. client_max_body_size). The SnippetsFilter filterName, first in every rule, redirects the
// requests without the header to HTTPS instead, and the header is set to https towards the
// backend, as NGINX Gateway Fabric would otherwise pass "http" (the scheme it received). When no
// rule covers every path, a last rule redirects the other paths of the hostnames to HTTPS, which
// the port 80 redirect route no longer does for them.
func forwardedProtoRoute(
	httpRoute *gatewayv1.HTTPRoute,
	hostnames []gatewayv1.Hostname,
	filterName string,
) *gatewayv1.HTTPRoute {
	route := httpRoute.DeepCopy()
	route.Name += forwardedProtoRouteSuffix
	route.Spec.Hostnames = hostnames
	parent := route.Spec.ParentRefs[0]
	parent.SectionName = ptr.To(gatewayv1.SectionName(httpListenerName))
	route.Spec.ParentRefs = []gatewayv1.ParentReference{parent}

	redirectFilter := gatewayv1.HTTPRouteFilter{
		Type: gatewayv1.HTTPRouteFilterExtensionRef,
		ExtensionRef: &gatewayv1.LocalObjectReference{
			Group: utils.NginxGatewayGroup,
			Kind:  utils.SnippetsFilterKind,
			Name:  gatewayv1.ObjectName(filterName),
		},
	}
	coversEveryPath := false
	for i := range route.Spec.Rules {
		rule := &route.Spec.Rules[i]
		coversEveryPath = coversEveryPath || matchesEveryPath(*rule)
		setForwardedProtoHTTPS(rule)
		rule.Filters = append([]gatewayv1.HTTPRouteFilter{redirectFilter}, rule.Filters...)
	}
	if !coversEveryPath {
		route.Spec.Rules = append(route.Spec.Rules, gatewayv1.HTTPRouteRule{
			Matches: []gatewayv1.HTTPRouteMatch{{Path: &gatewayv1.HTTPPathMatch{
				Type: ptr.To(gatewayv1.PathMatchPathPrefix), Value: ptr.To("/"),
			}}},
			Filters: []gatewayv1.HTTPRouteFilter{{
				Type: gatewayv1.HTTPRouteFilterRequestRedirect,
				RequestRedirect: &gatewayv1.HTTPRequestRedirectFilter{
					Scheme:     ptr.To(forwardedProtoHTTPS),
					StatusCode: ptr.To(http.StatusMovedPermanently),
				},
			}},
		})
	}
	return route
}

// matchesEveryPath reports whether the rule matches every request path: it has no matches (Gateway
// API then matches the prefix "/") or a path-only match for the prefix "/" or the regular
// expression "/" (NGINX Gateway Fabric anchors it at the start, so it matches every path).
func matchesEveryPath(rule gatewayv1.HTTPRouteRule) bool {
	if len(rule.Matches) == 0 {
		return true
	}
	for _, match := range rule.Matches {
		path := match.Path
		if len(match.Headers) > 0 || len(match.QueryParams) > 0 || match.Method != nil {
			continue
		}
		if path == nil || path.Value == nil {
			return true
		}
		everyPathType := path.Type == nil || *path.Type == gatewayv1.PathMatchPathPrefix ||
			*path.Type == gatewayv1.PathMatchRegularExpression
		if *path.Value == "/" && everyPathType {
			return true
		}
	}
	return false
}

// setForwardedProtoHTTPS makes the rule send "X-Forwarded-Proto: https" to its backends, merged
// into the rule's RequestHeaderModifier filter (a rule may have only one).
func setForwardedProtoHTTPS(rule *gatewayv1.HTTPRouteRule) {
	header := gatewayv1.HTTPHeader{Name: forwardedProtoHeader, Value: forwardedProtoHTTPS}
	for i := range rule.Filters {
		modifier := rule.Filters[i].RequestHeaderModifier
		if rule.Filters[i].Type != gatewayv1.HTTPRouteFilterRequestHeaderModifier || modifier == nil {
			continue
		}
		modifier.Add = withoutHeader(modifier.Add)
		modifier.Set = append(withoutHeader(modifier.Set), header)
		modifier.Remove = withoutHeaderName(modifier.Remove)
		return
	}
	rule.Filters = append(rule.Filters, gatewayv1.HTTPRouteFilter{
		Type:                  gatewayv1.HTTPRouteFilterRequestHeaderModifier,
		RequestHeaderModifier: &gatewayv1.HTTPHeaderFilter{Set: []gatewayv1.HTTPHeader{header}},
	})
}

func withoutHeader(headers []gatewayv1.HTTPHeader) []gatewayv1.HTTPHeader {
	kept := make([]gatewayv1.HTTPHeader, 0, len(headers))
	for _, header := range headers {
		if !strings.EqualFold(string(header.Name), forwardedProtoHeader) {
			kept = append(kept, header)
		}
	}
	return kept
}

func withoutHeaderName(names []string) []string {
	kept := make([]string, 0, len(names))
	for _, name := range names {
		if !strings.EqualFold(name, forwardedProtoHeader) {
			kept = append(kept, name)
		}
	}
	return kept
}

// withForwardedProtoFilter creates or updates the SnippetsFilter the Ingress's forwarded-proto
// routes reference. When it cannot be applied (no SnippetsFilter CRD, a SnippetsFilter of that name
// ingress-doperator does not manage, an API error), those routes are dropped with a warning: their
// redirected hostnames keep being redirected by the port 80 redirect route, while a route
// referencing a missing SnippetsFilter would fail its requests.
func (r *IngressReconciler) withForwardedProtoFilter(
	ctx context.Context,
	ingress *networkingv1.Ingress,
	routes []*gatewayv1.HTTPRoute,
) []*gatewayv1.HTTPRoute {
	kept := make([]*gatewayv1.HTTPRoute, 0, len(routes))
	ready, ensured := false, false
	for _, route := range routes {
		if !strings.HasSuffix(route.Name, forwardedProtoRouteSuffix) {
			kept = append(kept, route)
			continue
		}
		if !ensured {
			ready = r.ensureForwardedProtoFilter(ctx, ingress, route.Namespace)
			ensured = true
		}
		if ready {
			kept = append(kept, route)
		}
	}
	return kept
}

func (r *IngressReconciler) ensureForwardedProtoFilter(
	ctx context.Context,
	ingress *networkingv1.Ingress,
	namespace string,
) bool {
	filterName := utils.ForwardedProtoSnippetsFilterName(ingress.Name)
	var owner client.Object = ingress
	if r.IngressPostProcessingMode == IngressPostProcessingModeRemove {
		owner = nil
	}
	target := &gatewayv1.HTTPRoute{}
	target.Namespace = namespace
	ready, err := utils.EnsureSnippetsFilterForIngress(ctx, r.Client, r.Scheme, target, owner,
		ingress.Namespace, ingress.Name, filterName, utils.ForwardedProtoRedirectSnippets())
	if err == nil && ready {
		return true
	}
	reason := fmt.Sprintf("SnippetsFilter %s/%s could not be applied", namespace, filterName)
	if err != nil {
		reason += ": " + err.Error()
	}
	log.FromContext(ctx).Info("Not serving X-Forwarded-Proto: https requests on port 80",
		"namespace", ingress.Namespace, "name", ingress.Name, "reason", reason)
	r.recordWarning(ingress, "ForwardedProtoRouteSkipped", "plain HTTP requests marked as HTTPS by a proxy "+
		"keep being redirected to HTTPS: "+reason)
	return false
}
