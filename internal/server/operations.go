package server

import (
	"crypto/rand"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/dotwaffle/beamers/internal/activation"
	"github.com/dotwaffle/beamers/internal/auth"
	"github.com/dotwaffle/beamers/internal/command"
	"github.com/dotwaffle/beamers/internal/competition"
	"github.com/dotwaffle/beamers/internal/displays"
	"github.com/dotwaffle/beamers/internal/displaystream"
	"github.com/dotwaffle/beamers/internal/events"
	"github.com/dotwaffle/beamers/internal/frontend"
	"github.com/dotwaffle/beamers/internal/rundown"
	"github.com/dotwaffle/beamers/internal/schedulebaseline"
	"github.com/dotwaffle/beamers/internal/sessioncontrol"
)

// maxOperationsFormBodyBytes bounds one Operations form. The largest text is
// in the cancel-session form: a public message and Crew notes of 10,000
// characters each. At 12 bytes for each character that is 240,000 bytes.
// The 8 KiB form limit stays as the allowance for the other fields.
const maxOperationsFormBodyBytes = maxEncodedCharacterBytes*(10_000+10_000) + maxAuthBodyBytes

type operationHandlers struct {
	browser     frontendHandlers
	activation  *activation.Service
	events      *events.Service
	rundown     *rundown.Queries
	sessions    *sessioncontrol.Service
	competition *competition.Service
	displays    *displays.Service
	stream      *displaystream.Hub
	baseline    *schedulebaseline.Queries
	capture     *schedulebaseline.Commands
}

type operationPreview struct {
	sessionID     int
	revision      int
	adjustment    time.Duration
	preset        bool
	target        *sessioncontrol.TargetPreview
	end           *competition.EndPreflight
	forecastStart time.Time
	laneIDs       []int
	locationIDs   []int
	reinstatement *sessioncontrol.ReinstatePreview
	pullForward   *sessioncontrol.PullForwardPreview
	// baseline is the Public Schedule Baseline preview; baselineCaptured
	// means the preview found the baseline captured.
	baseline         *schedulebaseline.Preview
	baselineCaptured bool
}

// shown reports whether the preview renders a confirmation section.
func (preview operationPreview) shown() bool {
	return preview.target != nil || preview.end != nil || preview.reinstatement != nil ||
		preview.pullForward != nil || preview.baseline != nil || preview.baselineCaptured
}

var errInvalidOperationInput = errors.New("invalid operation input")

// errControlForm means a submission of a new control broke its form rules:
// the POST URL had a query string, or the body repeated a scalar field.
var errControlForm = errors.New("invalid control form")

// controlForm returns the posted fields of a control that follows the form
// rules of ADR 0062. It refuses a POST URL with a query string, so no field
// can come from the URL, and a body that repeats a field other than the
// listed multi fields.
func controlForm(request *http.Request, multi ...string) (url.Values, error) {
	if request.URL.RawQuery != "" || request.URL.ForceQuery {
		return nil, errControlForm
	}
	for name, values := range request.PostForm {
		if len(values) > 1 && !slices.Contains(multi, name) {
			return nil, errControlForm
		}
	}
	return request.PostForm, nil
}

// errBaselineConfirmation means a Public Schedule Baseline capture was not
// confirmed. The handler refuses it, because the command has no
// confirmation member.
var errBaselineConfirmation = errors.New("public schedule baseline capture requires confirmation")

// controlRevisionValue matches a non-negative decimal revision.
var controlRevisionValue = regexp.MustCompile(`^(0|[1-9]\d{0,17})$`)

// controlPositiveID parses one required positive decimal field of a
// control form.
func controlPositiveID(form url.Values, name string) (int, error) {
	value := form.Get(name)
	if !decimalIDValue.MatchString(value) {
		return 0, errControlForm
	}
	return strconv.Atoi(value)
}

// controlRevision parses one required non-negative revision field of a
// control form.
func controlRevision(form url.Values, name string) (int, error) {
	value := form.Get(name)
	if !controlRevisionValue.MatchString(value) {
		return 0, errControlForm
	}
	return strconv.Atoi(value)
}

func registerOperationRoutes(
	mux *routeMux,
	authentication *auth.Service,
	activationService *activation.Service,
	eventService *events.Service,
	rundownQueries *rundown.Queries,
	sessionService *sessioncontrol.Service,
	competitionService *competition.Service,
	displayService *displays.Service,
	stream *displaystream.Hub,
	baselineQueries *schedulebaseline.Queries,
	baselineCommands *schedulebaseline.Commands,
	logger *slog.Logger,
) {
	handlers := operationHandlers{
		browser: frontendHandlers{
			authentication: authentication,
			logger:         logger,
			random:         rand.Reader,
		},
		activation: activationService, events: eventService,
		rundown: rundownQueries, sessions: sessionService,
		competition: competitionService, displays: displayService, stream: stream,
		baseline: baselineQueries, capture: baselineCommands,
	}
	route := backstagePageRoute()
	route.maxBodyBytes = maxOperationsFormBodyBytes
	mux.HandleFunc("/backstage/events/{eventID}/operations", route, handlers.operations)
	// A Live Detail Correction, at 12 bytes for each of its 10,400
	// characters, fits in the same limit.
	liveDetails := backstagePageRoute()
	liveDetails.maxBodyBytes = maxOperationsFormBodyBytes
	mux.HandleFunc("/backstage/events/{eventID}/operations/live-details", liveDetails, handlers.liveDetails)
}

