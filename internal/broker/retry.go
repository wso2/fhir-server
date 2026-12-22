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
	"log/slog"
	"time"
)

const (
	initialHandlerBackoff = 250 * time.Millisecond
	maxHandlerBackoff     = 5 * time.Second
)

// HandleWithRetry retries h under ctx until it succeeds or admissionCtx or ctx is canceled.
func HandleWithRetry(ctx, admissionCtx context.Context, h Handler, msg Message) error {
	if admissionCtx == nil {
		admissionCtx = ctx
	}
	for delay := initialHandlerBackoff; ctx.Err() == nil && admissionCtx.Err() == nil; delay = min(delay*2, maxHandlerBackoff) {
		msg.Attempt++
		err := h(ctx, msg)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if admissionCtx.Err() != nil {
			return admissionCtx.Err()
		}
		slog.WarnContext(ctx, "retrying broker record", "topic", msg.Topic, "partition", msg.Partition, "offset", msg.Offset, "err", err)

		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-admissionCtx.Done():
			timer.Stop()
			return admissionCtx.Err()
		case <-timer.C:
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return admissionCtx.Err()
}
