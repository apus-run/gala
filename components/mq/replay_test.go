package mq_test

import (
	"context"
	"errors"
	"maps"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/apus-run/gala/components/mq"
)

func mustStepKey(t *testing.T, op mq.Operation, namespace, name string, scope mq.StepScope) string {
	t.Helper()
	key, err := op.StepKey(namespace, name, scope)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func TestOperationIdentityAndExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now().UTC()
		policy := mq.ReplayPolicy{Retention: time.Hour, Margin: time.Minute}
		deadline := policy.Deadline(start, start.Add(30*time.Minute))
		if deadline != start.Add(30*time.Minute) || policy.Deadline(start, time.Time{}) != start.Add(59*time.Minute) {
			t.Fatal("incorrect initial replay window")
		}
		message := func(id, event string) *mq.Message {
			op := mq.Operation{ID: id, EventID: event, CreatedAt: start}
			key := mustStepKey(t, op, "billing", "charge", mq.PerOperation)
			op.Deadlines = map[string]time.Time{key: deadline}
			msg := mq.NewMessage("payments", []byte("order-123"))
			if err := op.WriteTo(msg); err != nil {
				t.Fatal(err)
			}
			return msg
		}

		var attempts, ledger []string
		dedup := map[string]string{}
		confirmed := map[string]string{}
		pending := map[string]bool{}
		writeErr := errors.New("reconciliation store unavailable")
		var pendingErr error
		var result string
		handler := mq.OperationHandler{Handle: func(_ context.Context, _ *mq.MessageExt, op mq.Operation) error {
			key, err := op.StepKey("billing", "charge", mq.PerOperation)
			if err != nil {
				return err
			}
			if policy.CanStart(op, key) {
				attempts = append(attempts, key)
				if _, ok := dedup[key]; !ok {
					dedup[key] = "paid-" + key
					ledger = append(ledger, key)
				}
				result = dedup[key]
				return nil
			}
			if prior, ok := confirmed[key]; ok {
				result = prior
				return nil
			}
			if pendingErr != nil {
				return pendingErr
			}
			pending[key] = true
			return nil
		}}
		deliver := func(id string, msg *mq.Message) error {
			result = ""
			return handler.HandleMessage(t.Context(), &mq.MessageExt{MsgID: id, Message: *msg})
		}

		first := message("payment-1", "outbox-1")
		if err := deliver("broker-1", first); err != nil {
			t.Fatal(err)
		}
		receipt := result // Charge committed before the consumer crashed.
		if err := deliver("broker-2", first); err != nil || result != receipt || len(ledger) != 1 || len(attempts) != 2 || attempts[0] != attempts[1] {
			t.Fatalf("replay result %q, attempts %v, ledger %v, err %v", result, attempts, ledger, err)
		}
		second := message("payment-2", "outbox-2")
		if err := deliver("broker-3", second); err != nil || len(ledger) != 2 || len(attempts) != 3 || attempts[2] == attempts[0] {
			t.Fatalf("independent charge: attempts %v, ledger %v, err %v", attempts, ledger, err)
		}
		time.Sleep(time.Until(deadline))
		confirmed[attempts[0]] = receipt
		if err := deliver("automatic-retry", first); err != nil || result != receipt || len(attempts) != 3 {
			t.Fatal("deadline equality", result, err)
		}
		time.Sleep(time.Hour)
		clear(dedup)
		pendingErr = writeErr
		if err := deliver("dlq-new-id", second); !errors.Is(err, writeErr) || len(pending) != 0 {
			t.Fatal("pending write", err)
		}
		pendingErr = nil
		if err := deliver("dlq-retry", second); err != nil || !pending[attempts[2]] {
			t.Fatal("pending retry", err)
		}
		legacy := mq.NewMessage("payments", nil).WithProperties(map[string]string{mq.OperationIDProperty: "legacy-charge"})
		if err := deliver("legacy-dlq", legacy); err != nil || len(pending) != 2 {
			t.Fatal("missing original time", err)
		}
		if err := deliver("no-business-id", mq.NewMessage("payments", nil)); !errors.Is(err, mq.ErrMissingOperationID) {
			t.Fatal("missing business ID", err)
		}
		if len(ledger) != 2 || len(attempts) != 3 {
			t.Fatalf("late side effect: ledger %v, attempts %v", ledger, attempts)
		}
	})
}

