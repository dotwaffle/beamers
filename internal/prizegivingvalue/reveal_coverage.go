package prizegivingvalue

import (
	"slices"
	"time"
)

// RevealCoverage is the Replace Override coverage of the Program Channel
// consumers at one writer instant.
type RevealCoverage struct {
	// Covered is true when a Replace Override covers each consumer.
	Covered bool
	// Until is the coverage horizon: the earliest time at which one
	// consumer has no covering Override left. The zero value means that the
	// coverage continues until a write ends it.
	Until time.Time
}

// RevealCoverageOverride is one active Replace Override and the consumers
// that it covers.
type RevealCoverageOverride struct {
	DisplayIDs []int
	// ExpiresAt is the end of the Override. The zero value means that the
	// Override continues until a write clears it.
	ExpiresAt time.Time
}

// RevealCoverageAt finds the coverage of the consumers at now. A consumer
// is covered while an Override that names it has not expired. The horizon
// of a consumer is the latest expiry of its covering Overrides, and the
// horizon of the coverage is the earliest horizon of a consumer. With no
// consumers, the result is not covered.
func RevealCoverageAt(
	consumerIDs []int,
	overrides []RevealCoverageOverride,
	now time.Time,
) RevealCoverage {
	if len(consumerIDs) == 0 {
		return RevealCoverage{}
	}
	var until time.Time
	for _, consumerID := range consumerIDs {
		covered, consumerUntil := false, time.Time{}
		for _, override := range overrides {
			if !slices.Contains(override.DisplayIDs, consumerID) ||
				!override.ExpiresAt.IsZero() && !override.ExpiresAt.After(now) {
				continue
			}
			if !covered || !consumerUntil.IsZero() &&
				(override.ExpiresAt.IsZero() || override.ExpiresAt.After(consumerUntil)) {
				consumerUntil = override.ExpiresAt
			}
			covered = true
		}
		if !covered {
			return RevealCoverage{}
		}
		if until.IsZero() || !consumerUntil.IsZero() && consumerUntil.Before(until) {
			until = consumerUntil
		}
	}
	return RevealCoverage{Covered: true, Until: until}
}

// WithRevealCoverage applies the coverage at the writer instant now to a
// timed Reveal. It first derives the state at now, so an expired pause ends
// at its horizon and a Reveal that completes at or before now stays
// complete. While the Reveal runs, coverage keeps the pause start, or
// starts the pause at now, and replaces the horizon. No coverage ends a
// pause at now.
func (state StageState) WithRevealCoverage(
	coverage RevealCoverage,
	now time.Time,
) StageState {
	state = state.EffectiveAt(now)
	if state.Status != StageRevealing || state.RevealStartedAt.IsZero() {
		return state
	}
	if !coverage.Covered {
		return state.withPauseEnded(now)
	}
	if state.RevealPausedAt.IsZero() {
		state.RevealPausedAt = now
		if state.RevealStartedAt.After(now) {
			state.RevealPausedAt = state.RevealStartedAt
		}
	}
	state.RevealCoveredUntil = coverage.Until
	return state
}
