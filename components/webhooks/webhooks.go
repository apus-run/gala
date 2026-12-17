package webhooks

import (
	"bytes"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
)

// Sentinel errors. Match them with errors.Is | 哨兵错误，用 errors.Is 匹配.
var (
	// ErrInTransaction prevents a worker from sending or acknowledging a
	// delivery before its database transaction has committed.
	ErrInTransaction = errors.New("webhooks: operation requires a context outside the store transaction")

	// ErrLeaseLost reports an expired, settled or replaced lease.
	// ErrLeaseLost 表示租约已过期、结算或被接管，旧持有者须停止工作。
	ErrLeaseLost = errors.New("webhooks: lease lost")

	// ErrNotFound reports that the named object does not exist, or belongs to
	// another tenant. The two cases are deliberately indistinguishable.
	// ErrNotFound 表示对象不存在或属于其他租户；两种情况刻意不可区分。
	ErrNotFound = errors.New("webhooks: not found")

	// ErrInvalidEvent reports an Event that can never be published, such as
	// an empty ID or an oversized payload. Retrying will not help.
	// ErrInvalidEvent 表示事件永远无法发布（如 ID 为空或载荷过大），重试无用。
	ErrInvalidEvent = errors.New("webhooks: invalid event")

	// ErrEventConflict reports a reused event key with different content.
	// ErrEventConflict 表示同一租户内的事件 ID 对应不同内容。
	ErrEventConflict = errors.New("webhooks: event conflict")

	// ErrInvalidClaim reports an invalid claim limit or lease duration.
	// ErrInvalidClaim 表示无效的认领数量或租约时长。
	ErrInvalidClaim = errors.New("webhooks: invalid claim")

	// ErrInvalidOutcome reports an inconsistent attempt or settlement.
	// ErrInvalidOutcome 表示尝试记录或结算决定不合法。
	ErrInvalidOutcome = errors.New("webhooks: invalid outcome")

	// ErrAlreadySubscribed is returned by Provider.Subscribe on a second call.
	// ErrAlreadySubscribed 由 Provider.Subscribe 在第二次调用时返回。
	ErrAlreadySubscribed = errors.New("webhooks: already subscribed")
)

// SignatureScheme names a Standard Webhooks signature version
// | SignatureScheme 是 Standard Webhooks 的签名版本.
type SignatureScheme string

const (
	// SchemeV1 is HMAC-SHA256 with a per-endpoint whsec_ secret.
	// SchemeV1 是 HMAC-SHA256，每个端点一把 whsec_ 密钥。
	SchemeV1 SignatureScheme = "v1"
	// SchemeV2a signs the raw SHA-256 digest of endpoint_id.msg_id.timestamp.payload
	// with Ed25519. The key pair can be shared across endpoints.
	// SchemeV2a 用 Ed25519 对含端点 ID 的签名原文的 SHA-256 原始摘要签名。
	SchemeV2a SignatureScheme = "v2a"
)

// Secret holds a v1 signing key. Keep the material behind a pointer because
// fmt does not invoke formatting methods on unexported fields of a wrapper.
type Secret struct {
	value     *string
	ExpiresAt time.Time // Zero means no expiry.
}

// NewSecret keeps a whsec_ key out of diagnostics and JSON output.
func NewSecret(value string) Secret { return Secret{value: &value} }

// Value exposes the raw key to signers and encrypted storage. Never log it.
func (s Secret) Value() string {
	if s.value == nil {
		return ""
	}
	return *s.value
}

// UnmarshalJSON accepts the configuration format. Normal JSON output only
// includes ExpiresAt because the key is private.
func (s *Secret) UnmarshalJSON(data []byte) error {
	var cfg struct {
		Value     string
		ExpiresAt time.Time
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return err
	}
	*s = NewSecret(cfg.Value)
	s.ExpiresAt = cfg.ExpiresAt
	return nil
}

