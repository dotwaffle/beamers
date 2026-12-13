// Package programconnect adapts versioned Program control contracts.
package programconnect

import (
	"context"
	"errors"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	programv1 "github.com/dotwaffle/beamers/gen/beamers/program/v1"
	"github.com/dotwaffle/beamers/gen/beamers/program/v1/programv1connect"
	"github.com/dotwaffle/beamers/internal/connectapi"
	"github.com/dotwaffle/beamers/internal/displays"
	"github.com/dotwaffle/beamers/internal/displaystream"
	"github.com/dotwaffle/beamers/internal/displayviews"
	"github.com/dotwaffle/beamers/internal/programcontrol"
)

// Handler translates Program control requests without owning domain state.
type Handler struct {
	programv1connect.UnimplementedProgramControlServiceHandler
	service       *programcontrol.Service
	displays      *displays.Service
	displayStream *displaystream.Hub
}

// NewHandler creates the Program control Connect adapter.
func NewHandler(
	service *programcontrol.Service,
	displayService *displays.Service,
	displayStream *displaystream.Hub,
) (*Handler, error) {
	if service == nil {
		return nil, errors.New("program control service is required")
	}
	if displayService == nil {
		return nil, errors.New("display service is required")
	}
	if displayStream == nil {
		return nil, errors.New("display stream is required")
	}
	return &Handler{
		service: service, displays: displayService,
		displayStream: displayStream,
	}, nil
}

// GetProgramChannel returns monitor-visible durable and volatile state.
func (handler *Handler) GetProgramChannel(
	ctx context.Context,
	request *connect.Request[programv1.GetProgramChannelRequest],
) (*connect.Response[programv1.GetProgramChannelResponse], error) {
	actor, err := connectapi.ActorFromContext(ctx)
	if err != nil {
		return nil, err
	}
	state, err := handler.service.ReconcileAndCurrent(
		ctx, actor, int(request.Msg.GetEventId()), int(request.Msg.GetSessionId()),
	)
	if err != nil {
		return nil, err
	}
	channel, err := handler.channel(ctx, state, false)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&programv1.GetProgramChannelResponse{Channel: channel}), nil
}

// ChangeControl claims, requests, hands over, takes over, or disconnects ownership.
func (handler *Handler) ChangeControl(
	ctx context.Context,
	request *connect.Request[programv1.ChangeControlRequest],
) (*connect.Response[programv1.ChangeControlResponse], error) {
	actor, err := connectapi.ActorFromContext(ctx)
	if err != nil {
		return nil, err
	}
	state, err := handler.service.Control(ctx, actor, programcontrol.ControlInput{
		EventID: int(request.Msg.GetEventId()), SessionID: int(request.Msg.GetSessionId()),
		Action: controlAction(request.Msg.GetAction()), Confirmed: request.Msg.GetConfirmed(),
		CommandID:        request.Msg.GetCommandId(),
		ExpectedRevision: int(request.Msg.GetExpectedControlStateRevision()),
	})
	if err != nil {
		return nil, err
	}
	channel, err := handler.channel(ctx, state, false)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&programv1.ChangeControlResponse{Channel: channel}), nil
}

// SelectPreview changes only process-local Preview.
func (handler *Handler) SelectPreview(
	ctx context.Context,
	request *connect.Request[programv1.SelectPreviewRequest],
) (*connect.Response[programv1.SelectPreviewResponse], error) {
	actor, err := connectapi.ActorFromContext(ctx)
	if err != nil {
		return nil, err
	}
	state, err := handler.service.SelectPreview(ctx, actor, programcontrol.SelectPreviewInput{
		EventID: int(request.Msg.GetEventId()), SessionID: int(request.Msg.GetSessionId()),
		Item:             programItemFromMessage(request.Msg.GetItem()),
		CommandID:        request.Msg.GetCommandId(),
		ExpectedRevision: int(request.Msg.GetExpectedControlStateRevision()),
	})
	if err != nil {
		return nil, err
	}
	channel, err := handler.channel(ctx, state, false)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&programv1.SelectPreviewResponse{Channel: channel}), nil
}

