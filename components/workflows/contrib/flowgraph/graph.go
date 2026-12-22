// Package flowgraph describes workflow diagrams and maps journal entries onto
// their nodes. A diagram is authored separately from its executable handler.
package flowgraph

import (
	"fmt"
	"slices"
	"strings"

	"github.com/apus-run/gala/components/workflows"
	"github.com/apus-run/gala/components/workflows/store"
)

type Kind string

const (
	Start    Kind = "start"
	End      Kind = "end"
	Step     Kind = "step"
	Human    Kind = "human"
	Wait     Kind = "wait"
	Decision Kind = "decision"
	Parallel Kind = "parallel"
	Merge    Kind = "merge"
)

// Definition ties a diagram to one registered workflow version. Node IDs are
// diagram identities and can differ from durable operation IDs.
type Definition struct {
	Key   workflows.DefinitionKey `json:"definition"`
	Nodes []Node                  `json:"nodes"`
	Edges []Edge                  `json:"edges"`
}

type Node struct {
	ID         string      `json:"id"`
	Label      string      `json:"label"`
	Kind       Kind        `json:"kind"`
	Operations []Operation `json:"operations,omitempty"`
}

type Edge struct {
	ID    string `json:"id"`
	From  string `json:"from"`
	To    string `json:"to"`
	Label string `json:"label,omitempty"`
}

// Operation matches an exact journal key. With AnyPath enabled, Path must be
// empty and all scopes with the same kind and ID map to this node.
type Operation struct {
	Kind    store.OperationKind `json:"kind"`
	ID      string              `json:"id"`
	Path    string              `json:"path,omitempty"`
	AnyPath bool                `json:"any_path,omitempty"`
}

type operationName struct {
	kind store.OperationKind
	id   string
}

// Graph is a validated diagram, safe for concurrent projection.
type Graph struct {
	definition Definition
	exact      map[store.OperationKey]string
	anyPath    map[operationName]string
}

// New validates graph structure and compiles its journal bindings. Cycles are
// allowed, but every node must be reachable from the start and able to reach
// an end.
func New(def Definition) (*Graph, error) {
	if !def.Key.Valid() {
		return nil, fmt.Errorf("flowgraph: a versioned definition is required")
	}
	graph := &Graph{
		definition: cloneDefinition(def),
		exact:      make(map[store.OperationKey]string),
		anyPath:    make(map[operationName]string),
	}
	nodes := make(map[string]Kind, len(def.Nodes))
	exactNames := make(map[operationName]bool)
	var start string
	var ends []string
	for _, node := range def.Nodes {
		if !validID(node.ID) || !validKind(node.Kind) {
			return nil, fmt.Errorf("flowgraph: invalid node %q of kind %q", node.ID, node.Kind)
		}
		if _, exists := nodes[node.ID]; exists {
			return nil, fmt.Errorf("flowgraph: duplicate node %q", node.ID)
		}
		nodes[node.ID] = node.Kind
		switch node.Kind {
		case Start:
			if start != "" {
				return nil, fmt.Errorf("flowgraph: exactly one start node is required")
			}
			start = node.ID
		case End:
			ends = append(ends, node.ID)
		}
		for _, op := range node.Operations {
			if op.ID == "" || !validOperationKind(op.Kind) || (op.AnyPath && op.Path != "") {
				return nil, fmt.Errorf("flowgraph: invalid operation binding on node %q", node.ID)
			}
			name := operationName{op.Kind, op.ID}
			key := store.OperationKey{Path: op.Path, Kind: op.Kind, ID: op.ID}
			if graph.anyPath[name] != "" || graph.exact[key] != "" || (op.AnyPath && exactNames[name]) {
				return nil, fmt.Errorf("flowgraph: overlapping operation binding %s on node %q", key, node.ID)
			}
			if op.AnyPath {
				graph.anyPath[name] = node.ID
			} else {
				graph.exact[key] = node.ID
				exactNames[name] = true
			}
		}
	}
	if start == "" || len(ends) == 0 {
		return nil, fmt.Errorf("flowgraph: a start and at least one end node are required")
	}

	forward := make(map[string][]string)
	reverse := make(map[string][]string)
	edgeIDs := make(map[string]bool, len(def.Edges))
	for _, edge := range def.Edges {
		if !validID(edge.ID) || edgeIDs[edge.ID] {
			return nil, fmt.Errorf("flowgraph: missing or duplicate edge ID %q", edge.ID)
		}
		edgeIDs[edge.ID] = true
		if nodes[edge.From] == "" || nodes[edge.To] == "" {
			return nil, fmt.Errorf("flowgraph: edge %q references an unknown node", edge.ID)
		}
		if nodes[edge.From] == End || nodes[edge.To] == Start {
			return nil, fmt.Errorf("flowgraph: edge %q leaves an end or enters the start", edge.ID)
		}
		forward[edge.From] = append(forward[edge.From], edge.To)
		reverse[edge.To] = append(reverse[edge.To], edge.From)
	}
	fromStart, toEnd := reachable(forward, []string{start}), reachable(reverse, ends)
	for _, node := range def.Nodes {
		if !fromStart[node.ID] || !toEnd[node.ID] {
			return nil, fmt.Errorf("flowgraph: node %q must lie on a route from start to end", node.ID)
		}
	}
	return graph, nil
}

// Definition returns a copy suitable for serving as JSON.
func (g *Graph) Definition() Definition { return cloneDefinition(g.definition) }

func cloneDefinition(def Definition) Definition {
	def.Nodes = slices.Clone(def.Nodes)
	for i := range def.Nodes {
		def.Nodes[i].Operations = slices.Clone(def.Nodes[i].Operations)
	}
	def.Edges = slices.Clone(def.Edges)
	return def
}

func validID(id string) bool { return id != "" && strings.TrimSpace(id) == id }

func validKind(kind Kind) bool {
	switch kind {
	case Start, End, Step, Human, Wait, Decision, Parallel, Merge:
		return true
	default:
		return false
	}
}

func validOperationKind(kind store.OperationKind) bool {
	switch kind {
	case store.OperationStep, store.OperationSleep, store.OperationClock, store.OperationID,
		store.OperationWait, store.OperationInbox, store.OperationParallel:
		return true
	default:
		return false
	}
}

func reachable(edges map[string][]string, roots []string) map[string]bool {
	seen := make(map[string]bool)
	queue := slices.Clone(roots)
	for _, root := range roots {
		seen[root] = true
	}
	for i := 0; i < len(queue); i++ {
		for _, next := range edges[queue[i]] {
			if !seen[next] {
				seen[next] = true
				queue = append(queue, next)
			}
		}
	}
	return seen
}
