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
	"path/filepath"
	"strings"

	"sigs.k8s.io/controller-runtime/pkg/log"
)

// IngressClassAnnotationsRule maps a glob pattern to annotations.
type IngressClassAnnotationsRule struct {
	Pattern     string
	Annotations map[string]string
}

// ParseIngressClassAnnotationsByClass parses rules of the form:
// pattern:key=value,key=value;pattern2:key=value
// A key or value may contain `\,`, `\;` and `\\` for a literal comma, semicolon and backslash.
func ParseIngressClassAnnotationsByClass(raw string) ([]IngressClassAnnotationsRule, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}

	entries := SplitEscaped(raw, ';')
	rules := make([]IngressClassAnnotationsRule, 0, len(entries))
	for _, entry := range entries {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		parts := strings.SplitN(entry, ":", 2)
		if len(parts) != 2 {
			return nil, fmt.Errorf("invalid annotations-by-class entry %q (expected pattern:kv,kv)", entry)
		}
		pattern := strings.TrimSpace(parts[0])
		if pattern == "" {
			return nil, fmt.Errorf("invalid annotations-by-class entry %q (empty pattern)", entry)
		}
		annotationsRaw := strings.TrimSpace(parts[1])
		if annotationsRaw == "" {
			return nil, fmt.Errorf("invalid annotations-by-class entry %q (missing annotations)", entry)
		}
		annotations := make(map[string]string)
		for _, pair := range SplitEscaped(annotationsRaw, ',') {
			pair = strings.TrimSpace(pair)
			if pair == "" {
				continue
			}
			kv := strings.SplitN(pair, "=", 2)
			if len(kv) != 2 {
				return nil, fmt.Errorf("invalid annotations-by-class pair %q (expected key=value)", pair)
			}
			key := UnescapeSeparators(strings.TrimSpace(kv[0]))
			if key == "" {
				return nil, fmt.Errorf("invalid annotations-by-class pair %q (empty key)", pair)
			}
			annotations[key] = UnescapeSeparators(strings.TrimSpace(kv[1]))
		}
		if len(annotations) == 0 {
			return nil, fmt.Errorf("invalid annotations-by-class entry %q (no valid annotations)", entry)
		}
		rules = append(rules, IngressClassAnnotationsRule{
			Pattern:     pattern,
			Annotations: annotations,
		})
	}
	return rules, nil
}

// ClassInfrastructureAnnotations returns the annotations of every rule whose pattern matches
// ingressClass, merged in rule order (later rules win). A pattern is a glob, or "!" followed by a
// glob to match the classes the glob does not (e.g. "!*wildcard*"). When no pattern matches, the
// annotations of the "!" fallback rules are returned instead. Returns an empty map when nothing
// applies.
func ClassInfrastructureAnnotations(rules []IngressClassAnnotationsRule, ingressClass string) map[string]string {
	matched := make(map[string]string)
	fallback := make(map[string]string)
	for _, rule := range rules {
		if rule.Pattern == "" {
			continue
		}
		if rule.Pattern == "!" {
			for key, value := range rule.Annotations {
				fallback[key] = value
			}
			continue
		}
		ok, err := MatchClassPattern(rule.Pattern, ingressClass)
		if err != nil {
			log.Log.WithName("classInfraAnnotations").Error(err, "Invalid ingress class pattern",
				"pattern", rule.Pattern)
			continue
		}
		if !ok {
			continue
		}
		for key, value := range rule.Annotations {
			matched[key] = value
		}
	}
	if len(matched) > 0 {
		return matched
	}
	return fallback
}

// MatchClassPattern reports whether ingressClass matches the glob pattern, or, for "!glob",
// whether it does not match glob.
func MatchClassPattern(pattern, ingressClass string) (bool, error) {
	if negated, ok := strings.CutPrefix(pattern, "!"); ok {
		matched, err := filepath.Match(negated, ingressClass)
		return err == nil && !matched, err
	}
	return filepath.Match(pattern, ingressClass)
}

// SplitEscaped splits s at every sep that is not escaped with a backslash. Escapes are kept, so
// the parts can be split again; UnescapeSeparators removes them from the final keys and values.
func SplitEscaped(s string, sep byte) []string {
	var parts []string
	start := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++
		case sep:
			parts = append(parts, s[start:i])
			start = i + 1
		}
	}
	return append(parts, s[start:])
}

// UnescapeSeparators turns `\,`, `\;` and `\\` into ",", ";" and `\`. Other backslashes are
// kept, so values that contain them for another reason keep their meaning.
func UnescapeSeparators(s string) string {
	if !strings.Contains(s, "\\") {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) && strings.IndexByte(",;\\", s[i+1]) >= 0 {
			i++
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// ParseKeyValueList parses comma-separated key=value pairs, with the escapes of
// UnescapeSeparators in keys and values. Pairs without "=" are skipped.
func ParseKeyValueList(raw string) map[string]string {
	out := make(map[string]string)
	if raw == "" {
		return out
	}
	for _, pair := range SplitEscaped(raw, ',') {
		key, value, found := strings.Cut(pair, "=")
		if found {
			out[UnescapeSeparators(strings.TrimSpace(key))] = UnescapeSeparators(strings.TrimSpace(value))
		}
	}
	return out
}
