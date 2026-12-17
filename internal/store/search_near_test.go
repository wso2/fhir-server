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
		// Nonfinite values parse but are not coordinates: NaN compares false
		// against every bound, and a unit conversion can overflow to +Inf.
		{"NaN|79.8612|10|km", 0, 0, 0, false},
		{"6.9271|NaN|10|km", 0, 0, 0, false},
		{"6.9271|79.8612|NaN|km", 0, 0, 0, false},
		{"6.9271|79.8612|Inf|km", 0, 0, 0, false},
		{"6.9271|79.8612|1e308|km", 0, 0, 0, false},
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

// The latitude band comes from the same Earth radius as the distance term, so a
// point just inside the radius is not cut by the box.
func TestBuildNearExists_BoxContainsDistanceCircle(t *testing.T) {
	b := &queryBuilder{rt: "Location"}
	sql := b.buildNearExists("near", "0|0|10|km")
	if b.err != nil {
		t.Fatalf("unexpected error: %v", b.err)
	}
	// A Location at latitude 0.0899 is 9,996.4 m from (0,0) and passes the
	// distance check, so the band must reach past it.
	latLow, latHigh := b.args[4].(float64), b.args[5].(float64)
	if !(latLow < -0.0899 && latHigh > 0.0899) {
		t.Errorf("latitude band [%v,%v] excludes a point inside the 10 km circle", latLow, latHigh)
	}
	if !strings.Contains(sql, "s.longitude BETWEEN $7 AND $8") {
		t.Errorf("a circle away from a pole keeps a single longitude interval:\n%s", sql)
	}
}

// A circle that reaches a pole spans every longitude, so the box must not
// restrict longitude; a flat dLat/cos(lat) would drop points inside the circle.
func TestBuildNearExists_PoleOmitsLongitudeBound(t *testing.T) {
	b := &queryBuilder{rt: "Location"}
	sql := b.buildNearExists("near", "89|0|200|km")
	if b.err != nil {
		t.Fatalf("unexpected error: %v", b.err)
	}
	if strings.Contains(sql, "s.longitude BETWEEN") {
		t.Errorf("near=89|0|200|km reaches the pole, so longitude must not be bounded:\n%s", sql)
	}
	// The point (89,120) is 192.6 km away, inside the 200 km circle.
	if low, high := b.args[4].(float64), b.args[5].(float64); !(low < 89 && high > 89) {
		t.Errorf("latitude band [%v,%v] excludes the query latitude", low, high)
	}
}

// A box that crosses the antimeridian needs two longitude intervals, or the
// wrapped half of the circle is excluded.
func TestBuildNearExists_AntimeridianWrap(t *testing.T) {
	b := &queryBuilder{rt: "Location"}
	sql := b.buildNearExists("near", "0|179.9|30|km")
	if b.err != nil {
		t.Fatalf("unexpected error: %v", b.err)
	}
	if !strings.Contains(sql, "s.longitude BETWEEN $7 AND 180 OR s.longitude BETWEEN -180 AND $8") {
		t.Errorf("near=0|179.9|30|km must wrap the longitude interval:\n%s", sql)
	}
	// The wrapped interval must reach -179.9, which is 22.2 km away.
	low, high := b.args[6].(float64), b.args[7].(float64)
	if !(low < 179.9 && high > -179.9) {
		t.Errorf("wrapped intervals [%v,180] and [-180,%v] exclude -179.9", low, high)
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