// Take commits Program Output before notifying Displays.
func (handler *Handler) Take(
	ctx context.Context,
	request *connect.Request[programv1.TakeRequest],
) (*connect.Response[programv1.TakeResponse], error) {
	actor, err := connectapi.ActorFromContext(ctx)
	if err != nil {
		return nil, err
	}
	taken, err := handler.service.Take(ctx, actor, programcontrol.TakeInput{
		EventID: int(request.Msg.GetEventId()), SessionID: int(request.Msg.GetSessionId()),
		CommandID: request.Msg.GetCommandId(), ExpectedRevision: int(request.Msg.GetExpectedLiveStateRevision()),
		ExpectedControlRevision:    int(request.Msg.GetExpectedControlStateRevision()),
		Item:                       programItemFromMessage(request.Msg.GetPreview()),
		ExpectedEntryOrderRevision: int(request.Msg.GetExpectedEntryOrderRevision()),
		EntryOrderFingerprint:      request.Msg.GetEntryOrderFingerprint(),
	})
	if err != nil {
		return nil, err
	}
	channel, err := handler.channel(ctx, taken.State, true)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&programv1.TakeResponse{Channel: channel}), nil
}

// DeferEntry advances past one canonical Entry through the current Control Owner.
func (handler *Handler) DeferEntry(
	ctx context.Context,
	request *connect.Request[programv1.DeferEntryRequest],
) (*connect.Response[programv1.DeferEntryResponse], error) {
	actor, err := connectapi.ActorFromContext(ctx)
	if err != nil {
		return nil, err
	}
	deferred, err := handler.service.DeferEntry(ctx, actor, programcontrol.DeferEntryInput{
		EventID: int(request.Msg.GetEventId()), SessionID: int(request.Msg.GetSessionId()),
		EntryID: int(request.Msg.GetEntryId()), CommandID: request.Msg.GetCommandId(),
		ExpectedEntryRevision:   int(request.Msg.GetExpectedEntryRevision()),
		ExpectedProgramRevision: int(request.Msg.GetExpectedProgramRevision()),
		ExpectedControlRevision: int(request.Msg.GetExpectedControlStateRevision()),
	})
	if err != nil {
		return nil, err
	}
	channel, err := handler.channel(ctx, deferred.State, false)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&programv1.DeferEntryResponse{Channel: channel}), nil
}

// ActOnResult reveals, completes, replays, or skips one locked Result.
func (handler *Handler) ActOnResult(
	ctx context.Context,
	request *connect.Request[programv1.ActOnResultRequest],
) (*connect.Response[programv1.ActOnResultResponse], error) {
	actor, err := connectapi.ActorFromContext(ctx)
	if err != nil {
		return nil, err
	}
	acted, err := handler.service.ActOnResult(
		ctx,
		actor,
		programcontrol.ResultActionInput{
			EventID: int(request.Msg.GetEventId()), SessionID: int(request.Msg.GetSessionId()),
			CommandID: request.Msg.GetCommandId(),
			Action:    resultAction(request.Msg.GetAction()),
			Item:      programItemFromMessage(request.Msg.GetItem()),
			ExpectedProgramRevision: int(
				request.Msg.GetExpectedProgramRevision(),
			),
			ExpectedControlRevision: int(
				request.Msg.GetExpectedControlStateRevision(),
			),
		},
	)
	if err != nil {
		return nil, err
	}
	channel, err := handler.channel(ctx, acted.State, true)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(
		&programv1.ActOnResultResponse{Channel: channel},
	), nil
}

