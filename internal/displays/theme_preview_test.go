package displays

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/themevalue"
)

func renderThemePreview(t *testing.T, config themevalue.Config, variant string) string {
	t.Helper()
	document, err := ThemePreview(config, variant, frameFixtureAt)
	if err != nil {
		t.Fatalf("Theme Preview %s: %v", variant, err)
	}
	var page strings.Builder
	if err = document.Render(t.Context(), &page); err != nil {
		t.Fatalf("render Theme Preview %s: %v", variant, err)
	}
	return page.String()
}

// TestThemePreviewIsTheDisplayDocumentWithoutScript guards D1 of ADR 0064.
// Each variant renders the main of a Display frame with the previewed
// Theme, links the Display stylesheet, and loads no script. No Effect
// reaches it.
func TestThemePreviewIsTheDisplayDocumentWithoutScript(t *testing.T) {
	t.Parallel()
	config := themevalue.DefaultConfig()
	config.Effect = themevalue.EffectStarfield
	config.AccentColor = "#123456"
	for _, variant := range themevalue.EventVariants() {
		page := renderThemePreview(t, config, variant)
		for _, want := range []string{`<main class="display-view`, StylesheetPath(), "--display-signal:#123456"} {
			if !strings.Contains(page, want) {
				t.Errorf("%s preview does not contain %q", variant, want)
			}
		}
		for _, refused := range []string{"<script", "starfield", ClientJavaScriptPath()} {
			if strings.Contains(page, refused) {
				t.Errorf("%s preview contains %q", variant, refused)
			}
		}
	}
	if !strings.Contains(renderThemePreview(t, config, themevalue.VariantCompetitionOutput), "Sample Entry") {
		t.Error("Competition Output preview has no sample Program Output")
	}
	if !strings.Contains(renderThemePreview(t, config, themevalue.VariantEventOverview), "Opening Keynote") {
		t.Error("Event Overview preview has no sample Session")
	}
}

// TestThemePreviewFollowsTheRevisionAndIgnoresTheContrastCheck shows a
// changed Revision, and also a Draft that fails the contrast check of
// activation.
func TestThemePreviewFollowsTheRevisionAndIgnoresTheContrastCheck(t *testing.T) {
	t.Parallel()
	base := themevalue.DefaultConfig()
	changed := base
	changed.BackgroundColor = "#204060"
	if renderThemePreview(t, base, themevalue.VariantTimeline) == renderThemePreview(t, changed, themevalue.VariantTimeline) {
		t.Error("Theme Preview did not change with the Theme")
	}
	unreadable := base
	unreadable.TextColor, unreadable.BackgroundColor = "#777777", "#787878"
	if page := renderThemePreview(t, unreadable, themevalue.VariantLocationSignage); !strings.Contains(page, "--display-foreground:#777777") {
		t.Error("Theme Preview of a low-contrast Draft does not show its colors")
	}
}

func TestThemePreviewRefusesUnknownVariantsAndInvalidValues(t *testing.T) {
	t.Parallel()
	if _, err := ThemePreview(themevalue.DefaultConfig(), "stage-timer", time.Now()); !errors.Is(err, ErrUnknownThemeVariant) {
		t.Errorf("Stage Timer variant error = %v, want ErrUnknownThemeVariant", err)
	}
	invalid := themevalue.DefaultConfig()
	invalid.AccentColor = "red;}body{display:none"
	if _, err := ThemePreview(invalid, themevalue.VariantEventOverview, time.Now()); err == nil {
		t.Error("Theme Preview accepted a color that is not a color")
	}
}
