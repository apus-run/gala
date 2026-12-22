package approval

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/apus-run/gala/components/workflows/contrib/gormstore"
	"github.com/apus-run/gala/components/workflows/contrib/humantask"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	seatActive = "active"
	seatVoted  = "voted"
	seatClosed = "closed"
)

func canonicalOpen(actor Actor, req OpenRequest) (OpenRequest, error) {
	if !actor.valid() || !validID(req.RequestID, 191) || !validID(req.OwnerTenantID, 128) ||
		!validID(string(req.RunID), 36) || !validID(req.NodeKey, 191) || req.RoundNo <= 0 ||
		!validID(req.SubjectRef, 1024) || !validID(req.SubjectVersion, 191) || len(req.Seats) == 0 {
		return OpenRequest{}, ErrInvalid
	}
	if actor.TenantID != req.OwnerTenantID {
		return OpenRequest{}, ErrForbidden
	}
	n := len(req.Seats)
	switch req.Mode {
	case All:
		if req.Required != 0 && req.Required != n {
			return OpenRequest{}, ErrInvalid
		}
		req.Required = n
	case Any:
		if req.Required != 0 && req.Required != 1 {
			return OpenRequest{}, ErrInvalid
		}
		req.Required = 1
	case Quorum:
		if req.Required < 1 || req.Required > n {
			return OpenRequest{}, ErrInvalid
		}
	default:
		return OpenRequest{}, ErrInvalid
	}
	if req.Finish == "" {
		req.Finish = Early
		if req.Mode == All {
			req.Finish = CollectAll
		}
	}
	if req.Finish != Early && req.Finish != CollectAll {
		return OpenRequest{}, ErrInvalid
	}
	req.Deadline = req.Deadline.UTC().Truncate(time.Microsecond)
	req.Seats = slices.Clone(req.Seats)
	slices.SortFunc(req.Seats, func(a, b Seat) int { return cmp.Compare(a.Key, b.Key) })
	users := make(map[string]bool, n)
	for i, seat := range req.Seats {
		if !validID(seat.Key, 96) || !seat.Actor.valid() || users[seat.Actor.UserID] ||
			(i > 0 && req.Seats[i-1].Key == seat.Key) {
			return OpenRequest{}, fmt.Errorf("%w: duplicate or invalid seat", ErrInvalid)
		}
		users[seat.Actor.UserID] = true
	}
	return req, nil
}

type command struct {
	id, kind, actorRef, fingerprint string
}

func newCommand(id, kind string, actor Actor, req any) (command, error) {
	encoded, err := json.Marshal([]any{kind, actor, req})
	if err != nil {
		return command{}, fmt.Errorf("%w: encode command", ErrInvalid)
	}
	return command{id: id, kind: kind, actorRef: actorRef(actor), fingerprint: fmt.Sprintf("%x", sha256.Sum256(encoded))}, nil
}

func actorRef(actor Actor) string {
	encoded, _ := json.Marshal(actor)
	return fmt.Sprintf("%x", sha256.Sum256(encoded))
}

func (c command) replay(tx *gorm.DB, tenant string) (Receipt, bool, error) {
	var row commandRow
	err := tx.Where("owner_tenant_id = ? AND request_id = ?", tenant, c.id).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return Receipt{}, false, nil
	}
	if err != nil {
		return Receipt{}, false, err
	}
	if row.Kind != c.kind || row.ActorRef != c.actorRef || row.Fingerprint != c.fingerprint {
		return Receipt{}, true, ErrConflict
	}
	var receipt Receipt
	if err := json.Unmarshal([]byte(row.Receipt), &receipt); err != nil {
		return Receipt{}, true, err
	}
	return receipt, true, nil
}

func (c command) save(tx *gorm.DB, tenant string, receipt Receipt, now time.Time) error {
	encoded, err := json.Marshal(receipt)
	if err != nil {
		return err
	}
	insert := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&commandRow{
		OwnerTenantID: tenant, RequestID: c.id, Kind: c.kind, ActorRef: c.actorRef,
		Fingerprint: c.fingerprint, RoundID: receipt.RoundID, Revision: receipt.Revision,
		Receipt: string(encoded), CreatedAt: now,
	})
	if insert.Error != nil {
		return insert.Error
	}
	if insert.RowsAffected != 1 {
		return ErrConflict
	}
	return nil
}

