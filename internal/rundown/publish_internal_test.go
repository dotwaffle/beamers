package rundown

import (
	"slices"
	"sort"
	"testing"

	"github.com/dotwaffle/beamers/internal/command"
	"github.com/dotwaffle/beamers/internal/displayviews"
	"github.com/dotwaffle/beamers/internal/store"
)

func TestDraftReviewKeepsConflictedWorkVisible(t *testing.T) {
	preview, err := formPublishPreview(store.PublishState{
		DraftRevision: 4, PublishedRevision: 2,
		Changes: []store.PendingDraftChange{{
			ID: 7, Kind: "UpdateSession", TargetType: "Session", TargetID: 3,
			FactKey: "title", Status: "Conflicted",
			PayloadJSON: `{"before":"Published title","after":"Draft title"}`,
		}},
	}, nil, true)
	if err != nil {
		t.Fatalf("review conflicted Draft: %v", err)
	}
	if len(preview.ChangeIDs) != 0 || len(preview.Changes) != 1 ||
		preview.Changes[0].Status != "Conflicted" ||
		len(preview.ValidationFailures) != 1 ||
		preview.Changes[0].CurrentValueJSON != `"Draft title"` {
		t.Fatalf("conflicted Draft review = %+v", preview)
	}
}

func TestDraftReviewRejectsCorruptEvidence(t *testing.T) {
	_, err := formPublishPreview(store.PublishState{
		Changes: []store.PendingDraftChange{{
			ID: 8, TargetType: "Session", TargetID: 3,
			Status: "Effective", PayloadJSON: `{`,
		}},
	}, nil, true)
	if err == nil {
		t.Fatal("review corrupt Draft evidence succeeded")
	}
}

func TestPublishPreviewNamesAffectedLanesAndDisplays(t *testing.T) {
	preview := PublishPreview{
		ChangeIDs: []int{4},
		Changes: []DraftChange{{
			ID: 4, TargetType: "Session", TargetID: 9,
		}},
	}
	err := addTestImpact(&preview, store.CrewRundownState{
		Lanes: []store.PublishedLane{{ID: 2, Name: "Main", LocationID: 3}},
		Sessions: []store.PublishedSession{{
			ID: 9, LaneIDs: []int{2}, LocationIDs: []int{3},
		}},
	}, []store.PublishImpactDisplay{{
		ID: 5, Name: "Stage Left", LocationID: 3,
	}})
	if err != nil {
		t.Fatalf("form Publish impact: %v", err)
	}
	if len(preview.AffectedLanes) != 1 || preview.AffectedLanes[0] != "Lane #2" ||
		len(preview.AffectedDisplays) != 1 || preview.AffectedDisplays[0] != "Display #5 Stage Left" {
		t.Fatalf("Publish impact = %+v", preview)
	}
}

func TestPublishImpactIgnoresUnselectedDraftPlacement(t *testing.T) {
	preview := PublishPreview{
		ChangeIDs: []int{4},
		Changes: []DraftChange{
			{ID: 4, TargetType: "Session", TargetID: 9, FactKey: "title"},
			{
				ID: 5, TargetType: "Session", TargetID: 9, FactKey: "lanes:2",
				PreviousValueJSON: "false", CurrentValueJSON: "true",
			},
		},
	}
	err := addTestImpact(&preview, store.CrewRundownState{
		Lanes: []store.PublishedLane{{ID: 1, LocationID: 10}, {ID: 2, LocationID: 20}},
		Sessions: []store.PublishedSession{{
			ID: 9, LaneIDs: []int{1}, LocationIDs: []int{10},
		}},
	}, []store.PublishImpactDisplay{
		{ID: 1, Name: "Published route", LocationID: 10},
		{ID: 2, Name: "Draft route", LocationID: 20},
	})
	if err != nil {
		t.Fatalf("form partial Publish impact: %v", err)
	}
	if len(preview.AffectedLanes) != 1 || preview.AffectedLanes[0] != "Lane #1" ||
		len(preview.AffectedDisplays) != 1 ||
		preview.AffectedDisplays[0] != "Display #1 Published route" {
		t.Fatalf("partial Publish impact = %+v", preview)
	}
}

