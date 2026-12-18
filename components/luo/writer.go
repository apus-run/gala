package luo

import (
	"bufio"
	"io"
	"net"
	"net/http"
)

// responseTracker records whether a response has already started writing to the wire.
// It preserves Flush, FlushError, Hijack, ReadFrom, and http.ResponseController Unwrap support
// so streaming, SSE, and WebSocket handlers continue to work normally.
// responseTracker 记录响应是否已开始写出，同时保留 Flush、FlushError、Hijack、ReadFrom
// 与 http.ResponseController 的 Unwrap 能力，不破坏流式、SSE 与 WebSocket 处理器。
type responseTracker struct {
	http.ResponseWriter
	started bool
}

func (t *responseTracker) WriteHeader(code int) {
	if code >= http.StatusOK || code == http.StatusSwitchingProtocols {
		t.started = true
	}
	t.ResponseWriter.WriteHeader(code)
}

func (t *responseTracker) Write(b []byte) (int, error) {
	t.started = true
	return t.ResponseWriter.Write(b)
}

func (t *responseTracker) ReadFrom(src io.Reader) (int64, error) {
	if readerFrom, ok := t.ResponseWriter.(io.ReaderFrom); ok {
		n, err := readerFrom.ReadFrom(src)
		if n > 0 {
			t.started = true
		}
		return n, err
	}
	// Use Write to track actual response writes without recursively calling ReadFrom.
	// An empty copy makes no writes and leaves the response available for onError.
	return io.Copy(struct{ io.Writer }{t}, src)
}

func (t *responseTracker) Flush() {
	_ = t.FlushError()
}

func (t *responseTracker) FlushError() error {
	err := http.NewResponseController(t.ResponseWriter).Flush()
	if err == nil {
		t.started = true
	}
	return err
}

func (t *responseTracker) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, rw, err := http.NewResponseController(t.ResponseWriter).Hijack()
	if err == nil {
		t.started = true
	}
	return conn, rw, err
}

// Unwrap lets http.ResponseController reach the underlying ResponseWriter.
// Unwrap 让 http.ResponseController 能访问原始 ResponseWriter。
func (t *responseTracker) Unwrap() http.ResponseWriter {
	return t.ResponseWriter
}

// discardWriter absorbs headers and writes after a response has already started.
// discardWriter 在响应已开始后吸收后续的头和写入，防止二次写响应破坏输出。
type discardWriter struct {
	header http.Header
}

func (d *discardWriter) Header() http.Header         { return d.header }
func (d *discardWriter) WriteHeader(int)             {}
func (d *discardWriter) Write(b []byte) (int, error) { return len(b), nil }
