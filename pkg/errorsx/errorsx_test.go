package errorsx

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestNewAndStack(t *testing.T) {
	e := callA()
	var target *Error
	if !errors.As(e, &target) {
		t.Fatalf("expected *Error, got %T", e)
	}
	if target.Code != http.StatusInternalServerError || target.Status != "INTERNAL_SERVER" {
		t.Fatalf("unexpected error: %+v", target)
	}
	if len(target.Stack()) == 0 {
		t.Fatal("expected captured stack frames")
	}
	if !strings.Contains(target.Error(), "db connection error") {
		t.Fatalf("expected cause in Error(), got %q", target.Error())
	}
}

func callA() error { return callB() }
func callB() error { return callC() }
func callC() error {
	return InternalServer(StatusInternalServer).
		WithCause(fmt.Errorf("db connection error")).
		WithStack()
}

func TestErrorBuilders(t *testing.T) {
	e := New(400, "INVALID_PARAMS").
		WithMessage("Invalid username format").
		WithDetails(map[string]string{
			"field":  "username",
			"format": "letters followed by 6 digits",
		})

	if e.Code != 400 || e.HTTPStatus() != 400 || e.Status != "INVALID_PARAMS" || e.Message != "Invalid username format" {
		t.Fatalf("unexpected error: %+v", e)
	}
	details := e.Details.(map[string]string)
	if details["field"] != "username" || details["format"] != "letters followed by 6 digits" {
		t.Fatalf("unexpected details: %+v", e.Details)
	}
}

func TestWithRequestIDAndUserID(t *testing.T) {
	e := BadRequest(StatusBadRequest).WithRequestID("req-1").WithUserID("usr-2")
	details := e.Details.(map[string]string)
	if details["X-Request-ID"] != "req-1" || details["X-User-ID"] != "usr-2" {
		t.Fatalf("unexpected details: %+v", details)
	}
}

func TestWithCause(t *testing.T) {
	originalErr := fmt.Errorf("db connection error")
	e := New(500, "DB_ERROR").
		WithCause(originalErr).
		WithStack()

	if e.cause != originalErr {
		t.Errorf("unexpected cause: %+v", e.cause)
	}
	if len(e.stack) == 0 {
		t.Error("stack trace should not be empty")
	}
}

func TestKV(t *testing.T) {
	e := New(400, "PARSE_ERROR").
		WithMessage("JSON parsing failed").
		KV("input", "{invalid: json}").
		KV("service", "user-api")

	details := e.Details.(map[string]string)
	if details["input"] != "{invalid: json}" || details["service"] != "user-api" {
		t.Errorf("unexpected metadata: %+v", e.Details)
	}
}

func TestKVOddPairsAndEmptyDoesNothing(t *testing.T) {
	e := New(400, "PARSE_ERROR").KV("input").KV()
	if e.Details != nil {
		t.Fatalf("expected odd/empty key-value pairs to leave details unchanged, got %+v", e.Details)
	}
}

func TestKVWithTypedNilMapDoesNotPanic(t *testing.T) {
	var nilMap map[string]string
	e := New(400, "PARSE_ERROR").WithDetails(nilMap).KV("k", "v")
	details, ok := e.Details.(map[string]string)
	if !ok || details["k"] != "v" {
		t.Fatalf("expected KV to initialize nil map, got %#v", e.Details)
	}
}

func TestKVWithNonMapDetailsDoesNotPanic(t *testing.T) {
	e := New(400, "X").WithDetails([]string{"a"}).KV("k", "v")
	if got, ok := e.Details.([]string); !ok || len(got) != 1 {
		t.Fatalf("details were overwritten: %#v", e.Details)
	}
}

func TestFormat(t *testing.T) {
	cause := errors.New("root cause")
	e := NotFound("USER_NOT_FOUND").
		WithMessage("user not found").
		KV("user_id", "42").
		WithCause(cause)

	concise := fmt.Sprintf("%v", e)
	if concise != e.Error() {
		t.Fatalf("%%v = %q, want %q", concise, e.Error())
	}
	if strings.Contains(concise, "stack:") {
		t.Fatalf("%%v should not include stack, got %q", concise)
	}

	if got := fmt.Sprintf("%s", e); got != e.Error() {
		t.Fatalf("%%s = %q, want %q", got, e.Error())
	}

	if got := fmt.Sprintf("%q", e); got != fmt.Sprintf("%q", e.Error()) {
		t.Fatalf("%%q = %q, want quoted error", got)
	}

	verbose := fmt.Sprintf("%+v", e)
	for _, want := range []string{"code: 404", "status: USER_NOT_FOUND", "message: user not found", "details:", "cause: root cause", "stack:"} {
		if !strings.Contains(verbose, want) {
			t.Fatalf("%%+v missing %q in %q", want, verbose)
		}
	}

	var nilErr *Error
	if got := fmt.Sprintf("%v", nilErr); got != "<nil>" {
		t.Fatalf("nil %%v = %q, want <nil>", got)
	}
	if got := fmt.Sprintf("%+v", nilErr); got != "<nil>" {
		t.Fatalf("nil %%+v = %q, want <nil>", got)
	}
	if got := fmt.Sprintf("%s", nilErr); got != "<nil>" {
		t.Fatalf("nil %%s = %q, want <nil>", got)
	}
	if got := fmt.Sprintf("%q", nilErr); got != `"<nil>"` {
		t.Fatalf("nil %%q = %q, want \"<nil>\"", got)
	}
}