func (handlers operationHandlers) operations(
	response http.ResponseWriter,
	request *http.Request,
) {
	actor, event, prologue, ok := handlers.operationsAccess(response, request)
	if !ok {
		return
	}
	switch request.Method {
	case http.MethodGet, http.MethodHead:
		handlers.render(
			response, request, actor, event, prologue,
			http.StatusOK, nil, operationPreview{},
		)
	case http.MethodPost:
		if !handlers.browser.validForm(response, request) {
			return
		}
		handlers.submit(response, request, actor, event, prologue)
	default:
		frontendMethodNotAllowed(response, http.MethodGet+", "+http.MethodHead+", "+http.MethodPost)
	}
}

// liveDetails corrects the public details of a Live Session. It answers a
// refusal with the Operations page.
func (handlers operationHandlers) liveDetails(
	response http.ResponseWriter,
	request *http.Request,
) {
	actor, event, prologue, ok := handlers.operationsAccess(response, request)
	if !ok {
		return
	}
	if request.Method != http.MethodPost {
		frontendMethodNotAllowed(response, http.MethodPost)
		return
	}
	if !handlers.browser.validForm(response, request) {
		return
	}
	var preview operationPreview
	if err := handlers.correctLiveDetails(request, actor, event.ID, &preview); err != nil {
		handlers.renderOperationError(response, request, actor, event, prologue, err, preview)
		return
	}
	http.Redirect(
		response, request,
		"/backstage/events/"+strconv.Itoa(event.ID)+"/operations",
		http.StatusSeeOther,
	)
}

// correctLiveDetails builds the correction from the posted fields only.
// Form submission sends CRLF line breaks; the service counts runes and
// hashes the text, so the handler stores LF.
func (handlers operationHandlers) correctLiveDetails(
	request *http.Request,
	actor auth.Account,
	eventID int,
	preview *operationPreview,
) error {
	form, err := controlForm(request, "update_fields")
	if err != nil {
		return err
	}
	if form.Get("action") != "correct-live-details" {
		return errControlForm
	}
	if preview.sessionID, err = controlPositiveID(form, "session_id"); err != nil {
		return err
	}
	// A Live Session has passed Start, so its revision is positive.
	if preview.revision, err = controlPositiveID(form, "expected_live_state_revision"); err != nil {
		return err
	}
	text := func(name string) string {
		return strings.ReplaceAll(form.Get(name), "\r\n", "\n")
	}
	_, err = handlers.sessions.CorrectLiveDetails(request.Context(), actor, sessioncontrol.CorrectLiveDetailsInput{
		EventID: eventID, SessionID: preview.sessionID,
		CommandID:                 form.Get("command_id"),
		ExpectedLiveStateRevision: preview.revision,
		Confirmed:                 form.Get("confirmed") == "true",
		Title:                     text("title"),
		Speaker:                   text("speaker"),
		PublicDetails:             text("public_details"),
		UpdateFields:              form["update_fields"],
	})
	return err
}

// operationsAccess authenticates the actor of an Operations route and loads
// its Event and page prologue.
func (handlers operationHandlers) operationsAccess(
	response http.ResponseWriter,
	request *http.Request,
) (auth.Account, events.Event, backstagePrologue, bool) {
	actor, ok := handlers.browser.browserAccount(response, request)
	if !ok {
		return auth.Account{}, events.Event{}, backstagePrologue{}, false
	}
	eventID, err := positivePathID(request, "eventID")
	if err != nil {
		http.NotFound(response, request)
		return auth.Account{}, events.Event{}, backstagePrologue{}, false
	}
	var event events.Event
	if actor.Administrator {
		allEvents, listErr := handlers.events.List(request.Context(), actor)
		err = listErr
		for _, candidate := range allEvents {
			if candidate.ID == eventID {
				event = candidate
				break
			}
		}
		if err == nil && event.ID == 0 {
			err = events.ErrEventNotFound
		}
	} else {
		event, err = handlers.events.CrewEvent(request.Context(), actor, eventID)
	}
	if errors.Is(err, events.ErrEventAccessDenied) {
		http.Error(response, "Event crew authority required", http.StatusForbidden)
		return auth.Account{}, events.Event{}, backstagePrologue{}, false
	}
	if errors.Is(err, events.ErrEventNotFound) {
		http.NotFound(response, request)
		return auth.Account{}, events.Event{}, backstagePrologue{}, false
	}
	if err != nil {
		handlers.browser.frontendError(response, request, "read Event", err)
		return auth.Account{}, events.Event{}, backstagePrologue{}, false
	}
	if actor.Administrator && !actor.CanOperateEvent(eventID) {
		active, activeErr := handlers.activation.ActiveEvent(request.Context(), actor)
		if activeErr != nil {
			handlers.browser.frontendError(response, request, "read Active Event", activeErr)
			return auth.Account{}, events.Event{}, backstagePrologue{}, false
		}
		if active.EventID != eventID {
			http.NotFound(response, request)
			return auth.Account{}, events.Event{}, backstagePrologue{}, false
		}
	}
	if !actor.Administrator && !actor.CanOperateEvent(eventID) {
		http.Error(response, "Session operation authority required", http.StatusForbidden)
		return auth.Account{}, events.Event{}, backstagePrologue{}, false
	}
	prologue, ok := handlers.browser.backstagePagePrologue(response, request, actor)
	if !ok {
		return auth.Account{}, events.Event{}, backstagePrologue{}, false
	}
	return actor, event, prologue, true
}

