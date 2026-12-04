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

package subscription

import (
	"encoding/json"
	"time"
)

// Op is the kind of write that produced an event.
type Op string

const (
	OpCreate Op = "create"
	OpUpdate Op = "update"
	OpDelete Op = "delete"
)

// MatchEvent is published to the matching topic after a write commits, keyed
// by Tenant. For deletes, VersionID identifies the tombstone and Resource contains the prior version.
type MatchEvent struct {
	Tenant       string          `json:"tenant"`
	ResourceType string          `json:"resourceType"`
	ID           string          `json:"id"`
	VersionID    int64           `json:"versionId"`
	Op           Op              `json:"op"`
	Resource     json.RawMessage `json:"resource"`
	LastUpdated  time.Time       `json:"lastUpdated"`
	PublishedAt  time.Time       `json:"publishedAt"`
}

// DeliveryJob is published to the delivery topic for each matched
// subscription, keyed by DeliveryKey(Tenant, ResourceType).
type DeliveryJob struct {
	Tenant         string          `json:"tenant"`
	SubscriptionID string          `json:"subscriptionId"`
	ResourceType   string          `json:"resourceType"`
	ID             string          `json:"id"`
	VersionID      int64           `json:"versionId"`
	Op             Op              `json:"op"`
	Resource       json.RawMessage `json:"resource"`
	LastUpdated    time.Time       `json:"lastUpdated"`
	PublishedAt    time.Time       `json:"publishedAt"`
	MatchedAt      time.Time       `json:"matchedAt"`
}

// MatchKey is the partition key of a MatchEvent.
func MatchKey(tenant string) string { return tenant }

// DeliveryKey is the partition key of a DeliveryJob.
func DeliveryKey(tenant, resourceType string) string { return tenant + "/" + resourceType }
