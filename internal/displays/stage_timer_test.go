package displays

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/displayviews"
	"github.com/dotwaffle/beamers/internal/stagetimer"
	"github.com/dotwaffle/beamers/internal/store"
)

func TestProjectStageTimerUsesLiveSessionAtAssignedLocation(t *testing.T) {
	t.Parallel()

	start := time.Date(2026, 2, 7, 12, 3, 0, 0, time.UTC)
	found := store.DisplaySnapshotState{
		LocationID: 7,
		ViewKey:    displayviews.StageTimer,
		Sessions: []store.DisplaySessionState{
			{
				ID: 1, Lifecycle: "Live", AudienceVisibility: "Public", LocationIDs: []int{8},
				Type: "Presentation", TimingPolicy: "FixedEnd",
				RunPlannedStart: start.Add(-3 * time.Minute),
				RunPlannedEnd:   start.Add(27 * time.Minute),
				ForecastEnd:     start.Add(27 * time.Minute),
				ActualStart:     start,
			},
			{
				ID: 2, Title: "Closing Keynote", TimerTitle: "Closing Keynote", Lifecycle: "Live",
				AudienceVisibility: "Public", LocationIDs: []int{7},
				Type: "Presentation", TimingPolicy: "FixedDuration",
				RunPlannedStart: start.Add(-3 * time.Minute),
				RunPlannedEnd:   start.Add(27 * time.Minute),
				ForecastEnd:     start.Add(30 * time.Minute),
				ActualStart:     start,
			},
		},
	}
	configuration := displayviews.DefaultConfiguration()
	configuration.SessionTypeTimerThresholds = map[string][]displayviews.TimerThreshold{
		"Presentation": {{RemainingSeconds: 120, Emphasis: displayviews.EmphasisAttention}},
	}

	timer, ok, err := onlyStageTimer(found, configuration)
	if err != nil {
		t.Fatalf("project Stage Timer: %v", err)
	}
	if !ok {
		t.Fatal("project Stage Timer returned no timer")
	}
	if timer.SessionID != 2 || timer.Title != "Closing Keynote" {
		t.Errorf("timer Session = %+v, want Closing Keynote (2)", timer)
	}
	if got, want := timer.Anchor, start.Add(30*time.Minute); !got.Equal(want) {
		t.Errorf("timer anchor = %v, want %v", got, want)
	}
	if got, want := timer.ForecastEnd, start.Add(30*time.Minute); !got.Equal(want) {
		t.Errorf("timer Forecast End = %v, want %v", got, want)
	}
	if len(timer.Thresholds) != 1 || timer.Thresholds[0].Remaining != 2*time.Minute {
		t.Errorf("timer thresholds = %+v, want Session-type override", timer.Thresholds)
	}
}

func TestProjectStageTimerRequiresLiveSession(t *testing.T) {
	t.Parallel()

	found := store.DisplaySnapshotState{
		LocationID: 7,
		ViewKey:    displayviews.StageTimer,
		Sessions: []store.DisplaySessionState{{
			ID: 2, Lifecycle: "Ended", LocationIDs: []int{7},
		}},
	}
	if _, ok, err := onlyStageTimer(found, displayviews.DefaultConfiguration()); err != nil || ok {
		t.Errorf("project Stage Timer = ok %t, error %v; want no timer", ok, err)
	}
}

func TestProjectStageTimerIncludesCrewOnlyLiveSessionWithoutAudienceProjection(t *testing.T) {
	t.Parallel()

	start := time.Date(2026, 2, 7, 12, 0, 0, 0, time.UTC)
	found := store.DisplaySnapshotState{
		LocationID: 7,
		ViewKey:    displayviews.StageTimer,
		Sessions: []store.DisplaySessionState{{
			ID: 2, Lifecycle: "Live", AudienceVisibility: "CrewOnly",
			TimerTitle:  "Private Soundcheck",
			LocationIDs: []int{7}, Type: "Presentation", TimingPolicy: "FixedEnd",
			RunPlannedStart: start, RunPlannedEnd: start.Add(time.Hour),
			ActualStart: start,
		}},
	}
	timer, ok, err := onlyStageTimer(found, displayviews.DefaultConfiguration())
	if err != nil || !ok {
		t.Fatalf("project CrewOnly Stage Timer = ok %t, error %v", ok, err)
	}
	if timer.Title != "Private Soundcheck" {
		t.Errorf("CrewOnly timer title = %q, want private crew title", timer.Title)
	}
}

// permutations returns every order of items. Order tests use it, so that no
// input order can match the wanted order by chance.
func permutations[T any](items []T) [][]T {
	if len(items) <= 1 {
		return [][]T{slices.Clone(items)}
	}
	var result [][]T
	for index := range items {
		rest := slices.Concat(items[:index], items[index+1:])
		for _, tail := range permutations(rest) {
			result = append(result, append([]T{items[index]}, tail...))
		}
	}
	return result
}

