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

package broker

import "encoding/binary"

// Murmur2Partition returns Kafka's partition for a key, or -1 when there are no partitions.
func Murmur2Partition(key []byte, n int32) int32 {
	if n <= 0 {
		return -1
	}
	const seed, mix uint32 = 0x9747b28c, 0x5bd1e995
	hash := seed ^ uint32(len(key))
	for len(key) >= 4 {
		word := binary.LittleEndian.Uint32(key) * mix
		word = (word ^ (word >> 24)) * mix
		hash = (hash * mix) ^ word
		key = key[4:]
	}
	if len(key) != 0 {
		var tail [4]byte
		copy(tail[:], key)
		hash = (hash ^ binary.LittleEndian.Uint32(tail[:])) * mix
	}
	hash = (hash ^ (hash >> 13)) * mix
	hash ^= hash >> 15
	return int32(hash&0x7fffffff) % n
}
