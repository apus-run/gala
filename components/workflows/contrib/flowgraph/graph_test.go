package flowgraph_test

import (
	"testing"

	"github.com/apus-run/gala/components/workflows"
	"github.com/apus-run/gala/components/workflows/contrib/flowgraph"
	"github.com/apus-run/gala/components/workflows/memory"
	"github.com/apus-run/gala/components/workflows/store"
)

func TestDiagramValidation(t *testing.T) {
	diagram := func() flowgraph.Definition {
		return flowgraph.Definition{
			Key: workflows.DefinitionKey{Name: "review", Version: 1},
			Nodes: []flowgraph.Node{
				{ID: "start", Kind: flowgraph.Start},
				{ID: "review", Kind: flowgraph.Human, Operations: []flowgraph.Operation{{ID: "vote", Kind: store.OperationWait, AnyPath: true}}},
				{ID: "end", Kind: flowgraph.End},
			},
			Edges: []flowgraph.Edge{
				{ID: "submit", From: "start", To: "review"},
				{ID: "revise", From: "review", To: "review"},
				{ID: "approve", From: "review", To: "end"},
			},
		}
	}
	if _, err := flowgraph.New(diagram()); err != nil {
		t.Fatalf("loop with an exit: %v", err)
	}
	tests := []struct {
		name   string
		change func(*flowgraph.Definition)
	}{
		{"dangling edge", func(d *flowgraph.Definition) { d.Edges[2].To = "missing" }},
		{"loop without an exit", func(d *flowgraph.Definition) { d.Edges[2].From = "start" }},
		{"unreachable node", func(d *flowgraph.Definition) {
			d.Nodes = append(d.Nodes, flowgraph.Node{ID: "island", Kind: flowgraph.Decision})
		}},
		{"overlapping bindings", func(d *flowgraph.Definition) {
			d.Nodes[2].Operations = []flowgraph.Operation{{Kind: store.OperationWait, ID: "vote", Path: "/example"}}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := diagram()
			tt.change(&d)
			if _, err := flowgraph.New(d); err == nil {
				t.Fatal("invalid graph accepted")
			}
		})
	}
}

func TestProjectWorkflowJournal(t *testing.T) {
	ctx := t.Context()
	ref := workflows.NewRef[string, bool](workflows.DefinitionKey{Name: "review", Version: 1})
	token := workflows.Token[bool]("review/test/decision")
	graph, err := flowgraph.New(flowgraph.Definition{
		Key: ref.Key(),
		Nodes: []flowgraph.Node{
			{ID: "start", Kind: flowgraph.Start},
			{ID: "review", Kind: flowgraph.Human, Operations: []flowgraph.Operation{{Kind: store.OperationWait, ID: "vote", AnyPath: true}}},
			{ID: "end", Kind: flowgraph.End},
		},
		Edges: []flowgraph.Edge{
			{ID: "submit", From: "start", To: "review"},
			{ID: "finish", From: "review", To: "end"},
		},
	})
	check(t, err)
	client, err := workflows.NewClient(memory.New())
	check(t, err)
	worker, err := client.NewWorker(ref.Bind(func(run *workflows.Run, _ string) (bool, error) {
		first, err := run.Scope("first").WaitFor("vote", token)
		if err != nil || !first {
			return first, err
		}
		return run.Scope("second").WaitFor("vote", token)
	}))
	check(t, err)
	handle, err := client.Start(ctx, ref, "request")
	check(t, err)
	id := handle.ID()

	page := func(after uint64) flowgraph.Projection {
		t.Helper()
		run, found, err := client.Find(ctx, id)
		check(t, err)
		if !found {
			t.Fatal("run not found")
		}
		journal, err := client.Journal(ctx, id, workflows.PageRequest{After: after, Limit: 1})
		check(t, err)
		view, err := graph.Project(run, journal)
		check(t, err)
		return view
	}
	advance := func() {
		t.Helper()
		_, err := worker.Advance(ctx, id)
		check(t, err)
	}
	send := func(messageID string) {
		t.Helper()
		result, err := client.Signal(ctx, workflows.Signal[bool]{RunID: id, Token: token, MessageID: messageID, Value: true})
		check(t, err)
		if result.Kind != workflows.SignalStored {
			t.Fatalf("signal result = %v, want stored", result.Kind)
		}
	}

	advance()
	waiting := page(0)
	if waiting.Status != workflows.StatusWaiting || len(waiting.Activity) != 1 ||
		waiting.Activity[0].NodeID != "review" || waiting.Activity[0].Status != store.EntryWaiting {
		t.Fatalf("initial projection = %+v", waiting)
	}
	send("message-1")
	advance()
	first := page(0)
	if len(first.Activity) != 1 || first.Activity[0].Status != store.EntryComplete || first.NextAfter == 0 ||
		first.Activity[0].Ordinal != waiting.Activity[0].Ordinal {
		t.Fatalf("first page after completion = %+v", first)
	}
	second := page(first.NextAfter)
	if len(second.Activity) != 1 || second.Activity[0].Path == first.Activity[0].Path ||
		second.Activity[0].NodeID != "review" || second.Activity[0].Status != store.EntryWaiting {
		t.Fatalf("second occurrence = %+v", second)
	}
	send("message-2")
	advance()
	completed := page(first.NextAfter)
	if completed.Status != workflows.StatusCompleted || len(completed.Activity) != 1 || completed.Activity[0].Status != store.EntryComplete {
		t.Fatalf("completed projection = %+v", completed)
	}

	run, _, err := client.Find(ctx, id)
	check(t, err)
	run.Definition.Version++
	if _, err := graph.Project(run, workflows.JournalPage{}); err == nil {
		t.Fatal("run with another definition version was accepted")
	}
}

func TestUnmappedJournalPagePreservesCursor(t *testing.T) {
	ref := workflows.DefinitionKey{Name: "manual", Version: 1}
	graph, err := flowgraph.New(flowgraph.Definition{
		Key:   ref,
		Nodes: []flowgraph.Node{{ID: "start", Kind: flowgraph.Start}, {ID: "end", Kind: flowgraph.End}},
		Edges: []flowgraph.Edge{{ID: "finish", From: "start", To: "end"}},
	})
	check(t, err)
	got, err := graph.Project(workflows.RunInfo{Definition: ref}, workflows.JournalPage{
		NextAfter: 5,
		Entries:   []workflows.EntryInfo{{Key: store.OperationKey{Kind: store.OperationStep, ID: "private"}, Ordinal: 5}},
	})
	check(t, err)
	if len(got.Activity) != 0 || got.NextAfter != 5 {
		t.Fatalf("projection of an unbound page = %+v", got)
	}
}

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