func TestPublishImpactIncludesPreviousAndNextSelectedPlacement(t *testing.T) {
	preview := PublishPreview{
		ChangeIDs: []int{5, 6, 7, 8},
		Changes: []DraftChange{
			{ID: 5, TargetType: "Session", TargetID: 9, FactKey: "lanes:1", CurrentValueJSON: "false"},
			{ID: 6, TargetType: "Session", TargetID: 9, FactKey: "lanes:2", CurrentValueJSON: "true"},
			{ID: 7, TargetType: "Session", TargetID: 9, FactKey: "locations:10", CurrentValueJSON: "false"},
			{ID: 8, TargetType: "Session", TargetID: 9, FactKey: "locations:20", CurrentValueJSON: "true"},
		},
	}
	err := addTestImpact(&preview, store.CrewRundownState{
		Lanes:    []store.PublishedLane{{ID: 1, LocationID: 10}, {ID: 2, LocationID: 20}},
		Sessions: []store.PublishedSession{{ID: 9, LaneIDs: []int{1}, LocationIDs: []int{10}}},
	}, []store.PublishImpactDisplay{
		{ID: 1, Name: "Old", LocationID: 10},
		{ID: 2, Name: "New", LocationID: 20},
	})
	if err != nil {
		t.Fatalf("form selected move impact: %v", err)
	}
	if !slices.Equal(preview.AffectedLanes, []string{"Lane #1", "Lane #2"}) ||
		!slices.Equal(preview.AffectedDisplays, []string{"Display #1 Old", "Display #2 New"}) {
		t.Fatalf("selected move impact = %+v", preview)
	}
}

// TestPublishImpactNamesEachLaneOfAnAffectedLocation pins that a change
// of one Lane affects each other Lane in its Location, because they share
// the Displays of the Location. The impact visits the Lanes in ID order,
// so the two cases give the changed Lane before and after the other Lane.
func TestPublishImpactNamesEachLaneOfAnAffectedLocation(t *testing.T) {
	for _, changed := range []int{1, 2} {
		preview := PublishPreview{
			ChangeIDs: []int{4},
			Changes:   []DraftChange{{ID: 4, TargetType: "Lane", TargetID: changed, FactKey: "name"}},
		}
		err := addTestImpact(&preview, store.CrewRundownState{
			Lanes: []store.PublishedLane{
				{ID: 1, LocationID: 10}, {ID: 2, LocationID: 10}, {ID: 3, LocationID: 20},
			},
		}, []store.PublishImpactDisplay{
			{ID: 1, Name: "Shared", LocationID: 10},
			{ID: 2, Name: "Other", LocationID: 20},
		})
		if err != nil {
			t.Fatalf("form shared Location impact: %v", err)
		}
		if !slices.Equal(preview.AffectedLanes, []string{"Lane #1", "Lane #2"}) ||
			!slices.Equal(preview.AffectedDisplays, []string{"Display #1 Shared"}) {
			t.Errorf("impact of a change of Lane %d = %+v", changed, preview)
		}
	}
}

