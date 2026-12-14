package store

import (
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"
)

// revealCoverageWriters lists, for each write that can change the Program
// Channel routing or the Replace coverage, the store functions that make
// it. A function is named Receiver.Method, or by its name when it has no
// receiver. A marker is the name of an ent setter, the pair of an ent client
// and its builder, or a raw SQL fragment. A setter marker matches the
// setter of every entity, so a function that sets the same field of
// another entity is a writer too, and it needs an exemption.
var revealCoverageWriters = map[string][]string{
	// Session lifecycle: Start, End, Cancel and Reinstate.
	"SetLifecycle": {
		"SessionsTx.CancelSession", "SessionsTx.EndSession",
		"SessionsTx.ReinstateSession", "SessionsTx.StartSession",
	},
	"SetNillableLifecycle": nil,
	// A Competition Start makes a Session Run.
	"SetActualStart":    {"SessionsTx.StartSession"},
	"SessionRun.Create": {"SessionsTx.StartSession"},
	// The forecast Lanes and Locations of a Session.
	"SetForecastLocationIds":    {"SessionsTx.ReinstateSession"},
	"ClearForecastLocationIds":  {"CommandTx.publishSessionFacts"},
	"AppendForecastLocationIds": nil,
	"SetForecastLaneIds":        {"SessionsTx.ReinstateSession"},
	"ClearForecastLaneIds":      {"CommandTx.publishSessionFacts"},
	"AppendForecastLaneIds":     nil,
	// The Published routing facts.
	"SessionPublishedVersion.Create": {"CommandTx.createSessionVersion"},
	"LanePublishedVersion.Create": {
		"CommandTx.publishCreatedLane", "CommandTx.publishCreatedLaneFacts", "CommandTx.publishLaneFacts",
	},
	"LocationPublishedVersion.Create": {
		"CommandTx.publishCreatedLocation", "CommandTx.publishCreatedLocationFacts",
		"CommandTx.publishLocationFacts",
	},
	// The Locations and Lanes of a Published Session, and changes to the
	// Published versions.
	"AddLaneIDs":                           {"CommandTx.applySessionDraftFact", "CommandTx.createSessionDraft", "CommandTx.createSessionVersion", "CommandTx.updateSessionMemberships"},
	"AddLanes":                             {"CommandTx.draftOverlaps", "CommandTx.updateSessionMemberships", "CommandTx.validateDraftReferences", "sessionDraftProspect.apply"},
	"AddLocationIDs":                       {"CommandTx.applySessionDraftFact", "CommandTx.createSessionDraft", "CommandTx.createSessionVersion", "CommandTx.updateSessionMemberships"},
	"AddLocations":                         {"CommandTx.draftOverlaps", "CommandTx.updateSessionMemberships", "CommandTx.validateDraftReferences", "sessionDraftProspect.apply"},
	"ClearLanes":                           {"CommandTx.applySessionDraftFact"},
	"ClearLocations":                       {"CommandTx.applySessionDraftFact"},
	"RemoveLaneIDs":                        {"CommandTx.applySessionDraftFact", "CommandTx.updateSessionMemberships"},
	"RemoveLanes":                          {"CommandTx.draftOverlaps", "CommandTx.updateSessionMemberships", "CommandTx.validateDraftReferences", "sessionDraftProspect.apply"},
	"RemoveLocationIDs":                    {"CommandTx.applySessionDraftFact", "CommandTx.updateSessionMemberships"},
	"RemoveLocations":                      {"CommandTx.draftOverlaps", "CommandTx.updateSessionMemberships", "CommandTx.validateDraftReferences", "sessionDraftProspect.apply"},
	"SessionPublishedVersion.Update":       nil,
	"SessionPublishedVersion.UpdateOne":    nil,
	"SessionPublishedVersion.UpdateOneID":  nil,
	"SessionPublishedVersion.Delete":       nil,
	"SessionPublishedVersion.DeleteOne":    nil,
	"SessionPublishedVersion.DeleteOneID":  nil,
	"LanePublishedVersion.Update":          nil,
	"LanePublishedVersion.UpdateOne":       nil,
	"LanePublishedVersion.UpdateOneID":     nil,
	"LanePublishedVersion.Delete":          nil,
	"LanePublishedVersion.DeleteOne":       nil,
	"LanePublishedVersion.DeleteOneID":     nil,
	"LocationPublishedVersion.Update":      nil,
	"LocationPublishedVersion.UpdateOne":   nil,
	"LocationPublishedVersion.UpdateOneID": nil,
	"LocationPublishedVersion.Delete":      nil,
	"LocationPublishedVersion.DeleteOne":   nil,
	"LocationPublishedVersion.DeleteOneID": nil,
	// The inverse edges, from a Location or a Lane to the Published Session
	// versions.
	"AddSessionPublishedVersionIDs":    nil,
	"AddSessionPublishedVersions":      nil,
	"RemoveSessionPublishedVersionIDs": nil,
	"RemoveSessionPublishedVersions":   nil,
	"ClearSessionPublishedVersions":    nil,
	// The Prizegiving lock and the Active Event.
	"SetLocked":                {"ResultsTx.LockPrizegivingPlan"},
	"SetNillableLocked":        nil,
	"SetActiveEventID":         {"EventsTx.ActivateEvent"},
	"SetNillableActiveEventID": nil,
	"ClearActiveEventID":       nil,
	"SetActiveEvent":           nil,
	"ClearActiveEvent":         nil,
	// The consumers of a Program Channel and their Locations.
	"DisplayAssignment.Create":      {"DisplaysTx.AssignDisplay"},
	"DisplayAssignment.CreateBulk":  nil,
	"DisplayAssignment.Update":      nil,
	"DisplayAssignment.UpdateOne":   nil,
	"DisplayAssignment.UpdateOneID": {"DisplaysTx.AssignDisplay"},
	"DisplayAssignment.Delete":      nil,
	"DisplayAssignment.DeleteOne":   nil,
	"DisplayAssignment.DeleteOneID": nil,
	"SetViewKey":                    {"DisplaysTx.AssignDisplay"},
	"SetNillableViewKey":            nil,
	"SetLocationID": {
		"CommandTx.EditDraft", "CommandTx.applyLaneDraftFact",
		"CommandTx.publishCreatedLane", "CommandTx.publishCreatedLaneFacts",
		"CommandTx.publishCreatedLocation", "CommandTx.publishCreatedLocationFacts",
		"CommandTx.publishLaneFacts", "CommandTx.publishLocationFacts",
		"CommandTx.updateLaneDraft", "DisplaysTx.AssignDisplay",
	},
	"SetNillableLocationID": nil,
	"SetLocation":           nil,
	"ClearLocation":         nil,
	// Technical Difficulties targets a Display Group.
	"SetDisplayGroupKeys":    {"DisplaysTx.AssignDisplay", "EventsTx.GrantEventAccess"},
	"AppendDisplayGroupKeys": nil,
	"ClearDisplayGroupKeys":  nil,
	// The Replace Overrides.
	"DisplayOverride.Create":     {"CommandTx.activateDisplayOverride", "DisplaysTx.ActivatePriorityOverride"},
	"DisplayOverride.CreateBulk": nil,
	"SetClearedAt": {
		"CommandTx.activateDisplayOverride", "CommandTx.clearDegradedEmergencyAlert",
		"DisplaysTx.ClearDisplayOverride",
	},
	"SetNillableClearedAt":             nil,
	"ClearClearedAt":                   nil,
	"DisplayOverride.Update":           nil,
	"DisplayOverride.UpdateOne":        nil,
	"DisplayOverride.UpdateOneID":      nil,
	"DisplayOverride.Delete":           nil,
	"DisplayOverride.DeleteOne":        nil,
	"DisplayOverride.DeleteOneID":      nil,
	"INSERT INTO display_overrides":    {"CommandTx.insertDegradedEmergencyAlert"},
	"UPDATE display_overrides":         nil,
	"UPDATE display_assignments":       nil,
	"UPDATE sessions":                  nil,
	"UPDATE installations":             nil,
	"UPDATE prizegivings":              nil,
	"DELETE FROM display_assignments":  nil,
	"DELETE FROM display_overrides":    nil,
	"DELETE FROM session_runs":         nil,
	"INSERT INTO display_assignments":  nil,
	"INSERT INTO session_runs":         nil,
	"INSERT INTO session_published_ve": nil,
}

