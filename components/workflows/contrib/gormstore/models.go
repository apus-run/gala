package gormstore

import (
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"github.com/apus-run/gala/components/workflows/internal/identifier"
	"github.com/apus-run/gala/components/workflows/store"
)

// runRow holds the hot scheduling, lease, and lifecycle columns for a run.
// Cold, potentially large payloads live in runPayloadRow so frequent lease
// renewals and due scans avoid reading or rewriting BLOB/TEXT columns.
type runRow struct {
	ID              store.RunID `gorm:"primaryKey;size:36"`
	DefinitionName  string      `gorm:"type:text"`
	NameHash        string      `gorm:"size:64;index"`
	Version         uint32
	DefinitionHash  string       `gorm:"size:64;index"`
	Queue           string       `gorm:"type:text"`
	QueueHash       string       `gorm:"size:64;index"`
	Status          store.Status `gorm:"size:16;index:,composite:wake,priority:1;index:,composite:lease,priority:1"`
	CodecID         string       `gorm:"type:text"`
	UniqueValue     string       `gorm:"type:text"`
	UniqueHash      *string      `gorm:"size:64;uniqueIndex"`
	KeepAfterFinish bool
	PurgeData       bool
	Purged          bool
	ContinuedTo     store.RunID `gorm:"size:36"`
	CreatedAt       timestamp   `gorm:"type:char(30);autoCreateTime:false"`
	WakeAt          *timestamp  `gorm:"type:char(30);index:,composite:wake,priority:2"`
	RetryAt         *timestamp  `gorm:"type:char(30)"`
	FinishedAt      *timestamp  `gorm:"type:char(30);index"`
	LeaseToken      string      `gorm:"size:64"`
	LeaseEpoch      uint64
	LeaseExpiresAt  *timestamp `gorm:"type:char(30);index:,composite:lease,priority:2"`
}

// runPayloadRow stores cold per-run payload data separately from runRow.
type runPayloadRow struct {
	RunID    store.RunID `gorm:"primaryKey;size:36"`
	Input    []byte
	Output   []byte
	Failure  string `gorm:"type:text"`
	Metadata []byte
	Claims   []byte
}

type entryRow struct {
	Ordinal    uint64              `gorm:"primaryKey;autoIncrement"`
	RunID      store.RunID         `gorm:"size:36;uniqueIndex:,composite:operation,priority:1;index"`
	KeyHash    string              `gorm:"size:64;uniqueIndex:,composite:operation,priority:2"`
	Path       string              `gorm:"type:text"`
	Kind       store.OperationKind `gorm:"size:16"`
	Name       string              `gorm:"type:text"`
	Status     store.EntryStatus   `gorm:"size:16"`
	Attempts   int
	Output     []byte
	Failure    string              `gorm:"type:text"`
	WakeAt     *timestamp          `gorm:"type:char(30)"`
	StartedAt  timestamp           `gorm:"type:char(30)"`
	FinishedAt *timestamp          `gorm:"type:char(30)"`
	Token      string              `gorm:"type:text"`
	ReaderPath string              `gorm:"type:text"`
	ReaderKind store.OperationKind `gorm:"size:16"`
	ReaderName string              `gorm:"type:text"`
	Sequence   uint64
}

type attributeRow struct {
	RunID     store.RunID `gorm:"size:36;primaryKey;index:,composite:lookup,priority:3"`
	NameHash  string      `gorm:"size:64;primaryKey;index:,composite:lookup,priority:1"`
	Name      string      `gorm:"type:text"`
	Value     string      `gorm:"type:text"`
	ValueHash string      `gorm:"size:64;index:,composite:lookup,priority:2"`
}

type tokenRow struct {
	Hash     string      `gorm:"size:64;primaryKey"`
	Token    string      `gorm:"type:text"`
	RunID    store.RunID `gorm:"size:36;index:,composite:ready,priority:1;index:,composite:due,priority:2"`
	Reader   string      `gorm:"size:64"`
	WaitKey  string      `gorm:"size:64"`
	Sequence uint64
	Deadline *timestamp `gorm:"type:char(30)"`
	Ready    bool       `gorm:"index:,composite:ready,priority:2;index:,composite:due,priority:1"`
}

type signalRow struct {
	RunID      store.RunID `gorm:"size:36;primaryKey;uniqueIndex:,composite:fifo,priority:1"`
	TokenHash  string      `gorm:"size:64;primaryKey;uniqueIndex:,composite:fifo,priority:2"`
	MessageID  string      `gorm:"size:64;primaryKey"`
	Sequence   uint64      `gorm:"uniqueIndex:,composite:fifo,priority:3"`
	Payload    []byte
	ReceivedAt timestamp `gorm:"type:char(30)"`
}

func definitionHash(k store.DefinitionKey) string {
	return identifier.Hash(k.Name, strconv.FormatUint(uint64(k.Version), 10))
}

func uniqueHash(name, key string) *string {
	if key == "" {
		return nil
	}
	hash := identifier.Hash(name, key)
	return &hash
}

// Fixed-width UTC timestamps sort chronologically across the supported
// dialects and retain nanosecond ordering when the database clock type cannot.
const timestampLayout = "2006-01-02T15:04:05.000000000Z"

type timestamp struct{ time.Time }

func (ts timestamp) Value() (driver.Value, error) {
	if year := ts.UTC().Year(); year < 0 || year > 9999 {
		return nil, fmt.Errorf("workflows: timestamp year %d is outside the supported range", year)
	}
	return ts.UTC().Format(timestampLayout), nil
}

