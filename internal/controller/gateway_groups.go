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
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path"
	"strings"
	"time"

	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/fiksn/ingress-doperator/internal/translator"
	"github.com/fiksn/ingress-doperator/internal/utils"
)

const (
	// GatewayGroupAnnotation marks a Gateway created for a --gateway-group; the value is the group
	// name, which decides whether the Gateway is kept once no HTTPRoute uses it.
	GatewayGroupAnnotation = "ingress-doperator.fiction.si/gateway-group"

	nginxProxyKind    = "NginxProxy"
	nginxProxyCRDName = "nginxproxies.gateway.nginx.org"

	// gatewayGroupRetryInterval is how often an Ingress kept on its class Gateway because its
	// group's NginxProxy does not exist is checked again.
	gatewayGroupRetryInterval = time.Minute

	groupByLabel      = "label"
	groupByAnnotation = "annotation"
	groupByIngress    = "ingress"

	// maxGatewayNameLength keeps Gateway names valid DNS labels; Gateway controllers commonly
	// derive Service names (limited to 63 characters) from the Gateway name.
	maxGatewayNameLength  = 63
	gatewayNameHashLength = 8
	// shardSuffixReserve leaves room in group Gateway names for a shard suffix such as "-999".
	shardSuffixReserve = 4
)

// GatewayGroup is one --gateway-group: the Ingresses matching Patterns are given one Gateway per
// value of their label or annotation Key, shared across namespaces, or with ByIngress one Gateway
// per Ingress. With NginxProxy set, those Gateways reference that NginxProxy (in the Gateway
// namespace) as their parameters. With KeepGateways, the group's Gateways are kept instead of
// deleted once no HTTPRoute uses them. GatewayAnnotations (metadata) and InfrastructureAnnotations
// (spec.infrastructure.annotations) are set on the group's Gateways, with ValuePlaceholder and
// GatewayPlaceholder expanded.
type GatewayGroup struct {
	Name                      string
	Patterns                  []string
	ByIngress                 bool
	FromLabel                 bool
	Key                       string
	NginxProxy                string
	KeepGateways              bool
	GatewayAnnotations        map[string]string
	InfrastructureAnnotations map[string]string
}

// ParseGatewayGroup parses one --gateway-group value:
// "<name>;<namespace/name pattern>,...;label:<key>|annotation:<key>|ingress[;<NginxProxy name>[;keep]]".
func ParseGatewayGroup(raw string) (GatewayGroup, error) {
	parts := strings.Split(raw, ";")
	if len(parts) < 3 || len(parts) > 5 {
		return GatewayGroup{}, fmt.Errorf("invalid gateway group %q: expected "+
			"'<name>;<namespace/name>,...;label:<key>|annotation:<key>|ingress[;<NginxProxy>[;keep]]'", raw)
	}
	group := GatewayGroup{Name: strings.TrimSpace(parts[0])}
	if errs := validation.IsDNS1123Label(group.Name); len(errs) > 0 {
		return GatewayGroup{}, fmt.Errorf("invalid gateway group name %q: %s", group.Name, strings.Join(errs, "; "))
	}
	for _, pattern := range utils.ParseCommaSeparatedList(parts[1]) {
		if strings.Count(pattern, "/") != 1 {
			return GatewayGroup{}, fmt.Errorf("gateway group %s: invalid pattern %q (expected namespace/name)",
				group.Name, pattern)
		}
		if _, err := path.Match(pattern, ""); err != nil {
			return GatewayGroup{}, fmt.Errorf("gateway group %s: invalid pattern %q: %w", group.Name, pattern, err)
		}
		group.Patterns = append(group.Patterns, pattern)
	}
	if len(group.Patterns) == 0 {
		return GatewayGroup{}, fmt.Errorf("gateway group %s: no namespace/name patterns", group.Name)
	}
	if err := parseGroupBy(&group, strings.TrimSpace(parts[2])); err != nil {
		return GatewayGroup{}, err
	}
	if len(parts) >= 4 {
		group.NginxProxy = strings.TrimSpace(parts[3])
		if errs := validation.IsDNS1123Subdomain(group.NginxProxy); group.NginxProxy != "" && len(errs) > 0 {
			return GatewayGroup{}, fmt.Errorf("gateway group %s: invalid NginxProxy name %q", group.Name, group.NginxProxy)
		}
	}
	if len(parts) == 5 {
		switch keep := strings.TrimSpace(parts[4]); keep {
		case "keep":
			group.KeepGateways = true
		case "":
		default:
			return GatewayGroup{}, fmt.Errorf("gateway group %s: last field %q must be keep or empty", group.Name, keep)
		}
	}
	return group, nil
}

