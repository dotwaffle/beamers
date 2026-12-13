package rundown_test

import (
	"errors"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/auth"
	"github.com/dotwaffle/beamers/internal/rundown"
	"github.com/dotwaffle/beamers/internal/store/storetest"
)

// discardHarness edits, publishes, discards and reverts one Draft fact,
// and checks the fact after each step.
type discardHarness struct {
	t        *testing.T
	commands *rundown.Commands
	queries  *rundown.Queries
	actor    auth.Account
	eventID  int
	dataDir  string
	sequence int

	targetType string
	targetID   int
	factKey    string
	// update returns the Draft edit that sets the fact to the value.
	update func(value string) rundown.EditDraftInput
	// encode returns the JSON of the value as Draft evidence records it.
	encode func(value string) string
	// draft and published read the fact from the two projections.
	draft     func(rundown.DraftRundown) string
	published func(rundown.CrewRundown) string
}

func (harness *discardHarness) commandID(name string) string {
	harness.sequence++
	return name + "-" + strconv.Itoa(harness.sequence)
}

func (harness *discardHarness) revision() int {
	harness.t.Helper()
	draft, err := harness.queries.DraftRundown(harness.t.Context(), harness.actor, harness.eventID)
	if err != nil {
		harness.t.Fatalf("read Draft revision: %v", err)
	}
	return draft.DraftRevision
}

// set edits the fact to the value and returns the change ID.
func (harness *discardHarness) set(value string) int {
	harness.t.Helper()
	input := harness.update(value)
	input.EventID = harness.eventID
	input.CommandID = harness.commandID("set")
	input.ExpectedDraftRevision = harness.revision()
	edited, err := harness.commands.EditDraft(harness.t.Context(), harness.actor, input)
	if err != nil || len(edited.Changes) != 1 {
		harness.t.Fatalf("set the fact to %q = %+v, %v", value, edited, err)
	}
	return edited.Changes[0].ID
}

// setInOneEdit sets the fact to each value in turn within one Draft edit,
// so every change shares one revision, and returns the change IDs in order.
func (harness *discardHarness) setInOneEdit(values ...string) []int {
	harness.t.Helper()
	input := rundown.EditDraftInput{
		EventID: harness.eventID, CommandID: harness.commandID("set-many"),
		ExpectedDraftRevision: harness.revision(),
	}
	for _, value := range values {
		update := harness.update(value)
		input.Locations = append(input.Locations, update.Locations...)
		input.Sessions = append(input.Sessions, update.Sessions...)
	}
	edited, err := harness.commands.EditDraft(harness.t.Context(), harness.actor, input)
	if err != nil || len(edited.Changes) != len(values) {
		harness.t.Fatalf("set the fact to %v in one edit = %+v, %v", values, edited, err)
	}
	ids := make([]int, 0, len(values))
	for _, change := range edited.Changes {
		ids = append(ids, change.ID)
	}
	return ids
}

// publish publishes every Effective change, if there is one.
func (harness *discardHarness) publish() {
	harness.t.Helper()
	preview, err := harness.queries.PublishPreview(harness.t.Context(), harness.actor, rundown.PublishPreviewInput{EventID: harness.eventID})
	if err != nil {
		harness.t.Fatalf("preview Publish: %v", err)
	}
	if len(preview.ChangeIDs) == 0 {
		return
	}
	if len(preview.ValidationFailures) != 0 {
		harness.t.Fatalf("Publish preview failures = %v", preview.ValidationFailures)
	}
	if _, err = harness.commands.Publish(harness.t.Context(), harness.actor, rundown.PublishInput{
		EventID: harness.eventID, CommandID: harness.commandID("publish"),
		Confirmation: rundown.PublishConfirmation{
			DraftRevision: preview.DraftRevision, PublishedRevision: preview.PublishedRevision,
			ChangeIDs: preview.ChangeIDs, Fingerprint: preview.Fingerprint,
		},
	}); err != nil {
		harness.t.Fatalf("Publish: %v", err)
	}
}

func (harness *discardHarness) history(name string, changeID int) (rundown.EditDraftResult, error) {
	input := rundown.DraftHistoryInput{
		EventID: harness.eventID, CommandID: harness.commandID(name),
		ExpectedDraftRevision: harness.revision(), ChangeIDs: []int{changeID},
	}
	if name == "revert" {
		return harness.commands.RevertDraftChange(harness.t.Context(), harness.actor, input)
	}
	return harness.commands.DiscardDraftChanges(harness.t.Context(), harness.actor, input)
}

