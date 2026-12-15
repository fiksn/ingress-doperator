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
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

const (
	targetAnnotation   = "external-dns.kubernetes.io/target"
	hostnameAnnotation = "external-dns.kubernetes.io/hostname"
	ttlAnnotation      = "external-dns.kubernetes.io/ttl"
)

// annotatedReviewGroups is reviewGroups with DNS annotations using both placeholders.
func annotatedReviewGroups() []GatewayGroup {
	groups := reviewGroups()
	groups[0].GatewayAnnotations = map[string]string{targetAnnotation: "${value}.review.example.com"}
	groups[0].InfrastructureAnnotations = map[string]string{
		hostnameAnnotation: "${value}.review.example.com,${gateway}.example.com",
		ttlAnnotation:      "15",
	}
	return groups
}

// groupGateway returns a group Gateway of the review group created at the given time for value.
func groupGateway(value string, created time.Time) *gatewayv1.Gateway {
	gateway := testGateway(groupGatewayName("review", value), true, "existing-"+groupValueLabel(value)+".example.com")
	gateway.Annotations[GatewayGroupAnnotation] = "review"
	gateway.Annotations[GatewayGroupValueAnnotation] = value
	gateway.CreationTimestamp = metav1.NewTime(created)
	return gateway
}

func infrastructureAnnotation(gateway *gatewayv1.Gateway, key string) string {
	if gateway.Spec.Infrastructure == nil {
		return ""
	}
	return string(gateway.Spec.Infrastructure.Annotations[gatewayv1.AnnotationKey(key)])
}

func TestGatewayGroupAnnotations_PlaceholdersExpanded(t *testing.T) {
	ingress := groupIngress("review-apps", "web", "Feature_X")
	r := newTranslationReconciler(t, ingress, nginxProxyCRD(), groupProxy())
	r.GatewayGroups = annotatedReviewGroups()

	reconcileIngress(t, r, ingress)

	name := groupGatewayName("review", "Feature_X")
	gateway, ok := getGatewayFrom(t, r.Client, name)
	if !ok {
		t.Fatalf("group Gateway %s was not created", name)
	}
	if got := gateway.Annotations[targetAnnotation]; got != "feature-x.review.example.com" {
		t.Errorf("%s = %q, want feature-x.review.example.com", targetAnnotation, got)
	}
	if got := gateway.Annotations[GatewayGroupValueAnnotation]; got != "Feature_X" {
		t.Errorf("%s = %q, want the original value Feature_X", GatewayGroupValueAnnotation, got)
	}
	wantHostname := "feature-x.review.example.com," + name + ".example.com"
	if got := infrastructureAnnotation(gateway, hostnameAnnotation); got != wantHostname {
		t.Errorf("infrastructure %s = %q, want %q", hostnameAnnotation, got, wantHostname)
	}
	if got := infrastructureAnnotation(gateway, ttlAnnotation); got != "15" {
		t.Errorf("infrastructure %s = %q, want 15", ttlAnnotation, got)
	}
	if ref := gateway.Spec.Infrastructure.ParametersRef; ref == nil || ref.Name != groupNginxProxy {
		t.Errorf("parametersRef = %+v, want NginxProxy %s next to the annotations", ref, groupNginxProxy)
	}
}

func TestGatewayGroupAnnotations_ShardGetsItsOwnGatewayName(t *testing.T) {
	ingress := groupIngress("review-apps", "web", "feature-x")
	base := groupGatewayName("review", "feature-x")
	full := testGateway(base, true, fillerHosts("a", MaxGatewayListeners)...)
	full.Annotations[GatewayGroupAnnotation] = "review"
	r := newTranslationReconciler(t, ingress, full, nginxProxyCRD(), groupProxy())
	r.GatewayGroups = annotatedReviewGroups()
	r.GatewaySharding = true

	reconcileIngress(t, r, ingress)

	shard := gatewayShardName(base, 2)
	gateway, ok := getGatewayFrom(t, r.Client, shard)
	if !ok {
		t.Fatalf("shard %s was not created", shard)
	}
	wantHostname := "feature-x.review.example.com," + shard + ".example.com"
	if got := infrastructureAnnotation(gateway, hostnameAnnotation); got != wantHostname {
		t.Errorf("shard infrastructure %s = %q, want %q", hostnameAnnotation, got, wantHostname)
	}
}

func TestGatewayGroupAnnotations_ReplaceStaleValuesKeepOthers(t *testing.T) {
	ingress := groupIngress("review-apps", "web", "feature-x")
	existing := testGateway(groupGatewayName("review", "feature-x"), true, "web.example.com")
	existing.Annotations[targetAnnotation] = "old.example.com"
	existing.Annotations["example.com/other"] = "kept"
	existing.Spec.Infrastructure = &gatewayv1.GatewayInfrastructure{
		Annotations: map[gatewayv1.AnnotationKey]gatewayv1.AnnotationValue{"example.com/infra": "kept"},
	}
	r := newTranslationReconciler(t, ingress, existing, nginxProxyCRD(), groupProxy())
	r.GatewayGroups = annotatedReviewGroups()

	reconcileIngress(t, r, ingress)

	gateway, _ := getGatewayFrom(t, r.Client, existing.Name)
	if got := gateway.Annotations[targetAnnotation]; got != "feature-x.review.example.com" {
		t.Errorf("%s = %q, want it updated", targetAnnotation, got)
	}
	if gateway.Annotations["example.com/other"] != "kept" || infrastructureAnnotation(gateway, "example.com/infra") != "kept" {
		t.Errorf("annotations %v, infrastructure %+v; want unrelated ones kept",
			gateway.Annotations, gateway.Spec.Infrastructure)
	}
}

