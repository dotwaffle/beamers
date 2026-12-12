package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	metricnoop "go.opentelemetry.io/otel/metric/noop"

	"github.com/dotwaffle/beamers/internal/displays"
	"github.com/dotwaffle/beamers/internal/displaystream"
)

const (
	// displayAcknowledgmentBodyBytes bounds an acknowledgment request body.
	displayAcknowledgmentBodyBytes = 4 << 10
	// displayRefusalLogInterval is the shortest time between two log lines
	// of one refusal code.
	displayRefusalLogInterval = 10 * time.Second
	displayFrameTimeLayout    = "2006-01-02T15:04:05.000Z"
	displayMarkupHeader       = "X-Beamers-Display-Markup"
)

// Error codes of the Display frame routes.
const (
	codeDisplayAuthentication  = "display_authentication_required"
	codeDisplayFrameUnavail    = "display_frame_unavailable"
	codeInvalidAcknowledgment  = "invalid_acknowledgment"
	codeStaleFrame             = "stale_frame"
	codeAcknowledgmentUnavail  = "display_acknowledgment_unavailable"
	codeMethodNotAllowed       = "method_not_allowed"
	codeSecureTransport        = "secure_transport_required"
	codeCrossOriginRequest     = "cross_origin_request_rejected"
	codeMaintenance            = "maintenance"
	displayFrameOutcomeOK      = "ok"
	displayFrameMeterName      = "github.com/dotwaffle/beamers/internal/server"
	displayFramesCounter       = "beamers.display.frames"
	displayAcknowledgmentCount = "beamers.display.acknowledgments"
)

type displayFrameHandlers struct {
	service               *displays.Service
	stream                *displaystream.Hub
	logger                *slog.Logger
	allowPlaintextDisplay bool
	refusals              *displayRefusalLog
	frames                metric.Int64Counter
	acknowledgments       metric.Int64Counter
}

// registerDisplayFrameRoutes registers the frame and acknowledgment routes
// of the Display client. Each route answers errors in the JSON form. The
// thin transport checks here stay local, so a shared JSON middleware can
// replace them.
func registerDisplayFrameRoutes(
	mux *routeMux,
	service *displays.Service,
	stream *displaystream.Hub,
	logger *slog.Logger,
	listenerAddress net.Addr,
	meterProvider metric.MeterProvider,
) error {
	if meterProvider == nil {
		meterProvider = metricnoop.NewMeterProvider()
	}
	meter := meterProvider.Meter(displayFrameMeterName)
	frames, err := meter.Int64Counter(
		displayFramesCounter,
		metric.WithDescription("Display frame requests by outcome"),
	)
	if err != nil {
		return errors.Join(errors.New("create Display frame counter"), err)
	}
	acknowledgments, err := meter.Int64Counter(
		displayAcknowledgmentCount,
		metric.WithDescription("Display frame acknowledgments by outcome"),
	)
	if err != nil {
		return errors.Join(errors.New("create Display acknowledgment counter"), err)
	}
	handlers := displayFrameHandlers{
		service: service, stream: stream, logger: logger,
		allowPlaintextDisplay: listenerIsLoopback(listenerAddress),
		refusals:              newDisplayRefusalLog(time.Now),
		frames:                frames, acknowledgments: acknowledgments,
	}
	mux.HandleFunc("/display/frame", displayFrameRoute(), handlers.frame)
	mux.HandleFunc("/display/acknowledgment", displayAcknowledgmentRoute(), handlers.acknowledgment)
	return nil
}

// displayFrameRoute is the contract of the frame route. A frame during the
// shutdown drain would name a state that the next process may not serve,
// so the drain refuses it with maintenance (ADR 0064).
func displayFrameRoute() routeContract {
	return routeContract{kind: displayInterface, jsonErrors: true, rejectDuringDrain: true}
}

func displayAcknowledgmentRoute() routeContract {
	return routeContract{
		kind: displayInterface, jsonErrors: true,
		maxBodyBytes: displayAcknowledgmentBodyBytes,
	}
}

type displayFrameTheme struct {
	InstallationRevision int `json:"installation_revision"`
	EventRevision        int `json:"event_revision"`
}

