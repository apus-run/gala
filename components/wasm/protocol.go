package wasm

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/apus-run/gala/pkg/ssrf"
)

const (
	maxRequests = 8
	maxResponse = 1 << 20
	maxTotal    = 4 << 20
	stderrLimit = 64 << 10
)

// Each instance has its own streams and counters. A complete stdout request
// synchronously fills stdin before the next guest read, without pipe workers.
type streams struct {
	ctx         context.Context
	cancel      context.CancelFunc
	client      *http.Client
	in          bytes.Buffer
	out         bytes.Buffer
	final       json.RawMessage
	remaining   int64
	diagnostics int
	requests    int
	fetched     int64
	err         error
}

func newStreams(ctx context.Context, cancel context.CancelFunc, input json.RawMessage, limit int64, client *http.Client) *streams {
	s := &streams{ctx: ctx, cancel: cancel, remaining: limit, client: client}
	if client == nil {
		s.in.Write(input)
	} else {
		s.in.WriteString(`{"type":"input","value":`)
		// The input may contain formatting newlines.
		_ = json.Compact(&s.in, input)
		s.in.WriteString("}\n")
	}
	return s
}

func (s *streams) fail(err error) (int, error) {
	if s.err == nil {
		s.err = err
		s.cancel()
	}
	return 0, s.err
}

type stderr struct{ *streams }

func (s stderr) Write(p []byte) (int, error) {
	if len(p) > stderrLimit-s.diagnostics {
		return s.fail(ErrLimit)
	}
	s.diagnostics += len(p)
	return len(p), nil
}

func (s *streams) Write(p []byte) (int, error) {
	if s.err != nil {
		return 0, s.err
	}
	if int64(len(p)) > s.remaining {
		return s.fail(ErrLimit)
	}
	s.remaining -= int64(len(p))
	if s.client == nil {
		return s.out.Write(p)
	}
	n := len(p)
	for len(p) > 0 {
		if s.final != nil {
			return s.fail(ErrProtocol)
		}
		line, rest, complete := bytes.Cut(p, []byte{'\n'})
		s.out.Write(line)
		if complete {
			if err := s.frame(s.out.Bytes()); err != nil {
				return s.fail(err)
			}
			s.out.Reset()
		}
		p = rest
	}
	return n, nil
}

func (s *streams) frame(line []byte) error {
	if s.final != nil || s.in.Len() != 0 || !jsontext.Value(line).IsValid() {
		return ErrProtocol
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(line, &fields); err != nil || len(fields) != 2 {
		return ErrProtocol
	}
	var kind string
	if json.Unmarshal(fields["type"], &kind) != nil {
		return ErrProtocol
	}
	switch kind {
	case "result":
		s.final = fields["value"]
		if len(s.final) == 0 {
			return ErrProtocol
		}
		return nil
	case "host_fetch":
		var target string
		if json.Unmarshal(fields["url"], &target) != nil || target == "" {
			return ErrProtocol
		}
		return s.fetch(target)
	default:
		return ErrProtocol
	}
}

func (s *streams) fetch(target string) error {
	if s.requests >= maxRequests || s.fetched >= maxTotal {
		return ErrLimit
	}
	s.requests++
	req, err := http.NewRequestWithContext(s.ctx, http.MethodGet, target, nil)
	if err != nil || !strings.EqualFold(req.URL.Scheme, "https") {
		return ErrFetch
	}
	resp, err := s.client.Do(req)
	if err != nil {
		if cause := s.ctx.Err(); cause != nil {
			return cause
		}
		return ErrFetch
	}
	defer resp.Body.Close()
	// A 101 body owns the upgraded connection. Reading it can outlive
	// both the request context and the client timeout.
	if resp.StatusCode == http.StatusSwitchingProtocols || resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return ErrFetch
	}
	body, err := ssrf.ReadBody(resp.Body, min(maxResponse, maxTotal-s.fetched))
	if errors.Is(err, ssrf.ErrResponseTooLarge) {
		return ErrLimit
	}
	if s.ctx.Err() != nil {
		return s.ctx.Err()
	}
	if err != nil {
		return ErrFetch
	}
	s.fetched += int64(len(body))
	s.in.WriteString(`{"type":"fetch_result","status":`)
	s.in.WriteString(strconv.Itoa(resp.StatusCode))
	s.in.WriteString(`,"body":"`)
	s.in.WriteString(base64.StdEncoding.EncodeToString(body))
	s.in.WriteString("\"}\n")
	return nil
}

func (s *streams) result() (json.RawMessage, error) {
	if s.err != nil {
		return nil, s.err
	}
	if s.client != nil {
		if s.final == nil || s.out.Len() != 0 {
			return nil, ErrProtocol
		}
		return s.final, nil
	}
	output := s.out.Bytes()
	if !jsontext.Value(output).IsValid() {
		return nil, ErrProtocol
	}
	return bytes.TrimSpace(output), nil
}
