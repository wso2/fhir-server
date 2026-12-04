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

package broker_test

import (
	"testing"

	"github.com/wso2/fhir-server/internal/broker"
)

func TestMurmur2Partition(t *testing.T) {
	// Signed hashes are the Kafka 4.1.2 UtilsTest.testMurmur2 vectors.
	cases := []struct {
		key  string
		hash int32
	}{
		{"21", -973932308},
		{"foobar", -790332482},
		{"a-little-bit-long-string", -985981536},
		{"a-little-bit-longer-string", -1486304829},
		{"lkjh234lh9fiuh90y23oiuhsafujhadof229phr9h19h89h8", -58897971},
		{"abc", 479470107},
	}
	for _, tc := range cases {
		for _, partitions := range []int32{1, 6, 31} {
			want := (tc.hash & 0x7fffffff) % partitions
			if got := broker.Murmur2Partition([]byte(tc.key), partitions); got != want {
				t.Errorf("key %q with %d partitions: got %d, want %d", tc.key, partitions, got, want)
			}
		}
	}
}
