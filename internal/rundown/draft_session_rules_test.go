package rundown_test

import (
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/command"
	"github.com/dotwaffle/beamers/internal/rundown"
	"github.com/dotwaffle/beamers/internal/store"
	"github.com/dotwaffle/beamers/internal/store/storetest"
)

// factStart is the planned start of the Session of newSessionTypeHarness.
var factStart = time.Date(2026, 8, 21, 8, 0, 0, 0, time.UTC)

// updateSession returns an edit of the harness Session.
func (harness *discardHarness) updateSession(name string, session rundown.SessionDraftInput) rundown.EditDraftInput {
	session.ID = harness.targetID
	return rundown.EditDraftInput{
		EventID: harness.eventID, CommandID: harness.commandID(name),
		ExpectedDraftRevision: harness.revision(), Sessions: []rundown.SessionDraftInput{session},
	}
}

// TestDraftEditAppliesTheSessionRulesToAnUpdate pins that an update is
// checked with the whole Session rule set, not only the fields it selects,
// and that the refusal names the rule, the Session and the field, also
// when the command replays its receipt.
func TestDraftEditAppliesTheSessionRulesToAnUpdate(t *testing.T) {
	t.Run("move only the start past the end", func(t *testing.T) {
		harness := newSessionTypeHarness(t)
		input := harness.updateSession("late-start", rundown.SessionDraftInput{
			PlannedStart: factStart.Add(2 * time.Hour), UpdateFields: []string{"planned_start"},
		})
		harness.refusedEdit("sessions.planned_end", input)
		input.EventID = harness.eventID
		_, replayed := harness.commands.EditDraft(t.Context(), harness.actor, input)
		var invalid *rundown.ValidationError
		if !errors.As(replayed, &invalid) || invalid.Field != "sessions.planned_end" ||
			invalid.Message != "must be after planned_start" || invalid.Rule != "planned_time" ||
			invalid.SessionID != harness.targetID || !slices.Equal(invalid.Facts, []string{"planned_end", "planned_start"}) {
			t.Errorf("replayed refusal = %+v, want the Planned Time refusal of Session %d", invalid, harness.targetID)
		}
		if start := harness.draftSession().PlannedStart; !start.Equal(factStart) {
			t.Errorf("Draft start = %v, want %v", start, factStart)
		}
	})
	t.Run("move the start and the end together", func(t *testing.T) {
		harness := newSessionTypeHarness(t)
		if _, err := harness.commands.EditDraft(t.Context(), harness.actor, harness.updateSession("move", rundown.SessionDraftInput{
			PlannedStart: factStart.Add(2 * time.Hour), PlannedEnd: factStart.Add(3 * time.Hour),
			UpdateFields: []string{"planned_start", "planned_end"},
		})); err != nil {
			t.Fatalf("move the Session: %v", err)
		}
		if session := harness.draftSession(); !session.PlannedStart.Equal(factStart.Add(2 * time.Hour)) {
			t.Errorf("Draft start = %v, want the new start", session.PlannedStart)
		}
	})
	t.Run("shorten Planned Time below the minimum", func(t *testing.T) {
		harness := newSessionTypeHarness(t)
		harness.refusedEdit("sessions.minimum_duration", harness.updateSession("short", rundown.SessionDraftInput{
			PlannedEnd: factStart.Add(10 * time.Minute), UpdateFields: []string{"planned_end"},
		}))
	})
	t.Run("remove the last Location", func(t *testing.T) {
		harness := newSessionTypeHarness(t)
		location := harness.draftSession().LocationIDs[0]
		harness.refusedEdit("sessions.locations", harness.updateSession("placeless", rundown.SessionDraftInput{
			RemoveLocations: []rundown.TargetRef{{ID: location}}, UpdateFields: []string{"remove_locations"},
		}))
	})
}

