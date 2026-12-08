// Copyright (c) 2026, Choreo Labs LLC. (https://choreolabs.com).
//
// Choreo Labs licenses this file to you under the Apache License,
// Version 2.0 (the "License"); you may not use this file except
// in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing,
// software distributed under the License is distributed on an
// "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
// KIND, either express or implied.  See the License for the
// specific language governing permissions and limitations
// under the License.

package store

import (
	"testing"
	"time"
)

func TestPeriodCovers(t *testing.T) {
	type period = struct {
		Start string `json:"start"`
		End   string `json:"end"`
	}
	at := func(s string) time.Time {
		t.Helper()
		v, err := time.Parse(time.RFC3339Nano, s)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	for _, tc := range []struct {
		name string
		p    *period
		now  string
		want bool
	}{
		{"no period", nil, "2026-12-04T12:00:00Z", true},
		{"open start and end", &period{}, "2026-12-04T12:00:00Z", true},
		// A date-only end covers that whole day, its final second included.
		{"date end, final second", &period{End: "2026-12-04"}, "2026-12-04T23:59:59.500Z", true},
		{"date end, next day", &period{End: "2026-12-04"}, "2026-12-05T00:00:00Z", false},
		{"month end", &period{End: "2026-12"}, "2026-12-31T23:59:59.900Z", true},
		{"year end", &period{End: "2026"}, "2027-01-01T00:00:00Z", false},
		// A full timestamp ends at that instant.
		{"timestamp end, before", &period{End: "2026-12-04T10:00:00Z"}, "2026-12-04T09:59:59Z", true},
		{"timestamp end, after", &period{End: "2026-12-04T10:00:00Z"}, "2026-12-04T10:00:01Z", false},
		{"not started", &period{Start: "2026-12-05"}, "2026-12-04T12:00:00Z", false},
		{"started", &period{Start: "2026-12-04"}, "2026-12-04T00:00:00Z", true},
	} {
		if got := periodCovers(tc.p, at(tc.now)); got != tc.want {
			t.Errorf("%s: periodCovers(%+v, %s) = %v, want %v", tc.name, tc.p, tc.now, got, tc.want)
		}
	}
}