func TestGRPCStatusAndRoundTrip(t *testing.T) {
	// Without Details: Status must still survive round-trip via ErrorInfo.
	e := New(404, "USER_NOT_FOUND").WithMessage("User not found")
	st := e.GRPCStatus()
	if st.Code() != codes.NotFound {
		t.Fatalf("expected codes.NotFound, got %v", st.Code())
	}
	if st.Message() != "User not found" {
		t.Fatalf("expected clean message without status prefix, got %q", st.Message())
	}

	roundTripped := FromError(st.Err())
	if roundTripped.Code != http.StatusNotFound || roundTripped.Status != "USER_NOT_FOUND" || roundTripped.Message != "User not found" {
		t.Fatalf("unexpected round-trip error: %+v", roundTripped)
	}
	if roundTripped.Details != nil {
		t.Fatalf("expected nil details after round-trip with empty metadata, got %#v", roundTripped.Details)
	}
	if roundTripped.Unwrap() == nil {
		t.Fatal("expected FromError on gRPC error to preserve cause")
	}
	// Calling KV on round-tripped error with empty metadata must not panic.
	roundTripped.KV("retry", "true")
	if roundTripped.Details.(map[string]string)["retry"] != "true" {
		t.Fatalf("unexpected details after KV: %#v", roundTripped.Details)
	}

	// With metadata Details.
	e2 := New(429, "RESOURCE_AVAILABILITY").
		WithMessage("Rate limited").
		WithDetails(map[string]string{
			"zone":  "us-east1-a",
			"limit": "100/m",
		})
	st2 := e2.GRPCStatus()
	details2 := st2.Details()
	if len(details2) != 1 {
		t.Fatalf("expected 1 detail, got %d", len(details2))
	}
	info := details2[0].(*errdetails.ErrorInfo)
	if info.Reason != "RESOURCE_AVAILABILITY" || info.Metadata["zone"] != "us-east1-a" {
		t.Fatalf("unexpected ErrorInfo: %+v", info)
	}

	// codes.OK with Details must NOT return nil status.
	okErr := Success(StatusOK).KV("trace", "abc")
	okStatus := okErr.GRPCStatus()
	if okStatus == nil || okStatus.Code() != codes.OK {
		t.Fatalf("expected non-nil OK status, got %v", okStatus)
	}

	// Nil receiver must not panic.
	var nilErr *Error
	if nilSt := nilErr.GRPCStatus(); nilSt == nil || nilSt.Code() != codes.OK {
		t.Fatalf("expected nil receiver GRPCStatus to return codes.OK, got %v", nilSt)
	}
}

func TestFromError(t *testing.T) {
	originalErr := fmt.Errorf("standard error")
	e := FromError(originalErr)

	if e.Code != http.StatusInternalServerError || e.Status != StatusInternalServer || e.Message != "standard error" {
		t.Errorf("unexpected error: %+v", e)
	}
	if e.cause != originalErr {
		t.Errorf("unexpected cause: %+v", e.cause)
	}
}

func TestFromErrorRespectsStackConfig(t *testing.T) {
	origEnable, origDepth := EnableStackCapture, StackDepth
	defer func() {
		EnableStackCapture, StackDepth = origEnable, origDepth
	}()

	EnableStackCapture = false
	e := FromError(errors.New("plain"))
	if len(e.Stack()) != 0 {
		t.Fatalf("expected no stack when EnableStackCapture=false, got %v", e.Stack())
	}

	EnableStackCapture = true
	StackDepth = 0 // unlimited
	eUnlimited := FromError(errors.New("plain"))
	if len(eUnlimited.Stack()) == 0 {
		t.Fatal("expected unlimited stack when StackDepth=0")
	}

	StackDepth = -1 // negative must not panic
	eNeg := FromError(errors.New("plain"))
	if len(eNeg.Stack()) != 0 {
		t.Fatalf("expected nil stack when StackDepth<0, got %v", eNeg.Stack())
	}
}

