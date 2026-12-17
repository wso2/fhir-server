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

package store

import (
	"strings"
	"testing"

	"github.com/wso2/fhir-server/internal/searchparam"
)

// A special-typed param that is implemented is routed to its index instead of
// failing the request, which is what returned 400 for Location?near= (#132).
func TestBuildTypedExists_NearIsRouted(t *testing.T) {
	b := &queryBuilder{rt: "Location"}
	def := searchparam.Definition{ResourceType: "Location", ParamName: "near", ParamType: "special", FHIRPath: "Location.position"}
	sub, ok := b.buildTypedExists(def, "near", "", "6.9271|79.8612|10|km")
	if b.err != nil {
		t.Fatalf("near must not fail the request: %v", b.err)
	}
	if !ok {
		t.Fatal("near must be reported as routable")
	}
	if !strings.Contains(sub, "sp_coords") {
		t.Errorf("subquery = %q, want a sp_coords predicate", sub)
	}
}

// Every other special-typed param still fails closed rather than being dropped.
func TestBuildTypedExists_OtherSpecialStillFailsClosed(t *testing.T) {
	b := &queryBuilder{rt: "Patient"}
	def := searchparam.Definition{ResourceType: "Patient", ParamName: "near", ParamType: "special"}
	if _, ok := b.buildTypedExists(def, "near", "", "6.9271|79.8612"); ok {
		t.Fatal("a special param outside Location.near must not be routed")
	}
	if b.err == nil {
		t.Fatal("a special param outside Location.near must fail the request")
	}
}