// revealCoverageReconcilers are the functions that reconcile the Program
// Output Reveal of an Event. Only a call of one counts.
var revealCoverageReconcilers = []string{
	"CommandTx.reconcileEmergencyRevealPauses",
	"CommandTx.reconcilePrizegivingRevealPauses",
}

// revealCoverageRequired lists the writers that must reconcile, though no
// marker finds them.
var revealCoverageRequired = map[string]string{
	"ProgramTx.ApplyPrizegivingResultAction": "a Reveal that starts under full coverage starts paused",
}

// revealCoverageExempt lists the writers, and the callers of a writer,
// that cannot change the Replace coverage, with the reason.
var revealCoverageExempt = map[string]string{
	"DisplaysTx.ActivateStageMessage": "a Stage Message is an Overlay, and it clears only Stage Messages",
	"EventsTx.GrantEventAccess":       "it sets the Display Groups of an Event Grant, not of a Display Assignment",
	"CommandTx.EditDraft":             "it sets the Location of a Draft, and only a Publish changes routing",
	"CommandTx.applyLaneDraftFact":    "it sets the Location of a Lane Draft, and only a Publish changes routing",
	"CommandTx.updateLaneDraft":       "it sets the Location of a Lane Draft, and only a Publish changes routing",
	"CommandTx.applySessionDraftFact": "it sets the Locations and Lanes of a Session Draft, and only a Publish changes routing",
	"sessionDraftProspect.apply":      "it sets the Locations and Lanes of an unsaved Session Draft prospect",
}

