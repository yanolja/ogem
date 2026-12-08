package server

import (
	"errors"
	"io"
	"math"
	"mime/multipart"
	"net/http"

	"github.com/goccy/go-json"

	"github.com/yanolja/ogem/files"
)

// Closed request body-size tiers enforced across all HTTP handlers.
const (
	// maxControlBodyBytes caps control-plane JSON payloads (/v1/keys).
	maxControlBodyBytes int64 = 64 << 10 // 64 KiB
	// maxEstimateBodyBytes caps unauthenticated /v1/cost/estimate and /v1/fine_tuning/jobs JSON payloads.
	maxEstimateBodyBytes int64 = 1 << 20 // 1 MiB
	// maxInferenceBodyBytes caps inference JSON payloads and multipart uploads.
	maxInferenceBodyBytes int64 = 32 << 20 // 32 MiB
)

// readBoundedBody wraps r.Body with http.MaxBytesReader enforcing limit and reads the full payload.
func readBoundedBody(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, error) {
	if r.Body == nil {
		return nil, errors.New("missing request body")
	}
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	return io.ReadAll(r.Body)
}

// writeBodyReadError writes 413 Request Entity Too Large when the request body exceeded the limit,
// and 400 Bad Request for all other body/form read errors.
func writeBodyReadError(w http.ResponseWriter, err error) {
	var maxBytesErr *http.MaxBytesError
	if errors.As(err, &maxBytesErr) || errors.Is(err, multipart.ErrMessageTooLarge) {
		http.Error(w, "Request body too large", http.StatusRequestEntityTooLarge)
		return
	}
	http.Error(w, "Invalid request body", http.StatusBadRequest)
}

// writeJSON sets the JSON Content-Type header and encodes v to w.
func writeJSON(w http.ResponseWriter, v any) error {
	w.Header().Set("Content-Type", "application/json")
	return json.NewEncoder(w).Encode(v)
}

func handleError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, files.ErrInvalidPurpose):
		http.Error(w, "Invalid request", http.StatusBadRequest)
		return
	case errors.Is(err, files.ErrAccessDenied):
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	case errors.Is(err, files.ErrNotFound):
		http.Error(w, "Not found", http.StatusNotFound)
		return
	}

	var badReqErr BadRequestError
	var unavailableErr UnavailableError
	var rateLimitErr RateLimitError
	var timeoutErr RequestTimeoutError
	var internalErr InternalServerError

	switch {
	case errors.As(err, &badReqErr):
		http.Error(w, "Invalid request", http.StatusBadRequest)
	case errors.As(err, &unavailableErr):
		http.Error(w, "No available endpoints", http.StatusServiceUnavailable)
	case errors.As(err, &rateLimitErr):
		http.Error(w, "Rate limit exceeded", http.StatusTooManyRequests)
	case errors.As(err, &timeoutErr):
		http.Error(w, "Request timed out", http.StatusRequestTimeout)
	case errors.As(err, &internalErr):
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	default:
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

// clampInt32 saturates n into the signed 32-bit integer range without overflow.
func clampInt32(n int64) int32 {
	if n > math.MaxInt32 {
		return math.MaxInt32
	}
	if n < math.MinInt32 {
		return math.MinInt32
	}
	return int32(n)
}