func (handlers operationHandlers) submit(
	response http.ResponseWriter,
	request *http.Request,
	actor auth.Account,
	event events.Event,
	prologue backstagePrologue,
) {
	var (
		preview operationPreview
		err     error
	)
	switch request.Form.Get("action") {
	case "enroll-display":
		err = handlers.enrollDisplay(request, actor)
	case "assign-display":
		err = handlers.assignDisplay(request, actor, event.ID)
	case "preview-pull-forward":
		err = handlers.previewPullForward(request, actor, event.ID, &preview)
	case "pull-forward":
		err = handlers.pullForward(request, actor, event.ID, &preview)
	case "preview-schedule-baseline":
		err = handlers.previewBaseline(request, actor, event.ID, &preview)
	case "capture-schedule-baseline":
		err = handlers.captureBaseline(request, actor, event.ID)
	default:
		preview.sessionID, preview.revision, err = operationSessionInput(request)
		if err == nil {
			err = handlers.submitSessionAction(request, actor, event, &preview)
		}
	}
	if err != nil {
		handlers.renderOperationError(
			response, request, actor, event, prologue, err, preview,
		)
		return
	}
	if preview.shown() {
		handlers.render(
			response, request, actor, event, prologue,
			http.StatusOK, nil, preview,
		)
		return
	}
	http.Redirect(
		response,
		request,
		"/backstage/events/"+strconv.Itoa(event.ID)+"/operations",
		http.StatusSeeOther,
	)
}

func (handlers operationHandlers) submitSessionAction(
	request *http.Request,
	actor auth.Account,
	event events.Event,
	preview *operationPreview,
) error {
	switch request.Form.Get("action") {
	case "start-session":
		_, err := handlers.sessions.Start(request.Context(), actor, sessioncontrol.StartInput{
			EventID: event.ID, SessionID: preview.sessionID,
			CommandID:                 request.Form.Get("command_id"),
			ExpectedLiveStateRevision: preview.revision,
		})
		return err
	case "end-session":
		_, err := handlers.sessions.End(request.Context(), actor, sessioncontrol.EndInput{
			EventID: event.ID, SessionID: preview.sessionID,
			CommandID:                  request.Form.Get("command_id"),
			ExpectedLiveStateRevision:  preview.revision,
			ConfirmedDeferredEntries:   request.Form.Get("confirmed_deferred_entries") == "true",
			DeferredEntriesFingerprint: request.Form.Get("deferred_entries_fingerprint"),
		})
		return err
	case "preview-end-session":
		found, err := handlers.competition.PreflightEnd(
			request.Context(), actor, event.ID, preview.sessionID,
		)
		preview.end = &found
		return err
	case "cancel-session":
		_, err := handlers.sessions.Cancel(request.Context(), actor, sessioncontrol.CancelInput{
			EventID: event.ID, SessionID: preview.sessionID,
			CommandID:                 request.Form.Get("command_id"),
			ExpectedLiveStateRevision: preview.revision,
			Confirmed:                 request.Form.Get("confirmed") == "true",
			PublicCancellationMessage: request.Form.Get("public_cancellation_message"),
			CrewNotes:                 request.Form.Get("crew_notes"),
		})
		return err
	case "preview-adjust-target":
		return handlers.previewTarget(request, actor, event.ID, preview)
	case "adjust-target":
		return handlers.adjustTarget(request, actor, event.ID, preview)
	case "preview-reinstate":
		return handlers.previewReinstate(request, actor, event, preview)
	case "reinstate-session":
		return handlers.reinstate(request, actor, event.ID, preview)
	default:
		return errInvalidOperationInput
	}
}

// previewPullForward reads which later Sessions an early End can move.
// The preview carries no revision: the confirmation binds it.
func (handlers operationHandlers) previewPullForward(
	request *http.Request,
	actor auth.Account,
	eventID int,
	preview *operationPreview,
) error {
	form, err := controlForm(request)
	if err != nil {
		return err
	}
	if preview.sessionID, err = controlPositiveID(form, "session_id"); err != nil {
		return err
	}
	return handlers.readPullForward(request, actor, eventID, preview)
}

func (handlers operationHandlers) readPullForward(
	request *http.Request,
	actor auth.Account,
	eventID int,
	preview *operationPreview,
) error {
	found, err := handlers.sessions.PreviewPullForward(
		request.Context(), actor,
		sessioncontrol.PreviewPullForwardInput{EventID: eventID, SessionID: preview.sessionID},
	)
	if err != nil {
		return err
	}
	preview.pullForward = &found
	return nil
}

// pullForward confirms one Pull Forward preview. The command input comes
// from the posted fields only, so an exact resubmit replays.
func (handlers operationHandlers) pullForward(
	request *http.Request,
	actor auth.Account,
	eventID int,
	preview *operationPreview,
) error {
	form, err := controlForm(request)
	if err != nil {
		return err
	}
	if preview.sessionID, err = controlPositiveID(form, "session_id"); err != nil {
		return err
	}
	// An Ended Session has passed Start and End, so its revision is positive.
	if preview.revision, err = controlPositiveID(form, "expected_live_state_revision"); err != nil {
		return err
	}
	_, err = handlers.sessions.PullForward(request.Context(), actor, sessioncontrol.PullForwardInput{
		EventID: eventID, SessionID: preview.sessionID,
		CommandID:                 form.Get("command_id"),
		ExpectedLiveStateRevision: preview.revision,
		PreviewFingerprint:        form.Get("preview_fingerprint"),
		Confirmed:                 form.Get("confirmed") == "true",
	})
	return err
}