// parseGroupBy sets how the group's Ingresses are grouped: "ingress", "label:<key>" or
// "annotation:<key>".
func parseGroupBy(group *GatewayGroup, groupBy string) error {
	if groupBy == groupByIngress {
		group.ByIngress = true
		return nil
	}
	source, key, found := strings.Cut(groupBy, ":")
	if !found || (source != groupByLabel && source != groupByAnnotation) {
		return fmt.Errorf("gateway group %s: group by %q must be ingress, label:<key> or annotation:<key>",
			group.Name, groupBy)
	}
	if errs := validation.IsQualifiedName(key); len(errs) > 0 {
		return fmt.Errorf("gateway group %s: invalid key %q: %s", group.Name, key, strings.Join(errs, "; "))
	}
	group.FromLabel, group.Key = source == groupByLabel, key
	return nil
}

// ValidateGatewayGroups checks that the group names are unique: they prefix the Gateway names.
func ValidateGatewayGroups(groups []GatewayGroup) error {
	seen := make(map[string]bool, len(groups))
	for _, group := range groups {
		if seen[group.Name] {
			return fmt.Errorf("duplicate gateway group name %q", group.Name)
		}
		seen[group.Name] = true
	}
	return nil
}

// gatewayGroupFor returns the first group whose patterns match the Ingress, or nil.
func gatewayGroupFor(groups []GatewayGroup, ingress *networkingv1.Ingress) *GatewayGroup {
	key := ingress.Namespace + "/" + ingress.Name
	for i := range groups {
		for _, pattern := range groups[i].Patterns {
			// Patterns are validated at startup, so Match cannot fail here.
			if matched, _ := path.Match(pattern, key); matched {
				return &groups[i]
			}
		}
	}
	return nil
}

// value returns the Ingress's value of the group's label or annotation, or its namespace/name for
// a group by Ingress.
func (g GatewayGroup) value(ingress *networkingv1.Ingress) string {
	if g.ByIngress {
		return ingress.Namespace + "/" + ingress.Name
	}
	if g.FromLabel {
		return strings.TrimSpace(ingress.Labels[g.Key])
	}
	return strings.TrimSpace(ingress.Annotations[g.Key])
}

// groupGatewayName returns <group>-<value>-<hash> (at most 59 characters, leaving room for a shard
// suffix in a 63-character DNS label; the value of a group by Ingress is <namespace>/<name>): the
// value is given as groupValueLabel, and the hash of "group/value" keeps names unique when that or
// shortening makes two values alike.
func groupGatewayName(group, value string) string {
	sum := sha256.Sum256([]byte(group + "/" + value))
	suffix := "-" + hex.EncodeToString(sum[:])[:gatewayNameHashLength]
	readable := group + "-" + groupValueLabel(value)
	if limit := maxGatewayNameLength - shardSuffixReserve - len(suffix); len(readable) > limit {
		readable = readable[:limit]
	}
	return strings.TrimRight(readable, "-") + suffix
}