func TestReplayKeepsOriginalDownstreamKeyAndResponseBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now().UTC()
		policy := mq.ReplayPolicy{Retention: time.Hour}
		op := mq.Operation{ID: "operation-42", CreatedAt: start}
		charge := mustStepKey(t, op, "billing", "charge", mq.PerOperation)
		op.Deadlines = map[string]time.Time{charge: start.Add(100 * time.Millisecond)}

		// The old consumer charged under the payment ID and crashed before ACK.
		ledger := map[string]string{"pay-42": "original receipt"}
		attempts, lookups := 0, 0
		var receipt string
		handler := mq.OperationHandler{
			Extract: func(context.Context, *mq.MessageExt) (mq.Operation, error) { return op, nil },
			Handle: func(ctx context.Context, msg *mq.MessageExt, recovered mq.Operation) error {
				key := string(msg.Body) // Same downstream key as the original payment.
				if !policy.CanStart(recovered, charge) {
					lookups++
					receipt = ledger[key]
					return nil
				}
				attempts++
				if _, ok := ledger[key]; !ok {
					ledger[key] = "second charge"
				}
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(200 * time.Millisecond):
					receipt = ledger[key]
					return nil
				}
			},
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		msg := mq.MessageExt{MsgID: "redelivery", Message: *mq.NewMessage("payments", []byte("pay-42"))}
		if err := handler.HandleMessage(ctx, &msg); err != nil || receipt != "original receipt" || len(ledger) != 1 || attempts != 1 || lookups != 0 {
			t.Fatalf("late response: receipt %q, ledger %v, attempts %d, lookups %d, err %v", receipt, ledger, attempts, lookups, err)
		}
		msg.MsgID = "dlq-replay"
		receipt = ""
		if err := handler.HandleMessage(ctx, &msg); err != nil || receipt != "original receipt" || attempts != 1 || lookups != 1 {
			t.Fatalf("expired replay: receipt %q, attempts %d, lookups %d, err %v", receipt, attempts, lookups, err)
		}
	})
}

func TestReplayHonorsBusinessResponseTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const budget = 50 * time.Millisecond
		start := time.Now()
		op := mq.Operation{ID: "payment", CreatedAt: start.UTC()}
		charge := mustStepKey(t, op, "billing", "charge", mq.PerOperation)
		op.Deadlines = map[string]time.Time{charge: start.Add(100 * time.Millisecond)}
		msg := mq.NewMessage("payments", nil)
		if err := op.WriteTo(msg); err != nil {
			t.Fatal(err)
		}

		policy := mq.ReplayPolicy{Retention: time.Hour}
		attempts := 0
		received := false
		handler := mq.OperationHandler{Handle: func(ctx context.Context, _ *mq.MessageExt, got mq.Operation) error {
			if !policy.CanStart(got, charge) {
				t.Fatal("expected to start before the stored deadline")
			}
			attempts++
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(200 * time.Millisecond):
				received = true
				return nil
			}
		}}
		ctx, cancel := context.WithTimeout(t.Context(), budget)
		defer cancel()
		err := handler.HandleMessage(ctx, &mq.MessageExt{Message: *msg})
		if !errors.Is(err, context.DeadlineExceeded) || attempts != 1 || received || time.Since(start) != budget {
			t.Fatalf("attempts %d, receipt %t, elapsed %v, err %v", attempts, received, time.Since(start), err)
		}
	})
}

func TestReplayUsesOriginalQualifiedStepDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now().UTC()
		policy := mq.ReplayPolicy{Retention: time.Hour}
		op := mq.Operation{ID: "settle", EventID: "E1", CreatedAt: start}
		billing := mustStepKey(t, op, "billing", "notify", mq.PerOperation)
		shipping := mustStepKey(t, op, "shipping", "notify", mq.PerOperation)
		item := mustStepKey(t, op, "billing", "notify", mq.PerEvent)
		op.Deadlines = map[string]time.Time{billing: start.Add(5 * time.Minute), shipping: start.Add(30 * time.Minute), item: start.Add(15 * time.Minute)}
		msg := mq.NewMessage("settled", nil)
		if err := op.WriteTo(msg); err != nil {
			t.Fatal(err)
		}
		got, err := mq.ReadOperation(&mq.MessageExt{Message: *msg})
		if err != nil || !maps.Equal(got.Deadlines, op.Deadlines) {
			t.Fatalf("qualified deadlines %v, err %v", got.Deadlines, err)
		}
		attempts := 0
		transient := errors.New("temporary failure")
		sendBilling := func() error {
			if !policy.CanStart(got, billing) {
				return nil // Look up the original outcome.
			}
			attempts++
			return transient
		}
		if err := sendBilling(); !errors.Is(err, transient) {
			t.Fatal("first attempt", err)
		}
		time.Sleep(5 * time.Minute)
		if err := sendBilling(); err != nil || attempts != 1 {
			t.Fatalf("retry at the cutoff: attempts %d, err %v", attempts, err)
		}
		time.Sleep(5 * time.Minute)
		if policy.CanStart(got, billing) || !policy.CanStart(got, shipping) || !policy.CanStart(got, item) {
			t.Fatal("same-named steps used another namespace's or scope's deadline")
		}
		policy.Retention = 10 * time.Minute
		if policy.CanStart(got, shipping) {
			t.Fatal("ignored shorter current retention at the cutoff")
		}
		policy.Retention = 0
		if policy.CanStart(got, shipping) {
			t.Fatal("no promised retention")
		}
		policy.Retention = 2 * time.Hour
		time.Sleep(5 * time.Minute)
		if policy.CanStart(got, item) || !policy.CanStart(got, shipping) {
			t.Fatal("a longer policy renewed the stored deadline")
		}
	})
}

func TestReplayRequiresOriginalCreationTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		created := time.Now().UTC().Add(-2 * time.Hour)
		old := mq.ReplayPolicy{Retention: 24 * time.Hour}
		current := mq.ReplayPolicy{Retention: time.Hour}
		op := mq.Operation{ID: "pay", CreatedAt: created}
		charge := mustStepKey(t, op, "billing", "charge", mq.PerOperation)
		op.Deadlines = map[string]time.Time{charge: old.Deadline(created, time.Time{})}
		msg := mq.NewMessage("payments", nil)
		if err := op.WriteTo(msg); err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct {
			stamp           string
			withinOldWindow bool
		}{
			{created.Format(time.RFC3339Nano), true},
			{"", false},
			{"invalid", false},
		} {
			msg.Properties["gala.mq.created_at"] = tc.stamp
			if tc.stamp == "" {
				delete(msg.Properties, "gala.mq.created_at")
			}
			calls, lookups := 0, 0
			handler := mq.OperationHandler{Handle: func(_ context.Context, _ *mq.MessageExt, got mq.Operation) error {
				if !got.Deadlines[charge].Equal(op.Deadlines[charge]) || old.CanStart(got, charge) != tc.withinOldWindow {
					t.Fatalf("created_at %q: incorrect original window", tc.stamp)
				}
				if current.CanStart(got, charge) {
					calls++
				} else {
					lookups++
				}
				return nil
			}}
			if err := handler.HandleMessage(t.Context(), &mq.MessageExt{Message: *msg}); err != nil || calls != 0 || lookups != 1 {
				t.Fatalf("created_at %q: calls %d, lookups %d, err %v", tc.stamp, calls, lookups, err)
			}
		}
	})
}

func TestOperationWriteToFreezesAllMetadata(t *testing.T) {
	now := time.Now().UTC()
	op := mq.Operation{ID: "pay", CreatedAt: now}
	receipt := mustStepKey(t, op, "billing", "receipt", mq.PerOperation)
	charge := mustStepKey(t, op, "billing", "charge", mq.PerOperation)
	op.Deadlines = map[string]time.Time{receipt: now.Add(time.Hour)}
	original := map[string]string{"order": "123"}
	m := mq.NewMessage("payments", nil).WithProperties(original)
	if err := op.WriteTo(m); err != nil || len(original) != 1 {
		t.Fatalf("initial write: shared properties %v, err %v", original, err)
	}
	before := maps.Clone(m.Properties)
	if err := op.WriteTo(m); err != nil || !maps.Equal(before, m.Properties) {
		t.Fatal("could not reattach identical properties", err)
	}
	for _, tc := range []struct {
		name   string
		change func(*mq.Operation)
	}{
		{"add deadline", func(o *mq.Operation) { o.Deadlines[charge] = now.Add(time.Hour) }},
		{"extend deadline", func(o *mq.Operation) { o.Deadlines[receipt] = now.Add(2 * time.Hour) }},
		{"remove deadline", func(o *mq.Operation) { delete(o.Deadlines, receipt) }},
		{"add event ID", func(o *mq.Operation) { o.EventID = "new-event" }},
		{"change creation time", func(o *mq.Operation) { o.CreatedAt = now.Add(time.Hour) }},
	} {
		changed := op
		changed.Deadlines = maps.Clone(op.Deadlines)
		tc.change(&changed)
		if err := changed.WriteTo(m); err == nil || !maps.Equal(before, m.Properties) {
			t.Fatalf("%s: properties %v, err %v", tc.name, m.Properties, err)
		}
	}
	got, err := mq.ReadOperation(&mq.MessageExt{Message: *m})
	policy := mq.ReplayPolicy{Retention: time.Hour}
	if err != nil || policy.CanStart(got, charge) || !policy.CanStart(got, receipt) {
		t.Fatalf("original windows changed: %v, err %v", got.Deadlines, err)
	}
}