// previewBaseline reads the Public Sessions that a capture records.
func (handlers operationHandlers) previewBaseline(
	request *http.Request,
	actor auth.Account,
	eventID int,
	preview *operationPreview,
) error {
	if _, err := controlForm(request); err != nil {
		return err
	}
	return handlers.readBaseline(request, actor, eventID, preview)
}

// readBaseline reads the baseline preview. A captured baseline is a
// status, not an error.
func (handlers operationHandlers) readBaseline(
	request *http.Request,
	actor auth.Account,
	eventID int,
	preview *operationPreview,
) error {
	found, err := handlers.baseline.Preview(request.Context(), actor, eventID)
	if errors.Is(err, schedulebaseline.ErrAlreadyCaptured) {
		preview.baselineCaptured = true
		return nil
	}
	if err != nil {
		return err
	}
	preview.baseline = &found
	return nil
}

// captureBaseline confirms one baseline preview from the posted fields
// only, so an exact resubmit replays.
func (handlers operationHandlers) captureBaseline(
	request *http.Request,
	actor auth.Account,
	eventID int,
) error {
	form, err := controlForm(request)
	if err != nil {
		return err
	}
	revision, err := controlRevision(form, "published_revision")
	if err != nil {
		return err
	}
	if form.Get("confirmed") != "true" {
		return errBaselineConfirmation
	}
	_, err = handlers.capture.Capture(request.Context(), actor, schedulebaseline.CaptureInput{
		EventID: eventID, CommandID: form.Get("command_id"),
		Confirmation: schedulebaseline.Confirmation{
			PublishedRevision: revision, Fingerprint: form.Get("fingerprint"),
		},
		AcknowledgedEventName: form.Get("acknowledged_event_name"),
	})
	return err
}

func (handlers operationHandlers) previewTarget(
	request *http.Request,
	actor auth.Account,
	eventID int,
	preview *operationPreview,
) error {
	adjustment, err := operationAdjustment(request)
	if err != nil {
		return errInvalidOperationInput
	}
	found, err := handlers.sessions.PreviewAdjustTarget(
		request.Context(),
		actor,
		sessioncontrol.PreviewAdjustTargetInput{
			EventID: eventID, SessionID: preview.sessionID, Adjustment: adjustment,
		},
	)
	if err != nil {
		// A refused preview has no target to confirm.
		return err
	}
	preview.adjustment, preview.preset, preview.target = adjustment.Duration, adjustment.Preset, &found
	return nil
}

func (handlers operationHandlers) adjustTarget(
	request *http.Request,
	actor auth.Account,
	eventID int,
	preview *operationPreview,
) error {
	adjustment, err := operationAdjustment(request)
	if err != nil {
		return errInvalidOperationInput
	}
	_, err = handlers.sessions.AdjustTarget(
		request.Context(),
		actor,
		sessioncontrol.AdjustTargetInput{
			EventID: eventID, SessionID: preview.sessionID,
			CommandID:                 request.Form.Get("command_id"),
			ExpectedLiveStateRevision: preview.revision,
			Adjustment:                adjustment,
			PreviewFingerprint:        request.Form.Get("preview_fingerprint"),
			Confirmed:                 request.Form.Get("confirmed") == "true",
			HardBoundaryConfirmed:     request.Form.Get("hard_boundary_confirmed") == "true",
		},
	)
	return err
}

func (handlers operationHandlers) previewReinstate(
	request *http.Request,
	actor auth.Account,
	event events.Event,
	preview *operationPreview,
) error {
	forecastStart, err := planningFormTime(
		request.Form.Get("forecast_start"),
		event.Timezone,
		"",
		time.Time{},
	)
	if err != nil {
		return errInvalidOperationInput
	}
	return handlers.previewReinstateAt(
		request,
		actor,
		event.ID,
		preview,
		forecastStart,
	)
}

func (handlers operationHandlers) previewReinstateAt(
	request *http.Request,
	actor auth.Account,
	eventID int,
	preview *operationPreview,
	forecastStart time.Time,
) error {
	laneIDs, locationIDs, err := operationPlacement(request)
	if err != nil {
		return err
	}
	found, err := handlers.sessions.PreviewReinstate(
		request.Context(),
		actor,
		sessioncontrol.PreviewReinstateInput{
			EventID: eventID, SessionID: preview.sessionID,
			ForecastStart: forecastStart, LaneIDs: laneIDs, LocationIDs: locationIDs,
		},
	)
	preview.forecastStart = forecastStart
	preview.laneIDs, preview.locationIDs = laneIDs, locationIDs
	preview.reinstatement = &found
	return err
}

func (handlers operationHandlers) reinstate(
	request *http.Request,
	actor auth.Account,
	eventID int,
	preview *operationPreview,
) error {
	forecastStart, err := time.Parse(time.RFC3339, request.Form.Get("forecast_start"))
	if err != nil {
		return errInvalidOperationInput
	}
	laneIDs, locationIDs, err := operationPlacement(request)
	if err != nil {
		return err
	}
	_, err = handlers.sessions.Reinstate(
		request.Context(),
		actor,
		sessioncontrol.ReinstateInput{
			EventID: eventID, SessionID: preview.sessionID,
			CommandID:                 request.Form.Get("command_id"),
			ExpectedLiveStateRevision: preview.revision,
			ForecastStart:             forecastStart,
			LaneIDs:                   laneIDs,
			LocationIDs:               locationIDs,
			PreviewFingerprint:        request.Form.Get("preview_fingerprint"),
			Confirmed:                 request.Form.Get("confirmed") == "true",
			HardBoundaryConfirmed:     request.Form.Get("hard_boundary_confirmed") == "true",
		},
	)
	return err
}