// TestPublishImpactCountsLegacyWholeLists pins that a legacy change of a
// whole Lane or Location list affects each listed Lane and Location. It
// also pins that each Lane that a change adds is affected, whatever the
// ID order of a list and a membership change. The writers apply the
// changes in Draft revision order, which can differ from ID order. A
// change of the Lanes alone keeps the Session in its Location, so only the
// Displays of that Location show it.
func TestPublishImpactCountsLegacyWholeLists(t *testing.T) {
	published := store.CrewRundownState{
		Lanes: []store.PublishedLane{{ID: 1, LocationID: 10}, {ID: 2, LocationID: 20}},
		Sessions: []store.PublishedSession{{
			ID: 9, LaneIDs: []int{1}, LocationIDs: []int{10},
		}},
	}
	displays := []store.PublishImpactDisplay{
		{ID: 1, Name: "Old", LocationID: 10},
		{ID: 2, Name: "New", LocationID: 20},
	}
	oldDisplay := []string{"Display #1 Old"}
	bothDisplays := []string{"Display #1 Old", "Display #2 New"}
	for name, test := range map[string]struct {
		changes  []DraftChange
		displays []string
	}{
		"a Lane list": {[]DraftChange{
			{ID: 4, TargetType: "Session", TargetID: 9, FactKey: "lanes", CurrentValueJSON: "[2]"},
		}, oldDisplay},
		"a Location list": {[]DraftChange{
			{ID: 4, TargetType: "Session", TargetID: 9, FactKey: "locations", CurrentValueJSON: "[20]"},
		}, bothDisplays},
		"a Lane addition with a lower ID than a Lane list": {[]DraftChange{
			{ID: 4, TargetType: "Session", TargetID: 9, FactKey: "lanes:2", CurrentValueJSON: "true"},
			{ID: 5, TargetType: "Session", TargetID: 9, FactKey: "lanes", CurrentValueJSON: "[1]"},
		}, oldDisplay},
		"a Lane list with a later removal": {[]DraftChange{
			{ID: 4, TargetType: "Session", TargetID: 9, FactKey: "lanes", CurrentValueJSON: "[1,2]"},
			{ID: 5, TargetType: "Session", TargetID: 9, FactKey: "lanes:2", CurrentValueJSON: "false"},
		}, oldDisplay},
		"a Location list with a later removal": {[]DraftChange{
			{ID: 4, TargetType: "Session", TargetID: 9, FactKey: "locations", CurrentValueJSON: "[10,20]"},
			{ID: 5, TargetType: "Session", TargetID: 9, FactKey: "locations:20", CurrentValueJSON: "false"},
		}, bothDisplays},
		"a Location addition with a lower ID than a Location list": {[]DraftChange{
			{ID: 4, TargetType: "Session", TargetID: 9, FactKey: "locations:20", CurrentValueJSON: "true"},
			{ID: 5, TargetType: "Session", TargetID: 9, FactKey: "locations", CurrentValueJSON: "[10]"},
		}, bothDisplays},
	} {
		t.Run(name, func(t *testing.T) {
			preview := PublishPreview{Changes: test.changes}
			for _, change := range test.changes {
				preview.ChangeIDs = append(preview.ChangeIDs, change.ID)
			}
			if err := addTestImpact(&preview, published, displays); err != nil {
				t.Fatalf("form legacy list impact: %v", err)
			}
			if !slices.Equal(preview.AffectedLanes, []string{"Lane #1", "Lane #2"}) ||
				!slices.Equal(preview.AffectedDisplays, test.displays) {
				t.Fatalf("legacy list impact = %+v", preview)
			}
		})
	}
}

// TestPublishImpactKeepsThePublishedLocationOfAMovedLane pins that a Lane
// moved from A to B and then to C affects A, its Displays and its other
// Lanes. The second move supersedes the first, so the selected change
// records B as its previous value.
func TestPublishImpactKeepsThePublishedLocationOfAMovedLane(t *testing.T) {
	preview := PublishPreview{
		ChangeIDs: []int{5},
		Changes: []DraftChange{{
			ID: 5, TargetType: "Lane", TargetID: 1, FactKey: "location",
			PreviousValueJSON: "20", CurrentValueJSON: "30",
		}},
	}
	err := addTestImpact(&preview, store.CrewRundownState{
		Lanes: []store.PublishedLane{{ID: 1, LocationID: 10}, {ID: 2, LocationID: 10}},
	}, []store.PublishImpactDisplay{
		{ID: 1, Name: "A", LocationID: 10},
		{ID: 2, Name: "B", LocationID: 20},
		{ID: 3, Name: "C", LocationID: 30},
	})
	if err != nil {
		t.Fatalf("form repeated move impact: %v", err)
	}
	if !slices.Equal(preview.AffectedLanes, []string{"Lane #1", "Lane #2"}) ||
		!slices.Equal(preview.AffectedDisplays, []string{"Display #1 A", "Display #2 B", "Display #3 C"}) {
		t.Fatalf("repeated move impact = %+v", preview)
	}
}

