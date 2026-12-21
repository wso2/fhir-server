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
	"time"

	"github.com/wso2/fhir-server/internal/searchparam"
)

func TestSearchBandEnd(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value string
		high  time.Time
		want  time.Time
	}{
		{"day band high advances to the next day", "2020-06-15",
			time.Date(2020, 6, 15, 23, 59, 59, 0, time.UTC),
			time.Date(2020, 6, 16, 0, 0, 0, 0, time.UTC)},
		{"whole-second instant covers its second", "2020-06-15T12:00:00Z",
			time.Date(2020, 6, 15, 12, 0, 0, 0, time.UTC),
			time.Date(2020, 6, 15, 12, 0, 1, 0, time.UTC)},
		{"fractional-second instant stays a point at timestamptz resolution", "2020-06-15T12:00:00.5Z",
			time.Date(2020, 6, 15, 12, 0, 0, 500_000_000, time.UTC),
			time.Date(2020, 6, 15, 12, 0, 0, 500_001_000, time.UTC)},
		{"explicit .000 fraction stays a point", "2020-06-15T12:00:00.000Z",
			time.Date(2020, 6, 15, 12, 0, 0, 0, time.UTC),
			time.Date(2020, 6, 15, 12, 0, 0, 1_000, time.UTC)},
	} {
		if got := searchBandEnd(tc.high, tc.value); !got.Equal(tc.want) {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestBuildDateExists_HalfOpenBandOps pins the comparator-to-column mapping
// against the half-open search band: high-side comparators (gt/le/sa) bind the
// exclusive band end with the adjusted operator, low-side ones (ge/lt/eb) bind
// the band start unchanged, so no stored value can be simultaneously inside a
// day's eq band and above it.
func TestBuildDateExists_HalfOpenBandOps(t *testing.T) {
	dayStart := time.Date(2020, 6, 15, 0, 0, 0, 0, time.UTC)
	nextDay := time.Date(2020, 6, 16, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		value string
		frag  string
		bound time.Time
	}{
		{"gt2020-06-15", "s.value_high >= $3", nextDay},
		{"sa2020-06-15", "s.value_low >= $3", nextDay},
		{"le2020-06-15", "s.value_low < $3", nextDay},
		{"ge2020-06-15", "s.value_high >= $3", dayStart},
		{"lt2020-06-15", "s.value_low < $3", dayStart},
		{"eb2020-06-15", "s.value_high < $3", dayStart},
	} {
		b := &queryBuilder{rt: "Encounter"}
		sql := b.buildDateExists("date", tc.value)
		if !strings.Contains(sql, tc.frag) {
			t.Errorf("%s: missing %q in:\n%s", tc.value, tc.frag, sql)
		}
		if got := b.args[2].(time.Time); !got.Equal(tc.bound) {
			t.Errorf("%s: bound %v, want %v", tc.value, got, tc.bound)
		}
	}
}

// TestBuildDateExists_MinutePrecisionBand pins the minute-precision band
// (seconds omitted, valid per the FHIR search date format): the value covers
// its whole minute, so the exclusive band end is the start of the next minute.
func TestBuildDateExists_MinutePrecisionBand(t *testing.T) {
	minuteStart := time.Date(2028, 5, 15, 14, 30, 0, 0, time.UTC)
	nextMinute := time.Date(2028, 5, 15, 14, 31, 0, 0, time.UTC)
	for _, tc := range []struct {
		value string
		frag  string
		bound time.Time
	}{
		{"gt2028-05-15T14:30", "s.value_high >= $3", nextMinute},
		{"lt2028-05-15T14:30", "s.value_low < $3", minuteStart},
		{"ge2028-05-15T14:30", "s.value_high >= $3", minuteStart},
	} {
		b := &queryBuilder{rt: "Observation"}
		sql := b.buildDateExists("date", tc.value)
		if b.err != nil {
			t.Fatalf("%s: unexpected builder error: %v", tc.value, b.err)
		}
		if !strings.Contains(sql, tc.frag) {
			t.Errorf("%s: missing %q in:\n%s", tc.value, tc.frag, sql)
		}
		if got := b.args[2].(time.Time); !got.Equal(tc.bound) {
			t.Errorf("%s: bound %v, want %v", tc.value, got, tc.bound)
		}
	}
}

// TestBuildDateExists_InvalidDateSetsError pins the failure path: an
// unparseable date value must surface as an InvalidParamError on the builder
// (mapped to HTTP 400), never build a predicate from a zero time.
func TestBuildDateExists_InvalidDateSetsError(t *testing.T) {
	b := &queryBuilder{rt: "Observation"}
	b.buildDateExists("date", "gt2028-05-15T99:99")
	var invalid *InvalidParamError
	if !errors.As(b.err, &invalid) {
		t.Fatalf("b.err = %v, want *InvalidParamError", b.err)
	}
}

// TestApplyLastUpdated_HalfOpenBand pins _lastUpdated to the same exclusive
// band end as date params: last_updated has sub-second precision, so a
// resource written at 10:15:30.123 must match _lastUpdated=…T10:15:30Z.
func TestApplyLastUpdated_HalfOpenBand(t *testing.T) {
	second := time.Date(2026, 10, 29, 10, 15, 30, 0, time.UTC)
	nextSecond := second.Add(time.Second)
	nextDay := time.Date(2026, 10, 30, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		value string
		sql   string
		args  []time.Time
	}{
		{"2026-10-29T10:15:30Z", "r.last_updated >= $1 AND r.last_updated < $2", []time.Time{second, nextSecond}},
		{"gt2026-10-29T10:15:30Z", "r.last_updated >= $1", []time.Time{nextSecond}},
		{"gt2026-10-29T10:15:30.000Z", "r.last_updated >= $1", []time.Time{second.Add(time.Microsecond)}},
		{"le2026-10-29T10:15:30Z", "r.last_updated < $1", []time.Time{nextSecond}},
		{"le2026-10-29", "r.last_updated < $1", []time.Time{nextDay}},
	} {
		b := &queryBuilder{rt: "Patient"}
		b.applyLastUpdated(tc.value)
		if got := strings.TrimPrefix(b.where.String(), " AND "); got != tc.sql {
			t.Errorf("%s: got %q, want %q", tc.value, got, tc.sql)
		}
		for i, want := range tc.args {
			if got := b.args[i].(time.Time); !got.Equal(want) {
				t.Errorf("%s: arg %d = %v, want %v", tc.value, i, got, want)
			}
		}
	}
}

func TestApplyLastUpdated_InvalidDateSetsError(t *testing.T) {
	b := &queryBuilder{rt: "Observation"}
	b.applyLastUpdated("gt2028-05-15T99:99")
	var invalid *InvalidParamError
	if !errors.As(b.err, &invalid) {
		t.Fatalf("b.err = %v, want *InvalidParamError", b.err)
	}
}

func TestApplyParam_EmptyDateValueIgnored(t *testing.T) {
	reg := searchparam.NewRegistry()
	reg.Upsert(searchparam.Definition{ResourceType: "Patient", ParamName: "birthdate", ParamType: "date"})

	for _, key := range []string{"birthdate", "birthdate:not", "_lastUpdated"} {
		b := &queryBuilder{rt: "Patient", reg: reg}
		b.applyParam(key, "")
		if b.err != nil || b.where.Len() != 0 {
			t.Errorf("Patient?%s=: b.err = %v, where = %q, want no error and no filter", key, b.err, b.where.String())
		}
	}
}

func TestApplyParam_EmptyChainedDateValueIgnored(t *testing.T) {
	reg := searchparam.NewRegistry()
	reg.Upsert(searchparam.Definition{ResourceType: "Patient", ParamName: "birthdate", ParamType: "date"})
	reg.Upsert(searchparam.Definition{ResourceType: "Observation", ParamName: "date", ParamType: "date"})

	for _, c := range []struct{ rt, key string }{
		{"Observation", "subject:Patient.birthdate"},
		{"Patient", "_has:Observation:subject:date"},
	} {
		b := &queryBuilder{rt: c.rt, reg: reg}
		b.applyParam(c.key, "")
		if b.err != nil || b.where.Len() != 0 || len(b.args) != 0 {
			t.Errorf("%s?%s=: b.err = %v, where = %q, args = %v, want no error, filter or args", c.rt, c.key, b.err, b.where.String(), b.args)
		}
	}
}
