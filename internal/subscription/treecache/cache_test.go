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

package treecache

import (
	"sync"
	"testing"

	"github.com/wso2/fhir-server/internal/subscription"
)

func TestInvalidation(t *testing.T) {
	k := key{"tenant", "Observation"}
	for _, tt := range []struct {
		name, payload string
		entry         entry
		remains       bool
	}{
		{"old version", "tenant/Observation/9", entry{tree: subscription.New("Observation"), version: 10, ok: true}, true},
		{"new version", "tenant/Observation/11", entry{version: 10, ok: true}, false},
		{"same version", "tenant/Observation/10", entry{version: 10, ok: true}, false},
		{"delete", "tenant/Observation/-1", entry{version: 10, ok: true}, false},
		{"negative entry", "tenant/Observation/1", entry{}, false},
		{"malformed", "invalid", entry{version: 10, ok: true}, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := &Cache{entries: map[key]entry{k: tt.entry}}
			c.invalidate(tt.payload)
			_, got := c.entries[k]
			if got != tt.remains {
				t.Fatalf("entry remains = %v, want %v", got, tt.remains)
			}
		})
	}
}

func TestConcurrentInvalidationAndReset(t *testing.T) {
	c := &Cache{entries: make(map[key]entry)}
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				c.invalidate("tenant/Observation/1")
				c.reset(true)
			}
		}()
	}
	wg.Wait()
}
