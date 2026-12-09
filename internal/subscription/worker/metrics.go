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

package worker

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var (
	eventsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "fhir_subscription_matching_events_total",
		Help: "Total matching events processed, by result (matched, empty, skipped, error).",
	}, []string{"result"})
	matchesPerEvent = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    "fhir_subscription_matching_matches_per_event",
		Help:    "Number of subscriptions matched per matching event.",
		Buckets: []float64{0, 1, 2, 4, 8, 16, 32, 64, 128},
	})
	matchSeconds = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    "fhir_subscription_matching_duration_seconds",
		Help:    "Matching handler latency, including delivery job publication.",
		Buckets: []float64{.001, .005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10},
	})
	fallbackCallsTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "fhir_subscription_matching_fallback_calls_total",
		Help: "Total DB fallback evaluations invoked by the matching stage.",
	})
	skippedTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "fhir_subscription_matching_skipped_total",
		Help: "Total matching events acked without matching, by reason.",
	}, []string{"reason"})
	workerHealthy = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "fhir_subscription_worker_healthy",
		Help: "Current health of subscription pipeline components (1 = healthy, 0 = unhealthy).",
	}, []string{"component"})
)

func setComponentHealthy(component string, ok bool) {
	v := 0.0
	if ok {
		v = 1.0
	}
	workerHealthy.WithLabelValues(component).Set(v)
}