func (handler *Handler) channel(
	ctx context.Context,
	state programcontrol.State,
	bestEffortDisplayStatus bool,
) (*programv1.ProgramChannel, error) {
	if state.Unavailable {
		// The command has its outcome, but its channel no longer loads; the
		// RPC answers as it did when the load failed before the command.
		return nil, errChannelUnavailable
	}
	account, err := connectapi.ActorFromContext(ctx)
	if err != nil {
		return nil, err
	}
	statuses, err := handler.displays.List(ctx, account, handler.displayStream)
	if err != nil {
		if !bestEffortDisplayStatus {
			return nil, err
		}
		statuses = nil
	}
	previous, err := programItemMessage(state.Channel.Previous)
	if err != nil {
		return nil, err
	}
	current, err := programItemMessage(state.Channel.Current)
	if err != nil {
		return nil, err
	}
	next, err := programItemMessage(state.Channel.Next)
	if err != nil {
		return nil, err
	}
	preview, err := programItemMessage(state.Preview)
	if err != nil {
		return nil, err
	}
	output, err := programItemMessage(state.Channel.Output)
	if err != nil {
		return nil, err
	}
	result := &programv1.ProgramChannel{
		EventId: int64(state.Channel.EventID), SessionId: int64(state.Channel.SessionID),
		Name: state.Channel.Name, LiveStateRevision: int64(state.Channel.Revision),
		ControlStateRevision: int64(state.ControlRevision),
		Previous:             previous, Current: current, Next: next,
		Preview: preview, ProgramOutput: output,
	}
	if !state.Channel.TakenAt.IsZero() {
		result.TakenAt = timestamppb.New(state.Channel.TakenAt)
	}
	if state.Owner != nil {
		result.ControlOwner = ownerMessage(*state.Owner)
	}
	if state.HandoverRequester != nil {
		result.HandoverRequester = ownerMessage(*state.HandoverRequester)
	}
	for _, item := range state.Channel.Items {
		message, projectionErr := programItemMessage(item)
		if projectionErr != nil {
			return nil, projectionErr
		}
		result.Items = append(result.Items, message)
	}
	for _, status := range statuses {
		if status.ViewKey != displayviews.CompetitionOutput ||
			status.ProgramChannelID != state.Channel.SessionID {
			continue
		}
		result.ConsumingDisplays = append(result.ConsumingDisplays, &programv1.ConsumingDisplay{
			DisplayId: int64(status.ID), Name: status.Name,
			DeliveryState: consumingDeliveryState(status.DeliveryState),
		})
	}
	return result, nil
}

// consumingDeliveryState narrows a Display's delivery state to the three cases
// a Program Channel operator can act on: the Display is presenting current
// output, it is gone, or it is behind for some reason the operator cannot tell
// apart from the Program Channel.
func consumingDeliveryState(state string) string {
	switch state {
	case displays.DeliveryApplied, displays.DeliveryOffline:
		return state
	default:
		return displays.DeliveryLagging
	}
}

func controlAction(value programv1.ControlAction) programcontrol.ControlAction {
	return map[programv1.ControlAction]programcontrol.ControlAction{
		programv1.ControlAction_CONTROL_ACTION_CLAIM:            programcontrol.ControlClaim,
		programv1.ControlAction_CONTROL_ACTION_REQUEST_HANDOVER: programcontrol.ControlRequestHandover,
		programv1.ControlAction_CONTROL_ACTION_HANDOVER:         programcontrol.ControlHandover,
		programv1.ControlAction_CONTROL_ACTION_TAKEOVER:         programcontrol.ControlTakeover,
		programv1.ControlAction_CONTROL_ACTION_DISCONNECT:       programcontrol.ControlDisconnect,
	}[value]
}

func resultAction(value programv1.ResultAction) programcontrol.ResultAction {
	return map[programv1.ResultAction]programcontrol.ResultAction{
		programv1.ResultAction_RESULT_ACTION_REVEAL:          programcontrol.ResultReveal,
		programv1.ResultAction_RESULT_ACTION_REPLAY_REVEAL:   programcontrol.ResultReplayReveal,
		programv1.ResultAction_RESULT_ACTION_SKIP_TO_FINAL:   programcontrol.ResultSkipToFinal,
		programv1.ResultAction_RESULT_ACTION_SKIP_FROM_STAGE: programcontrol.ResultSkipFromStage,
	}[value]
}

func programItemFromMessage(found *programv1.ProgramItem) programcontrol.Item {
	if found == nil {
		return programcontrol.Item{}
	}
	return programcontrol.Item{
		Kind: map[programv1.ProgramItemKind]programcontrol.ItemKind{
			programv1.ProgramItemKind_PROGRAM_ITEM_KIND_STANDBY:  programcontrol.ItemStandby,
			programv1.ProgramItemKind_PROGRAM_ITEM_KIND_UPCOMING: programcontrol.ItemUpcoming,
			programv1.ProgramItemKind_PROGRAM_ITEM_KIND_STARTING: programcontrol.ItemStarting,
			programv1.ProgramItemKind_PROGRAM_ITEM_KIND_ENTRY:    programcontrol.ItemEntry,
			programv1.ProgramItemKind_PROGRAM_ITEM_KIND_ENDING:   programcontrol.ItemEnding,
			programv1.ProgramItemKind_PROGRAM_ITEM_KIND_RESULT:   programcontrol.ItemResult,
		}[found.GetKind()],
		EntryID: int(found.GetEntryId()),
		Retry:   found.GetRetry(),
		Result:  programResultFromMessage(found.GetResult()),
	}
}

