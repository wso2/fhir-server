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
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestDrainContextSeparation(t *testing.T) {
	base := context.Background()
	if got := HardCancelContext(base); got != base {
		t.Fatal("expected HardCancelContext to fall back to base ctx when unset")
	}

	var nilCtx context.Context
	if got := HardCancelContext(nilCtx); got != nil {
		t.Fatalf("HardCancelContext(nil) = %v, want nil", got)
	}
	if got := WithDrainContext(nilCtx, base); got != nil {
		t.Fatalf("WithDrainContext(nil, base) = %v, want nil", got)
	}
	if got := WithDrainContext(base, nilCtx); got != base {
		t.Fatalf("WithDrainContext(base, nil) = %v, want base", got)
	}

	admissionCtx, cancelAdmission := context.WithCancel(base)
	hardCtx, cancelHard := context.WithCancel(base)
	defer cancelHard()

	wrapped := WithDrainContext(admissionCtx, hardCtx)
	cancelAdmission()

	if wrapped.Err() != context.Canceled {
		t.Fatalf("admission ctx err = %v, want Canceled", wrapped.Err())
	}
	gotHard := HardCancelContext(wrapped)
	if gotHard.Err() != nil {
		t.Fatalf("hard ctx err = %v, want nil while draining", gotHard.Err())
	}

	cancelHard()
	if gotHard.Err() != context.Canceled {
		t.Fatalf("hard ctx err after cancel = %v, want Canceled", gotHard.Err())
	}
}

func TestHandleWithRetryStopsOnAdmissionCancel(t *testing.T) {
	t.Run("aborts backoff sleep when admission stops", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			handlerCtx, cancelHandler := context.WithCancel(context.Background())
			defer cancelHandler()
			admissionCtx, cancelAdmission := context.WithCancel(context.Background())
			defer cancelAdmission()

			var attempts atomic.Int32
			failed := make(chan struct{})
			done := make(chan error, 1)
			go func() {
				done <- HandleWithRetry(handlerCtx, admissionCtx, func(context.Context, Message) error {
					if attempts.Add(1) == 1 {
						close(failed)
					}
					return errors.New("transient")
				}, Message{Topic: "t", Partition: 0, Offset: 1})
			}()

			<-failed
			synctest.Wait()
			start := time.Now()
			cancelAdmission()
			err := <-done
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("HandleWithRetry = %v, want context.Canceled", err)
			}
			if elapsed := time.Since(start); elapsed != 0 {
				t.Fatalf("HandleWithRetry waited %v after admission cancel, want 0", elapsed)
			}
			if got := attempts.Load(); got != 1 {
				t.Fatalf("attempts = %d, want 1", got)
			}
		})
	})

	t.Run("active handler runs under handlerCtx and skips retry on error after admission stops", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			handlerCtx, cancelHandler := context.WithCancel(context.Background())
			defer cancelHandler()
			admissionCtx, cancelAdmission := context.WithCancel(context.Background())
			defer cancelAdmission()

			started := make(chan struct{})
			release := make(chan struct{})
			var attempts atomic.Int32
			var hctxErr atomic.Value
			done := make(chan error, 1)
			go func() {
				done <- HandleWithRetry(handlerCtx, admissionCtx, func(ctx context.Context, _ Message) error {
					if attempts.Add(1) == 1 {
						close(started)
					}
					<-release
					hctxErr.Store(ctx.Err() == nil)
					return errors.New("failed during drain")
				}, Message{Topic: "t", Partition: 0, Offset: 2})
			}()

			<-started
			cancelAdmission()
			close(release)
			err := <-done
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("HandleWithRetry = %v, want context.Canceled", err)
			}
			if ok, _ := hctxErr.Load().(bool); !ok {
				t.Fatal("handler ctx canceled prematurely during admission stop")
			}
			if got := attempts.Load(); got != 1 {
				t.Fatalf("attempts = %d, want 1", got)
			}
		})
	})

	t.Run("active handler succeeds after admission stops", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			handlerCtx, cancelHandler := context.WithCancel(context.Background())
			defer cancelHandler()
			admissionCtx, cancelAdmission := context.WithCancel(context.Background())
			defer cancelAdmission()

			started := make(chan struct{})
			release := make(chan struct{})
			done := make(chan error, 1)
			go func() {
				done <- HandleWithRetry(handlerCtx, admissionCtx, func(ctx context.Context, _ Message) error {
					close(started)
					<-release
					return ctx.Err()
				}, Message{Topic: "t", Partition: 0, Offset: 3})
			}()

			<-started
			cancelAdmission()
			close(release)
			if err := <-done; err != nil {
				t.Fatalf("HandleWithRetry = %v, want nil", err)
			}
		})
	})
}
