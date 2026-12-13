package server

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"mime"
	"net/http"
	"strconv"
	"strings"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// The error codes of a JSON route (ADR 0062). A client decides by the code
// and by recorded, never by the HTTP status class.
const (
	jsonCodeInvalidArgument    = "invalid_argument"
	jsonCodeUnauthenticated    = "unauthenticated"
	jsonCodePermissionDenied   = "permission_denied"
	jsonCodeNotFound           = "not_found"
	jsonCodeMethodNotAllowed   = "method_not_allowed"
	jsonCodeAborted            = "aborted"
	jsonCodeFailedPrecondition = "failed_precondition"
	jsonCodeReloadRequired     = "reload_required"
	// jsonCodeControlGenerationStale refuses a Program command of an
	// earlier ownership state. It is answered only with recorded.
	jsonCodeControlGenerationStale = "control_generation_stale"
	// jsonCodeAccountMismatch refuses a command that names another Account
	// than the signed-in one. It is never recorded.
	jsonCodeAccountMismatch   = "account_mismatch"
	jsonCodeResourceExhausted = "resource_exhausted"
	jsonCodeMaintenance       = "maintenance"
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
	// Replayed is present on a recorded answer of a Program command: true
	// when the answer replays a Command Receipt from an earlier request.
	Replayed *bool `json:"replayed,omitempty"`
	// GenerationChanged is present on a recorded answer of a Program
	// command: true when the command names another control generation
	// than the running service.
	GenerationChanged *bool `json:"generation_changed,omitempty"`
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

type requestIDContextKey struct{}

// withRequestID returns the request with the ID that the server minted.
func withRequestID(request *http.Request, id string) *http.Request {
	return request.WithContext(context.WithValue(request.Context(), requestIDContextKey{}, id))
}

// requestIDFrom returns the ID that the server minted for the request, or
// an empty string for a route without the JSON error form.
func requestIDFrom(request *http.Request) string {
	id, _ := request.Context().Value(requestIDContextKey{}).(string)
	return id
}

// writeJSONNotFound answers a path that has no route, or a route that this
// listener does not serve, in the JSON form.
func writeJSONNotFound(response http.ResponseWriter, request *http.Request) {
	id := requestIDFrom(request)
	if id == "" {
		id = rand.Text()
	}
	writeJSONError(response, http.StatusNotFound, jsonError{
		Code: jsonCodeNotFound, Message: "not found", RequestID: id,
	})
}

// prefersJSON reports whether an unmatched request asks for JSON: its Accept
// header lists application/json and does not accept HTML.
func prefersJSON(request *http.Request) bool {
	if acceptsHTML(request) {
		return false
	}
	for _, value := range request.Header.Values("Accept") {
		for item := range strings.SplitSeq(value, ",") {
			mediaType, parameters, err := mime.ParseMediaType(strings.TrimSpace(item))
			if err != nil || mediaType != "application/json" {
				continue
			}
			quality := 1.0
			if value := parameters["q"]; value != "" {
				quality, err = strconv.ParseFloat(value, 64)
			}
			if err == nil && quality > 0 {
				return true
			}
		}
	}
	return false
}

// jsonResponsesMetric counts the answers of JSON routes. Its labels are
// bounded: the registered pattern or jsonUnmatchedRoute, GET, POST or
// _OTHER, and one code. A request ID or a command ID is never a label.
const (
	jsonResponsesMetric = "beamers.json.responses"
	jsonUnmatchedRoute  = "unmatched"
	jsonCodeOK          = "ok"
)

// jsonResponseCounter counts JSON answers. The zero value counts nothing.
type jsonResponseCounter struct {
	counter metric.Int64Counter
}

func newJSONResponseCounter(provider metric.MeterProvider) (jsonResponseCounter, error) {
	if provider == nil {
		return jsonResponseCounter{}, nil
	}
	counter, err := provider.Meter("github.com/dotwaffle/beamers/internal/server").Int64Counter(
		jsonResponsesMetric,
		metric.WithDescription("Answers of JSON routes by route, method and code."),
		metric.WithUnit("{response}"),
	)
	if err != nil {
		return jsonResponseCounter{}, err
	}
	return jsonResponseCounter{counter: counter}, nil
}

func (responses jsonResponseCounter) add(ctx context.Context, route, method, code string) {
	if responses.counter == nil {
		return
	}
	responses.counter.Add(ctx, 1, metric.WithAttributes(
		attribute.String("http.route", route),
		attribute.String("http.request.method", jsonMethodLabel(method)),
		attribute.String("beamers.code", code),
	))
}

// jsonMethodLabel keeps an arbitrary method token out of the labels.
func jsonMethodLabel(method string) string {
	switch method {
	case http.MethodGet, http.MethodPost:
		return method
	default:
		return "_OTHER"
	}
}

// jsonRefusalCounter counts a JSON answer that a step before the route
// handler writes. The application implements it.
type jsonRefusalCounter interface {
	countJSONRefusal(request *http.Request, code string)
}

// countJSONRefusal counts a refusal before the route handler, when the
// handler counts JSON answers at all.
func countJSONRefusal(next any, request *http.Request, code string) {
	if counter, ok := next.(jsonRefusalCounter); ok {
		counter.countJSONRefusal(request, code)
	}
}