// TestPublishImpactLeavesOutAnUnselectedLaneCreation pins that a Draft
// Lane whose creation the selection leaves out is not affected, also when
// it is in the Location of a selected Lane. A selected creation joins.
func TestPublishImpactLeavesOutAnUnselectedLaneCreation(t *testing.T) {
	changes := []DraftChange{
		{ID: 4, TargetType: "Lane", TargetID: 1, FactKey: "name"},
		{ID: 5, TargetType: "Lane", TargetID: 2, FactKey: "entity", CurrentValueJSON: `{"Location":{"ID":10}}`},
	}
	for _, test := range []struct {
		selected []int
		want     []string
	}{
		{[]int{4}, []string{"Lane #1"}},
		{[]int{4, 5}, []string{"Lane #1", "Lane #2"}},
	} {
		preview := PublishPreview{ChangeIDs: test.selected, Changes: changes}
		err := addTestImpact(&preview, store.CrewRundownState{
			Lanes: []store.PublishedLane{{ID: 1, LocationID: 10}},
		}, nil)
		if err != nil {
			t.Fatalf("form Lane creation impact: %v", err)
		}
		if !slices.Equal(preview.AffectedLanes, test.want) {
			t.Errorf("impact of %v = %v, want %v", test.selected, preview.AffectedLanes, test.want)
		}
	}
}

// addTestImpact forms the impact of a Rundown in which each Published
// Session is shown in its Published Locations. A Display without a View
// shows Location Signage.
func addTestImpact(
	preview *PublishPreview,
	published store.CrewRundownState,
	displays []store.PublishImpactDisplay,
) error {
	displays = slices.Clone(displays)
	for index := range displays {
		if displays[index].ViewKey == "" {
			displays[index].ViewKey = displayviews.LocationSignage
		}
	}
	return addPublishImpact(preview, store.PublishImpactState{Published: published, Displays: displays})
}

// TestPublishImpactRoutesASharedSessionByItsLocations pins that a Display
// shows a Session by its explicit Locations. A Shared Session in Lanes at
// Locations 10 and 20 that takes place only in Location 30 changes the
// Displays of Location 30 alone. Its Lanes are still affected.
func TestPublishImpactRoutesASharedSessionByItsLocations(t *testing.T) {
	preview := PublishPreview{
		ChangeIDs: []int{4},
		Changes:   []DraftChange{{ID: 4, TargetType: "Session", TargetID: 9, FactKey: "title"}},
	}
	err := addTestImpact(&preview, store.CrewRundownState{
		Lanes: []store.PublishedLane{{ID: 1, LocationID: 10}, {ID: 2, LocationID: 20}},
		Sessions: []store.PublishedSession{{
			ID: 9, LaneIDs: []int{1, 2}, LocationIDs: []int{30},
		}},
	}, []store.PublishImpactDisplay{
		{ID: 1, Name: "A", LocationID: 10},
		{ID: 2, Name: "B", LocationID: 20},
		{ID: 3, Name: "C", LocationID: 30},
	})
	if err != nil {
		t.Fatalf("form Shared Session impact: %v", err)
	}
	if !slices.Equal(preview.AffectedLanes, []string{"Lane #1", "Lane #2"}) ||
		!slices.Equal(preview.AffectedDisplays, []string{"Display #3 C"}) {
		t.Fatalf("Shared Session impact = %+v", preview)
	}
}

// TestPublishImpactRoutesASessionByItsShownLocations pins that a Session
// that the Displays show in another Location than its Published one, as
// after a reinstatement, changes the Displays of the shown Location.
func TestPublishImpactRoutesASessionByItsShownLocations(t *testing.T) {
	preview := PublishPreview{
		ChangeIDs: []int{4},
		Changes:   []DraftChange{{ID: 4, TargetType: "Session", TargetID: 9, FactKey: "title"}},
	}
	err := addPublishImpact(&preview, store.PublishImpactState{
		Published: store.CrewRundownState{
			Sessions: []store.PublishedSession{{ID: 9, LocationIDs: []int{10}}},
		},
		Displays: []store.PublishImpactDisplay{
			{ID: 1, Name: "Published", LocationID: 10, ViewKey: displayviews.LocationSignage},
			{ID: 2, Name: "Shown", LocationID: 20, ViewKey: displayviews.LocationSignage},
			{ID: 3, Name: "Other", LocationID: 30, ViewKey: displayviews.LocationSignage},
		},
		ShownLocationIDs: map[int][]int{9: {20}},
	})
	if err != nil {
		t.Fatalf("form shown Location impact: %v", err)
	}
	if !slices.Contains(preview.AffectedDisplays, "Display #2 Shown") ||
		slices.Contains(preview.AffectedDisplays, "Display #3 Other") {
		t.Fatalf("shown Location impact = %+v", preview)
	}
}

