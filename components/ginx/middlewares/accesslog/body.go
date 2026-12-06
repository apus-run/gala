package accesslog

import (
	"bytes"
	"io"
	"net/http"
)

// PeekBody returns a copy of up to maxBytes from the current position of r.Body.
// Subsequent reads see the same bytes and any read error. Closing r.Body closes
// the original stream. A missing body or a nonpositive limit returns nil, nil.
// PeekBody 预读请求体前缀，后续读取仍可取得原始数据和读取错误。
func PeekBody(r *http.Request, maxBytes int64) ([]byte, error) {
	if maxBytes <= 0 || r == nil || r.Body == nil || r.Body == http.NoBody {
		return nil, nil
	}

	body, ok := r.Body.(*peekedBody)
	if !ok {
		body = &peekedBody{ReadCloser: r.Body}
		r.Body = body
	}
	if remaining := maxBytes - int64(body.prefix.Len()); remaining > 0 && body.readErr == nil {
		n, err := body.prefix.ReadFrom(io.LimitReader(body.ReadCloser, remaining))
		body.readErr = err
		if err == nil && n < remaining {
			body.readErr = io.EOF
		}
	}

	prefix := body.prefix.Bytes()
	if int64(len(prefix)) > maxBytes {
		return bytes.Clone(prefix[:maxBytes]), nil
	}
	preview := bytes.Clone(prefix)
	if body.readErr == io.EOF {
		return preview, nil
	}
	return preview, body.readErr
}

type peekedBody struct {
	io.ReadCloser
	prefix  bytes.Buffer
	readErr error // delivered after the last buffered byte
}

func (b *peekedBody) Read(p []byte) (int, error) {
	if b.prefix.Len() == 0 && b.readErr == nil {
		return b.ReadCloser.Read(p)
	}
	n := copy(p, b.prefix.Next(len(p)))
	if b.prefix.Len() > 0 || len(p) == 0 {
		return n, nil
	}
	err := b.readErr
	b.prefix = bytes.Buffer{}
	b.readErr = nil
	return n, err
}