// finishCommand rechecks a concurrent command-ID conflict after rolling back
// writes from the losing transaction. The original receipt wins.
func (s *Service) finishCommand(ctx context.Context, tenant string, c command, receipt Receipt, err error) (Receipt, error) {
	if errors.Is(err, ErrConflict) && tenant != "" {
		original, ok, lookupErr := c.replay(s.db.WithContext(ctx), tenant)
		if lookupErr != nil {
			return Receipt{}, lookupErr
		}
		if ok {
			return original, nil
		}
	}
	if err != nil {
		return Receipt{}, err
	}
	return receipt, nil
}

func (s *Service) Open(ctx context.Context, actor Actor, input OpenRequest) (Receipt, error) {
	req, err := canonicalOpen(actor, input)
	if err != nil {
		return Receipt{}, err
	}
	c, err := newCommand(req.RequestID, "open", actor, req)
	if err != nil {
		return Receipt{}, err
	}
	var receipt Receipt
	err = gormstore.Transaction(ctx, s.db, func(txCtx context.Context, tx *gorm.DB) error {
		if previous, found, err := c.replay(tx, req.OwnerTenantID); found || err != nil {
			receipt = previous
			return err
		}
		if err := validateRoundSequence(tx, req); err != nil {
			return err
		}
		now := s.now()
		round := roundRow{
			ID: rand.Text(), OwnerTenantID: req.OwnerTenantID, RunID: req.RunID, NodeKey: req.NodeKey,
			RoundNo: req.RoundNo, SubjectRef: req.SubjectRef, SubjectVersion: req.SubjectVersion,
			Mode: req.Mode, Required: req.Required, FinishPolicy: req.Finish, State: OpenState,
			Revision: 1, CreatedAt: now,
		}
		if !req.Deadline.IsZero() {
			if !req.Deadline.After(now) {
				return ErrExpired
			}
			round.DeadlineAt = &req.Deadline
		}
		insert := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&round)
		if insert.Error != nil {
			return insert.Error
		}
		if insert.RowsAffected != 1 {
			return ErrConflict
		}
		tasks, err := s.taskService(tx)
		if err != nil {
			return err
		}
		receipt = round.receipt()
		receipt.OpenedTaskIDs, err = openSeats(txCtx, tx, tasks, round, req)
		if err != nil {
			return err
		}
		return c.save(tx, round.OwnerTenantID, receipt, now)
	})
	return s.finishCommand(ctx, req.OwnerTenantID, c, receipt, err)
}

func validateRoundSequence(tx *gorm.DB, req OpenRequest) error {
	var previous roundRow
	lookup := tx.Where("run_id = ? AND node_key = ?", req.RunID, req.NodeKey)
	err := lookup.Order("round_no DESC").Take(&previous).Error
	switch {
	case errors.Is(err, gorm.ErrRecordNotFound):
		if req.RoundNo == 1 {
			return nil
		}
		return ErrConflict
	case err != nil:
		return err
	}
	if previous.OwnerTenantID != req.OwnerTenantID {
		return ErrNotFound
	}
	if previous.State != Returned || req.RoundNo != previous.RoundNo+1 ||
		req.SubjectRef != previous.SubjectRef {
		return ErrConflict
	}
	var reused int64
	if err := tx.Model(&roundRow{}).Where("run_id = ? AND node_key = ? AND subject_version = ?",
		req.RunID, req.NodeKey, req.SubjectVersion).Count(&reused).Error; err != nil {
		return err
	}
	if reused != 0 {
		return ErrConflict
	}
	return nil
}

func openSeats(ctx context.Context, tx *gorm.DB, tasks *humantask.Service, round roundRow, req OpenRequest) ([]string, error) {
	var assignments []assignmentRow
	groups := make(map[string][]int)
	ids := make([]string, len(req.Seats))
	for i, seat := range req.Seats {
		groups[seat.Actor.TenantID] = append(groups[seat.Actor.TenantID], i)
	}
	for _, tenant := range sortedTenants(groups) {
		group := groups[tenant]
		specs := make([]humantask.TaskSpec, 0, len(group))
		for _, i := range group {
			seat := req.Seats[i]
			specs = append(specs, humantask.TaskSpec{
				TaskKey:    "approval/" + round.ID + "/" + seat.Key + "/1",
				AssigneeID: seat.Actor.UserID, Title: "文书复核", SubjectRef: round.SubjectRef,
			})
		}
		issued, err := tasks.Open(ctx, humantask.OpenRequest{
			TenantID: tenant, RunID: req.RunID, Token: Token(req.RunID, req.NodeKey, req.RoundNo),
			DeadlineAt: req.Deadline, Tasks: specs,
		})
		if err != nil {
			return nil, err
		}
		for j, task := range issued {
			i := group[j]
			seat := req.Seats[i]
			ids[i] = task.ID
			assignments = append(assignments, assignmentRow{
				RoundID: round.ID, SeatKey: seat.Key, Generation: 1, TaskID: task.ID, State: seatActive,
				TargetTenantID: tenant, MemberRef: seat.Actor.MemberRef, ActorID: seat.Actor.UserID,
			})
		}
	}
	return ids, tx.CreateInBatches(&assignments, 100).Error
}

