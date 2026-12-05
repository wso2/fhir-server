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

package delivery

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var (
	deliveredTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "fhir_subscription_delivery_delivered_total",
		Help: "Total subscription notifications delivered successfully.",
	})
	retriedTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "fhir_subscription_delivery_retries_total",
		Help: "Total subscription notification retry attempts.",
	})
	discardedTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "fhir_subscription_delivery_discarded_total",
		Help: "Total subscription notifications discarded without delivery.",
	}, []string{"reason"})
	auditedTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "fhir_subscription_delivery_audited_total",
		Help: "Total subscription notifications written to the audit file.",
	})
	e2ePublishedSeconds = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    "fhir_subscription_delivery_e2e_published_seconds",
		Help:    "End-to-end delivery latency from event publication.",
		Buckets: []float64{.005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10, 30, 60, 120},
	})
	e2eMatchedSeconds = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    "fhir_subscription_delivery_e2e_matched_seconds",
		Help:    "End-to-end delivery latency from subscription match.",
		Buckets: []float64{.005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10, 30, 60, 120},
	})
)