// TestDraftCreationInfersItsLocationFromTheEditedLane pins that a creation
// without a Location counts the Location that the same edit gives its
// Lane, as the store infers it.
func TestDraftCreationInfersItsLocationFromTheEditedLane(t *testing.T) {
	harness := newSessionTypeHarness(t)
	lane := harness.draftSession().LaneIDs[0]
	session := validCreation()
	session.Ref, session.Lanes = "moved", []rundown.TargetRef{{ID: lane}}
	created, err := harness.commands.EditDraft(t.Context(), harness.actor, rundown.EditDraftInput{
		EventID: harness.eventID, CommandID: harness.commandID("create-on-moved-lane"),
		ExpectedDraftRevision: harness.revision(),
		Locations:             []rundown.LocationDraftInput{{Ref: "side", Name: "Side Hall"}},
		Lanes: []rundown.LaneDraftInput{{
			ID: lane, Location: rundown.TargetRef{Ref: "side"}, UpdateFields: []string{"location"},
		}},
		Sessions: []rundown.SessionDraftInput{session},
	})
	if err != nil {
		t.Fatalf("create a Session on a moved Lane: %v", err)
	}
	side, sessionID := 0, 0
	for _, change := range created.Changes {
		switch change.Kind {
		case "CreateLocation":
			side = change.TargetID
		case "CreateSession":
			sessionID = change.TargetID
		}
	}
	draft, err := harness.queries.DraftRundown(t.Context(), harness.actor, harness.eventID)
	if err != nil {
		t.Fatalf("read Draft: %v", err)
	}
	for _, found := range draft.Sessions {
		if found.ID == sessionID && !slices.Equal(found.LocationIDs, []int{side}) {
			t.Errorf("new Session Locations = %v, want the moved Lane Location %d", found.LocationIDs, side)
		}
	}
}

// TestADraftEditRefusalCreatesNoRundown pins that an edit of an Event
// without a Rundown checks the edit before it creates the fallback
// Rundown, so a refusal writes only its receipt.
func TestADraftEditRefusalCreatesNoRundown(t *testing.T) {
	storage, actor, eventID, dataDir := openRundownTestIn(t)
	commands, err := rundown.NewCommands(storage, time.Now, nil, nil)
	if err != nil {
		t.Fatalf("create Rundown Commands: %v", err)
	}
	queries, err := rundown.NewQueries(storage, nil)
	if err != nil {
		t.Fatalf("create Rundown Queries: %v", err)
	}
	if err = storetest.DeleteRundown(t.Context(), filepath.Join(dataDir, "beamers.db"), eventID); err != nil {
		t.Fatalf("remove the Rundown: %v", err)
	}
	_, err = commands.EditDraft(t.Context(), actor, rundown.EditDraftInput{
		EventID: eventID, CommandID: "unknown-lane",
		Lanes: []rundown.LaneDraftInput{{Ref: "lane", Name: "Lane", Location: rundown.TargetRef{ID: 1 << 20}}},
	})
	requireValidationField(t, err, "references")
	if _, err = queries.DraftRundown(t.Context(), actor, eventID); !errors.Is(err, store.ErrEventNotFound) {
		t.Fatalf("Draft after the refusal = %v, want no Rundown", err)
	}
	// A valid edit then creates the Rundown at its first revision.
	edited, err := commands.EditDraft(t.Context(), actor, rundown.EditDraftInput{
		EventID: eventID, CommandID: "create-location",
		Locations: []rundown.LocationDraftInput{{Ref: "main", Name: "Main Hall"}},
	})
	if err != nil || edited.DraftRevision != 1 {
		t.Fatalf("valid edit without a Rundown = %+v, %v, want Draft revision 1", edited, err)
	}
}