// TestProjectStageTimersShowsEveryLiveSessionInOrder pins one Stage Timer
// for each Live Session in the Location. Lanes in one Location share it, so
// two Sessions there can be Live during an overrun. The timers follow Actual
// Start, and the lower Session ID comes first when two start together. The
// test projects every order of the input.
func TestProjectStageTimersShowsEveryLiveSessionInOrder(t *testing.T) {
	t.Parallel()

	start := time.Date(2026, 2, 7, 12, 0, 0, 0, time.UTC)
	live := func(id int, title string, actualStart time.Time, locationID int) store.DisplaySessionState {
		return store.DisplaySessionState{
			ID: id, Title: title, TimerTitle: title, Lifecycle: "Live",
			AudienceVisibility: "Public", LocationIDs: []int{locationID},
			LaneNames: []string{title + " Lane"},
			Type:      "Presentation", TimingPolicy: "FixedEnd",
			RunPlannedStart: start, RunPlannedEnd: start.Add(time.Hour),
			ActualStart: actualStart,
		}
	}
	sessions := []store.DisplaySessionState{
		live(4, "Current", start.Add(time.Minute), 7),
		live(9, "Overrun", start, 7),
		live(2, "Other Room", start.Add(-time.Minute), 8),
		live(6, "Tied", start.Add(time.Minute), 7),
		{ID: 1, Lifecycle: "Scheduled", LocationIDs: []int{7}},
	}
	for _, order := range permutations(sessions) {
		found := store.DisplaySnapshotState{LocationID: 7, ViewKey: displayviews.StageTimer, Sessions: order}
		timers, err := projectStageTimers(found, displayviews.DefaultConfiguration())
		if err != nil {
			t.Fatalf("project Stage Timers: %v", err)
		}
		var got, input []int
		for _, timer := range timers {
			got = append(got, timer.SessionID)
		}
		for _, session := range order {
			input = append(input, session.ID)
		}
		if want := []int{9, 4, 6}; !slices.Equal(got, want) {
			t.Fatalf("Stage Timer Sessions from %v = %v, want %v", input, got, want)
		}
		if timers[0].LaneName != "Overrun Lane" || timers[1].Title != "Current" {
			t.Fatalf("first Stage Timers = %+v, want each with its own title and Lane", timers[:2])
		}
	}
}

func TestProjectStageTimerIgnoresLongInheritedThreshold(t *testing.T) {
	t.Parallel()

	start := time.Date(2026, 2, 7, 12, 0, 0, 0, time.UTC)
	found := store.DisplaySnapshotState{
		LocationID: 7,
		ViewKey:    displayviews.StageTimer,
		Sessions: []store.DisplaySessionState{{
			ID: 2, Lifecycle: "Live", AudienceVisibility: "Public", LocationIDs: []int{7},
			Type: "Break", TimingPolicy: "FixedEnd",
			RunPlannedStart: start, RunPlannedEnd: start.Add(2 * time.Minute),
			ActualStart: start,
		}},
	}
	timer, ok, err := onlyStageTimer(found, displayviews.DefaultConfiguration())
	if err != nil || !ok {
		t.Fatalf("project Stage Timer = ok %t, error %v", ok, err)
	}
	if len(timer.Thresholds) != 1 || timer.Thresholds[0].Remaining != time.Minute {
		t.Errorf("timer thresholds = %+v, want only one-minute threshold", timer.Thresholds)
	}
}

func TestProjectStageTimerSpan(t *testing.T) {
	t.Parallel()

	start := time.Date(2026, 2, 7, 12, 0, 0, 0, time.UTC)
	end := start.Add(30 * time.Minute)
	tests := []struct {
		name      string
		timer     StageTimer
		sessions  []Session
		wantStart time.Time
		wantEnd   time.Time
	}{
		{
			name:      "countdown uses the counted Presented Start",
			timer:     StageTimer{SessionID: 2, Mode: stagetimer.Countdown, Anchor: end},
			sessions:  []Session{{ID: 2, PresentedStart: start, ForecastStart: start.Add(time.Minute)}},
			wantStart: start,
			wantEnd:   end,
		},
		{
			name:      "countdown falls back to the counted Forecast Start",
			timer:     StageTimer{SessionID: 2, Mode: stagetimer.Countdown, Anchor: end},
			sessions:  []Session{{ID: 2, ForecastStart: start}},
			wantStart: start,
			wantEnd:   end,
		},
		{
			// The zero start makes the span unmeasurable, so no bar is drawn.
			name:    "countdown without the counted Session has no start edge",
			timer:   StageTimer{SessionID: 2, Mode: stagetimer.Countdown, Anchor: end},
			wantEnd: end,
		},
		{
			name:      "elapsed uses the timer Forecast End",
			timer:     StageTimer{SessionID: 2, Mode: stagetimer.Elapsed, Anchor: start, ForecastEnd: end},
			wantStart: start,
			wantEnd:   end,
		},
		{
			name:      "elapsed falls back to the counted Presented End",
			timer:     StageTimer{SessionID: 2, Mode: stagetimer.Elapsed, Anchor: start},
			sessions:  []Session{{ID: 2, PresentedEnd: end}},
			wantStart: start,
			wantEnd:   end,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			gotStart, gotEnd := projectStageTimerSpan(test.timer, test.sessions)
			if !gotStart.Equal(test.wantStart) || !gotEnd.Equal(test.wantEnd) {
				t.Errorf("span = %v to %v, want %v to %v",
					gotStart, gotEnd, test.wantStart, test.wantEnd)
			}
		})
	}
}

// onlyStageTimer projects the Stage Timers of a state with at most one Live
// Session in the Location of the Display.
func onlyStageTimer(
	found store.DisplaySnapshotState,
	configuration displayviews.Configuration,
) (StageTimer, bool, error) {
	timers, err := projectStageTimers(found, configuration)
	if err != nil || len(timers) == 0 {
		return StageTimer{}, false, err
	}
	if len(timers) > 1 {
		return StageTimer{}, false, fmt.Errorf("%d Stage Timers, want at most one", len(timers))
	}
	return timers[0], true, nil
}
