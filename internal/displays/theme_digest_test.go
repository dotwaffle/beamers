package displays

import (
	"testing"

	"github.com/dotwaffle/beamers/internal/themevalue"
)

// TestThemeChangeNamesNewRevisionsAndChangesTheDigestOnlyWithTheMarkup
// guards the frame identity of ADR 0064. Every active Theme change names a
// new revision pair in the frame. The digest changes only when the change
// reaches the markup, so a Theme change that the Display does not show
// keeps the frame on screen.
func TestThemeChangeNamesNewRevisionsAndChangesTheDigestOnlyWithTheMarkup(t *testing.T) {
	t.Parallel()

	state := frameFixtureStates()[0].captured.found
	base := themevalue.DefaultConfig()
	base.Effect = themevalue.EffectNone
	effect := base
	effect.Effect = themevalue.EffectStarfield
	accent := base
	accent.AccentColor = "#123456"
	if accent.AccentColor == base.AccentColor {
		t.Fatal("test accent color equals the default accent color")
	}

	render := func(config themevalue.Config, revisions ThemeRevisions) Frame {
		t.Helper()
		return renderFixtureFrame(t, capturedState{
			found: state,
			theme: &resolvedTheme{config: config, revisions: revisions},
		}, frameFixtureAt)
	}
	before := render(base, ThemeRevisions{Installation: 1, Event: 1})
	hidden := render(effect, ThemeRevisions{Installation: 1, Event: 2})
	shown := render(accent, ThemeRevisions{Installation: 2, Event: 2})

	if before.Snapshot.Theme == hidden.Snapshot.Theme || hidden.Snapshot.Theme == shown.Snapshot.Theme {
		t.Errorf("Theme revisions did not change: %+v, %+v, %+v",
			before.Snapshot.Theme, hidden.Snapshot.Theme, shown.Snapshot.Theme)
	}
	for _, frame := range []Frame{before, hidden, shown} {
		proof := frameProof(frame)
		if proof.InstallationThemeRevision != int64(frame.Snapshot.Theme.Installation) ||
			proof.EventThemeRevision != int64(frame.Snapshot.Theme.Event) {
			t.Errorf("proof Theme revisions = %d/%d, frame = %+v",
				proof.InstallationThemeRevision, proof.EventThemeRevision, frame.Snapshot.Theme)
		}
	}
	if hidden.Digest != before.Digest {
		t.Error("a Theme change that the Display does not show changed the frame digest")
	}
	if shown.Digest == before.Digest {
		t.Error("a Theme color change did not change the frame digest")
	}
}