func TestFromErrorWithCustomError(t *testing.T) {
	original := NotFound(StatusNotFound).WithMessage("user not found")
	wrapped := fmt.Errorf("wrap: %w", original)

	got := FromError(wrapped)
	if got != original {
		t.Fatalf("expected FromError to return original *Error, got %+v", got)
	}
}

func TestFromErrorWithGRPCError(t *testing.T) {
	st := status.New(codes.NotFound, "user not found")
	st, err := st.WithDetails(&errdetails.ErrorInfo{
		Reason: "USER_NOT_FOUND",
		Metadata: map[string]string{
			"user_id": "12345",
		},
	})
	if err != nil {
		t.Fatalf("failed to attach grpc details: %v", err)
	}

	got := FromError(st.Err())
	if got.Code != http.StatusNotFound {
		t.Fatalf("expected HTTP 404, got %d", got.Code)
	}
	if got.Status != "USER_NOT_FOUND" {
		t.Fatalf("expected USER_NOT_FOUND, got %s", got.Status)
	}
	if got.Details.(map[string]string)["user_id"] != "12345" {
		t.Fatalf("unexpected details: %+v", got.Details)
	}
}

func TestCodeAndStatus(t *testing.T) {
	if Code(nil) != http.StatusOK {
		t.Fatalf("expected nil error code to be 200, got %d", Code(nil))
	}
	if Status(nil) != "" {
		t.Fatalf("expected nil error status to be empty, got %q", Status(nil))
	}

	err := Forbidden(StatusForbidden)
	if Code(err) != http.StatusForbidden {
		t.Fatalf("expected forbidden code, got %d", Code(err))
	}
	if Status(err) != StatusForbidden {
		t.Fatalf("expected forbidden status, got %s", Status(err))
	}

	stdErr := errors.New("boom")
	if Code(stdErr) != http.StatusInternalServerError {
		t.Fatalf("expected 500 for standard error, got %d", Code(stdErr))
	}
	if Status(stdErr) != StatusInternalServer {
		t.Fatalf("expected %s for standard error, got %s", StatusInternalServer, Status(stdErr))
	}

	grpcErr := status.Error(codes.Unavailable, "down")
	if Code(grpcErr) != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 for gRPC Unavailable, got %d", Code(grpcErr))
	}
	if Status(grpcErr) != StatusGRPCError {
		t.Fatalf("expected %s for gRPC error without ErrorInfo, got %s", StatusGRPCError, Status(grpcErr))
	}
}

func TestErrorsIsAndUnwrap(t *testing.T) {
	cause := errors.New("db failed")
	err := DBReadError(StatusDBReadError).WithCause(cause)

	if !errors.Is(err, cause) {
		t.Fatal("expected errors.Is to match wrapped cause")
	}
	if !errors.Is(err, ErrDBReadError) {
		t.Fatal("expected errors.Is to match error template by code and status")
	}
	if errors.Is(err, ErrDBWriteError) {
		t.Fatal("did not expect DB read error to match DB write template")
	}

	wrapped := fmt.Errorf("layer: %w", err)
	if !errors.Is(wrapped, ErrDBReadError) {
		t.Fatal("expected errors.Is to match through fmt.Errorf wrap")
	}
}

