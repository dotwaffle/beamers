package store

import (
	"strings"
	"testing"

	"github.com/dotwaffle/beamers/ent"
)

// TestCreationValueCoversEveryCreationFact pins that the Published value of
// every fact that a creation carries can be read from its creation
// evidence. The fact list comes from the update vocabulary, so a new
// field without a creationValue case fails here.
func TestCreationValueCoversEveryCreationFact(t *testing.T) {
	t.Parallel()
	facts := rundownDraftFacts{transaction: &CommandTx{}}
	for _, target := range []string{draftTargetLocation, draftTargetLane, draftTargetTrack, draftTargetSession} {
		keys := make([]string, 0)
		for _, field := range RundownDraftUpdateFields(target) {
			if !strings.HasPrefix(field, "add_") && !strings.HasPrefix(field, "remove_") {
				keys = append(keys, field)
			}
		}
		if target == draftTargetSession {
			for _, family := range []string{draftFactLanes, draftFactLocations, draftFactTracks} {
				keys = append(keys, family, family+":1")
			}
		}
		if len(keys) == 0 {
			t.Fatalf("%s has no update vocabulary", target)
		}
		creation := &ent.DraftChange{TargetType: target, FactKey: draftFactEntity, PayloadJSON: `{"version":1,"after":{}}`}
		for _, key := range keys {
			if !validRundownDraftFact(target, key) {
				t.Errorf("%s fact %q is not a valid Draft fact", target, key)
				continue
			}
			if _, err := facts.creationValue(creation, key); err != nil {
				t.Errorf("creationValue(%s, %q) = %v, want the creation value", target, key, err)
			}
		}
	}
}
