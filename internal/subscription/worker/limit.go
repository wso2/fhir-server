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
	"sync"

	"github.com/wso2/fhir-server/internal/broker"
)

// limiter caps how many handlers run at once per pod. Both broker adapters
// already dispatch each partition sequentially in its own goroutine, so the
// cap only delays whole partitions and never reorders records within one.
type limiter struct {
	sem      chan struct{}
	inFlight sync.WaitGroup
}

func newLimiter(n int) *limiter {
	return &limiter{sem: make(chan struct{}, max(1, n))}
}

func (l *limiter) wrap(h broker.Handler) broker.Handler {
	return func(ctx context.Context, m broker.Message) error {
		l.inFlight.Add(1)
		defer l.inFlight.Done()
		select {
		case l.sem <- struct{}{}:
		case <-ctx.Done():
			return ctx.Err()
		}
		defer func() { <-l.sem }()
		return h(ctx, m)
	}
}

func (l *limiter) wait(ctx context.Context) error {
	return waitGroup(ctx, &l.inFlight)
}
