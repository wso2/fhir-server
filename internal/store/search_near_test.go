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
	"strings"
	"testing"
)

// The R4 special value for Location.near is
// "[latitude]|[longitude]|[distance]|[units]" (#132).
func TestParseNear(t *testing.T) {
	cases := []struct {
		value  string
		lat    float64
		lon    float64
		radius float64
		ok     bool
	}{
		{"6.9271|79.8612|10|km", 6.9271, 79.8612, 10000, true},
		{"6.9271|79.8612|500|m", 6.9271, 79.8612, 500, true},
		{"6.9271|79.8612|3|mi", 6.9271, 79.8612, 3 * 1609.344, true},
		{" 6.9271 | 79.8612 | 2 | KM ", 6.9271, 79.8612, 2000, true},
		// Distance and units are optional; the server's default applies.
		{"6.9271|79.8612", 6.9271, 79.8612, defaultNearMetres, true},
		{"6.9271|79.8612||", 6.9271, 79.8612, defaultNearMetres, true},
		{"6.9271", 0, 0, 0, false},
		{"6.9271|79.8612|10|furlong", 0, 0, 0, false},
		{"6.9271|79.8612|0|km", 0, 0, 0, false},
		{"6.9271|79.8612|-1|km", 0, 0, 0, false},
		{"91|79.8612|10|km", 0, 0, 0, false},
		{"6.9271|181|10|km", 0, 0, 0, false},
		{"north|79.8612|10|km", 0, 0, 0, false},
		{"6.9271|79.8612|10|km|extra", 0, 0, 0, false},
	}
	for _, c := range cases {
		lat, lon, radius, err := parseNear(c.value)
		if c.ok {
			if err != nil {
				t.Errorf("parseNear(%q) errored: %v", c.value, err)
				continue
			}
			if lat != c.lat || lon != c.lon || radius != c.radius {
				t.Errorf("parseNear(%q) = %v,%v,%v want %v,%v,%v", c.value, lat, lon, radius, c.lat, c.lon, c.radius)
			}
			continue
		}
		if err == nil {
			t.Errorf("parseNear(%q) accepted an invalid value", c.value)
		}
	}
}

// A near value becomes a bounded sp_coords subquery: a bounding box on the
// indexed latitude/longitude columns, then the exact great-circle distance.
func TestBuildNearExists(t *testing.T) {
	b := &queryBuilder{rt: "Location"}
	sql := b.buildNearExists("near", "6.9271|79.8612|10|km")
	if b.err != nil {
		t.Fatalf("unexpected error: %v", b.err)
	}
	for _, want := range []string{
		"FROM sp_coords s",
		"s.resource_type = $1",
		"s.param_name = $2",
		"s.latitude BETWEEN $5 AND $6",
		"s.longitude BETWEEN $7 AND $8",
		"<= $9",
	} {
		if !strings.Contains(sql, want) {
			t.Errorf("near SQL missing %q:\n%s", want, sql)
		}
	}
	// Nine bind parameters: resource type, param name, the query latitude (used
	// twice by the haversine), its longitude, four box bounds and the radius.
	if got := len(b.args); got != 9 {
		t.Errorf("bind args = %d, want 9", got)
	}
}

// An unparseable near value fails the request rather than dropping the
// predicate, which would broaden the result set.
func TestBuildNearExists_InvalidValueFails(t *testing.T) {
	b := &queryBuilder{rt: "Location"}
	if sql := b.buildNearExists("near", "not-a-coordinate"); sql != "FALSE" {
		t.Errorf("SQL = %q, want FALSE", sql)
	}
	if b.err == nil {
		t.Fatal("an invalid near value must set the builder error")
	}
}

// Only Location.near is implemented among the special-typed params, so only it
// is advertised and routed.
func TestSupportsSpecialParam(t *testing.T) {
	if !SupportsSpecialParam("Location", "near") {
		t.Error("Location.near must be supported")
	}
	for _, c := range [][2]string{{"Patient", "near"}, {"Location", "contains"}, {"Observation", "near"}} {
		if SupportsSpecialParam(c[0], c[1]) {
			t.Errorf("%s.%s must not be reported as supported", c[0], c[1])
		}
	}
}
