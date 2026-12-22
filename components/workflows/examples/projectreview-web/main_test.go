package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/apus-run/gala/components/workflows"
	"github.com/apus-run/gala/components/workflows/contrib/humantask"
	"github.com/apus-run/gala/components/workflows/store"
)

func TestInteractiveReview(t *testing.T) {
	d := testServer(t)
	handler := d.handler()
	initial := readState(t, handler, experts[0].ID)
	if initial.Phase != "review" || initial.Round != 1 || len(initial.Tasks) != 1 || len(initial.History) != 0 {
		t.Fatalf("initial state: %+v", initial)
	}
	wantsActivity(t, initial, "panel", store.EntryWaiting)
	if applicantView := readState(t, handler, applicant); len(applicantView.Tasks) != 0 {
		t.Fatal("applicant can see expert tasks")
	}
	first := submission{
		RunID: initial.RunID, ActorID: experts[0].ID, TaskID: initial.Tasks[0].ID,
		RequestID: "first-opinion", Action: "approve", Comment: "目标清晰",
	}
	wrongActor := first
	wrongActor.ActorID = experts[1].ID
	post(t, handler, "/api/decisions", wrongActor, http.StatusForbidden)
	post(t, handler, "/api/decisions", first, http.StatusNoContent)
	post(t, handler, "/api/decisions", first, http.StatusNoContent)
	firstView := readState(t, handler, experts[0].ID)
	if len(firstView.History) != 1 || len(firstView.Tasks) != 0 {
		t.Fatalf("replayed submission: %+v", firstView)
	}
	for _, expert := range experts[1:] {
		submitTask(t, handler, expert.ID, "revise", "", http.StatusNoContent)
	}

	revision := readState(t, handler, applicant)
	if revision.Phase != "revision" || len(revision.Tasks) != 1 || len(revision.History) != 3 {
		t.Fatalf("revision state: %+v", revision)
	}
	wantsActivity(t, revision, "revision", store.EntryWaiting)
	submitTask(t, handler, applicant, "resubmit", "material-v1", http.StatusUnprocessableEntity)
	submitTask(t, handler, applicant, "resubmit", "material-v2", http.StatusNoContent)

	second := readState(t, handler, experts[0].ID)
	if second.Phase != "review" || second.Round != 2 || second.Material != "material-v2" || len(second.Tasks) != 1 ||
		second.Tasks[0].ID == initial.Tasks[0].ID {
		t.Fatalf("second round: %+v", second)
	}
	wantsActivity(t, second, "panel", store.EntryWaiting)
	post(t, handler, "/api/decisions", first, http.StatusNoContent)
	changed := first
	changed.Action = "revise"
	post(t, handler, "/api/decisions", changed, http.StatusConflict)
	afterReplay := readState(t, handler, experts[0].ID)
	if len(afterReplay.History) != 4 || len(afterReplay.Tasks) != 1 || afterReplay.Tasks[0].ID != second.Tasks[0].ID {
		t.Fatalf("first-round replay changed the second round: %+v", afterReplay)
	}
	for i, expert := range experts {
		action := "approve"
		if i == 2 {
			action = "revise"
		}
		submitTask(t, handler, expert.ID, action, "", http.StatusNoContent)
	}
	done := readState(t, handler, experts[0].ID)
	if done.Status != workflows.StatusCompleted || done.Result == nil || done.Result.Material != "material-v2" ||
		done.Result.Round != 2 || done.Result.Yes != 2 || len(done.History) != 7 {
		t.Fatalf("completed state: %+v", done)
	}
	wantsActivity(t, done, "end", store.EntryComplete)

	post(t, handler, "/api/reset", nil, http.StatusNoContent)
	reset := readState(t, handler, experts[0].ID)
	if reset.RunID == initial.RunID || len(reset.Tasks) != 1 || len(reset.History) != 0 {
		t.Fatalf("new project wasn't isolated: %+v", reset)
	}
	post(t, handler, "/api/decisions", first, http.StatusConflict)
}

func TestEarlierMaterialCannotBeResubmitted(t *testing.T) {
	handler := testServer(t).handler()
	for _, expert := range experts {
		submitTask(t, handler, expert.ID, "revise", "", http.StatusNoContent)
	}
	submitTask(t, handler, applicant, "resubmit", "material-v2", http.StatusNoContent)
	for _, expert := range experts {
		submitTask(t, handler, expert.ID, "revise", "", http.StatusNoContent)
	}
	submitTask(t, handler, applicant, "resubmit", "material-v1", http.StatusUnprocessableEntity)
	state := readState(t, handler, applicant)
	if state.Round != 2 || state.Phase != "revision" || state.Material != "material-v2" || len(state.History) != 7 {
		t.Fatalf("rejecting an old version changed the run: %+v", state)
	}
}