func (ts *timestamp) Scan(value any) error {
	var encoded string
	switch value := value.(type) {
	case string:
		encoded = value
	case []byte:
		encoded = string(value)
	default:
		return fmt.Errorf("workflows: invalid timestamp column value %T", value)
	}
	parsed, err := time.Parse(timestampLayout, encoded)
	if err != nil {
		return err
	}
	ts.Time = parsed
	return nil
}

func nullable(at time.Time) *timestamp {
	if at.IsZero() {
		return nil
	}
	return &timestamp{at}
}

func fromTime(at *timestamp) time.Time {
	if at == nil {
		return time.Time{}
	}
	return at.UTC()
}

func newRun(req store.CreateRequest) (runRow, runPayloadRow, error) {
	metadata, err := json.Marshal(req.Metadata)
	if err != nil {
		return runRow{}, runPayloadRow{}, err
	}
	claims, err := json.Marshal(req.Tokens)
	if err != nil {
		return runRow{}, runPayloadRow{}, err
	}
	row := runRow{
		ID: req.RunID, DefinitionName: req.Definition.Name, Version: req.Definition.Version,
		NameHash: identifier.Hash(req.Definition.Name), DefinitionHash: definitionHash(req.Definition),
		Queue: req.Queue, QueueHash: identifier.Hash(req.Queue), Status: store.StatusPending, CodecID: req.CodecID,
		UniqueValue: req.Unique.Value, UniqueHash: uniqueHash(req.Definition.Name, req.Unique.Value),
		PurgeData: req.PurgeData, KeepAfterFinish: req.Unique.KeepAfterFinish,
		CreatedAt: timestamp{req.CreatedAt}, WakeAt: nullable(req.WakeAt),
	}
	payload := runPayloadRow{
		RunID: req.RunID, Input: req.Input, Metadata: metadata, Claims: claims,
	}
	return row, payload, nil
}

func (r runRow) definition() store.DefinitionKey {
	return store.DefinitionKey{Name: r.DefinitionName, Version: r.Version}
}

func (r runRow) target() store.DueRun {
	return store.DueRun{ID: r.ID, Definition: r.definition(), Queue: r.Queue, WakeAt: fromTime(r.WakeAt)}
}

func (r runRow) lease() store.Lease {
	return store.Lease{RunID: r.ID, Token: r.LeaseToken, Epoch: r.LeaseEpoch, ExpiresAt: fromTime(r.LeaseExpiresAt)}
}

func (r runRow) record(payload *runPayloadRow) (store.RunRecord, error) {
	record := store.RunRecord{
		ID: r.ID, Definition: r.definition(), Queue: r.Queue, Status: r.Status, CodecID: r.CodecID,
		Unique:    store.UniqueKey{Value: r.UniqueValue, KeepAfterFinish: r.KeepAfterFinish},
		PurgeData: r.PurgeData, Purged: r.Purged, ContinuedTo: r.ContinuedTo,
		CreatedAt: r.CreatedAt.UTC(), WakeAt: fromTime(r.WakeAt), RetryAt: fromTime(r.RetryAt),
		FinishedAt: fromTime(r.FinishedAt),
	}
	if payload != nil {
		record.Input = payload.Input
		record.Output = payload.Output
		record.Error = payload.Failure
		if len(payload.Metadata) > 0 {
			if err := json.Unmarshal(payload.Metadata, &record.Metadata); err != nil {
				return store.RunRecord{}, err
			}
		}
	}
	return record, nil
}

func entryModel(id store.RunID, entry store.Entry) entryRow {
	return entryRow{
		RunID: id, KeyHash: identifier.Hash(entry.Key.String()), Path: entry.Key.Path, Kind: entry.Key.Kind,
		Name: entry.Key.ID, Status: entry.Status, Attempts: entry.Attempts, Output: entry.Output,
		Failure: entry.Error, WakeAt: nullable(entry.WakeAt), StartedAt: timestamp{entry.StartedAt},
		FinishedAt: nullable(entry.FinishedAt), Token: entry.Token, ReaderPath: entry.Reader.Path,
		ReaderKind: entry.Reader.Kind, ReaderName: entry.Reader.ID, Sequence: entry.Sequence,
	}
}

func (r entryRow) entry() store.Entry {
	return store.Entry{
		Key: store.OperationKey{Path: r.Path, Kind: r.Kind, ID: r.Name}, Ordinal: r.Ordinal,
		Status: r.Status, Attempts: r.Attempts, Output: r.Output, Error: r.Failure,
		WakeAt: fromTime(r.WakeAt), StartedAt: r.StartedAt.UTC(), FinishedAt: fromTime(r.FinishedAt),
		Token: r.Token, Reader: store.OperationKey{Path: r.ReaderPath, Kind: r.ReaderKind, ID: r.ReaderName},
		Sequence: r.Sequence,
	}
}

func (r tokenRow) wait() store.WaitRecord {
	return store.WaitRecord{RunID: r.RunID, Token: r.Token, Sequence: r.Sequence, Deadline: fromTime(r.Deadline)}
}

func newAttribute(id store.RunID, name, value string) attributeRow {
	return attributeRow{
		RunID: id, NameHash: identifier.Hash(name), Name: name, Value: value, ValueHash: identifier.Hash(value),
	}
}
