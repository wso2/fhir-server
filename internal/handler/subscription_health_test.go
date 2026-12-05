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

package handler_test

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/wso2/fhir-server/internal/handler"
)

func TestHealth_Ready_SubscriptionsHealthy(t *testing.T) {
	var ready atomic.Int32
	ready.Store(1)
	var subHealthy atomic.Bool
	subHealthy.Store(true)

	h := handler.NewRouter(&mockStore{}, nil, nil, "http://localhost/fhir/r4", &ready, handler.Options{
		SubscriptionsHealthy: subHealthy.Load,
	})

	req := httptest.NewRequest(http.MethodGet, "/health/ready", nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("want 200 when subscriptions healthy, got %d", w.Code)
	}

	subHealthy.Store(false)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("want 503 when subscriptions unhealthy, got %d", w.Code)
	}
}