func TestGatewayGroupAnnotations_ValueCollision(t *testing.T) {
	now := time.Now()
	tests := []struct {
		name       string
		groups     []GatewayGroup
		ownCreated *time.Time
		wantGroup  bool
	}{
		{name: "newer value refused", groups: annotatedReviewGroups()},
		{name: "existing own Gateway newer refused", groups: annotatedReviewGroups(),
			ownCreated: new(now.Add(time.Hour))},
		{name: "existing own Gateway older kept", groups: annotatedReviewGroups(),
			ownCreated: new(now.Add(-time.Hour)), wantGroup: true},
		{name: "no ${value} in annotations", groups: reviewGroups(), wantGroup: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ingress := groupIngress("review-apps", "web", "feature-x")
			objs := []client.Object{ingress, groupGateway("feature.x", now), nginxProxyCRD(), groupProxy()}
			if tt.ownCreated != nil {
				objs = append(objs, groupGateway("feature-x", *tt.ownCreated))
			}
			recorder := events.NewFakeRecorder(20)
			r := newTranslationReconciler(t, objs...)
			r.Recorder = recorder
			r.GatewayGroups = tt.groups

			result := reconcileIngress(t, r, ingress)

			want, wantRetry := groupGatewayName("review", "feature-x"), false
			if !tt.wantGroup {
				want, wantRetry = r.gatewayNameFor(ingress), true
			}
			if got := parentGatewayOf(t, r, ingress); got != want {
				t.Errorf("attaches to %s, want %s", got, want)
			}
			if (result.RequeueAfter == gatewayGroupRetryInterval) != wantRetry {
				t.Errorf("RequeueAfter = %v, want retry %v", result.RequeueAfter, wantRetry)
			}
			if got := strings.Contains(drainEvents(recorder), "Warning GatewayGroupValueCollision"); got == tt.wantGroup {
				t.Errorf("collision warning %v, want %v", got, !tt.wantGroup)
			}
		})
	}
}

func TestSetGatewayGroupAnnotations(t *testing.T) {
	groups := reviewGroups()
	if err := SetGatewayGroupAnnotations(groups, `review={"example.com/a":"${value}, x"}`, false); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := SetGatewayGroupAnnotations(groups, `review={"example.com/b":"15"}`, true); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if groups[0].GatewayAnnotations["example.com/a"] != "${value}, x" || groups[0].InfrastructureAnnotations["example.com/b"] != "15" {
		t.Errorf("group annotations %v / %v", groups[0].GatewayAnnotations, groups[0].InfrastructureAnnotations)
	}

	invalid := map[string]string{
		"no separator":   `review`,
		"no group":       `={"a":"b"}`,
		"unknown group":  `other={"a":"b"}`,
		"not JSON":       `review=a:b`,
		"not strings":    `review={"a":15}`,
		"invalid key":    `review={"not a key":"b"}`,
		"value too long": `review={"a":"` + strings.Repeat("x", maxInfrastructureAnnotationValueLength+1) + `"}`,
	}
	for name, raw := range invalid {
		t.Run(name, func(t *testing.T) {
			if err := SetGatewayGroupAnnotations(reviewGroups(), raw, true); err == nil {
				t.Errorf("SetGatewayGroupAnnotations(%q) succeeded, want error", raw)
			}
		})
	}
}

func TestGatewayGroupAnnotations_WinOverGlobalWithoutFlapping(t *testing.T) {
	ingress := groupIngress("review-apps", "web", "feature-x")
	r := newTranslationReconciler(t, ingress, nginxProxyCRD(), groupProxy())
	r.GatewayGroups = annotatedReviewGroups()
	r.DefaultGatewayAnnotations = map[string]string{targetAnnotation: "global.example.com"}
	r.GatewayInfrastructureAnnotations = map[string]string{ttlAnnotation: "300"}
	listeners := r.newGatewayListenerReconciler()
	gateway := testGateway(groupGatewayName("review", "feature-x"), true, "web.example.com")

	listeners.applyConfiguredGatewayAnnotations(context.Background(), gateway, ingress)

	if got := gateway.Annotations[targetAnnotation]; got != "feature-x.review.example.com" {
		t.Errorf("%s = %q, want the group's value", targetAnnotation, got)
	}
	if got := infrastructureAnnotation(gateway, ttlAnnotation); got != "15" {
		t.Errorf("infrastructure %s = %q, want the group's value", ttlAnnotation, got)
	}
	if listeners.applyConfiguredGatewayAnnotations(context.Background(), gateway, ingress) {
		t.Error("second apply changed the Gateway, want it stable")
	}
}
