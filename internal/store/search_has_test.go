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

import (
	"errors"
	"strings"
	"testing"
)

// TestApplyHasIgnoresEmptyValue checks that an empty _has value is ignored,
// like any empty search parameter, even when the key would otherwise fail.
func TestApplyHasIgnoresEmptyValue(t *testing.T) {
	reg := paramSweepRegistry()
	for _, key := range []string{
		"_has:Observation:subject:code",
		"_has:Observation:subject:code:not",
		"_has:Observation:code:code",
	} {
		b := &queryBuilder{rt: "Patient", reg: reg}
		b.writeBase()
		before := b.where.String()
		b.applyParam(key, "")
		if b.err != nil || b.where.String() != before {
			t.Errorf("%s with an empty value: err=%v, predicate added=%v", key, b.err, b.where.String() != before)
		}
	}
}

// TestApplyHasFailsClosed checks that _has forms the inner predicate cannot
// express fail the search instead of building a predicate that silently
// returns the wrong resources.
func TestApplyHasFailsClosed(t *testing.T) {
	reg := paramSweepRegistry()
	cases := []struct {
		name, key string
		want      string // "ok", "unsupported" or "invalid"
	}{
		{"token", "_has:Observation:subject:code", "ok"},
		{"quantity", "_has:Observation:subject:value-quantity", "ok"},
		{"inner modifier", "_has:Observation:subject:code:not", "unsupported"},
		{"inner missing", "_has:Observation:subject:code:missing", "unsupported"},
		{"nested _has", "_has:Observation:subject:_has:Observation:subject:code", "unsupported"},
		{"inner chain", "_has:Observation:subject:subject.name", "unsupported"},
		{"refParam not a reference", "_has:Observation:code:code", "invalid"},
		{"unknown refParam", "_has:Observation:nosuch:code", "invalid"},
		{"unknown source type", "_has:Nosuch:subject:code", "invalid"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := &queryBuilder{rt: "Patient", reg: reg}
			b.writeBase()
			before := b.where.String()
			value := "x"
			if strings.HasSuffix(tc.key, "quantity") {
				value = "gt5"
			}
			b.applyParam(tc.key, value)
			var unsup *UnsupportedParamError
			var invalid *InvalidParamError
			switch tc.want {
			case "ok":
				if b.err != nil {
					t.Fatalf("unexpected error: %v", b.err)
				}
				if !strings.Contains(b.where.String(), "sp_reference") || b.where.String() == before {
					t.Fatalf("no _has predicate added: %s", b.where.String())
				}
			case "unsupported":
				if !errors.As(b.err, &unsup) {
					t.Fatalf("want UnsupportedParamError, got %v", b.err)
				}
			case "invalid":
				if !errors.As(b.err, &invalid) {
					t.Fatalf("want InvalidParamError, got %v", b.err)
				}
			}
		})
	}
}
