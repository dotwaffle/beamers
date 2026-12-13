package rundown_test

import (
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/rundown"
	"github.com/dotwaffle/beamers/internal/store/storetest"
)

// editDraft runs one Draft edit at the current revision and returns its
// changes.
func (harness *discardHarness) editDraft(input rundown.EditDraftInput) []rundown.DraftChange {
	harness.t.Helper()
	input.EventID, input.ExpectedDraftRevision = harness.eventID, harness.revision()
	input.CommandID = harness.commandID("edit")
	edited, err := harness.commands.EditDraft(harness.t.Context(), harness.actor, input)
	if err != nil {
		harness.t.Fatalf("edit the Draft: %v", err)
	}
	return edited.Changes
}

// changeOf returns the ID of the change of the target and fact.
func changeOf(t *testing.T, changes []rundown.DraftChange, targetType, factKey string) (int, int) {
	t.Helper()
	for _, change := range changes {
		if change.TargetType == targetType && change.FactKey == factKey {
			return change.ID, change.TargetID
		}
	}
	t.Fatalf("no %s %s change in %+v", targetType, factKey, changes)
	return 0, 0
}

// failure returns the one failure of the preview of the selection.
func (harness *discardHarness) failure(changeIDs ...int) string {
	harness.t.Helper()
	failures := harness.preview(changeIDs...).ValidationFailures
	if len(failures) != 1 {
		harness.t.Fatalf("Publish preview failures of %v = %q, want one", changeIDs, failures)
	}
	return failures[0]
}

var suggestedChange = regexp.MustCompile(`\(change (\d+)\)`)

// suggested returns the change IDs that the fix text of a failure names.
func suggested(t *testing.T, failure string) []int {
	t.Helper()
	var ids []int
	for _, match := range suggestedChange.FindAllStringSubmatch(failure, -1) {
		id, err := strconv.Atoi(match[1])
		if err != nil {
			t.Fatalf("parse suggested change in %q: %v", failure, err)
		}
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		t.Fatalf("failure %q suggests no change", failure)
	}
	return ids
}

// requireFix asserts that the failure contains each text, and that the
// selection with the changes it suggests publishes.
func (harness *discardHarness) requireFix(changeIDs []int, texts ...string) {
	harness.t.Helper()
	failure := harness.failure(changeIDs...)
	for _, text := range texts {
		if !strings.Contains(failure, text) {
			harness.t.Errorf("Publish preview failure %q does not contain %q", failure, text)
		}
	}
	harness.publishSelection(append(slices.Clone(changeIDs), suggested(harness.t, failure)...)...)
}

// laneWithLocation creates a Lane in a new Location of its own.
func laneWithLocation(ref, name string) rundown.EditDraftInput {
	return rundown.EditDraftInput{
		Locations: []rundown.LocationDraftInput{{Ref: "hall-" + ref, Name: "Hall " + ref}},
		Lanes:     []rundown.LaneDraftInput{{Ref: ref, Name: name, Location: rundown.TargetRef{Ref: "hall-" + ref}}},
	}
}

func (harness *discardHarness) database() string {
	return filepath.Join(harness.dataDir, "beamers.db")
}

