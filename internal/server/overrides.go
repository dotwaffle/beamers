package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/dotwaffle/beamers/internal/auth"
	"github.com/dotwaffle/beamers/internal/command"
	"github.com/dotwaffle/beamers/internal/overrides"
	"github.com/dotwaffle/beamers/internal/store"
)

// maxDisplayOverrideBodyBytes bounds one Display Override JSON request that
// carries text. The largest text is the Override text of 2,000 characters.
// A JSON client that escapes each four-byte character as "\uXXXX\uXXXX"
// sends 12 bytes for it, so the text is 12 x 2,000 = 24,000 bytes. The 8 KiB
// JSON limit stays as the allowance for the other fields.
const maxDisplayOverrideBodyBytes = maxEncodedCharacterBytes*store.MaxDisplayOverrideTextCharacters +
	maxAuthBodyBytes

// maxStageMessageConfigurationBodyBytes bounds one Stage Message
// configuration request. Each of at most 32 presets has text of 2,000
// characters and two keys of 100 characters. At 12 bytes for each
// character that is 12 x 32 x 2,200 = 844,800 bytes. The 8 KiB JSON limit
// stays as the allowance for the other fields.
const maxStageMessageConfigurationBodyBytes = maxEncodedCharacterBytes*store.MaxStageMessagePresets*
	(store.MaxDisplayOverrideTextCharacters+100+100) + maxAuthBodyBytes

type overrideHandlers struct {
	authentication     *auth.Service
	service            *overrides.Service
	buildVersion       string
	logger             *slog.Logger
	allowPlaintextCrew bool
}

func registerOverrideRoutes(
	mux *routeMux,
	authentication *auth.Service,
	service *overrides.Service,
	buildVersion string,
	logger *slog.Logger,
	listenerAddress net.Addr,
) {
	handlers := overrideHandlers{
		authentication: authentication, service: service,
		buildVersion: buildVersion, logger: logger,
		allowPlaintextCrew: listenerIsLoopback(listenerAddress),
	}
	mux.HandleFunc(
		"/crew/events/{eventID}/stage-message-configuration",
		crewRoute(),
		handlers.configureStageMessages,
	)
	mux.HandleFunc(
		"/crew/events/{eventID}/stage-messages",
		crewRoute(),
		handlers.sendStageMessage,
	)
	mux.HandleFunc(
		"/crew/events/{eventID}/stage-messages/preview",
		crewRoute(),
		handlers.previewStageMessage,
	)
	mux.HandleFunc(
		"/crew/events/{eventID}/technical-difficulties",
		crewRoute(),
		handlers.activateTechnicalDifficulties,
	)
	mux.HandleFunc(
		"/crew/events/{eventID}/technical-difficulties/preview",
		crewRoute(),
		handlers.previewTechnicalDifficulties,
	)
	mux.HandleFunc(
		"/crew/events/{eventID}/overrides/{overrideID}/clear",
		crewRoute(),
		handlers.clearOverride,
	)
	mux.HandleFunc(
		"/crew/events/{eventID}/overrides",
		crewRoute(),
		handlers.listActiveOverrides,
	)
	mux.HandleFunc(
		"/crew/events/{eventID}/urgent-notices/preview",
		crewRoute(),
		handlers.previewUrgentNotice,
	)
	mux.HandleFunc(
		"/crew/events/{eventID}/urgent-notices",
		crewRoute(),
		handlers.activateUrgentNotice,
	)
	mux.HandleFunc(
		"/crew/events/{eventID}/emergency-alerts/preview",
		crewRoute(),
		handlers.previewEmergencyAlert,
	)
	mux.HandleFunc(
		"/crew/events/{eventID}/emergency-alerts",
		crewRoute(),
		handlers.activateEmergencyAlert,
	)
	mux.HandleFunc(
		"/crew/events/{eventID}/emergency-alerts/confirmation",
		routeContract{kind: crewInterface, browserWarningPage: true},
		handlers.emergencyAlertConfirmation,
	)
	mux.HandleFunc(
		"/crew/events/{eventID}/overrides/{overrideID}/clear-confirmation",
		crewRoute(),
		handlers.emergencyClearConfirmation,
	)
}

