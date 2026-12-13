package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/dotwaffle/beamers/internal/auth"
	"github.com/dotwaffle/beamers/internal/command"
	"github.com/dotwaffle/beamers/internal/displays"
	"github.com/dotwaffle/beamers/internal/displaystream"
	"github.com/dotwaffle/beamers/internal/displayviews"
	"github.com/dotwaffle/beamers/internal/prizegivingvalue"
	"github.com/dotwaffle/beamers/internal/programcontrol"
	"github.com/dotwaffle/beamers/internal/store"
)

// programJSONTimeLayout is RFC 3339 in UTC with milliseconds.
const programJSONTimeLayout = "2006-01-02T15:04:05.000Z07:00"

// programJSONItemRef holds exactly the members of the payload identity of a
// Program Item. The client echoes it in each command.
type programJSONItemRef struct {
	Kind    *string                   `json:"kind"`
	EntryID int                       `json:"entry_id,omitzero"`
	Retry   bool                      `json:"retry,omitzero"`
	Result  *programJSONResultItemRef `json:"result,omitzero"`
}

// programJSONResultItemRef names one locked Prizegiving Result Item.
type programJSONResultItemRef struct {
	Kind                 *string `json:"kind"`
	CompetitionSessionID int     `json:"competition_session_id,omitzero"`
	AwardKey             string  `json:"award_key,omitzero"`
	DisplayOrder         *int    `json:"display_order"`
}

// programJSONItem is one Program Item as the console shows it. It holds
// no reveal seed and no unreleased Result data.
type programJSONItem struct {
	Ref           programJSONItemRef     `json:"ref"`
	Title         string                 `json:"title"`
	EntryRevision *int                   `json:"entry_revision,omitzero"`
	Result        *programJSONItemResult `json:"result,omitzero"`
}

type programJSONItemResult struct {
	Status  string `json:"status"`
	Release string `json:"release"`
	Replay  bool   `json:"replay"`
}

type programJSONOwner struct {
	AccountID int    `json:"account_id"`
	Name      string `json:"name"`
	Connected bool   `json:"connected"`
}

type programJSONDisplay struct {
	DisplayID     int    `json:"display_id"`
	Name          string `json:"name"`
	DeliveryState string `json:"delivery_state"`
}

type programJSONEntryOrder struct {
	Revision    int    `json:"revision"`
	Fingerprint string `json:"fingerprint"`
}

// programJSONChannelAnswer is the body of the channel read.
type programJSONChannelAnswer struct {
	Channel programJSONChannel `json:"channel"`
}

// programJSONChannel is the channel that the read answers.
type programJSONChannel struct {
	EventID              int                    `json:"event_id"`
	SessionID            int                    `json:"session_id"`
	Name                 string                 `json:"name"`
	ViewerAccountID      int                    `json:"viewer_account_id"`
	ControlGeneration    string                 `json:"control_generation"`
	LiveStateRevision    int                    `json:"live_state_revision"`
	ControlStateRevision int                    `json:"control_state_revision"`
	TakenAt              string                 `json:"taken_at,omitzero"`
	Previous             *programJSONItem       `json:"previous,omitzero"`
	Current              *programJSONItem       `json:"current,omitzero"`
	Next                 *programJSONItem       `json:"next,omitzero"`
	Preview              *programJSONItem       `json:"preview,omitzero"`
	ProgramOutput        *programJSONItem       `json:"program_output,omitzero"`
	PreviewUnavailable   bool                   `json:"preview_unavailable"`
	Items                []programJSONItem      `json:"items"`
	ControlOwner         *programJSONOwner      `json:"control_owner,omitzero"`
	HandoverRequester    *programJSONOwner      `json:"handover_requester,omitzero"`
	ConsumingDisplays    []programJSONDisplay   `json:"consuming_displays"`
	EntryOrder           *programJSONEntryOrder `json:"entry_order,omitzero"`
}

// programJSONCommon holds the members of every Program command. Required
// members are pointers, so a missing one is refused, not read as zero.
type programJSONCommon struct {
	EventID                      *int    `json:"event_id"`
	CommandID                    *string `json:"command_id"`
	ExpectedAccountID            *int    `json:"expected_account_id"`
	ExpectedControlStateRevision *int    `json:"expected_control_state_revision"`
	ControlGeneration            *string `json:"control_generation"`
}

func (common programJSONCommon) jsonCommandID() string { return *common.CommandID }

func (common programJSONCommon) jsonControlGeneration() string { return *common.ControlGeneration }

// errProgramAccountMismatch means a command names another Account than the
// signed-in one. The handler refuses it before the service runs.
var errProgramAccountMismatch = errors.New("program command Account mismatch")

