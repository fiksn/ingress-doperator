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
	"encoding/json"
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

const (
	// ValuePlaceholder in a group's annotation values stands for the Gateway's group value as a DNS
	// label (see groupValueLabel), e.g. for "<value>.review.example.com". Two group values may give
	// the same label; a group whose annotations use it gets no Gateway for the newer value then.
	ValuePlaceholder = "${value}"
	// GatewayPlaceholder in a group's annotation values stands for the Gateway's name, which is
	// unique (it contains a hash of the group value, and shards have their own names).
	GatewayPlaceholder = "${gateway}"

	// GatewayGroupValueAnnotation records the group value a group Gateway was created for.
	GatewayGroupValueAnnotation = "ingress-doperator.fiction.si/gateway-group-value"

	// maxInfrastructureAnnotationValueLength is the Gateway API limit on infrastructure annotation values.
	maxInfrastructureAnnotationValueLength = 4096
)

// groupValueLabel returns the group value as used in Gateway names and for ValuePlaceholder:
// lowercased, with other characters than letters, digits and "-" replaced by "-", trimmed of "-".
func groupValueLabel(value string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(value) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	return strings.Trim(b.String(), "-")
}

// usesValuePlaceholder reports whether one of the group's annotation values contains ValuePlaceholder.
func (g GatewayGroup) usesValuePlaceholder() bool {
	for _, annotations := range []map[string]string{g.GatewayAnnotations, g.InfrastructureAnnotations} {
		for _, value := range annotations {
			if strings.Contains(value, ValuePlaceholder) {
				return true
			}
		}
	}
	return false
}

// expandGroupPlaceholders replaces ValuePlaceholder and GatewayPlaceholder in template.
func expandGroupPlaceholders(template, value, gatewayName string) string {
	return strings.NewReplacer(ValuePlaceholder, groupValueLabel(value), GatewayPlaceholder, gatewayName).
		Replace(template)
}

// applyGroupAnnotations marks a group Gateway with its group value and sets the group's Gateway and
// infrastructure annotations, placeholders expanded. Other annotations are left alone. Returns true
// if the Gateway changed.
func applyGroupAnnotations(gateway *gatewayv1.Gateway, group GatewayGroup, value string) bool {
	changed := false
	desired := map[string]string{GatewayGroupValueAnnotation: value}
	for key, template := range group.GatewayAnnotations {
		desired[key] = expandGroupPlaceholders(template, value, gateway.Name)
	}
	for key, annotation := range desired {
		if current, ok := gateway.Annotations[key]; ok && current == annotation {
			continue
		}
		if gateway.Annotations == nil {
			gateway.Annotations = make(map[string]string)
		}
		gateway.Annotations[key] = annotation
		changed = true
	}
	for key, template := range group.InfrastructureAnnotations {
		annotation := gatewayv1.AnnotationValue(expandGroupPlaceholders(template, value, gateway.Name))
		if gateway.Spec.Infrastructure == nil {
			gateway.Spec.Infrastructure = &gatewayv1.GatewayInfrastructure{}
		}
		infra := gateway.Spec.Infrastructure
		if current, ok := infra.Annotations[gatewayv1.AnnotationKey(key)]; ok && current == annotation {
			continue
		}
		if infra.Annotations == nil {
			infra.Annotations = make(map[gatewayv1.AnnotationKey]gatewayv1.AnnotationValue)
		}
		infra.Annotations[gatewayv1.AnnotationKey(key)] = annotation
		changed = true
	}
	return changed
}

// SetGatewayGroupAnnotations parses one --gateway-group-annotations (or, with infrastructure,
// --gateway-group-infrastructure-annotations) value, '<group>=<JSON object of annotations>', and
// adds the annotations to that group.
func SetGatewayGroupAnnotations(groups []GatewayGroup, raw string, infrastructure bool) error {
	name, object, found := strings.Cut(raw, "=")
	name = strings.TrimSpace(name)
	if !found || name == "" {
		return fmt.Errorf(`invalid value %q: expected '<group>={"key":"value",...}'`, raw)
	}
	annotations := map[string]string{}
	if err := json.Unmarshal([]byte(object), &annotations); err != nil {
		return fmt.Errorf("gateway group %s: annotations are not a JSON object of strings: %w", name, err)
	}
	for key, value := range annotations {
		if errs := validation.IsQualifiedName(key); len(errs) > 0 {
			return fmt.Errorf("gateway group %s: invalid annotation key %q: %s", name, key, strings.Join(errs, "; "))
		}
		if infrastructure && len(value) > maxInfrastructureAnnotationValueLength {
			return fmt.Errorf("gateway group %s: infrastructure annotation %s is longer than %d characters",
				name, key, maxInfrastructureAnnotationValueLength)
		}
	}
	for i := range groups {
		if groups[i].Name != name {
			continue
		}
		target := &groups[i].GatewayAnnotations
		if infrastructure {
			target = &groups[i].InfrastructureAnnotations
		}
		if *target == nil {
			*target = make(map[string]string, len(annotations))
		}
		for key, value := range annotations {
			(*target)[key] = value
		}
		return nil
	}
	return fmt.Errorf("unknown gateway group %q", name)
}

// groupValueCollision returns the name of another Gateway of the group whose group value gives the
// same ValuePlaceholder label as value, so that expanded annotations (e.g. DNS names) would be
// shared by two Gateways; "" when there is none or the group does not use ValuePlaceholder. Of two
// colliding Gateways that both exist, the older one (then the one with the smaller name) is kept, so
// the outcome does not flip between reconciles.
func (r *IngressReconciler) groupValueCollision(ctx context.Context, group GatewayGroup, value string) (string, error) {
	if !group.usesValuePlaceholder() {
		return "", nil
	}
	gateways := &gatewayv1.GatewayList{}
	if err := r.List(ctx, gateways, client.InNamespace(r.GatewayNamespace)); err != nil {
		return "", fmt.Errorf("failed to list Gateways: %w", err)
	}
	own := groupGatewayName(group.Name, value)
	var ownGateway *gatewayv1.Gateway
	for i := range gateways.Items {
		if gateways.Items[i].Name == own {
			ownGateway = &gateways.Items[i]
		}
	}
	label := groupValueLabel(value)
	for i := range gateways.Items {
		other := &gateways.Items[i]
		otherValue := other.Annotations[GatewayGroupValueAnnotation]
		if other.Annotations[GatewayGroupAnnotation] != group.Name || otherValue == "" || otherValue == value ||
			groupValueLabel(otherValue) != label {
			continue
		}
		if ownGateway != nil && olderGateway(ownGateway, other) {
			continue
		}
		return other.Name, nil
	}
	return "", nil
}

// olderGateway reports whether a was created before b (by name on equal timestamps).
func olderGateway(a, b *gatewayv1.Gateway) bool {
	if !a.CreationTimestamp.Equal(&b.CreationTimestamp) {
		return a.CreationTimestamp.Before(&b.CreationTimestamp)
	}
	return a.Name < b.Name
}
