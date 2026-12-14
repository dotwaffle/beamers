package server

import (
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// displayIDList returns the comma-separated IDs from 1 to count.
func displayIDList(count int) string {
	ids := make([]string, 0, count)
	for id := 1; id <= count; id++ {
		ids = append(ids, strconv.Itoa(id))
	}
	return strings.Join(ids, ",")
}

// TestConfirmedDisplayIDsAcceptOnlyThePreviewForm pins the parser of the
// Display IDs of a Publish confirmation. It accepts an empty value, and
// comma-separated positive IDs, each once, up to the bound. It refuses any
// other character, an empty item, a repeated ID, a zero ID, and more IDs
// than the bound.
func TestConfirmedDisplayIDsAcceptOnlyThePreviewForm(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		value string
		want  []int
	}{
		{"", nil},
		{"7", []int{7}},
		{"3,1,20", []int{3, 1, 20}},
	} {
		got, err := confirmedDisplayIDs(test.value)
		if err != nil || !slices.Equal(got, test.want) {
			t.Errorf("confirmedDisplayIDs(%q) = %v, %v, want %v", test.value, got, err, test.want)
		}
	}
	if got, err := confirmedDisplayIDs(displayIDList(maxConfirmedDisplayIDs)); err != nil ||
		len(got) != maxConfirmedDisplayIDs {
		t.Errorf("confirmedDisplayIDs of %d IDs = %d IDs, %v", maxConfirmedDisplayIDs, len(got), err)
	}
	for _, value := range []string{
		"+1", "-1", " 1", "1 ", "1;2", "1a", "0x1", ",", "1,", ",1", "1,,2",
		"0", "1,0", "1,1", "2,1,2", "99999999999999999999",
		displayIDList(maxConfirmedDisplayIDs + 1),
	} {
		if got, err := confirmedDisplayIDs(value); err == nil {
			label := value
			if len(label) > 40 {
				label = label[:40] + "..."
			}
			t.Errorf("confirmedDisplayIDs(%q) = %d IDs, want an error", label, len(got))
		}
	}
}

// TestPublishFormCarriesManyDisplaysInOneValue pins that a Publish
// confirmation sends its Display IDs as one form value. A confirmation
// with more Displays than the form parameter limit of the server (10,000)
// reaches the Publish, which refuses it as stale, and is not refused as a
// bad request. A malformed list is a validation error.
func TestPublishFormCarriesManyDisplaysInOneValue(t *testing.T) {
	t.Parallel()
	fixture := openBackstageFormFixture(t)
	path := fmt.Sprintf("/backstage/events/%d/planning", fixture.eventID)
	post := func(commandID, displayIDs string) int {
		t.Helper()
		status, _ := fixture.postBackstageForm(t, path, url.Values{
			"action":               {"publish"},
			"command_id":           {commandID},
			"draft_revision":       {"0"},
			"published_revision":   {"0"},
			"change_id":            {"1"},
			"fingerprint":          {"stale"},
			"affected_display_ids": {displayIDs},
		})
		return status
	}
	if status := post("publish-many-displays", displayIDList(10001)); status != http.StatusConflict {
		t.Errorf("Publish with 10001 Display IDs: status = %d, want %d", status, http.StatusConflict)
	}
	for index, value := range []string{"1,,2", "1,1", "0", "+1"} {
		if status := post("publish-malformed-"+strconv.Itoa(index), value); status != http.StatusUnprocessableEntity {
			t.Errorf("Publish with Display IDs %q: status = %d, want %d", value, status, http.StatusUnprocessableEntity)
		}
	}
}
