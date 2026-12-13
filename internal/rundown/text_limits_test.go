package rundown_test

import (
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/dotwaffle/beamers/internal/rundown"
)

// fourByteText returns count copies of a letter that UTF-8 encodes in four
// bytes. A limit that counts bytes refuses it at a quarter of the count.
func fourByteText(count int) string {
	return strings.Repeat("\U00020000", count)
}

// TestDraftAndPublishCountCharacters proves that Draft names, titles,
// speakers, Public Details, and Crew notes at their character limits reach
// both the Draft and the Published Version, and that one character more is
// refused as a validation error.
func TestDraftAndPublishCountCharacters(t *testing.T) {
	storage, actor, eventID := openRundownTest(t)
	commands, err := rundown.NewCommands(storage, time.Now, nil, nil)
	if err != nil {
		t.Fatalf("create Rundown Commands: %v", err)
	}
	queries, err := rundown.NewQueries(storage, nil)
	if err != nil {
		t.Fatalf("create Rundown Queries: %v", err)
	}
	plannedStart := time.Date(2026, 8, 21, 8, 0, 0, 0, time.UTC)
	creation := func() rundown.EditDraftInput {
		return rundown.EditDraftInput{
			EventID:   eventID,
			Locations: []rundown.LocationDraftInput{{Ref: "location", Name: fourByteText(200)}},
			Lanes: []rundown.LaneDraftInput{{
				Ref: "lane", Name: fourByteText(200), Location: rundown.TargetRef{Ref: "location"},
			}},
			Tracks: []rundown.TrackDraftInput{{Ref: "track", Name: fourByteText(200)}},
			Sessions: []rundown.SessionDraftInput{{
				Ref: "session", Title: fourByteText(200), Speaker: fourByteText(200),
				Type: rundown.SessionCeremony, AudienceVisibility: rundown.AudiencePublic,
				PlannedStart: plannedStart, PlannedEnd: plannedStart.Add(time.Hour),
				TimingPolicy: rundown.TimingFixedEnd, MinimumDuration: 30 * time.Minute,
				StartBoundary: rundown.BoundaryHard, EndBoundary: rundown.BoundarySoft,
				Lanes:     []rundown.TargetRef{{Ref: "lane"}},
				Locations: []rundown.TargetRef{{Ref: "location"}},
				Tracks:    []rundown.TargetRef{{Ref: "track"}},
			}},
		}
	}
	creationRefusals := []struct {
		field    string
		lengthen func(*rundown.EditDraftInput)
	}{
		{field: "locations.name", lengthen: func(input *rundown.EditDraftInput) { input.Locations[0].Name = fourByteText(201) }},
		{field: "lanes.name", lengthen: func(input *rundown.EditDraftInput) { input.Lanes[0].Name = fourByteText(201) }},
		{field: "tracks.name", lengthen: func(input *rundown.EditDraftInput) { input.Tracks[0].Name = fourByteText(201) }},
		{field: "sessions.title", lengthen: func(input *rundown.EditDraftInput) { input.Sessions[0].Title = fourByteText(201) }},
		{field: "sessions.speaker", lengthen: func(input *rundown.EditDraftInput) { input.Sessions[0].Speaker = fourByteText(201) }},
	}
	for _, refusal := range creationRefusals {
		t.Run("refuse "+refusal.field, func(t *testing.T) {
			input := creation()
			input.CommandID = "refuse-long-" + refusal.field
			refusal.lengthen(&input)
			assertValidationError(t, refusal.field, func() error {
				_, editErr := commands.EditDraft(t.Context(), actor, input)
				return editErr
			})
		})
	}

	input := creation()
	input.CommandID = "create-at-character-limits"
	created, err := commands.EditDraft(t.Context(), actor, input)
	if err != nil {
		t.Fatalf("create Draft at every character limit: %v", err)
	}
	sessionID := 0
	changeIDs := make([]int, 0, len(created.Changes)+2)
	for _, change := range created.Changes {
		changeIDs = append(changeIDs, change.ID)
		if change.TargetType == "Session" {
			sessionID = change.TargetID
		}
	}
	if sessionID == 0 {
		t.Fatalf("created Draft has %d changes and no Session", len(created.Changes))
	}

	update := func(publicDetails, crewNotes string) rundown.EditDraftInput {
		return rundown.EditDraftInput{
			EventID: eventID, ExpectedDraftRevision: created.DraftRevision,
			Sessions: []rundown.SessionDraftInput{{
				ID: sessionID, PublicDetails: publicDetails, CrewNotes: crewNotes,
				UpdateFields: []string{"public_details", "crew_notes"},
			}},
		}
	}
	updateRefusals := []struct {
		field string
		input rundown.EditDraftInput
	}{
		{field: "sessions.public_details", input: update(fourByteText(10001), "")},
		{field: "sessions.crew_notes", input: update("", fourByteText(10001))},
	}
	for _, refusal := range updateRefusals {
		t.Run("refuse "+refusal.field, func(t *testing.T) {
			refused := refusal.input
			refused.CommandID = "refuse-long-" + refusal.field
			assertValidationError(t, refusal.field, func() error {
				_, editErr := commands.EditDraft(t.Context(), actor, refused)
				return editErr
			})
		})
	}
	details := update(fourByteText(10000), fourByteText(10000))
	details.CommandID = "update-at-character-limits"
	updated, err := commands.EditDraft(t.Context(), actor, details)
	if err != nil {
		t.Fatalf("update Draft at every character limit: %v", err)
	}
	for _, change := range updated.Changes {
		changeIDs = append(changeIDs, change.ID)
	}

	publishDraftedSession(t, publishSessionInput{
		Commands: commands, Queries: queries, Actor: actor, EventID: eventID,
		CommandID: "publish-at-character-limits", ChangeIDs: changeIDs,
	})
	crew, err := queries.CrewRundown(t.Context(), actor, eventID)
	if err != nil {
		t.Fatalf("load Crew Rundown: %v", err)
	}
	if len(crew.Locations) != 1 || len(crew.Lanes) != 1 || len(crew.Tracks) != 1 || len(crew.Sessions) != 1 {
		t.Fatalf("published Rundown has %d Locations, %d Lanes, %d Tracks, and %d Sessions, want one of each",
			len(crew.Locations), len(crew.Lanes), len(crew.Tracks), len(crew.Sessions))
	}
	published := crew.Sessions[0]
	lengths := []struct {
		name  string
		value string
		want  int
	}{
		{name: "Location name", value: crew.Locations[0].Name, want: 200},
		{name: "Lane name", value: crew.Lanes[0].Name, want: 200},
		{name: "Track name", value: crew.Tracks[0].Name, want: 200},
		{name: "Session title", value: published.Title, want: 200},
		{name: "Session speaker", value: published.Speaker, want: 200},
		{name: "Session Public Details", value: published.PublicDetails, want: 10000},
		{name: "Session Crew notes", value: published.CrewNotes, want: 10000},
	}
	for _, length := range lengths {
		if got := utf8.RuneCountInString(length.value); got != length.want {
			t.Errorf("published %s has %d characters, want %d", length.name, got, length.want)
		}
	}
}