// TestPublishChecksTheIssueCases pins the three cases of the issue: a
// partial Publish of Planned Time, a Lane that has no Published version,
// and a message that names only the changes that fix the rule.
func TestPublishChecksTheIssueCases(t *testing.T) {
	t.Run("publish only the start of a moved Session", func(t *testing.T) {
		harness := newSessionTypeHarness(t)
		changes := harness.editDraft(rundown.EditDraftInput{Sessions: []rundown.SessionDraftInput{{
			ID: harness.targetID, PlannedStart: factStart.Add(4 * time.Hour), PlannedEnd: factStart.Add(5 * time.Hour),
			UpdateFields: []string{"planned_start", "planned_end"},
		}}})
		start, _ := changeOf(t, changes, "Session", "planned_start")
		end, _ := changeOf(t, changes, "Session", "planned_end")
		harness.requireFix([]int{start},
			`Session "Fact Session": planned_end must be after planned_start.`,
			"Also select one of: planned_end (change "+strconv.Itoa(end)+").")
	})
	t.Run("publish only the end below the minimum duration", func(t *testing.T) {
		harness := newSessionTypeHarness(t)
		changes := harness.editDraft(rundown.EditDraftInput{Sessions: []rundown.SessionDraftInput{{
			ID: harness.targetID, PlannedEnd: factStart.Add(20 * time.Minute), MinimumDuration: 10 * time.Minute,
			UpdateFields: []string{"planned_end", "minimum_duration"},
		}}})
		end, _ := changeOf(t, changes, "Session", "planned_end")
		harness.requireFix([]int{end}, "minimum_duration must fit within Planned Time", "Also select one of: minimum_duration")
	})
	t.Run("move the Session to a Lane without a Published version", func(t *testing.T) {
		harness := newSessionTypeHarness(t)
		session := harness.draftSession()
		created := harness.editDraft(laneWithLocation("b", "Lane B"))
		hall, _ := changeOf(t, created, "Location", "entity")
		creation, laneB := changeOf(t, created, "Lane", "entity")
		moved := harness.editDraft(rundown.EditDraftInput{Sessions: []rundown.SessionDraftInput{{
			ID: harness.targetID, AddLanes: []rundown.TargetRef{{ID: laneB}}, RemoveLanes: []rundown.TargetRef{{ID: session.LaneIDs[0]}},
			UpdateFields: []string{"add_lanes", "remove_lanes"},
		}}})
		added, _ := changeOf(t, moved, "Session", "lanes:"+strconv.Itoa(laneB))
		removed, _ := changeOf(t, moved, "Session", "lanes:"+strconv.Itoa(session.LaneIDs[0]))
		harness.requireFix([]int{added, removed},
			`Lane "Lane B" would not be available after this Publish`,
			`Also select together: creation of Location "Hall b" (change `+strconv.Itoa(hall)+
				`) + creation of Lane "Lane B" (change `+strconv.Itoa(creation)+").")
	})
	t.Run("publish a type change without its deadline", func(t *testing.T) {
		harness := newSessionTypeHarness(t)
		changes := harness.editDraft(rundown.EditDraftInput{Sessions: []rundown.SessionDraftInput{{
			ID: harness.targetID, Type: rundown.SessionCompetition,
			SubmissionDeadline: factStart.Add(-time.Hour), EntryDefault: "Pending",
			UpdateFields: []string{"type", "submission_deadline", "entry_default_disposition"},
		}}})
		typeChange, _ := changeOf(t, changes, "Session", "type")
		failure := harness.failure(typeChange)
		if strings.Contains(failure, "entry_default_disposition") {
			t.Errorf("failure %q names the optional Entry default", failure)
		}
		harness.requireFix([]int{typeChange}, "submission_deadline is required for a Competition", "one of: submission_deadline")
	})
	t.Run("either of two Lane additions fixes the removal", func(t *testing.T) {
		harness := newSessionTypeHarness(t)
		session := harness.draftSession()
		_, laneB := changeOf(t, harness.editDraft(laneWithLocation("b", "Lane B")), "Lane", "entity")
		_, laneC := changeOf(t, harness.editDraft(laneWithLocation("c", "Lane C")), "Lane", "entity")
		harness.publish()
		addB := harness.editDraft(rundown.EditDraftInput{Sessions: []rundown.SessionDraftInput{{
			ID: harness.targetID, AddLanes: []rundown.TargetRef{{ID: laneB}}, UpdateFields: []string{"add_lanes"},
		}}})
		addC := harness.editDraft(rundown.EditDraftInput{Sessions: []rundown.SessionDraftInput{{
			ID: harness.targetID, AddLanes: []rundown.TargetRef{{ID: laneC}}, UpdateFields: []string{"add_lanes"},
		}}})
		removal := harness.editDraft(rundown.EditDraftInput{Sessions: []rundown.SessionDraftInput{{
			ID: harness.targetID, RemoveLanes: []rundown.TargetRef{{ID: session.LaneIDs[0]}}, UpdateFields: []string{"remove_lanes"},
		}}})
		failure := harness.failure(removal[0].ID)
		want := `Also select one of: Lane "Lane B" added (change ` + strconv.Itoa(addB[0].ID) +
			`); Lane "Lane C" added (change ` + strconv.Itoa(addC[0].ID) + `).`
		if !strings.Contains(failure, want) {
			t.Errorf("failure %q, want %q", failure, want)
		}
		harness.publishSelection(removal[0].ID, addC[0].ID)
	})
}