// requireExpectedAccount refuses a command that the page built for another
// Account. It runs before the service, so nothing of the command runs.
func requireExpectedAccount(actor auth.Account, common programJSONCommon) error {
	if *common.ExpectedAccountID != actor.ID {
		return errProgramAccountMismatch
	}
	return nil
}

type programJSONControl struct {
	programJSONCommon
	Action    *string `json:"action"`
	Confirmed bool    `json:"confirmed"`
}

type programJSONSelectPreview struct {
	programJSONCommon
	Item *programJSONItemRef `json:"item"`
}

type programJSONTake struct {
	programJSONCommon
	Preview                    *programJSONItemRef `json:"preview"`
	ExpectedLiveStateRevision  *int                `json:"expected_live_state_revision"`
	ExpectedEntryOrderRevision *int                `json:"expected_entry_order_revision"`
	EntryOrderFingerprint      string              `json:"entry_order_fingerprint"`
}

type programJSONDeferEntry struct {
	programJSONCommon
	EntryID                 *int `json:"entry_id"`
	ExpectedEntryRevision   *int `json:"expected_entry_revision"`
	ExpectedProgramRevision *int `json:"expected_program_revision"`
}

type programJSONResultAction struct {
	programJSONCommon
	Action                  *string             `json:"action"`
	Item                    *programJSONItemRef `json:"item"`
	ExpectedProgramRevision *int                `json:"expected_program_revision"`
}

// programJSONRead is the decoded channel read.
type programJSONRead struct {
	eventID, sessionID int
}

// programJSONCommand pairs a decoded command body with its session.
type programJSONCommand[Body any] struct {
	sessionID int
	body      Body
}

func (decoded programJSONCommand[Body]) jsonCommandID() string {
	if identified, ok := any(decoded.body).(jsonCommandInput); ok {
		return identified.jsonCommandID()
	}
	return ""
}

// programJSONGeneration is a decoded command that names a control
// generation.
type programJSONGeneration interface {
	jsonControlGeneration() string
}

// jsonControlGeneration returns the control generation that the command
// body names, or "" when it names none.
func (decoded programJSONCommand[Body]) jsonControlGeneration() string {
	if named, ok := any(decoded.body).(programJSONGeneration); ok {
		return named.jsonControlGeneration()
	}
	return ""
}

var (
	programJSONControlActions = map[string]programcontrol.ControlAction{
		string(programcontrol.ControlClaim):           programcontrol.ControlClaim,
		string(programcontrol.ControlRequestHandover): programcontrol.ControlRequestHandover,
		string(programcontrol.ControlHandover):        programcontrol.ControlHandover,
		string(programcontrol.ControlTakeover):        programcontrol.ControlTakeover,
		string(programcontrol.ControlDisconnect):      programcontrol.ControlDisconnect,
	}
	programJSONResultActions = map[string]programcontrol.ResultAction{
		string(programcontrol.ResultReveal):        programcontrol.ResultReveal,
		string(programcontrol.ResultReplayReveal):  programcontrol.ResultReplayReveal,
		string(programcontrol.ResultSkipToFinal):   programcontrol.ResultSkipToFinal,
		string(programcontrol.ResultSkipFromStage): programcontrol.ResultSkipFromStage,
	}
	programJSONItemKinds = map[string]programcontrol.ItemKind{
		string(programcontrol.ItemStandby):  programcontrol.ItemStandby,
		string(programcontrol.ItemUpcoming): programcontrol.ItemUpcoming,
		string(programcontrol.ItemStarting): programcontrol.ItemStarting,
		string(programcontrol.ItemEntry):    programcontrol.ItemEntry,
		string(programcontrol.ItemEnding):   programcontrol.ItemEnding,
		string(programcontrol.ItemResult):   programcontrol.ItemResult,
	}
	programJSONResultKinds = map[string]prizegivingvalue.ItemKind{
		string(prizegivingvalue.ItemCompetitionResults): prizegivingvalue.ItemCompetitionResults,
		string(prizegivingvalue.ItemNoPublicResults):    prizegivingvalue.ItemNoPublicResults,
		string(prizegivingvalue.ItemCompetitionAward):   prizegivingvalue.ItemCompetitionAward,
		string(prizegivingvalue.ItemEventAward):         prizegivingvalue.ItemEventAward,
	}
)

