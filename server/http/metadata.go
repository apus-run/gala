package http

import (
	"net/http"
	"strings"

	"github.com/apus-run/gala/server"
)

// WithOutgoingMetadata prepares a downstream request with the outgoing values in its context.
// Explicit request headers take precedence. The input request and its headers are left untouched.
// WithOutgoingMetadata 将上下文中的出站值写入下游请求，显式设置的请求头优先。
// 传入的请求及其请求头不会被修改。
func WithOutgoingMetadata(req *http.Request) *http.Request {
	md := server.OutgoingMetadataFromContext(req.Context())
	if len(md) == 0 {
		return req
	}
	for key := range req.Header {
		delete(md, strings.ToLower(key))
	}
	if len(md) == 0 {
		return req
	}
	outgoing := req.Clone(req.Context())
	if outgoing.Header == nil {
		outgoing.Header = make(http.Header)
	}
	for k, vs := range md {
		outgoing.Header[http.CanonicalHeaderKey(k)] = vs
	}
	return outgoing
}
