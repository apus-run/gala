package db

import (
	"context"
	"errors"
	"strings"

	"gorm.io/gorm/clause"
)

// Once commits the inbox marker and fn's writes through the same provider
// together. Include the authenticated sender, tenant and consumer in source.
func (s *Store) Once(ctx context.Context, source, id string, fn func(context.Context) error) error {
	if strings.TrimSpace(source) == "" || id == "" || fn == nil {
		return errors.New("webhooks: source, message ID and callback required")
	}
	return s.Transaction(ctx, func(ctx context.Context) error {
		tx := s.db.DB(ctx)
		now, err := s.now(tx)
		if err != nil {
			return err
		}
		res := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&inboxRow{Source: source, MessageID: id, CreatedNS: now.UnixNano()})
		if res.Error != nil || res.RowsAffected == 0 {
			return res.Error
		}
		return fn(ctx)
	})
}

// CheckReceiverContext rejects an HTTP acknowledgment inside a transaction.
// Direct callers of Once can still coordinate their own outer commit.
func (s *Store) CheckReceiverContext(ctx context.Context) error {
	return s.requireIndependent(ctx)
}