type displayFrameIdentity struct {
	StreamID string            `json:"stream_id"`
	Sequence uint64            `json:"sequence"`
	Digest   string            `json:"digest"`
	Theme    displayFrameTheme `json:"theme"`
}

type displayFrameResponse struct {
	ProtocolVersion     string               `json:"protocol_version"`
	AssetVersion        string               `json:"asset_version"`
	MarkupVersion       string               `json:"markup_version"`
	Frame               displayFrameIdentity `json:"frame"`
	StreamID            string               `json:"stream_id"`
	StreamPosition      uint64               `json:"stream_position"`
	ServerTime          string               `json:"server_time"`
	NextRefreshAt       string               `json:"next_refresh_at,omitempty"`
	Main                string               `json:"main"`
	Overlays            string               `json:"overlays"`
	AcknowledgmentProof string               `json:"acknowledgment_proof"`
}

func (handlers displayFrameHandlers) frame(response http.ResponseWriter, request *http.Request) {
	if !handlers.allowed(response, request, http.MethodGet) {
		return
	}
	started := time.Now()
	ctx := request.Context()
	frame, err := handlers.service.Frame(ctx, cookieValue(request, displayCookieName), handlers.stream)
	switch {
	case errors.Is(err, displays.ErrDisplayAuthentication):
		handlers.refuseFrame(ctx, response, http.StatusUnauthorized, codeDisplayAuthentication,
			"Display authentication required", nil)
		return
	case err != nil:
		handlers.refuseFrame(ctx, response, http.StatusServiceUnavailable, codeDisplayFrameUnavail,
			"Display frame unavailable", err)
		return
	}
	snapshot := frame.Snapshot
	state := frame.Proof
	state.ProtocolVersion, state.AssetVersion = snapshot.ProtocolVersion, snapshot.AssetVersion
	body := displayFrameResponse{
		ProtocolVersion: snapshot.ProtocolVersion, AssetVersion: snapshot.AssetVersion,
		MarkupVersion: displays.MarkupContractVersion,
		Frame: displayFrameIdentity{
			StreamID: frame.Ticket.StreamID, Sequence: frame.Ticket.Sequence, Digest: frame.Digest,
			Theme: displayFrameTheme{
				InstallationRevision: snapshot.Theme.Installation, EventRevision: snapshot.Theme.Event,
			},
		},
		StreamID: frame.Ticket.StreamID, StreamPosition: frame.Ticket.Position,
		ServerTime: snapshot.ServerTime.UTC().Format(displayFrameTimeLayout),
		Main:       frame.Main, Overlays: frame.Overlays,
		AcknowledgmentProof: handlers.stream.AcknowledgmentProof(state),
	}
	if !frame.NextRefreshAt.IsZero() {
		body.NextRefreshAt = frame.NextRefreshAt.UTC().Format(displayFrameTimeLayout)
	}
	setDisplayVersionHeaders(response, snapshot)
	response.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(response).Encode(body); err != nil {
		handlers.logger.DebugContext(ctx, "write Display frame", "error", err)
	}
	handlers.frames.Add(ctx, 1, metric.WithAttributes(attribute.String("outcome", displayFrameOutcomeOK)))
	digestPrefix := frame.Digest
	if len(digestPrefix) > 8 {
		digestPrefix = digestPrefix[:8]
	}
	handlers.logger.DebugContext(ctx, "served Display frame",
		"display_id", snapshot.Display.ID, "sequence", frame.Ticket.Sequence,
		"digest_prefix", digestPrefix,
		"installation_theme_revision", snapshot.Theme.Installation,
		"event_theme_revision", snapshot.Theme.Event,
		"next_refresh_at", body.NextRefreshAt,
		"render_time", time.Since(started),
	)
}

type displayAcknowledgmentRequest struct {
	AcknowledgmentProof          string `json:"acknowledgment_proof"`
	ClockOffsetMilliseconds      int64  `json:"clock_offset_milliseconds"`
	ClockUncertaintyMilliseconds uint64 `json:"clock_uncertainty_milliseconds"`
	RendererUnstable             bool   `json:"renderer_unstable"`
}

