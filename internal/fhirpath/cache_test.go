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

package fhirpath

import (
	"fmt"
	"sync"
	"testing"
)

func TestExprCacheStaysBounded(t *testing.T) {
	c := newExprCache[int](10)
	for i := 0; i < 1000; i++ {
		c.store(fmt.Sprint("expr-", i), i)
		if n := c.len(); n > 10 {
			t.Fatalf("after %d stores the cache holds %d entries, want at most 10", i+1, n)
		}
	}
	if v, ok := c.load("expr-999"); !ok || v != 999 {
		t.Errorf("load(expr-999) = %v, %v; want 999, true", v, ok)
	}
}

func TestExprCacheStoringAgainDoesNotCount(t *testing.T) {
	c := newExprCache[int](2)
	for i := 0; i < 100; i++ {
		c.store("a", 1)
		c.store("b", 2)
	}
	if _, ok := c.load("a"); !ok {
		t.Error("a was dropped although only two distinct expressions were stored")
	}
}

// A writer still holding a replaced generation must not affect the count of
// the current one.
func TestExprCacheStaleWriterDoesNotResetCount(t *testing.T) {
	c := newExprCache[int](3)
	stale := c.gen.Load()
	for i := 0; i < 4; i++ { // the fourth store replaces the generation
		c.store(fmt.Sprint("old-", i), i)
	}
	if c.gen.Load() == stale {
		t.Fatal("generation was not replaced after exceeding the limit")
	}
	c.store("new-0", 0)
	c.store("new-1", 1)
	stale.m.Store("late", 0) // a delayed writer finishing on the old map
	stale.n.Add(1)
	if got := c.gen.Load().n.Load(); got != 2 {
		t.Errorf("current generation counts %d entries, want 2", got)
	}
}

func TestExprCacheConcurrent(t *testing.T) {
	c := newExprCache[int](50)
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 2000; i++ {
				key := fmt.Sprint(g, "-", i%200)
				if v, ok := c.load(key); ok && v != i%200 {
					t.Errorf("load(%s) = %d, want %d", key, v, i%200)
					return
				}
				c.store(key, i%200)
			}
		}(g)
	}
	wg.Wait()
	if n := c.len(); n > 50+8 { // at most one in-flight store per goroutine past the limit
		t.Errorf("cache holds %d entries, want about 50 at most", n)
	}
}

// Results must not depend on whether an expression is cached.
func TestCompiledExpressionsSurviveCacheReset(t *testing.T) {
	patient := map[string]any{"resourceType": "Patient", "name": []any{map[string]any{"family": "Smith"}}}
	const boolExpr = "name.exists()"
	const pathExpr = "Patient.name.family"

	check := func() {
		t.Helper()
		ok, err := EvaluateBool(boolExpr, patient)
		if err != nil || !ok {
			t.Fatalf("EvaluateBool(%q) = %v, %v; want true", boolExpr, ok, err)
		}
		vals, err := Evaluate(pathExpr, patient)
		if err != nil || len(vals) != 1 || vals[0] != "Smith" {
			t.Fatalf("Evaluate(%q) = %v, %v; want [Smith]", pathExpr, vals, err)
		}
	}
	check()
	for i := 0; i <= maxCachedExpressions; i++ {
		boolCache.store(fmt.Sprint("filler-", i), nil)
		parseCache.store(fmt.Sprint("filler-", i), nil)
	}
	check()
}
