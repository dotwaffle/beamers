package rundown_test

import (
	"errors"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/rundown"
)

// newSessionTypeHarness publishes a Break Session with one Lane and returns
// a harness for its type.
func newSessionTypeHarness(t *testing.T) *discardHarness {
	t.Helper()
	types := map[string]rundown.SessionType{"D": rundown.SessionBreak, "C": rundown.SessionCompetition}
	return newSessionFactHarness(t, rundown.SessionBreak, "type",
		func(session *rundown.SessionDraftInput, label string) { session.Type = types[label] },
		func(session rundown.CrewSession) string {
			for label, sessionType := range types {
				if sessionType == session.Type {
					return label
				}
			}
			return string(session.Type)
		},
		func(label string) string { return strconv.Quote(string(types[label])) })
}

// edit runs one Draft edit of the Session and returns its change ID for
// each fact key.
func (harness *discardHarness) edit(session rundown.SessionDraftInput) map[string]int {
	harness.t.Helper()
	session.ID = harness.targetID
	edited, err := harness.commands.EditDraft(harness.t.Context(), harness.actor, rundown.EditDraftInput{
		EventID: harness.eventID, CommandID: harness.commandID("edit"),
		ExpectedDraftRevision: harness.revision(), Sessions: []rundown.SessionDraftInput{session},
	})
	if err != nil {
		harness.t.Fatalf("edit the Session: %v", err)
	}
	changes := make(map[string]int, len(edited.Changes))
	for _, change := range edited.Changes {
		changes[change.FactKey] = change.ID
	}
	return changes
}

// draftSession returns the Draft of the Session.
func (harness *discardHarness) draftSession() rundown.CrewSession {
	harness.t.Helper()
	draft, err := harness.queries.DraftRundown(harness.t.Context(), harness.actor, harness.eventID)
	if err != nil {
		harness.t.Fatalf("read Draft: %v", err)
	}
	for _, session := range draft.Sessions {
		if session.ID == harness.targetID {
			return session
		}
	}
	harness.t.Fatalf("the Draft has no Session %d", harness.targetID)
	return rundown.CrewSession{}
}

// historyStatuses returns the status of each change in the Draft history.
func (harness *discardHarness) historyStatuses() []string {
	harness.t.Helper()
	history, err := harness.queries.DraftHistory(harness.t.Context(), harness.actor, harness.eventID)
	if err != nil {
		harness.t.Fatalf("read Draft history: %v", err)
	}
	statuses := make([]string, 0, len(history.Changes))
	for _, entry := range history.Changes {
		statuses = append(statuses, strconv.Itoa(entry.Change.ID)+":"+entry.Change.Status)
	}
	return statuses
}

// refused asserts that the history command writes nothing and fails with
// the error that a Draft edit to the same configuration gives.
func (harness *discardHarness) refused(name string, changeID int, refusedEdit func() error) {
	harness.t.Helper()
	editErr := refusedEdit()
	var want, got *rundown.ValidationError
	if !errors.As(editErr, &want) {
		harness.t.Fatalf("the Draft edit error = %v, want a validation error", editErr)
	}
	revision, statuses, before := harness.revision(), harness.historyStatuses(), harness.draftSession()
	_, err := harness.history(name, changeID)
	if !errors.As(err, &got) || got.Field != want.Field || got.Message != want.Message {
		harness.t.Errorf("%s change %d = %v, want the Draft edit error %v", name, changeID, err, editErr)
	}
	if after := harness.revision(); after != revision {
		harness.t.Errorf("%s: Draft revision = %d, want %d", name, after, revision)
	}
	if after := harness.historyStatuses(); !slices.Equal(after, statuses) {
		harness.t.Errorf("%s: Draft history = %v, want %v", name, after, statuses)
	}
	after := harness.draftSession()
	if after.Type != before.Type || !after.SubmissionDeadline.Equal(before.SubmissionDeadline) ||
		!slices.Equal(after.LaneIDs, before.LaneIDs) {
		harness.t.Errorf("%s: Draft Session = %s %v %v, want %s %v %v", name,
			after.Type, after.SubmissionDeadline, after.LaneIDs, before.Type, before.SubmissionDeadline, before.LaneIDs)
	}
}

