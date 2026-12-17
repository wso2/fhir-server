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
)

func TestIfNoneExistQuery(t *testing.T) {
	for _, in := range []string{
		"identifier=urn:x|1",
		"?identifier=urn:x|1",
		"DocumentReference?identifier=urn:x|1",
		"http://localhost:9090/fhir/r4/DocumentReference?identifier=urn:x|1",
		"http://x.com/y=z/DocumentReference?identifier=urn:x|1",
	} {
		if got, err := IfNoneExistQuery(in); err != nil || got != "identifier=urn:x|1" {
			t.Errorf("IfNoneExistQuery(%q) = %q, %v", in, got, err)
		}
	}

	// Returned as is: a "?" inside a value is not a prefix, _count next to a
	// criterion is fine, and _list filters by the List's entries.
	for _, in := range []string{"identifier=urn:x|a?b&_count=1", "_list=abc"} {
		if got, err := IfNoneExistQuery(in); err != nil || got != in {
			t.Errorf("IfNoneExistQuery(%q) = %q, %v", in, got, err)
		}
	}

	for _, in := range []string{"?", "identifier", "identifier=", "identifier=urn:x|1&status=", "identifier=%zz", "_count=1", "_sort=name&_count=1", "name=Smith,", "name=Smith,%20"} {
		if _, err := IfNoneExistQuery(in); err == nil {
			t.Errorf("IfNoneExistQuery(%q): want an error", in)
		}
	}
}

func TestConditionalLockKey_Stable(t *testing.T) {
	a, err := conditionalLockKey("default", "Patient", "name=Ada&identifier=http://hospital.example|MRN-123")
	if err != nil {
		t.Fatal(err)
	}
	// Reordered parameters and a percent-encoded "|" are the same lock.
	b, err := conditionalLockKey("default", "Patient", "identifier=http://hospital.example%7CMRN-123&name=Ada")
	if err != nil {
		t.Fatal(err)
	}
	if a != b {
		t.Fatalf("reordered query changed the lock key:\n%q\n%q", a, b)
	}
	// Repeated values sort too.
	c, err := conditionalLockKey("default", "Patient", "identifier=b|2&identifier=a|1")
	if err != nil {
		t.Fatal(err)
	}
	d, err := conditionalLockKey("default", "Patient", "identifier=a|1&identifier=b|2")
	if err != nil {
		t.Fatal(err)
	}
	if c != d {
		t.Fatalf("reordered repeated values changed the lock key:\n%q\n%q", c, d)
	}
	otherTenant, err := conditionalLockKey("other", "Patient", "identifier=a|1&identifier=b|2")
	if err != nil {
		t.Fatal(err)
	}
	if otherTenant == c {
		t.Fatal("tenant is not part of the lock key")
	}
	otherType, err := conditionalLockKey("default", "Observation", "identifier=a|1&identifier=b|2")
	if err != nil {
		t.Fatal(err)
	}
	if otherType == c {
		t.Fatal("resource type is not part of the lock key")
	}
	if !strings.Contains(a, "default") || !strings.Contains(a, "Patient") {
		t.Fatalf("lock key %q should include tenant and resource type", a)
	}
}
