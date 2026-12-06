package http

import (
	"net/http"
	"testing"

	"google.golang.org/grpc/codes"
)

func TestToGRPCCode(t *testing.T) {
	tests := []struct {
		httpCode int
		want     codes.Code
	}{
		{http.StatusOK, codes.OK},
		{http.StatusBadRequest, codes.InvalidArgument},
		{http.StatusUnprocessableEntity, codes.InvalidArgument},
		{http.StatusUnauthorized, codes.Unauthenticated},
		{http.StatusForbidden, codes.PermissionDenied},
		{http.StatusNotFound, codes.NotFound},
		{http.StatusRequestTimeout, codes.DeadlineExceeded},
		{http.StatusGatewayTimeout, codes.DeadlineExceeded},
		{http.StatusConflict, codes.Aborted},
		{http.StatusPreconditionFailed, codes.FailedPrecondition},
		{http.StatusTooManyRequests, codes.ResourceExhausted},
		{http.StatusInternalServerError, codes.Internal},
		{http.StatusNotImplemented, codes.Unimplemented},
		{http.StatusBadGateway, codes.Unavailable},
		{http.StatusServiceUnavailable, codes.Unavailable},
		{ClientClosed, codes.Canceled},
		{http.StatusTeapot, codes.Unknown},
	}

	for _, tt := range tests {
		if got := ToGRPCCode(tt.httpCode); got != tt.want {
			t.Errorf("ToGRPCCode(%d) = %v, want %v", tt.httpCode, got, tt.want)
		}
	}
}

func TestFromGRPCCode(t *testing.T) {
	tests := []struct {
		grpcCode codes.Code
		want     int
	}{
		{codes.OK, http.StatusOK},
		{codes.Canceled, ClientClosed},
		{codes.Unknown, http.StatusInternalServerError},
		{codes.InvalidArgument, http.StatusBadRequest},
		{codes.DeadlineExceeded, http.StatusGatewayTimeout},
		{codes.NotFound, http.StatusNotFound},
		{codes.AlreadyExists, http.StatusConflict},
		{codes.PermissionDenied, http.StatusForbidden},
		{codes.Unauthenticated, http.StatusUnauthorized},
		{codes.ResourceExhausted, http.StatusTooManyRequests},
		{codes.FailedPrecondition, http.StatusBadRequest},
		{codes.Aborted, http.StatusConflict},
		{codes.OutOfRange, http.StatusBadRequest},
		{codes.Unimplemented, http.StatusNotImplemented},
		{codes.Internal, http.StatusInternalServerError},
		{codes.Unavailable, http.StatusServiceUnavailable},
		{codes.DataLoss, http.StatusInternalServerError},
		{codes.Code(999), http.StatusInternalServerError},
	}

	for _, tt := range tests {
		if got := FromGRPCCode(tt.grpcCode); got != tt.want {
			t.Errorf("FromGRPCCode(%v) = %d, want %d", tt.grpcCode, got, tt.want)
		}
	}
}

func TestDefaultConverterNilFallback(t *testing.T) {
	orig := DefaultConverter
	defer func() { DefaultConverter = orig }()

	DefaultConverter = nil
	if got := ToGRPCCode(http.StatusNotFound); got != codes.NotFound {
		t.Fatalf("ToGRPCCode with nil DefaultConverter = %v, want %v", got, codes.NotFound)
	}
	if got := FromGRPCCode(codes.NotFound); got != http.StatusNotFound {
		t.Fatalf("FromGRPCCode with nil DefaultConverter = %d, want %d", got, http.StatusNotFound)
	}
}