// storeSource is the call graph of the store package. It has these
// limits:
//   - A call resolves by name. A method call reaches each method of that
//     name, whatever its receiver.
//   - A call inside a function literal does not count, because the
//     literal can be left uncalled. A marker inside one counts.
//   - A helper in another package is not visible. A writer in another
//     package that does not go through the store is not found.
//   - A client and builder marker matches only the selector chain. A writer
//     that stores an ent client in a local variable, such as
//     assignments := transaction.transaction.DisplayAssignment, and calls
//     assignments.DeleteOneID, is not found.
type storeSource struct {
	writers map[string][]string
	callees map[string]map[string]struct{}
	callers map[string]map[string]struct{}
}

func loadStoreSource(t *testing.T) storeSource {
	t.Helper()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read the store package: %v", err)
	}
	source := storeSource{
		writers: make(map[string][]string),
		callees: make(map[string]map[string]struct{}),
		callers: make(map[string]map[string]struct{}),
	}
	fileSet := token.NewFileSet()
	functions := make(map[string]*ast.FuncDecl)
	byName := make(map[string][]string)
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, parseErr := parser.ParseFile(fileSet, name, nil, 0)
		if parseErr != nil {
			t.Fatalf("parse %s: %v", name, parseErr)
		}
		for _, declaration := range file.Decls {
			if function, ok := declaration.(*ast.FuncDecl); ok && function.Body != nil {
				key := functionKey(function)
				functions[key] = function
				byName[calleeName(function)] = append(byName[calleeName(function)], key)
				source.callees[key] = make(map[string]struct{})
			}
		}
	}
	for key, function := range functions {
		ast.Inspect(function.Body, func(node ast.Node) bool {
			for _, marker := range nodeMarkers(node) {
				if _, listed := revealCoverageWriters[marker]; listed &&
					!slices.Contains(source.writers[marker], key) {
					source.writers[marker] = append(source.writers[marker], key)
				}
			}
			return true
		})
		inspectCalls(function.Body, func(name string) {
			for _, callee := range byName[name] {
				source.callees[key][callee] = struct{}{}
				if source.callers[callee] == nil {
					source.callers[callee] = make(map[string]struct{})
				}
				source.callers[callee][key] = struct{}{}
			}
		})
	}
	return source
}

// functionKey names a function Receiver.Method, or by its name.
func functionKey(function *ast.FuncDecl) string {
	if function.Recv == nil || len(function.Recv.List) == 0 {
		return function.Name.Name
	}
	receiver := function.Recv.List[0].Type
	if star, ok := receiver.(*ast.StarExpr); ok {
		receiver = star.X
	}
	if ident, ok := receiver.(*ast.Ident); ok {
		return ident.Name + "." + function.Name.Name
	}
	return function.Name.Name
}

