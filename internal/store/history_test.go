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
	"time"
)

func TestHistoryQuery_SystemTypeAndInstance(t *testing.T) {
	since := time.Date(2024, 6, 1, 12, 0, 0, 0, time.UTC)

	countQ, fetchQ, args := historyQuery(HistoryParams{})
	if countQ != `SELECT COUNT(*) FROM resource_history WHERE `+histTenant {
		t.Fatalf("system count = %s", countQ)
	}
	if len(args) != 0 || !strings.Contains(fetchQ, "LIMIT $1 OFFSET $2") {
		t.Fatalf("system fetch = %s args=%v", fetchQ, args)
	}

	countQ, fetchQ, args = historyQuery(HistoryParams{ResourceType: "Observation", Since: since})
	if !strings.Contains(countQ, "resource_type = $1 AND recorded_at > $2") {
		t.Fatalf("type count = %s", countQ)
	}
	if !strings.Contains(fetchQ, "LIMIT $3 OFFSET $4") {
		t.Fatalf("type fetch = %s", fetchQ)
	}
	if len(args) != 2 || args[0] != "Observation" || !args[1].(time.Time).Equal(since) {
		t.Fatalf("type args = %#v", args)
	}
	if strings.Contains(countQ, "fhir_id") {
		t.Fatalf("type history must not filter fhir_id: %s", countQ)
	}

	countQ, fetchQ, args = historyQuery(HistoryParams{
		ResourceType: "Patient",
		ResourceID:   "abc",
		Since:        since,
	})
	if !strings.Contains(countQ, "resource_type = $1 AND fhir_id = $2 AND recorded_at > $3") {
		t.Fatalf("instance count = %s", countQ)
	}
	if !strings.Contains(fetchQ, "LIMIT $4 OFFSET $5") || !strings.Contains(fetchQ, "ORDER BY recorded_at DESC, version_id DESC") {
		t.Fatalf("instance fetch = %s", fetchQ)
	}
	if len(args) != 3 || args[0] != "Patient" || args[1] != "abc" || !args[2].(time.Time).Equal(since) {
		t.Fatalf("instance args = %#v", args)
	}
}
