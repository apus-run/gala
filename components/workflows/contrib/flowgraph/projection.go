package flowgraph

import (
	"fmt"
	"time"

	"github.com/apus-run/gala/components/workflows"
	"github.com/apus-run/gala/components/workflows/store"
)

// Projection reports observed node activity in one journal page.
type Projection struct {
	RunID      workflows.RunID         `json:"run_id"`
	Definition workflows.DefinitionKey `json:"definition"`
	Status     workflows.Status        `json:"status"`
	Activity   []Activity              `json:"activity"`
	NextAfter  uint64                  `json:"next_after,omitempty"`
}

type Activity struct {
	NodeID     string              `json:"node_id"`
	Path       string              `json:"path,omitempty"`
	Kind       store.OperationKind `json:"kind"`
	Operation  string              `json:"operation"`
	Ordinal    uint64              `json:"ordinal"`
	Status     store.EntryStatus   `json:"status"`
	Attempts   int                 `json:"attempts"`
	WakeAt     time.Time           `json:"wake_at,omitzero"`
	StartedAt  time.Time           `json:"started_at,omitzero"`
	FinishedAt time.Time           `json:"finished_at,omitzero"`
}

// Project overlays one journal page from run onto the graph. Activity stays
// in journal order and preserves separate occurrences in different scopes.
// Entries with no binding are omitted. A missing activity means the operation
// was not observed in this page. Edge traversal is not inferred.
func (g *Graph) Project(run workflows.RunInfo, page workflows.JournalPage) (Projection, error) {
	if run.Definition != g.definition.Key {
		return Projection{}, fmt.Errorf("flowgraph: run definition %s does not match graph %s", run.Definition, g.definition.Key)
	}
	result := Projection{
		RunID: run.ID, Definition: run.Definition, Status: run.Status,
		Activity: make([]Activity, 0), NextAfter: page.NextAfter,
	}
	for _, entry := range page.Entries {
		nodeID := g.exact[entry.Key]
		if nodeID == "" {
			nodeID = g.anyPath[operationName{entry.Key.Kind, entry.Key.ID}]
		}
		if nodeID == "" {
			continue
		}
		result.Activity = append(result.Activity, Activity{
			NodeID: nodeID, Path: entry.Key.Path, Kind: entry.Key.Kind, Operation: entry.Key.ID,
			Ordinal: entry.Ordinal, Status: entry.Status, Attempts: entry.Attempts,
			WakeAt: entry.WakeAt, StartedAt: entry.StartedAt, FinishedAt: entry.FinishedAt,
		})
	}
	return result, nil
}
