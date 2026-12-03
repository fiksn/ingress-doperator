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
	"testing"
)

func TestClassInfrastructureAnnotations(t *testing.T) {
	rules, err := ParseIngressClassAnnotationsByClass(
		"*private*:scheme=internal;!*wildcard*:curve=pq;*:type=nlb;!:fallback=yes")
	if err != nil {
		t.Fatalf("ParseIngressClassAnnotationsByClass() error: %v", err)
	}
	tests := []struct {
		class string
		want  map[string]string
	}{
		{"nginx-private", map[string]string{"scheme": "internal", "curve": "pq", "type": "nlb"}},
		{"nginx-public", map[string]string{"curve": "pq", "type": "nlb"}},
		{"nginx-wildcard", map[string]string{"type": "nlb"}},
		{"private-wildcard", map[string]string{"scheme": "internal", "type": "nlb"}},
	}
	for _, tt := range tests {
		t.Run(tt.class, func(t *testing.T) {
			if got := ClassInfrastructureAnnotations(rules, tt.class); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("ClassInfrastructureAnnotations(%q) = %v, want %v", tt.class, got, tt.want)
			}
		})
	}
}

func TestClassInfrastructureAnnotations_NegatedRuleCountsAsMatch(t *testing.T) {
	rules, err := ParseIngressClassAnnotationsByClass("!*wildcard*:curve=pq;!:fallback=yes")
	if err != nil {
		t.Fatalf("ParseIngressClassAnnotationsByClass() error: %v", err)
	}

	if got := ClassInfrastructureAnnotations(rules, "public"); !reflect.DeepEqual(got, map[string]string{"curve": "pq"}) {
		t.Errorf("public = %v, want only the negated rule", got)
	}
	if got := ClassInfrastructureAnnotations(rules, "wildcard"); !reflect.DeepEqual(got, map[string]string{"fallback": "yes"}) {
		t.Errorf("wildcard = %v, want the fallback", got)
	}
}

func TestClassInfrastructureAnnotations_InvalidNegatedPatternMatchesNothing(t *testing.T) {
	rules := []IngressClassAnnotationsRule{{Pattern: "![", Annotations: map[string]string{"k": "v"}}}

	if got := ClassInfrastructureAnnotations(rules, "public"); len(got) != 0 {
		t.Errorf("invalid negated pattern matched: %v", got)
	}
}
