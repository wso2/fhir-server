//go:build integration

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
	"context"
	"net/http"
	"testing"

	"github.com/wso2/fhir-server/internal/store"
)

type discardPublisher struct{}

func (discardPublisher) Publish(context.Context, string, string, []byte, map[string]string) error {
	return nil
}

var subscriptionsEnabled = store.WithSubscriptionPublisher(discardPublisher{}, "matching", false)

func subscriptionBody(criteria string) map[string]any {
	return map[string]any{
		"resourceType": "Subscription",
		"status":       "requested",
		"reason":       "test",
		"criteria":     criteria,
		"channel":      map[string]any{"type": "rest-hook", "endpoint": "https://example.org/hook"},
	}
}

// Bad criteria must be a 400 on every write path, including POST and the
// create branch of a conditional update.
func TestIntegration_Subscription_BadCriteria_400(t *testing.T) {
	srv := newRealServer(t, subscriptionsEnabled)
	for _, c := range []struct{ name, method, path, criteria string }{
		{"create unknown param", http.MethodPost, "/fhir/r4/Subscription", "Observation?no-such-param=1"},
		{"create bad date", http.MethodPost, "/fhir/r4/Subscription", "Observation?date=zz2020"},
		{"create untyped chain", http.MethodPost, "/fhir/r4/Subscription", "Observation?subject.name=x"},
		{"conditional update create", http.MethodPut, "/fhir/r4/Subscription?_id=does-not-exist", "Observation?date=not-a-date"},
	} {
		t.Run(c.name, func(t *testing.T) {
			resp := iDo(t, srv, c.method, c.path, subscriptionBody(c.criteria))
			m := iJSON(t, resp)
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("want 400, got %d: %v", resp.StatusCode, m)
			}
		})
	}
}

func TestIntegration_Subscription_BadChannel_400(t *testing.T) {
	srv := newRealServer(t, subscriptionsEnabled)
	body := subscriptionBody("Observation?status=final")
	body["channel"] = map[string]any{"type": "rest-hook", "endpoint": "https://example.org/hook", "payload": "application/fhir+xml"}
	resp := iDo(t, srv, http.MethodPost, "/fhir/r4/Subscription", body)
	if m := iJSON(t, resp); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("want 400, got %d: %v", resp.StatusCode, m)
	}
}

func TestIntegration_Subscription_Activated(t *testing.T) {
	srv := newRealServer(t, subscriptionsEnabled)
	resp := iDo(t, srv, http.MethodPost, "/fhir/r4/Subscription",
		subscriptionBody("Observation?code=http://loinc.org|1975-2&date=ge2020-01-01T00:00:00%2B10:00&code:not=x"))
	m := iJSON(t, resp)
	if resp.StatusCode != http.StatusCreated || m["status"] != "active" {
		t.Fatalf("want 201 active, got %d: %v", resp.StatusCode, m)
	}
}
