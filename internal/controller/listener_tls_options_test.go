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
	"strings"
	"testing"

	networkingv1 "k8s.io/api/networking/v1"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/fiksn/ingress-doperator/internal/translator"
)

const (
	ecdhCurveOption      = "nginx.org/ssl-ecdh-curve"
	sessionTimeoutOption = "nginx.org/ssl-session-timeout"
	pqCurves             = "X25519MLKEM768:X25519:prime256v1"
)

func TestParseListenerTLSOptions(t *testing.T) {
	got, err := ParseListenerTLSOptions(" " + ecdhCurveOption + "=" + pqCurves + ", " + sessionTimeoutOption + "=1h ,")
	if err != nil {
		t.Fatalf("ParseListenerTLSOptions() error: %v", err)
	}
	if len(got) != 2 || got[ecdhCurveOption] != pqCurves || got[sessionTimeoutOption] != "1h" {
		t.Errorf("ParseListenerTLSOptions() = %v", got)
	}
	if got, err := ParseListenerTLSOptions(""); err != nil || len(got) != 0 {
		t.Errorf("ParseListenerTLSOptions(\"\") = %v, %v; want no options", got, err)
	}
}

func TestParseListenerTLSOptions_EscapedComma(t *testing.T) {
	got, err := ParseListenerTLSOptions(sessionTimeoutOption + `=1h\,2h,` + ecdhCurveOption + "=" + pqCurves)
	if err != nil {
		t.Fatalf("ParseListenerTLSOptions() error: %v", err)
	}
	if len(got) != 2 || got[sessionTimeoutOption] != "1h,2h" || got[ecdhCurveOption] != pqCurves {
		t.Errorf("ParseListenerTLSOptions() = %v, want the escaped comma kept in one value", got)
	}
}

func TestParseListenerTLSOptions_Invalid(t *testing.T) {
	tooMany := make([]string, 0, maxListenerTLSOptions+1)
	for i := 0; i <= maxListenerTLSOptions; i++ {
		tooMany = append(tooMany, fmt.Sprintf("example.com/option-%d=x", i))
	}
	for name, raw := range map[string]string{
		"missing value separator": ecdhCurveOption,
		"invalid key":             "nginx.org/ssl ecdh=auto",
		"key ending in a dash":    "nginx.org/ssl-=auto",
		"empty key":               "=auto",
		"too many options":        strings.Join(tooMany, ","),
		"value too long":          ecdhCurveOption + "=" + strings.Repeat("a", maxListenerTLSOptionValueLen+1),
	} {
		t.Run(name, func(t *testing.T) {
			if got, err := ParseListenerTLSOptions(raw); err == nil {
				t.Errorf("ParseListenerTLSOptions(%q) = %v, want an error", raw, got)
			}
		})
	}
}

func TestParseListenerTLSOptionsByClass(t *testing.T) {
	rules, err := ParseListenerTLSOptionsByClass("*private*:"+ecdhCurveOption+"="+pqCurves+";!:"+ecdhCurveOption+"=auto",
		map[string]string{sessionTimeoutOption: "1h"})
	if err != nil {
		t.Fatalf("ParseListenerTLSOptionsByClass() error: %v", err)
	}
	if len(rules) != 2 || rules[0].Pattern != "*private*" || rules[0].Annotations[ecdhCurveOption] != pqCurves {
		t.Errorf("ParseListenerTLSOptionsByClass() = %+v", rules)
	}

	if _, err := ParseListenerTLSOptionsByClass("*:bad key=x", nil); err == nil {
		t.Error("ParseListenerTLSOptionsByClass() accepted an invalid key")
	}
	global := make(map[string]string, maxListenerTLSOptions)
	for i := 0; i < maxListenerTLSOptions; i++ {
		global[fmt.Sprintf("example.com/option-%d", i)] = "x"
	}
	if _, err := ParseListenerTLSOptionsByClass("*:example.com/extra=x", global); err == nil {
		t.Error("ParseListenerTLSOptionsByClass() accepted a rule exceeding the limit together with the global options")
	}
}