func TestIsPredicatesWithCustomMessageAndWrap(t *testing.T) {
	tests := []struct {
		name string
		err  error
		pred func(error) bool
	}{
		{"Success", Success(StatusOK).WithMessage("custom"), IsSuccess},
		{"BadRequest", BadRequest("CUSTOM_BAD").WithMessage("custom"), IsBadRequest},
		{"Unauthorized", Unauthorized("CUSTOM_UNAUTH").WithMessage("custom"), IsUnauthorized},
		{"Forbidden", Forbidden("CUSTOM_FORBIDDEN").WithMessage("custom"), IsForbidden},
		{"NotFound", NotFound("USER_NOT_FOUND").WithMessage("user 1 missing"), IsNotFound},
		{"Conflict", Conflict("DUP").WithMessage("already exists"), IsConflict},
		{"InternalServer", InternalServer("BOOM").WithMessage("oops"), IsInternalServer},
		{"ServiceUnavailable", ServiceUnavailable("DOWN").WithMessage("maintenance"), IsServiceUnavailable},
		{"GatewayTimeout", GatewayTimeout("SLOW").WithMessage("upstream timeout"), IsGatewayTimeout},
		{"ClientClosed", ClientClosed(StatusClientClosed).WithMessage("cancelled"), IsClientClosed},
		{"TooManyRequests", TooManyRequests("LIMIT").WithMessage("slow down"), IsTooManyRequests},
		{"TokenInvalid", TokenInvalid(StatusTokenInvalid).WithMessage("bad jwt"), IsTokenInvalid},
		{"TokenExpired", TokenExpired(StatusTokenExpired).WithMessage("jwt expired"), IsTokenExpired},
		{"TokenInvalidSignature", TokenInvalidSignature(StatusTokenInvalidSig).WithMessage("bad sig"), IsTokenInvalidSignature},
		{"BindError", BindError(StatusBindError).WithMessage("json err"), IsBindError},
		{"InvalidArguments", InvalidArguments(StatusInvalidArgs).WithMessage("bad arg"), IsInvalidArguments},
		{"InvalidParams", InvalidParams(StatusInvalidParams).WithMessage("bad param"), IsInvalidParams},
		{"PanicError", PanicError(StatusPanicError).WithMessage("recovered"), IsPanicError},
		{"PageNotFound", PageNotFound(StatusPageNotFound).WithMessage("no page"), IsPageNotFound},
		{"DBReadError", DBReadError(StatusDBReadError).WithMessage("select failed"), IsDBReadError},
		{"DBWriteError", DBWriteError(StatusDBWriteError).WithMessage("insert failed"), IsDBWriteError},
		{"DBTransactionError", DBTransactionError(StatusDBTransactionError).WithMessage("commit failed"), IsDBTransactionError},
		{"PermissionDenied", PermissionDenied(StatusPermissionDenied).WithMessage("no access"), IsPermissionDenied},
		{"OperationFailed", OperationFailed(StatusOperationFailed).WithMessage("op failed"), IsOperationFailed},
		{"Unauthenticated", Unauthenticated(StatusUnauthenticated).WithMessage("login required"), IsUnauthenticated},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if !tt.pred(tt.err) {
				t.Fatalf("predicate failed on %v", tt.err)
			}
			wrapped := fmt.Errorf("wrap: %w", tt.err)
			if !tt.pred(wrapped) {
				t.Fatalf("predicate failed on wrapped %v", wrapped)
			}
			if tt.pred(nil) {
				t.Fatal("predicate must return false for nil")
			}
			if tt.pred(errors.New("plain")) {
				t.Fatal("predicate must return false for plain error")
			}
		})
	}
}

func TestClone(t *testing.T) {
	originalErr := fmt.Errorf("db connection error")
	e := New(500, "DB_ERROR").
		WithMessage("database failed").
		WithDetails(map[string]string{"operation": "read"}).
		WithCause(originalErr)

	cloned := e.Clone()
	if cloned == e {
		t.Fatal("clone should return a different Error instance")
	}
	if cloned.cause != originalErr {
		t.Fatalf("clone should preserve cause")
	}

	cloned.WithMessage("different message").KV("operation", "write")
	if e.Message != "database failed" {
		t.Fatalf("clone message mutation should not change original, got %q", e.Message)
	}
	if e.Details.(map[string]string)["operation"] != "read" {
		t.Fatalf("clone details mutation should not change original, got %+v", e.Details)
	}

	if len(e.stack) > 0 && len(cloned.stack) > 0 {
		cloned.stack[0] = "changed"
		if e.stack[0] == "changed" {
			t.Fatal("clone stack mutation should not change original")
		}
	}

	if (*Error)(nil).Clone() != nil {
		t.Fatal("nil clone should return nil")
	}
}

func TestCloneCopiesSupportedDetailsTypes(t *testing.T) {
	t.Run("map string string", func(t *testing.T) {
		e := New(400, "INVALID").WithDetails(map[string]string{"field": "name"})
		cloned := e.Clone()

		cloned.Details.(map[string]string)["field"] = "email"
		if e.Details.(map[string]string)["field"] != "name" {
			t.Fatalf("expected original details to be unchanged, got %+v", e.Details)
		}
	})

	t.Run("map string any", func(t *testing.T) {
		e := New(400, "INVALID").WithDetails(map[string]any{"field": "name"})
		cloned := e.Clone()

		cloned.Details.(map[string]any)["field"] = "email"
		if e.Details.(map[string]any)["field"] != "name" {
			t.Fatalf("expected original details to be unchanged, got %+v", e.Details)
		}
	})

	t.Run("string slice", func(t *testing.T) {
		e := New(400, "INVALID").WithDetails([]string{"name"})
		cloned := e.Clone()

		cloned.Details.([]string)[0] = "email"
		if e.Details.([]string)[0] != "name" {
			t.Fatalf("expected original details to be unchanged, got %+v", e.Details)
		}
	})
}