// Endpoint is the part of a subscription the delivery path needs. Lifecycle
// fields such as status and event-type filters belong to the Store.
// Endpoint 是投递路径需要的订阅信息；状态、事件类型过滤等生命周期字段属于 Store。
type Endpoint struct {
	// ID is assigned by the producer, unique across tenants, immutable
	// and free of ".". It scopes throttles and binds v2a signatures.
	// ID 由发送方分配，跨租户唯一，不可变且不含 "."。用于端点限流和 v2a 签名。
	ID     string
	URL    string
	Scheme SignatureScheme
	// Secrets is used by SchemeV1 only | Secrets 仅用于 SchemeV1。
	Secrets []Secret
}

// Format limits diagnostics to the endpoint ID, including for nested pointers.
// Format 对嵌套指针也只输出端点 ID。
func (e Endpoint) Format(s fmt.State, _ rune) { fmt.Fprintf(s, "Endpoint{ID:%q}", e.ID) }

// LogValue keeps the URL and signing keys out of endpoint logs.
// LogValue 仅记录端点 ID，省略 URL 和签名密钥。
func (e Endpoint) LogValue() slog.Value { return slog.GroupValue(slog.String("id", e.ID)) }

// EventKey is the durable publication key | EventKey 是持久化的发布幂等键。
type EventKey struct {
	Tenant string
	ID     string
}

// Event is one business event | Event 是一条业务事件.
type Event struct {
	// ID is the webhook-id. It is unique within Tenant and stable across retries.
	// ID 即 webhook-id，租户内唯一，同一事实的重试、重发共用此 ID。
	ID string
	// Tenant scopes fan-out: an event reaches only endpoints of its tenant.
	// Tenant 限定扇出范围：事件只送达同一租户的端点。
	Tenant string
	// Type is the event type, e.g. "invoice.paid" | Type 是事件类型，如 "invoice.paid"。
	Type string
	// Payload is sent, and signed, byte for byte. Stores must not re-encode it.
	// Payload 逐字节发送并签名，Store 不得重新编码。
	Payload []byte
}

// Key scopes idempotency to one tenant | Key 将幂等范围限定在单个租户内。
func (e Event) Key() EventKey { return EventKey{Tenant: e.Tenant, ID: e.ID} }

// Validate checks routing, payload size and the signed header ID. Raw
// events may omit type or body for compatibility with custom senders.
func (e Event) Validate() error {
	if strings.TrimSpace(e.Tenant) == "" || !validMessageID(e.ID) || len(e.Payload) > MaxPayloadBytes ||
		e.Type != "" && !eventTypePattern.MatchString(e.Type) {
		return ErrInvalidEvent
	}
	return nil
}

// The same ID forms both the first signed field and the receiver's dedupe key.
func validMessageID(id string) bool {
	for _, b := range []byte(id) {
		if b < '!' || b > '~' || b == '.' {
			return false
		}
	}
	return id != ""
}

// Equal reports an exact republication, including the original payload bytes.
// Equal 判断是否重复发布同一事件，载荷按原始字节比较。
func (e Event) Equal(other Event) bool {
	return e.Key() == other.Key() && e.Type == other.Type && bytes.Equal(e.Payload, other.Payload)
}

// Delivery is one claimed unit of work: one event to one endpoint
// | Delivery 是一个已认领的工作单元：一条事件投给一个端点.
type Delivery struct {
	// ID identifies one event/endpoint pair across the entire store.
	// ID 在整个存储中唯一标识一次事件到端点的投递。
	ID string
	// Attempts is the number of attempts already made | Attempts 是此前已尝试的次数。
	Attempts int
	// Lease is opaque to everyone but the Store that issued it. Pass the
	// Delivery back unchanged to Complete or Release.
	// Lease 对签发它的 Store 以外的一切都不透明；调用 Complete/Release 时原样传回 Delivery。
	Lease string
	// LeaseUntil is the exclusive deadline for sending and settling.
	// LeaseUntil 是发送及结算的截止时刻，到达该时刻即失租。
	LeaseUntil time.Time
	Event      Event
	Endpoint   Endpoint
}

