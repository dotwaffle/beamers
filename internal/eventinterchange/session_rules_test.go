package eventinterchange_test

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/eventinterchange"
)

// TestImportChecksTheSessionRulesBeforeItCreatesTheEvent pins that the
// Event document import applies the whole Session rule set to each
// Session while it plans the import, before it creates the Event. Public
// details over the limit were an internal error at the first write.
func TestImportChecksTheSessionRulesBeforeItCreatesTheEvent(t *testing.T) {
	storage, actor, sourceEventID := publishedSourceEvent(t)
	service, err := eventinterchange.New(storage, time.Now)
	if err != nil {
		t.Fatalf("create Event Interchange service: %v", err)
	}
	exported, err := service.Export(t.Context(), actor, eventinterchange.ExportInput{
		EventID: sourceEventID, CommandID: "export-for-session-rules",
	})
	if err != nil {
		t.Fatalf("export source Event: %v", err)
	}
	var document map[string]any
	if err = json.Unmarshal(exported.Document, &document); err != nil {
		t.Fatalf("decode exported document: %v", err)
	}
	sessions, _ := document["sessions"].([]any)
	if len(sessions) == 0 {
		t.Fatal("exported document has no Session")
	}
	first, isObject := sessions[0].(map[string]any)
	if !isObject {
		t.Fatal("exported Session is not an object")
	}
	first["public_details"] = strings.Repeat("p", 10001)
	ref, _ := first["ref"].(string)
	invalid, err := json.Marshal(document)
	if err != nil {
		t.Fatalf("encode invalid document: %v", err)
	}
	// The refusal names the Session and the rule, also on replay.
	for _, step := range []string{"first", "replayed"} {
		_, err = service.Import(t.Context(), actor, eventinterchange.ImportInput{
			Document: invalid, ReviewFingerprint: fingerprintForTest(invalid), CommandID: "import-long-details",
		})
		var validation *eventinterchange.ValidationError
		if !errors.As(err, &validation) || validation.Field != "sessions.public_details" ||
			!errors.Is(err, eventinterchange.ErrInvalidDocument) || ref == "" || validation.SessionRef != ref ||
			validation.Rule != "public_details" || !slices.Equal(validation.Facts, []string{"public_details"}) {
			t.Fatalf("%s Import of a Session over the details limit = %#v, want a sessions.public_details refusal of Session %q",
				step, validation, ref)
		}
	}
	imported, err := service.Import(t.Context(), actor, eventinterchange.ImportInput{
		Document: exported.Document, ReviewFingerprint: fingerprintForTest(exported.Document),
		CommandID: "import-after-session-rules",
	})
	if err != nil || imported.EventID != sourceEventID+1 {
		t.Fatalf("valid Import = %+v, %v, want the next Event ID, so the refusal created no Event", imported, err)
	}
}