// programJSONReadErrors maps the errors of the channel read. A read records
// nothing, so it has no aborted or failed_precondition answer.
var programJSONReadErrors = []jsonErrorRule{
	{err: programcontrol.ErrOperatorRequired, status: http.StatusForbidden, code: jsonCodePermissionDenied, message: "Program control not permitted"},
	{err: programcontrol.ErrProgramItem, status: http.StatusNotFound, code: jsonCodeNotFound, message: "not found"},
}

// programJSONCommandErrors maps the refusals of a Program command. Each
// one is answered only when a Command Receipt records it; an unrecorded
// error answers internal, so the client keeps the command.
var programJSONCommandErrors = []jsonErrorRule{
	{err: errProgramAccountMismatch, status: http.StatusConflict, code: jsonCodeAccountMismatch, message: "Another Account is signed in; reload the page."},
	{err: programcontrol.ErrOperatorRequired, status: http.StatusForbidden, code: jsonCodePermissionDenied, message: "Program control not permitted", recordedOnly: true},
	{err: programcontrol.ErrControlOwnerRequired, status: http.StatusForbidden, code: jsonCodePermissionDenied, message: "only the Control Owner can do this", recordedOnly: true},
	{err: programcontrol.ErrPreviewItem, status: http.StatusBadRequest, code: jsonCodeInvalidArgument, message: "the selected Preview is not available", recordedOnly: true},
	{err: programcontrol.ErrProgramItem, status: http.StatusBadRequest, code: jsonCodeInvalidArgument, message: "the Program Item is not available", recordedOnly: true},
	{err: programcontrol.ErrEntryDefer, status: http.StatusBadRequest, code: jsonCodeInvalidArgument, message: "the Entry cannot be deferred now", recordedOnly: true},
	{err: programcontrol.ErrEntryOrderInvalid, status: http.StatusBadRequest, code: jsonCodeInvalidArgument, message: "the Entry is not in the Entry Order", recordedOnly: true},
	{err: programcontrol.ErrEntryNotFound, status: http.StatusNotFound, code: jsonCodeNotFound, message: "the Entry was not found", recordedOnly: true},
	{err: programcontrol.ErrSessionNotFound, status: http.StatusNotFound, code: jsonCodeNotFound, message: "the Session was not found", recordedOnly: true},
	{err: programcontrol.ErrControlRevision, status: http.StatusConflict, code: jsonCodeAborted, message: "Program control changed; refresh and try again", recordedOnly: true},
	{err: programcontrol.ErrProgramRevision, status: http.StatusConflict, code: jsonCodeAborted, message: "Program Channel changed; refresh and try again", recordedOnly: true},
	{err: programcontrol.ErrEntryRevision, status: http.StatusConflict, code: jsonCodeAborted, message: "the Entry changed; refresh and try again", recordedOnly: true},
	{err: programcontrol.ErrEntryOrderRevision, status: http.StatusConflict, code: jsonCodeAborted, message: "the Entry Order changed; refresh and try again", recordedOnly: true},
	{err: programcontrol.ErrEntryOrderPreviewStale, status: http.StatusConflict, code: jsonCodeAborted, message: "the Entry Order changed; refresh and try again", recordedOnly: true},
	{err: programcontrol.ErrCommandConflict, status: http.StatusConflict, code: jsonCodeAborted, message: "the command ID was used for another command", recordedOnly: true},
	{err: programcontrol.ErrControlGeneration, status: http.StatusConflict, code: jsonCodeControlGenerationStale, message: "Program control restarted; refresh and try again", recordedOnly: true},
	{err: programcontrol.ErrControlOwned, status: http.StatusConflict, code: jsonCodeFailedPrecondition, message: "the Program Channel already has a Control Owner", recordedOnly: true},
	{err: programcontrol.ErrHandoverUnavailable, status: http.StatusConflict, code: jsonCodeFailedPrecondition, message: "no handover is possible now", recordedOnly: true},
	{err: programcontrol.ErrTakeoverConfirmation, status: http.StatusConflict, code: jsonCodeFailedPrecondition, message: "a takeover needs confirmation", recordedOnly: true},
	{err: programcontrol.ErrResultTransition, status: http.StatusConflict, code: jsonCodeFailedPrecondition, message: "the Result cannot do this now", recordedOnly: true},
	{err: programcontrol.ErrResultRevealRunning, status: http.StatusConflict, code: jsonCodeFailedPrecondition, message: "the Reveal is still running", recordedOnly: true},
	{err: programcontrol.ErrPrizegivingNotLive, status: http.StatusConflict, code: jsonCodeFailedPrecondition, message: "the Ceremony is not Live", recordedOnly: true},
	{err: programcontrol.ErrEventNotActive, status: http.StatusConflict, code: jsonCodeFailedPrecondition, message: "the Event is not the Active Event", recordedOnly: true},
	{err: programcontrol.ErrEntryOrderLocked, status: http.StatusConflict, code: jsonCodeFailedPrecondition, message: "the Competition is not Live", recordedOnly: true},
	// No receipt records this refusal, so the console keeps the command and
	// offers to send it again.
	{err: programcontrol.ErrTimedRevealSettlement, status: http.StatusServiceUnavailable, code: jsonCodeUnavailable, message: "Results are being published. Send the command again."},
}

