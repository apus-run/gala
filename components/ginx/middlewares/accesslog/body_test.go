package accesslog

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/gin-gonic/gin"
)

type observedBody struct {
	source      *strings.Reader
	bytesRead   int
	lastReadErr error
	closeCalls  int
	closeErr    error
}

func (b *observedBody) Read(p []byte) (int, error) {
	n, err := b.source.Read(p)
	b.bytesRead += n
	// Return this error once, alongside the last bytes. The next read gets EOF.
	if n > 0 && b.source.Len() == 0 && b.lastReadErr != nil {
		err, b.lastReadErr = b.lastReadErr, nil
	}
	return n, err
}

func (b *observedBody) Close() error {
	b.closeCalls++
	return b.closeErr
}

func TestAllowReqBodyPeeksBeforeHandler(t *testing.T) {
	for _, tc := range []struct {
		name    string
		content string
		limit   int64
		wantLog string
		readErr error
	}{
		{"prefix", "abcdefghijkl", 4, "abcd", nil},
		{"partial read error", "part", 8, "part", errors.New("request interrupted")},
		{"zero limit", "abcdefghijkl", 0, "", nil},
		{"negative limit", "abcdefghijkl", -1, "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := &observedBody{source: strings.NewReader(tc.content), lastReadErr: tc.readErr}
			var logged string
			router := gin.New()
			router.Use(NewBuilder(func(_ context.Context, entry *AccessLog) {
				logged = entry.ReqBody
			}).AllowReqBody().MaxLength(tc.limit).Build())
			router.POST("/", func(c *gin.Context) {
				if body.bytesRead != len(tc.wantLog) {
					t.Errorf("bytes read before handler = %d, want %d", body.bytesRead, len(tc.wantLog))
				}
				data, err := io.ReadAll(c.Request.Body)
				if err != tc.readErr || string(data) != tc.content {
					t.Errorf("handler read = %q, %v, want %q, %v", data, err, tc.content, tc.readErr)
				}
				if err := c.Request.Body.Close(); err != nil {
					t.Errorf("close request body: %v", err)
				}
				c.Status(http.StatusNoContent)
			})

			response := httptest.NewRecorder()
			router.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/", body))
			if response.Code != http.StatusNoContent || logged != tc.wantLog {
				t.Errorf("status = %d, logged body = %q, want 204 and %q", response.Code, logged, tc.wantLog)
			}
			if body.closeCalls != 1 {
				t.Errorf("original body closed %d times, want 1", body.closeCalls)
			}
		})
	}
}

func TestPeekBodyReplaysErrorAtLimit(t *testing.T) {
	readErr := errors.New("read interrupted")
	closeErr := errors.New("close failed")
	body := &observedBody{source: strings.NewReader("part"), lastReadErr: readErr, closeErr: closeErr}
	r := httptest.NewRequest(http.MethodPost, "/", body)
	preview, err := PeekBody(r, 4)
	if string(preview) != "part" || err != readErr {
		t.Fatalf("peek = %q, %v, want part and the original read error", preview, err)
	}
	data, err := io.ReadAll(iotest.OneByteReader(r.Body))
	if string(data) != "part" || err != readErr {
		t.Errorf("downstream read = %q, %v, want part and the original read error", data, err)
	}
	if body.closeCalls != 0 {
		t.Fatalf("body was closed before the caller closed it")
	}
	if err := r.Body.Close(); err != closeErr || body.closeCalls != 1 {
		t.Errorf("Close = %v, called %d times, want original close error and one call", err, body.closeCalls)
	}
}

func TestPeekBodyFromCurrentPosition(t *testing.T) {
	body := &observedBody{source: strings.NewReader("abcdef")}
	r := httptest.NewRequest(http.MethodPost, "/", body)
	preview, err := PeekBody(r, 4)
	if string(preview) != "abcd" || err != nil {
		t.Fatalf("first peek = %q, %v", preview, err)
	}
	preview[0] = 'X'
	short, err := PeekBody(r, 2)
	if string(short) != "ab" || err != nil || body.bytesRead != 4 {
		t.Fatalf("shorter peek = %q, %v, source bytes read = %d", short, err, body.bytesRead)
	}
	first := make([]byte, 2)
	if _, err := io.ReadFull(r.Body, first); string(first) != "ab" || err != nil {
		t.Fatalf("first read = %q, %v", first, err)
	}
	rest, err := PeekBody(r, 10)
	if string(rest) != "cdef" || err != nil || body.bytesRead != 6 {
		t.Fatalf("peek after read = %q, %v, source bytes read = %d", rest, err, body.bytesRead)
	}
	data, err := io.ReadAll(r.Body)
	if string(data) != "cdef" || err != nil {
		t.Fatalf("remaining body = %q, %v", data, err)
	}
}

func TestPeekBodyWithoutBody(t *testing.T) {
	for _, body := range []io.ReadCloser{nil, http.NoBody} {
		r := &http.Request{Body: body}
		if got, err := PeekBody(r, 4); got != nil || err != nil || r.Body != body {
			t.Errorf("PeekBody with %T = %q, %v, body is now %T", body, got, err, r.Body)
		}
	}
}
