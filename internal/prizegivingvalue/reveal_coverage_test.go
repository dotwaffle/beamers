package prizegivingvalue

import (
	"testing"
	"time"
)

var coverageStart = time.Date(2026, 8, 21, 14, 0, 0, 0, time.UTC)

func at(seconds int) time.Time {
	return coverageStart.Add(time.Duration(seconds) * time.Second)
}

func revealing(startedAt time.Time, duration time.Duration) StageState {
	return StageState{
		Status: StageRevealing, Release: ReleaseHeld,
		RevealStartedAt: startedAt, RevealDurationNanos: int64(duration),
	}
}

// TestRevealCoverageAtTakesTheEarliestConsumerHorizon checks the horizon
// of overlapping Overrides with different expiries. Each consumer keeps its
// latest covering expiry, and the coverage ends at the earliest of those.
func TestRevealCoverageAtTakesTheEarliestConsumerHorizon(t *testing.T) {
	for _, test := range []struct {
		name      string
		consumers []int
		overrides []RevealCoverageOverride
		now       time.Time
		want      RevealCoverage
	}{
		{
			name:      "overlapping expiries on one consumer",
			consumers: []int{1, 2},
			overrides: []RevealCoverageOverride{
				{DisplayIDs: []int{1, 2}, ExpiresAt: at(20)},
				{DisplayIDs: []int{1}, ExpiresAt: at(40)},
				{DisplayIDs: []int{2}, ExpiresAt: at(30)},
			},
			now:  at(10),
			want: RevealCoverage{Covered: true, Until: at(30)},
		},
		{
			name:      "until cleared on every consumer",
			consumers: []int{1, 2},
			overrides: []RevealCoverageOverride{
				{DisplayIDs: []int{1}},
				{DisplayIDs: []int{2}, ExpiresAt: at(30)},
				{DisplayIDs: []int{2}},
			},
			now:  at(10),
			want: RevealCoverage{Covered: true},
		},
		{
			name:      "until cleared on one consumer",
			consumers: []int{1, 2},
			overrides: []RevealCoverageOverride{
				{DisplayIDs: []int{1}},
				{DisplayIDs: []int{2}, ExpiresAt: at(30)},
			},
			now:  at(10),
			want: RevealCoverage{Covered: true, Until: at(30)},
		},
		{
			name:      "an Override that expires at now covers nothing",
			consumers: []int{1},
			overrides: []RevealCoverageOverride{
				{DisplayIDs: []int{1}, ExpiresAt: at(10)},
			},
			now: at(10),
		},
		{
			name:      "partial coverage",
			consumers: []int{1, 2},
			overrides: []RevealCoverageOverride{{DisplayIDs: []int{1}}},
			now:       at(10),
		},
		{
			name:      "no consumers",
			overrides: []RevealCoverageOverride{{DisplayIDs: []int{1}}},
			now:       at(10),
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := RevealCoverageAt(test.consumers, test.overrides, test.now)
			if got != test.want {
				t.Fatalf("RevealCoverageAt = %+v, want %+v", got, test.want)
			}
		})
	}
}

// TestWithRevealCoverageTransitions checks each transition of a reconcile
// at one writer instant.
func TestWithRevealCoverageTransitions(t *testing.T) {
	paused := func(pausedAt, until time.Time, pausedNanos time.Duration) StageState {
		state := revealing(at(0), 30*time.Second)
		state.RevealPausedAt = pausedAt
		state.RevealCoveredUntil = until
		state.RevealPausedNanos = int64(pausedNanos)
		return state
	}
	for _, test := range []struct {
		name     string
		state    StageState
		coverage RevealCoverage
		now      time.Time
		want     StageState
	}{
		{
			name:     "coverage starts a pause at now",
			state:    revealing(at(0), 30*time.Second),
			coverage: RevealCoverage{Covered: true, Until: at(20)},
			now:      at(10),
			want:     paused(at(10), at(20), 0),
		},
		{
			name:     "coverage keeps the pause start and replaces the horizon",
			state:    paused(at(5), at(20), 0),
			coverage: RevealCoverage{Covered: true},
			now:      at(10),
			want:     paused(at(5), time.Time{}, 0),
		},
		{
			name:     "no coverage ends the pause at now once",
			state:    paused(at(5), time.Time{}, 2*time.Second),
			coverage: RevealCoverage{},
			now:      at(10),
			want:     paused(time.Time{}, time.Time{}, 7*time.Second),
		},
		{
			name:     "an expired pause ends at its horizon",
			state:    paused(at(5), at(8), 0),
			coverage: RevealCoverage{},
			now:      at(10),
			want:     paused(time.Time{}, time.Time{}, 3*time.Second),
		},
		{
			name:     "a pause ends at exactly its horizon and a new one starts",
			state:    paused(at(5), at(10), 0),
			coverage: RevealCoverage{Covered: true, Until: at(15)},
			now:      at(10),
			want:     paused(at(10), at(15), 5*time.Second),
		},
		{
			name:     "completion at the writer instant wins over a new pause",
			state:    revealing(at(0), 10*time.Second),
			coverage: RevealCoverage{Covered: true},
			now:      at(10),
			want: StageState{
				Status: StageRevealed, Release: ReleaseReady,
				RevealStartedAt: at(0), RevealDurationNanos: int64(10 * time.Second),
				RevealCompletedAt: at(10),
			},
		},
		{
			name:     "a pause never starts before the Reveal",
			state:    revealing(at(12), 30*time.Second),
			coverage: RevealCoverage{Covered: true},
			now:      at(10),
			want: func() StageState {
				state := revealing(at(12), 30*time.Second)
				state.RevealPausedAt = at(12)
				return state
			}(),
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := test.state.WithRevealCoverage(test.coverage, test.now); got != test.want {
				t.Fatalf("WithRevealCoverage = %+v, want %+v", got, test.want)
			}
		})
	}
}

// TestEffectiveAtEndsAPauseAtItsHorizon checks that a read derives the end
// of a stored pause from its horizon, with no write.
func TestEffectiveAtEndsAPauseAtItsHorizon(t *testing.T) {
	state := revealing(at(0), 30*time.Second)
	state.RevealPausedAt = at(10)
	state.RevealCoveredUntil = at(20)
	if got := state.EffectiveAt(at(19)); got != state {
		t.Fatalf("EffectiveAt before the horizon = %+v, want %+v", got, state)
	}
	if got := state.EffectiveAt(at(39)); got.Status != StageRevealing ||
		!got.RevealPausedAt.IsZero() || !got.RevealCoveredUntil.IsZero() ||
		time.Duration(got.RevealPausedNanos) != 10*time.Second {
		t.Fatalf("EffectiveAt after the horizon = %+v", got)
	}
	if got := state.EffectiveAt(at(40)); got.Status != StageRevealed ||
		got.RevealCompletedAt != at(40) {
		t.Fatalf("EffectiveAt at completion = %+v", got)
	}
	untilCleared := state
	untilCleared.RevealCoveredUntil = time.Time{}
	if got := untilCleared.EffectiveAt(at(3600)); got != untilCleared {
		t.Fatalf("EffectiveAt of a pause until cleared = %+v", got)
	}
}