func tlsOptionsOf(listener gatewayv1.Listener) map[string]string {
	if listener.TLS == nil {
		return nil
	}
	options := make(map[string]string, len(listener.TLS.Options))
	for key, value := range listener.TLS.Options {
		options[string(key)] = string(value)
	}
	return options
}

func TestListenerTLSOptions_SetOnNewListenersByClass(t *testing.T) {
	tests := []struct {
		class string
		want  map[string]string
	}{
		{"private", map[string]string{ecdhCurveOption: pqCurves, sessionTimeoutOption: "1h"}},
		{"public", map[string]string{ecdhCurveOption: "auto", sessionTimeoutOption: "1h"}},
	}
	for _, tt := range tests {
		t.Run(tt.class, func(t *testing.T) {
			ingress := multiHostIngress(hostRule(consoleHost, ingressPath("/", networkingv1.PathTypePrefix, "web", numberedPort(80))))
			ingress.Spec.IngressClassName = &tt.class
			r := newTranslationReconciler(t, ingress)
			r.ListenerTLSOptions = map[string]string{ecdhCurveOption: "auto", sessionTimeoutOption: "1h"}
			r.ListenerTLSOptionsByClass = []translator.IngressClassAnnotationsRule{
				{Pattern: "priv*", Annotations: map[string]string{ecdhCurveOption: pqCurves}},
			}

			reconcileIngress(t, r, ingress)

			gateways := &gatewayv1.GatewayList{}
			if err := r.List(context.Background(), gateways); err != nil || len(gateways.Items) != 1 {
				t.Fatalf("got Gateways %v (err %v), want one", gateways.Items, err)
			}
			listeners := 0
			for _, listener := range gateways.Items[0].Spec.Listeners {
				if listener.Protocol != gatewayv1.HTTPSProtocolType {
					continue
				}
				listeners++
				got := tlsOptionsOf(listener)
				if len(got) != len(tt.want) || got[ecdhCurveOption] != tt.want[ecdhCurveOption] ||
					got[sessionTimeoutOption] != tt.want[sessionTimeoutOption] {
					t.Errorf("listener %s tls.options = %v, want %v", listener.Name, got, tt.want)
				}
			}
			if listeners == 0 {
				t.Fatal("no HTTPS listener written")
			}
		})
	}
}

func TestListenerTLSOptions_FullReconcileUpdatesExistingListenersOnce(t *testing.T) {
	const host = "web.example.com"
	gw := testGateway("nginx-private", true, host)
	gw.Spec.Listeners[0].Name = gatewayv1.SectionName(translator.ListenerNameForHostname(host))
	ingress := classIngress("nginx-private")
	ingress.Spec.Rules = []networkingv1.IngressRule{{Host: host}}
	ingress.Spec.TLS = []networkingv1.IngressTLS{{Hosts: []string{host}, SecretName: "web-tls"}}
	route := testRoute("web", "nginx-private", "nginx-private", host)
	route.Annotations[translator.SourceAnnotation] = "app/web"
	r := newReleaseReconciler(t, gw, route, ingress)
	r.ListenerTLSOptionsByClass = []translator.IngressClassAnnotationsRule{
		{Pattern: "*private*", Annotations: map[string]string{ecdhCurveOption: pqCurves}},
	}
	routes := []gatewayv1.HTTPRoute{*route}

	if _, err := r.reconcileGatewayListeners(context.Background(), "nginx-private", routes); err != nil {
		t.Fatalf("reconcileGatewayListeners() error: %v", err)
	}
	got, _ := getGateway(t, r, "nginx-private")
	if options := tlsOptionsOf(got.Spec.Listeners[0]); options[ecdhCurveOption] != pqCurves {
		t.Fatalf("listener tls.options = %v, want %s=%s", options, ecdhCurveOption, pqCurves)
	}

	updated, err := r.reconcileGatewayListeners(context.Background(), "nginx-private", routes)
	if err != nil {
		t.Fatalf("second reconcileGatewayListeners() error: %v", err)
	}
	if updated {
		t.Error("second reconcileGatewayListeners() updated the Gateway again, want no change")
	}
}