// TestImportRefusesASessionThatItCannotMakeValid pins that an import that
// changes a Session whose Draft breaks a rule that the import cannot fix
// is refused with the rule and tells the operator to fix the Session on
// the Planning page. The broken Draft comes from data that predates the
// rule.
func TestImportRefusesASessionThatItCannotMakeValid(t *testing.T) {
	storage, actor, eventID, dataDir := openRundownTestIn(t)
	commands, err := rundown.NewCommands(storage, time.Now, nil, nil)
	if err != nil {
		t.Fatalf("create Rundown Commands: %v", err)
	}
	queries, err := rundown.NewQueries(storage, nil)
	if err != nil {
		t.Fatalf("create Rundown Queries: %v", err)
	}
	if _, err = commands.EditDraft(t.Context(), actor, rundown.EditDraftInput{
		EventID: eventID, CommandID: "create-import-lane",
		Locations: []rundown.LocationDraftInput{{Ref: "main", Name: "Main Hall"}},
		Lanes:     []rundown.LaneDraftInput{{Ref: "main-lane", Name: "Main Lane", Location: rundown.TargetRef{Ref: "main"}}},
	}); err != nil {
		t.Fatalf("create import Lane: %v", err)
	}
	mappings := []rundown.CSVFieldMapping{
		{SourceColumn: "key", TargetField: "external_key"},
		{SourceColumn: "title", TargetField: "title"},
		{SourceColumn: "speaker", TargetField: "speaker"},
		{SourceColumn: "start", TargetField: "planned_start"},
		{SourceColumn: "end", TargetField: "planned_end"},
		{SourceColumn: "lane", TargetField: "lane"},
	}
	importCSV := func(commandID, data string) (rundown.CSVImportResult, error) {
		preview, previewErr := queries.PreviewCSVImport(t.Context(), actor, rundown.CSVImportPreviewInput{
			EventID: eventID, CSVData: data, Mappings: mappings,
		})
		if previewErr != nil {
			t.Fatalf("preview CSV Import: %v", previewErr)
		}
		proposalIDs := make([]string, 0, len(preview.Proposals))
		for _, proposal := range preview.Proposals {
			proposalIDs = append(proposalIDs, proposal.ID)
		}
		return commands.ImportCSV(t.Context(), actor, rundown.CSVImportInput{
			EventID: eventID, CommandID: commandID, ExpectedDraftRevision: preview.DraftRevision,
			CSVData: data, Mappings: mappings, Fingerprint: preview.Fingerprint, ProposalIDs: proposalIDs,
		})
	}
	header := "key,title,speaker,start,end,lane\n"
	added, err := importCSV("add", header+"talk-1,Imported,Ada,2026-08-21 10:00,2026-08-21 11:00,Main Lane\n")
	if err != nil || len(added.Changes) != 1 {
		t.Fatalf("import a Session without a Location = %+v, %v", added, err)
	}
	sessionID := added.Changes[0].TargetID
	draft, err := queries.DraftRundown(t.Context(), actor, eventID)
	if err != nil || len(draft.Sessions) != 1 || len(draft.Sessions[0].LocationIDs) != 1 {
		t.Fatalf("imported Draft = %+v, %v, want a Session with its inferred Location", draft.Sessions, err)
	}
	if err = storetest.SetSessionDraftMinimumDuration(t.Context(), filepath.Join(dataDir, "beamers.db"), sessionID, 7200); err != nil {
		t.Fatalf("break the imported Session: %v", err)
	}
	_, err = importCSV("speaker", header+"talk-1,,Grace,,,\n")
	var invalid *rundown.ValidationError
	if !errors.As(err, &invalid) || invalid.Field != "sessions.minimum_duration" || invalid.SessionID != sessionID ||
		!strings.Contains(invalid.Message, "Planning page") || !strings.Contains(invalid.Message, `"Imported"`) {
		t.Fatalf("import of a speaker for a broken Session = %v, want the rule refusal with Planning advice", err)
	}
	if after, _ := queries.DraftRundown(t.Context(), actor, eventID); after.DraftRevision != draft.DraftRevision ||
		after.Sessions[0].Speaker != "Ada" {
		t.Errorf("Draft after the refused import = revision %d speaker %q, want revision %d speaker Ada",
			after.DraftRevision, after.Sessions[0].Speaker, draft.DraftRevision)
	}
	// The recorded refusal replays with the same Session and field, also
	// after the Session is fixed, so the replay cannot be a second check.
	if err = storetest.SetSessionDraftMinimumDuration(t.Context(), filepath.Join(dataDir, "beamers.db"), sessionID, 0); err != nil {
		t.Fatalf("fix the imported Session: %v", err)
	}
	_, err = importCSV("speaker", header+"talk-1,,Grace,,,\n")
	var replayed *rundown.ValidationError
	if !errors.As(err, &replayed) || replayed.Field != invalid.Field || replayed.SessionID != sessionID ||
		replayed.Message != invalid.Message {
		t.Fatalf("replayed import refusal = %v, want %v", err, invalid)
	}
}