func (handlers operationHandlers) renderOperationError(
	response http.ResponseWriter,
	request *http.Request,
	actor auth.Account,
	event events.Event,
	prologue backstagePrologue,
	err error,
	preview operationPreview,
) {
	status, message, known := operationError(err)
	if !known {
		handlers.browser.frontendError(response, request, "submit Session operation", err)
		return
	}
	if refreshErr := handlers.refreshOperationPreview(
		request,
		actor,
		event,
		err,
		&preview,
	); refreshErr != nil {
		status, message, known = operationError(refreshErr)
		if !known {
			handlers.browser.frontendError(
				response,
				request,
				"refresh Session operation preview",
				refreshErr,
			)
			return
		}
		err = refreshErr
	}
	handlers.render(
		response,
		request,
		actor,
		event,
		prologue,
		status,
		operationFormErrors(
			err,
			request.Form.Get("action"),
			preview.sessionID,
			request.Form,
			message,
		),
		preview,
	)
}

func (handlers operationHandlers) refreshOperationPreview(
	request *http.Request,
	actor auth.Account,
	event events.Event,
	reason error,
	preview *operationPreview,
) error {
	if request.Form.Get("action") == "adjust-target" &&
		(errors.Is(reason, sessioncontrol.ErrLiveStateRevisionConflict) ||
			errors.Is(reason, sessioncontrol.ErrTargetPreviewStale) ||
			errors.Is(reason, sessioncontrol.ErrTargetConfirmation) ||
			errors.Is(reason, sessioncontrol.ErrHardBoundaryConfirmation)) {
		return handlers.previewTarget(request, actor, event.ID, preview)
	}
	if request.Form.Get("action") == "reinstate-session" &&
		(errors.Is(reason, sessioncontrol.ErrLiveStateRevisionConflict) ||
			errors.Is(reason, sessioncontrol.ErrReinstatePreviewStale) ||
			errors.Is(reason, sessioncontrol.ErrReinstateConfirmation) ||
			errors.Is(reason, sessioncontrol.ErrHardBoundaryConfirmation)) {
		forecastStart, err := time.Parse(time.RFC3339, request.Form.Get("forecast_start"))
		if err != nil {
			return errInvalidOperationInput
		}
		return handlers.previewReinstateAt(
			request,
			actor,
			event.ID,
			preview,
			forecastStart,
		)
	}
	if request.Form.Get("action") == "pull-forward" && preview.sessionID > 0 &&
		(errors.Is(reason, sessioncontrol.ErrLiveStateRevisionConflict) ||
			errors.Is(reason, sessioncontrol.ErrPullForwardPreviewStale) ||
			errors.Is(reason, sessioncontrol.ErrPullForwardConfirmation)) {
		return handlers.readPullForward(request, actor, event.ID, preview)
	}
	if request.Form.Get("action") == "capture-schedule-baseline" &&
		(errors.Is(reason, schedulebaseline.ErrStalePreview) ||
			errors.Is(reason, schedulebaseline.ErrNonActiveAcknowledgment) ||
			errors.Is(reason, errBaselineConfirmation)) {
		return handlers.readBaseline(request, actor, event.ID, preview)
	}
	if request.Form.Get("action") == "end-session" &&
		(errors.Is(reason, sessioncontrol.ErrLiveStateRevisionConflict) ||
			errors.Is(reason, sessioncontrol.ErrDeferredEntriesConfirmation) ||
			errors.Is(reason, sessioncontrol.ErrDeferredEntriesPreviewStale)) {
		found, err := handlers.competition.PreflightEnd(
			request.Context(),
			actor,
			event.ID,
			preview.sessionID,
		)
		preview.end = &found
		return err
	}
	return nil
}