// programJSONHandlers serves Program control as JSON.
type programJSONHandlers struct {
	service       *programcontrol.Service
	displays      *displays.Service
	displayStream *displaystream.Hub
}

// programJSONRouteContracts maps each Program JSON route pattern to its
// complete route contract. The application and the upgrade shell register
// the same contracts, so during an upgrade these paths answer maintenance
// in the JSON form.
func programJSONRouteContracts() map[string]routeContract {
	commands := accountJSONContract(routeContract{maxBodyBytes: maxProgramCommandBodyBytes})
	return map[string]routeContract{
		"/crew/program/{sessionID}/channel":        accountJSONContract(routeContract{mutatesOnRead: true}),
		"/crew/program/{sessionID}/control":        commands,
		"/crew/program/{sessionID}/select-preview": commands,
		"/crew/program/{sessionID}/take":           commands,
		"/crew/program/{sessionID}/defer-entry":    commands,
		"/crew/program/{sessionID}/result-action":  commands,
	}
}

func registerProgramJSONRoutes(
	mux *routeMux,
	dependencies jsonDependencies,
	handlers programJSONHandlers,
) {
	contracts := programJSONRouteContracts()
	commandContract := contracts["/crew/program/{sessionID}/control"]
	detail := handlers.recordedDetail
	registerAccountJSON(mux, dependencies, accountJSONRoute[programJSONRead, programJSONChannelAnswer]{
		pattern: "/crew/program/{sessionID}/channel", method: http.MethodGet,
		contract: contracts["/crew/program/{sessionID}/channel"],
		decode:   decodeProgramJSONRead,
		handle:   handlers.channel,
		errors:   programJSONReadErrors,
	})
	registerAccountJSON(mux, dependencies, accountJSONRoute[programJSONCommand[programJSONControl], struct{}]{
		pattern: "/crew/program/{sessionID}/control", method: http.MethodPost,
		contract: commandContract, decode: decodeProgramJSONCommand(validateProgramJSONControl),
		handle: handlers.control, errors: programJSONCommandErrors, noContent: true,
		recordedDetail: detail,
	})
	registerAccountJSON(mux, dependencies, accountJSONRoute[programJSONCommand[programJSONSelectPreview], struct{}]{
		pattern: "/crew/program/{sessionID}/select-preview", method: http.MethodPost,
		contract: commandContract, decode: decodeProgramJSONCommand(validateProgramJSONSelectPreview),
		handle: handlers.selectPreview, errors: programJSONCommandErrors, noContent: true,
		recordedDetail: detail,
	})
	registerAccountJSON(mux, dependencies, accountJSONRoute[programJSONCommand[programJSONTake], struct{}]{
		pattern: "/crew/program/{sessionID}/take", method: http.MethodPost,
		contract: commandContract, decode: decodeProgramJSONCommand(validateProgramJSONTake),
		handle: handlers.take, errors: programJSONCommandErrors, noContent: true,
		recordedDetail: detail,
	})
	registerAccountJSON(mux, dependencies, accountJSONRoute[programJSONCommand[programJSONDeferEntry], struct{}]{
		pattern: "/crew/program/{sessionID}/defer-entry", method: http.MethodPost,
		contract: commandContract, decode: decodeProgramJSONCommand(validateProgramJSONDeferEntry),
		handle: handlers.deferEntry, errors: programJSONCommandErrors, noContent: true,
		recordedDetail: detail,
	})
	registerAccountJSON(mux, dependencies, accountJSONRoute[programJSONCommand[programJSONResultAction], struct{}]{
		pattern: "/crew/program/{sessionID}/result-action", method: http.MethodPost,
		contract: commandContract, decode: decodeProgramJSONCommand(validateProgramJSONResultAction),
		handle: handlers.resultAction, errors: programJSONCommandErrors, noContent: true,
		recordedDetail: detail,
	})
}

func programJSONSession(request *http.Request) (int, *jsonFailure) {
	sessionID, err := positivePathID(request, "sessionID")
	if err != nil {
		return 0, failJSON(http.StatusNotFound, jsonCodeNotFound, "not found")
	}
	return sessionID, nil
}

