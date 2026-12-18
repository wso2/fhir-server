// Copyright (c) 2026, WSO2 LLC. (https://www.wso2.com).
//
// WSO2 LLC. licenses this file to you under the Apache License,
// Version 2.0 (the "License"); you may not use this file except
// in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing,
// software distributed under the License is distributed on an
// "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
// KIND, either express or implied. See the License for the
// specific language governing permissions and limitations
// under the License.

package store

import "testing"

func TestParseChainPreservesTerminalModifier(t *testing.T) {
	for _, tc := range []struct {
		name, param, modifier                        string
		ref, targetType, targetParam, targetModifier string
		ok                                           bool
	}{
		{"dotted param", "organization.name", "", "organization", "", "name", "", true},
		{"typed", "subject", "Patient.name", "subject", "Patient", "name", "", true},
		{"typed with modifier", "subject", "Patient.name:exact", "subject", "Patient", "name", "exact", true},
		{"typed multi-hop with modifier", "subject", "Patient.organization.name:exact", "subject", "Patient", "organization.name", "exact", true},
		{"not a chain", "status", "not", "", "", "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ref, targetType, targetParam, targetModifier, ok := parseChain(tc.param, tc.modifier)
			if ok != tc.ok {
				t.Fatalf("ok = %v, want %v", ok, tc.ok)
			}
			if ref != tc.ref || targetType != tc.targetType || targetParam != tc.targetParam || targetModifier != tc.targetModifier {
				t.Fatalf("parseChain(%q, %q) = (%q, %q, %q, %q), want (%q, %q, %q, %q)",
					tc.param, tc.modifier, ref, targetType, targetParam, targetModifier,
					tc.ref, tc.targetType, tc.targetParam, tc.targetModifier)
			}
		})
	}
}