// TestPublishChecksEverySessionVersionItWrites pins that a Publish checks
// each Session version that it writes, with the effective Published facts,
// whatever facts the selection changes, and each entity that the version
// uses.
func TestPublishChecksEverySessionVersionItWrites(t *testing.T) {
	t.Run("a descriptive change on a broken Published Session", func(t *testing.T) {
		harness := newSessionTypeHarness(t)
		if err := storetest.SetLatestPublishedSessionFact(t.Context(), harness.database(), harness.targetID,
			"minimum_duration_seconds", 7200); err != nil {
			t.Fatalf("break the Published Session: %v", err)
		}
		changes := harness.editDraft(rundown.EditDraftInput{Sessions: []rundown.SessionDraftInput{{
			ID: harness.targetID, Title: "Renamed", UpdateFields: []string{"title"},
		}}})
		failure := harness.failure(changes[0].ID)
		if !strings.Contains(failure, "minimum_duration must fit within Planned Time") ||
			!strings.Contains(failure, "Edit the Draft first") {
			t.Errorf("failure %q, want the minimum duration refusal with no fix", failure)
		}
	})
	t.Run("a legacy Location list without a Location", func(t *testing.T) {
		harness := newSessionTypeHarness(t)
		changes := harness.editDraft(rundown.EditDraftInput{Sessions: []rundown.SessionDraftInput{{
			ID: harness.targetID, Title: "Renamed", UpdateFields: []string{"title"},
		}}})
		if err := storetest.SetDraftChangeFact(t.Context(), harness.database(), changes[0].ID,
			"locations", "[]", harness.revision()); err != nil {
			t.Fatalf("seed a legacy Location list: %v", err)
		}
		failure := harness.failure(changes[0].ID)
		if !strings.Contains(failure, "locations must include at least one Location") {
			t.Errorf("failure %q, want the Location rule", failure)
		}
	})
	t.Run("a legacy Track list with a Track without a Published version", func(t *testing.T) {
		harness := newSessionTypeHarness(t)
		created := harness.editDraft(rundown.EditDraftInput{Tracks: []rundown.TrackDraftInput{{Ref: "t", Name: "Track T"}}})
		creation, trackID := changeOf(t, created, "Track", "entity")
		changes := harness.editDraft(rundown.EditDraftInput{Sessions: []rundown.SessionDraftInput{{
			ID: harness.targetID, Title: "Renamed", UpdateFields: []string{"title"},
		}}})
		if err := storetest.SetDraftChangeFact(t.Context(), harness.database(), changes[0].ID,
			"tracks", "["+strconv.Itoa(trackID)+"]", harness.revision()); err != nil {
			t.Fatalf("seed a legacy Track list: %v", err)
		}
		harness.requireFix([]int{changes[0].ID},
			`Track "Track T" would not be available after this Publish`,
			"creation of Track \"Track T\" (change "+strconv.Itoa(creation)+")")
	})
	t.Run("a Lane moved to a Location without a Published version", func(t *testing.T) {
		harness := newSessionTypeHarness(t)
		lane := harness.draftSession().LaneIDs[0]
		changes := harness.editDraft(rundown.EditDraftInput{
			Locations: []rundown.LocationDraftInput{{Ref: "side", Name: "Side Hall"}},
		})
		creation, side := changeOf(t, changes, "Location", "entity")
		moved := harness.editDraft(rundown.EditDraftInput{Lanes: []rundown.LaneDraftInput{{
			ID: lane, Location: rundown.TargetRef{ID: side}, UpdateFields: []string{"location"},
		}}})
		harness.requireFix([]int{moved[0].ID},
			`Lane "Main Lane": Location "Side Hall" would not be available after this Publish`,
			`creation of Location "Side Hall" (change `+strconv.Itoa(creation)+")")
	})
	t.Run("a Session on a retired Lane", func(t *testing.T) {
		harness := newSessionTypeHarness(t)
		lane := harness.draftSession().LaneIDs[0]
		if err := storetest.RetireLatestPublishedVersion(t.Context(), harness.database(), "Lane", lane); err != nil {
			t.Fatalf("retire the Lane: %v", err)
		}
		changes := harness.editDraft(rundown.EditDraftInput{Sessions: []rundown.SessionDraftInput{{
			ID: harness.targetID, Title: "Renamed", UpdateFields: []string{"title"},
		}}})
		failure := harness.failure(changes[0].ID)
		if !strings.Contains(failure, `Lane "Main Lane" would not be available after this Publish`) {
			t.Errorf("failure %q, want the retired Lane", failure)
		}
	})
	t.Run("replace the Lane with one that has no Published version", func(t *testing.T) {
		harness := newSessionTypeHarness(t)
		session := harness.draftSession()
		created := harness.editDraft(laneWithLocation("b", "Lane B"))
		hall, _ := changeOf(t, created, "Location", "entity")
		creation, laneB := changeOf(t, created, "Lane", "entity")
		added := harness.editDraft(rundown.EditDraftInput{Sessions: []rundown.SessionDraftInput{{
			ID: harness.targetID, AddLanes: []rundown.TargetRef{{ID: laneB}}, UpdateFields: []string{"add_lanes"},
		}}})
		removal := harness.editDraft(rundown.EditDraftInput{Sessions: []rundown.SessionDraftInput{{
			ID: harness.targetID, RemoveLanes: []rundown.TargetRef{{ID: session.LaneIDs[0]}}, UpdateFields: []string{"remove_lanes"},
		}}})
		harness.requireFix([]int{removal[0].ID},
			`Also select together: creation of Location "Hall b" (change `+strconv.Itoa(hall)+
				`) + creation of Lane "Lane B" (change `+strconv.Itoa(creation)+
				`) + Lane "Lane B" added (change `+strconv.Itoa(added[0].ID)+").")
	})
	t.Run("a valid partial Publish", func(t *testing.T) {
		harness := newSessionTypeHarness(t)
		changes := harness.editDraft(rundown.EditDraftInput{Sessions: []rundown.SessionDraftInput{{
			ID: harness.targetID, Title: "Renamed", PlannedEnd: factStart.Add(2 * time.Hour),
			UpdateFields: []string{"title", "planned_end"},
		}}})
		title, _ := changeOf(t, changes, "Session", "title")
		harness.publishSelection(title)
		if session, _ := harness.publishedSession(harness.targetID); session.Title != "Renamed" ||
			!session.PlannedEnd.Equal(factStart.Add(time.Hour)) {
			t.Errorf("Published Session = %q %v, want the new title and the old end", session.Title, session.PlannedEnd)
		}
	})
}

