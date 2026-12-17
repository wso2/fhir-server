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

package subscription

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"os"
	"testing"

	"github.com/wso2/fhir-server/internal/index"
	"github.com/wso2/fhir-server/internal/searchparam"
)

func loadObservationBenchRegistry(b *testing.B) *searchparam.Registry {
	b.Helper()
	f, err := os.Open("../seed/fhir-r4-search-params.csv")
	if err != nil {
		b.Fatal(err)
	}
	defer f.Close()
	reader := csv.NewReader(f)
	reader.FieldsPerRecord = -1
	records, err := reader.ReadAll()
	if err != nil {
		b.Fatal(err)
	}
	reg := searchparam.NewRegistry()
	for _, r := range records[1:] {
		if len(r) < 6 || r[1] != "Observation" {
			continue
		}
		d := searchparam.Definition{ParamName: r[0], ResourceType: r[1], ParamType: r[2], FHIRPath: r[3]}
		if r[5] != "" {
			if err := json.Unmarshal([]byte(r[5]), &d.Components); err != nil {
				b.Fatal(err)
			}
		}
		reg.Upsert(d)
	}
	return reg
}

// BenchmarkMatch measures extraction, cached composite resolution, and tree
// matching across 100..10k reference and token subscriptions.
func BenchmarkMatch(b *testing.B) {
	reg := loadObservationBenchRegistry(b)
	ctx := context.Background()
	ext := index.New(reg)
	ev := MatchEvent{
		ResourceType: "Observation",
		ID:           "o",
		Resource:     []byte(`{"resourceType":"Observation","id":"o","status":"final","code":{"coding":[{"system":"urn:loinc","code":"1234-1"}]},"valueQuantity":{"value":72,"code":"mmHg"},"effectiveDateTime":"2024-01-10T12:00:00Z","subject":{"reference":"Patient/47"}}`),
	}
	v, err := ExtractEventValues(ext, ev)
	if err != nil {
		b.Fatal(err)
	}

	b.Run("extract", func(b *testing.B) {
		for b.Loop() {
			vv, err := ExtractEventValues(ext, ev)
			if err != nil || len(vv.References) == 0 {
				b.Fatal("bad extract")
			}
		}
	})

	b.Run("composite-definitions", func(b *testing.B) {
		for b.Loop() {
			if len(ext.CompositeParams(ev.ResourceType)) == 0 {
				b.Fatal("missing composite definitions")
			}
		}
	})

	for _, n := range []int{100, 1000, 10000} {
		for _, key := range []string{"subject", "code"} {
			tr := New("Observation")
			for i := 0; i < n; i++ {
				id := fmt.Sprintf("%d", i)
				val := "Patient/" + id
				if key == "subject" && i%3 == 0 {
					val = "https://example.org/fhir/Patient/" + id + "/_history/1"
				}
				if key == "code" {
					val = "urn:loinc|" + id + "-1"
					if i == 47 {
						val = "urn:loinc|1234-1"
					}
					if i == 1234 {
						val = "urn:loinc|1234-2"
					}
				}
				c, err := ParseCriteria("Observation?"+key+"="+val, reg)
				if err != nil {
					b.Fatal(err)
				}
				tr.Subs[id] = &Sub{ID: id, Preds: c.Preds, Types: c.Types}
			}
			tr.Levels = tr.Order()
			tr.rebuild()

			b.Run(fmt.Sprintf("%s/%d", key, n), func(b *testing.B) {
				for b.Loop() {
					ids, err := tr.Match(ctx, v, nil)
					if len(ids) != 1 || err != nil {
						b.Fatalf("bad match ids=%v err=%v", ids, err)
					}
				}
			})

			if n == 10000 && key == "subject" {
				b.Run("extract+reference/10000", func(b *testing.B) {
					for b.Loop() {
						vv, err := ExtractEventValues(ext, ev)
						if err != nil {
							b.Fatal(err)
						}
						ids, err := tr.Match(ctx, vv, nil)
						if err != nil || len(ids) != 1 {
							b.Fatal("bad match")
						}
					}
				})
			}
		}
	}
}