// operationFormErrorRules is the classify-error-to-field table for
// operationFormErrors' common shape. Adding a new validation rule means
// adding one row here; order matters, since the first matching row wins.
var operationFormErrorRules = []formErrorRule{
	ruleValidation(func(validation *rundown.ValidationError) (string, string, string) {
		return validation.Field, operationFieldLabel(validation.Field), validation.Message
	}),
	rule(matchAll(matchErr(displays.ErrInvalidDisplay), matchAction("enroll-display")),
		"code", "Enrollment code", "Enter a valid Enrollment code."),
	rule(matchAll(matchErr(displays.ErrAssignmentReference), matchAction("assign-display")),
		"location_id", "Location", "Choose a location from the active Event."),
	rule(matchAll(matchErr(sessioncontrol.ErrHardBoundaryConfirmation), matchAction("adjust-target")),
		"hard_boundary_confirmed", "Hard Boundary confirmation", "Confirm Hard Boundary movement."),
	rule(matchAll(matchAction("adjust-target"),
		matchErrAny(sessioncontrol.ErrLiveStateRevisionConflict, sessioncontrol.ErrTargetPreviewStale)),
		"confirmed", "Adjust Target confirmation",
		"The timing preview changed; review and confirm Adjust Target again."),
	rule(matchAll(matchErr(sessioncontrol.ErrTargetConfirmation), matchAction("adjust-target")),
		"confirmed", "Adjust Target confirmation", "Confirm Adjust Target."),
	rule(matchAll(matchErr(sessioncontrol.ErrHardBoundaryConfirmation), matchAction("reinstate-session")),
		"hard_boundary_confirmed", "Hard Boundary confirmation", "Confirm Hard Boundary movement."),
	rule(matchAll(matchAction("reinstate-session"),
		matchErrAny(sessioncontrol.ErrLiveStateRevisionConflict, sessioncontrol.ErrReinstatePreviewStale)),
		"confirmed", "Reinstate confirmation",
		"The placement preview changed; review and confirm Reinstate again."),
	rule(matchAll(matchErr(sessioncontrol.ErrReinstateConfirmation), matchAction("reinstate-session")),
		"confirmed", "Reinstate confirmation", "Confirm Reinstate."),
	rule(matchAll(matchAction("end-session"),
		matchErrAny(sessioncontrol.ErrLiveStateRevisionConflict, sessioncontrol.ErrDeferredEntriesPreviewStale)),
		"confirmed_deferred_entries", "Deferred Entries confirmation",
		"The deferred Entry preview changed; review and confirm again."),
	rule(matchAll(matchAction("pull-forward"),
		matchErrAny(sessioncontrol.ErrLiveStateRevisionConflict, sessioncontrol.ErrPullForwardPreviewStale)),
		"confirmed", "Pull Forward confirmation",
		"The timing preview changed; review and confirm Pull Forward again."),
	rule(matchAll(matchErr(sessioncontrol.ErrPullForwardConfirmation), matchAction("pull-forward")),
		"confirmed", "Pull Forward confirmation", "Confirm Pull Forward."),
	rule(matchAll(matchErr(sessioncontrol.ErrLiveDetailConfirmation), matchAction("correct-live-details")),
		"confirmed", "Correction confirmation", "Confirm the correction."),
	ruleValidation(func(refused *sessioncontrol.LiveDetailRuleError) (string, string, string) {
		if refused.Corrected {
			return "update_fields", "Fields to correct",
				"The corrected " + strings.ReplaceAll(refused.Fact(), "_", " ") + " " + refused.Message + "."
		}
		return "update_fields", "Fields to correct",
			"The Session Draft breaks a Session rule: " + refused.Fact() + " " + refused.Message +
				". Fix the Session on the Planning page first."
	}),
	rule(matchAll(matchErr(sessioncontrol.ErrLiveDetailFields), matchAction("correct-live-details")),
		"update_fields", "Fields to correct",
		"Choose at least one field; a title needs 1 to 200 characters without control characters, a speaker at most 200, public details at most 10,000."),
	rule(matchAll(matchErr(schedulebaseline.ErrStalePreview), matchAction("capture-schedule-baseline")),
		"confirmed", "Capture confirmation",
		"The Public Schedule changed; review the preview and capture again."),
	rule(matchAll(matchErr(errBaselineConfirmation), matchAction("capture-schedule-baseline")),
		"confirmed", "Capture confirmation", "Confirm the capture."),
	rule(matchAll(matchErr(schedulebaseline.ErrNonActiveAcknowledgment), matchAction("capture-schedule-baseline")),
		"acknowledged_event_name", "Event name", "Type the Event name exactly as shown."),
	rule(matchAll(matchErr(sessioncontrol.ErrDeferredEntriesConfirmation), matchAction("end-session")),
		"confirmed_deferred_entries", "Deferred Entries confirmation", "Confirm deferred Entries."),
	rule(matchAll(matchErr(errInvalidOperationInput), matchAction("preview-adjust-target")),
		"adjustment", "Target adjustment", "Enter a duration such as 5m."),
	rule(matchAll(matchErr(sessioncontrol.ErrAdjustmentDuration), matchAction("preview-adjust-target")),
		"adjustment", "Target adjustment",
		"Enter whole seconds, not zero, and no more than 24 hours earlier or later."),
	rule(matchAll(matchErr(errInvalidOperationInput), matchAction("preview-reinstate")),
		"forecast_start", "New Forecast Start", "Enter a valid Forecast Start."),
	rule(matchErr(sessioncontrol.ErrCancelConfirmation),
		"confirmed", "Cancellation confirmation", "Confirm cancellation."),
	rule(matchErr(sessioncontrol.ErrCancellationText),
		"public_cancellation_message", "Public cancellation message", ""),
	rule(matchErr(sessioncontrol.ErrReinstatePlacement),
		"lane_ids", "Lane IDs", ""),
}

func operationFormErrors(
	err error,
	action string,
	sessionID int,
	values url.Values,
	message string,
) frontend.FormErrors {
	if action == "assign-display" {
		sessionID, _ = strconv.Atoi(values.Get("display_id"))
	}
	field, label, fieldMessage, fieldAction := resolveFormErrorField(operationFormErrorRules, err, action)
	return formErrorResult(field, label, fieldMessage, fieldAction, message,
		func(field, action string) string {
			id := sessionID
			if action == "enroll-display" {
				id = 0
			}
			return frontend.OperationFieldID(action, id, field)
		},
	)
}

func operationFieldLabel(field string) string {
	switch field {
	case "lane_ids":
		return "Lane IDs"
	case "location_ids":
		return "Location IDs"
	case "display_id":
		return "Display ID"
	case "location_id":
		return "Location"
	case "view_key":
		return "View"
	case "display_group_keys":
		return "Display Group keys"
	case "name":
		return "Display name"
	default:
		return field
	}
}

func operationSessionInput(request *http.Request) (int, int, error) {
	sessionID, err := strconv.Atoi(request.Form.Get("session_id"))
	if err != nil || sessionID <= 0 {
		return 0, 0, errInvalidOperationInput
	}
	revision, err := strconv.Atoi(request.Form.Get("expected_live_state_revision"))
	if err != nil || revision < 0 {
		return 0, 0, errInvalidOperationInput
	}
	return sessionID, revision, nil
}

