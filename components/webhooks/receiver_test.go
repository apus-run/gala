package webhooks

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	standard "github.com/standard-webhooks/standard-webhooks/libraries/go"
)

func TestReceiver(t *testing.T) {
	wh, err := standard.NewWebhook(GenerateSecret())
	if err != nil {
		t.Fatal(err)
	}
	raw := []byte("{ \"v\": 1 }\n")
	var calls int
	h := NewReceiver(wh, func(ctx context.Context, id string, body []byte) error {
		calls++
		if !bytes.Equal(raw, body) {
			t.Fatal("re-encoded body")
		}
		if id == "retry" {
			return errors.New("rollback")
		}
		return nil
	}, WithMaxBody(int64(len(raw))), WithReceiverLogger(slog.New(slog.DiscardHandler)))
	for _, tc := range []struct {
		name   string
		status int
	}{
		{"valid", 204}, {"retry", 500}, {"tamper", 401}, {"stale", 401}, {"future", 401},
		{"oversized", 413}, {"method", 405}, {"duplicateID", 401}, {"duplicateTime", 401}, {"duplicateSignature", 401}, {"bad.id", 401}, {"bad id", 401}, {"challenge", 204}, {"mixedChallenge", 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now()
			body := raw
			switch tc.name {
			case "tamper":
				body = []byte(`{"v":1}`)
			case "oversized":
				body = append(bytes.Clone(raw), ' ')
			case "stale":
				now = now.Add(-time.Hour)
			case "future":
				now = now.Add(time.Hour)
			}
			signature, err := wh.Sign(tc.name, now, raw)
			if err != nil {
				t.Fatal(err)
			}
			r := httptest.NewRequest(http.MethodPost, "/receive", bytes.NewReader(body))
			r.Header.Set("webhook-id", tc.name)
			r.Header.Set("webhook-timestamp", strconv.FormatInt(now.Unix(), 10))
			r.Header.Set("webhook-signature", signature)
			switch tc.name {
			case "challenge":
				r.Header = http.Header{}
				r.Header.Set("webhook-challenge", "test-1")
			case "mixedChallenge":
				r.Header.Set("webhook-challenge", "test-1")
			case "duplicateID":
				r.Header.Add("webhook-id", "other")
			case "duplicateTime":
				r.Header.Add("webhook-timestamp", "0")
			case "duplicateSignature":
				r.Header.Add("webhook-signature", signature)
			case "method":
				r.Method = http.MethodGet
			}
			response := httptest.NewRecorder()
			h.ServeHTTP(response, r)
			if response.Code != tc.status {
				t.Fatalf("got %d, want %d", response.Code, tc.status)
			}
			if tc.name == "challenge" {
				if err := wh.VerifyEndpointVerificationResponse("test-1", response.Header().Get("webhook-challenge-response")); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
	if calls != 2 {
		t.Fatalf("handler invoked %d times", calls)
	}
}

func TestReceiverAcceptsSenderSignatures(t *testing.T) {
	secret := GenerateSecret()
	v1, err := standard.NewWebhook(secret)
	if err != nil {
		t.Fatal(err)
	}
	pub, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	key, err := standard.FormatAsymmetricPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	v2a, err := standard.NewWebhookAsymmetric("ep", []string{key})
	if err != nil {
		t.Fatal(err)
	}
	ev, err := NewEvent("tenant", "order.paid", 1)
	if err != nil {
		t.Fatal(err)
	}
	for scheme, verifier := range map[SignatureScheme]Verifier{SchemeV1: v1, SchemeV2a: v2a} {
		var calls int
		h := NewReceiver(verifier, func(ctx context.Context, id string, body []byte) error {
			calls++
			if id != ev.ID || !bytes.Equal(body, ev.Payload) {
				t.Error("wrong delivery")
			}
			return nil
		})
		client := testSender(t, h.ServeHTTP)
		client.signDigest = Ed25519Signer(private)
		d := &Delivery{Event: ev, Endpoint: Endpoint{ID: "ep", URL: "https://example.org", Scheme: scheme, Secrets: []Secret{NewSecret(GenerateSecret()), NewSecret(secret)}}}
		if a := client.Send(t.Context(), d); a.StatusCode != 204 || calls != 1 {
			t.Fatal(scheme, a)
		}
	}
}