func (harness *discardHarness) discard(changeID int) {
	harness.t.Helper()
	if _, err := harness.history("discard", changeID); err != nil {
		harness.t.Fatalf("discard change %d: %v", changeID, err)
	}
}

func (harness *discardHarness) revert(changeID int) {
	harness.t.Helper()
	if _, err := harness.history("revert", changeID); err != nil {
		harness.t.Fatalf("revert change %d: %v", changeID, err)
	}
}

// check asserts the Draft and the Published value of the fact, and that its
// Effective changes describe their difference: one change whose value is
// the Draft value when they differ, none when they agree.
func (harness *discardHarness) check(step, draftValue, publishedValue string) {
	harness.t.Helper()
	draft, err := harness.queries.DraftRundown(harness.t.Context(), harness.actor, harness.eventID)
	if err != nil {
		harness.t.Fatalf("%s: read Draft: %v", step, err)
	}
	crew, err := harness.queries.CrewRundown(harness.t.Context(), harness.actor, harness.eventID)
	if err != nil {
		harness.t.Fatalf("%s: read Published Rundown: %v", step, err)
	}
	if got := harness.draft(draft); got != draftValue {
		harness.t.Errorf("%s: Draft value = %q, want %q", step, got, draftValue)
	}
	if got := harness.published(crew); got != publishedValue {
		harness.t.Errorf("%s: Published value = %q, want %q", step, got, publishedValue)
	}
	effective := harness.effective(step)
	switch {
	case draftValue == publishedValue && len(effective) != 0:
		harness.t.Errorf("%s: Effective changes = %v, want none: the Draft matches the Published value", step, effective)
	case draftValue != publishedValue && (len(effective) != 1 || effective[0] != harness.encode(draftValue)):
		harness.t.Errorf("%s: Effective changes = %v, want one that sets %s", step, effective, harness.encode(draftValue))
	}
}

// effective returns the value of each Effective change of the fact.
func (harness *discardHarness) effective(step string) []string {
	harness.t.Helper()
	history, err := harness.queries.DraftHistory(harness.t.Context(), harness.actor, harness.eventID)
	if err != nil {
		harness.t.Fatalf("%s: read Draft history: %v", step, err)
	}
	var effective []string
	for _, entry := range history.Changes {
		change := entry.Change
		if change.Status == "Effective" && change.TargetType == harness.targetType &&
			change.TargetID == harness.targetID && change.FactKey == harness.factKey {
			effective = append(effective, change.CurrentValueJSON)
		}
	}
	return effective
}

// newLocationNameHarness publishes a Location named A and returns a
// harness for its name.
func newLocationNameHarness(t *testing.T) *discardHarness {
	t.Helper()
	storage, actor, eventID, dataDir := openRundownTestIn(t)
	commands, err := rundown.NewCommands(storage, time.Now, nil, nil)
	if err != nil {
		t.Fatalf("create Rundown Commands: %v", err)
	}
	queries, err := rundown.NewQueries(storage, nil)
	if err != nil {
		t.Fatalf("create Rundown Queries: %v", err)
	}
	harness := &discardHarness{
		t: t, commands: commands, queries: queries, actor: actor, eventID: eventID, dataDir: dataDir,
		targetType: "Location", factKey: "name",
		encode: strconv.Quote,
	}
	created, err := commands.EditDraft(t.Context(), actor, rundown.EditDraftInput{
		EventID: eventID, CommandID: "create-location-a",
		Locations: []rundown.LocationDraftInput{{Ref: "hall", Name: "A"}},
	})
	if err != nil {
		t.Fatalf("create Location A: %v", err)
	}
	harness.targetID = created.Changes[0].TargetID
	harness.update = func(value string) rundown.EditDraftInput {
		return rundown.EditDraftInput{Locations: []rundown.LocationDraftInput{{
			ID: harness.targetID, Name: value, UpdateFields: []string{"name"},
		}}}
	}
	name := func(locations []rundown.CrewLocation) string {
		for _, location := range locations {
			if location.ID == harness.targetID {
				return location.Name
			}
		}
		return ""
	}
	harness.draft = func(draft rundown.DraftRundown) string { return name(draft.Locations) }
	harness.published = func(crew rundown.CrewRundown) string { return name(crew.Locations) }
	harness.publish()
	harness.check("Publish A", "A", "A")
	return harness
}