func TestListenerTLSOptions_NoneConfiguredLeavesOptionsUnset(t *testing.T) {
	ingress := multiHostIngress(hostRule(consoleHost, ingressPath("/", networkingv1.PathTypePrefix, "web", numberedPort(80))))
	r := newTranslationReconciler(t, ingress)

	reconcileIngress(t, r, ingress)

	gateways := &gatewayv1.GatewayList{}
	if err := r.List(context.Background(), gateways); err != nil {
		t.Fatal(err)
	}
	for _, gateway := range gateways.Items {
		for _, listener := range gateway.Spec.Listeners {
			if listener.TLS != nil && listener.TLS.Options != nil {
				t.Errorf("listener %s has tls.options %v without configured options", listener.Name, listener.TLS.Options)
			}
		}
	}
}

// The per-route merge that runs for every HTTPRoute at operator start must bring the options of
// existing listeners in line, or a changed flag only reaches listeners created afterwards.
func TestListenerTLSOptions_RouteMergeUpdatesExistingListeners(t *testing.T) {
	const host = "web.example.com"
	ingress := classIngress("nginx-private")
	ingress.Spec.Rules = []networkingv1.IngressRule{{Host: host}}
	ingress.Spec.TLS = []networkingv1.IngressTLS{{Hosts: []string{host}, SecretName: "web-tls"}}
	route := testRoute("web", "nginx-private", "nginx-private", host)
	newGateway := func(options map[gatewayv1.AnnotationKey]gatewayv1.AnnotationValue) *gatewayv1.Gateway {
		gw := testGateway("nginx-private", true, host)
		gw.Spec.Listeners[0].Name = gatewayv1.SectionName(translator.ListenerNameForHostname(host))
		mode := gatewayv1.TLSModeTerminate
		gw.Spec.Listeners[0].TLS = &gatewayv1.ListenerTLSConfig{
			Mode:            &mode,
			CertificateRefs: []gatewayv1.SecretObjectReference{{Name: "web-tls"}},
			Options:         options,
		}
		return gw
	}
	pq := map[gatewayv1.AnnotationKey]gatewayv1.AnnotationValue{ecdhCurveOption: pqCurves}

	tests := []struct {
		name        string
		existing    map[gatewayv1.AnnotationKey]gatewayv1.AnnotationValue
		configured  map[string]string
		wantUpdated bool
		want        map[string]string
	}{
		{name: "options added", configured: map[string]string{ecdhCurveOption: pqCurves},
			wantUpdated: true, want: map[string]string{ecdhCurveOption: pqCurves}},
		{name: "options unchanged", existing: pq, configured: map[string]string{ecdhCurveOption: pqCurves},
			wantUpdated: false, want: map[string]string{ecdhCurveOption: pqCurves}},
		{name: "options removed", existing: pq, wantUpdated: true, want: map[string]string{}},
		{name: "none configured or set", wantUpdated: false, want: map[string]string{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gw := newGateway(tt.existing)
			r := newReleaseReconciler(t)
			r.ListenerTLSOptions = tt.configured

			updated, _ := r.updateGatewayListeners(context.Background(), gw, route, ingress)

			if updated != tt.wantUpdated {
				t.Errorf("updateGatewayListeners() updated = %v, want %v", updated, tt.wantUpdated)
			}
			got := tlsOptionsOf(gw.Spec.Listeners[0])
			if len(got) != len(tt.want) || got[ecdhCurveOption] != tt.want[ecdhCurveOption] {
				t.Errorf("listener tls.options = %v, want %v", got, tt.want)
			}
			if len(gw.Spec.Listeners[0].TLS.CertificateRefs) != 1 {
				t.Errorf("certificateRefs changed: %v", gw.Spec.Listeners[0].TLS.CertificateRefs)
			}
		})
	}
}
