package displays

import (
	"errors"
	"slices"
	"time"

	"github.com/a-h/templ"

	"github.com/dotwaffle/beamers/internal/publictime"
	"github.com/dotwaffle/beamers/internal/store"
	"github.com/dotwaffle/beamers/internal/themevalue"
)

// ErrUnknownThemeVariant means a Theme Preview names no Display variant.
var ErrUnknownThemeVariant = errors.New("unknown Display Theme variant")

const (
	themePreviewLocationID = 1
	themePreviewOtherID    = 2
)

// ThemePreview renders the Display document of one Theme variant at the
// instant at (ADR 0064, D1). The content is a fixed sample, so the preview
// shows no Event data. The sample composes with the built-in Theme, and
// the previewed Theme replaces it after composition. So the contrast check
// of the composition does not stop the preview of a Draft with activation
// blockers. The values of the previewed Theme keep their syntax validation.
func ThemePreview(config themevalue.Config, variant string, at time.Time) (templ.Component, error) {
	if !slices.Contains(themevalue.EventVariants(), variant) {
		return nil, ErrUnknownThemeVariant
	}
	if err := themevalue.ValidateDraft(config); err != nil {
		return nil, err
	}
	snapshot, err := project(capturedState{found: themePreviewState(variant, at)}, at)
	if err != nil {
		return nil, errors.Join(errors.New("project Theme Preview"), err)
	}
	snapshot.Composition.Theme = eventDisplayTheme(config, snapshot.Composition.Theme.Branding)
	return ThemePreviewPage(snapshot), nil
}

// themePreviewState is the sample state of a Theme Preview: one Live
// Session and one Scheduled Session in the Main Hall, one Session in another
// Location, and a Program Output for Competition Output.
func themePreviewState(variant string, at time.Time) store.DisplaySnapshotState {
	at = at.UTC().Truncate(time.Minute)
	state := store.DisplaySnapshotState{
		Display:          store.Display{Name: "Theme Preview"},
		EventName:        "Sample Event",
		EventTimezone:    "UTC",
		EventDayBoundary: "06:00",
		LocationID:       themePreviewLocationID,
		LocationName:     "Main Hall",
		ViewKey:          variant,
		Sessions: []store.DisplaySessionState{
			themePreviewLiveSession(at),
			themePreviewSession(2, "Workshop", at.Add(time.Hour), at.Add(2*time.Hour), themePreviewLocationID),
			themePreviewSession(3, "Side Talk", at.Add(-15*time.Minute), at.Add(30*time.Minute), themePreviewOtherID),
		},
	}
	switch variant {
	case themevalue.VariantStandby:
		state.Standby = true
		state.ViewKey, state.LocationID, state.LocationName, state.Sessions = "", 0, "", nil
	case themevalue.VariantCompetitionOutput:
		state.ProgramChannelID = 1
		state.ProgramOutputRevision = 1
		state.ProgramOutput = store.ProgramItem{Kind: "Entry", EntryID: 1, Title: "Sample Entry"}
	}
	return state
}

func themePreviewSession(id int, title string, start, end time.Time, locationID int) store.DisplaySessionState {
	return store.DisplaySessionState{
		ID: id, Title: title, AudienceVisibility: "Public", Lifecycle: "Scheduled",
		ForecastStart: start, ForecastEnd: end, LocationIDs: []int{locationID},
		PublicTime: publictime.Facts{
			Lifecycle: publictime.Scheduled,
			Forecast:  publictime.Range{Start: start, End: end},
		},
	}
}

func themePreviewLiveSession(at time.Time) store.DisplaySessionState {
	start, end := at.Add(-30*time.Minute), at.Add(45*time.Minute)
	session := themePreviewSession(1, "Opening Keynote", start, end, themePreviewLocationID)
	session.Lifecycle = "Live"
	session.LiveStateRevision = 1
	session.ActualStart = start
	session.TimingPolicy = "FixedEnd"
	session.RunPlannedStart = start
	session.RunPlannedEnd = end
	session.PublicTime = publictime.Facts{
		Lifecycle:   publictime.Live,
		Forecast:    publictime.Range{Start: start, End: end},
		Actual:      publictime.OptionalRange{Start: &start},
		RunDuration: end.Sub(start),
	}
	return session
}
