package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/apus-run/gala/components/fileserver"
	"github.com/apus-run/gala/components/workflows"
	"github.com/apus-run/gala/components/workflows/contrib/approval"
	"github.com/apus-run/gala/components/workflows/contrib/gormstore"
	"github.com/apus-run/gala/components/workflows/contrib/humantask"
	"gorm.io/gorm"
)

type reviewRetention struct {
	RoundID        string `gorm:"primaryKey"`
	RunID          workflows.RunID
	FileUntil      time.Time
	AuditUntil     time.Time
	HistoryUntil   time.Time
	FileRemoved    bool
	AuditArchived  bool
	HistoryRemoved bool
}

type reviewAuditEvent struct {
	RoundID  string `gorm:"primaryKey"`
	RunID    workflows.RunID
	TenantID string
	Material string
	Outcome  approval.State
	Revision int64
	ClosedAt time.Time
}

type reviewRetentionObjects interface {
	Remove(context.Context, string) error
	Upload(context.Context, string, io.Reader, ...fileserver.UploadOpt) error
	Read(context.Context, string, ...fileserver.ReadOpt) (io.ReadCloser, error)
}

type reviewRetentionJob struct {
	app     *app
	objects reviewRetentionObjects
}

func newReviewRetentionJob(ctx context.Context, a *app, objects reviewRetentionObjects) (*reviewRetentionJob, error) {
	if err := a.db.WithContext(ctx).AutoMigrate(&reviewRetention{}, &reviewAuditEvent{}); err != nil {
		return nil, err
	}
	return &reviewRetentionJob{app: a, objects: objects}, nil
}

func reviewMaterialObject(roundID string) string { return "review-material/" + roundID }
func reviewAuditObject(roundID string) string    { return "review-audit/" + roundID + ".json" }

// Schedule while the engine can still prove the run is non-retryable. This
// application record then survives engine Prune. Object keys are immutable
// and never reused, even after a successful deletion.
func (j *reviewRetentionJob) schedule(ctx context.Context, roundID string, fileUntil, auditUntil, historyUntil time.Time) error {
	if fileUntil.IsZero() || auditUntil.IsZero() || historyUntil.IsZero() {
		return approval.ErrInvalid
	}
	return gormstore.Transaction(ctx, j.app.db, func(txCtx context.Context, tx *gorm.DB) error {
		if _, err := lockedCase(tx); err != nil {
			return err
		}
		var round struct {
			RunID          workflows.RunID
			OwnerTenantID  string
			SubjectVersion string
			State          approval.State
			Revision       int64
			ClosedAt       *time.Time
		}
		if err := tx.Table("approval_rounds").Where("id = ? AND owner_tenant_id = ?", roundID, owner.TenantID).Take(&round).Error; err != nil {
			return err
		}
		run, found, err := j.app.persistence.WithTx(tx).Find(txCtx, round.RunID)
		if err != nil {
			return err
		}
		if round.ClosedAt == nil || !found || (run.Status != workflows.StatusCompleted && run.Status != workflows.StatusCancelled) {
			return approval.ErrConflict
		}

		plan := reviewRetention{
			RoundID: roundID, RunID: round.RunID,
			FileUntil: fileUntil.UTC(), AuditUntil: auditUntil.UTC(), HistoryUntil: historyUntil.UTC(),
		}
		if err := tx.Create(&plan).Error; err != nil {
			return err
		}
		return tx.Create(&reviewAuditEvent{
			RoundID: roundID, RunID: round.RunID, TenantID: round.OwnerTenantID, Material: round.SubjectVersion,
			Outcome: round.State, Revision: round.Revision, ClosedAt: *round.ClosedAt,
		}).Error
	})
}

// Sweep retries one round's retention plan. Keep its completion markers
// separate so a successful phase is not repeated after a later phase fails.
func (j *reviewRetentionJob) sweep(ctx context.Context, roundID string, now time.Time) error {
	var plan reviewRetention
	db := j.app.db.WithContext(ctx)
	if err := db.Take(&plan, "round_id = ?", roundID).Error; err != nil {
		return err
	}
	now = now.UTC()
	if !plan.FileRemoved && !now.Before(plan.FileUntil) {
		if err := j.objects.Remove(ctx, reviewMaterialObject(roundID)); err != nil {
			return fmt.Errorf("expire review material: %w", err)
		}
		if err := db.Model(&plan).UpdateColumn("file_removed", true).Error; err != nil {
			return err
		}
	}
	if !plan.AuditArchived && !now.Before(plan.AuditUntil) {
		if err := j.archive(ctx, roundID); err != nil {
			return fmt.Errorf("archive review audit: %w", err)
		}
	}
	if !plan.HistoryRemoved && !now.Before(plan.HistoryUntil) {
		if err := j.removeHistory(ctx, roundID); err != nil {
			return fmt.Errorf("expire review history: %w", err)
		}
	}
	return nil
}