func TestCloneLeavesUnsupportedDetailsShared(t *testing.T) {
	type detail struct {
		Field string
	}

	d := &detail{Field: "name"}
	e := New(400, "INVALID").WithDetails(d)
	cloned := e.Clone()

	if cloned.Details != d {
		t.Fatalf("expected unsupported details to be copied by assignment")
	}
}

func TestPackageErrorTemplatesCloneBeforeMutation(t *testing.T) {
	cloned := ErrNotFound.Clone().
		WithMessage("user not found").
		KV("user_id", "12345")

	if cloned == ErrNotFound {
		t.Fatal("expected Clone to return a new instance")
	}
	if ErrNotFound.Message != "Not Found" {
		t.Fatalf("expected template message to remain unchanged, got %q", ErrNotFound.Message)
	}
	if ErrNotFound.Details != nil {
		t.Fatalf("expected template details to remain nil, got %+v", ErrNotFound.Details)
	}
}

func TestStatusConstantsBackTemplates(t *testing.T) {
	tests := []struct {
		name   string
		err    *Error
		status string
	}{
		{name: "ok", err: OK, status: StatusOK},
		{name: "not found", err: ErrNotFound, status: StatusNotFound},
		{name: "invalid params", err: ErrInvalidParams, status: StatusInvalidParams},
		{name: "db read", err: ErrDBReadError, status: StatusDBReadError},
		{name: "operation failed", err: ErrOperationFailed, status: StatusOperationFailed},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.err.Status != tt.status {
				t.Fatalf("expected status %s, got %s", tt.status, tt.err.Status)
			}
		})
	}
}

func TestEnableStackCapture(t *testing.T) {
	originalValue := EnableStackCapture
	defer func() { EnableStackCapture = originalValue }()

	EnableStackCapture = true
	e := New(500, "TEST_ERROR").WithStack()
	if len(e.stack) == 0 {
		t.Error("stack trace should not be empty when EnableStackCapture is true")
	}

	EnableStackCapture = false
	e = New(500, "TEST_ERROR").WithStack()
	if len(e.stack) != 0 {
		t.Error("stack trace should be empty when EnableStackCapture is false")
	}
}

func TestTypedNilErrorDoesNotPanic(t *testing.T) {
	var typedNil *Error
	var err error = typedNil

	if got := Code(err); got != http.StatusInternalServerError {
		t.Fatalf("Code(typed nil) = %d, want 500", got)
	}
	if got := Status(err); got != StatusInternalServer {
		t.Fatalf("Status(typed nil) = %q, want %q", got, StatusInternalServer)
	}
	if errors.Is(err, New(404, "NOT_FOUND")) {
		t.Fatal("typed nil must not match a real error")
	}
	if typedNil.WithMessage("x").WithDetails("d").KV("k", "v").WithCause(errors.New("c")).WithStack().Stack() != nil {
		t.Fatal("nil receiver chain should stay nil")
	}
}

func TestResultMustAndIgnore(t *testing.T) {
	okRes := Wrap(42, nil)
	if okRes.Err() != nil || okRes.Error() != nil || okRes.Value() != 42 || okRes.ValueOr(0) != 42 || okRes.Must() != 42 {
		t.Fatalf("unexpected ok Result: %+v", okRes)
	}
	var thenVal int
	okRes.Then(func(v int) { thenVal = v }).Then(nil).Catch(func(error) { t.Fatal("Catch should not run") })
	if thenVal != 42 {
		t.Fatalf("Then got %d, want 42", thenVal)
	}

	boom := errors.New("boom")
	errRes := Wrap(0, boom)
	if errRes.Err() != boom || errRes.ValueOr(7) != 7 {
		t.Fatalf("unexpected err Result: %+v", errRes)
	}
	var caught error
	errRes.Then(func(int) { t.Fatal("Then should not run") }).Catch(func(err error) { caught = err }).Catch(nil)
	if caught != boom {
		t.Fatalf("Catch got %v, want %v", caught, boom)
	}

	func() {
		defer func() {
			if r := recover(); r != boom {
				t.Fatalf("Must panic = %v, want %v", r, boom)
			}
		}()
		_ = errRes.Must()
	}()

	if Ignore("ok", boom) != "ok" {
		t.Fatal("Ignore should return value even when err != nil")
	}
	if Must("ok", nil) != "ok" {
		t.Fatal("Must should return value when err == nil")
	}
}
