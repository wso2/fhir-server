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

package index

import (
	"reflect"
	"testing"
	"time"

	"github.com/wso2/fhir-server/internal/searchparam"
)

// Patient.deceased is a boolean-valued token. R4 defines it as
// "Patient.deceased.exists() and Patient.deceased != false", so a
// deceasedDateTime means true and a missing deceased[x] means false.
func TestExtract_DeceasedToken(t *testing.T) {
	reg := searchparam.NewRegistry()
	reg.Upsert(searchparam.Definition{ResourceType: "Patient", ParamName: "deceased",
		ParamType: "token", FHIRPath: "Patient.deceased.exists"})
	e := New(reg)

	cases := []struct {
		name    string
		patient map[string]any
		want    []string
	}{
		{"boolean true", map[string]any{"deceasedBoolean": true}, []string{"true"}},
		{"boolean false", map[string]any{"deceasedBoolean": false}, []string{"false"}},
		{"dateTime", map[string]any{"deceasedDateTime": "2020-03-04"}, []string{"true"}},
		{"absent", map[string]any{}, []string{"false"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.patient["resourceType"] = "Patient"
			rs := NewRowSet("t", 0)
			e.Extract(rs, "Patient", "p", tc.patient, time.Time{})
			var got []string
			for _, r := range rs.spToken {
				if r[3] == "deceased" {
					got = append(got, r[5].(string))
				}
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("deceased codes = %v, want %v", got, tc.want)
			}
		})
	}
}
