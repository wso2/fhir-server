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

import (
	"context"
	"testing"
)

func TestDrainContextSeparation(t *testing.T) {
	base := context.Background()
	if got := HardCancelContext(base); got != base {
		t.Fatal("expected HardCancelContext to fall back to base ctx when unset")
	}

	admissionCtx, cancelAdmission := context.WithCancel(base)
	hardCtx, cancelHard := context.WithCancel(base)
	defer cancelHard()

	wrapped := WithDrainContext(admissionCtx, hardCtx)
	cancelAdmission()

	if wrapped.Err() != context.Canceled {
		t.Fatalf("admission ctx err = %v, want Canceled", wrapped.Err())
	}
	gotHard := HardCancelContext(wrapped)
	if gotHard.Err() != nil {
		t.Fatalf("hard ctx err = %v, want nil while draining", gotHard.Err())
	}

	cancelHard()
	if gotHard.Err() != context.Canceled {
		t.Fatalf("hard ctx err after cancel = %v, want Canceled", gotHard.Err())
	}
}
