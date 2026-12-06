package query

import (
	"context"
	"fmt"
	"reflect"
	"slices"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/plugin/dbresolver"

	"github.com/apus-run/gala/components/db"
)

// ByID binds scalar IDs to the model's sole declared primary key.
// The caller supplies the error its public API uses for an unsupported key.
func ByID(session *gorm.DB, model any, invalidID error, ids ...any) *gorm.DB {
	row := session.Model(model)
	if err := row.Statement.Parse(model); err != nil {
		row.AddError(err)
		return row
	}
	keys := row.Statement.Schema.PrimaryFields
	if len(keys) != 1 {
		row.AddError(fmt.Errorf("%w: %s requires exactly one primary key column for ID operations", invalidID, row.Statement.Table))
		return row
	}
	column := clause.Column{Table: clause.CurrentTable, Name: keys[0].DBName}
	return WithKey(row, clause.IN{Column: column, Values: ids})
}

// PatchExisting applies a struct patch to a keyed row. A zero affected-row
// count can mean an unchanged row on MySQL. Check on the writer before
// returning the caller's missing-row error. Callback errors pass through.
func PatchExisting[T any](row *gorm.DB, data *T, notFound error) error {
	if row.Error != nil {
		return row.Error
	}
	value := reflect.Indirect(reflect.ValueOf(data))
	if !value.IsValid() || (value.Kind() == reflect.Pointer && value.IsNil()) {
		return gorm.ErrInvalidValue
	}
	row = row.Session(&gorm.Session{})
	result := row.Updates(LimitWrite(data))
	if result.Error != nil || result.RowsAffected != 0 {
		return result.Error
	}
	exists, err := KeyExists[T](row.Clauses(dbresolver.Write))
	if err != nil {
		return err
	}
	if !exists {
		return notFound
	}
	return nil
}

// WriteBatch runs a batch on the model's writer using the caller's session.
func WriteBatch(ctx context.Context, provider db.Provider, session *gorm.DB, model any, fn func(*gorm.DB) error) error {
	stmt := &gorm.Statement{DB: session}
	if err := stmt.Parse(model); err != nil {
		return err
	}
	return WriteTransaction(ctx, provider, session, stmt, fn)
}

// CreateBatch lets the provider track the commit when an insert spans batches.
func CreateBatch[T any](ctx context.Context, provider db.Provider, session *gorm.DB, rows []T) error {
	const batchSize = 100
	_, inTX := session.Statement.ConnPool.(gorm.TxCommitter)
	if len(rows) <= batchSize || session.SkipDefaultTransaction || (inTX && session.DisableNestedTransaction) {
		return session.CreateInBatches(rows, batchSize).Error
	}
	modelType := reflect.TypeFor[T]()
	if modelType.Kind() == reflect.Pointer {
		modelType = modelType.Elem()
	}
	model := reflect.New(modelType).Interface()
	return WriteBatch(ctx, provider, session, model, func(tx *gorm.DB) error {
		for batch := range slices.Chunk(rows, batchSize) {
			if err := tx.CreateInBatches(batch, batchSize).Error; err != nil {
				return err
			}
		}
		return nil
	})
}
