package gormstore

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/apus-run/gala/components/workflows/store"
	"gorm.io/gorm"
)

// DefaultPrefix is the default prefix applied to workflow table names.
const DefaultPrefix = "workflow_"

const (
	defaultRunsTable       = "runs"
	defaultPayloadsTable   = "run_payloads"
	defaultEntriesTable    = "entries"
	defaultAttributesTable = "attributes"
	defaultTokensTable     = "tokens"
	defaultSignalsTable    = "signals"
)

var (
	validPrefix     = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_]{0,24}_$`)
	validIdentifier = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]{0,62}$`)
	validTableName  = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]{0,62}(\.[a-zA-Z_][a-zA-Z0-9_]{0,62})?$`)
)

// TableNames configures the database table names used by Store.
// Any empty field falls back to the corresponding default name derived from the
// store's prefix (DefaultPrefix by default).
type TableNames struct {
	Runs       string
	Payloads   string
	Entries    string
	Attributes string
	Tokens     string
	Signals    string
}

// DefaultTableNames returns the six standard workflow table names for prefix.
func DefaultTableNames(prefix string) TableNames {
	return TableNames{
		Runs:       prefix + defaultRunsTable,
		Payloads:   prefix + defaultPayloadsTable,
		Entries:    prefix + defaultEntriesTable,
		Attributes: prefix + defaultAttributesTable,
		Tokens:     prefix + defaultTokensTable,
		Signals:    prefix + defaultSignalsTable,
	}
}

// All returns the resolved table names in migration order.
func (t TableNames) All() []string {
	return []string{t.Runs, t.Payloads, t.Entries, t.Attributes, t.Tokens, t.Signals}
}

func resolveTables(prefix string, prefixSet bool, schema string, overrides TableNames) (TableNames, error) {
	if !prefixSet {
		prefix = DefaultPrefix
	}
	needsPrefix := prefixSet ||
		overrides.Runs == "" ||
		overrides.Payloads == "" ||
		overrides.Entries == "" ||
		overrides.Attributes == "" ||
		overrides.Tokens == "" ||
		overrides.Signals == ""
	if needsPrefix && !validPrefix.MatchString(prefix) {
		return TableNames{}, fmt.Errorf("%w: workflow table prefix must be a short SQL identifier ending in an underscore", store.ErrInvalid)
	}
	if schema != "" && !validIdentifier.MatchString(schema) {
		return TableNames{}, fmt.Errorf("%w: invalid workflow schema name %q", store.ErrInvalid, schema)
	}

	defaults := DefaultTableNames(prefix)
	resolved := TableNames{
		Runs:       firstNonEmpty(overrides.Runs, defaults.Runs),
		Payloads:   firstNonEmpty(overrides.Payloads, defaults.Payloads),
		Entries:    firstNonEmpty(overrides.Entries, defaults.Entries),
		Attributes: firstNonEmpty(overrides.Attributes, defaults.Attributes),
		Tokens:     firstNonEmpty(overrides.Tokens, defaults.Tokens),
		Signals:    firstNonEmpty(overrides.Signals, defaults.Signals),
	}
	if schema != "" {
		resolved.Runs = qualifyTable(schema, resolved.Runs)
		resolved.Payloads = qualifyTable(schema, resolved.Payloads)
		resolved.Entries = qualifyTable(schema, resolved.Entries)
		resolved.Attributes = qualifyTable(schema, resolved.Attributes)
		resolved.Tokens = qualifyTable(schema, resolved.Tokens)
		resolved.Signals = qualifyTable(schema, resolved.Signals)
	}

	seen := make(map[string]struct{}, 6)
	for _, name := range resolved.All() {
		if !validTableName.MatchString(name) {
			return TableNames{}, fmt.Errorf("%w: invalid workflow table name %q", store.ErrInvalid, name)
		}
		key := strings.ToLower(name)
		if _, dup := seen[key]; dup {
			return TableNames{}, fmt.Errorf("%w: duplicate workflow table name %q", store.ErrInvalid, name)
		}
		seen[key] = struct{}{}
	}
	return resolved, nil
}

func firstNonEmpty(v, fallback string) string {
	if v != "" {
		return v
	}
	return fallback
}

func qualifyTable(schema, table string) string {
	if strings.Contains(table, ".") {
		return table
	}
	return schema + "." + table
}

// TableNames returns the resolved database table names used by this store.
func (s *Store) TableNames() TableNames {
	return s.tables
}

func (s *Store) runs(db *gorm.DB) *gorm.DB       { return db.Table(s.tables.Runs) }
func (s *Store) payloads(db *gorm.DB) *gorm.DB   { return db.Table(s.tables.Payloads) }
func (s *Store) entries(db *gorm.DB) *gorm.DB    { return db.Table(s.tables.Entries) }
func (s *Store) attributes(db *gorm.DB) *gorm.DB { return db.Table(s.tables.Attributes) }
func (s *Store) tokens(db *gorm.DB) *gorm.DB     { return db.Table(s.tables.Tokens) }
func (s *Store) signals(db *gorm.DB) *gorm.DB    { return db.Table(s.tables.Signals) }

type tableModel struct {
	name  string
	model any
}

func (s *Store) tableModels() []tableModel {
	return []tableModel{
		{name: s.tables.Runs, model: &runRow{}},
		{name: s.tables.Payloads, model: &runPayloadRow{}},
		{name: s.tables.Entries, model: &entryRow{}},
		{name: s.tables.Attributes, model: &attributeRow{}},
		{name: s.tables.Tokens, model: &tokenRow{}},
		{name: s.tables.Signals, model: &signalRow{}},
	}
}
