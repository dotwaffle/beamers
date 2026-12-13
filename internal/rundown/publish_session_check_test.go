package rundown_test

import (
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/rundown"
)

// preview returns the Publish preview of the selected changes.
func (harness *discardHarness) preview(changeIDs ...int) rundown.PublishPreview {
	harness.t.Helper()
	preview, err := harness.queries.PublishPreview(harness.t.Context(), harness.actor, rundown.PublishPreviewInput{
		EventID: harness.eventID, ChangeIDs: changeIDs,
	})
	if err != nil {
		harness.t.Fatalf("preview the Publish of %v: %v", changeIDs, err)
	}
	return preview
}

// confirm publishes the preview with its own confirmation.
func (harness *discardHarness) confirm(preview rundown.PublishPreview) error {
	harness.t.Helper()
	_, err := harness.commands.Publish(harness.t.Context(), harness.actor, rundown.PublishInput{
		EventID: harness.eventID, CommandID: harness.commandID("publish-selection"),
		Confirmation: rundown.PublishConfirmation{
			DraftRevision: preview.DraftRevision, PublishedRevision: preview.PublishedRevision,
			ChangeIDs: preview.ChangeIDs, Fingerprint: preview.Fingerprint,
		},
	})
	return err
}

// publishedSession returns the Published Session of the harness, if any.
func (harness *discardHarness) publishedSession(sessionID int) (rundown.CrewSession, int) {
	harness.t.Helper()
	crew, err := harness.queries.CrewRundown(harness.t.Context(), harness.actor, harness.eventID)
	if err != nil {
		harness.t.Fatalf("read the Published Rundown: %v", err)
	}
	for _, session := range crew.Sessions {
		if session.ID == sessionID {
			return session, crew.PublishedRevision
		}
	}
	return rundown.CrewSession{}, crew.PublishedRevision
}

// refusedPublish asserts that the preview of the selection names the
// Session and each missing fact, and that a Publish of that preview fails
// and writes nothing.
func (harness *discardHarness) refusedPublish(title string, missing []string, changeIDs ...int) {
	harness.t.Helper()
	preview := harness.preview(changeIDs...)
	if len(preview.ValidationFailures) != 1 {
		harness.t.Fatalf("Publish preview failures = %q, want one", preview.ValidationFailures)
	}
	failure := preview.ValidationFailures[0]
	for _, want := range append([]string{`"` + title + `"`}, missing...) {
		if !strings.Contains(failure, want) {
			harness.t.Errorf("Publish preview failure %q does not name %s", failure, want)
		}
	}
	before, revision := harness.publishedSession(harness.targetID)
	statuses := harness.historyStatuses()
	if err := harness.confirm(preview); err == nil {
		harness.t.Fatalf("Publish of %v succeeded, want a refusal", changeIDs)
	}
	after, afterRevision := harness.publishedSession(harness.targetID)
	if afterRevision != revision || after.Type != before.Type ||
		!after.SubmissionDeadline.Equal(before.SubmissionDeadline) || !slices.Equal(after.LaneIDs, before.LaneIDs) {
		harness.t.Errorf("Published state after the refused Publish = revision %d %s %v %v, want revision %d %s %v %v",
			afterRevision, after.Type, after.SubmissionDeadline, after.LaneIDs,
			revision, before.Type, before.SubmissionDeadline, before.LaneIDs)
	}
	if got := harness.historyStatuses(); !slices.Equal(got, statuses) {
		harness.t.Errorf("Draft history after the refused Publish = %v, want %v", got, statuses)
	}
}

// publishSelection publishes the selected changes and fails the test if
// the preview reports a failure.
func (harness *discardHarness) publishSelection(changeIDs ...int) {
	harness.t.Helper()
	preview := harness.preview(changeIDs...)
	if len(preview.ValidationFailures) != 0 {
		harness.t.Fatalf("Publish preview failures = %q, want none", preview.ValidationFailures)
	}
	if err := harness.confirm(preview); err != nil {
		harness.t.Fatalf("Publish of %v: %v", changeIDs, err)
	}
}

