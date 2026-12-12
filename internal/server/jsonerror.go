package server

import (
	"encoding/json"
	"net/http"
)

// The error codes of a JSON route (ADR 0062). A client decides by the code
// and by recorded, never by the HTTP status class.
const (
	jsonCodeInvalidArgument   = "invalid_argument"
	jsonCodeUnauthenticated   = "unauthenticated"
	jsonCodePermissionDenied  = "permission_denied"
	jsonCodeNotFound          = "not_found"
	jsonCodeMethodNotAllowed  = "method_not_allowed"
	jsonCodeResourceExhausted = "resource_exhausted"
	jsonCodeUnavailable       = "unavailable"
	jsonCodeDeadlineExceeded  = "deadline_exceeded"
	jsonCodeInternal          = "internal"
)

// requestIDHeader carries the request ID that the server mints.
const requestIDHeader = "X-Request-ID"

// jsonError is the one error form of a JSON route. The message comes from a
// fixed table and never from the text of an internal error.
type jsonError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	// RequestID is the ID that the server minted for this request.
	RequestID string `json:"request_id,omitempty"`
	// Recorded is true only when a Command Receipt records this refusal
	// for this actor and command ID.
	Recorded bool `json:"recorded,omitempty"`
}

// writeJSONError writes the error form with its status. It writes the
// headers of every JSON response first.
func writeJSONError(response http.ResponseWriter, status int, body jsonError) {
	encoded, err := json.Marshal(body)
	if err != nil {
		encoded = []byte(`{"code":"internal","message":"request failed"}`)
		status = http.StatusInternalServerError
	}
	header := response.Header()
	header.Del("Content-Length")
	header.Set("Content-Type", "application/json")
	header.Set("Cache-Control", "no-store")
	header.Set("X-Content-Type-Options", "nosniff")
	if body.RequestID != "" {
		header.Set(requestIDHeader, body.RequestID)
	}
	response.WriteHeader(status)
	_, _ = response.Write(append(encoded, '\n'))
}

// jsonCodeForStatus returns the code of an error that a step before the
// handler raises with only a status.
func jsonCodeForStatus(status int) string {
	switch status {
	case http.StatusBadRequest, http.StatusUnsupportedMediaType:
		return jsonCodeInvalidArgument
	case http.StatusUnauthorized:
		return jsonCodeUnauthenticated
	case http.StatusForbidden:
		return jsonCodePermissionDenied
	case http.StatusNotFound:
		return jsonCodeNotFound
	case http.StatusMethodNotAllowed:
		return jsonCodeMethodNotAllowed
	case http.StatusRequestEntityTooLarge:
		return jsonCodeResourceExhausted
	case http.StatusServiceUnavailable:
		return jsonCodeUnavailable
	case http.StatusGatewayTimeout:
		return jsonCodeDeadlineExceeded
	default:
		return jsonCodeInternal
	}
}
