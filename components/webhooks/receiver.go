package webhooks

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"

	standardwebhooks "github.com/standard-webhooks/standard-webhooks/libraries/go"

	"github.com/apus-run/gala/pkg/lang/value"
	"github.com/apus-run/gala/pkg/scope"
)

// Verifier checks the three Standard Webhooks headers against the raw body
// of a request, including the timestamp tolerance. The official library's
// *Webhook and *WebhookAsymmetric satisfy it.
// Verifier 对照请求原始正文校验 Standard Webhooks 的三个头，含时间戳容差；
// 官方库的 *Webhook 和 *WebhookAsymmetric 满足它。
type Verifier interface {
	// Verify returns nil only for a body signed by an accepted key within the
	// tolerance. The payload must be the bytes as received, not re-encoded.
	// 只有正文由被接受的密钥在容差内签名时才返回 nil；payload 必须是收到的原始字节。
	Verify(payload []byte, h http.Header) error
}

// Deduper gates repeated deliveries by a trusted source (including the tenant) and ID.
//
// Once runs fn for (source, id) unless an earlier call for the same pair
// succeeded, in which case it returns nil without running fn. When fn
// returns an error nothing is recorded and a later call may retry. Keep
// records beyond the sender's retry and replay window.
//
// Once 对 (source, id) 执行 fn，除非此前同一对已成功，此时直接返回 nil 而不执行 fn；fn 返回 error 时
// 不留记录，之后的调用可以重试。记录保留时间应覆盖发送方的重试与重放窗口。
type Deduper interface {
	Once(ctx context.Context, source, id string, fn func(context.Context) error) error
}

// A transactional deduper can provide a stricter boundary for HTTP.
// Other implementations must ensure Once only succeeds after commit.
type receiverContextChecker interface {
	CheckReceiverContext(context.Context) error
}

// ReceiveFunc handles one verified webhook. Returning an error makes the
// sender retry. The same msgID may arrive more than once; see Deduper.
// ReceiveFunc 处理一条验签通过的 webhook；返回错误会让发送方重试。
// 同一 msgID 可能到达多次，见 Deduper。
type ReceiveFunc func(ctx context.Context, msgID string, payload []byte) error

// ReceiverOption configures NewReceiver | ReceiverOption 配置 NewReceiver.
type ReceiverOption func(*receiverOptions)

type receiverOptions struct {
	maxBody int64
	logger  *slog.Logger
	source  string
	deduper Deduper
}

// WithMaxBody caps the accepted body size; the default is MaxPayloadBytes
// | 限制可接受的正文大小，默认 MaxPayloadBytes.
func WithMaxBody(n int64) ReceiverOption { return func(o *receiverOptions) { o.maxBody = n } }

// WithReceiverLogger sets the logger for handler failures | 设置记录处理失败的日志器.
func WithReceiverLogger(l *slog.Logger) ReceiverOption {
	return func(o *receiverOptions) { o.logger = l }
}

// WithDeduper runs the verified handler inside d.Once. Bind source to a
// trusted sender, tenant and consumer before constructing the handler.
func WithDeduper(source string, d Deduper) ReceiverOption {
	if strings.TrimSpace(source) == "" || value.IsNil(d) {
		panic("webhooks: source and deduper required")
	}
	return func(o *receiverOptions) { o.source, o.deduper = source, d }
}

type challengeResponder interface {
	EndpointVerificationResponse(challenge string) string
}

// NewReceiver returns an http.Handler that accepts webhooks: POST only, the
// body is read once with a size cap and verified as raw bytes, then passed
// to h. An invalid signature gets 401 and a handler error gets 500, which the
// sender treats as retryable. A request carrying a challenge header is
// answered per the endpoint-verification extension when v supports it.
// NewReceiver 返回接收 webhook 的 http.Handler：仅 POST；正文带大小上限读取一次，
// 按原始字节验签后交给 h。签名无效回 401，处理出错回 500（发送方视为可重试）。
// 带 challenge 头的请求在 v 支持时按端点验证扩展应答。
func NewReceiver(v Verifier, h ReceiveFunc, opts ...ReceiverOption) http.Handler {
	if value.IsNil(v) || h == nil {
		panic("webhooks: verifier and receive callback required")
	}
	o := receiverOptions{maxBody: MaxPayloadBytes, logger: slog.Default()}
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	if o.maxBody <= 0 {
		o.maxBody = MaxPayloadBytes
	}
	if o.logger == nil {
		o.logger = slog.Default()
	}
	handle := h
	if o.deduper != nil {
		checker, _ := o.deduper.(receiverContextChecker)
		handle = func(ctx context.Context, id string, body []byte) error {
			if checker != nil {
				if err := checker.CheckReceiverContext(ctx); err != nil {
					return err
				}
			}
			return o.deduper.Once(ctx, o.source, id, func(tx context.Context) error { return h(tx, id, body) })
		}
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		// Endpoint verification: a request with a challenge is not a delivery.
		// 端点验证扩展：带 challenge 的请求不是投递，只回应答。
		if challenge := r.Header.Get(standardwebhooks.HeaderWebhookChallenge); challenge != "" {
			// Never acknowledge a signed delivery as a verification probe.
			if len(r.Header.Values(standardwebhooks.HeaderWebhookChallenge)) != 1 ||
				len(r.Header.Values(standardwebhooks.HeaderWebhookID)) != 0 ||
				len(r.Header.Values(standardwebhooks.HeaderWebhookTimestamp)) != 0 ||
				len(r.Header.Values(standardwebhooks.HeaderWebhookSignature)) != 0 {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if c, ok := v.(challengeResponder); ok {
				w.Header().Set(standardwebhooks.HeaderWebhookChallengeResponse, c.EndpointVerificationResponse(challenge))
				w.WriteHeader(http.StatusNoContent)
				return
			}
			w.WriteHeader(http.StatusNotImplemented)
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, o.maxBody))
		if err != nil {
			status := http.StatusBadRequest
			if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
				status = http.StatusRequestEntityTooLarge
			}
			w.WriteHeader(status)
			return
		}
		// Verify the raw bytes, never a parsed and re-encoded copy.
		// 必须对原始字节验签，不能先解析再序列化。
		id := r.Header.Get(standardwebhooks.HeaderWebhookID)
		if !validMessageID(id) || len(r.Header.Values(standardwebhooks.HeaderWebhookID)) != 1 ||
			len(r.Header.Values(standardwebhooks.HeaderWebhookTimestamp)) != 1 ||
			len(r.Header.Values(standardwebhooks.HeaderWebhookSignature)) != 1 ||
			v.Verify(body, r.Header) != nil {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if err := handle(scope.Ensure(r.Context()), id, body); err != nil {
			o.logger.ErrorContext(r.Context(), "webhooks: handler failed", "webhook_id", id)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
}