// TestPublishRefusesASessionThatTheEditRulesRefuse pins that a Publish
// checks each Session that it would publish with the rules of a Draft
// edit, and that the refusal names the Session and the missing change.
func TestPublishRefusesASessionThatTheEditRulesRefuse(t *testing.T) {
	deadline := time.Date(2026, 8, 20, 8, 0, 0, 0, time.UTC)
	competition := rundown.SessionDraftInput{
		Type: rundown.SessionCompetition, SubmissionDeadline: deadline,
		UpdateFields: []string{"type", "submission_deadline"},
	}
	t.Run("publish the type without the deadline", func(t *testing.T) {
		harness := newSessionTypeHarness(t)
		changes := harness.edit(competition)
		harness.refusedPublish("Fact Session", []string{"submission_deadline"}, changes["type"])
		harness.publishSelection(changes["type"], changes["submission_deadline"])
		if session, _ := harness.publishedSession(harness.targetID); session.Type != rundown.SessionCompetition ||
			!session.SubmissionDeadline.Equal(deadline) {
			t.Errorf("Published Session = %s %v, want a Competition with its deadline", session.Type, session.SubmissionDeadline)
		}
	})
	t.Run("publish a Break that keeps the Competition deadline", func(t *testing.T) {
		harness := newSessionTypeHarness(t)
		harness.edit(competition)
		harness.publish()
		changes := harness.edit(rundown.SessionDraftInput{
			Type: rundown.SessionBreak, UpdateFields: []string{"type", "submission_deadline"},
		})
		harness.refusedPublish("Fact Session", []string{"submission_deadline"}, changes["type"])
		harness.publishSelection(changes["type"], changes["submission_deadline"])
		if session, _ := harness.publishedSession(harness.targetID); session.Type != rundown.SessionBreak ||
			!session.SubmissionDeadline.IsZero() {
			t.Errorf("Published Session = %s %v, want a Break without a deadline", session.Type, session.SubmissionDeadline)
		}
	})
	t.Run("publish a Lane removal without the Lane addition", func(t *testing.T) {
		harness := newSessionTypeHarness(t)
		first := harness.draftSession().LaneIDs[0]
		second := harness.addSecondLane()
		removal := harness.edit(rundown.SessionDraftInput{
			RemoveLanes: []rundown.TargetRef{{ID: first}}, UpdateFields: []string{"remove_lanes"},
		})
		harness.refusedPublish("Fact Session", []string{`Lane "Second Lane"`}, removal["lanes:"+strconv.Itoa(first)])
		harness.publish()
		if session, _ := harness.publishedSession(harness.targetID); !slices.Equal(session.LaneIDs, []int{second}) {
			t.Errorf("Published Session Lanes = %v, want only Lane %d", session.LaneIDs, second)
		}
	})
	t.Run("publish a new Session without its deadline", func(t *testing.T) {
		harness := newSessionTypeHarness(t)
		lane := harness.draftSession().LaneIDs[0]
		start := time.Date(2026, 8, 21, 10, 0, 0, 0, time.UTC)
		created, err := harness.commands.EditDraft(t.Context(), harness.actor, rundown.EditDraftInput{
			EventID: harness.eventID, CommandID: harness.commandID("create-session"), ExpectedDraftRevision: harness.revision(),
			Sessions: []rundown.SessionDraftInput{{
				Ref: "new", Title: "New Session", Type: rundown.SessionBreak,
				AudienceVisibility: rundown.AudiencePublic, PlannedStart: start, PlannedEnd: start.Add(time.Hour),
				TimingPolicy: rundown.TimingFixedEnd, MinimumDuration: 30 * time.Minute,
				StartBoundary: rundown.BoundarySoft, EndBoundary: rundown.BoundarySoft,
				Lanes: []rundown.TargetRef{{ID: lane}},
			}},
		})
		if err != nil || len(created.Changes) != 1 {
			t.Fatalf("create a Session = %+v, %v", created.Changes, err)
		}
		fresh := *harness
		fresh.targetID = created.Changes[0].TargetID
		changes := fresh.edit(competition)
		fresh.refusedPublish("New Session", []string{"submission_deadline"}, changes["type"])
		fresh.publishSelection(changes["type"], changes["submission_deadline"])
		if session, _ := fresh.publishedSession(fresh.targetID); session.Type != rundown.SessionCompetition ||
			!session.SubmissionDeadline.Equal(deadline) {
			t.Errorf("Published new Session = %s %v, want a Competition with its deadline", session.Type, session.SubmissionDeadline)
		}
	})
}