// TestPublishImpactCountsEventWideViews pins that a Display of a View that
// shows Sessions of the whole Event changes with a Session in another
// Location. A Timeline shows each Session, and an Event Overview shows
// each Public Session. A View that filters by Location does not change.
func TestPublishImpactCountsEventWideViews(t *testing.T) {
	displays := []store.PublishImpactDisplay{
		{ID: 1, Name: "Timeline", LocationID: 20, ViewKey: displayviews.Timeline},
		{ID: 2, Name: "Overview", LocationID: 20, ViewKey: displayviews.EventOverview},
		{ID: 3, Name: "Signage", LocationID: 20, ViewKey: displayviews.LocationSignage},
		{ID: 4, Name: "Unknown", LocationID: 20, ViewKey: "retired-view"},
	}
	for _, test := range []struct {
		visibility string
		want       []string
	}{
		{"Public", []string{"Display #1 Timeline", "Display #2 Overview", "Display #4 Unknown"}},
		{"CrewOnly", []string{"Display #1 Timeline", "Display #4 Unknown"}},
	} {
		preview := PublishPreview{
			ChangeIDs: []int{4},
			Changes:   []DraftChange{{ID: 4, TargetType: "Session", TargetID: 9, FactKey: "title"}},
		}
		err := addPublishImpact(&preview, store.PublishImpactState{
			Published: store.CrewRundownState{Sessions: []store.PublishedSession{{
				ID: 9, AudienceVisibility: test.visibility, LocationIDs: []int{10},
			}}},
			Displays: displays,
		})
		if err != nil {
			t.Fatalf("form Event-wide impact: %v", err)
		}
		if !slices.Equal(preview.AffectedDisplays, test.want) {
			t.Errorf("impact of a %s Session = %v, want %v", test.visibility, preview.AffectedDisplays, test.want)
		}
	}
}

// TestPublishImpactCountsTheEventOverviewOfAVisibilityChange pins that a
// Session that becomes Public or stops being Public changes the Event
// Overview, and that a created Session is Public when its creation says so
// or names no visibility.
func TestPublishImpactCountsTheEventOverviewOfAVisibilityChange(t *testing.T) {
	overview := []store.PublishImpactDisplay{
		{ID: 1, Name: "Overview", LocationID: 20, ViewKey: displayviews.EventOverview},
	}
	published := store.CrewRundownState{Sessions: []store.PublishedSession{{
		ID: 9, AudienceVisibility: "CrewOnly", LocationIDs: []int{10},
	}}}
	for name, test := range map[string]struct {
		change DraftChange
		want   int
	}{
		"to Public": {DraftChange{
			ID: 4, TargetType: "Session", TargetID: 9, FactKey: "audience_visibility",
			PreviousValueJSON: `"CrewOnly"`, CurrentValueJSON: `"Public"`,
		}, 1},
		"from Public": {DraftChange{
			ID: 4, TargetType: "Session", TargetID: 9, FactKey: "audience_visibility",
			PreviousValueJSON: `"Public"`, CurrentValueJSON: `"CrewOnly"`,
		}, 1},
		"a Crew Only creation": {DraftChange{
			ID: 4, TargetType: "Session", TargetID: 11, FactKey: "entity",
			CurrentValueJSON: `{"AudienceVisibility":"CrewOnly","Locations":[{"ID":10}]}`,
		}, 0},
		"a Public creation": {DraftChange{
			ID: 4, TargetType: "Session", TargetID: 11, FactKey: "entity",
			CurrentValueJSON: `{"AudienceVisibility":"Public","Locations":[{"ID":10}]}`,
		}, 1},
		"a creation without a visibility": {DraftChange{
			ID: 4, TargetType: "Session", TargetID: 11, FactKey: "entity",
			CurrentValueJSON: `{"Locations":[{"ID":10}]}`,
		}, 1},
	} {
		preview := PublishPreview{ChangeIDs: []int{4}, Changes: []DraftChange{test.change}}
		err := addPublishImpact(&preview, store.PublishImpactState{Published: published, Displays: overview})
		if err != nil {
			t.Fatalf("form %s impact: %v", name, err)
		}
		if len(preview.AffectedDisplays) != test.want {
			t.Errorf("impact of %s = %v, want %d Displays", name, preview.AffectedDisplays, test.want)
		}
	}
}

