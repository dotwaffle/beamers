package server

import (
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"strconv"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/dotwaffle/beamers/internal/auth"
	"github.com/dotwaffle/beamers/internal/command"
)

// accountAuthenticator resolves the Crew session of an Account JSON route.
type accountAuthenticator interface {
	Authenticate(ctx context.Context, token string) (auth.Account, error)
}

// jsonDependencies holds what every Account JSON route needs. They are
// explicit arguments, not globals.
type jsonDependencies struct {
	authentication accountAuthenticator
	buildVersion   string
	logger         *slog.Logger
	responses      jsonResponseCounter
}

// jsonErrorRule maps one handler error to its code, status and fixed
// message. A recordedOnly rule applies only when a Command Receipt records
// the error.
type jsonErrorRule struct {
	err          error
	status       int
	code         string
	message      string
	recordedOnly bool
}

// jsonFailure is the error answer of one step of the pipeline. cause is
// logged and never written.
type jsonFailure struct {
	status int
	body   jsonError
	cause  error
}

func failJSON(status int, code, message string) *jsonFailure {
	return &jsonFailure{status: status, body: jsonError{Code: code, Message: message}}
}

// jsonCommandInput is the decoded input of a command. Its command ID goes
// into the span, never into a metric label.
type jsonCommandInput interface {
	jsonCommandID() string
}

// accountJSONRoute is one Account JSON route. decode refuses anything but
// the exact request shape, and handle runs only after every check passed.
// A route with noContent answers 204 on success.
type accountJSONRoute[Input, Output any] struct {
	pattern   string
	method    string
	contract  routeContract
	decode    func(*http.Request, *Input) *jsonFailure
	handle    func(context.Context, auth.Account, *http.Request, Input) (Output, error)
	errors    []jsonErrorRule
	noContent bool
	// recordedDetail, when set, adds route members to a recorded answer.
	// It gets the decoded input and the handler error.
	recordedDetail func(input any, err error, body *jsonError)
}

// registerAccountJSON registers one Account JSON route. The steps run in
// the order of the design: method, first-party request, client build,
// authentication, decoding, then the handler. The first failure is the
// answer.
func registerAccountJSON[Input, Output any](
	mux *routeMux,
	dependencies jsonDependencies,
	route accountJSONRoute[Input, Output],
) {
	contract := accountJSONContract(route.contract)
	mux.HandleFunc(route.pattern, contract, func(response http.ResponseWriter, request *http.Request) {
		serveAccountJSON(response, request, dependencies, route)
	})
}

// accountJSONContract completes the route contract of an Account JSON
// route: a Crew Interface whose every error uses the JSON form.
func accountJSONContract(contract routeContract) routeContract {
	contract.kind = crewInterface
	contract.jsonErrors = true
	return contract
}

func serveAccountJSON[Input, Output any](
	response http.ResponseWriter,
	request *http.Request,
	dependencies jsonDependencies,
	route accountJSONRoute[Input, Output],
) {
	ctx := request.Context()
	span := trace.SpanFromContext(ctx)
	span.SetName(route.method + " " + route.pattern)
	span.SetAttributes(
		attribute.String("http.route", route.pattern),
		attribute.String("beamers.request_id", requestIDFrom(request)),
	)
	response.Header().Set("Cache-Control", "no-store")
	response.Header().Set(clientBuildHeader, dependencies.buildVersion)

	output, failure := runAccountJSON(response, request, dependencies, route, span)
	if failure != nil {
		failure.body.RequestID = requestIDFrom(request)
		span.SetAttributes(attribute.String("beamers.error_code", failure.body.Code))
		logJSONFailure(ctx, dependencies.logger, route.pattern, failure)
		writeJSONError(response, failure.status, failure.body)
		dependencies.responses.add(ctx, route.pattern, request.Method, failure.body.Code)
		return
	}
	dependencies.responses.add(ctx, route.pattern, request.Method, jsonCodeOK)
	if route.noContent {
		response.WriteHeader(http.StatusNoContent)
		return
	}
	encoded, err := json.Marshal(output)
	if err != nil {
		writeJSONError(response, http.StatusInternalServerError, jsonError{
			Code: jsonCodeInternal, Message: "request failed", RequestID: requestIDFrom(request),
		})
		return
	}
	response.Header().Set("Content-Type", "application/json")
	_, _ = response.Write(append(encoded, '\n'))
}

func runAccountJSON[Input, Output any](
	response http.ResponseWriter,
	request *http.Request,
	dependencies jsonDependencies,
	route accountJSONRoute[Input, Output],
	span trace.Span,
) (Output, *jsonFailure) {
	var output Output
	if request.Method != route.method {
		response.Header().Set("Allow", route.method)
		return output, failJSON(http.StatusMethodNotAllowed, jsonCodeMethodNotAllowed, "method not allowed")
	}
	if failure := firstPartyRequest(request); failure != nil {
		return output, failure
	}
	if request.Header.Get(clientBuildHeader) != dependencies.buildVersion {
		return output, failJSON(http.StatusConflict, jsonCodeReloadRequired, "reload required")
	}
	actor, failure := authenticateAccountJSON(request, dependencies.authentication)
	if failure != nil {
		return output, failure
	}
	var input Input
	if failure := route.decode(request, &input); failure != nil {
		return output, failure
	}
	if identified, ok := any(input).(jsonCommandInput); ok {
		span.SetAttributes(attribute.String("beamers.command_id", identified.jsonCommandID()))
	}
	output, err := route.handle(request.Context(), actor, request, input)
	if err != nil {
		failure := route.failure(err)
		if failure.body.Recorded && route.recordedDetail != nil {
			route.recordedDetail(input, err, &failure.body)
		}
		return output, failure
	}
	return output, nil
}