func operationIDs(values []string, field, label string) ([]int, error) {
	ids, err := positiveFormIDs(values)
	if err != nil || len(ids) == 0 {
		return nil, formValidationError(
			field,
			"Select at least one "+label+".",
		)
	}
	return ids, nil
}

// operationAdjustment reads a Target adjustment. A preset form sends
// preset=true, so the service checks the duration against the presets
// that the Event configures when it previews and when it adjusts.
func operationAdjustment(request *http.Request) (sessioncontrol.TargetAdjustment, error) {
	adjustment, err := time.ParseDuration(request.Form.Get("adjustment"))
	if err != nil {
		return sessioncontrol.TargetAdjustment{}, errInvalidOperationInput
	}
	return sessioncontrol.TargetAdjustment{
		Duration: adjustment, Preset: request.Form.Get("preset") == "true",
	}, nil
}

func operationPlacement(request *http.Request) ([]int, []int, error) {
	laneIDs, err := operationIDs(request.Form["lane_ids"], "lane_ids", "Lane")
	if err != nil {
		return nil, nil, err
	}
	locationIDs, err := operationIDs(
		request.Form["location_ids"],
		"location_ids",
		"Location",
	)
	if err != nil {
		return nil, nil, err
	}
	return laneIDs, locationIDs, nil
}

func operationError(err error) (int, string, bool) {
	var validation *rundown.ValidationError
	switch {
	case errors.As(err, &validation):
		return http.StatusBadRequest, "Check the operation details and try again.", true
	case errors.Is(err, errInvalidOperationInput),
		errors.Is(err, errControlForm):
		return http.StatusBadRequest, "Check the operation details and try again.", true
	case errors.Is(err, command.ErrInvalidID):
		return http.StatusUnprocessableEntity, "A valid command identity is required.", true
	case errors.Is(err, competition.ErrInvalidInput):
		return http.StatusBadRequest, "Check the Competition operation details and try again.", true
	case errors.Is(err, competition.ErrOperatorRequired):
		return http.StatusForbidden, "Session operation authority required.", true
	case errors.Is(err, competition.ErrCompetitionNotFound):
		return http.StatusNotFound, "Competition not found.", true
	case errors.Is(err, displays.ErrAdministratorRequired):
		return http.StatusForbidden, "Administrator authority required.", true
	case errors.Is(err, displays.ErrInvalidDisplay),
		errors.Is(err, displays.ErrAssignmentReference):
		return http.StatusUnprocessableEntity, "Check the Display details and try again.", true
	case errors.Is(err, displays.ErrEnrollmentUnavailable),
		errors.Is(err, displays.ErrDisplayAlreadyEnrolled),
		errors.Is(err, displays.ErrCommandConflict):
		return http.StatusConflict, err.Error(), true
	case errors.Is(err, displays.ErrDisplayNotFound):
		return http.StatusNotFound, "Display not found.", true
	case errors.Is(err, schedulebaseline.ErrProducerRequired):
		return http.StatusForbidden, "Producer authority required.", true
	case errors.Is(err, schedulebaseline.ErrStalePreview):
		return http.StatusConflict, "The Public Schedule changed; review the preview again.", true
	case errors.Is(err, schedulebaseline.ErrAlreadyCaptured):
		return http.StatusConflict, "The Public Schedule Baseline is already captured.", true
	case errors.Is(err, schedulebaseline.ErrInvalidBaseline):
		return http.StatusUnprocessableEntity, "Every Public Session needs a valid Forecast Start before capture.", true
	case errors.Is(err, schedulebaseline.ErrNonActiveAcknowledgment),
		errors.Is(err, errBaselineConfirmation):
		return http.StatusUnprocessableEntity, "Check the Public Schedule Baseline details and try again.", true
	case errors.Is(err, sessioncontrol.ErrTimedRevealSettlement):
		return http.StatusServiceUnavailable, "Results are being published. Try again.", true
	case errors.Is(err, sessioncontrol.ErrLiveStateRevisionConflict):
		return http.StatusConflict, "Session changed; reload and try again.", true
	case errors.Is(err, sessioncontrol.ErrCompetitionPreflightBlocked):
		return http.StatusConflict, "Competition readiness blocks Session start.", true
	case errors.Is(err, sessioncontrol.ErrDeferredEntriesConfirmation),
		errors.Is(err, sessioncontrol.ErrDeferredEntriesPreviewStale):
		return http.StatusConflict, "Deferred Entries changed or require confirmation.", true
	case errors.Is(err, sessioncontrol.ErrPrizegivingResultsUnresolved):
		return http.StatusConflict, "Unresolved Results block Session end.", true
	case errors.Is(err, sessioncontrol.ErrOperatorRequired),
		errors.Is(err, sessioncontrol.ErrProducerRequired),
		errors.Is(err, sessioncontrol.ErrSessionScopeRequired):
		return http.StatusForbidden, "Session operation authority required.", true
	case errors.Is(err, sessioncontrol.ErrSessionNotFound):
		return http.StatusNotFound, "Session not found.", true
	case errors.Is(err, sessioncontrol.ErrSessionLifecycleTransition),
		errors.Is(err, sessioncontrol.ErrEventNotActive):
		return http.StatusConflict, "Session operation is no longer available.", true
	case errors.Is(err, sessioncontrol.ErrTargetPreviewStale),
		errors.Is(err, sessioncontrol.ErrReinstatePreviewStale),
		errors.Is(err, sessioncontrol.ErrPullForwardPreviewStale):
		return http.StatusConflict, "Timing preview is stale; run it again.", true
	case errors.Is(err, sessioncontrol.ErrTargetConfirmation),
		errors.Is(err, sessioncontrol.ErrHardBoundaryConfirmation),
		errors.Is(err, sessioncontrol.ErrReinstateConfirmation),
		errors.Is(err, sessioncontrol.ErrPullForwardConfirmation):
		return http.StatusConflict, "Confirm the timing preview and Hard Boundary warning.", true
	case errors.Is(err, sessioncontrol.ErrReinstatePlacement),
		errors.Is(err, sessioncontrol.ErrPresetNotConfigured),
		errors.Is(err, sessioncontrol.ErrAdjustmentDuration),
		errors.Is(err, sessioncontrol.ErrTargetBeforeNow),
		errors.Is(err, sessioncontrol.ErrNoCountdownTarget),
		errors.Is(err, sessioncontrol.ErrCancelConfirmation),
		errors.Is(err, sessioncontrol.ErrCancellationText),
		errors.Is(err, sessioncontrol.ErrLiveDetailConfirmation),
		errors.Is(err, sessioncontrol.ErrLiveDetailFields):
		return http.StatusUnprocessableEntity, "Check the Session operation details and try again.", true
	default:
		return 0, "", false
	}
}

