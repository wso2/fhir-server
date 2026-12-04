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

func TestMurmur2PartitionTails(t *testing.T) {
	cases := []struct {
		key   []byte
		mod6  int32
		mod13 int32
		mod31 int32
	}{
		{[]byte(""), 3, 11, 13},
		{[]byte("a"), 4, 5, 28},
		{[]byte("ab"), 2, 10, 12},
		{[]byte("abc"), 3, 12, 20},
		{[]byte("abcd"), 2, 11, 17},
		{[]byte("abcde"), 1, 12, 13},
		{[]byte{0x80}, 2, 9, 7},
		{[]byte{0xff, 0xfe}, 3, 7, 27},
		{[]byte{0xff, 0xfe, 0xfd}, 2, 11, 23},
		{[]byte{0x80, 0x81, 0x82, 0x83, 0xff}, 3, 12, 16},
		{[]byte("ténant/Patient"), 2, 8, 6},
	}
	for _, tc := range cases {
		for n, want := range map[int32]int32{6: tc.mod6, 13: tc.mod13, 31: tc.mod31, 0: -1, -1: -1} {
			if got := broker.Murmur2Partition(tc.key, n); got != want {
				t.Errorf("key %x, n %d: got %d, want %d", tc.key, n, got, want)
			}
		}
	}
}