func decodeProgramJSONRead(request *http.Request, read *programJSONRead) *jsonFailure {
	sessionID, failure := programJSONSession(request)
	if failure != nil {
		return failure
	}
	eventID, failure := decodeEventQuery(request)
	if failure != nil {
		return failure
	}
	*read = programJSONRead{eventID: eventID, sessionID: sessionID}
	return nil
}

// decodeProgramJSONCommand decodes a command body strictly and validates
// it before the service runs.
func decodeProgramJSONCommand[Body any](
	validate func(*Body) *jsonFailure,
) func(*http.Request, *programJSONCommand[Body]) *jsonFailure {
	return func(request *http.Request, decoded *programJSONCommand[Body]) *jsonFailure {
		sessionID, failure := programJSONSession(request)
		if failure != nil {
			return failure
		}
		if failure := decodeJSONBody(request, &decoded.body); failure != nil {
			return failure
		}
		decoded.sessionID = sessionID
		return validate(&decoded.body)
	}
}

// requireProgramJSONCommon checks the members of every Program command.
func requireProgramJSONCommon(common programJSONCommon) *jsonFailure {
	switch {
	case common.EventID == nil:
		return missingMember("event_id")
	case *common.EventID <= 0:
		return invalidMember("event_id")
	case common.CommandID == nil:
		return missingMember("command_id")
	case command.ValidateID(*common.CommandID) != nil:
		return invalidMember("command_id")
	case common.ExpectedControlStateRevision == nil:
		return missingMember("expected_control_state_revision")
	case *common.ExpectedControlStateRevision < 0:
		return invalidMember("expected_control_state_revision")
	case common.ExpectedAccountID == nil:
		return missingMember("expected_account_id")
	case *common.ExpectedAccountID <= 0:
		return invalidMember("expected_account_id")
	case common.ControlGeneration == nil:
		return missingMember("control_generation")
	case *common.ControlGeneration == "":
		return invalidMember("control_generation")
	}
	return nil
}

// requireRevision checks one required, non-negative revision member.
// optionalRevision returns a revision that a body can omit, or zero.
func optionalRevision(value *int) int {
	if value == nil {
		return 0
	}
	return *value
}

func requireRevision(name string, value *int) *jsonFailure {
	switch {
	case value == nil:
		return missingMember(name)
	case *value < 0:
		return invalidMember(name)
	}
	return nil
}

func validateProgramJSONControl(body *programJSONControl) *jsonFailure {
	if failure := requireProgramJSONCommon(body.programJSONCommon); failure != nil {
		return failure
	}
	if body.Action == nil {
		return missingMember("action")
	}
	if _, known := programJSONControlActions[*body.Action]; !known {
		return invalidMember("action")
	}
	return nil
}

func validateProgramJSONSelectPreview(body *programJSONSelectPreview) *jsonFailure {
	if failure := requireProgramJSONCommon(body.programJSONCommon); failure != nil {
		return failure
	}
	return validateProgramJSONItemRef("item", body.Item)
}

func validateProgramJSONTake(body *programJSONTake) *jsonFailure {
	if failure := requireProgramJSONCommon(body.programJSONCommon); failure != nil {
		return failure
	}
	if failure := validateProgramJSONItemRef("preview", body.Preview); failure != nil {
		return failure
	}
	if failure := requireRevision("expected_live_state_revision", body.ExpectedLiveStateRevision); failure != nil {
		return failure
	}
	// The Entry Order guards an Entry Take only, and both of its members
	// are required there.
	if *body.Preview.Kind != string(programcontrol.ItemEntry) {
		if body.ExpectedEntryOrderRevision != nil && *body.ExpectedEntryOrderRevision < 0 {
			return invalidMember("expected_entry_order_revision")
		}
		return nil
	}
	if failure := requireRevision(
		"expected_entry_order_revision", body.ExpectedEntryOrderRevision,
	); failure != nil {
		return failure
	}
	if body.EntryOrderFingerprint == "" {
		return missingMember("entry_order_fingerprint")
	}
	return nil
}

func validateProgramJSONDeferEntry(body *programJSONDeferEntry) *jsonFailure {
	if failure := requireProgramJSONCommon(body.programJSONCommon); failure != nil {
		return failure
	}
	switch {
	case body.EntryID == nil:
		return missingMember("entry_id")
	case *body.EntryID <= 0:
		return invalidMember("entry_id")
	}
	if failure := requireRevision("expected_entry_revision", body.ExpectedEntryRevision); failure != nil {
		return failure
	}
	return requireRevision("expected_program_revision", body.ExpectedProgramRevision)
}