// TestPublishAppliesChangesInDraftRevisionOrder pins that a Publish writes
// the changes of one Session in Draft revision order, not in ID order. A
// legacy Location list recorded after a Location removal keeps the
// Location.
func TestPublishAppliesChangesInDraftRevisionOrder(t *testing.T) {
	harness := newSessionTypeHarness(t)
	session := harness.draftSession()
	first := session.LocationIDs[0]
	created := harness.editDraft(rundown.EditDraftInput{
		Locations: []rundown.LocationDraftInput{{Ref: "side", Name: "Side Hall"}},
	})
	harness.publish()
	_, side := changeOf(t, created, "Location", "entity")
	list := harness.editDraft(rundown.EditDraftInput{Sessions: []rundown.SessionDraftInput{{
		ID: harness.targetID, AddLocations: []rundown.TargetRef{{ID: side}}, UpdateFields: []string{"add_locations"},
	}}})
	removal := harness.editDraft(rundown.EditDraftInput{Sessions: []rundown.SessionDraftInput{{
		ID: harness.targetID, RemoveLocations: []rundown.TargetRef{{ID: first}}, UpdateFields: []string{"remove_locations"},
	}}})
	// The list change has the lower ID but the higher Draft revision.
	both := "[" + strconv.Itoa(first) + "," + strconv.Itoa(side) + "]"
	if err := storetest.SetDraftChangeFact(t.Context(), harness.database(), list[0].ID,
		"locations", both, harness.revision()+1); err != nil {
		t.Fatalf("seed a later legacy Location list: %v", err)
	}
	harness.publishSelection(list[0].ID, removal[0].ID)
	published, _ := harness.publishedSession(harness.targetID)
	if got := slices.Sorted(slices.Values(published.LocationIDs)); !slices.Equal(got, []int{first, side}) {
		t.Errorf("Published Locations = %v, want %v from the later list", published.LocationIDs, []int{first, side})
	}
}