// calleeName is the name that a call of function uses: ".Method" for a
// method, so that only a selector call reaches it, or the bare name.
func calleeName(function *ast.FuncDecl) string {
	if function.Recv != nil {
		return "." + function.Name.Name
	}
	return function.Name.Name
}

// inspectCalls reports the name of each call in body: ".Method" for a
// selector call and the bare name for a call of an identifier. It does
// not enter a function literal.
func inspectCalls(body ast.Node, report func(name string)) {
	ast.Inspect(body, func(node ast.Node) bool {
		switch node := node.(type) {
		case *ast.FuncLit:
			return false
		case *ast.CallExpr:
			switch function := node.Fun.(type) {
			case *ast.Ident:
				report(function.Name)
			case *ast.SelectorExpr:
				report("." + function.Sel.Name)
			}
		}
		return true
	})
}

// nodeMarkers returns the markers that one node can match: the selector
// name, the pair of the last two selector names, or a SQL fragment.
func nodeMarkers(node ast.Node) []string {
	switch node := node.(type) {
	case *ast.SelectorExpr:
		markers := []string{node.Sel.Name}
		if inner, ok := node.X.(*ast.SelectorExpr); ok {
			markers = append(markers, inner.Sel.Name+"."+node.Sel.Name)
		}
		return markers
	case *ast.BasicLit:
		if node.Kind != token.STRING {
			return nil
		}
		text := strings.Join(strings.Fields(node.Value), " ")
		var markers []string
		for marker := range revealCoverageWriters {
			if strings.Contains(text, marker) {
				markers = append(markers, marker)
			}
		}
		return markers
	}
	return nil
}

// reconciles reports whether key calls a reconciler or is exempt, or
// whether every caller of key reconciles.
func (source storeSource) reconciles(key string, visiting map[string]bool) bool {
	if _, exempt := revealCoverageExempt[key]; exempt || source.reaches(key) {
		return true
	}
	callers := source.callers[key]
	if len(callers) == 0 || visiting[key] {
		return false
	}
	visiting[key] = true
	defer delete(visiting, key)
	for caller := range callers {
		if !source.reconciles(caller, visiting) {
			return false
		}
	}
	return true
}

// reaches reports whether key calls a reconciler, directly or through the
// functions that it calls.
func (source storeSource) reaches(key string) bool {
	seen := map[string]bool{key: true}
	queue := []string{key}
	for len(queue) > 0 {
		next := queue[0]
		queue = queue[1:]
		if next != key && slices.Contains(revealCoverageReconcilers, next) {
			return true
		}
		for callee := range source.callees[next] {
			if !seen[callee] {
				seen[callee] = true
				queue = append(queue, callee)
			}
		}
	}
	return false
}

// TestRevealCoverageWritersReconcile lists the store functions that write
// a routing input or a Replace Override. Each one must call a reconcile of
// the Program Output Reveal, or be called only from functions that do. A
// new writer must be added to the list and must reconcile.
func TestRevealCoverageWritersReconcile(t *testing.T) {
	t.Parallel()
	source := loadStoreSource(t)
	for _, marker := range slices.Sorted(maps.Keys(revealCoverageWriters)) {
		want := slices.Sorted(slices.Values(revealCoverageWriters[marker]))
		got := slices.Sorted(slices.Values(source.writers[marker]))
		if !slices.Equal(got, want) {
			t.Errorf("writers of %q = %#v, want %#v", marker, got, want)
		}
		for _, writer := range got {
			if !source.reconciles(writer, make(map[string]bool)) {
				t.Errorf("writer %s of %q does not reconcile the Reveal coverage", writer, marker)
			}
		}
	}
	for _, writer := range slices.Sorted(maps.Keys(revealCoverageRequired)) {
		if _, defined := source.callees[writer]; !defined {
			t.Errorf("required writer %s is not defined", writer)
		}
		if !source.reaches(writer) {
			t.Errorf("writer %s does not reconcile: %s", writer, revealCoverageRequired[writer])
		}
	}
}