func (handlers displayFrameHandlers) acknowledgment(response http.ResponseWriter, request *http.Request) {
	if !handlers.allowed(response, request, http.MethodPost) {
		return
	}
	ctx := request.Context()
	if !displayAcknowledgmentOrigin(request) {
		handlers.refuseAcknowledgment(ctx, response, http.StatusForbidden, codeCrossOriginRequest,
			"cross-origin request rejected", nil)
		return
	}
	input, err := decodeDisplayAcknowledgment(request)
	if err != nil {
		handlers.refuseAcknowledgment(ctx, response, http.StatusBadRequest, codeInvalidAcknowledgment,
			"invalid acknowledgment", nil)
		return
	}
	credential := cookieValue(request, displayCookieName)
	if authErr := handlers.service.Authenticate(ctx, credential); authErr != nil {
		handlers.refuseAcknowledgmentError(ctx, response, authErr)
		return
	}
	state, err := handlers.stream.VerifyAcknowledgmentProof(input.AcknowledgmentProof)
	if err != nil {
		handlers.refuseAcknowledgment(ctx, response, http.StatusBadRequest, codeInvalidAcknowledgment,
			"invalid acknowledgment", nil)
		return
	}
	outcome, err := handlers.service.AcknowledgeFrame(ctx, credential, state, displays.FrameHealth{
		ClockOffset:      input.ClockOffsetMilliseconds,
		ClockUncertainty: input.ClockUncertaintyMilliseconds,
		RendererUnstable: input.RendererUnstable,
	}, handlers.stream)
	if err != nil {
		handlers.refuseAcknowledgmentError(ctx, response, err)
		return
	}
	handlers.acknowledgments.Add(ctx, 1, metric.WithAttributes(attribute.String("outcome", string(outcome))))
	response.WriteHeader(http.StatusNoContent)
}

func (handlers displayFrameHandlers) refuseAcknowledgmentError(
	ctx context.Context,
	response http.ResponseWriter,
	err error,
) {
	switch {
	case errors.Is(err, displays.ErrDisplayAuthentication):
		handlers.refuseAcknowledgment(ctx, response, http.StatusUnauthorized, codeDisplayAuthentication,
			"Display authentication required", nil)
	case errors.Is(err, displays.ErrInvalidAcknowledgment):
		handlers.refuseAcknowledgment(ctx, response, http.StatusBadRequest, codeInvalidAcknowledgment,
			"invalid acknowledgment", nil)
	case errors.Is(err, displays.ErrStaleFrame):
		handlers.refuseAcknowledgment(ctx, response, http.StatusConflict, codeStaleFrame,
			"stale frame", nil)
	default:
		handlers.refuseAcknowledgment(ctx, response, http.StatusServiceUnavailable, codeAcknowledgmentUnavail,
			"Display acknowledgment unavailable", err)
	}
}

func (handlers displayFrameHandlers) refuseFrame(
	ctx context.Context,
	response http.ResponseWriter,
	status int,
	code, message string,
	cause error,
) {
	handlers.frames.Add(ctx, 1, metric.WithAttributes(attribute.String("outcome", code)))
	handlers.refusals.log(ctx, handlers.logger, "Display frame refused", code, cause)
	writeJSONError(response, status, code, message)
}

func (handlers displayFrameHandlers) refuseAcknowledgment(
	ctx context.Context,
	response http.ResponseWriter,
	status int,
	code, message string,
	cause error,
) {
	handlers.acknowledgments.Add(ctx, 1, metric.WithAttributes(attribute.String("outcome", code)))
	handlers.refusals.log(ctx, handlers.logger, "Display acknowledgment refused", code, cause)
	writeJSONError(response, status, code, message)
}

// allowed checks the method and the transport, and answers in the JSON form.
func (handlers displayFrameHandlers) allowed(
	response http.ResponseWriter,
	request *http.Request,
	method string,
) bool {
	setAuthHeaders(response)
	if request.Method != method {
		response.Header().Set("Allow", method)
		writeJSONError(response, http.StatusMethodNotAllowed, codeMethodNotAllowed, "method not allowed")
		return false
	}
	if !requestIsSecure(request) &&
		!handlers.allowPlaintextDisplay &&
		!requestPlaintextAllowed(request) {
		writeJSONError(response, http.StatusForbidden, codeSecureTransport, "secure transport required")
		return false
	}
	return true
}