// TestICalendarImportRefusesASessionThatItCannotMakeValid runs the
// iCalendar form of the import refusal. Its first import also proves that
// a LOCATION that names a Lane gives the Session the Lane Location.
func TestICalendarImportRefusesASessionThatItCannotMakeValid(t *testing.T) {
	storage, actor, eventID, dataDir := openRundownTestIn(t)
	commands, err := rundown.NewCommands(storage, time.Now, nil, nil)
	if err != nil {
		t.Fatalf("create Rundown Commands: %v", err)
	}
	queries, err := rundown.NewQueries(storage, nil)
	if err != nil {
		t.Fatalf("create Rundown Queries: %v", err)
	}
	if _, err = commands.EditDraft(t.Context(), actor, rundown.EditDraftInput{
		EventID: eventID, CommandID: "create-import-lane",
		Locations: []rundown.LocationDraftInput{{Ref: "main", Name: "Main Hall"}},
		Lanes:     []rundown.LaneDraftInput{{Ref: "main-lane", Name: "Main Lane", Location: rundown.TargetRef{Ref: "main"}}},
	}); err != nil {
		t.Fatalf("create import Lane: %v", err)
	}
	importCalendar := func(commandID, attendee string) (rundown.CSVImportResult, error) {
		data := "BEGIN:VCALENDAR\nBEGIN:VEVENT\nUID:talk-1\nDTSTART:20260821T100000Z\nDTEND:20260821T110000Z\n" +
			"SUMMARY:Imported\nLOCATION:Main Lane\nATTENDEE;CN=" + attendee + ":mailto:speaker@example.com\n" +
			"END:VEVENT\nEND:VCALENDAR\n"
		preview, previewErr := queries.PreviewICalendarImport(t.Context(), actor, rundown.ICalendarImportPreviewInput{
			EventID: eventID, Data: data,
		})
		if previewErr != nil {
			t.Fatalf("preview iCalendar Import: %v", previewErr)
		}
		proposalIDs := make([]string, 0, len(preview.Proposals))
		for _, proposal := range preview.Proposals {
			if proposal.Classification == rundown.CSVProposalAddition || proposal.Classification == rundown.CSVProposalUpdate {
				proposalIDs = append(proposalIDs, proposal.ID)
			}
		}
		return commands.ImportICalendar(t.Context(), actor, rundown.ICalendarImportInput{
			EventID: eventID, CommandID: commandID, ExpectedDraftRevision: preview.DraftRevision,
			Data: data, Fingerprint: preview.Fingerprint, ProposalIDs: proposalIDs,
		})
	}
	added, err := importCalendar("add", "Ada")
	if err != nil || len(added.Changes) != 1 {
		t.Fatalf("import a Session from a LOCATION = %+v, %v", added, err)
	}
	sessionID := added.Changes[0].TargetID
	draft, err := queries.DraftRundown(t.Context(), actor, eventID)
	if err != nil || len(draft.Sessions) != 1 || len(draft.Sessions[0].LocationIDs) != 1 {
		t.Fatalf("imported Draft = %+v, %v, want a Session with its inferred Location", draft.Sessions, err)
	}
	if err = storetest.SetSessionDraftMinimumDuration(t.Context(), filepath.Join(dataDir, "beamers.db"), sessionID, 7200); err != nil {
		t.Fatalf("break the imported Session: %v", err)
	}
	_, err = importCalendar("speaker", "Grace")
	var invalid *rundown.ValidationError
	if !errors.As(err, &invalid) || invalid.Field != "sessions.minimum_duration" || invalid.SessionID != sessionID ||
		!strings.Contains(invalid.Message, "Planning page") {
		t.Fatalf("import of a speaker for a broken Session = %v, want the rule refusal with Planning advice", err)
	}
}

// TestHistoryChecksTheSessionRulesBeforeItWrites pins that Revert and
// Discard check the Session Draft that they would leave before their
// first write. The refusal is recorded, writes nothing else, and replays
// from its receipt. A success receipt still replays its bare result.
func TestHistoryChecksTheSessionRulesBeforeItWrites(t *testing.T) {
	for _, name := range []string{"revert", "discard"} {
		t.Run(name+" the end extension", func(t *testing.T) {
			harness := newSessionTypeHarness(t)
			extension := harness.edit(rundown.SessionDraftInput{
				PlannedEnd: factStart.Add(3 * time.Hour), UpdateFields: []string{"planned_end"},
			})["planned_end"]
			later := harness.edit(rundown.SessionDraftInput{
				PlannedStart: factStart.Add(150 * time.Minute), UpdateFields: []string{"planned_start"},
			})["planned_start"]
			revision, statuses, before := harness.revision(), harness.historyStatuses(), harness.draftSession()
			input := rundown.DraftHistoryInput{
				EventID: harness.eventID, CommandID: harness.commandID(name),
				ExpectedDraftRevision: revision, ChangeIDs: []int{extension},
			}
			run := func() error {
				var err error
				if name == "revert" {
					_, err = harness.commands.RevertDraftChange(t.Context(), harness.actor, input)
				} else {
					_, err = harness.commands.DiscardDraftChanges(t.Context(), harness.actor, input)
				}
				return err
			}
			requireRule := func(step string, err error) {
				t.Helper()
				if replayed := step == "replayed"; !command.Recorded(err) || command.Replayed(err) != replayed {
					t.Errorf("%s %s: Recorded = %t, Replayed = %t, want true, %t",
						step, name, command.Recorded(err), command.Replayed(err), replayed)
				}
				var invalid *rundown.ValidationError
				if !errors.As(err, &invalid) || invalid.Field != "sessions.planned_end" || invalid.Rule != "planned_time" ||
					invalid.SessionID != harness.targetID || invalid.Message != "must be after planned_start" {
					t.Fatalf("%s %s of the end extension = %v, want the Planned Time refusal", step, name, err)
				}
			}
			requireRule("first", run())
			if after := harness.revision(); after != revision {
				t.Errorf("Draft revision = %d, want %d", after, revision)
			}
			if after := harness.historyStatuses(); !slices.Equal(after, statuses) {
				t.Errorf("Draft history = %v, want %v", after, statuses)
			}
			if after := harness.draftSession(); !after.PlannedStart.Equal(before.PlannedStart) || !after.PlannedEnd.Equal(before.PlannedEnd) {
				t.Errorf("Draft Planned Time = %v-%v, want %v-%v", after.PlannedStart, after.PlannedEnd, before.PlannedStart, before.PlannedEnd)
			}
			// Discarding the later start makes the restore valid, so only
			// the receipt refuses the same command again.
			discard := rundown.DraftHistoryInput{
				EventID: harness.eventID, CommandID: harness.commandID("discard-later"),
				ExpectedDraftRevision: revision, ChangeIDs: []int{later},
			}
			discarded, err := harness.commands.DiscardDraftChanges(t.Context(), harness.actor, discard)
			if err != nil {
				t.Fatalf("discard the later start: %v", err)
			}
			requireRule("replayed", run())
			replayed, err := harness.commands.DiscardDraftChanges(t.Context(), harness.actor, discard)
			if err != nil || replayed.DraftRevision != discarded.DraftRevision || len(replayed.Changes) != 1 ||
				replayed.Changes[0] != discarded.Changes[0] {
				t.Errorf("replayed Discard = %+v, %v, want %+v", replayed, err, discarded)
			}
		})
	}
}