// TestDiscardRestoresOnlyTheChangeThatDescribesTheDraft pins that after a
// Discard the Effective changes of a fact describe exactly the difference
// between the Draft and the Published value, across Publish cycles, so a
// later Publish publishes the Draft value.
func TestDiscardRestoresOnlyTheChangeThatDescribesTheDraft(t *testing.T) {
	t.Run("discard after a second Publish", func(t *testing.T) {
		harness := newLocationNameHarness(t)
		harness.set("B")
		harness.set("C")
		harness.publish()
		harness.check("Publish C", "C", "C")
		harness.discard(harness.set("D"))
		harness.check("Discard D", "C", "C")
		harness.publish()
		harness.check("Publish after Discard D", "C", "C")
	})
	t.Run("discard three edits after a second Publish one by one", func(t *testing.T) {
		harness := newLocationNameHarness(t)
		harness.set("X")
		harness.publish()
		changeB, changeC, changeD := harness.set("B"), harness.set("C"), harness.set("D")
		if _, err := harness.history("discard", changeB); !errors.Is(err, rundown.ErrDraftRevisionConflict) {
			t.Fatalf("Discard of a superseded change = %v, want %v", err, rundown.ErrDraftRevisionConflict)
		}
		harness.discard(changeD)
		harness.check("Discard D", "C", "X")
		harness.discard(changeC)
		harness.check("Discard C", "B", "X")
		harness.discard(changeB)
		harness.check("Discard B", "X", "X")
		harness.publish()
		harness.check("Publish after the Discards", "X", "X")
	})
	t.Run("discard after a Revert to the Published value", func(t *testing.T) {
		harness := newLocationNameHarness(t)
		harness.revert(harness.set("B"))
		harness.check("Revert B", "A", "A")
		harness.discard(harness.set("D"))
		harness.check("Discard D", "A", "A")
		harness.publish()
		harness.check("Publish after Discard D", "A", "A")
	})
	t.Run("discard restores the newest superseded change", func(t *testing.T) {
		harness := newLocationNameHarness(t)
		harness.set("B")
		harness.set("C")
		harness.publish()
		harness.set("B")
		harness.discard(harness.set("E"))
		harness.check("Discard E", "B", "C")
		harness.publish()
		harness.check("Publish after Discard E", "B", "B")
	})
	t.Run("discard after an edit back to the Published value", func(t *testing.T) {
		harness := newLocationNameHarness(t)
		harness.set("B")
		harness.set("A")
		harness.discard(harness.set("D"))
		harness.check("Discard D", "A", "A")
		harness.publish()
		harness.check("Publish after Discard D", "A", "A")
	})
	t.Run("discard reactivates no change of another value", func(t *testing.T) {
		harness := newLocationNameHarness(t)
		harness.set("B")
		changeC := harness.set("C")
		// No edit records this prior value. A superseded change that
		// sets another value does not describe the restored Draft.
		if err := storetest.SetDraftChangeBefore(
			t.Context(), filepath.Join(harness.dataDir, "beamers.db"), changeC, `"Z"`,
		); err != nil {
			t.Fatalf("install the Draft evidence fixture: %v", err)
		}
		harness.discard(changeC)
		if effective := harness.effective("Discard C"); slices.Contains(effective, harness.encode("B")) {
			t.Fatalf("Discard C: Effective changes = %v, want none that sets B", effective)
		}
	})
}