func TestReplayReadsPersistedV1EventDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// This v1 outbox record predates the replay at the synctest clock's midnight UTC.
		const eventKey = "gala.mq.v1.YmlsbGluZw.cGF5LTQy.ZXZlbnQ.bGluZS0x.bm90aWZ5"
		const deadline = "2000-01-01T00:15:00Z"
		msg := mq.NewMessage("payments", nil).WithProperties(map[string]string{
			"gala.mq.operation_id":         "pay-42",
			"gala.mq.event_id":             "line-1",
			"gala.mq.created_at":           "1999-12-31T23:55:00Z",
			"gala.mq.deadline." + eventKey: deadline,
		})
		op, err := mq.ReadOperation(&mq.MessageExt{Message: *msg})
		if err != nil {
			t.Fatal(err)
		}
		key := mustStepKey(t, op, "billing", "notify", mq.PerEvent)
		if key != eventKey {
			t.Fatalf("event key %q, want persisted key %q", key, eventKey)
		}
		if got := op.Deadlines[key].UTC().Format(time.RFC3339Nano); got != deadline {
			t.Fatalf("event deadline %q, want %q", got, deadline)
		}
		policy := mq.ReplayPolicy{Retention: time.Hour}
		if !policy.CanStart(op, key) {
			t.Fatal("persisted event is still within its replay window")
		}
	})
}

func TestStepKeysAndLegacyDeadlines(t *testing.T) {
	op := mq.Operation{ID: "pay-42", EventID: "x/y", CreatedAt: time.Now().UTC()}
	d := op.CreatedAt.Add(time.Hour)
	charge := mustStepKey(t, op, "billing", "charge", mq.PerOperation)
	if charge != "gala.mq.v1.YmlsbGluZw.cGF5LTQy.b3BlcmF0aW9u.Y2hhcmdl" {
		t.Fatal("changed persisted downstream key", charge)
	}
	var keys []string
	for _, tc := range []struct {
		ns, id, event, name string
		scope               mq.StepScope
	}{
		{"x", "a:b", "c", "d", mq.PerOperation}, {"x:a", "b", "c", "d", mq.PerOperation},
		{"x", "a:b", "c", "d", mq.PerEvent}, {"x", "a:b", "c:d", "e", mq.PerEvent}, {"x", "a:b", "c", "d:e", mq.PerEvent},
	} {
		key := mustStepKey(t, mq.Operation{ID: tc.id, EventID: tc.event}, tc.ns, tc.name, tc.scope)
		if slices.Contains(keys, key) {
			t.Fatal("ambiguous step key", key)
		}
		keys = append(keys, key)
	}
	if _, err := (mq.Operation{ID: "op"}).StepKey("n", "step", mq.PerEvent); !errors.Is(err, mq.ErrMissingEventID) {
		t.Fatal(err)
	}

	msg := mq.NewMessage("payments", nil).WithProperties(map[string]string{
		mq.OperationIDProperty:      op.ID,
		"gala.mq.created_at":        op.CreatedAt.Format(time.RFC3339Nano),
		"gala.mq.deadline.Y2hhcmdl": d.Format(time.RFC3339Nano), // Old unqualified "charge".
	})
	got, err := mq.ReadOperation(&mq.MessageExt{Message: *msg})
	policy := mq.ReplayPolicy{Retention: time.Hour}
	if err != nil || got.ID != op.ID || !got.CreatedAt.Equal(op.CreatedAt) || len(got.Deadlines) != 0 || policy.CanStart(got, charge) {
		t.Fatalf("ambiguous legacy deadline: %+v, err %v", got, err)
	}
	got.Deadlines = map[string]time.Time{charge: d}
	if err := got.WriteTo(msg); err == nil {
		t.Fatal("rewrote a legacy deadline in place")
	}
	other := op
	other.EventID = "another-event"
	foreign := mustStepKey(t, other, "billing", "notify", mq.PerEvent)
	for _, key := range []string{"notify", foreign} {
		op.Deadlines = map[string]time.Time{key: d}
		if err := op.WriteTo(mq.NewMessage("payments", nil)); err == nil || policy.CanStart(op, key) {
			t.Fatalf("accepted an unqualified or foreign step %q", key)
		}
	}
}

func TestOperationRejectsUntransportableIDs(t *testing.T) {
	for _, invalid := range []string{"part\x01one", "part\x02one", "bad\xff"} {
		for _, op := range []mq.Operation{{ID: invalid}, {ID: "payment", EventID: invalid}} {
			msg := mq.NewMessage("payments", nil).WithProperties(map[string]string{"order": "123"})
			before := maps.Clone(msg.Properties)
			if err := op.WriteTo(msg); err == nil || !maps.Equal(before, msg.Properties) {
				t.Fatalf("invalid identity accepted or mutated properties: %q / %q", op.ID, op.EventID)
			}
			handler := mq.OperationHandler{
				Extract: func(context.Context, *mq.MessageExt) (mq.Operation, error) { return op, nil },
				Handle: func(context.Context, *mq.MessageExt, mq.Operation) error {
					t.Fatal("invalid identity reached handler")
					return nil
				},
			}
			if err := handler.HandleMessage(t.Context(), &mq.MessageExt{}); err == nil {
				t.Fatal("expected invalid extracted identity")
			}
		}
	}
}