// TestPublishImpactClassifiesEachView pins which changed Sessions reach a
// Display of each built-in View, as the Display presentation shows them. A
// Display of each View is in Location 10. The changed Session is Public or
// Crew Only, and in Location 10 or in Location 20. A new View must be
// classified in the impact and here.
func TestPublishImpactClassifiesEachView(t *testing.T) {
	type sessionCase struct {
		visibility string
		locationID int
	}
	localPublic := sessionCase{"Public", 10}
	remotePublic := sessionCase{"Public", 20}
	localCrewOnly := sessionCase{"CrewOnly", 10}
	remoteCrewOnly := sessionCase{"CrewOnly", 20}
	location := []sessionCase{localPublic, localCrewOnly}
	shows := map[string][]sessionCase{
		displayviews.Timeline:          {localPublic, remotePublic, localCrewOnly, remoteCrewOnly},
		displayviews.EventOverview:     {localPublic, remotePublic},
		displayviews.LocationSignage:   location,
		displayviews.CrewOverview:      location,
		displayviews.StageTimer:        location,
		displayviews.CompetitionOutput: location,
	}
	views := displayviews.Normal()
	displays := make([]store.PublishImpactDisplay, 0, len(views))
	for index, view := range views {
		if _, ok := viewSessionScopes[view]; !ok {
			t.Errorf("View %q has no Session scope in the Publish impact", view)
		}
		if _, ok := shows[view]; !ok {
			t.Fatalf("View %q has no expected Sessions in this test", view)
		}
		displays = append(displays, store.PublishImpactDisplay{
			ID: index + 1, Name: view, LocationID: 10, ViewKey: view,
		})
	}
	for _, changed := range []sessionCase{localPublic, remotePublic, localCrewOnly, remoteCrewOnly} {
		var want []string
		for _, display := range displays {
			if slices.Contains(shows[display.ViewKey], changed) {
				want = append(want, identityLabel("Display", display.ID, display.Name))
			}
		}
		sort.Strings(want)
		preview := PublishPreview{
			ChangeIDs: []int{4},
			Changes:   []DraftChange{{ID: 4, TargetType: "Session", TargetID: 9, FactKey: "title"}},
		}
		err := addPublishImpact(&preview, store.PublishImpactState{
			Published: store.CrewRundownState{Sessions: []store.PublishedSession{{
				ID: 9, AudienceVisibility: changed.visibility, LocationIDs: []int{changed.locationID},
			}}},
			Displays: displays,
		})
		if err != nil {
			t.Fatalf("form impact of %+v: %v", changed, err)
		}
		if !slices.Equal(preview.AffectedDisplays, want) {
			t.Errorf("impact of %+v = %v, want %v", changed, preview.AffectedDisplays, want)
		}
	}
}

