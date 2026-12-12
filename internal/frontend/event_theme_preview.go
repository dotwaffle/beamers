package frontend

import (
	"net/url"
	"strconv"
)

// EventThemeDisplayPreviewPath is the Display Theme Preview of one Event
// Theme Revision and Display variant.
func EventThemeDisplayPreviewPath(eventID, revisionID int, variant string) string {
	query := url.Values{"revision": {strconv.Itoa(revisionID)}, "variant": {variant}}
	return eventThemePath(eventID) + "/display-preview?" + query.Encode()
}
