package authz

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	stringadapter "github.com/casbin/casbin/v3/persist/string-adapter"
)

func TestBatchEnforceWithExplainDecisionsAndIsolation(t *testing.T) {
	text := strings.Replace(testACLModel, "!some(where (p.eft == deny))", "some(where (p.eft == allow)) && !some(where (p.eft == deny))", 1)
	a, err := New(
		WithModelFilePath(writeModelFile(t, text)),
		WithPolicyAdapter(stringadapter.NewAdapter("p, reader, /reports/*, GET, allow\np, reader, /reports/private/*, GET, deny\ng, alice, reader")),
	)
	if err != nil {
		t.Fatal(err)
	}

	// Empty and nil slices return non-nil empty slice without error.
	for _, empty := range [][][]any{nil, {}} {
		decisions, err := a.BatchEnforceWithExplain(empty)
		if err != nil || decisions == nil || len(decisions) != 0 {
			t.Fatalf("empty batch %v: decisions=%v err=%v", empty, decisions, err)
		}
	}

	req0 := []any{"alice", "/reports/1", "GET"}
	decisions, err := a.BatchEnforceWithExplain([][]any{
		req0,
		{"alice", "/reports/private/1", "GET"},
		{"alice", "/settings", "GET"},
	})
	if err != nil || len(decisions) != 3 {
		t.Fatalf("decisions=%v err=%v", decisions, err)
	}
	if !decisions[0].Allowed || !slices.Equal(decisions[0].Explain, []string{"reader", "/reports/*", "GET", "allow"}) {
		t.Fatalf("allow decision: %+v", decisions[0])
	}
	if decisions[1].Allowed || !slices.Equal(decisions[1].Explain, []string{"reader", "/reports/private/*", "GET", "deny"}) {
		t.Fatalf("deny decision: %+v", decisions[1])
	}
	if decisions[2].Allowed || len(decisions[2].Explain) != 0 {
		t.Fatalf("default deny decision: %+v", decisions[2])
	}
	if !slices.Equal(decisions[0].Request, []any{"alice", "/reports/1", "GET"}) {
		t.Fatalf("decision request: %v", decisions[0].Request)
	}

	// Request and Explain are independent copies.
	decisions[0].Request[0] = "mutated"
	decisions[0].Explain[0] = "mutated"
	if req0[0] != "alice" {
		t.Fatalf("mutating Decision.Request changed caller slice: %v", req0)
	}
	again, err := a.BatchEnforceWithExplain([][]any{{"alice", "/reports/1", "GET"}})
	if err != nil || !again[0].Allowed || again[0].Explain[0] != "reader" || again[0].Request[0] != "alice" {
		t.Fatalf("batch decision was not isolated: %+v err=%v", again, err)
	}

	// Any invalid item fails the whole batch with nil decisions and wrapped error.
	decisions, err = a.BatchEnforceWithExplain([][]any{
		{"alice", "/reports/1", "GET"},
		{"alice", "/reports/1"},
	})
	if decisions != nil || err == nil || !strings.HasPrefix(err.Error(), "authz: batch enforce: ") {
		t.Fatalf("invalid batch item: decisions=%v err=%v", decisions, err)
	}
}

func TestBatchEnforceWithExplainPolicyExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const age = time.Second
		a := newSyncAuthorizer(t, &syncSource{policy: alicePolicy}, WithMaxPolicyAge(age))

		time.Sleep(age - time.Nanosecond)
		if decisions, err := a.BatchEnforceWithExplain([][]any{{"alice", "/reports", "GET"}}); err != nil || len(decisions) != 1 || !decisions[0].Allowed || len(decisions[0].Explain) == 0 {
			t.Fatalf("before T: decisions=%+v err=%v", decisions, err)
		}
		if decisions, err := a.BatchEnforceWithExplain(nil); err != nil || decisions == nil || len(decisions) != 0 {
			t.Fatalf("before T empty: decisions=%+v err=%v", decisions, err)
		}

		time.Sleep(time.Nanosecond)
		if decisions, err := a.BatchEnforceWithExplain([][]any{{"alice", "/reports", "GET"}}); decisions != nil || !errors.Is(err, ErrPolicyStale) {
			t.Fatalf("at T: decisions=%+v err=%v", decisions, err)
		}
		if decisions, err := a.BatchEnforceWithExplain(nil); decisions != nil || !errors.Is(err, ErrPolicyStale) {
			t.Fatalf("at T empty: decisions=%+v err=%v", decisions, err)
		}
	})
}

func TestBatchEnforceWithExplainConcurrentReload(t *testing.T) {
	text := strings.Replace(testACLModel, "!some(where (p.eft == deny))", "some(where (p.eft == allow)) && !some(where (p.eft == deny))", 1)
	a, err := New(
		WithModelFilePath(writeModelFile(t, text)),
		WithPolicyAdapter(stringadapter.NewAdapter("p, reader, /reports/*, GET, allow\np, reader, /reports/private/*, GET, deny\ng, alice, reader")),
	)
	if err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 50 {
			if err := a.LoadPolicy(); err != nil {
				t.Error(err)
				return
			}
		}
	}()
	for range 50 {
		decisions, err := a.BatchEnforceWithExplain([][]any{
			{"alice", "/reports/1", "GET"},
			{"alice", "/reports/private/1", "GET"},
		})
		if err != nil || len(decisions) != 2 || !decisions[0].Allowed || decisions[1].Allowed {
			t.Fatalf("concurrent batch: decisions=%+v err=%v", decisions, err)
		}
	}
	<-done
}