// TestEarlyValidationNamesTheSessionAndRule pins that a refusal of
// ValidateEditDraft keeps the Session, the rule and the facts that it
// refuses, also on replay: the second Session of a creation, and a
// single-field update of an existing Session.
func TestEarlyValidationNamesTheSessionAndRule(t *testing.T) {
	harness := newSessionTypeHarness(t)
	existing := harness.draftSession()
	creation := func(ref, details string) rundown.SessionDraftInput {
		return rundown.SessionDraftInput{
			Ref: ref, Title: "Session " + ref, Type: rundown.SessionBreak, AudienceVisibility: rundown.AudiencePublic,
			PublicDetails: details, PlannedStart: factStart, PlannedEnd: factStart.Add(time.Hour),
			TimingPolicy: rundown.TimingFixedEnd, StartBoundary: rundown.BoundarySoft, EndBoundary: rundown.BoundarySoft,
			Lanes:     []rundown.TargetRef{{ID: existing.LaneIDs[0]}},
			Locations: []rundown.TargetRef{{ID: existing.LocationIDs[0]}},
		}
	}
	for _, test := range []struct {
		name, field, rule, ref string
		sessionID              int
		session                rundown.SessionDraftInput
		valid                  []rundown.SessionDraftInput
	}{
		{
			name: "second creation", field: "sessions.public_details", rule: "public_details", ref: "b",
			session: creation("b", strings.Repeat("p", 10001)), valid: []rundown.SessionDraftInput{creation("a", "")},
		},
		{
			name: "title update", field: "sessions.title", rule: "title", sessionID: harness.targetID,
			session: rundown.SessionDraftInput{ID: harness.targetID, Title: "Opening\nTalk", UpdateFields: []string{"title"}},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			input := rundown.EditDraftInput{
				EventID: harness.eventID, CommandID: harness.commandID("early"), ExpectedDraftRevision: harness.revision(),
				Sessions: append(slices.Clone(test.valid), test.session),
			}
			for _, step := range []string{"first", "replayed"} {
				_, err := harness.commands.EditDraft(t.Context(), harness.actor, input)
				var invalid *rundown.ValidationError
				if !errors.As(err, &invalid) || invalid.Field != test.field || invalid.Rule != test.rule ||
					!slices.Equal(invalid.Facts, []string{test.rule}) ||
					invalid.SessionRef != test.ref || invalid.SessionID != test.sessionID {
					t.Fatalf("%s refusal = %#v, want field %s, rule %s, Session %d or %q",
						step, invalid, test.field, test.rule, test.sessionID, test.ref)
				}
				if command.Replayed(err) != (step == "replayed") {
					t.Errorf("%s refusal Replayed = %t", step, command.Replayed(err))
				}
			}
		})
	}
}
