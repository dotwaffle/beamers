package store

import (
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func evidence(after string) string {
	return `{"before":null,"after":` + after + `}`
}

func timeValue(value time.Time) string {
	return strconv.Quote(value.Format(time.RFC3339))
}

// publishedFacts is a valid Published Session on Lane 1 at Location 4,
// from 08:00 to 09:00 with a minimum duration of 30 minutes.
func publishedFacts() *sessionFacts {
	facts := sessionFactsOfCreation(validSessionCreate())
	facts.plannedStart, facts.plannedEnd = ruleStart.Add(-2*time.Hour), ruleStart.Add(-time.Hour)
	facts.laneIDs, facts.locationIDs = []int{1}, []int{4}
	return &facts
}

func checkState(changes ...PendingDraftChange) PublishState {
	return PublishState{
		Changes:       changes,
		LiveTargetIDs: map[string][]int{},
		sessions: map[int]publishSessionBaseline{
			7: {title: "Seven", published: publishedFacts()},
			8: {title: "Eight", published: publishedFacts()},
		},
		entities: publishEntities{
			names: map[publishTarget]string{
				{draftTargetLane, 1}: "One", {draftTargetLane, 2}: "Two", {draftTargetLane, 3}: "Three",
			},
			available: map[publishTarget]bool{
				{draftTargetLane, 1}: true, {draftTargetLane, 2}: true, {draftTargetLocation, 4}: true,
			},
		},
	}
}

func sessionUpdate(id, sessionID, revision int, factKey, after string) PendingDraftChange {
	return PendingDraftChange{
		ID: id, Kind: "UpdateSession", TargetType: draftTargetSession, TargetID: sessionID,
		FactKey: factKey, PayloadJSON: evidence(after), Status: "Effective", DraftRevision: revision,
	}
}

func onlyFailure(t *testing.T, state PublishState, selected ...int) string {
	t.Helper()
	failures, err := state.SessionFailures(selected, true)
	if err != nil {
		t.Fatalf("check the Publish of %v: %v", selected, err)
	}
	if len(failures) != 1 {
		t.Fatalf("failures of %v = %q, want one", selected, failures)
	}
	return failures[0]
}

// TestPublishFixSearchFindsTheSmallestSelection pins the fix text: each
// change that fixes the rule alone, else every candidate together, else
// an edit of the Draft.
func TestPublishFixSearchFindsTheSmallestSelection(t *testing.T) {
	t.Parallel()
	start := ruleStart.Add(-2 * time.Hour)
	t.Run("only together", func(t *testing.T) {
		t.Parallel()
		state := checkState(
			sessionUpdate(1, 7, 1, "minimum_duration", "14400"),
			sessionUpdate(2, 7, 2, "planned_start", timeValue(start.Add(-2*time.Hour))),
			sessionUpdate(3, 7, 3, "planned_end", timeValue(start.Add(3*time.Hour))),
		)
		failure := onlyFailure(t, state, 1)
		want := `Session "Seven": minimum_duration must fit within Planned Time. Also select together: planned_start (change 2) + planned_end (change 3).`
		if failure != want {
			t.Errorf("failure = %q, want %q", failure, want)
		}
	})
	t.Run("no Effective change fixes it", func(t *testing.T) {
		t.Parallel()
		state := checkState(sessionUpdate(1, 7, 1, "minimum_duration", "14400"))
		if failure := onlyFailure(t, state, 1); !strings.HasSuffix(failure, "Edit the Draft first: no other Draft change fixes this.") {
			t.Errorf("failure = %q, want the edit advice", failure)
		}
	})
	t.Run("a candidate of a Live Session is left out", func(t *testing.T) {
		t.Parallel()
		state := checkState(
			sessionUpdate(1, 7, 1, "minimum_duration", "7200"),
			sessionUpdate(2, 7, 2, "planned_end", timeValue(start.Add(3*time.Hour))),
		)
		state.LiveTargetIDs[draftTargetSession] = []int{7}
		if failure := onlyFailure(t, state, 1); !strings.Contains(failure, "Edit the Draft first") {
			t.Errorf("failure = %q, want no fix through a Live Session", failure)
		}
	})
	t.Run("a candidate whose closure reaches a Conflicted change is left out", func(t *testing.T) {
		t.Parallel()
		end := sessionUpdate(2, 7, 2, "planned_end", timeValue(start.Add(3*time.Hour)))
		end.Dependencies = []int{3}
		conflicted := sessionUpdate(3, 7, 2, "title", `"Corrected"`)
		conflicted.Status = "Conflicted"
		state := checkState(sessionUpdate(1, 7, 1, "minimum_duration", "7200"), end, conflicted)
		if failure := onlyFailure(t, state, 1); !strings.Contains(failure, "Edit the Draft first") {
			t.Errorf("failure = %q, want no fix through a Conflicted change", failure)
		}
	})
	t.Run("an unrelated failure does not block the fix", func(t *testing.T) {
		t.Parallel()
		// Session Eight uses Lane Three, whose creation depends on a
		// Conflicted change, so only an edit fixes Eight. Session Seven
		// loses its Lane, and adding Lane Two fixes it.
		laneCreation := PendingDraftChange{
			ID: 4, Kind: "CreateLane", TargetType: draftTargetLane, TargetID: 3, FactKey: draftFactEntity,
			PayloadJSON: evidence(`{"Name":"Three","Location":{"ID":4}}`), Status: "Effective", DraftRevision: 1,
			Dependencies: []int{5},
		}
		conflicted := sessionUpdate(5, 8, 1, "title", `"Corrected"`)
		conflicted.Status = "Conflicted"
		state := checkState(
			sessionUpdate(1, 7, 2, "lanes:1", "false"),
			sessionUpdate(2, 7, 2, "lanes:2", "true"),
			sessionUpdate(3, 8, 2, "lanes:3", "true"),
			laneCreation, conflicted,
		)
		failures, err := state.SessionFailures([]int{1, 3}, true)
		if err != nil {
			t.Fatalf("check the Publish: %v", err)
		}
		want := `Session "Seven": lanes must include at least one Lane. Also select one of: Lane "Two" added (change 2).`
		if !slices.Contains(failures, want) {
			t.Errorf("failures = %q, want %q", failures, want)
		}
	})
}

// TestPublishCheckAppliesChangesInDraftRevisionOrder pins that the check
// applies the changes of one Session in Draft revision order, as the
// writers do. A legacy empty Location list recorded after a Location
// addition leaves no Location.
func TestPublishCheckAppliesChangesInDraftRevisionOrder(t *testing.T) {
	t.Parallel()
	state := checkState(
		sessionUpdate(1, 7, 3, "locations", "[]"),
		sessionUpdate(2, 7, 2, "locations:5", "true"),
	)
	state.entities.available[publishTarget{draftTargetLocation, 5}] = true
	if failure := onlyFailure(t, state, 1, 2); !strings.Contains(failure, "locations must include at least one Location") {
		t.Errorf("failure = %q, want the Location rule", failure)
	}
	if order := comparePublishOrder(publishOrderKey{"UpdateSession", 2, 9}, publishOrderKey{"CreateLane", 5, 1}); order <= 0 {
		t.Errorf("an update orders before a creation")
	}
}

// TestPublishedSessionFactsBuildsTheVersion pins the builder that the
// check and the writers share: a creation sets every fact, and each
// change then sets its own.
func TestPublishedSessionFactsBuildsTheVersion(t *testing.T) {
	t.Parallel()
	creation := validSessionCreate()
	encoded := `{"Title":"Talk","Type":"Break","AudienceVisibility":"Public","PlannedStart":` + timeValue(creation.PlannedStart) +
		`,"PlannedEnd":` + timeValue(creation.PlannedEnd) + `,"TimingPolicy":"FixedEnd","MinimumDurationSeconds":1800,` +
		`"StartBoundary":"Soft","EndBoundary":"Soft","Lanes":[{"ID":1}],"Locations":[{"ID":4}]}`
	facts, err := publishedSessionFacts(*publishedFacts(), []sessionChange{
		{draftFactEntity, evidence(encoded)},
		{"title", evidence(`"Renamed"`)},
		{"lanes", evidence(`[2]`)},
		{"lanes:3", evidence(`true`)},
	})
	if err != nil {
		t.Fatalf("build the Session version: %v", err)
	}
	if facts.title != "Renamed" || !facts.plannedStart.Equal(creation.PlannedStart) ||
		!slices.Equal(facts.laneIDs, []int{2, 3}) || !slices.Equal(facts.locationIDs, []int{4}) {
		t.Errorf("Session version = %+v, want the creation with each change", facts)
	}
	if _, err = publishedSessionFacts(sessionFacts{}, []sessionChange{{"unknown", evidence(`1`)}}); err == nil {
		t.Error("a change of an unknown fact built a version")
	}
}

// TestPublishFixSearchRefusesAFixThatBreaksAnotherRule pins that a
// candidate that makes the rule hold but breaks another rule is not a
// fix. An end before the start hides the minimum duration comparison.
func TestPublishFixSearchRefusesAFixThatBreaksAnotherRule(t *testing.T) {
	t.Parallel()
	start := ruleStart.Add(-2 * time.Hour)
	state := checkState(
		sessionUpdate(1, 7, 1, "minimum_duration", "7200"),
		sessionUpdate(2, 7, 2, "planned_end", timeValue(start.Add(-time.Hour))),
		sessionUpdate(3, 7, 3, "planned_start", timeValue(start.Add(-2*time.Hour))),
	)
	failure := onlyFailure(t, state, 1)
	if !strings.HasSuffix(failure, "Also select one of: planned_start (change 3).") {
		t.Errorf("failure = %q, want only the start as a fix", failure)
	}
}

// TestPublishFixSearchAddsCreationsRecursively pins that the fix search
// adds the creation of each entity that a candidate newly uses, and then
// the creation of each entity that those creations use: here a Lane
// without a Published version, and then its Location, which the Lane
// creation names by ID with no recorded dependency.
func TestPublishFixSearchAddsCreationsRecursively(t *testing.T) {
	t.Parallel()
	laneCreation := PendingDraftChange{
		ID: 3, Kind: "CreateLane", TargetType: draftTargetLane, TargetID: 3, FactKey: draftFactEntity,
		PayloadJSON: evidence(`{"Name":"Three","Location":{"ID":5}}`), Status: "Effective", DraftRevision: 1,
	}
	locationCreation := PendingDraftChange{
		ID: 4, Kind: "CreateLocation", TargetType: draftTargetLocation, TargetID: 5, FactKey: draftFactEntity,
		PayloadJSON: evidence(`{"Name":"Five"}`), Status: "Effective", DraftRevision: 1,
	}
	state := checkState(
		sessionUpdate(1, 7, 2, "lanes:1", "false"),
		sessionUpdate(2, 7, 2, "lanes:3", "true"),
		laneCreation, locationCreation,
	)
	state.entities.names[publishTarget{draftTargetLocation, 5}] = "Five"
	failure := onlyFailure(t, state, 1)
	want := `Also select together: Lane "Three" added (change 2) + creation of Lane "Three" (change 3) + creation of Location "Five" (change 4).`
	if !strings.HasSuffix(failure, want) {
		t.Errorf("failure = %q, want the suffix %q", failure, want)
	}
}

// TestPublishFixSearchLeavesOutAMemberRemovalForARule pins that a
// removal of a member is not a candidate for a membership rule. It cannot
// make the rule hold, and with a later repair it gave a second, larger
// fix.
func TestPublishFixSearchLeavesOutAMemberRemovalForARule(t *testing.T) {
	t.Parallel()
	state := checkState(
		sessionUpdate(1, 7, 1, "lanes:1", "false"),
		sessionUpdate(2, 7, 2, "lanes:2", "true"),
		sessionUpdate(3, 7, 3, "lanes:3", "false"),
	)
	failure := onlyFailure(t, state, 1)
	if want := `Session "Seven": lanes must include at least one Lane. Also select one of: Lane "Two" added (change 2).`; failure != want {
		t.Errorf("failure = %q, want %q", failure, want)
	}
}

// TestPublishFixSearchChecksEveryVersionThatAFixWrites pins the versions
// that a fix must leave without a failure: the Lanes that the Session
// uses, and each other version that the fix changes.
func TestPublishFixSearchChecksEveryVersionThatAFixWrites(t *testing.T) {
	t.Parallel()
	start := ruleStart.Add(-2 * time.Hour)
	t.Run("a Lane that the Session uses", func(t *testing.T) {
		t.Parallel()
		// Lane Three moves to Location Five, which has no Published
		// version, and Session Seven gets Lane Three and a minimum
		// duration that only the end fixes.
		state := checkState(
			sessionUpdate(1, 7, 1, "minimum_duration", "7200"),
			sessionUpdate(2, 7, 2, "planned_end", timeValue(start.Add(3*time.Hour))),
			sessionUpdate(3, 7, 2, "lanes:3", "true"),
			PendingDraftChange{
				ID: 4, Kind: "UpdateLane", TargetType: draftTargetLane, TargetID: 3, FactKey: draftFactLocation,
				PayloadJSON: evidence(`5`), Status: "Effective", DraftRevision: 1,
			},
			PendingDraftChange{
				ID: 5, Kind: "CreateLocation", TargetType: draftTargetLocation, TargetID: 5, FactKey: draftFactEntity,
				PayloadJSON: evidence(`{"Name":"Five"}`), Status: "Effective", DraftRevision: 1,
			},
		)
		state.entities.available[publishTarget{draftTargetLane, 3}] = true
		failures, err := state.SessionFailures([]int{1, 3, 4}, true)
		if err != nil {
			t.Fatalf("check the Publish: %v", err)
		}
		want := `Session "Seven": minimum_duration must fit within Planned Time. Also select together: planned_end (change 2) + creation of Location 5 (change 5).`
		if !slices.Contains(failures, want) {
			t.Errorf("failures = %q, want %q", failures, want)
		}
	})
	t.Run("another Session that the fix changes", func(t *testing.T) {
		t.Parallel()
		// The end of Seven depends on a minimum duration of Eight that
		// Eight cannot hold.
		end := sessionUpdate(2, 7, 2, "planned_end", timeValue(start.Add(3*time.Hour)))
		end.Dependencies = []int{3}
		state := checkState(
			sessionUpdate(1, 7, 1, "minimum_duration", "7200"),
			end,
			sessionUpdate(3, 8, 1, "minimum_duration", "14400"),
		)
		if failure := onlyFailure(t, state, 1); !strings.HasSuffix(failure, "Edit the Draft first: no other Draft change fixes this.") {
			t.Errorf("failure = %q, want no fix that breaks Session Eight", failure)
		}
	})
}

// TestPublishCheckWithoutExplainSkipsTheFixSearch pins that a check
// without explain, as a Publish runs it, names each failure without a
// fix.
func TestPublishCheckWithoutExplainSkipsTheFixSearch(t *testing.T) {
	t.Parallel()
	state := checkState(
		sessionUpdate(1, 7, 1, "lanes:1", "false"),
		sessionUpdate(2, 7, 2, "lanes:2", "true"),
	)
	failures, err := state.SessionFailures([]int{1}, false)
	if want := `Session "Seven": lanes must include at least one Lane.`; err != nil || !slices.Equal(failures, []string{want}) {
		t.Errorf("failures = %q, %v, want %q", failures, err, want)
	}
}
