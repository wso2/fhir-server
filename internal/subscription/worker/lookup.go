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
	"context"
	"errors"

	"github.com/wso2/fhir-server/internal/store"
	"github.com/wso2/fhir-server/internal/subscription/delivery"
	"github.com/wso2/fhir-server/internal/tenant"
)

// StoreReader reads one resource in the tenant carried by ctx.
type StoreReader interface {
	Read(ctx context.Context, resourceType, resourceID string) (map[string]any, error)
}

// NewStoreLookup adapts a store read into delivery.SubscriptionLookup. A
// missing or soft-deleted Subscription is reported as not found.
func NewStoreLookup(s StoreReader) delivery.SubscriptionLookup {
	return storeLookup{store: s}
}

type storeLookup struct{ store StoreReader }

func (l storeLookup) Get(ctx context.Context, tenantID, id string) (map[string]any, bool, error) {
	sub, err := l.store.Read(tenant.WithTenant(ctx, tenantID), "Subscription", id)
	if err != nil {
		var notFound store.NotFoundError
		var gone store.GoneError
		if errors.As(err, &notFound) || errors.As(err, &gone) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return sub, true, nil
}
