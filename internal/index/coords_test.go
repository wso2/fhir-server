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
	"math"
	"testing"
	"time"

	"github.com/wso2/fhir-server/internal/searchparam"
)

// Location.position is indexed into sp_coords under the near param, so the
// near query has rows to bound (#132).
func TestExtractor_LocationPositionFillsSpCoords(t *testing.T) {
	reg := searchparam.NewRegistry()
	reg.Upsert(searchparam.Definition{
		ResourceType: "Location", ParamName: "near", ParamType: "special", FHIRPath: "Location.position",
	})
	loc := map[string]any{
		"resourceType": "Location", "id": "loc1", "name": "Colombo",
		"position": map[string]any{"latitude": 6.9271, "longitude": 79.8612},
	}

	rs := NewRowSet("t1", 0)
	New(reg).Extract(rs, "Location", "loc1", loc, time.Now())

	if got := len(rs.spCoords); got != 1 {
		t.Fatalf("sp_coords rows = %d, want 1", got)
	}
	row := rs.spCoords[0]
	if row[0] != "t1" || row[1] != "loc1" || row[2] != "Location" || row[3] != "near" {
		t.Errorf("row key columns = %v, want tenant t1 / loc1 / Location / near", row[:4])
	}
	if lat, ok := row[4].(float64); !ok || lat != 6.9271 {
		t.Errorf("latitude = %v, want 6.9271", row[4])
	}
	if lon, ok := row[5].(float64); !ok || lon != 79.8612 {
		t.Errorf("longitude = %v, want 79.8612", row[5])
	}
}

// A Location without a position, and a partial one, index no coordinate row.
func TestExtractor_NoPositionNoSpCoords(t *testing.T) {
	reg := searchparam.NewRegistry()
	reg.Upsert(searchparam.Definition{
		ResourceType: "Location", ParamName: "near", ParamType: "special", FHIRPath: "Location.position",
	})
	e := New(reg)

	for name, loc := range map[string]map[string]any{
		"absent":   {"resourceType": "Location", "id": "loc2", "name": "Nowhere"},
		"latitude": {"resourceType": "Location", "id": "loc3", "position": map[string]any{"latitude": 6.9}},
		"range":    {"resourceType": "Location", "id": "loc4", "position": map[string]any{"latitude": 120.0, "longitude": 79.8}},
		// NaN passes every range comparison, so it needs its own check; it can
		// reach the indexer as a JSON string when base validation is off.
		"nan":        {"resourceType": "Location", "id": "loc5", "position": map[string]any{"latitude": math.NaN(), "longitude": 79.8}},
		"nan string": {"resourceType": "Location", "id": "loc6", "position": map[string]any{"latitude": "NaN", "longitude": 79.8}},
	} {
		rs := NewRowSet("t1", 0)
		e.Extract(rs, "Location", "loc", loc, time.Now())
		if got := len(rs.spCoords); got != 0 {
			t.Errorf("%s: sp_coords rows = %d, want 0", name, got)
		}
	}
}