func programItemMessage(found programcontrol.Item) (*programv1.ProgramItem, error) {
	if found.Kind == "" {
		return nil, nil
	}
	result, err := ProgramResultMessage(found.Result)
	if err != nil {
		return nil, err
	}
	return &programv1.ProgramItem{
		Kind: map[programcontrol.ItemKind]programv1.ProgramItemKind{
			programcontrol.ItemStandby:  programv1.ProgramItemKind_PROGRAM_ITEM_KIND_STANDBY,
			programcontrol.ItemUpcoming: programv1.ProgramItemKind_PROGRAM_ITEM_KIND_UPCOMING,
			programcontrol.ItemStarting: programv1.ProgramItemKind_PROGRAM_ITEM_KIND_STARTING,
			programcontrol.ItemEntry:    programv1.ProgramItemKind_PROGRAM_ITEM_KIND_ENTRY,
			programcontrol.ItemEnding:   programv1.ProgramItemKind_PROGRAM_ITEM_KIND_ENDING,
			programcontrol.ItemResult:   programv1.ProgramItemKind_PROGRAM_ITEM_KIND_RESULT,
		}[found.Kind],
		EntryId: int64(found.EntryID), Title: found.Title, Retry: found.Retry,
		Result: result,
	}, nil
}

func ownerMessage(found programcontrol.Owner) *programv1.ControlOwner {
	return &programv1.ControlOwner{
		AccountId: int64(found.AccountID), Name: found.Name, Connected: found.Connected,
	}
}

// errChannelUnavailable reports a command outcome whose Program Channel could
// not be projected; it answers as an internal failure.
var errChannelUnavailable = errors.New("program channel unavailable")

// ErrorInterceptor translates Program control errors into stable codes.
func ErrorInterceptor() connect.Interceptor {
	return connectapi.ErrorInterceptor(connectError)
}

func connectError(err error) error {
	switch {
	case errors.Is(err, programcontrol.ErrOperatorRequired),
		errors.Is(err, programcontrol.ErrControlOwnerRequired):
		return connect.NewError(connect.CodePermissionDenied, err)
	case errors.Is(err, programcontrol.ErrControlOwned),
		errors.Is(err, programcontrol.ErrHandoverUnavailable),
		errors.Is(err, programcontrol.ErrTakeoverConfirmation),
		errors.Is(err, programcontrol.ErrResultTransition),
		errors.Is(err, programcontrol.ErrResultRevealRunning),
		errors.Is(err, programcontrol.ErrEventNotActive),
		errors.Is(err, programcontrol.ErrPrizegivingNotLive),
		errors.Is(err, programcontrol.ErrEntryOrderLocked):
		return connect.NewError(connect.CodeFailedPrecondition, err)
	case errors.Is(err, programcontrol.ErrEntryNotFound),
		errors.Is(err, programcontrol.ErrSessionNotFound):
		return connect.NewError(connect.CodeNotFound, err)
	case errors.Is(err, programcontrol.ErrProgramRevision),
		errors.Is(err, programcontrol.ErrControlRevision),
		errors.Is(err, programcontrol.ErrEntryRevision),
		errors.Is(err, programcontrol.ErrEntryOrderRevision),
		errors.Is(err, programcontrol.ErrEntryOrderPreviewStale),
		errors.Is(err, programcontrol.ErrCommandConflict):
		return connect.NewError(connect.CodeAborted, err)
	case errors.Is(err, programcontrol.ErrPreviewItem),
		errors.Is(err, programcontrol.ErrProgramItem),
		errors.Is(err, programcontrol.ErrEntryDefer),
		errors.Is(err, programcontrol.ErrEntryOrderInvalid):
		return connect.NewError(connect.CodeInvalidArgument, err)
	default:
		return connect.NewError(connect.CodeInternal, errors.New("program control request failed"))
	}
}
