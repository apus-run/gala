package wasm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

func protocol(t *testing.T, rt roundTrip) *streams {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	s := newStreams(ctx, cancel, []byte("{\n \"x\":1\n}"), 1<<20, &http.Client{Transport: rt})
	if got := s.in.String(); got != "{\"type\":\"input\",\"value\":{\"x\":1}}\n" {
		t.Fatal(got)
	}
	s.in.Reset()
	return s
}

func TestInvalidFrames(t *testing.T) {
	for _, frame := range []string{
		"", "[]", "{}", `{"type":"result","value":true,"unknown":1}`, `{"type":"result","other":true}`,
		`{"type":1,"value":true}`, `{"type":"result","type":"host_fetch","url":"x"}`,
		`{"type":"host_fetch","url":null}`, `{"type":"bad","url":true}`,
		`{"type":"result","value":true}` + "\n" + `{"type":"result","value":false}`,
	} {
		s := protocol(t, nil)
		if _, err := s.Write([]byte(frame + "\n")); !errors.Is(err, ErrProtocol) {
			t.Errorf("%q: %v", frame, err)
		}
		if _, err := s.Write([]byte("x")); !errors.Is(err, ErrProtocol) {
			t.Fatal(err)
		}
	}
	s := protocol(t, nil)
	s.Write([]byte(`{"type":"result","value":1}`))
	if _, err := s.result(); !errors.Is(err, ErrProtocol) {
		t.Fatal(err)
	}
	if _, err := s.Write([]byte("\n")); err != nil {
		t.Fatal(err)
	}
	out, err := s.result()
	if err != nil || string(out) != "1" {
		t.Fatal(string(out), err)
	}
	s.Write([]byte("x"))
	if _, err := s.result(); !errors.Is(err, ErrProtocol) {
		t.Fatal(err)
	}
}

const fetchFrame = "{\"type\":\"host_fetch\",\"url\":\"https://one.test/\"}\n"

func TestFetchBounds(t *testing.T) {
	for _, tc := range []struct {
		name            string
		size, successes int
	}{
		{"count", 1, 8}, {"size", maxResponse + 1, 0}, {"total", maxResponse, 4}, {"remaining", maxResponse - 1, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			data := bytes.Repeat([]byte{1}, tc.size)
			s := protocol(t, func(r *http.Request) (*http.Response, error) {
				calls++
				return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(data))}, nil
			})
			for range tc.successes {
				if _, err := s.Write([]byte(fetchFrame)); err != nil {
					t.Fatal(err)
				}
				if !json.Valid(s.in.Bytes()) {
					t.Fatal("malformed fetch response")
				}
				s.in.Reset()
			}
			if _, err := s.Write([]byte(fetchFrame)); !errors.Is(err, ErrLimit) {
				t.Fatal(err)
			}
			if (tc.name == "count" || tc.name == "total") && calls != tc.successes {
				t.Fatal("issued extra fetch")
			}
		})
	}
}

func TestFetchFailure(t *testing.T) {
	for _, url := range []string{"http://one.test", "https://["} {
		if err := protocol(t, nil).fetch(url); !errors.Is(err, ErrFetch) {
			t.Fatal(err)
		}
	}
	for _, status := range []int{0, 200, 302} {
		s := protocol(t, func(*http.Request) (*http.Response, error) {
			if status == 0 {
				return nil, errors.New("private details")
			}
			return &http.Response{StatusCode: status, Body: io.NopCloser(iotest.ErrReader(io.ErrUnexpectedEOF))}, nil
		})
		if _, err := s.Write([]byte(fetchFrame)); !errors.Is(err, ErrFetch) {
			t.Fatal(err)
		}
	}
	s := protocol(t, func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(""))}, nil
	})
	if _, err := s.Write([]byte(fetchFrame + fetchFrame)); !errors.Is(err, ErrProtocol) {
		t.Fatal("unread response")
	}
}

func TestStderrHasIndependentCumulativeLimit(t *testing.T) {
	s := protocol(t, nil)
	w := stderr{s}
	before := s.remaining
	for _, size := range []int{stderrLimit - 1, 1} {
		if n, err := w.Write(make([]byte, size)); n != size || err != nil {
			t.Fatalf("stderr write of %d bytes = %d, %v", size, n, err)
		}
	}
	if s.remaining != before || s.out.Len() != 0 || s.ctx.Err() != nil {
		t.Fatal("stderr affected stdout or canceled the guest at the limit")
	}
	if n, err := w.Write([]byte("x")); n != 0 || !errors.Is(err, ErrLimit) || s.ctx.Err() == nil {
		t.Fatalf("over-limit stderr = %d, %v, context = %v", n, err, s.ctx.Err())
	}
	if out, err := s.result(); out != nil || !errors.Is(err, ErrLimit) {
		t.Fatalf("result after stderr overflow = %q, %v", out, err)
	}
}

type cancelingBody struct {
	cancel context.CancelFunc
	closed bool
}

func (b *cancelingBody) Read([]byte) (int, error) {
	b.cancel()
	return 0, io.ErrUnexpectedEOF
}

func (b *cancelingBody) Close() error {
	b.closed = true
	return nil
}

func TestFetchCanceledWhileReadingBody(t *testing.T) {
	body := new(cancelingBody)
	s := protocol(t, func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: body}, nil
	})
	body.cancel = s.cancel
	if _, err := s.Write([]byte(fetchFrame)); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled fetch = %v, want context.Canceled", err)
	}
	if !body.closed || s.in.Len() != 0 || s.fetched != 0 {
		t.Fatal("canceled fetch left an open body or partial response")
	}
}

func TestFetchRejectsUpgradeWithoutReading(t *testing.T) {
	// An upgraded connection can stay open indefinitely without sending data.
	release := make(chan struct{})
	peer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Connection", "Upgrade")
		w.Header().Set("Upgrade", "test")
		w.WriteHeader(http.StatusSwitchingProtocols)
		w.(http.Flusher).Flush()
		<-release
		panic(http.ErrAbortHandler)
	}))
	defer peer.Close()
	defer close(release)
	s := protocol(t, nil)
	s.client = peer.Client()
	done := make(chan error, 1)
	go func() { done <- s.fetch(peer.URL) }()
	select {
	case err := <-done:
		if err != ErrFetch || s.in.Len() != 0 {
			t.Fatalf("unexpected result: %v, %q", err, s.in.String())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("fetch waited for bytes from an upgraded connection")
	}
}

func TestRejectBytesAfterFinalImmediately(t *testing.T) {
	const result = "{\"type\":\"result\",\"value\":1}\n"
	for _, sameWrite := range []bool{false, true} {
		s := protocol(t, nil)
		suffix := "x"
		if sameWrite {
			suffix = result + suffix
		} else if _, err := s.Write([]byte(result)); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Write([]byte(suffix)); !errors.Is(err, ErrProtocol) || s.ctx.Err() == nil {
			t.Fatalf("sameWrite=%v err=%v", sameWrite, err)
		}
	}
}