// firstPartyRequest refuses a request that a page of this origin did not
// make. The custom build header makes every cross-origin fetch a CORS
// preflight, which the server never grants.
func firstPartyRequest(request *http.Request) *jsonFailure {
	if request.Header.Get(clientBuildHeader) == "" || !firstPartyFetch(request) {
		return failJSON(http.StatusForbidden, jsonCodePermissionDenied, "permission denied")
	}
	if request.Method != http.MethodPost {
		return nil
	}
	mediaType, _, err := mime.ParseMediaType(request.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		return failJSON(
			http.StatusUnsupportedMediaType, jsonCodeInvalidArgument,
			"request body must be application/json",
		)
	}
	return nil
}

func authenticateAccountJSON(
	request *http.Request,
	authentication accountAuthenticator,
) (auth.Account, *jsonFailure) {
	cookie, err := sessionCookie(request)
	if err != nil {
		return auth.Account{}, failJSON(
			http.StatusUnauthorized, jsonCodeUnauthenticated, "authentication required",
		)
	}
	actor, err := authentication.Authenticate(request.Context(), cookie.Value)
	if errors.Is(err, auth.ErrInvalidSession) {
		return auth.Account{}, failJSON(
			http.StatusUnauthorized, jsonCodeUnauthenticated, "authentication required",
		)
	}
	if err != nil {
		failure := failJSON(
			http.StatusServiceUnavailable, jsonCodeUnavailable, "authentication unavailable",
		)
		failure.cause = err
		return auth.Account{}, failure
	}
	return actor, nil
}

// failure maps a handler error through the error table of the route. A
// refusal that a client may release on (aborted, failed_precondition) is
// answered only when a Command Receipt records it; otherwise the outcome
// is unknown and the answer is internal.
func (route accountJSONRoute[Input, Output]) failure(err error) *jsonFailure {
	if errors.Is(err, context.DeadlineExceeded) {
		failure := failJSON(http.StatusGatewayTimeout, jsonCodeDeadlineExceeded, "request timed out")
		failure.cause = err
		return failure
	}
	recorded := command.Recorded(err)
	for _, rule := range route.errors {
		if !errors.Is(err, rule.err) {
			continue
		}
		if !recorded && (rule.recordedOnly || rule.code == jsonCodeAborted ||
			rule.code == jsonCodeFailedPrecondition || rule.code == jsonCodeControlGenerationStale) {
			break
		}
		failure := failJSON(rule.status, rule.code, rule.message)
		failure.body.Recorded = recorded
		failure.cause = err
		return failure
	}
	failure := failJSON(http.StatusInternalServerError, jsonCodeInternal, "request failed")
	failure.cause = err
	return failure
}

func logJSONFailure(ctx context.Context, logger *slog.Logger, route string, failure *jsonFailure) {
	if logger == nil {
		return
	}
	level := slog.LevelDebug
	if failure.status >= http.StatusInternalServerError {
		level = slog.LevelWarn
	}
	attributes := []any{
		"route", route, "code", failure.body.Code, "request_id", failure.body.RequestID,
	}
	if failure.cause != nil {
		attributes = append(attributes, "error", failure.cause)
	}
	logger.Log(ctx, level, "JSON route refused a request", attributes...)
}

// decodeJSONBody reads the whole body and decodes exactly one JSON object.
// It refuses unknown members, case variants of a name, duplicate names,
// data after the object and values of the wrong type. The answer never
// repeats the body or the decoder text.
func decodeJSONBody(request *http.Request, input any) *jsonFailure {
	body, err := io.ReadAll(request.Body)
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		return failJSON(
			http.StatusRequestEntityTooLarge, jsonCodeResourceExhausted, "request body too large",
		)
	}
	if err != nil {
		return failJSON(http.StatusBadRequest, jsonCodeInvalidArgument, "invalid request body")
	}
	if !jsonObject(body) ||
		json.Unmarshal(body, input, json.RejectUnknownMembers(true)) != nil {
		return failJSON(http.StatusBadRequest, jsonCodeInvalidArgument, "invalid request body")
	}
	return nil
}

// jsonObject reports whether the body starts with an object, so a top-level
// null, array or scalar is refused.
func jsonObject(body []byte) bool {
	for _, value := range body {
		switch value {
		case ' ', '\t', '\r', '\n':
			continue
		case '{':
			return true
		default:
			return false
		}
	}
	return false
}

// decimalIDValue is one positive decimal ID without a sign or a leading
// zero.
var decimalIDValue = regexp.MustCompile(`^[1-9]\d{0,17}$`)

// decodeEventQuery parses a query that holds exactly one member, event_id,
// with exactly one value.
func decodeEventQuery(request *http.Request) (int, *jsonFailure) {
	refused := failJSON(http.StatusBadRequest, jsonCodeInvalidArgument, "invalid query")
	values, err := url.ParseQuery(request.URL.RawQuery)
	if err != nil || len(values) != 1 || len(values["event_id"]) != 1 {
		return 0, refused
	}
	raw := values["event_id"][0]
	if !decimalIDValue.MatchString(raw) {
		return 0, refused
	}
	eventID, err := strconv.Atoi(raw)
	if err != nil {
		return 0, refused
	}
	return eventID, nil
}

// missingMember answers a required member that the body does not hold.
// name comes from the route, never from the request.
func missingMember(name string) *jsonFailure {
	return failJSON(http.StatusBadRequest, jsonCodeInvalidArgument, name+" is required")
}

// invalidMember answers a member whose value the route refuses.
func invalidMember(name string) *jsonFailure {
	return failJSON(http.StatusBadRequest, jsonCodeInvalidArgument, name+" is invalid")
}
