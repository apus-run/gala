package main

import (
	_ "embed"
	"html/template"
	"io"

	"github.com/apus-run/gala/components/workflows/contrib/flowgraph"
	"github.com/apus-run/gala/components/workflows/store"
)

//go:embed view.html
var viewSource string
var reviewView = template.Must(template.New("review").Parse(viewSource))

type nodeView struct {
	ID, Label          string
	X, Y               int
	Waiting, Completed int
}

type graphView struct {
	Label  string
	Status string
	Nodes  []nodeView
	Edges  []flowgraph.Edge
}

func writeHTML(w io.Writer, result report) error {
	// The demo supplies layout coordinates. The graph model is layout neutral.
	positions := map[string][2]int{"start": {130, 18}, "panel": {130, 102}, "revision": {345, 102}, "end": {130, 186}}
	views := make([]graphView, 0, len(result.Snapshots))
	for _, snapshot := range result.Snapshots {
		view := graphView{Label: snapshot.Label, Status: string(snapshot.View.Status), Edges: result.Diagram.Edges}
		for _, n := range result.Diagram.Nodes {
			at := positions[n.ID]
			node := nodeView{ID: n.ID, Label: n.Label, X: at[0], Y: at[1]}
			for _, entry := range snapshot.View.Activity {
				if entry.NodeID != n.ID {
					continue
				}
				switch entry.Status {
				case store.EntryWaiting:
					node.Waiting++
				case store.EntryComplete:
					node.Completed++
				}
			}
			view.Nodes = append(view.Nodes, node)
		}
		views = append(views, view)
	}
	return reviewView.Execute(w, struct {
		Result string
		Graphs []graphView
	}{result.Result, views})
}
