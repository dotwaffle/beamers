package store

import (
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/dotwaffle/beamers/ent"
	"github.com/dotwaffle/beamers/internal/sessionrules"
)

// SessionRuleError refuses a command that would leave a Session that
// breaks the Session rules. It names the Session by its ID, or by the
// reference of a creation, and keeps every violation in rule order.
// errors.Is matches ErrDraftReference, so a caller that does not know the
// type still refuses the command.
type SessionRuleError struct {
	SessionID  int
	SessionRef string
	// Title is the title of the Session before the command, if it has
	// one.
	Title      string
	Violations []sessionrules.Violation
}

// Error implements error.
func (err *SessionRuleError) Error() string {
	if len(err.Violations) == 0 {
		return "session breaks a Session rule"
	}
	first := err.Violations[0]
	fact := first.Rule
	if len(first.Facts) > 0 {
		fact = first.Facts[0]
	}
	return "session breaks the " + first.Rule + " rule: " + fact + " " + first.Message
}

// Is reports that a rule refusal is a Draft reference refusal.
func (err *SessionRuleError) Is(target error) bool {
	return target == ErrDraftReference
}

// sessionFacts is one whole Session: its scalar facts and the IDs of its
// memberships. Draft prospects, Revert, Discard, Publish and its check
// all build and change it the same way.
type sessionFacts struct {
	title, speaker, sessionType, audienceVisibility string
	publicDetails, crewNotes                        string
	plannedStart, plannedEnd                        time.Time
	timingPolicy                                    string
	minimumDurationSeconds                          int
	startBoundary, endBoundary                      string
	uploadDeadline, submissionDeadline              time.Time
	entryDefault                                    string
	laneIDs, locationIDs, trackIDs                  []int
}

func sessionFactsOfDraft(state *ent.SessionDraft, laneIDs, locationIDs, trackIDs []int) sessionFacts {
	return sessionFacts{
		title: state.Title, speaker: state.Speaker, sessionType: string(state.Type),
		audienceVisibility: string(state.AudienceVisibility),
		publicDetails:      state.PublicDetails, crewNotes: state.CrewNotes,
		plannedStart: state.PlannedStart, plannedEnd: state.PlannedEnd,
		timingPolicy: string(state.TimingPolicy), minimumDurationSeconds: state.MinimumDurationSeconds,
		startBoundary: string(state.StartBoundary), endBoundary: string(state.EndBoundary),
		uploadDeadline: state.UploadDeadline, submissionDeadline: state.SubmissionDeadline,
		entryDefault: string(state.EntryDefaultDisposition),
		laneIDs:      slices.Clone(laneIDs), locationIDs: slices.Clone(locationIDs), trackIDs: slices.Clone(trackIDs),
	}
}

func sessionFactsOfCreation(input SessionDraftCreate) sessionFacts {
	return sessionFacts{
		title: input.Title, speaker: input.Speaker, sessionType: input.Type,
		audienceVisibility: input.AudienceVisibility,
		publicDetails:      input.PublicDetails, crewNotes: input.CrewNotes,
		plannedStart: input.PlannedStart, plannedEnd: input.PlannedEnd,
		timingPolicy: input.TimingPolicy, minimumDurationSeconds: input.MinimumDurationSeconds,
		startBoundary: input.StartBoundary, endBoundary: input.EndBoundary,
		uploadDeadline: input.UploadDeadline, submissionDeadline: input.SubmissionDeadline,
		entryDefault: input.EntryDefaultDisposition,
		laneIDs:      targetIDs(input.Lanes), locationIDs: targetIDs(input.Locations), trackIDs: targetIDs(input.Tracks),
	}
}

// rules returns the facts that the Session rules read. Each membership
// counts its distinct IDs.
func (facts *sessionFacts) rules() sessionrules.Session {
	return sessionrules.Session{
		Title: facts.title, Speaker: facts.speaker, Type: facts.sessionType,
		AudienceVisibility: facts.audienceVisibility,
		PublicDetails:      facts.publicDetails, CrewNotes: facts.crewNotes,
		PlannedStart: facts.plannedStart, PlannedEnd: facts.plannedEnd,
		TimingPolicy:    facts.timingPolicy,
		MinimumDuration: minimumDuration(facts.minimumDurationSeconds),
		StartBoundary:   facts.startBoundary, EndBoundary: facts.endBoundary,
		UploadDeadline: facts.uploadDeadline, SubmissionDeadline: facts.submissionDeadline,
		EntryDefault: facts.entryDefault,
		LaneCount:    len(uniqueInts(facts.laneIDs)), LocationCount: len(uniqueInts(facts.locationIDs)),
	}
}