func validateProgramJSONResultAction(body *programJSONResultAction) *jsonFailure {
	if failure := requireProgramJSONCommon(body.programJSONCommon); failure != nil {
		return failure
	}
	if body.Action == nil {
		return missingMember("action")
	}
	if _, known := programJSONResultActions[*body.Action]; !known {
		return invalidMember("action")
	}
	if failure := validateProgramJSONItemRef("item", body.Item); failure != nil {
		return failure
	}
	return requireRevision("expected_program_revision", body.ExpectedProgramRevision)
}

// validateProgramJSONItemRef checks the item reference in the member name.
func validateProgramJSONItemRef(name string, ref *programJSONItemRef) *jsonFailure {
	switch {
	case ref == nil:
		return missingMember(name)
	case ref.Kind == nil:
		return missingMember(name + ".kind")
	case ref.EntryID < 0:
		return invalidMember(name + ".entry_id")
	}
	kind, known := programJSONItemKinds[*ref.Kind]
	if !known {
		return invalidMember(name + ".kind")
	}
	if (kind == programcontrol.ItemResult) != (ref.Result != nil) {
		return invalidMember(name + ".result")
	}
	if ref.Result == nil {
		return nil
	}
	switch {
	case ref.Result.Kind == nil:
		return missingMember(name + ".result.kind")
	case ref.Result.DisplayOrder == nil:
		return missingMember(name + ".result.display_order")
	case ref.Result.CompetitionSessionID < 0:
		return invalidMember(name + ".result.competition_session_id")
	}
	if _, known := programJSONResultKinds[*ref.Result.Kind]; !known {
		return invalidMember(name + ".result.kind")
	}
	return nil
}

// programItemFromJSON returns the Program Item that a validated reference
// names. Only its identity members matter to the service.
func programItemFromJSON(ref *programJSONItemRef) programcontrol.Item {
	item := programcontrol.Item{
		Kind: programJSONItemKinds[*ref.Kind], EntryID: ref.EntryID, Retry: ref.Retry,
	}
	if ref.Result != nil {
		item.Result = &programcontrol.ResultDetail{Ref: store.PrizegivingResultItemRef{
			Kind:                 programJSONResultKinds[*ref.Result.Kind],
			CompetitionSessionID: ref.Result.CompetitionSessionID,
			AwardKey:             ref.Result.AwardKey,
			DisplayOrder:         *ref.Result.DisplayOrder,
		}}
	}
	return item
}

func (handlers programJSONHandlers) channel(
	ctx context.Context,
	actor auth.Account,
	_ *http.Request,
	read programJSONRead,
) (programJSONChannelAnswer, error) {
	view, err := handlers.service.ControlView(ctx, actor, read.eventID, read.sessionID)
	if err != nil {
		return programJSONChannelAnswer{}, err
	}
	statuses, err := handlers.displays.List(ctx, actor, handlers.displayStream)
	// An Account without a Crew role in the Active Event sees no Display
	// summaries, as on the Session operations page.
	if errors.Is(err, displays.ErrCrewRequired) {
		statuses = nil
	} else if err != nil {
		return programJSONChannelAnswer{}, err
	}
	channel, err := programJSONChannelFrom(view, actor.ID, statuses)
	if err != nil {
		return programJSONChannelAnswer{}, err
	}
	return programJSONChannelAnswer{Channel: channel}, nil
}

// recordedDetail adds replayed and generation_changed to a recorded answer
// of a Program command. A client uses them only for a command with an
// earlier uncertain attempt.
func (handlers programJSONHandlers) recordedDetail(input any, err error, body *jsonError) {
	replayed := command.Replayed(err)
	body.Replayed = &replayed
	named, ok := input.(programJSONGeneration)
	if !ok || named.jsonControlGeneration() == "" {
		return
	}
	changed := named.jsonControlGeneration() != handlers.service.Generation()
	body.GenerationChanged = &changed
}

// errProgramJSONResultState means that a Result Item has a Status or a
// Release that the documented shape does not name. The channel read then
// fails, so a client never receives a state that it cannot show.
var errProgramJSONResultState = errors.New("unknown Program Result state")

// programJSONResultStatuses and programJSONResultReleases are the Result
// states that the documented shape names.
var (
	programJSONResultStatuses = map[prizegivingvalue.StageStatus]bool{
		prizegivingvalue.StagePending: true, prizegivingvalue.StageTaken: true,
		prizegivingvalue.StageRevealing: true, prizegivingvalue.StageRevealed: true,
		prizegivingvalue.StageSkipped: true,
	}
	programJSONResultReleases = map[prizegivingvalue.ReleaseState]bool{
		prizegivingvalue.ReleaseHeld: true, prizegivingvalue.ReleaseReady: true,
		prizegivingvalue.ReleaseCeremonyEnd: true,
	}
)