func (handlers overrideHandlers) emergencyAlertConfirmation(
	response http.ResponseWriter,
	request *http.Request,
) {
	if request.Method != http.MethodGet && request.Method != http.MethodPost {
		response.Header().Set("Allow", "GET, POST")
		http.Error(response, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !requestAllowed(response, request, request.Method, handlers.allowPlaintextCrew) {
		return
	}
	actor, eventID, ok := handlers.commandContext(response, request, true)
	if !ok {
		return
	}
	response.Header().Set(clientBuildHeader, handlers.buildVersion)
	if request.Method == http.MethodPost {
		if err := request.ParseForm(); err != nil {
			http.Error(response, "invalid request", http.StatusBadRequest)
			return
		}
		if request.Form.Get("build_version") != handlers.buildVersion {
			input := priorityFormInput(eventID, request)
			preview, previewErr := handlers.service.PreviewEmergencyAlert(
				request.Context(), actor, input,
			)
			if previewErr != nil {
				handlers.writePriorityPreview(response, request, nil, previewErr)
				return
			}
			handlers.writeEmergencyAlertConfirmation(
				response,
				request,
				preview,
				http.StatusConflict,
				"Beamers changed; review this refreshed Emergency Alert before confirming.",
			)
			return
		}
		input := priorityFormInput(eventID, request)
		input.Confirmed = true
		result, err := handlers.service.ActivateEmergencyAlert(request.Context(), actor, input)
		if result.Nondurable {
			handlers.logDegradedEmergency(
				request.Context(),
				"storage unavailable; activated nondurable Emergency Alert",
				eventID,
				actor.ID,
				input.CommandID,
			)
		} else if err != nil && handlers.service.DegradedCause() != nil {
			handlers.logDegradedEmergency(
				request.Context(),
				"storage unavailable; Emergency activation requires degraded reconfirmation",
				eventID,
				actor.ID,
				input.CommandID,
			)
		}
		if err == nil && !result.Nondurable {
			// #nosec G710 -- commandContext parses eventID as an integer.
			http.Redirect(response, request, controlPath(eventID), http.StatusSeeOther)
			return
		}
		handlers.writeResult(response, request, result, err)
		return
	}
	input, rawTargetID, fieldID, message := emergencyQueryInput(eventID, request)
	if fieldID != "" {
		handlers.writeEmergencyAlertCorrection(
			response,
			request,
			eventID,
			input,
			rawTargetID,
			fieldID,
			message,
		)
		return
	}
	preview, err := handlers.service.PreviewEmergencyAlert(request.Context(), actor, input)
	if errors.Is(err, overrides.ErrInvalidInput) {
		fieldID = "emergency-target-key"
		message = "Enter a valid Display Group key."
		handlers.writeEmergencyAlertCorrection(
			response,
			request,
			eventID,
			input,
			rawTargetID,
			fieldID,
			message,
		)
		return
	}
	if err != nil {
		handlers.writePriorityPreview(response, request, nil, err)
		return
	}
	if preview.Nondurable {
		handlers.logDegradedEmergency(
			request.Context(),
			"storage unavailable; previewing nondurable Emergency Alert",
			eventID,
			actor.ID,
			"",
		)
	}
	handlers.writeEmergencyAlertConfirmation(
		response, request, preview, http.StatusOK, "",
	)
}

func (handlers overrideHandlers) writeEmergencyAlertCorrection(
	response http.ResponseWriter,
	request *http.Request,
	eventID int,
	input overrides.PriorityInput,
	rawTargetID string,
	fieldID string,
	message string,
) {
	response.Header().Set("Content-Type", "text/html; charset=utf-8")
	response.WriteHeader(http.StatusBadRequest)
	if err := overrides.EmergencyAlertCorrectionPage( //nolint:contextcheck // Generated templ closures receive context when rendered.
		eventID,
		input,
		rawTargetID,
		fieldID,
		message,
	).Render(request.Context(), response); err != nil {
		handlers.logger.ErrorContext(
			request.Context(),
			"write Emergency correction",
			"error",
			err,
		)
	}
}

func (handlers overrideHandlers) writeEmergencyAlertConfirmation(
	response http.ResponseWriter,
	request *http.Request,
	preview overrides.PriorityPreview,
	status int,
	message string,
) {
	commandID, err := confirmationCommandID("emergency")
	if err != nil {
		handlers.logger.ErrorContext(request.Context(), "create Emergency command identity", "error", err)
		http.Error(response, "Emergency confirmation unavailable", http.StatusInternalServerError)
		return
	}
	response.Header().Set("Content-Type", "text/html; charset=utf-8")
	response.WriteHeader(status)
	if err = overrides.EmergencyAlertConfirmationPage(
		preview, commandID, handlers.buildVersion, message,
	).
		Render(request.Context(), response); err != nil {
		handlers.logger.ErrorContext(request.Context(), "write Emergency confirmation", "error", err)
	}
}

func confirmationCommandID(prefix string) (string, error) {
	var nonce [12]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", err
	}
	return prefix + "-" + hex.EncodeToString(nonce[:]), nil
}

func (handlers overrideHandlers) emergencyClearConfirmation(
	response http.ResponseWriter,
	request *http.Request,
) {
	if request.Method != http.MethodGet && request.Method != http.MethodPost {
		response.Header().Set("Allow", "GET, POST")
		http.Error(response, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !requestAllowed(response, request, request.Method, handlers.allowPlaintextCrew) {
		return
	}
	actor, eventID, ok := handlers.commandContext(response, request, true)
	if !ok {
		return
	}
	response.Header().Set(clientBuildHeader, handlers.buildVersion)
	overrideID, err := positivePathID(request, "overrideID")
	if err != nil {
		http.Error(response, "Display Override not found", http.StatusNotFound)
		return
	}
	if request.Method == http.MethodPost {
		if err = request.ParseForm(); err != nil {
			http.Error(response, "invalid request", http.StatusBadRequest)
			return
		}
		if request.Form.Get("build_version") != handlers.buildVersion {
			handlers.writeEmergencyClearConfirmation(
				response,
				request,
				actor,
				eventID,
				overrideID,
				http.StatusConflict,
				"Beamers changed; review this refreshed Emergency Alert clear before confirming.",
			)
			return
		}
		revision, parseErr := strconv.Atoi(request.FormValue("expected_revision"))
		if parseErr != nil {
			http.Error(response, "invalid request", http.StatusBadRequest)
			return
		}
		result, clearErr := handlers.service.Clear(request.Context(), actor, overrides.ClearInput{
			EventID: eventID, OverrideID: overrideID, ExpectedRevision: revision,
			CommandID: request.FormValue("command_id"), Confirmed: true,
			ConfirmationMethod: request.FormValue("confirmation_method"),
		})
		if result.Nondurable {
			handlers.logDegradedEmergency(
				request.Context(),
				"storage unavailable; cleared nondurable Emergency Alert",
				eventID,
				actor.ID,
				request.FormValue("command_id"),
			)
		} else if clearErr != nil && handlers.service.DegradedCause() != nil {
			handlers.logDegradedEmergency(
				request.Context(),
				"storage unavailable; Emergency clear requires degraded reconfirmation",
				eventID,
				actor.ID,
				request.FormValue("command_id"),
			)
		}
		if clearErr == nil && !result.Nondurable {
			// #nosec G710 -- commandContext parses eventID as an integer.
			http.Redirect(response, request, controlPath(eventID), http.StatusSeeOther)
			return
		}
		handlers.writeResult(response, request, result, clearErr)
		return
	}
	handlers.writeEmergencyClearConfirmation(
		response, request, actor, eventID, overrideID, http.StatusOK, "",
	)
}

func (handlers overrideHandlers) writeEmergencyClearConfirmation(
	response http.ResponseWriter,
	request *http.Request,
	actor auth.Account,
	eventID int,
	overrideID int,
	status int,
	message string,
) {
	active, err := handlers.service.ListActive(request.Context(), actor, eventID)
	if err != nil {
		handlers.writePreviewList(response, request, nil, err)
		return
	}
	for _, item := range active {
		if item.ID != overrideID || item.Kind != store.DisplayOverrideEmergencyAlert {
			continue
		}
		response.Header().Set("Content-Type", "text/html; charset=utf-8")
		response.WriteHeader(status)
		if err = overrides.EmergencyClearConfirmationPage(
			item, handlers.buildVersion, message,
		).
			Render(request.Context(), response); err != nil {
			handlers.logger.ErrorContext(request.Context(), "write Emergency clear confirmation", "error", err)
		}
		return
	}
	http.Error(response, "Display Override not found", http.StatusNotFound)
}

func emergencyQueryInput(
	eventID int,
	request *http.Request,
) (overrides.PriorityInput, string, string, string) {
	rawTargetID := request.URL.Query().Get("target_id")
	targetID, err := strconv.Atoi(rawTargetID)
	if rawTargetID == "" {
		targetID, err = 0, nil
	}
	input := overrides.PriorityInput{
		EventID: eventID, Text: request.URL.Query().Get("text"),
		Target: overrides.Target{
			Type: overrides.TargetType(request.URL.Query().Get("target_type")),
			ID:   targetID, Key: request.URL.Query().Get("target_key"),
		},
	}
	if err != nil || targetID < 0 {
		return input, rawTargetID, "emergency-target-id",
			"Enter a positive numeric target ID."
	}
	if strings.TrimSpace(input.Text) == "" ||
		utf8.RuneCountInString(input.Text) > store.MaxDisplayOverrideTextCharacters {
		return input, rawTargetID, "emergency-text",
			"Enter an Emergency Alert message of at most 2000 characters."
	}
	switch string(input.Target.Type) {
	case "Event", "Public", "Crew":
		if input.Target.ID != 0 {
			return input, rawTargetID, "emergency-target-id",
				"Leave the numeric target ID empty."
		}
		if strings.TrimSpace(input.Target.Key) != "" {
			return input, rawTargetID, "emergency-target-key",
				"Leave the Display Group key empty."
		}
	case "Location", "Lane", "ProgramChannel", "Display":
		if input.Target.ID <= 0 {
			return input, rawTargetID, "emergency-target-id",
				"Enter a positive numeric target ID."
		}
		if strings.TrimSpace(input.Target.Key) != "" {
			return input, rawTargetID, "emergency-target-key",
				"Leave the Display Group key empty."
		}
	case "DisplayGroup":
		if input.Target.ID != 0 {
			return input, rawTargetID, "emergency-target-id",
				"Leave the numeric target ID empty."
		}
		if strings.TrimSpace(input.Target.Key) == "" {
			return input, rawTargetID, "emergency-target-key",
				"Enter the Display Group key."
		}
	default:
		return input, rawTargetID, "emergency-target-type",
			"Choose a valid Display target."
	}
	return input, rawTargetID, "", ""
}

func priorityFormInput(eventID int, request *http.Request) overrides.PriorityInput {
	targetID, _ := strconv.Atoi(request.FormValue("target_id"))
	return overrides.PriorityInput{
		EventID: eventID, Text: request.FormValue("text"),
		Target: overrides.Target{
			Type: overrides.TargetType(request.FormValue("target_type")),
			ID:   targetID, Key: request.FormValue("target_key"),
		},
		PreviewFingerprint: request.FormValue("preview_fingerprint"),
		CommandID:          request.FormValue("command_id"),
		ConfirmationMethod: request.FormValue("confirmation_method"),
	}
}

func (handlers overrideHandlers) previewUrgentNotice(
	response http.ResponseWriter,
	request *http.Request,
) {
	handlers.priorityRequest(response, request, true, false, func(
		ctx context.Context, actor auth.Account, input overrides.PriorityInput,
	) (any, error) {
		return handlers.service.PreviewUrgentNotice(ctx, actor, input)
	})
}

func (handlers overrideHandlers) activateUrgentNotice(
	response http.ResponseWriter,
	request *http.Request,
) {
	handlers.priorityRequest(response, request, false, false, func(
		ctx context.Context, actor auth.Account, input overrides.PriorityInput,
	) (any, error) {
		return handlers.service.ActivateUrgentNotice(ctx, actor, input)
	})
}

func (handlers overrideHandlers) previewEmergencyAlert(
	response http.ResponseWriter,
	request *http.Request,
) {
	handlers.priorityRequest(response, request, true, true, func(
		ctx context.Context, actor auth.Account, input overrides.PriorityInput,
	) (any, error) {
		preview, err := handlers.service.PreviewEmergencyAlert(ctx, actor, input)
		if err == nil && preview.Nondurable {
			handlers.logDegradedEmergency(
				ctx,
				"storage unavailable; previewing nondurable Emergency Alert",
				input.EventID,
				actor.ID,
				"",
			)
		}
		return preview, err
	})
}

func (handlers overrideHandlers) activateEmergencyAlert(
	response http.ResponseWriter,
	request *http.Request,
) {
	handlers.priorityRequest(response, request, false, true, func(
		ctx context.Context, actor auth.Account, input overrides.PriorityInput,
	) (any, error) {
		activated, err := handlers.service.ActivateEmergencyAlert(ctx, actor, input)
		if err == nil && activated.Nondurable {
			handlers.logDegradedEmergency(
				ctx,
				"storage unavailable; activated nondurable Emergency Alert",
				input.EventID,
				actor.ID,
				input.CommandID,
			)
		} else if err != nil && handlers.service.DegradedCause() != nil {
			handlers.logDegradedEmergency(
				ctx,
				"storage unavailable; Emergency activation requires degraded reconfirmation",
				input.EventID,
				actor.ID,
				input.CommandID,
			)
		}
		return activated, err
	})
}

func (handlers overrideHandlers) priorityRequest(
	response http.ResponseWriter,
	request *http.Request,
	preview bool,
	allowDegraded bool,
	apply func(context.Context, auth.Account, overrides.PriorityInput) (any, error),
) {
	if !requestAllowed(response, request, http.MethodPost, handlers.allowPlaintextCrew) {
		return
	}
	actor, eventID, ok := handlers.commandContext(response, request, allowDegraded)
	if !ok {
		return
	}
	var input overrides.PriorityInput
	if err := decodeAuthJSONLimit(response, request, &input, maxDisplayOverrideBodyBytes); err != nil {
		http.Error(response, "invalid request", http.StatusBadRequest)
		return
	}
	input.EventID = eventID
	result, err := apply(request.Context(), actor, input)
	if preview {
		handlers.writePriorityPreview(response, request, result, err)
		return
	}
	handlers.writeResult(response, request, result, err)
}

func (handlers overrideHandlers) writePriorityPreview(
	response http.ResponseWriter,
	request *http.Request,
	result any,
	err error,
) {
	if message, refused := overrideLocationScopeMessage(err); refused {
		http.Error(response, message, http.StatusForbidden)
		return
	}
	switch {
	case errors.Is(err, overrides.ErrScopeDenied):
		http.Error(response, "Display Group access denied", http.StatusForbidden)
	case errors.Is(err, overrides.ErrNotFound):
		http.Error(response, "Display Override not found", http.StatusNotFound)
	case errors.Is(err, overrides.ErrRevision):
		http.Error(response, "Display Override conflict", http.StatusConflict)
	case errors.Is(err, overrides.ErrInvalidInput),
		errors.Is(err, overrides.ErrEventNotActive):
		http.Error(response, "invalid request", http.StatusUnprocessableEntity)
	case err != nil:
		handlers.logger.ErrorContext(request.Context(), "Display Override preview failed", "error", err)
		http.Error(response, "Display Override unavailable", http.StatusInternalServerError)
	default:
		response.Header().Set("Content-Type", "application/json")
		if encodeErr := json.NewEncoder(response).Encode(result); encodeErr != nil {
			handlers.logger.ErrorContext(request.Context(), "write Display Override preview", "error", encodeErr)
		}
	}
}

// overrideLocationScopeMessage returns the crew message for the refusal of
// a Lane-targeted Override to an actor who holds the Lane but not every
// other Lane in its Location. It returns false for every other error, which
// keeps its usual message. The Location name goes between literal quotation
// marks without escapes.
func overrideLocationScopeMessage(err error) (string, bool) {
	var refusal *store.DisplayOverrideLocationScopeError
	if !errors.As(err, &refusal) {
		return "", false
	}
	return "This Override reaches every Display in Location \"" + refusal.LocationName +
		"\". It needs a grant on every Lane there.", true
}

func (handlers overrideHandlers) listActiveOverrides(
	response http.ResponseWriter,
	request *http.Request,
) {
	if !requestAllowed(response, request, http.MethodGet, handlers.allowPlaintextCrew) {
		return
	}
	actor, eventID, ok := handlers.commandContext(response, request, true)
	if !ok {
		return
	}
	result, err := handlers.service.ListActive(request.Context(), actor, eventID)
	handlers.writePreviewList(response, request, result, err)
}

func (handlers overrideHandlers) previewStageMessage(
	response http.ResponseWriter,
	request *http.Request,
) {
	if !requestAllowed(response, request, http.MethodPost, handlers.allowPlaintextCrew) {
		return
	}
	actor, eventID, ok := handlers.commandContext(response, request, false)
	if !ok {
		return
	}
	var input overrides.SendStageMessageInput
	if err := decodeAuthJSONLimit(response, request, &input, maxDisplayOverrideBodyBytes); err != nil {
		http.Error(response, "invalid request", http.StatusBadRequest)
		return
	}
	input.EventID = eventID
	result, err := handlers.service.PreviewStageMessage(request.Context(), actor, input)
	handlers.writePreview(response, request, result, err)
}

func (handlers overrideHandlers) configureStageMessages(
	response http.ResponseWriter,
	request *http.Request,
) {
	if !requestAllowed(response, request, http.MethodPatch, handlers.allowPlaintextCrew) {
		return
	}
	actor, eventID, ok := handlers.commandContext(response, request, false)
	if !ok {
		return
	}
	var input overrides.ConfigureInput
	if err := decodeAuthJSONLimit(response, request, &input, maxStageMessageConfigurationBodyBytes); err != nil {
		http.Error(response, "invalid request", http.StatusBadRequest)
		return
	}
	input.EventID = eventID
	result, err := handlers.service.ConfigureStageMessages(request.Context(), actor, input)
	handlers.writeResult(response, request, result, err)
}

func (handlers overrideHandlers) previewTechnicalDifficulties(
	response http.ResponseWriter,
	request *http.Request,
) {
	if !requestAllowed(response, request, http.MethodPost, handlers.allowPlaintextCrew) {
		return
	}
	actor, eventID, ok := handlers.commandContext(response, request, false)
	if !ok {
		return
	}
	var input overrides.TechnicalDifficultiesInput
	if err := decodeAuthJSONLimit(response, request, &input, maxDisplayOverrideBodyBytes); err != nil {
		http.Error(response, "invalid request", http.StatusBadRequest)
		return
	}
	input.EventID = eventID
	result, err := handlers.service.PreviewTechnicalDifficulties(request.Context(), actor, input)
	handlers.writePreview(response, request, result, err)
}

func (handlers overrideHandlers) sendStageMessage(
	response http.ResponseWriter,
	request *http.Request,
) {
	if !requestAllowed(response, request, http.MethodPost, handlers.allowPlaintextCrew) {
		return
	}
	actor, eventID, ok := handlers.commandContext(response, request, false)
	if !ok {
		return
	}
	var input overrides.SendStageMessageInput
	if err := decodeAuthJSONLimit(response, request, &input, maxDisplayOverrideBodyBytes); err != nil {
		http.Error(response, "invalid request", http.StatusBadRequest)
		return
	}
	input.EventID = eventID
	result, err := handlers.service.SendStageMessage(request.Context(), actor, input)
	handlers.writeResult(response, request, result, err)
}

func (handlers overrideHandlers) activateTechnicalDifficulties(
	response http.ResponseWriter,
	request *http.Request,
) {
	if !requestAllowed(response, request, http.MethodPost, handlers.allowPlaintextCrew) {
		return
	}
	actor, eventID, ok := handlers.commandContext(response, request, false)
	if !ok {
		return
	}
	var input overrides.TechnicalDifficultiesInput
	if err := decodeAuthJSONLimit(response, request, &input, maxDisplayOverrideBodyBytes); err != nil {
		http.Error(response, "invalid request", http.StatusBadRequest)
		return
	}
	input.EventID = eventID
	result, err := handlers.service.ActivateTechnicalDifficulties(request.Context(), actor, input)
	handlers.writeResult(response, request, result, err)
}

func (handlers overrideHandlers) clearOverride(
	response http.ResponseWriter,
	request *http.Request,
) {
	if !requestAllowed(response, request, http.MethodPost, handlers.allowPlaintextCrew) {
		return
	}
	actor, eventID, ok := handlers.commandContext(response, request, true)
	if !ok {
		return
	}
	overrideID, err := positivePathID(request, "overrideID")
	if err != nil {
		http.Error(response, "Display Override not found", http.StatusNotFound)
		return
	}
	var input overrides.ClearInput
	if err = decodeAuthJSON(response, request, &input); err != nil {
		http.Error(response, "invalid request", http.StatusBadRequest)
		return
	}
	input.EventID, input.OverrideID = eventID, overrideID
	result, err := handlers.service.Clear(request.Context(), actor, input)
	if err == nil && result.Nondurable {
		handlers.logDegradedEmergency(
			request.Context(),
			"storage unavailable; cleared nondurable Emergency Alert",
			input.EventID,
			actor.ID,
			input.CommandID,
		)
	} else if err != nil && handlers.service.DegradedCause() != nil {
		handlers.logDegradedEmergency(
			request.Context(),
			"storage unavailable; Emergency clear requires degraded reconfirmation",
			input.EventID,
			actor.ID,
			input.CommandID,
		)
	}
	handlers.writeResult(response, request, result, err)
}

func (handlers overrideHandlers) commandContext(
	response http.ResponseWriter,
	request *http.Request,
	allowDegraded bool,
) (auth.Account, int, bool) {
	cookie, err := sessionCookie(request)
	if err != nil {
		http.Error(response, "authentication required", http.StatusUnauthorized)
		return auth.Account{}, 0, false
	}
	var actor auth.Account
	if allowDegraded {
		actor, err = handlers.authentication.Sessions().AuthenticatePreviouslyValidated(
			request.Context(),
			cookie.Value,
		)
	} else {
		actor, err = handlers.authentication.Sessions().Authenticate(request.Context(), cookie.Value)
	}
	if allowDegraded && handlers.service.DegradedCause() != nil {
		handlers.logDegradedEmergency(
			request.Context(),
			"storage unavailable; Emergency control requires prevalidated authority",
			0,
			actor.ID,
			"",
		)
	}
	if errors.Is(err, auth.ErrInvalidSession) {
		http.Error(response, "authentication required", http.StatusUnauthorized)
		return auth.Account{}, 0, false
	}
	if err != nil {
		handlers.logger.ErrorContext(request.Context(), "Account session lookup failed", "error", err)
		http.Error(response, "authentication unavailable", http.StatusInternalServerError)
		return auth.Account{}, 0, false
	}
	eventID, err := positivePathID(request, "eventID")
	if err != nil {
		http.Error(response, "Event not found", http.StatusNotFound)
		return auth.Account{}, 0, false
	}
	return actor, eventID, true
}

func (handlers overrideHandlers) logDegradedEmergency(
	ctx context.Context,
	message string,
	eventID int,
	actorID int,
	commandID string,
) {
	attributes := []any{"component", "storage"}
	if eventID > 0 {
		attributes = append(attributes, "event_id", eventID)
	}
	if actorID > 0 {
		attributes = append(attributes, "actor_account_id", actorID)
	}
	if commandID != "" {
		attributes = append(attributes, "command_id", commandID)
	}
	if cause := handlers.service.DegradedCause(); cause != nil {
		attributes = append(attributes, "error", cause)
	}
	handlers.logger.ErrorContext(ctx, message, attributes...)
}

func (handlers overrideHandlers) writeResult(
	response http.ResponseWriter,
	request *http.Request,
	result any,
	err error,
) {
	if message, refused := overrideLocationScopeMessage(err); refused {
		http.Error(response, message, http.StatusForbidden)
		return
	}
	switch {
	case errors.Is(err, overrides.ErrProducerRequired),
		errors.Is(err, overrides.ErrScopeDenied):
		http.Error(response, "Display Group access denied", http.StatusForbidden)
	case errors.Is(err, overrides.ErrNotFound):
		http.Error(response, "Display Override not found", http.StatusNotFound)
	case errors.Is(err, overrides.ErrRevision),
		errors.Is(err, overrides.ErrConfigurationRevision),
		errors.Is(err, overrides.ErrCommandConflict):
		http.Error(response, "Display Override conflict", http.StatusConflict)
	case errors.Is(err, overrides.ErrInvalidInput),
		errors.Is(err, overrides.ErrEventNotActive),
		errors.Is(err, command.ErrInvalidID):
		http.Error(response, "invalid request", http.StatusUnprocessableEntity)
	case err != nil:
		handlers.logger.ErrorContext(request.Context(), "Display Override command failed", "error", err)
		http.Error(response, "Display Override unavailable", http.StatusInternalServerError)
	default:
		response.Header().Set("Content-Type", "application/json")
		if encodeErr := json.NewEncoder(response).Encode(result); encodeErr != nil {
			handlers.logger.ErrorContext(request.Context(), "write Display Override", "error", encodeErr)
			return
		}
	}
}

func (handlers overrideHandlers) writePreview(
	response http.ResponseWriter,
	request *http.Request,
	result overrides.Preview,
	err error,
) {
	switch {
	case errors.Is(err, overrides.ErrScopeDenied):
		http.Error(response, "Display Group access denied", http.StatusForbidden)
	case errors.Is(err, overrides.ErrNotFound):
		http.Error(response, "Display Override not found", http.StatusNotFound)
	case errors.Is(err, overrides.ErrInvalidInput),
		errors.Is(err, overrides.ErrEventNotActive):
		http.Error(response, "invalid request", http.StatusUnprocessableEntity)
	case err != nil:
		handlers.logger.ErrorContext(request.Context(), "Display Override preview failed", "error", err)
		http.Error(response, "Display Override unavailable", http.StatusInternalServerError)
	default:
		response.Header().Set("Content-Type", "application/json")
		if encodeErr := json.NewEncoder(response).Encode(result); encodeErr != nil {
			handlers.logger.ErrorContext(request.Context(), "write Display Override preview", "error", encodeErr)
		}
	}
}

func (handlers overrideHandlers) writePreviewList(
	response http.ResponseWriter,
	request *http.Request,
	result []overrides.ActiveOverride,
	err error,
) {
	switch {
	case errors.Is(err, overrides.ErrNotFound):
		http.Error(response, "Display Override not found", http.StatusNotFound)
	case errors.Is(err, overrides.ErrInvalidInput),
		errors.Is(err, overrides.ErrEventNotActive):
		http.Error(response, "invalid request", http.StatusUnprocessableEntity)
	case err != nil:
		handlers.logger.ErrorContext(request.Context(), "list Display Overrides failed", "error", err)
		http.Error(response, "Display Override unavailable", http.StatusInternalServerError)
	default:
		response.Header().Set("Content-Type", "application/json")
		if encodeErr := json.NewEncoder(response).Encode(result); encodeErr != nil {
			handlers.logger.ErrorContext(request.Context(), "write Display Overrides", "error", encodeErr)
		}
	}
}