// Format omits lease tokens, payloads and endpoint credentials.
// Format 省略租约令牌、载荷与端点凭据。
func (d Delivery) Format(s fmt.State, _ rune) {
	fmt.Fprintf(s, "Delivery{ID:%q Endpoint:%q Attempts:%d}", d.ID, d.Endpoint.ID, d.Attempts)
}

// LogValue only logs identifiers and the attempt count.
// LogValue 只记录投递 ID、端点 ID 和尝试次数。
func (d Delivery) LogValue() slog.Value {
	return slog.GroupValue(slog.String("id", d.ID), slog.String("endpoint_id", d.Endpoint.ID), slog.Int("attempts", d.Attempts))
}

// CanStart checks that the remaining lease covers the entire attempt and writeback.
// The Store still checks its current token and expiry atomically at settlement.
// CanStart 检查剩余时间是否覆盖尝试和写回。结算时仍由 Store 原子校验令牌和有效期。
func (d Delivery) CanStart(now time.Time, budget time.Duration) bool {
	return d.Lease != "" && budget > 0 && d.LeaseUntil.After(now.Add(budget))
}

// FailureKind distinguishes failures without a usable HTTP response.
// FailureKind 区分未获得可用 HTTP 响应的失败原因。
type FailureKind uint8

const (
	FailureNone     FailureKind = iota // HTTP response | 已收到 HTTP 响应
	FailureNetwork                     // Transport error or attempt timeout | 网络错误或单次尝试超时
	FailurePolicy                      // Outbound policy rejection | 出站策略拒绝
	FailureSigning                     // Failed to prepare or sign | 准备请求或签名失败
	FailureCanceled                    // Caller canceled the work | 上层取消
	FailureInternal                    // Internal failure, including recovered panic | 内部错误，含已恢复的 panic
)

// Attempt is the observed result of one HTTP attempt | Attempt 是一次 HTTP 尝试的观测结果.
type Attempt struct {
	// Failure is FailureNone exactly when StatusCode is nonzero.
	// 有 HTTP 状态码时 Failure 必须为 FailureNone，反之亦然。
	Failure FailureKind
	// StatusCode is 0 when no response was received | 没有收到响应时为 0。
	StatusCode int
	// RetryAfter is the delay the receiver asked for, or 0.
	// RetryAfter 是对方要求的等待时间，没有则为 0。
	RetryAfter time.Duration
	// Error is for diagnostics only. Omit URLs, secrets and payloads.
	// Error 仅供诊断，禁止包含 URL、密钥或载荷。
	Error    string
	Duration time.Duration
}

// Action is what to do with a Delivery after an Attempt | Action 是一次尝试之后对投递的处置.
type Action int

const (
	// InvalidAction prevents an empty Outcome from recording success.
	// InvalidAction 使空 Outcome 无法被当作成功写入。
	InvalidAction Action = iota
	// Succeed marks the delivery done | 标记投递完成。
	Succeed
	// Retry schedules another attempt after Outcome.Delay | 在 Outcome.Delay 之后再试。
	Retry
	// Exhaust gives up: no attempts remain | 放弃：没有剩余次数。
	Exhaust
	// DisableEndpoint gives up and disables the endpoint, e.g. on HTTP 410.
	// DisableEndpoint 放弃并停用端点（如收到 HTTP 410）。
	DisableEndpoint
)

// Outcome is the Engine's decision, handed to Store.Complete for persistence
// | Outcome 是 Engine 的决定，交给 Store.Complete 落库.
type Outcome struct {
	Action Action
	// Delay applies to Retry | Delay 用于 Retry。
	Delay time.Duration
	// ThrottleFor, when positive, also defers every other pending delivery of
	// the same endpoint (HTTP 429, 502, 504).
	// ThrottleFor 为正时，同端点其余待投递一并延后（HTTP 429、502、504）。
	ThrottleFor time.Duration
}
