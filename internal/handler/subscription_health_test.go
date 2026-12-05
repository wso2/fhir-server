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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/wso2/fhir-server/internal/handler"
)

func TestHealth_Ready_IgnoresSubscriptions(t *testing.T) {
	var ready atomic.Int32
	ready.Store(1)
	var subHealthy atomic.Bool
	subHealthy.Store(false)

	h := handler.NewRouter(&mockStore{}, nil, nil, "http://localhost/fhir/r4", &ready, handler.Options{
		SubscriptionHealth: func() handler.SubscriptionHealth {
			return handler.SubscriptionHealth{
				Healthy: subHealthy.Load(),
				Loops:   map[string]bool{"matching": false, "delivery": false, "cache": true},
			}
		},
	})

	req := httptest.NewRequest(http.MethodGet, "/health/ready", nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("want 200 on /health/ready even when subscriptions unhealthy, got %d", w.Code)
	}
}

func TestHealth_Subscriptions(t *testing.T) {
	var ready atomic.Int32
	ready.Store(1)

	t.Run("disabled", func(t *testing.T) {
		h := handler.NewRouter(&mockStore{}, nil, nil, "http://localhost/fhir/r4", &ready)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/health/subscriptions", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("want 200 when disabled, got %d", w.Code)
		}
		var body map[string]any
		if err := json.NewDecoder(w.Body).Decode(&body); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if body["status"] != "disabled" {
			t.Fatalf("status = %v, want disabled", body["status"])
		}
	})

	t.Run("healthy and unhealthy", func(t *testing.T) {
		var ok atomic.Bool
		ok.Store(true)
		h := handler.NewRouter(&mockStore{}, nil, nil, "http://localhost/fhir/r4", &ready, handler.Options{
			SubscriptionHealth: func() handler.SubscriptionHealth {
				if ok.Load() {
					return handler.SubscriptionHealth{
						Healthy: true,
						Loops:   map[string]bool{"matching": true, "delivery": true, "cache": true},
						Listener: handler.SubscriptionListenerHealth{
							Healthy:   true,
							Listening: true,
						},
					}
				}
				return handler.SubscriptionHealth{
					Healthy: false,
					Loops:   map[string]bool{"matching": true, "delivery": false, "cache": true},
					Listener: handler.SubscriptionListenerHealth{
						Healthy:           false,
						Listening:         false,
						DisconnectedForMs: 35000,
					},
				}
			},
		})

		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/health/subscriptions", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("want 200 when healthy, got %d", w.Code)
		}
		var body struct {
			Status   string                             `json:"status"`
			Loops    map[string]bool                    `json:"loops"`
			Listener handler.SubscriptionListenerHealth `json:"listener"`
		}
		if err := json.NewDecoder(w.Body).Decode(&body); err != nil {
			t.Fatalf("decode healthy: %v", err)
		}
		if body.Status != "ok" || !body.Loops["matching"] || !body.Loops["delivery"] || !body.Listener.Healthy || !body.Listener.Listening {
			t.Fatalf("unexpected healthy body: %+v", body)
		}

		ok.Store(false)
		w = httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/health/subscriptions", nil))
		if w.Code != http.StatusServiceUnavailable {
			t.Fatalf("want 503 when unhealthy, got %d", w.Code)
		}
		if err := json.NewDecoder(w.Body).Decode(&body); err != nil {
			t.Fatalf("decode unhealthy: %v", err)
		}
		if body.Status != "unhealthy" || body.Loops["delivery"] || body.Listener.Healthy || body.Listener.DisconnectedForMs != 35000 {
			t.Fatalf("unexpected unhealthy body: %+v", body)
		}
	})
}
