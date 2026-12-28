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
	"fmt"
	"maps"
	"regexp"
	"strings"

	networkingv1 "k8s.io/api/networking/v1"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/fiksn/ingress-doperator/internal/translator"
)

// Gateway API limits on listener tls.options; the API server rejects a Gateway that breaks them,
// which would stop every listener update of that Gateway.
const (
	maxListenerTLSOptions        = 16
	maxListenerTLSOptionValueLen = 4096
)

// listenerTLSOptionKeyRe is the Gateway API AnnotationKey pattern.
var listenerTLSOptionKeyRe = regexp.MustCompile(
	`^([a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*/)?([A-Za-z0-9][-A-Za-z0-9_.]{0,61})?[A-Za-z0-9]$`)

// ParseListenerTLSOptions parses --gateway-listener-tls-options: comma-separated key=value pairs,
// e.g. "nginx.org/ssl-ecdh-curve=X25519MLKEM768:X25519:prime256v1".
func ParseListenerTLSOptions(raw string) (map[string]string, error) {
	options := make(map[string]string)
	for _, pair := range translator.SplitEscaped(raw, ',') {
		pair = strings.TrimSpace(pair)
		if pair == "" {
			continue
		}
		key, value, found := strings.Cut(pair, "=")
		if !found {
			return nil, fmt.Errorf("invalid listener TLS option %q (expected key=value)", pair)
		}
		options[translator.UnescapeSeparators(strings.TrimSpace(key))] =
			translator.UnescapeSeparators(strings.TrimSpace(value))
	}
	if err := validateListenerTLSOptions(options); err != nil {
		return nil, err
	}
	return options, nil
}

// ParseListenerTLSOptionsByClass parses --gateway-listener-tls-options-by-class:
// "ingressClassPattern:key=value,key=value;pattern2:key=value", with "!" as the pattern for
// Gateways whose class matches no other pattern. Each rule is checked together with global.
func ParseListenerTLSOptionsByClass(raw string, global map[string]string) ([]translator.IngressClassAnnotationsRule, error) {
	rules, err := translator.ParseIngressClassAnnotationsByClass(raw)
	if err != nil {
		return nil, err
	}
	for _, rule := range rules {
		merged := maps.Clone(global)
		if merged == nil {
			merged = make(map[string]string)
		}
		maps.Copy(merged, rule.Annotations)
		if err := validateListenerTLSOptions(merged); err != nil {
			return nil, fmt.Errorf("pattern %q: %w", rule.Pattern, err)
		}
	}
	return rules, nil
}

func validateListenerTLSOptions(options map[string]string) error {
	if len(options) > maxListenerTLSOptions {
		return fmt.Errorf("%d listener TLS options, Gateway API allows at most %d", len(options), maxListenerTLSOptions)
	}
	for key, value := range options {
		if len(key) > 253 || !listenerTLSOptionKeyRe.MatchString(key) {
			return fmt.Errorf("invalid listener TLS option key %q (expected e.g. nginx.org/ssl-ecdh-curve)", key)
		}
		if len(value) > maxListenerTLSOptionValueLen {
			return fmt.Errorf("listener TLS option %s is longer than %d characters", key, maxListenerTLSOptionValueLen)
		}
	}
	return nil
}

// listenerTLSOptions returns the tls.options of the HTTPS listeners of a Gateway whose Ingresses
// have the class of ingress: ListenerTLSOptions with the matching ListenerTLSOptionsByClass rules
// on top (or the "!" rules when none matches). Returns nil when there are none.
func (r *HTTPRouteReconciler) listenerTLSOptions(
	ingress *networkingv1.Ingress,
) map[gatewayv1.AnnotationKey]gatewayv1.AnnotationValue {
	merged := maps.Clone(r.ListenerTLSOptions)
	if merged == nil {
		merged = make(map[string]string)
	}
	if ingress != nil && len(r.ListenerTLSOptionsByClass) > 0 {
		ingressClass := ingressClassOf(ingress, r.IngressClassEmpty)
		maps.Copy(merged, translator.ClassInfrastructureAnnotations(r.ListenerTLSOptionsByClass, ingressClass))
	}
	if len(merged) == 0 {
		return nil
	}
	options := make(map[gatewayv1.AnnotationKey]gatewayv1.AnnotationValue, len(merged))
	for key, value := range merged {
		options[gatewayv1.AnnotationKey(key)] = gatewayv1.AnnotationValue(value)
	}
	return options
}

// withTLSOptions returns a copy of tls with its options replaced by options; nil stays nil.
func withTLSOptions(
	tls *gatewayv1.ListenerTLSConfig,
	options map[gatewayv1.AnnotationKey]gatewayv1.AnnotationValue,
) *gatewayv1.ListenerTLSConfig {
	if tls == nil {
		return nil
	}
	out := tls.DeepCopy()
	out.Options = maps.Clone(options)
	return out
}