func TestResumeSavedDecision(t *testing.T) {
	d := testServer(t)
	handler := d.handler()
	actor := experts[0].ID
	initial := readState(t, handler, actor)
	task := initial.Tasks[0]
	// Simulate losing the request after the transaction has saved the vote.
	_, err := d.current.tasks.Submit(t.Context(), humantask.Actor{TenantID: tenant, UserID: actor}, humantask.SubmitRequest{
		TaskID: task.ID, RequestID: "demo/" + task.ID, Action: "approve",
	})
	if err != nil {
		t.Fatal(err)
	}
	queued := readState(t, handler, actor)
	if queued.Unconsumed != 1 || len(queued.History) != 1 || len(queued.Tasks) != 0 {
		t.Fatalf("saved vote not recoverable: %+v", queued)
	}
	post(t, handler, "/api/advance", map[string]workflows.RunID{"run_id": initial.RunID}, http.StatusNoContent)
	consumed := readState(t, handler, actor)
	if consumed.Unconsumed != 0 || len(consumed.History) != 1 || len(consumed.Tasks) != 0 {
		t.Fatalf("advancing duplicated or missed the saved vote: %+v", consumed)
	}
	wantsActivity(t, consumed, "panel", store.EntryComplete)
}

func TestSecondRoundTimeoutKeepsRoundAndMaterial(t *testing.T) {
	now := time.Now().UTC()
	b, err := newBoard(t.Context(), func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.db.Close() })
	handler := (&demoServer{current: b}).handler()
	for _, expert := range experts {
		submitTask(t, handler, expert.ID, "revise", "", http.StatusNoContent)
	}
	submitTask(t, handler, applicant, "resubmit", "material-v2", http.StatusNoContent)
	second := readState(t, handler, experts[0].ID)
	now = now.Add(73 * time.Hour)
	post(t, handler, "/api/advance", map[string]workflows.RunID{"run_id": second.RunID}, http.StatusNoContent)
	final := readState(t, handler, experts[0].ID)
	if final.Phase != "failed" || final.Round != 2 || final.Material != "material-v2" ||
		len(final.History) != 4 || len(final.Tasks) != 0 || final.Unconsumed != 0 {
		t.Fatalf("timeout lost second-round status: %+v", final)
	}
	wantsActivity(t, final, "panel", store.EntryTimedOut)
}

func TestRejectCrossOriginReset(t *testing.T) {
	d := testServer(t)
	r := httptest.NewRequest(http.MethodPost, "http://localhost/api/reset", nil)
	r.Header.Set("Origin", "https://example.com")
	r.Header.Set("Sec-Fetch-Site", "cross-site")
	w := httptest.NewRecorder()
	d.handler().ServeHTTP(w, r)
	if w.Code != http.StatusForbidden {
		t.Fatalf("cross-origin reset returned %d", w.Code)
	}
}

func testServer(t *testing.T) *demoServer {
	t.Helper()
	board, err := newBoard(t.Context(), time.Now)
	if err != nil {
		t.Fatal(err)
	}
	d := &demoServer{current: board}
	t.Cleanup(func() { _ = d.current.db.Close() })
	return d
}

func readState(t *testing.T, h http.Handler, actorID string) stateView {
	t.Helper()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/state?actor="+actorID, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("GET state returned %d: %s", w.Code, w.Body.String())
	}
	var state stateView
	if err := json.NewDecoder(w.Body).Decode(&state); err != nil {
		t.Fatal(err)
	}
	return state
}

func post(t *testing.T, h http.Handler, path string, body any, want int) {
	t.Helper()
	data, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(data))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != want {
		t.Fatalf("POST %s returned %d, want %d: %s", path, w.Code, want, w.Body.String())
	}
}

func submitTask(t *testing.T, h http.Handler, actorID, action, material string, status int) {
	t.Helper()
	state := readState(t, h, actorID)
	if len(state.Tasks) != 1 {
		t.Fatalf("%s should have one open task, got %+v", actorID, state.Tasks)
	}
	task := state.Tasks[0]
	post(t, h, "/api/decisions", submission{
		RunID: state.RunID, ActorID: actorID, TaskID: task.ID,
		RequestID: task.ID + "/submit", Action: action, Material: material,
	}, status)
}

func wantsActivity(t *testing.T, view stateView, nodeID string, status store.EntryStatus) {
	t.Helper()
	for _, event := range view.Activity {
		if event.NodeID == nodeID && event.Status == status {
			return
		}
	}
	t.Fatalf("missing %s activity %s: %+v", nodeID, status, view.Activity)
}
