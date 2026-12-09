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

package terminology

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestCachePutStaysBounded(t *testing.T) {
	c := New("http://terminology.invalid")
	for i := range maxCacheEntries * 3 {
		c.put(fmt.Sprintf("filter|s|is-a|%d", i), nil)
	}
	if n := len(c.cache); n > maxCacheEntries {
		t.Fatalf("cache holds %d entries; want at most %d", n, maxCacheEntries)
	}
	if _, ok := c.cached(fmt.Sprintf("filter|s|is-a|%d", maxCacheEntries*3-1)); !ok {
		t.Error("most recent entry missing")
	}
}

func TestCachePutDropsExpiredFirst(t *testing.T) {
	c := New("http://terminology.invalid")
	for i := range maxCacheEntries - 1 {
		c.cache[fmt.Sprintf("old|%d", i)] = cachedExpansion{at: time.Now().Add(-2 * cacheTTL)}
	}
	c.put("fresh|1", []CodeEntry{{Code: "a"}})
	c.put("fresh|2", []CodeEntry{{Code: "b"}})
	if n := len(c.cache); n != 2 {
		t.Fatalf("cache holds %d entries; want the 2 fresh ones", n)
	}
	for _, k := range []string{"fresh|1", "fresh|2"} {
		if _, ok := c.cached(k); !ok {
			t.Errorf("%s missing", k)
		}
	}
}

func TestExpandAndFilterKeysDoNotCollide(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		code := "from-url"
		if r.Method == http.MethodPost {
			code = "from-filter"
		}
		w.Header().Set("Content-Type", "application/fhir+json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"resourceType": "ValueSet",
			"expansion":    map[string]any{"contains": []any{map[string]any{"system": "s", "code": code}}},
		})
	}))
	defer srv.Close()
	c := New(srv.URL)
	ctx := context.Background()

	if _, err := c.ExpandFilter(ctx, "http://loinc.org", "is-a", "X"); err != nil {
		t.Fatal(err)
	}
	codes, err := c.Expand(ctx, "http://loinc.org|is-a|X")
	if err != nil {
		t.Fatal(err)
	}
	if len(codes) != 1 || codes[0].Code != "from-url" {
		t.Errorf("Expand returned %+v; want the ValueSet URL's own expansion", codes)
	}
}