// TestPublishImpactRoutesLocationAndTrackChanges pins that a changed
// Location reaches each Display assigned there, whatever its View, and no
// Display elsewhere. It also pins that a changed Track counts as a change
// of each Session in the Track.
func TestPublishImpactRoutesLocationAndTrackChanges(t *testing.T) {
	published := store.CrewRundownState{Sessions: []store.PublishedSession{{
		ID: 9, AudienceVisibility: "Public", LocationIDs: []int{10}, TrackIDs: []int{5},
	}}}
	displays := []store.PublishImpactDisplay{
		{ID: 1, Name: "Signage here", LocationID: 10, ViewKey: displayviews.LocationSignage},
		{ID: 2, Name: "Overview here", LocationID: 10, ViewKey: displayviews.EventOverview},
		{ID: 3, Name: "Signage elsewhere", LocationID: 20, ViewKey: displayviews.LocationSignage},
		{ID: 4, Name: "Overview elsewhere", LocationID: 20, ViewKey: displayviews.EventOverview},
	}
	for name, test := range map[string]struct {
		change DraftChange
		want   []string
	}{
		"a Location rename": {
			DraftChange{ID: 4, TargetType: "Location", TargetID: 10, FactKey: "name"},
			[]string{"Display #1 Signage here", "Display #2 Overview here"},
		},
		"a Track rename": {
			DraftChange{ID: 4, TargetType: "Track", TargetID: 5, FactKey: "name"},
			[]string{"Display #1 Signage here", "Display #2 Overview here", "Display #4 Overview elsewhere"},
		},
	} {
		preview := PublishPreview{ChangeIDs: []int{4}, Changes: []DraftChange{test.change}}
		err := addPublishImpact(&preview, store.PublishImpactState{Published: published, Displays: displays})
		if err != nil {
			t.Fatalf("form %s impact: %v", name, err)
		}
		if !slices.Equal(preview.AffectedDisplays, test.want) {
			t.Errorf("impact of %s = %v, want %v", name, preview.AffectedDisplays, test.want)
		}
	}
}

// TestPublishConfirmationBindsItsDisplays pins how a confirmation binds
// the Displays of its Preview. The fingerprint covers the confirmed
// Display IDs, so a confirmation that adds a Display to them is stale. A
// fingerprint from before the fingerprint covered the Displays is stale.
// A Preview formed again that names fewer Displays still matches.
func TestPublishConfirmationBindsItsDisplays(t *testing.T) {
	state := store.PublishState{
		DraftRevision: 4, PublishedRevision: 2,
		Changes: []store.PendingDraftChange{{
			ID: 7, Kind: "UpdateLocation", TargetType: "Location", TargetID: 10,
			FactKey: "name", Status: "Effective",
			PayloadJSON: `{"before":"Hall","after":"Main Hall"}`,
		}},
	}
	preview, err := formPublishPreview(state, nil, false)
	if err != nil {
		t.Fatalf("form the Preview: %v", err)
	}
	if err = addTestImpact(&preview, store.CrewRundownState{}, []store.PublishImpactDisplay{
		{ID: 5, Name: "Hall", LocationID: 10},
		{ID: 6, Name: "Foyer", LocationID: 20},
	}); err != nil {
		t.Fatalf("form the impact: %v", err)
	}
	confirmation := PublishConfirmation{
		DraftRevision: 4, PublishedRevision: 2, ChangeIDs: []int{7},
		Fingerprint: preview.Fingerprint, AffectedDisplayIDs: preview.AffectedDisplayIDs,
	}
	if !slices.Equal(preview.AffectedDisplayIDs, []int{5}) || !confirmationMatches(confirmation, preview) {
		t.Fatalf("Preview %+v does not match its own confirmation", preview)
	}

	padded := confirmation
	padded.AffectedDisplayIDs = []int{5, 6}
	if confirmationMatches(padded, preview) {
		t.Errorf("a confirmation with a Display that its fingerprint does not cover matches")
	}

	legacy := confirmation
	legacy.Fingerprint = command.PayloadHash("4", "2", "7", state.Changes[0].PayloadJSON)
	legacy.AffectedDisplayIDs = nil
	shrunk := preview
	shrunk.AffectedDisplayIDs = nil
	if confirmationMatches(legacy, shrunk) {
		t.Errorf("a fingerprint from before the Displays were covered matches")
	}

	if !confirmationMatches(confirmation, shrunk) {
		t.Errorf("a Preview that names fewer Displays does not match")
	}
}