func sortedTenants[T any](groups map[string][]T) []string {
	tenants := make([]string, 0, len(groups))
	for tenant := range groups {
		tenants = append(tenants, tenant)
	}
	slices.Sort(tenants)
	return tenants
}

func lockRound(tx *gorm.DB, id string) (roundRow, error) {
	if tx.Dialector.Name() == "sqlite" {
		// SQLite has no row lock. Acquire the write transaction before reading.
		if err := tx.Model(&roundRow{}).Where("id = ?", id).UpdateColumn("revision", gorm.Expr("revision")).Error; err != nil {
			return roundRow{}, err
		}
	}
	var round roundRow
	err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ?", id).Take(&round).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return roundRow{}, ErrNotFound
	}
	return round, err
}

func (s *Service) Cast(ctx context.Context, actor Actor, req CastRequest) (Receipt, error) {
	req.Comment = strings.TrimSpace(req.Comment)
	if !actor.valid() || !validID(req.RequestID, 191) || !validID(req.RoundID, 40) ||
		!validID(req.TaskID, 40) || !validID(req.SubjectVersion, 191) ||
		(req.Vote != Approve && req.Vote != Return) || (req.Vote == Return && req.Comment == "") {
		return Receipt{}, ErrInvalid
	}
	c, err := newCommand(req.RequestID, "cast", actor, req)
	if err != nil {
		return Receipt{}, err
	}
	var receipt Receipt
	var tenant string
	err = gormstore.Transaction(ctx, s.db, func(txCtx context.Context, tx *gorm.DB) error {
		round, err := lockRound(tx, req.RoundID)
		if err != nil {
			return err
		}
		var seat assignmentRow
		err = tx.Where("round_id = ? AND task_id = ? AND target_tenant_id = ?", round.ID, req.TaskID, actor.TenantID).
			Take(&seat).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if seat.MemberRef != actor.MemberRef || seat.ActorID != actor.UserID {
			return ErrForbidden
		}
		tenant = round.OwnerTenantID
		if previous, found, err := c.replay(tx, tenant); found || err != nil {
			receipt = previous
			return err
		}
		if round.State != OpenState {
			return ErrClosed
		}
		now := s.now()
		if round.DeadlineAt != nil && now.After(*round.DeadlineAt) {
			return ErrExpired
		}
		if req.SubjectVersion != round.SubjectVersion || seat.State != seatActive {
			return ErrConflict
		}
		tasks, err := s.taskService(tx)
		if err != nil {
			return err
		}
		task, err := tasks.GetTask(txCtx, actor.taskActor(), req.TaskID)
		if err != nil {
			return err
		}
		if task.RunID != round.RunID || task.SubjectRef != round.SubjectRef || task.Status != humantask.Open {
			return ErrConflict
		}
		_, err = tasks.Submit(txCtx, actor.taskActor(), humantask.SubmitRequest{
			TaskID: req.TaskID, RequestID: req.RequestID, Action: string(req.Vote), Comment: req.Comment,
		})
		if err != nil {
			return err
		}
		if err := tx.Model(&assignmentRow{}).Where("task_id = ?", req.TaskID).UpdateColumn("state", seatVoted).Error; err != nil {
			return err
		}
		state, err := tally(tx, round)
		if err != nil {
			return err
		}
		receipt, err = recordRound(txCtx, tx, tasks, round, state, now)
		if err != nil {
			return err
		}
		return c.save(tx, tenant, receipt, now)
	})
	return s.finishCommand(ctx, tenant, c, receipt, err)
}

