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

package handler

import "testing"

// Every R4 resource type a client may use must be reported by name.
func TestIsR4ResourceType(t *testing.T) {
	for _, rt := range []string{"Patient", "Observation", "Bundle", "Binary", "Parameters", "SearchParameter", "Group", "VerificationResult"} {
		if !isR4ResourceType(rt) {
			t.Errorf("%s is not recognised as an R4 resource type", rt)
		}
	}
	for _, rt := range []string{"", "patient", "NotAType", "Resource", "DomainResource"} {
		if isR4ResourceType(rt) {
			t.Errorf("%q recognised as an R4 resource type", rt)
		}
	}
}
