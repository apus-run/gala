package workflows

import (
	"context"
	"fmt"
	"time"

	"github.com/apus-run/gala/components/workflows/store"
)

type Filter = store.Filter
type PageRequest = store.PageRequest

// ParseStatus parses a status name for use in workflow queries.
func ParseStatus(name string) (Status, error) {
	status := Status(name)
	switch status {
	case StatusPending, StatusRunning, StatusWaiting, StatusCompleted, StatusFailed, StatusCancelled:
		return status, nil
	default:
		return "", fmt.Errorf("%w: unknown workflow status %q", store.ErrInvalid, name)
	}
}

type RunInfo struct {
	ID          RunID             `json:"id"`
	Definition  DefinitionKey     `json:"definition"`
	Queue       string            `json:"queue"`
	Status      Status            `json:"status"`
	Error       string            `json:"error,omitempty"`
	Attributes  map[string]string `json:"attributes,omitempty"`
	Purged      bool              `json:"purged,omitempty"`
	ContinuedTo RunID             `json:"continued_to,omitempty"`
	CreatedAt   time.Time         `json:"created_at"`
	WakeAt      time.Time         `json:"wake_at,omitzero"`
	FinishedAt  time.Time         `json:"finished_at,omitzero"`
}

type RunPage struct {
	Runs   []RunInfo
	NextID RunID
}

type EntryInfo struct {
	Key        store.OperationKey
	Ordinal    uint64
	Status     store.EntryStatus
	Attempts   int
	Error      string
	WakeAt     time.Time
	StartedAt  time.Time
	FinishedAt time.Time
}

type JournalPage struct {
	Entries   []EntryInfo
	NextAfter uint64
}

func (c *Client) Find(ctx context.Context, id RunID) (RunInfo, bool, error) {
	run, found, err := c.store.Find(ctx, id)
	if err != nil || !found {
		return RunInfo{}, found, err
	}
	return runInfo(run), true, nil
}

func (c *Client) List(ctx context.Context, filter Filter) (RunPage, error) {
	page, err := c.store.List(ctx, filter)
	if err != nil {
		return RunPage{}, err
	}
	result := RunPage{Runs: make([]RunInfo, 0, len(page.Runs)), NextID: page.NextID}
	for _, run := range page.Runs {
		result.Runs = append(result.Runs, runInfo(run))
	}
	return result, nil
}

func (c *Client) Journal(ctx context.Context, id RunID, page PageRequest) (JournalPage, error) {
	journal, err := c.store.Journal(ctx, id, page)
	if err != nil {
		return JournalPage{}, err
	}
	result := JournalPage{Entries: make([]EntryInfo, 0, len(journal.Entries)), NextAfter: journal.NextAfter}
	for _, entry := range journal.Entries {
		result.Entries = append(result.Entries, EntryInfo{
			Key: entry.Key, Ordinal: entry.Ordinal, Status: entry.Status, Attempts: entry.Attempts, Error: entry.Error,
			WakeAt: entry.WakeAt, StartedAt: entry.StartedAt, FinishedAt: entry.FinishedAt,
		})
	}
	return result, nil
}

func runInfo(r store.RunRecord) RunInfo {
	return RunInfo{
		ID: r.ID, Definition: r.Definition, Queue: r.Queue, Status: r.Status, Error: r.Error,
		Attributes: r.Attributes, Purged: r.Purged, ContinuedTo: r.ContinuedTo,
		CreatedAt: r.CreatedAt, WakeAt: r.WakeAt, FinishedAt: r.FinishedAt,
	}
}