// groupGatewayFor returns the group Gateway of the Ingress, or "" when it gets none: it matches no
// group, it lacks the group's label or annotation (warning), or the group's NginxProxy does not
// exist (warning; retry is true, as creating the NginxProxy does not trigger a reconcile). Without
// that NginxProxy, NGINX Gateway Fabric would provision the Gateway with the GatewayClass's
// parameters (e.g. a load balancer), so the Ingress stays on its class Gateway instead. The same
// holds (warning, retry) when another Gateway of the group has a value with the same
// ValuePlaceholder label, see groupValueCollision.
func (r *IngressReconciler) groupGatewayFor(
	ctx context.Context,
	ingress *networkingv1.Ingress,
) (name string, retry bool) {
	group := gatewayGroupFor(r.GatewayGroups, ingress)
	if group == nil {
		return "", false
	}
	value := group.value(ingress)
	if value == "" {
		source := groupByAnnotation
		if group.FromLabel {
			source = groupByLabel
		}
		r.recordWarning(ingress, "GatewayGroupValueMissing", fmt.Sprintf("Ingress matches gateway group %s but has "+
			"no %s %s; it stays on its ingress class's Gateway", group.Name, source, group.Key))
		return "", false
	}
	if group.NginxProxy != "" {
		exists, err := r.nginxProxyExists(ctx, group.NginxProxy)
		if err != nil || !exists {
			reason := "does not exist"
			if err != nil {
				reason = "could not be read: " + err.Error()
			}
			log.FromContext(ctx).Info("Not using group Gateway: its NginxProxy is missing",
				"namespace", ingress.Namespace, "name", ingress.Name, "group", group.Name, "nginxProxy", group.NginxProxy)
			r.recordWarning(ingress, "GatewayGroupNginxProxyMissing", fmt.Sprintf("NginxProxy %s/%s of gateway group %s "+
				"%s; not creating the group Gateway, the Ingress stays on its ingress class's Gateway",
				r.GatewayNamespace, group.NginxProxy, group.Name, reason))
			return "", true
		}
	}
	collision, err := r.groupValueCollision(ctx, *group, value)
	if err != nil || collision != "" {
		reason := fmt.Sprintf("Gateway %s of gateway group %s has a value that gives the same %s as %q",
			collision, group.Name, ValuePlaceholder, value)
		if err != nil {
			reason = fmt.Sprintf("could not check gateway group %s for %s collisions: %v", group.Name, ValuePlaceholder, err)
		}
		log.FromContext(ctx).Info("Not using group Gateway: "+reason,
			"namespace", ingress.Namespace, "name", ingress.Name, "group", group.Name)
		r.recordWarning(ingress, "GatewayGroupValueCollision", reason+"; not creating the group Gateway, "+
			"the Ingress stays on its ingress class's Gateway")
		return "", true
	}
	return groupGatewayName(group.Name, value), false
}

func (r *IngressReconciler) nginxProxyExists(ctx context.Context, name string) (bool, error) {
	return nginxProxyExists(ctx, r.reader(), r.GatewayNamespace, name)
}

// nginxProxyExists reports whether the NginxProxy namespace/name exists (false without its CRD).
func nginxProxyExists(ctx context.Context, reader client.Reader, namespace, name string) (bool, error) {
	version, ok, err := utils.GetCRDVersion(ctx, reader, nginxProxyCRDName)
	if err != nil || !ok {
		return false, err
	}
	nginxProxy := &unstructured.Unstructured{}
	nginxProxy.SetGroupVersionKind(schema.GroupVersionKind{
		Group: utils.NginxGatewayGroup, Version: version, Kind: nginxProxyKind,
	})
	err = reader.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, nginxProxy)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	return err == nil, err
}

// isGroupGatewayOf reports whether gatewayName is the group Gateway of the Ingress or one of its
// shards (<group Gateway>-<N>, see --gateway-sharding).
func isGroupGatewayOf(groups []GatewayGroup, ingress *networkingv1.Ingress, gatewayName string) (*GatewayGroup, bool) {
	if ingress == nil {
		return nil, false
	}
	group := gatewayGroupFor(groups, ingress)
	if group == nil {
		return nil, false
	}
	value := group.value(ingress)
	return group, value != "" && gatewayShardIndex(groupGatewayName(group.Name, value), gatewayName) > 0
}