// programJSONChannelFrom projects one control View. It copies only the
// members of the documented shape.
func programJSONChannelFrom(
	view programcontrol.View,
	viewerAccountID int,
	statuses []displays.Status,
) (programJSONChannel, error) {
	channel := view.Channel
	result := programJSONChannel{
		EventID: channel.EventID, SessionID: channel.SessionID, Name: channel.Name,
		ViewerAccountID: viewerAccountID, ControlGeneration: view.Generation,
		LiveStateRevision: channel.Revision, ControlStateRevision: view.ControlRevision,
		PreviewUnavailable: view.PreviewUnavailable,
		Items:              make([]programJSONItem, 0, len(channel.Items)),
		ConsumingDisplays:  []programJSONDisplay{},
	}
	for _, slot := range []struct {
		target **programJSONItem
		item   programcontrol.Item
	}{
		{&result.Previous, channel.Previous}, {&result.Current, channel.Current},
		{&result.Next, channel.Next}, {&result.Preview, view.Preview},
		{&result.ProgramOutput, channel.Output},
	} {
		projected, err := programJSONOptionalItem(slot.item, view.EntryRevisions)
		if err != nil {
			return programJSONChannel{}, err
		}
		*slot.target = projected
	}
	if !channel.TakenAt.IsZero() {
		result.TakenAt = channel.TakenAt.UTC().Format(programJSONTimeLayout)
	}
	for _, item := range channel.Items {
		projected, err := programJSONItemFrom(item, view.EntryRevisions)
		if err != nil {
			return programJSONChannel{}, err
		}
		result.Items = append(result.Items, projected)
	}
	if view.Owner != nil {
		result.ControlOwner = programJSONOwnerFrom(*view.Owner)
	}
	if view.HandoverRequester != nil {
		result.HandoverRequester = programJSONOwnerFrom(*view.HandoverRequester)
	}
	if view.EntryOrder != nil {
		result.EntryOrder = &programJSONEntryOrder{
			Revision: view.EntryOrder.Revision, Fingerprint: view.EntryOrder.Fingerprint,
		}
	}
	for _, status := range statuses {
		if status.ViewKey != displayviews.CompetitionOutput ||
			status.ProgramChannelID != channel.SessionID {
			continue
		}
		result.ConsumingDisplays = append(result.ConsumingDisplays, programJSONDisplay{
			DisplayID: status.ID, Name: status.Name,
			DeliveryState: consumingDeliveryState(status.DeliveryState),
		})
	}
	return result, nil
}

// consumingDeliveryState narrows a Display's delivery state to the three
// cases that an operator can act on.
func consumingDeliveryState(state string) string {
	switch state {
	case displays.DeliveryApplied, displays.DeliveryOffline:
		return state
	default:
		return displays.DeliveryLagging
	}
}

func programJSONOptionalItem(item programcontrol.Item, revisions map[int]int) (*programJSONItem, error) {
	if item.Kind == "" {
		return nil, nil
	}
	projected, err := programJSONItemFrom(item, revisions)
	if err != nil {
		return nil, err
	}
	return &projected, nil
}

func programJSONItemFrom(item programcontrol.Item, revisions map[int]int) (programJSONItem, error) {
	kind := string(item.Kind)
	projected := programJSONItem{
		Ref:   programJSONItemRef{Kind: &kind, EntryID: item.EntryID, Retry: item.Retry},
		Title: item.Title,
	}
	if revision, known := revisions[item.EntryID]; known {
		projected.EntryRevision = &revision
	}
	if item.Result == nil {
		return projected, nil
	}
	if !programJSONResultStatuses[item.Result.Status] || !programJSONResultReleases[item.Result.Release] {
		return programJSONItem{}, fmt.Errorf("%w: Status %q, Release %q",
			errProgramJSONResultState, item.Result.Status, item.Result.Release)
	}
	resultKind := string(item.Result.Ref.Kind)
	displayOrder := item.Result.Ref.DisplayOrder
	projected.Ref.Result = &programJSONResultItemRef{
		Kind: &resultKind, CompetitionSessionID: item.Result.Ref.CompetitionSessionID,
		AwardKey: item.Result.Ref.AwardKey, DisplayOrder: &displayOrder,
	}
	projected.Result = &programJSONItemResult{
		Status: string(item.Result.Status), Release: string(item.Result.Release),
		Replay: item.Result.Replay,
	}
	return projected, nil
}

