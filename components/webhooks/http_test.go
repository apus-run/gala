package webhooks

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	standard "github.com/standard-webhooks/standard-webhooks/libraries/go"
)

// Keep unit exchanges in process. TestRealPipeline covers the TLS connection.
func testSender(t *testing.T, handler http.HandlerFunc) *HTTPSender {
	t.Helper()
	s, err := NewHTTPSender(HTTPConfig{})
	if err != nil {
		t.Fatal(err)
	}
	s.transport = transportFunc(func(r *http.Request) (*http.Response, error) {
		if r.Body != nil {
			defer r.Body.Close()
		}
		w := httptest.NewRecorder()
		handler(w, r)
		return w.Result(), nil
	})
	return s
}

func TestHTTPSignedPOST(t *testing.T) {
	raw := []byte("{ \"v\": 1 }\n")
	key := bytes.Repeat([]byte{7}, 32)
	next := bytes.Repeat([]byte{8}, 32)
	now := time.Unix(1700000000, 0)
	var calls int
	s := testSender(t, func(rw http.ResponseWriter, r *http.Request) {
		calls++
		body, err := io.ReadAll(r.Body)
		ts := strconv.FormatInt(1699999999+int64(calls), 10)
		if err != nil || !bytes.Equal(body, raw) || r.Method != "POST" || r.Header.Get("Webhook-Id") != "evt" || r.Header.Get("Webhook-Timestamp") != ts {
			t.Error("invalid signed POST")
		}
		keys := [][]byte{next}
		if calls == 1 {
			keys = [][]byte{key, next}
		}
		var want []string
		for _, k := range keys {
			h := hmac.New(sha256.New, k)
			fmt.Fprintf(h, "evt.%s.%s", ts, raw)
			want = append(want, "v1,"+base64.StdEncoding.EncodeToString(h.Sum(nil)))
		}
		if r.Header.Get("Webhook-Signature") != strings.Join(want, " ") {
			t.Error("invalid signature or rotation")
		}
		rw.Header().Set("Retry-After", "60")
		rw.WriteHeader(429)
	})
	s.now = func() time.Time { return now }
	old := NewSecret("whsec_" + base64.StdEncoding.EncodeToString(key))
	old.ExpiresAt = now.Add(time.Second)
	d := &Delivery{Event: Event{ID: "evt", Tenant: "a", Payload: raw}, Endpoint: Endpoint{
		ID: "ep", URL: "https://example.org", Scheme: SchemeV1, Secrets: []Secret{old, NewSecret("whsec_" + base64.StdEncoding.EncodeToString(next))},
	}}
	for range 2 {
		a := s.Send(t.Context(), d)
		if a.StatusCode != 429 || a.RetryAfter != time.Minute || a.Failure != FailureNone {
			t.Fatalf("%+v", a)
		}
		now = now.Add(time.Second)
	}
	if calls != 2 {
		t.Fatal("attempt count")
	}
}

// Standard Webhooks 1.0, asymmetric signature test vector.
func TestEd25519Vector(t *testing.T) {
	seed, err := base64.StdEncoding.DecodeString("4uKPjji/dhB8w6GW3YYDnIMYvXcdHrvH6lidTr4Z+EY=")
	if err != nil {
		t.Fatal(err)
	}
	s := testSender(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("webhook-signature") != "v2a,kG9XaxZjAEpKB8KeQQb5G1Xp73YH5Rf5gxoWe7cg1kYMiyspdtZXe9w+dAwKeOurAwxfqmlOG/QR4m9s37DzAg==" {
			t.Error("v2a signature mismatch")
		}
		w.WriteHeader(204)
	})
	s.signDigest = Ed25519Signer(ed25519.NewKeyFromSeed(seed))
	s.now = func() time.Time { return time.Unix(1674087231, 0) }
	d := &Delivery{
		Endpoint: Endpoint{ID: "ep_2fVZdC8Kx9TR4ZoCqHWt3NnLgRb", URL: "https://example.org", Scheme: SchemeV2a},
		Event:    Event{Tenant: "a", ID: "msg_2KWPBgLlAfxdpx2AI54pPJ85f4W", Payload: []byte(`{"type":"contact.created","timestamp":"2022-11-03T20:26:10.344522Z","data":{"id":"1f81eb52-5198-4599-803e-771906343485"}}`)},
	}
	if a := s.Send(t.Context(), d); a.StatusCode != 204 {
		t.Fatal(a)
	}
}

