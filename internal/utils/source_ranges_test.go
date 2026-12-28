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

package utils

import (
	"slices"
	"strings"
	"testing"
)

// aclLines returns the allow/deny directives of the location snippet.
func aclLines(snippets []map[string]interface{}) []string {
	var lines []string
	for _, line := range strings.Split(snippetValue(snippets, "http.server.location"), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "allow ") || strings.HasPrefix(line, "deny ") {
			lines = append(lines, line)
		}
	}
	return lines
}

func TestSourceRanges(t *testing.T) {
	tests := []struct {
		name        string
		annotations map[string]string
		want        []string
		warning     string
	}{
		{name: "valid CIDRs and IPs",
			annotations: map[string]string{authPrefix + "whitelist-source-range": "10.0.0.0/8, 192.168.1.5,2001:db8::/32"},
			want:        []string{"allow 10.0.0.0/8;", "allow 192.168.1.5;", "allow 2001:db8::/32;", "deny all;"}},
		{name: "invalid entry dropped, others kept",
			annotations: map[string]string{authPrefix + "allowlist-source-range": "10.0.0.0/8,office.example.com"},
			want:        []string{"allow 10.0.0.0/8;", "deny all;"}, warning: `"office.example.com" is not an IP`},
		{name: "space-separated list is one invalid entry",
			annotations: map[string]string{authPrefix + "whitelist-source-range": "10.0.0.0/8 192.168.0.0/16"},
			want:        []string{"deny all;"}, warning: "has no valid entry; denying all clients"},
		{name: "only unsafe entry fails closed",
			annotations: map[string]string{authPrefix + "whitelist-source-range": "10.0.0.0/8;"},
			want:        []string{"deny all;"}, warning: "has no valid entry"},
		{name: "prefix too long",
			annotations: map[string]string{authPrefix + "whitelist-source-range": "10.0.0.0/33"},
			want:        []string{"deny all;"}, warning: `"10.0.0.0/33"`},
		{name: "empty allowlist is not set",
			annotations: map[string]string{authPrefix + "whitelist-source-range": " , "}},
		{name: "denylist drops invalid entries without denying all",
			annotations: map[string]string{authPrefix + "denylist-source-range": "203.0.113.7,nope"},
			want:        []string{"deny 203.0.113.7;"}, warning: `"nope"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			snippets, warnings, _ := BuildNginxIngressSnippets(tt.annotations, AuthInputs{Identifier: "x"}, nil)

			if got := aclLines(snippets); !slices.Equal(got, tt.want) {
				t.Errorf("ACL lines = %q, want %q", got, tt.want)
			}
			if tt.warning != "" && !containsWarning(warnings, tt.warning) {
				t.Errorf("warnings %q, want one containing %q", warnings, tt.warning)
			}
			if tt.warning == "" && len(warnings) > 0 {
				t.Errorf("unexpected warnings %q", warnings)
			}
		})
	}
}
