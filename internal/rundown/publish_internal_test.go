package rundown

import (
	"slices"
	"testing"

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
	err := addPublishImpact(&preview, store.CrewRundownState{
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
	err := addPublishImpact(&preview, store.CrewRundownState{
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
	err := addPublishImpact(&preview, store.CrewRundownState{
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
		err := addPublishImpact(&preview, store.CrewRundownState{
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
// changes in Draft revision order, which can differ from ID order.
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
	for name, changes := range map[string][]DraftChange{
		"a Lane list": {
			{ID: 4, TargetType: "Session", TargetID: 9, FactKey: "lanes", CurrentValueJSON: "[2]"},
		},
		"a Location list": {
			{ID: 4, TargetType: "Session", TargetID: 9, FactKey: "locations", CurrentValueJSON: "[20]"},
		},
		"a Lane addition with a lower ID than a Lane list": {
			{ID: 4, TargetType: "Session", TargetID: 9, FactKey: "lanes:2", CurrentValueJSON: "true"},
			{ID: 5, TargetType: "Session", TargetID: 9, FactKey: "lanes", CurrentValueJSON: "[1]"},
		},
		"a Lane list with a later removal": {
			{ID: 4, TargetType: "Session", TargetID: 9, FactKey: "lanes", CurrentValueJSON: "[1,2]"},
			{ID: 5, TargetType: "Session", TargetID: 9, FactKey: "lanes:2", CurrentValueJSON: "false"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			preview := PublishPreview{Changes: changes}
			for _, change := range changes {
				preview.ChangeIDs = append(preview.ChangeIDs, change.ID)
			}
			if err := addPublishImpact(&preview, published, displays); err != nil {
				t.Fatalf("form legacy list impact: %v", err)
			}
			if !slices.Equal(preview.AffectedLanes, []string{"Lane #1", "Lane #2"}) ||
				!slices.Equal(preview.AffectedDisplays, []string{"Display #1 Old", "Display #2 New"}) {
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
	err := addPublishImpact(&preview, store.CrewRundownState{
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
		err := addPublishImpact(&preview, store.CrewRundownState{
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
