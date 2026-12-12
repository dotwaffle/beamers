package displays

import (
	"regexp"
	"strings"
	"testing"
)

var entryDigestPattern = regexp.MustCompile(`<main [^>]*data-frame-digest="([^"]*)"`)

// TestEntryDocumentNamesTheFrameItShows guards the entry adoption of ADR
// 0064. The entry document carries the digest of the frame that it shows,
// so the client keeps the entry main when its first frame is equivalent.
func TestEntryDocumentNamesTheFrameItShows(t *testing.T) {
	t.Parallel()

	for _, state := range frameFixtureStates() {
		t.Run(state.name, func(t *testing.T) {
			t.Parallel()
			frame := renderFixtureFrame(t, state.captured, frameFixtureAt)
			var page strings.Builder
			if err := DisplayPage(frame.Snapshot).Render(t.Context(), &page); err != nil {
				t.Fatalf("render entry document: %v", err)
			}
			rendered := page.String()
			if !strings.Contains(rendered, `data-markup-version="`+MarkupContractVersion+`"`) {
				t.Errorf("entry document does not name markup version %s", MarkupContractVersion)
			}
			if !strings.Contains(rendered, `data-server-time="2026-08-21T09:30:00.000Z"`) {
				t.Error("entry document does not carry the server time of its render")
			}
			match := entryDigestPattern.FindStringSubmatch(rendered)
			if match == nil {
				t.Fatal("entry main has no frame digest")
			}
			if match[1] != frame.Digest {
				t.Errorf("entry digest = %q, frame digest = %q", match[1], frame.Digest)
			}
			if strings.Contains(frame.Main, "data-frame-digest") {
				t.Error("unbound frame markup carries a frame digest")
			}
		})
	}
}

// TestClientBindsTheCurrentMarkupContract keeps the client and the server
// on one markup contract version.
func TestClientBindsTheCurrentMarkupContract(t *testing.T) {
	t.Parallel()

	want := `const bindingContractVersion = "` + MarkupContractVersion + `";`
	if !strings.Contains(string(ClientJavaScript), want) {
		t.Errorf("client.js does not bind markup contract %s", MarkupContractVersion)
	}
}
