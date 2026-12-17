package db

import (
	"math"
	"time"

	"gorm.io/gorm"

	w "github.com/apus-run/gala/components/webhooks"
	"github.com/apus-run/gala/components/webhooks/internal/queue"
	"github.com/apus-run/gala/pkg/sqljson"
)

type endpointRow struct {
	ID           string                `gorm:"primaryKey"`
	Tenant       string                `gorm:"not null;index:wh_tenant"`
	Credentials  string                `gorm:"not null"`
	Types        sqljson.Array[string] `gorm:"type:json;not null"`
	Disabled     bool                  `gorm:"not null;default:false;index:wh_tenant"`
	Paused       bool                  `gorm:"not null;default:false"`
	CreatedNS    int64                 `gorm:"not null;default:0"`
	Throttle     int64                 `gorm:"not null;default:0"`
	Failures     int                   `gorm:"not null;default:0"`
	FirstFailure int64                 `gorm:"not null;default:0"`
	FailureLimit int                   `gorm:"not null"`
	FailureAge   time.Duration         `gorm:"not null"`
}

func (endpointRow) TableName() string { return "wh_endpoints" }

func (ep *endpointRow) subscription(endpoint w.Endpoint) w.Subscription {
	return w.Subscription{
		Tenant: ep.Tenant, Endpoint: endpoint, Types: ep.Types,
		FailureLimit: ep.FailureLimit, FailureAge: ep.FailureAge,
	}
}

func (ep *endpointRow) health() queue.Health {
	h := queue.Health{Disabled: ep.Disabled, Failures: ep.Failures, Limit: ep.FailureLimit, Age: ep.FailureAge}
	if ep.Failures > 0 {
		h.FirstFailure = time.Unix(0, ep.FirstFailure)
	}
	if ep.Throttle != 0 {
		h.ThrottleUntil = time.Unix(0, ep.Throttle)
	}
	return h
}

// Generated deadlines saturate at the last representable nanosecond.
// A wrapped negative value would make the lease, retry or throttle due now.
func nanos(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	if t.After(time.Unix(0, math.MaxInt64)) {
		return math.MaxInt64
	}
	return t.UnixNano()
}

func (ep *endpointRow) saveHealth(tx *gorm.DB, h queue.Health) error {
	return tx.Model(ep).Select("failures", "first_failure", "disabled", "throttle").Updates(endpointRow{
		Failures: h.Failures, FirstFailure: nanos(h.FirstFailure), Disabled: h.Disabled, Throttle: nanos(h.ThrottleUntil),
	}).Error
}

type eventRow struct {
	Tenant    string `gorm:"primaryKey;not null"`
	ID        string `gorm:"primaryKey;not null"`
	Type      string `gorm:"not null"`
	Payload   []byte
	CreatedNS int64 `gorm:"not null;default:0;index:wh_event_created"`
}

func (eventRow) TableName() string { return "wh_events" }

type deliveryRow struct {
	Busy        int          `gorm:"->;-:migration"` // Active leases at the time of a claim.
	Seq         int64        `gorm:"primaryKey;autoIncrement;index:wh_head,priority:2,where:NOT done;index:wh_pending,where:NOT done"`
	ID          string       `gorm:"not null;unique"`
	Tenant      string       `gorm:"not null;uniqueIndex:wh_fanout"`
	EventID     string       `gorm:"not null;uniqueIndex:wh_fanout"`
	EndpointID  string       `gorm:"not null;uniqueIndex:wh_fanout;index:wh_head,priority:1;index:wh_live,where:NOT done"`
	Done        bool         `gorm:"not null;default:false"`
	Failed      bool         `gorm:"not null;default:false"`
	CreatedNS   int64        `gorm:"not null;default:0"`
	UpdatedNS   int64        `gorm:"not null;default:0;index:wh_finished,where:done"`
	AttemptBase int          `gorm:"not null;default:0"` // Receipts before the last replay.
	Due         int64        `gorm:"not null;default:0;index:wh_due,where:NOT done"`
	Stale       bool         `gorm:"not null;default:false"`
	Token       string       `gorm:"not null;default:''"`
	Expiry      int64        `gorm:"not null;default:0;index:wh_live"`
	Attempts    int          `gorm:"not null;default:0"`
	Endpoint    *endpointRow `gorm:"foreignKey:EndpointID;references:ID"`
	Event       *eventRow    `gorm:"foreignKey:Tenant,EventID;references:Tenant,ID"`
}

func (deliveryRow) TableName() string { return "wh_deliveries" }

func (row *deliveryRow) delivery(ep w.Endpoint) *w.Delivery {
	e := row.Event
	return &w.Delivery{
		ID: row.ID, Attempts: row.Attempts, Endpoint: ep,
		Event: w.Event{Tenant: e.Tenant, ID: e.ID, Type: e.Type, Payload: e.Payload},
	}
}

type attemptRow struct {
	DeliveryID   string        `gorm:"primaryKey;not null"`
	Number       int           `gorm:"primaryKey;autoIncrement:false;not null"`
	AtNS         int64         `gorm:"not null"`
	Status       int           `gorm:"not null"`
	Failure      w.FailureKind `gorm:"not null"`
	Message      string        `gorm:"not null"`
	DurationNS   time.Duration `gorm:"not null"`
	RetryAfterNS time.Duration `gorm:"not null"`
	Action       w.Action      `gorm:"not null"`
	DelayNS      time.Duration `gorm:"not null"`
	ThrottleNS   time.Duration `gorm:"not null"`
	Delivery     *deliveryRow  `gorm:"foreignKey:DeliveryID;references:ID"`
}

func (attemptRow) TableName() string { return "wh_attempts" }

func newAttemptRow(id string, number int, at time.Time, a w.Attempt, out w.Outcome) attemptRow {
	return attemptRow{
		DeliveryID: id, Number: number, AtNS: at.UnixNano(),
		Status: a.StatusCode, Failure: a.Failure, Message: a.Error,
		DurationNS: a.Duration, RetryAfterNS: a.RetryAfter,
		Action: out.Action, DelayNS: out.Delay, ThrottleNS: out.ThrottleFor,
	}
}

func (r attemptRow) record() w.AttemptRecord {
	return w.AttemptRecord{
		At: time.Unix(0, r.AtNS).UTC(),
		Attempt: w.Attempt{
			StatusCode: r.Status, Failure: r.Failure, Error: r.Message,
			Duration: r.DurationNS, RetryAfter: r.RetryAfterNS,
		},
		Outcome: w.Outcome{Action: r.Action, Delay: r.DelayNS, ThrottleFor: r.ThrottleNS},
	}
}

type inboxRow struct {
	Source    string `gorm:"primaryKey;not null"`
	MessageID string `gorm:"primaryKey;not null"`
	CreatedNS int64  `gorm:"not null;index:wh_inbox_created"`
}

func (inboxRow) TableName() string { return "wh_inbox" }