// TestPublishFixLeavesTheSessionWithoutAFailure pins that the advice of a
// Publish failure, submitted to Preview again, leaves no failure for the
// Session: a repair that exposes another rule of the Session adds its
// fix, and a repair adds the creation of every unavailable entity that
// the Session uses.
func TestPublishFixLeavesTheSessionWithoutAFailure(t *testing.T) {
	t.Run("the end exposes the minimum duration", func(t *testing.T) {
		harness := newSessionTypeHarness(t)
		harness.editDraft(rundown.EditDraftInput{Sessions: []rundown.SessionDraftInput{{
			ID: harness.targetID, MinimumDuration: time.Hour, UpdateFields: []string{"minimum_duration"},
		}}})
		harness.publish()
		lowered := harness.editDraft(rundown.EditDraftInput{Sessions: []rundown.SessionDraftInput{{
			ID: harness.targetID, MinimumDuration: 15 * time.Minute, UpdateFields: []string{"minimum_duration"},
		}}})
		extended := harness.editDraft(rundown.EditDraftInput{Sessions: []rundown.SessionDraftInput{{
			ID: harness.targetID, PlannedEnd: factStart.Add(4 * time.Hour), UpdateFields: []string{"planned_end"},
		}}})
		moved := harness.editDraft(rundown.EditDraftInput{Sessions: []rundown.SessionDraftInput{{
			ID: harness.targetID, PlannedStart: factStart.Add(210 * time.Minute), UpdateFields: []string{"planned_start"},
		}}})
		minimum, _ := changeOf(t, lowered, "Session", "minimum_duration")
		end, _ := changeOf(t, extended, "Session", "planned_end")
		start, _ := changeOf(t, moved, "Session", "planned_start")
		harness.requireFix([]int{start}, "planned_end must be after planned_start",
			"Also select together: minimum_duration (change "+strconv.Itoa(minimum)+") + planned_end (change "+strconv.Itoa(end)+").")
	})
	t.Run("two Tracks without a Published version", func(t *testing.T) {
		harness := newSessionTypeHarness(t)
		creations := map[int]int{}
		var additions []int
		for _, name := range []string{"A", "B"} {
			creation, trackID := changeOf(t, harness.editDraft(rundown.EditDraftInput{
				Tracks: []rundown.TrackDraftInput{{Ref: "track", Name: "Track " + name}},
			}), "Track", "entity")
			creations[trackID] = creation
		}
		for trackID := range creations {
			added, _ := changeOf(t, harness.editDraft(rundown.EditDraftInput{Sessions: []rundown.SessionDraftInput{{
				ID: harness.targetID, AddTracks: []rundown.TargetRef{{ID: trackID}}, UpdateFields: []string{"add_tracks"},
			}}}), "Session", "tracks:"+strconv.Itoa(trackID))
			additions = append(additions, added)
		}
		failures := harness.preview(additions...).ValidationFailures
		if len(failures) != 2 {
			t.Fatalf("Publish preview failures = %q, want one for each Track", failures)
		}
		for _, failure := range failures {
			fixed := append(slices.Clone(additions), suggested(t, failure)...)
			if after := harness.preview(fixed...).ValidationFailures; len(after) != 0 {
				t.Errorf("Preview with the advice of %q = %q, want no failure", failure, after)
			}
		}
		harness.publishSelection(append(slices.Clone(additions), suggested(t, failures[0])...)...)
	})
}