func (handlers operationHandlers) render(
	response http.ResponseWriter,
	request *http.Request,
	actor auth.Account,
	event events.Event,
	prologue backstagePrologue,
	status int,
	formErrors frontend.FormErrors,
	preview operationPreview,
) {
	var state rundown.CrewRundown
	var err error
	if actor.CanOperateEvent(event.ID) && canReadBackstageRundown(actor, event.ID) {
		state, err = handlers.rundown.CrewRundown(request.Context(), actor, event.ID)
	} else if !actor.CanOperateEvent(event.ID) {
		state.Locations, err = handlers.rundown.DisplayLocations(
			request.Context(), actor, event.ID,
		)
	}
	if err != nil {
		handlers.browser.frontendError(response, request, "read Session operations", err)
		return
	}
	displayStatuses, err := handlers.displays.List(
		request.Context(),
		actor,
		handlers.stream,
	)
	displaysAvailable := true
	if errors.Is(err, displays.ErrCrewRequired) {
		displayStatuses = nil
		displaysAvailable = false
	} else if err != nil {
		handlers.browser.frontendError(response, request, "read Display operations", err)
		return
	}
	commandIDs := make(map[string]string, len(state.Sessions)*5)
	operableSessionIDs := make(map[int]bool, len(state.Sessions))
	for _, session := range state.Sessions {
		if session.ID == preview.sessionID && preview.shown() {
			preview.revision = session.LiveStateRevision
		}
		if !canAccessCompetition(actor, event.ID, session) {
			continue
		}
		operableSessionIDs[session.ID] = true
		for _, action := range []string{
			"start-session",
			"end-session",
			"cancel-session",
			"adjust-target",
			"reinstate-session",
			"pull-forward",
			"correct-live-details",
		} {
			commandIDs[action+":"+strconv.Itoa(session.ID)], err = planningCommandID(
				handlers.browser.random,
			)
			if err != nil {
				handlers.browser.frontendError(
					response, request, "create Session command identity", err,
				)
				return
			}
		}
	}
	displayCommandIDs := make(map[int]string, len(displayStatuses))
	for _, display := range displayStatuses {
		displayCommandIDs[display.ID], err = planningCommandID(handlers.browser.random)
		if err != nil {
			handlers.browser.frontendError(response, request, "create Display command identity", err)
			return
		}
	}
	enrollmentCommandID, err := planningCommandID(handlers.browser.random)
	if err != nil {
		handlers.browser.frontendError(response, request, "create Display Enrollment command identity", err)
		return
	}
	if preview.baseline != nil {
		commandIDs["capture-schedule-baseline"], err = planningCommandID(handlers.browser.random)
		if err != nil {
			handlers.browser.frontendError(response, request, "create Baseline command identity", err)
			return
		}
	}
	handlers.browser.render(
		response,
		request,
		status,
		frontend.Operations(frontend.OperationsPage{
			AccountName: actor.Name, CSRFToken: prologue.CSRFToken,
			ReducedEffects:        prologue.ReducedEffects,
			Navigation:            prologue.Navigation,
			Event:                 event,
			Rundown:               state,
			Displays:              displayStatuses,
			DisplaysAvailable:     displaysAvailable,
			CommandIDs:            commandIDs,
			OperableSessionIDs:    operableSessionIDs,
			DisplayCommandIDs:     displayCommandIDs,
			EnrollmentCommandID:   enrollmentCommandID,
			CanAdministerDisplays: actor.Administrator,
			CanProduce:            actor.CanProduceEvent(event.ID),
			TargetPreview:         preview.target,
			EndPreflight:          preview.end,
			PreviewSessionID:      preview.sessionID,
			PreviewRevision:       preview.revision,
			Adjustment:            preview.adjustment,
			AdjustmentPreset:      preview.preset,
			ReinstatePreview:      preview.reinstatement,
			PullForwardPreview:    preview.pullForward,
			BaselinePreview:       preview.baseline,
			BaselineCaptured:      preview.baselineCaptured,
			ForecastStart:         preview.forecastStart,
			LaneIDs:               preview.laneIDs,
			LocationIDs:           preview.locationIDs,
			SubmittedAction:       request.Form.Get("action"),
			Form:                  request.Form,
			Errors:                formErrors,
		}),
	)
}