// minimumDuration converts seconds to a duration. A value that a duration
// cannot hold becomes a negative duration, which the rules refuse.
func minimumDuration(seconds int) time.Duration {
	const maximumSeconds = int64((1<<63 - 1) / time.Second)
	if int64(seconds) > maximumSeconds {
		return -1
	}
	return time.Duration(seconds) * time.Second
}

// apply sets one fact from its recorded value: a scalar fact, one
// membership (lanes:N), or a whole membership list (lanes), which
// replaces the list.
func (facts *sessionFacts) apply(factKey string, encoded json.RawMessage) error {
	family, encodedID, membership := strings.Cut(factKey, ":")
	if membership {
		id, err := strconv.Atoi(encodedID)
		if err != nil {
			return errors.New("decode Session membership fact key")
		}
		var present bool
		if err = json.Unmarshal(encoded, &present); err != nil {
			return errors.New("decode Session membership fact")
		}
		ids := facts.membership(family)
		if ids == nil {
			return errors.New("unsupported Session membership fact")
		}
		*ids = setMembershipID(*ids, id, present)
		return nil
	}
	var destination any
	switch factKey {
	case draftFactTitle:
		destination = &facts.title
	case draftFactSpeaker:
		destination = &facts.speaker
	case draftFactType:
		destination = &facts.sessionType
	case draftFactAudienceVisibility:
		destination = &facts.audienceVisibility
	case draftFactPublicDetails:
		destination = &facts.publicDetails
	case draftFactCrewNotes:
		destination = &facts.crewNotes
	case draftFactPlannedStart:
		destination = &facts.plannedStart
	case draftFactPlannedEnd:
		destination = &facts.plannedEnd
	case draftFactTimingPolicy:
		destination = &facts.timingPolicy
	case draftFactMinimumDuration:
		destination = &facts.minimumDurationSeconds
	case draftFactStartBoundary:
		destination = &facts.startBoundary
	case draftFactEndBoundary:
		destination = &facts.endBoundary
	case "upload_deadline":
		destination = &facts.uploadDeadline
	case "submission_deadline":
		destination = &facts.submissionDeadline
	case "entry_default_disposition":
		destination = &facts.entryDefault
	case draftFactLanes, draftFactLocations, draftFactTracks:
		var ids []int
		if err := json.Unmarshal(encoded, &ids); err != nil {
			return errors.New("decode Session membership list")
		}
		*facts.membership(factKey) = ids
		return nil
	default:
		return errors.New("unsupported Session fact")
	}
	if err := json.Unmarshal(encoded, destination); err != nil {
		return errors.New("decode Session fact")
	}
	return nil
}

func (facts *sessionFacts) membership(family string) *[]int {
	switch family {
	case draftFactLanes:
		return &facts.laneIDs
	case draftFactLocations:
		return &facts.locationIDs
	case draftFactTracks:
		return &facts.trackIDs
	default:
		return nil
	}
}

// setMembershipID returns the IDs with or without one ID. It does not
// change the given slice, which another copy of the facts can share.
func setMembershipID(ids []int, id int, present bool) []int {
	if present {
		if slices.Contains(ids, id) {
			return ids
		}
		return append(slices.Clip(ids), id)
	}
	return slices.DeleteFunc(slices.Clone(ids), func(candidate int) bool { return candidate == id })
}

// sessionRuleError returns the refusal of a Session that breaks the
// rules, or nil.
func sessionRuleError(sessionID int, ref, title string, session sessionrules.Session) error {
	violations := sessionrules.Validate(session)
	if len(violations) == 0 {
		return nil
	}
	return &SessionRuleError{SessionID: sessionID, SessionRef: ref, Title: title, Violations: violations}
}