// applyGatewayParameters sets spec.infrastructure.parametersRef of a managed Gateway: a group
// Gateway of the Ingress (or a shard of it) is marked as such and references its group's NginxProxy
// (none when the group has none) and gets the group's annotations; a shared Gateway references the NginxProxy --nginx-proxy-by-class
// gives the Ingress's class, when that NginxProxy exists (it would otherwise be provisioned with
// the GatewayClass's parameters anyway). Shared Gateways are left alone without
// --nginx-proxy-by-class, and group Gateways of other Ingresses always. Returns true if the
// Gateway changed.
func (r *HTTPRouteReconciler) applyGatewayParameters(
	ctx context.Context,
	gateway *gatewayv1.Gateway,
	ingress *networkingv1.Ingress,
) bool {
	if group, ok := isGroupGatewayOf(r.GatewayGroups, ingress, gateway.Name); ok {
		changed := false
		if gateway.Annotations[GatewayGroupAnnotation] != group.Name {
			if gateway.Annotations == nil {
				gateway.Annotations = make(map[string]string)
			}
			gateway.Annotations[GatewayGroupAnnotation] = group.Name
			changed = true
		}
		changed = applyGroupAnnotations(gateway, *group, group.value(ingress)) || changed
		return setParametersRef(gateway, group.NginxProxy) || changed
	}
	if ingress == nil || len(r.NginxProxyByClass) == 0 || gateway.Annotations[GatewayGroupAnnotation] != "" {
		return false
	}
	ingressClass := ingressClassOf(ingress, r.IngressClassEmpty)
	name := translator.ClassInfrastructureAnnotations(r.NginxProxyByClass, ingressClass)[nginxProxyRuleKey]
	if name != "" {
		exists, err := nginxProxyExists(ctx, r.Client, r.GatewayNamespace, name)
		if err != nil || !exists {
			log.FromContext(ctx).Info("Not referencing the NginxProxy of the ingress class: it does not exist",
				"gateway", gateway.Name, "ingressClass", ingressClass, "nginxProxy", name, "error", err)
			name = ""
		}
	}
	return setParametersRef(gateway, name)
}

// setParametersRef points spec.infrastructure.parametersRef at the NginxProxy name, or removes it
// for an empty name. Returns true if the Gateway changed.
func setParametersRef(gateway *gatewayv1.Gateway, name string) bool {
	var desired *gatewayv1.LocalParametersReference
	if name != "" {
		desired = &gatewayv1.LocalParametersReference{Group: utils.NginxGatewayGroup, Kind: nginxProxyKind, Name: name}
	}
	var current *gatewayv1.LocalParametersReference
	if gateway.Spec.Infrastructure != nil {
		current = gateway.Spec.Infrastructure.ParametersRef
	}
	if (current == nil) == (desired == nil) && (current == nil || *current == *desired) {
		return false
	}
	if gateway.Spec.Infrastructure == nil {
		gateway.Spec.Infrastructure = &gatewayv1.GatewayInfrastructure{}
	}
	gateway.Spec.Infrastructure.ParametersRef = desired
	return true
}

// nginxProxyRuleKey is the key of the NginxProxy name in the --nginx-proxy-by-class rules.
const nginxProxyRuleKey = "nginxProxy"

// ParseNginxProxyByClass parses --nginx-proxy-by-class: "ingressClassPattern:nginxProxy;...", with
// the pattern syntax of --annotations-by-class (globs, "!glob" for the classes it does not match,
// "!" as the fallback; later rules win).
func ParseNginxProxyByClass(raw string) ([]translator.IngressClassAnnotationsRule, error) {
	var rules []translator.IngressClassAnnotationsRule
	for _, entry := range strings.Split(raw, ";") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		pattern, name, found := strings.Cut(entry, ":")
		pattern, name = strings.TrimSpace(pattern), strings.TrimSpace(name)
		if !found || pattern == "" {
			return nil, fmt.Errorf("invalid entry %q: expected ingressClassPattern:nginxProxy", entry)
		}
		if errs := validation.IsDNS1123Subdomain(name); len(errs) > 0 {
			return nil, fmt.Errorf("invalid NginxProxy name %q in %q", name, entry)
		}
		rules = append(rules, translator.IngressClassAnnotationsRule{
			Pattern: pattern, Annotations: map[string]string{nginxProxyRuleKey: name},
		})
	}
	return rules, nil
}

// keepsWhenEmpty reports whether a managed Gateway is kept instead of deleted once no HTTPRoute
// uses it: a group Gateway when its group has KeepGateways (not when the group is no longer
// configured), any other Gateway (the shared Gateways and their shards) with keepShared.
func keepsWhenEmpty(gateway *gatewayv1.Gateway, groups []GatewayGroup, keepShared bool) bool {
	name, isGroup := gateway.Annotations[GatewayGroupAnnotation]
	if !isGroup {
		return keepShared
	}
	for _, group := range groups {
		if group.Name == name {
			return group.KeepGateways
		}
	}
	return false
}
