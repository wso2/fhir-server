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

package subscription

import (
	"fmt"
	"math/rand"
	"testing"
)

// Storage codec comparison. Run with:
//
//	go test ./internal/subscription -run '^$' -bench Codec -benchmem
//
// stored-bytes is what the tree column would hold for that codec.
func benchTree(b *testing.B, n int) *Tree {
	b.Helper()
	reg := testRegistry()
	rng := rand.New(rand.NewSource(3))
	tr := New("Observation")
	for i := 0; i < n; i++ {
		tr.Put(fmt.Sprintf("sub-%06d", i), mustParse(b, reg, benchCriteria(rng)))
	}
	return tr
}

// benchCriteria draws from larger value pools than randomCriteria so the tree
// grows with n the way a real subscription set would.
func benchCriteria(rng *rand.Rand) string {
	q := "status=" + []string{"final", "amended", "preliminary"}[rng.Intn(3)]
	if rng.Intn(4) > 0 {
		q += fmt.Sprintf("&code=http://loinc.org|%d-%d", 1000+rng.Intn(2000), rng.Intn(10))
	}
	if rng.Intn(2) == 0 {
		q += fmt.Sprintf("&subject=Patient/%d", rng.Intn(5000))
	}
	if rng.Intn(3) == 0 {
		q += "&category=" + []string{"vital-signs", "laboratory", "imaging"}[rng.Intn(3)]
	}
	if rng.Intn(5) == 0 {
		q += fmt.Sprintf("&date=ge20%02d-01-01", rng.Intn(25))
	}
	return "Observation?" + q
}

func BenchmarkCodec(b *testing.B) {
	for _, n := range []int{100, 1000, 10000} {
		tr := benchTree(b, n)
		pbBytes, _ := MarshalProto(tr)
		jsonText, _ := MarshalJSONBase64(tr)

		b.Run(fmt.Sprintf("proto/encode/n=%d", n), func(b *testing.B) {
			b.ReportMetric(float64(len(pbBytes)), "stored-bytes")
			for i := 0; i < b.N; i++ {
				if _, err := MarshalProto(tr); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run(fmt.Sprintf("proto/decode/n=%d", n), func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				if _, err := UnmarshalProto("Observation", pbBytes); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run(fmt.Sprintf("json-base64/encode/n=%d", n), func(b *testing.B) {
			b.ReportMetric(float64(len(jsonText)), "stored-bytes")
			for i := 0; i < b.N; i++ {
				if _, err := MarshalJSONBase64(tr); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run(fmt.Sprintf("json-base64/decode/n=%d", n), func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				if _, err := UnmarshalJSONBase64("Observation", jsonText); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
