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

func TestParseIngressClassAnnotationsByClass_EscapedSeparators(t *testing.T) {
	rules, err := ParseIngressClassAnnotationsByClass(
		`*public*:example.com/ports=80\,443,example.com/attrs=a=1\,b=2;` +
			`*private*:example.com/list=x\;y,example.com/path=C:\\dir,example.com/regex=^a\.b$`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := []IngressClassAnnotationsRule{
		{Pattern: "*public*", Annotations: map[string]string{
			"example.com/ports": "80,443", "example.com/attrs": "a=1,b=2",
		}},
		{Pattern: "*private*", Annotations: map[string]string{
			"example.com/list": "x;y", "example.com/path": `C:\dir`, "example.com/regex": `^a\.b$`,
		}},
	}
	if !reflect.DeepEqual(rules, want) {
		t.Errorf("rules = %+v, want %+v", rules, want)
	}
}

func TestParseIngressClassAnnotationsByClass_UnescapedCommaStillFails(t *testing.T) {
	if _, err := ParseIngressClassAnnotationsByClass("*:example.com/ports=80,443"); err == nil {
		t.Error("want an error for a bare comma inside a value")
	}
}

func TestSplitEscaped(t *testing.T) {
	tests := map[string][]string{
		``:          {``},
		`a,b`:       {`a`, `b`},
		`a\,b,c`:    {`a\,b`, `c`},
		`a\\,b`:     {`a\\`, `b`},
		`a,`:        {`a`, ``},
		`trailing\`: {`trailing\`},
	}
	for in, want := range tests {
		if got := SplitEscaped(in, ','); !reflect.DeepEqual(got, want) {
			t.Errorf("SplitEscaped(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestEscapeRoundTrip checks that any value escaped with \ before , ; and \ survives a split at
// commas and unescaping unchanged.
func TestEscapeRoundTrip(t *testing.T) {
	escape := strings.NewReplacer(`\`, `\\`, `,`, `\,`, `;`, `\;`)
	values := []string{``, `plain`, `a,b`, `a;b`, `a\b`, `\`, `,,`, `\,`, `x\;,y`, `^a\.b$`, `trailing\\`}
	for _, first := range values {
		for _, second := range values {
			parts := SplitEscaped(escape.Replace(first)+","+escape.Replace(second), ',')
			if len(parts) != 2 || UnescapeSeparators(parts[0]) != first || UnescapeSeparators(parts[1]) != second {
				t.Errorf("round trip of %q, %q gave %q", first, second, parts)
			}
		}
	}
}

func TestParseKeyValueList(t *testing.T) {
	tests := map[string]map[string]string{
		"":                         {},
		"a=1, b = 2":               {"a": "1", "b": "2"},
		`attrs=x=1\,y=2,ttl=60`:    {"attrs": "x=1,y=2", "ttl": "60"},
		`list=a\;b,path=C:\\dir`:   {"list": "a;b", "path": `C:\dir`},
		"no-equals,ok=1":           {"ok": "1"},
		`regex=^a\.b$,other=value`: {"regex": `^a\.b$`, "other": "value"},
	}
	for raw, want := range tests {
		if got := ParseKeyValueList(raw); !reflect.DeepEqual(got, want) {
			t.Errorf("ParseKeyValueList(%q) = %v, want %v", raw, got, want)
		}
	}
}