func (j *reviewRetentionJob) archive(ctx context.Context, roundID string) error {
	var plan reviewRetention
	var event reviewAuditEvent
	err := gormstore.Transaction(ctx, j.app.db, func(_ context.Context, tx *gorm.DB) error {
		if _, err := lockedCase(tx); err != nil {
			return err
		}
		if err := tx.Take(&plan, "round_id = ?", roundID).Error; err != nil || plan.AuditArchived {
			return err
		}
		return tx.Take(&event, "round_id = ?", roundID).Error
	})
	if err != nil || plan.AuditArchived {
		return err
	}

	payload, err := json.Marshal(event)
	if err != nil {
		return err
	}
	key := reviewAuditObject(roundID)
	err = j.objects.Upload(ctx, key, bytes.NewReader(payload), fileserver.WithIfNotExists(),
		fileserver.WithSize(int64(len(payload))))
	if errors.Is(err, fileserver.ErrConflict) {
		// The earlier PUT may have succeeded without its acknowledgment.
		// A matching immutable archive is enough to finish the SQL move.
		if err := j.verifyArchive(ctx, key, payload); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}

	return gormstore.Transaction(ctx, j.app.db, func(_ context.Context, tx *gorm.DB) error {
		if _, err := lockedCase(tx); err != nil {
			return err
		}
		if err := tx.Delete(&reviewAuditEvent{}, "round_id = ?", roundID).Error; err != nil {
			return err
		}
		return tx.Model(&reviewRetention{}).Where("round_id = ?", roundID).UpdateColumn("audit_archived", true).Error
	})
}

func (j *reviewRetentionJob) verifyArchive(ctx context.Context, key string, payload []byte) error {
	archive, err := j.objects.Read(ctx, key)
	if err != nil {
		return err
	}
	got, err := io.ReadAll(io.LimitReader(archive, int64(len(payload))+1))
	if err := errors.Join(err, archive.Close()); err != nil {
		return err
	}
	if !bytes.Equal(got, payload) {
		return fmt.Errorf("%w: existing review archive differs", approval.ErrConflict)
	}
	return nil
}

func (j *reviewRetentionJob) removeHistory(ctx context.Context, roundID string) error {
	return gormstore.Transaction(ctx, j.app.db, func(_ context.Context, tx *gorm.DB) error {
		if _, err := lockedCase(tx); err != nil {
			return err
		}
		var plan reviewRetention
		if err := tx.Take(&plan, "round_id = ?", roundID).Error; err != nil || plan.HistoryRemoved || !plan.AuditArchived {
			return err
		}
		var taskIDs []string
		if err := tx.Table("approval_assignments").Where("round_id = ?", roundID).Pluck("task_id", &taskIDs).Error; err != nil {
			return err
		}
		var terminal int64
		if err := tx.Table("workflow_tasks").Where("id IN ? AND run_id = ? AND status IN ?",
			taskIDs, plan.RunID, []humantask.Status{humantask.Submitted, humantask.Closed}).Count(&terminal).Error; err != nil {
			return err
		}
		if len(taskIDs) == 0 || terminal != int64(len(taskIDs)) {
			return approval.ErrConflict
		}

		if err := tx.Delete(&grant{}, "round_id = ?", roundID).Error; err != nil {
			return err
		}
		for _, table := range []string{"approval_commands", "approval_assignments"} {
			if err := tx.Table(table).Where("round_id = ?", roundID).Delete(map[string]any{}).Error; err != nil {
				return err
			}
		}
		if err := tx.Table("workflow_decisions").Where("task_id IN ?", taskIDs).Delete(map[string]any{}).Error; err != nil {
			return err
		}
		if err := tx.Table("workflow_tasks").Where("id IN ? AND run_id = ?", taskIDs, plan.RunID).Delete(map[string]any{}).Error; err != nil {
			return err
		}
		deleted := tx.Table("approval_rounds").Where("id = ? AND run_id = ? AND closed_at IS NOT NULL", roundID, plan.RunID).
			Delete(map[string]any{})
		if deleted.Error != nil {
			return deleted.Error
		}
		if deleted.RowsAffected != 1 {
			return approval.ErrConflict
		}
		return tx.Model(&plan).UpdateColumn("history_removed", true).Error
	})
}