func TestNoRedirectAndPolicy(t *testing.T) {
	var received int
	s := testSender(t, func(w http.ResponseWriter, r *http.Request) {
		received++
		if r.URL.Path == "/target" {
			t.Fatal("followed a redirect")
		}
		status, _ := strconv.Atoi(strings.TrimPrefix(r.URL.Path, "/"))
		w.Header().Set("Location", "https://example.org/target")
		w.WriteHeader(status)
	})
	d := &Delivery{Event: Event{Tenant: "a", ID: "evt"}, Endpoint: Endpoint{
		ID: "ep", Scheme: SchemeV1,
		Secrets: []Secret{NewSecret("whsec_" + base64.StdEncoding.EncodeToString(make([]byte, 32)))},
	}}
	for _, code := range []int{301, 302, 303, 307, 308} {
		d.Endpoint.URL = fmt.Sprintf("https://example.org/%d", code)
		if a := s.Send(t.Context(), d); a.StatusCode != code {
			t.Fatalf("redirect: %v", a)
		}
	}
	real, err := NewHTTPSender(HTTPConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer real.CloseIdleConnections()
	for _, u := range []string{"http://example.org", "https://127.0.0.1", "https://user:password@example.org/private"} {
		d.Endpoint.URL = u
		if a := real.Send(t.Context(), d); a.Failure != FailurePolicy || strings.Contains(a.Error, u) {
			t.Fatalf("policy: %v", a)
		}
	}
	d.Endpoint.URL = "https://example.org"
	d.Endpoint.Secrets[0] = NewSecret("whsec_invalid")
	if a := s.Send(t.Context(), d); a.Failure != FailureSigning {
		t.Fatal(a)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if a := s.Send(ctx, d); a.Failure != FailureCanceled {
		t.Fatal(a)
	}
	if received != 5 {
		t.Fatal("sent after failed preparation")
	}
}

type closeRecorder struct {
	io.Reader
	closed bool
}

func (c *closeRecorder) Close() error { c.closed = true; return nil }

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestHTTPSenderClosesResponse(t *testing.T) {
	s, err := NewHTTPSender(HTTPConfig{})
	if err != nil {
		t.Fatal(err)
	}
	body := &closeRecorder{Reader: strings.NewReader("ignored")}
	s.transport = transportFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 500, Body: body}, nil
	})
	d := &Delivery{Event: Event{ID: "id", Tenant: "t"}, Endpoint: Endpoint{
		URL: "https://example.org", Scheme: SchemeV1,
		Secrets: []Secret{NewSecret("whsec_" + base64.StdEncoding.EncodeToString(make([]byte, 32)))},
	}}
	if a := s.Send(t.Context(), d); !body.closed || a.StatusCode != 500 {
		t.Fatalf("%v, closed=%v", a, body.closed)
	}
}

func TestHTTPExchangeTimeout(t *testing.T) {
	s, err := NewHTTPSender(HTTPConfig{})
	if err != nil {
		t.Fatal(err)
	}
	s.transport = transportFunc(func(req *http.Request) (*http.Response, error) {
		<-req.Context().Done()
		return nil, req.Context().Err()
	})
	d := &Delivery{Event: Event{ID: "evt", Tenant: "a"}, Endpoint: Endpoint{
		URL: "https://example.org", Scheme: SchemeV1,
		Secrets: []Secret{NewSecret("whsec_" + base64.StdEncoding.EncodeToString(make([]byte, 32)))},
	}}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if a := s.Send(ctx, d); a.Failure != FailureNetwork {
		t.Fatalf("network timeout: %+v", a)
	}
}

type fixedSignature string

func (s fixedSignature) Sign(string, string, time.Time, []byte) (string, error) {
	return string(s), nil
}

func TestLibrarySigner(t *testing.T) {
	signer, err := standard.NewWebhookAsymmetricSigner("whsk_" + base64.StdEncoding.EncodeToString(make([]byte, ed25519.SeedSize)))
	if err != nil {
		t.Fatal(err)
	}
	v, err := standard.NewWebhookAsymmetric("ep", []string{signer.PublicKey()})
	if err != nil {
		t.Fatal(err)
	}
	var nilSigner *standard.WebhookAsymmetricSigner
	for _, cfg := range []HTTPConfig{{AsymmetricSigner: nilSigner}, {Timeout: -1}, {AsymmetricSigner: signer, SignDigest: Ed25519Signer(nil)}} {
		if _, err := NewHTTPSender(cfg); err == nil {
			t.Fatal("invalid sender configuration")
		}
	}
	d := &Delivery{Event: Event{ID: "msg", Tenant: "a", Payload: []byte("{ }\n")}, Endpoint: Endpoint{ID: "ep", URL: "https://example.org", Scheme: SchemeV2a}}
	client, err := NewHTTPSender(HTTPConfig{AsymmetricSigner: signer})
	if err != nil {
		t.Fatal(err)
	}
	var calls int
	client.transport = transportFunc(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		calls++
		body, err := io.ReadAll(r.Body)
		if err != nil || v.Verify(body, r.Header) != nil {
			t.Fatal("invalid v2a signature", err)
		}
		return &http.Response{StatusCode: 204, Body: http.NoBody}, nil
	})
	if a := client.Send(t.Context(), d); a.StatusCode != 204 {
		t.Fatal(a)
	}
	for _, bad := range []fixedSignature{"v1,abc", "v2a,AAAA", "v2a," + fixedSignature(strings.Repeat("A", 88))} {
		client.asymmetric = bad
		if a := client.Send(t.Context(), d); a.Failure != FailureSigning {
			t.Fatal(a)
		}
	}
	if calls != 1 {
		t.Fatal("sent a malformed v2a header")
	}
}

type readUntilCanceled struct{ ctx context.Context }

func (r readUntilCanceled) Read([]byte) (int, error) {
	<-r.ctx.Done()
	return 0, r.ctx.Err()
}

func TestHTTPSenderBudgets(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, err := NewHTTPSender(HTTPConfig{Timeout: 2 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
		defer cancel()
		d := &Delivery{Event: Event{ID: "msg", Tenant: "a"}, Endpoint: Endpoint{ID: "ep", URL: "https://example.org", Scheme: SchemeV1, Secrets: []Secret{NewSecret(GenerateSecret())}}}
		s.transport = transportFunc(func(r *http.Request) (*http.Response, error) {
			<-r.Context().Done()
			return nil, r.Context().Err()
		})
		if a := s.Send(ctx, d); a.Failure != FailureNetwork || a.Duration != s.Timeout() {
			t.Fatal("long parent deadline extended request", a)
		}
		for _, size := range []int64{5, -1, 1 << 20} {
			s.transport = transportFunc(func(r *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: 202, ProtoMajor: 1, ContentLength: size, Body: io.NopCloser(readUntilCanceled{r.Context()})}, nil
			})
			a := s.Send(ctx, d)
			if a.StatusCode != 202 || a.Duration > 50*time.Millisecond || size != 5 && a.Duration != 0 {
				t.Fatal("slow body held a receipt", size, a)
			}
		}
	})
}
