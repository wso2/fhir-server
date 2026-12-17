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
	m   atomic.Pointer[sync.Map]
	n   atomic.Int64 // entries stored in the current map
}

func newExprCache[V any](max int64) *exprCache[V] {
	c := &exprCache[V]{max: max}
	c.m.Store(new(sync.Map))
	return c
}

func (c *exprCache[V]) load(expr string) (V, bool) {
	v, ok := c.m.Load().Load(expr)
	if !ok {
		var zero V
		return zero, false
	}
	return v.(V), true
}

func (c *exprCache[V]) store(expr string, v V) {
	m := c.m.Load()
	if _, loaded := m.LoadOrStore(expr, v); loaded {
		return
	}
	if c.n.Add(1) > c.max && c.m.CompareAndSwap(m, new(sync.Map)) {
		c.n.Store(0)
	}
}

// len counts the entries in the current map. For tests.
func (c *exprCache[V]) len() int {
	n := 0
	c.m.Load().Range(func(_, _ any) bool { n++; return true })
	return n
}
