package api

import (
	"errors"
	"net/http"
	"testing"

	"github.com/apus-run/gala/pkg/errorsx"
)

func TestFailSeparatesPublicMessageFromDiagnostic(t *testing.T) {
	cause := errors.New("private storage detail")
	for _, tc := range []struct {
		err  error
		code int
		msg  string
	}{
		{errorsx.BadRequest("BAD_UPLOAD").WithMessage("invalid upload").WithCause(cause), 400, "invalid upload"},
		{errorsx.New(413, "FILE_TOO_LARGE").WithCause(cause), 413, http.StatusText(413)},
		{cause, 500, http.StatusText(500)},
	} {
		result, err := fail(tc.err)
		if err != tc.err || result.Code != tc.code || result.Msg != tc.msg {
			t.Errorf("fail(%v) = %+v, %v", tc.err, result, err)
		}
	}
}