// displayAcknowledgmentOrigin accepts a request whose Sec-Fetch-Site is
// same-origin. Without that header, Origin must name this host. A request
// with neither header is refused.
func displayAcknowledgmentOrigin(request *http.Request) bool {
	if site := request.Header.Get("Sec-Fetch-Site"); site != "" {
		return strings.EqualFold(site, "same-origin")
	}
	origin := request.Header.Get("Origin")
	if origin == "" {
		return false
	}
	parsed, err := url.Parse(origin)
	if err != nil || parsed.User != nil || parsed.Path != "" || parsed.RawQuery != "" || parsed.Fragment != "" {
		return false
	}
	wantScheme := "http"
	if requestIsSecure(request) {
		wantScheme = "https"
	}
	return parsed.Scheme == wantScheme && parsed.Host == request.Host
}

// decodeDisplayAcknowledgment decodes a JSON body strictly: unknown fields
// and trailing data are refused. The route contract bounds the body size.
func decodeDisplayAcknowledgment(request *http.Request) (displayAcknowledgmentRequest, error) {
	mediaType, _, err := mime.ParseMediaType(request.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		return displayAcknowledgmentRequest{}, errors.New("acknowledgment must be JSON")
	}
	decoder := json.NewDecoder(request.Body)
	decoder.DisallowUnknownFields()
	var input displayAcknowledgmentRequest
	if err := decoder.Decode(&input); err != nil {
		return displayAcknowledgmentRequest{}, err
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return displayAcknowledgmentRequest{}, errors.New("acknowledgment has trailing data")
	}
	return input, nil
}

func setDisplayVersionHeaders(response http.ResponseWriter, snapshot displays.Snapshot) {
	response.Header().Set("Cache-Control", "no-store")
	response.Header().Set("X-Beamers-Display-Asset", snapshot.AssetVersion)
	response.Header().Set("X-Beamers-Display-Protocol", snapshot.ProtocolVersion)
	response.Header().Set(displayMarkupHeader, displays.MarkupContractVersion)
}

// writeJSONError writes the JSON error form {"code", "message"}.
func writeJSONError(response http.ResponseWriter, status int, code, message string) {
	response.Header().Set("Content-Type", "application/json")
	response.Header().Set("Cache-Control", "no-store")
	response.Header().Set("X-Content-Type-Options", "nosniff")
	response.WriteHeader(status)
	if err := json.NewEncoder(response).Encode(struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}{Code: code, Message: message}); err != nil {
		return
	}
}

// jsonErrorCode derives an error code from a route error message, such as
// secure_transport_required from "secure transport required".
func jsonErrorCode(message string) string {
	return strings.ReplaceAll(strings.ToLower(message), " ", "_")
}

// displayRefusalLog writes at most one line per refusal code per interval.
// The next line of a code carries the count of the lines it suppressed. An
// unauthenticated peer can cause refusals at any rate, so the log must not
// follow that rate. A line never holds the credential or the proof.
type displayRefusalLog struct {
	now   func() time.Time
	mu    sync.Mutex
	codes map[string]*displayRefusalState
}

type displayRefusalState struct {
	last       time.Time
	suppressed int
}

func newDisplayRefusalLog(now func() time.Time) *displayRefusalLog {
	return &displayRefusalLog{now: now, codes: make(map[string]*displayRefusalState)}
}

func (refusals *displayRefusalLog) log(
	ctx context.Context,
	logger *slog.Logger,
	message, code string,
	cause error,
) {
	now := refusals.now()
	refusals.mu.Lock()
	state := refusals.codes[code]
	if state == nil {
		state = &displayRefusalState{}
		refusals.codes[code] = state
	}
	if !state.last.IsZero() && now.Sub(state.last) < displayRefusalLogInterval {
		state.suppressed++
		refusals.mu.Unlock()
		return
	}
	suppressed := state.suppressed
	state.last, state.suppressed = now, 0
	refusals.mu.Unlock()
	attributes := []any{"code", code, "suppressed", suppressed}
	level := slog.LevelInfo
	if cause != nil {
		attributes = append(attributes, "error", cause)
		level = slog.LevelError
	}
	logger.Log(ctx, level, message, attributes...)
}
