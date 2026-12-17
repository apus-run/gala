package webhooks

import (
	"bytes"
	"cmp"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	standard "github.com/standard-webhooks/standard-webhooks/libraries/go"

	"github.com/apus-run/gala/components/retry"
	"github.com/apus-run/gala/pkg/lang/value"
	"github.com/apus-run/gala/pkg/ssrf"
)

// HTTPConfig configures a guarded sender. For v2a choose one signing API.
type HTTPConfig struct {
	Policy  []ssrf.Option
	Timeout time.Duration // Total attempt limit, default 30s. Earlier caller deadlines win.
	// AsymmetricSigner accepts the Standard Webhooks library's local signer.
	AsymmetricSigner Signer
	// SignDigest signs a SHA-256 digest using pure Ed25519. Use this
	// context-aware form when accessing an external key service.
	SignDigest func(context.Context, [sha256.Size]byte) ([]byte, error)
}

// Ed25519Signer snapshots a private key for HTTPConfig.SignDigest.
// For externally managed keys, supply an equivalent signing callback.
func Ed25519Signer(key ed25519.PrivateKey) func(context.Context, [sha256.Size]byte) ([]byte, error) {
	k := ed25519.PrivateKey(bytes.Clone(key))
	return func(ctx context.Context, digest [sha256.Size]byte) ([]byte, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if len(k) != ed25519.PrivateKeySize {
			return nil, errors.New("webhooks: invalid signing key")
		}
		return ed25519.Sign(k, digest[:]), nil
	}
}

// HTTPSender signs a fresh POST for every attempt. Safe for concurrent use.
type HTTPSender struct {
	guard      *ssrf.Guard
	transport  http.RoundTripper
	timeout    time.Duration
	asymmetric Signer
	signDigest func(context.Context, [sha256.Size]byte) ([]byte, error)
	now        func() time.Time
}

// NewHTTPSender uses HTTPS and public addresses by default.
// Requests always go through the guard's transport without following redirects.
func NewHTTPSender(cfg HTTPConfig) (*HTTPSender, error) {
	if cfg.Timeout < 0 {
		return nil, errors.New("webhooks: negative sender timeout")
	}
	if cfg.AsymmetricSigner != nil && (value.IsNil(cfg.AsymmetricSigner) || cfg.SignDigest != nil) {
		return nil, errors.New("webhooks: configure one non-nil v2a signer")
	}
	opts := append([]ssrf.Option(nil), cfg.Policy...)
	g, err := ssrf.New(append(opts, ssrf.WithMaxRedirects(0))...)
	if err != nil {
		return nil, err
	}
	return &HTTPSender{
		guard: g, transport: g.Transport(), timeout: cmp.Or(cfg.Timeout, 30*time.Second),
		asymmetric: cfg.AsymmetricSigner, signDigest: cfg.SignDigest, now: time.Now,
	}, nil
}

// Timeout reports the sender limit before the caller's deadline is applied.
func (s *HTTPSender) Timeout() time.Duration { return s.timeout }

// CloseIdleConnections releases pooled connections after draining the engine.
func (s *HTTPSender) CloseIdleConnections() { s.guard.Client().CloseIdleConnections() }

// Send performs exactly one exchange. RoundTrip preserves the first status
// even when a redirect's Location is invalid. No response bytes are retained.
func (s *HTTPSender) Send(ctx context.Context, d *Delivery) (a Attempt) {
	start := time.Now()
	defer func() { a.Duration = time.Since(start) }()
	if ctx.Err() != nil {
		return Attempt{Failure: FailureCanceled}
	}
	if d == nil || d.Event.Validate() != nil {
		return Attempt{Failure: FailureSigning, Error: "invalid event"}
	}
	send, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(send, http.MethodPost, d.Endpoint.URL, bytes.NewReader(d.Event.Payload))
	if err != nil || s.guard.CheckURL(req.URL) != nil {
		return Attempt{Failure: FailurePolicy, Error: "destination rejected"}
	}
	now := s.now()
	ts := strconv.FormatInt(now.Unix(), 10)
	sig := s.signature(send, d, ts, now)
	if errors.Is(ctx.Err(), context.Canceled) {
		return Attempt{Failure: FailureCanceled}
	}
	if sig == "" || send.Err() != nil {
		return Attempt{Failure: FailureSigning, Error: "signing failed"}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "gala-webhooks")
	req.Header.Set(standard.HeaderWebhookID, d.Event.ID)
	req.Header.Set(standard.HeaderWebhookTimestamp, ts)
	req.Header.Set(standard.HeaderWebhookSignature, sig)
	resp, err := s.transport.RoundTrip(req)
	if resp != nil && resp.Body != nil {
		defer resp.Body.Close()
	}
	if err != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return Attempt{Failure: FailureCanceled}
		}
		if errors.Is(err, ssrf.ErrIPBlocked) || errors.Is(err, ssrf.ErrSchemeNotAllowed) ||
			errors.Is(err, ssrf.ErrHostNotAllowed) || errors.Is(err, ssrf.ErrPortNotAllowed) || errors.Is(err, ssrf.ErrTooManyRedirects) {
			return Attempt{Failure: FailurePolicy, Error: "destination rejected"}
		}
		return Attempt{Failure: FailureNetwork, Error: "HTTP exchange failed"}
	}
	// net/http accepts three-digit codes outside the supported HTTP range.
	// Charge a failed exchange rather than releasing a poison queue head.
	if resp.StatusCode < 100 || resp.StatusCode >= 600 {
		return Attempt{Failure: FailureNetwork, Error: "invalid HTTP response status"}
	}
	delay, _ := retry.ParseRetryAfter(resp.Header.Get("Retry-After"), s.now())
	// Read small HTTP/1 responses to EOF before the next attempt can start
	// dialing. Never wait on a streaming response or retain response data.
	const maxDrain = 64 << 10
	if resp.ProtoMajor == 1 && !resp.Close && resp.Body != nil && resp.ContentLength > 0 && resp.ContentLength <= maxDrain {
		timer := time.AfterFunc(50*time.Millisecond, cancel)
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrain))
		timer.Stop()
	}
	return Attempt{StatusCode: resp.StatusCode, RetryAfter: delay}
}
