package rundown_test

import (
	"strconv"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/rundown"
)

// newSessionFactHarness publishes a Session whose fact holds the value D
// and returns a harness for that fact. The Published value comes from the
// creation evidence, because no Published change sets the fact.
func newSessionFactHarness(
	t *testing.T,
	sessionType rundown.SessionType,
	factKey string,
	set func(*rundown.SessionDraftInput, string),
	read func(rundown.CrewSession) string,
	encode func(string) string,
) *discardHarness {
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
	start := time.Date(2026, 8, 21, 8, 0, 0, 0, time.UTC)
	session := rundown.SessionDraftInput{
		Ref: "fact", Title: "Fact Session", Type: sessionType,
		AudienceVisibility: rundown.AudiencePublic,
		PlannedStart:       start, PlannedEnd: start.Add(time.Hour),
		TimingPolicy: rundown.TimingFixedEnd, MinimumDuration: 30 * time.Minute,
		StartBoundary: rundown.BoundarySoft, EndBoundary: rundown.BoundarySoft,
		Lanes:     []rundown.TargetRef{{Ref: "main-lane"}},
		Locations: []rundown.TargetRef{{Ref: "main"}},
	}
	if sessionType == rundown.SessionCompetition {
		session.SubmissionDeadline = start.Add(-time.Hour)
	}
	set(&session, "D")
	created, err := commands.EditDraft(t.Context(), actor, rundown.EditDraftInput{
		EventID: eventID, CommandID: "create-fact-session",
		Locations: []rundown.LocationDraftInput{{Ref: "main", Name: "Main Hall"}},
		Lanes:     []rundown.LaneDraftInput{{Ref: "main-lane", Name: "Main Lane", Location: rundown.TargetRef{Ref: "main"}}},
		Sessions:  []rundown.SessionDraftInput{session},
	})
	if err != nil {
		t.Fatalf("create the Session: %v", err)
	}
	sessionID := 0
	for _, change := range created.Changes {
		if change.TargetType == "Session" {
			sessionID = change.TargetID
		}
	}
	value := func(sessions []rundown.CrewSession) string {
		for _, found := range sessions {
			if found.ID == sessionID {
				return read(found)
			}
		}
		return ""
	}
	harness := &discardHarness{
		t: t, commands: commands, queries: queries, actor: actor, eventID: eventID, dataDir: dataDir,
		targetType: "Session", targetID: sessionID, factKey: factKey,
		update: func(label string) rundown.EditDraftInput {
			edit := rundown.SessionDraftInput{ID: sessionID, UpdateFields: []string{factKey}}
			set(&edit, label)
			return rundown.EditDraftInput{Sessions: []rundown.SessionDraftInput{edit}}
		},
		encode:    encode,
		draft:     func(draft rundown.DraftRundown) string { return value(draft.Sessions) },
		published: func(crew rundown.CrewRundown) string { return value(crew.Sessions) },
	}
	harness.publish()
	harness.check("Publish D", "D", "D")
	return harness
}

// TestHistoryRestoresEveryCreationFact pins that Revert and Discard of a
// change to a fact that only the Published creation sets restore that
// value, for each fact that creationValue once missed.
func TestHistoryRestoresEveryCreationFact(t *testing.T) {
	deadlines := map[string]time.Time{
		"D": time.Date(2026, 8, 20, 8, 0, 0, 0, time.UTC),
		"E": time.Date(2026, 8, 19, 8, 0, 0, 0, time.UTC),
	}
	deadlineLabel := func(value time.Time) string {
		for label, deadline := range deadlines {
			if deadline.Equal(value) {
				return label
			}
		}
		return value.String()
	}
	encodeDeadline := func(label string) string {
		return strconv.Quote(deadlines[label].Format(time.RFC3339Nano))
	}
	dispositions := map[string]rundown.EntryDisposition{"D": rundown.EntryIncluded, "E": rundown.EntryPending}
	for name, harness := range map[string]func(*testing.T) *discardHarness{
		"submission_deadline": func(t *testing.T) *discardHarness {
			t.Helper()
			return newSessionFactHarness(t, rundown.SessionCompetition, "submission_deadline",
				func(session *rundown.SessionDraftInput, label string) { session.SubmissionDeadline = deadlines[label] },
				func(session rundown.CrewSession) string { return deadlineLabel(session.SubmissionDeadline) },
				encodeDeadline)
		},
		"upload_deadline": func(t *testing.T) *discardHarness {
			t.Helper()
			return newSessionFactHarness(t, rundown.SessionPresentation, "upload_deadline",
				func(session *rundown.SessionDraftInput, label string) { session.UploadDeadline = deadlines[label] },
				func(session rundown.CrewSession) string { return deadlineLabel(session.UploadDeadline) },
				encodeDeadline)
		},
		"entry_default_disposition": func(t *testing.T) *discardHarness {
			t.Helper()
			return newSessionFactHarness(t, rundown.SessionCompetition, "entry_default_disposition",
				func(session *rundown.SessionDraftInput, label string) { session.EntryDefault = dispositions[label] },
				func(session rundown.CrewSession) string {
					for label, disposition := range dispositions {
						if disposition == session.EntryDefault {
							return label
						}
					}
					return string(session.EntryDefault)
				},
				func(label string) string { return strconv.Quote(string(dispositions[label])) })
		},
	} {
		t.Run(name, func(t *testing.T) {
			fact := harness(t)
			fact.revert(fact.set("E"))
			fact.check("Revert E", "D", "D")
			fact.discard(fact.set("E"))
			fact.check("Discard E", "D", "D")
		})
	}
}

// TestHistoryRestoresAnUnsetCreationFact pins that Revert and Discard
// restore a fact that the creation left unset, as a Draft edit does.
func TestHistoryRestoresAnUnsetCreationFact(t *testing.T) {
	deadline := time.Date(2026, 8, 19, 8, 0, 0, 0, time.UTC)
	for name, harness := range map[string]func(*testing.T) *discardHarness{
		"upload_deadline": func(t *testing.T) *discardHarness {
			t.Helper()
			return newSessionFactHarness(t, rundown.SessionPresentation, "upload_deadline",
				func(session *rundown.SessionDraftInput, label string) {
					if label == "E" {
						session.UploadDeadline = deadline
					}
				},
				func(session rundown.CrewSession) string {
					if session.UploadDeadline.IsZero() {
						return "D"
					}
					return "E"
				},
				func(label string) string {
					if label == "E" {
						return strconv.Quote(deadline.Format(time.RFC3339Nano))
					}
					return strconv.Quote(time.Time{}.Format(time.RFC3339Nano))
				})
		},
		"entry_default_disposition": func(t *testing.T) *discardHarness {
			t.Helper()
			return newSessionFactHarness(t, rundown.SessionCompetition, "entry_default_disposition",
				func(session *rundown.SessionDraftInput, label string) {
					if label == "E" {
						session.EntryDefault = rundown.EntryPending
					}
				},
				func(session rundown.CrewSession) string {
					if session.EntryDefault == "" {
						return "D"
					}
					return "E"
				},
				func(label string) string {
					if label == "E" {
						return strconv.Quote(string(rundown.EntryPending))
					}
					return `""`
				})
		},
	} {
		t.Run(name, func(t *testing.T) {
			fact := harness(t)
			fact.revert(fact.set("E"))
			fact.check("Revert E", "D", "D")
			fact.publish()
			fact.check("Publish after Revert E", "D", "D")
			fact.discard(fact.set("E"))
			fact.check("Discard E", "D", "D")
		})
	}
}