// TestDiscardRestoresATimeFactAcrossPublishCycles runs the Discard rule on
// a planned start, whose Draft evidence holds encoded times.
func TestDiscardRestoresATimeFactAcrossPublishCycles(t *testing.T) {
	storage, actor, eventID := openRundownTest(t)
	commands, err := rundown.NewCommands(storage, time.Now, nil, nil)
	if err != nil {
		t.Fatalf("create Rundown Commands: %v", err)
	}
	queries, err := rundown.NewQueries(storage, nil)
	if err != nil {
		t.Fatalf("create Rundown Queries: %v", err)
	}
	base := time.Date(2026, 8, 21, 8, 0, 0, 0, time.UTC)
	starts := map[string]time.Time{
		"T0": base, "T1": base.Add(time.Minute), "T2": base.Add(2 * time.Minute),
		"T3": base.Add(3 * time.Minute), "T4": base.Add(4 * time.Minute),
	}
	label := func(value time.Time) string {
		for name, start := range starts {
			if start.Equal(value) {
				return name
			}
		}
		return value.String()
	}
	created, err := commands.EditDraft(t.Context(), actor, rundown.EditDraftInput{
		EventID: eventID, CommandID: "create-timed-session",
		Locations: []rundown.LocationDraftInput{{Ref: "main", Name: "Main Hall"}},
		Lanes:     []rundown.LaneDraftInput{{Ref: "main-lane", Name: "Main Lane", Location: rundown.TargetRef{Ref: "main"}}},
		Sessions: []rundown.SessionDraftInput{{
			Ref: "talk", Title: "Talk", Type: rundown.SessionPresentation,
			AudienceVisibility: rundown.AudiencePublic,
			PlannedStart:       base, PlannedEnd: base.Add(time.Hour),
			TimingPolicy: rundown.TimingFixedEnd, MinimumDuration: 30 * time.Minute,
			StartBoundary: rundown.BoundarySoft, EndBoundary: rundown.BoundarySoft,
			Lanes:     []rundown.TargetRef{{Ref: "main-lane"}},
			Locations: []rundown.TargetRef{{Ref: "main"}},
		}},
	})
	if err != nil {
		t.Fatalf("create the timed Session: %v", err)
	}
	sessionID := 0
	for _, change := range created.Changes {
		if change.TargetType == "Session" {
			sessionID = change.TargetID
		}
	}
	start := func(sessions []rundown.CrewSession) string {
		for _, session := range sessions {
			if session.ID == sessionID {
				return label(session.PlannedStart)
			}
		}
		return ""
	}
	harness := &discardHarness{
		t: t, commands: commands, queries: queries, actor: actor, eventID: eventID,
		targetType: "Session", targetID: sessionID, factKey: "planned_start",
		update: func(value string) rundown.EditDraftInput {
			return rundown.EditDraftInput{Sessions: []rundown.SessionDraftInput{{
				ID: sessionID, PlannedStart: starts[value], UpdateFields: []string{"planned_start"},
			}}}
		},
		encode: func(value string) string {
			return strconv.Quote(starts[value].Format(time.RFC3339Nano))
		},
		draft:     func(draft rundown.DraftRundown) string { return start(draft.Sessions) },
		published: func(crew rundown.CrewRundown) string { return start(crew.Sessions) },
	}
	harness.publish()
	harness.check("Publish T0", "T0", "T0")
	harness.set("T1")
	harness.set("T2")
	harness.publish()
	harness.check("Publish T2", "T2", "T2")
	harness.set("T3")
	harness.discard(harness.set("T4"))
	harness.check("Discard T4", "T3", "T2")
	harness.publish()
	harness.check("Publish after Discard T4", "T3", "T3")
}

// TestRevertRequiresCurrentEvidence pins that Revert refuses a change whose
// fact has no Effective or Published change, and leaves the Draft as it is.
func TestRevertRequiresCurrentEvidence(t *testing.T) {
	harness := newLocationNameHarness(t)
	changeB := harness.set("B")
	harness.discard(changeB)
	if _, err := harness.history("revert", changeB); err == nil {
		t.Fatal("Revert of a change without current evidence succeeded")
	}
	harness.check("refused Revert", "A", "A")
}

// TestDiscardRestoresAChangeOfTheSameEdit pins that a Discard restores the
// change that the discarded change superseded within the same Draft edit,
// where both share one revision, and that a Publish then publishes the
// Draft value.
func TestDiscardRestoresAChangeOfTheSameEdit(t *testing.T) {
	for _, values := range [][]string{{"B", "C"}, {"B", "C", "D"}} {
		for discards := 1; discards <= len(values); discards++ {
			t.Run(strconv.Itoa(len(values))+" updates, "+strconv.Itoa(discards)+" discards", func(t *testing.T) {
				harness := newLocationNameHarness(t)
				changes := harness.setInOneEdit(values...)
				for step := 1; step <= discards; step++ {
					harness.discard(changes[len(changes)-step])
					want := "A"
					if remaining := len(values) - step; remaining > 0 {
						want = values[remaining-1]
					}
					harness.check("Discard "+values[len(values)-step], want, "A")
				}
				want := "A"
				if remaining := len(values) - discards; remaining > 0 {
					want = values[remaining-1]
				}
				harness.publish()
				harness.check("Publish after the Discards", want, want)
			})
		}
	}
}