// TestPublishPreviewReportsALegacyLaneList pins that the Preview of a
// legacy whole Lane list names the Lane that the list adds.
func TestPublishPreviewReportsALegacyLaneList(t *testing.T) {
	harness := newSessionTypeHarness(t)
	created := harness.editDraft(laneWithLocation("b", "Lane B"))
	_, laneB := changeOf(t, created, "Lane", "entity")
	harness.publish()
	changes := harness.editDraft(rundown.EditDraftInput{Sessions: []rundown.SessionDraftInput{{
		ID: harness.targetID, Title: "Renamed", UpdateFields: []string{"title"},
	}}})
	if err := storetest.SetDraftChangeFact(t.Context(), harness.database(), changes[0].ID,
		"lanes", "["+strconv.Itoa(laneB)+"]", harness.revision()); err != nil {
		t.Fatalf("seed a legacy Lane list: %v", err)
	}
	preview := harness.preview(changes[0].ID)
	if want := "Lane #" + strconv.Itoa(laneB); !slices.Contains(preview.AffectedLanes, want) {
		t.Errorf("Publish Preview affected Lanes = %v, want %s", preview.AffectedLanes, want)
	}
}

// TestPublishPreviewCountsMembershipsInEitherRevisionOrder pins that the
// Preview names each Lane that the Publish writes, when a legacy whole
// Lane list and a Lane membership change have Draft revisions in the
// other order from their IDs. The Preview visits the changes in ID order,
// and the writers apply them in Draft revision order.
func TestPublishPreviewCountsMembershipsInEitherRevisionOrder(t *testing.T) {
	for _, test := range []struct {
		name string
		// lower and higher give the fact and value of the change with the
		// lower ID and of the change with the higher ID, with the letters
		// A, B and C for the IDs of the Lanes. The change with the lower
		// ID has the later Draft revision.
		lower, higher [2]string
		want          string
	}{
		{
			// Written: remove B, then the list [A,B]. B stays.
			name:  "a whole list before a removal in ID order",
			lower: [2]string{"lanes", "[A,B]"}, higher: [2]string{"lanes:B", "false"},
			want: "B",
		},
		{
			// Written: the list [A,B], then add C. C stays.
			name:  "an addition before a whole list in ID order",
			lower: [2]string{"lanes:C", "true"}, higher: [2]string{"lanes", "[A,B]"},
			want: "C",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			harness := newSessionTypeHarness(t)
			lanes := map[string]int{"A": harness.draftSession().LaneIDs[0]}
			for _, ref := range []string{"B", "C"} {
				_, lanes[ref] = changeOf(t, harness.editDraft(laneWithLocation(ref, "Lane "+ref)), "Lane", "entity")
			}
			harness.publish()
			replace := strings.NewReplacer(
				"A", strconv.Itoa(lanes["A"]), "B", strconv.Itoa(lanes["B"]), "C", strconv.Itoa(lanes["C"]),
			)
			changes := harness.editDraft(rundown.EditDraftInput{Sessions: []rundown.SessionDraftInput{{
				ID: harness.targetID, Title: "Renamed", Speaker: "Speaker",
				UpdateFields: []string{"title", "speaker"},
			}}})
			first, _ := changeOf(t, changes, "Session", "title")
			second, _ := changeOf(t, changes, "Session", "speaker")
			lower, higher := min(first, second), max(first, second)
			revision := harness.revision()
			for _, rewrite := range []struct {
				id       int
				fact     [2]string
				revision int
			}{{lower, test.lower, revision + 1}, {higher, test.higher, revision}} {
				if err := storetest.SetDraftChangeFact(t.Context(), harness.database(), rewrite.id,
					replace.Replace(rewrite.fact[0]), replace.Replace(rewrite.fact[1]), rewrite.revision); err != nil {
					t.Fatalf("seed change %d: %v", rewrite.id, err)
				}
			}
			preview := harness.preview(lower, higher)
			if want := "Lane #" + strconv.Itoa(lanes[test.want]); !slices.Contains(preview.AffectedLanes, want) {
				t.Errorf("Publish Preview affected Lanes = %v, want %s", preview.AffectedLanes, want)
			}
			if err := harness.confirm(preview); err != nil {
				t.Fatalf("publish the changes: %v", err)
			}
			if published, _ := harness.publishedSession(harness.targetID); !slices.Contains(published.LaneIDs, lanes[test.want]) {
				t.Errorf("Published Lanes = %v, want Lane %s that the Preview names", published.LaneIDs, test.want)
			}
		})
	}
}
