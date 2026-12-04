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
	"net/http"
	"strings"

	"k8s.io/utils/ptr"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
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
// Every rule of httpRoute is kept with that header added to its matches, and the header is set
// to https towards the backend, as NGINX Gateway Fabric would otherwise pass "http" (the scheme it
// received). A last rule redirects every other request to HTTPS, so the hostnames keep being
// redirected without the header whichever port 80 routes NGINX Gateway Fabric consults.
func forwardedProtoRoute(httpRoute *gatewayv1.HTTPRoute, hostnames []gatewayv1.Hostname) *gatewayv1.HTTPRoute {
	route := httpRoute.DeepCopy()
	route.Name += forwardedProtoRouteSuffix
	route.Spec.Hostnames = hostnames
	parent := route.Spec.ParentRefs[0]
	parent.SectionName = ptr.To(gatewayv1.SectionName(httpListenerName))
	route.Spec.ParentRefs = []gatewayv1.ParentReference{parent}

	header := gatewayv1.HTTPHeaderMatch{
		Type:  ptr.To(gatewayv1.HeaderMatchExact),
		Name:  forwardedProtoHeader,
		Value: forwardedProtoHTTPS,
	}
	for i := range route.Spec.Rules {
		rule := &route.Spec.Rules[i]
		if len(rule.Matches) == 0 {
			rule.Matches = []gatewayv1.HTTPRouteMatch{{Path: &gatewayv1.HTTPPathMatch{
				Type: ptr.To(gatewayv1.PathMatchPathPrefix), Value: ptr.To("/"),
			}}}
		}
		for j := range rule.Matches {
			rule.Matches[j].Headers = append(rule.Matches[j].Headers, header)
		}
		setForwardedProtoHTTPS(rule)
	}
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
	return route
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
