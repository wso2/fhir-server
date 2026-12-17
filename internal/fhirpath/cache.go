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
	"sync"
	"sync/atomic"
)

// maxCachedExpressions bounds each expression cache. The expressions in use
// are those of the loaded search parameters and profile constraints, a few
// thousand at most, so the limit is only reached when definitions keep
// changing (custom SearchParameters, reloaded IGs).
const maxCachedExpressions = 16384

// exprCache memoises values compiled from an expression's source text. Lookups
// are lock-free. When more than max distinct expressions have been stored,
// the cache starts again empty and refills on demand, so expressions of
// definitions that are no longer used don't stay in memory.
type exprCache[V any] struct {
	max int64
	gen atomic.Pointer[exprGen]
}

// exprGen is one generation of the cache. Its counter lives with its map, so a
// writer that is still using a replaced generation can't change the count of
// the current one.
type exprGen struct {
	m sync.Map
	n atomic.Int64 // entries stored in m
}

func newExprCache[V any](max int64) *exprCache[V] {
	c := &exprCache[V]{max: max}
	c.gen.Store(new(exprGen))
	return c
}

func (c *exprCache[V]) load(expr string) (V, bool) {
	v, ok := c.gen.Load().m.Load(expr)
	if !ok {
		var zero V
		return zero, false
	}
	return v.(V), true
}

func (c *exprCache[V]) store(expr string, v V) {
	g := c.gen.Load()
	if _, loaded := g.m.LoadOrStore(expr, v); loaded {
		return
	}
	if g.n.Add(1) > c.max {
		c.gen.CompareAndSwap(g, new(exprGen))
	}
}

// len counts the entries in the current map. For tests.
func (c *exprCache[V]) len() int {
	n := 0
	c.gen.Load().m.Range(func(_, _ any) bool { n++; return true })
	return n
}
