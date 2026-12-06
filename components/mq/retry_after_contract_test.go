package mq_test

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/apus-run/gala/components/mq"
)

// Each handler opens the business database afresh. Only an explicitly
// unaccepted delivery produces a retry hint in this example.
func mailReplayHandler(t *testing.T, db string, backoff time.Duration, policy func() mq.ReplayPolicy,
	send func(string) (accepted bool, retryAfter time.Duration), reconcile func()) mq.OperationHandler {
	return mq.OperationHandler{Handle: func(ctx context.Context, _ *mq.MessageExt, op mq.Operation) error {
		step, err := op.StepKey("mail", "receipt", mq.PerEvent)
		if err != nil {
			return err
		}
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			row, err := sqliteCommand(t, db, "SELECT json_object('key',hex(downstream_key),'not_before',not_before) FROM delivery WHERE step="+sqlString(step)).Output()
			if err != nil {
				return err
			}
			var saved struct {
				Key       string
				NotBefore *int64 `json:"not_before"`
			}
			if err := json.Unmarshal(row, &saved); err != nil || saved.NotBefore == nil || saved.Key == "" {
				reconcile()
				return nil
			}
			key, err := hex.DecodeString(saved.Key)
			if err != nil {
				return err
			}
			notBefore := time.Unix(0, *saved.NotBefore)
			current := policy()
			if !current.CanStart(op, step) || !notBefore.Before(current.Deadline(op.CreatedAt, op.Deadlines[step])) {
				reconcile()
				return nil
			}
			if delay := time.Until(notBefore); delay > 0 {
				timer := time.NewTimer(delay)
				select {
				case <-ctx.Done():
					timer.Stop()
					return ctx.Err()
				case <-timer.C:
				}
				continue // Re-read the row and current retention after waking.
			}
			accepted, hint := send(string(key))
			if accepted {
				return nil
			}
			next := time.Now().Add(max(backoff, hint))
			_, err = sqliteCommand(t, db, "UPDATE delivery SET not_before=max(not_before,"+strconv.FormatInt(next.UnixNano(), 10)+") WHERE step="+sqlString(step)).Output()
			if err != nil {
				return err
			}
		}
	}}
}

func TestBusinessRetryAfterReplay(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		backoff, hint, retention time.Duration
	}{
		{"downstream longer", 2, 7, 10}, {"local longer", 7, 2, 10}, {"at deadline", 2, 7, 7}, {"new handler", 2, 7, 10}, {"shorter retention", 2, 7, 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				var retention atomic.Int64
				retention.Store(int64(tc.retention * time.Second))
				policy := func() mq.ReplayPolicy { return mq.ReplayPolicy{Retention: time.Duration(retention.Load())} }
				db := t.TempDir() + "/mail.db"
				op := mq.Operation{ID: "order-42", EventID: "receipt-1", CreatedAt: start}
				step := mustStepKey(t, op, "mail", "receipt", mq.PerEvent)
				op.Deadlines = map[string]time.Time{step: policy().Deadline(start, time.Time{})}
				msg := mq.NewMessage("receipt", nil)
				if err := op.WriteTo(msg); err != nil {
					t.Fatal(err)
				}
				const downstreamKey = " legacy | 邮件-42 "
				sqlRun(t, db, "CREATE TABLE delivery(step TEXT PRIMARY KEY,downstream_key TEXT,not_before INTEGER); INSERT INTO delivery VALUES ("+sqlString(step)+","+sqlString(downstreamKey)+",0);")
				calls, checks := make(chan time.Duration, 4), make(chan time.Duration, 4)
				var attempts atomic.Int32
				send := func(key string) (bool, time.Duration) {
					if key != downstreamKey {
						t.Errorf("downstream key %q", key)
					}
					calls <- time.Since(start)
					return attempts.Add(1) > 1, tc.hint * time.Second
				}
				launch := func(ctx context.Context, id string) <-chan error {
					handler := mailReplayHandler(t, db, tc.backoff*time.Second, policy, send, func() { checks <- time.Since(start) })
					done := make(chan error, 1)
					go func() { done <- handler.HandleMessage(ctx, &mq.MessageExt{MsgID: id, Message: *msg}) }()
					return done
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				done := launch(ctx, "broker-1")
				synctest.Wait()
				if len(calls) != 1 || <-calls != 0 {
					t.Fatal("expected exactly one initial send at 0s")
				}
				want := start.Add(7 * time.Second).UnixNano()
				if got := sqlRun(t, db, "SELECT not_before FROM delivery"); got != strconv.FormatInt(want, 10) {
					t.Fatalf("durable retry floor %s", got)
				}
				if tc.name == "at deadline" {
					if len(checks) != 1 || <-checks != 0 {
						t.Fatal("expected immediate reconciliation")
					}
					time.Sleep(7 * time.Second)
				} else {
					time.Sleep(3 * time.Second)
					if tc.name == "new handler" {
						cancel()
						if err := <-done; !errors.Is(err, context.Canceled) {
							t.Fatalf("interrupted handler %v", err)
						}
						time.Sleep(time.Second)
						done = launch(t.Context(), "broker-2")
					}
					if tc.name == "shorter retention" {
						retention.Store(int64(5 * time.Second))
					}
					time.Sleep(time.Until(start.Add(7*time.Second - time.Nanosecond)))
					synctest.Wait()
					if len(calls) != 0 || len(checks) != 0 {
						t.Fatalf("early sends %d, reconciliations %d", len(calls), len(checks))
					}
					time.Sleep(time.Nanosecond)
				}
				if err := <-done; err != nil {
					t.Fatal(err)
				}
				switch tc.name {
				case "shorter retention":
					if len(checks) != 1 || <-checks != 7*time.Second || len(calls) != 0 {
						t.Fatal("expected reconciliation at 7s and no retry")
					}
				case "at deadline":
					if len(calls) != 0 {
						t.Fatal("unexpected send at or after deadline")
					}
				default:
					if len(calls) != 1 || <-calls != 7*time.Second || len(checks) != 0 {
						t.Fatal("expected one retry at 7s and no reconciliation")
					}
				}
			})
		})
	}
}