// TestHistoryRefusesAnInvalidSessionConfiguration pins that Revert and
// Discard refuse to leave a Session in a configuration that a Draft edit
// refuses, with the error that the edit gives, and write nothing.
func TestHistoryRefusesAnInvalidSessionConfiguration(t *testing.T) {
	deadline := time.Date(2026, 8, 20, 8, 0, 0, 0, time.UTC)
	competition := func(harness *discardHarness) map[string]int {
		return harness.edit(rundown.SessionDraftInput{
			Type: rundown.SessionCompetition, SubmissionDeadline: deadline,
			UpdateFields: []string{"type", "submission_deadline"},
		})
	}
	for _, name := range []string{"revert", "discard"} {
		t.Run(name+" the deadline of a Competition", func(t *testing.T) {
			harness := newSessionTypeHarness(t)
			changes := competition(harness)
			harness.refused(name, changes["submission_deadline"], func() error {
				// A Draft edit refuses a Competition without a deadline.
				_, err := harness.commands.EditDraft(t.Context(), harness.actor, rundown.EditDraftInput{
					EventID: harness.eventID, CommandID: harness.commandID("clear-deadline"),
					ExpectedDraftRevision: harness.revision(),
					Sessions: []rundown.SessionDraftInput{{
						ID: harness.targetID, UpdateFields: []string{"submission_deadline"},
					}},
				})
				return err
			})
		})
		t.Run(name+" the last Lane of a Session", func(t *testing.T) {
			harness := newSessionTypeHarness(t)
			first := harness.draftSession().LaneIDs[0]
			added, err := harness.commands.EditDraft(t.Context(), harness.actor, rundown.EditDraftInput{
				EventID: harness.eventID, CommandID: harness.commandID("add-lane"), ExpectedDraftRevision: harness.revision(),
				Locations: []rundown.LocationDraftInput{{Ref: "side", Name: "Side Hall"}},
				Lanes: []rundown.LaneDraftInput{{
					Ref: "second", Name: "Second Lane", Location: rundown.TargetRef{Ref: "side"},
				}},
				Sessions: []rundown.SessionDraftInput{{
					ID: harness.targetID, AddLanes: []rundown.TargetRef{{Ref: "second"}}, UpdateFields: []string{"add_lanes"},
				}},
			})
			if err != nil {
				t.Fatalf("add a second Lane: %v", err)
			}
			addition, second := 0, 0
			for _, change := range added.Changes {
				switch change.TargetType {
				case "Session":
					addition = change.ID
				case "Lane":
					second = change.TargetID
				}
			}
			harness.edit(rundown.SessionDraftInput{
				RemoveLanes: []rundown.TargetRef{{ID: first}}, UpdateFields: []string{"remove_lanes"},
			})
			harness.refused(name, addition, func() error {
				// A Draft edit refuses to remove the last Lane.
				_, err := harness.commands.EditDraft(t.Context(), harness.actor, rundown.EditDraftInput{
					EventID: harness.eventID, CommandID: harness.commandID("remove-last-lane"),
					ExpectedDraftRevision: harness.revision(),
					Sessions: []rundown.SessionDraftInput{{
						ID: harness.targetID, RemoveLanes: []rundown.TargetRef{{ID: second}}, UpdateFields: []string{"remove_lanes"},
					}},
				})
				return err
			})
		})
	}
	t.Run("discard every change of the edit", func(t *testing.T) {
		harness := newSessionTypeHarness(t)
		changes := competition(harness)
		_, err := harness.commands.DiscardDraftChanges(t.Context(), harness.actor, rundown.DraftHistoryInput{
			EventID: harness.eventID, CommandID: harness.commandID("discard-all"),
			ExpectedDraftRevision: harness.revision(),
			ChangeIDs:             []int{changes["type"], changes["submission_deadline"]},
		})
		if err != nil {
			t.Fatalf("discard the Competition edit: %v", err)
		}
		if session := harness.draftSession(); session.Type != rundown.SessionBreak || !session.SubmissionDeadline.IsZero() {
			t.Errorf("Draft Session = %s %v, want a Break without a deadline", session.Type, session.SubmissionDeadline)
		}
	})
}

// TestRevertRecordsAKindPerTargetType pins the kind of the change that a
// Revert records: "Revert" and the target type of the reverted change. The
// Draft history and its consumers read the kind to describe the change.
func TestRevertRecordsAKindPerTargetType(t *testing.T) {
	for _, test := range []struct {
		name    string
		harness func(*testing.T) *discardHarness
		value   string
		kind    string
	}{
		{"Session", func(t *testing.T) *discardHarness {
			t.Helper()
			return newSessionFactHarness(t, rundown.SessionBreak, "title",
				func(session *rundown.SessionDraftInput, label string) { session.Title = label },
				func(session rundown.CrewSession) string { return session.Title },
				strconv.Quote)
		}, "Renamed", "RevertSession"},
		{"Location", newLocationNameHarness, "B", "RevertLocation"},
	} {
		t.Run(test.name, func(t *testing.T) {
			harness := test.harness(t)
			reverted := harness.set(test.value)
			result, err := harness.history("revert", reverted)
			if err != nil {
				t.Fatalf("revert change %d: %v", reverted, err)
			}
			if len(result.Changes) != 1 {
				t.Fatalf("Revert recorded %d changes, want one", len(result.Changes))
			}
			change := result.Changes[0]
			if change.Kind != test.kind || change.TargetType != test.name ||
				change.TargetID != harness.targetID || change.FactKey != harness.factKey {
				t.Errorf("Revert change = %+v, want kind %q on %s %d fact %q",
					change, test.kind, test.name, harness.targetID, harness.factKey)
			}
		})
	}
}
