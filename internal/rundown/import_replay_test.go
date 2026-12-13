package rundown_test

import (
	"slices"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/rundown"
)

// TestAnExactImportRetryReplaysItsReceipt pins that an exact retry of a
// CSV or an iCalendar import returns the first result from its receipt,
// writes no second Draft change, and publishes nothing. The retry comes
// from an actor without Event authority, so a second import would fail.
func TestAnExactImportRetryReplaysItsReceipt(t *testing.T) {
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
		Lanes:     []rundown.LaneDraftInput{{Ref: "main-lane", Name: "Main Lane", Location: rundown.TargetRef{Ref: "main"}}},
	}); err != nil {
		t.Fatalf("create import Lane: %v", err)
	}
	revoked := actor
	revoked.EventRoles = nil
	requireReplay := func(name string, first, retried rundown.CSVImportResult) {
		t.Helper()
		draft, draftErr := queries.DraftRundown(t.Context(), actor, eventID)
		if draftErr != nil {
			t.Fatalf("%s: read Draft: %v", name, draftErr)
		}
		crew, crewErr := queries.CrewRundown(t.Context(), actor, eventID)
		if crewErr != nil {
			t.Fatalf("%s: read Published Rundown: %v", name, crewErr)
		}
		changeIDs := func(result rundown.CSVImportResult) []int {
			ids := make([]int, 0, len(result.Changes))
			for _, change := range result.Changes {
				ids = append(ids, change.ID)
			}
			return ids
		}
		if retried.DraftRevision != first.DraftRevision || !slices.Equal(changeIDs(retried), changeIDs(first)) {
			t.Errorf("%s: retry = revision %d changes %v, want revision %d changes %v",
				name, retried.DraftRevision, changeIDs(retried), first.DraftRevision, changeIDs(first))
		}
		if draft.DraftRevision != first.DraftRevision {
			t.Errorf("%s: Draft revision after the retry = %d, want %d", name, draft.DraftRevision, first.DraftRevision)
		}
		if crew.PublishedRevision != 0 || len(crew.Sessions) != 0 {
			t.Errorf("%s: Published Rundown = revision %d with %d Sessions, want nothing Published",
				name, crew.PublishedRevision, len(crew.Sessions))
		}
	}

	mappings := []rundown.CSVFieldMapping{
		{SourceColumn: "key", TargetField: "external_key"},
		{SourceColumn: "title", TargetField: "title"},
		{SourceColumn: "start", TargetField: "planned_start"},
		{SourceColumn: "end", TargetField: "planned_end"},
		{SourceColumn: "lane", TargetField: "lane"},
	}
	csvData := "key,title,start,end,lane\ntalk-1,Imported,2026-08-21 10:00,2026-08-21 11:00,Main Lane\n"
	csvPreview, err := queries.PreviewCSVImport(t.Context(), actor, rundown.CSVImportPreviewInput{
		EventID: eventID, CSVData: csvData, Mappings: mappings,
	})
	if err != nil || len(csvPreview.Proposals) != 1 {
		t.Fatalf("preview CSV Import = %+v, %v", csvPreview, err)
	}
	csvInput := rundown.CSVImportInput{
		EventID: eventID, CommandID: "import-csv", ExpectedDraftRevision: csvPreview.DraftRevision,
		CSVData: csvData, Mappings: mappings, Fingerprint: csvPreview.Fingerprint,
		ProposalIDs: []string{csvPreview.Proposals[0].ID},
	}
	csvFirst, err := commands.ImportCSV(t.Context(), actor, csvInput)
	if err != nil || len(csvFirst.Changes) != 1 {
		t.Fatalf("import CSV = %+v, %v", csvFirst, err)
	}
	csvRetried, err := commands.ImportCSV(t.Context(), revoked, csvInput)
	if err != nil {
		t.Fatalf("retry CSV Import: %v", err)
	}
	requireReplay("CSV", csvFirst, csvRetried)

	calendar := "BEGIN:VCALENDAR\nBEGIN:VEVENT\nUID:talk-2\nDTSTART:20260821T120000Z\nDTEND:20260821T130000Z\n" +
		"SUMMARY:Calendar Talk\nLOCATION:Main Lane\nEND:VEVENT\nEND:VCALENDAR\n"
	calendarPreview, err := queries.PreviewICalendarImport(t.Context(), actor, rundown.ICalendarImportPreviewInput{
		EventID: eventID, Data: calendar,
	})
	if err != nil || len(calendarPreview.Proposals) != 1 {
		t.Fatalf("preview iCalendar Import = %+v, %v", calendarPreview, err)
	}
	calendarInput := rundown.ICalendarImportInput{
		EventID: eventID, CommandID: "import-icalendar", ExpectedDraftRevision: calendarPreview.DraftRevision,
		Data: calendar, Fingerprint: calendarPreview.Fingerprint,
		ProposalIDs: []string{calendarPreview.Proposals[0].ID},
	}
	calendarFirst, err := commands.ImportICalendar(t.Context(), actor, calendarInput)
	if err != nil || len(calendarFirst.Changes) != 1 {
		t.Fatalf("import iCalendar = %+v, %v", calendarFirst, err)
	}
	calendarRetried, err := commands.ImportICalendar(t.Context(), revoked, calendarInput)
	if err != nil {
		t.Fatalf("retry iCalendar Import: %v", err)
	}
	requireReplay("iCalendar", calendarFirst, calendarRetried)
}