// TestCSVImportCountsExternalKeyCharacters proves that an Import Reference
// external key of 500 characters reaches storage and that one character
// more is refused as a validation error.
func TestCSVImportCountsExternalKeyCharacters(t *testing.T) {
	storage, actor, eventID := openRundownTest(t)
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
		Lanes: []rundown.LaneDraftInput{{
			Ref: "main-lane", Name: "Main Lane", Location: rundown.TargetRef{Ref: "main"},
		}},
	}); err != nil {
		t.Fatalf("create import Lane: %v", err)
	}
	mappings := []rundown.CSVFieldMapping{
		{SourceColumn: "key", TargetField: "external_key"},
		{SourceColumn: "title", TargetField: "title"},
		{SourceColumn: "start", TargetField: "planned_start"},
		{SourceColumn: "end", TargetField: "planned_end"},
		{SourceColumn: "lane", TargetField: "lane"},
	}
	importKey := func(commandID, key string) error {
		data := "key,title,start,end,lane\n" + key + ",Imported,2026-08-21 10:00,2026-08-21 11:00,Main Lane\n"
		preview, previewErr := queries.PreviewCSVImport(t.Context(), actor, rundown.CSVImportPreviewInput{
			EventID: eventID, CSVData: data, Mappings: mappings,
		})
		if previewErr != nil {
			t.Fatalf("preview CSV Import with a %d-character key: %v", utf8.RuneCountInString(key), previewErr)
		}
		proposalIDs := make([]string, 0, len(preview.Proposals))
		for _, proposal := range preview.Proposals {
			proposalIDs = append(proposalIDs, proposal.ID)
		}
		_, importErr := commands.ImportCSV(t.Context(), actor, rundown.CSVImportInput{
			EventID: eventID, CommandID: commandID, ExpectedDraftRevision: preview.DraftRevision,
			CSVData: data, Mappings: mappings, Fingerprint: preview.Fingerprint, ProposalIDs: proposalIDs,
		})
		return importErr
	}
	assertValidationError(t, "preview", func() error {
		return importKey("refuse-long-external-key", fourByteText(501))
	})
	if err = importKey("import-at-character-limit", fourByteText(500)); err != nil {
		t.Fatalf("import a 500-character external key: %v", err)
	}
}

func assertValidationError(t *testing.T, field string, run func() error) {
	t.Helper()
	err := run()
	var validation *rundown.ValidationError
	if !errors.As(err, &validation) || validation.Field != field {
		t.Fatalf("value one character over the %s limit: error = %v, want a %s ValidationError", field, err, field)
	}
}