func programJSONOwnerFrom(owner programcontrol.Owner) *programJSONOwner {
	return &programJSONOwner{
		AccountID: owner.AccountID, Name: owner.Name, Connected: owner.Connected,
	}
}

func (handlers programJSONHandlers) control(
	ctx context.Context,
	actor auth.Account,
	_ *http.Request,
	decoded programJSONCommand[programJSONControl],
) (struct{}, error) {
	body := decoded.body
	if err := requireExpectedAccount(actor, body.programJSONCommon); err != nil {
		return struct{}{}, err
	}
	_, err := handlers.service.Control(ctx, actor, programcontrol.ControlInput{
		EventID: *body.EventID, SessionID: decoded.sessionID,
		Action: programJSONControlActions[*body.Action], Confirmed: body.Confirmed,
		CommandID: *body.CommandID, ExpectedRevision: *body.ExpectedControlStateRevision,
		ControlGeneration: *body.ControlGeneration,
	})
	return struct{}{}, err
}

func (handlers programJSONHandlers) selectPreview(
	ctx context.Context,
	actor auth.Account,
	_ *http.Request,
	decoded programJSONCommand[programJSONSelectPreview],
) (struct{}, error) {
	body := decoded.body
	if err := requireExpectedAccount(actor, body.programJSONCommon); err != nil {
		return struct{}{}, err
	}
	_, err := handlers.service.SelectPreview(ctx, actor, programcontrol.SelectPreviewInput{
		EventID: *body.EventID, SessionID: decoded.sessionID,
		Item: programItemFromJSON(body.Item), CommandID: *body.CommandID,
		ExpectedRevision:  *body.ExpectedControlStateRevision,
		ControlGeneration: *body.ControlGeneration,
	})
	return struct{}{}, err
}

func (handlers programJSONHandlers) take(
	ctx context.Context,
	actor auth.Account,
	_ *http.Request,
	decoded programJSONCommand[programJSONTake],
) (struct{}, error) {
	body := decoded.body
	if err := requireExpectedAccount(actor, body.programJSONCommon); err != nil {
		return struct{}{}, err
	}
	_, err := handlers.service.Take(ctx, actor, programcontrol.TakeInput{
		EventID: *body.EventID, SessionID: decoded.sessionID, CommandID: *body.CommandID,
		ExpectedRevision:           *body.ExpectedLiveStateRevision,
		ExpectedControlRevision:    *body.ExpectedControlStateRevision,
		Item:                       programItemFromJSON(body.Preview),
		ExpectedEntryOrderRevision: optionalRevision(body.ExpectedEntryOrderRevision),
		EntryOrderFingerprint:      body.EntryOrderFingerprint,
		ControlGeneration:          *body.ControlGeneration,
	})
	return struct{}{}, err
}

func (handlers programJSONHandlers) deferEntry(
	ctx context.Context,
	actor auth.Account,
	_ *http.Request,
	decoded programJSONCommand[programJSONDeferEntry],
) (struct{}, error) {
	body := decoded.body
	if err := requireExpectedAccount(actor, body.programJSONCommon); err != nil {
		return struct{}{}, err
	}
	_, err := handlers.service.DeferEntry(ctx, actor, programcontrol.DeferEntryInput{
		EventID: *body.EventID, SessionID: decoded.sessionID, EntryID: *body.EntryID,
		CommandID: *body.CommandID, ExpectedEntryRevision: *body.ExpectedEntryRevision,
		ExpectedProgramRevision: *body.ExpectedProgramRevision,
		ExpectedControlRevision: *body.ExpectedControlStateRevision,
		ControlGeneration:       *body.ControlGeneration,
	})
	return struct{}{}, err
}

func (handlers programJSONHandlers) resultAction(
	ctx context.Context,
	actor auth.Account,
	_ *http.Request,
	decoded programJSONCommand[programJSONResultAction],
) (struct{}, error) {
	body := decoded.body
	if err := requireExpectedAccount(actor, body.programJSONCommon); err != nil {
		return struct{}{}, err
	}
	_, err := handlers.service.ActOnResult(ctx, actor, programcontrol.ResultActionInput{
		EventID: *body.EventID, SessionID: decoded.sessionID, CommandID: *body.CommandID,
		Action: programJSONResultActions[*body.Action], Item: programItemFromJSON(body.Item),
		ExpectedProgramRevision: *body.ExpectedProgramRevision,
		ExpectedControlRevision: *body.ExpectedControlStateRevision,
		ControlGeneration:       *body.ControlGeneration,
	})
	return struct{}{}, err
}