func tally(tx *gorm.DB, round roundRow) (State, error) {
	var votes struct{ Yes, Pending int }
	err := tx.Table("approval_assignments AS a").
		Select("COALESCE(SUM(CASE WHEN a.state = 'voted' AND d.action = 'approve' THEN 1 ELSE 0 END), 0) AS yes, "+
			"COALESCE(SUM(CASE WHEN a.state = 'active' THEN 1 ELSE 0 END), 0) AS pending").
		Joins("LEFT JOIN workflow_decisions AS d ON d.task_id = a.task_id").
		Where("a.round_id = ?", round.ID).Scan(&votes).Error
	if err != nil {
		return "", err
	}
	if round.FinishPolicy == CollectAll && votes.Pending > 0 {
		return OpenState, nil
	}
	if votes.Yes >= round.Required {
		return Approved, nil
	}
	if votes.Yes+votes.Pending < round.Required {
		return Returned, nil
	}
	return OpenState, nil
}

func recordRound(ctx context.Context, tx *gorm.DB, tasks *humantask.Service, round roundRow, state State, now time.Time) (Receipt, error) {
	round.State, round.Revision = state, round.Revision+1
	receipt := round.receipt()
	fields := map[string]any{"state": state, "revision": round.Revision}
	if state != OpenState {
		fields["closed_at"] = now
		var pending []assignmentRow
		if err := tx.Where("round_id = ? AND state = ?", round.ID, seatActive).
			Order("seat_key").Find(&pending).Error; err != nil {
			return Receipt{}, err
		}
		groups := make(map[string][]string)
		for _, seat := range pending {
			groups[seat.TargetTenantID] = append(groups[seat.TargetTenantID], seat.TaskID)
			receipt.ClosedTaskIDs = append(receipt.ClosedTaskIDs, seat.TaskID)
		}
		for _, tenant := range sortedTenants(groups) {
			for ids := range slices.Chunk(groups[tenant], 200) {
				if err := tasks.CloseOpen(ctx, humantask.CloseRequest{
					TenantID: tenant, RunID: round.RunID, TaskIDs: ids, Reason: "approval_" + string(state),
				}); err != nil {
					return Receipt{}, err
				}
			}
		}
		if err := tx.Model(&assignmentRow{}).Where("round_id = ? AND state = ?", round.ID, seatActive).
			UpdateColumn("state", seatClosed).Error; err != nil {
			return Receipt{}, err
		}
	}
	return receipt, tx.Model(&roundRow{}).Where("id = ?", round.ID).Updates(fields).Error
}

func (s *Service) End(ctx context.Context, actor Actor, req EndRequest) (Receipt, error) {
	if !actor.valid() || !validID(req.RequestID, 191) || !validID(req.RoundID, 40) || req.ExpectedRevision < 1 ||
		(req.Reason != Withdrawn && req.Reason != Expired && req.Reason != Cancelled) {
		return Receipt{}, ErrInvalid
	}
	c, err := newCommand(req.RequestID, "end", actor, req)
	if err != nil {
		return Receipt{}, err
	}
	var receipt Receipt
	var tenant string
	err = gormstore.Transaction(ctx, s.db, func(txCtx context.Context, tx *gorm.DB) error {
		round, err := lockRound(tx, req.RoundID)
		if err != nil {
			return err
		}
		if actor.TenantID != round.OwnerTenantID {
			return ErrNotFound
		}
		tenant = round.OwnerTenantID
		if previous, found, err := c.replay(tx, tenant); found || err != nil {
			receipt = previous
			return err
		}
		if round.State != OpenState {
			return ErrClosed
		}
		if round.Revision != req.ExpectedRevision {
			return ErrConflict
		}
		now := s.now()
		switch req.Reason {
		case Withdrawn:
			var opened commandRow
			if err := tx.Where("round_id = ? AND revision = ?", round.ID, 1).Take(&opened).Error; err != nil {
				return err
			}
			if opened.ActorRef != c.actorRef {
				return ErrForbidden
			}
			// With fixed seats the only successful open-round mutations are votes.
			if round.Revision != 1 {
				return ErrConflict
			}
		case Expired:
			if round.DeadlineAt == nil || !now.After(*round.DeadlineAt) {
				return ErrConflict
			}
		}
		tasks, err := s.taskService(tx)
		if err != nil {
			return err
		}
		receipt, err = recordRound(txCtx, tx, tasks, round, req.Reason, now)
		if err != nil {
			return err
		}
		return c.save(tx, tenant, receipt, now)
	})
	return s.finishCommand(ctx, tenant, c, receipt, err)
}
