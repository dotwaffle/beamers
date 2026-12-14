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
// it. A marker is the name of an ent setter, or the ent client and builder
// pair, or a raw SQL fragment.
var revealCoverageWriters = map[string][]string{
	// Session lifecycle: Start, End, Cancel and Reinstate.
	"SetLifecycle": {"CancelSession", "EndSession", "ReinstateSession", "StartSession"},
	// Competition Start makes a Session Run.
	"SetActualStart":    {"StartSession"},
	"SessionRun.Create": {"StartSession"},
	// The forecast Lanes and Locations of a Session.
	"SetForecastLocationIds":   {"ReinstateSession"},
	"ClearForecastLocationIds": {"publishSessionFacts"},
	"SetForecastLaneIds":       {"ReinstateSession"},
	"ClearForecastLaneIds":     {"publishSessionFacts"},
	// The Published routing facts.
	"SessionPublishedVersion.Create":  {"createSessionVersion"},
	"LanePublishedVersion.Create":     {"publishCreatedLane", "publishCreatedLaneFacts", "publishLaneFacts"},
	"LocationPublishedVersion.Create": {"publishCreatedLocation", "publishCreatedLocationFacts", "publishLocationFacts"},
	// The Prizegiving lock and the Active Event.
	"SetLocked":        {"LockPrizegivingPlan"},
	"SetActiveEventID": {"ActivateEvent"},
	// The consumers of a Program Channel.
	"DisplayAssignment.Create":      {"AssignDisplay"},
	"DisplayAssignment.Update":      nil,
	"DisplayAssignment.UpdateOne":   nil,
	"DisplayAssignment.UpdateOneID": {"AssignDisplay"},
	"DisplayAssignment.Delete":      nil,
	"DisplayAssignment.DeleteOne":   nil,
	"DisplayAssignment.DeleteOneID": nil,
	"SetViewKey":                    {"AssignDisplay"},
	// Technical Difficulties targets a Display Group.
	"SetDisplayGroupKeys": {"AssignDisplay", "GrantEventAccess"},
	// The Replace Overrides.
	"DisplayOverride.Create":           {"ActivatePriorityOverride", "activateDisplayOverride"},
	"SetClearedAt":                     {"ClearDisplayOverride", "activateDisplayOverride", "clearDegradedEmergencyAlert"},
	"DisplayOverride.Update":           nil,
	"DisplayOverride.UpdateOne":        nil,
	"DisplayOverride.UpdateOneID":      nil,
	"DisplayOverride.Delete":           nil,
	"DisplayOverride.DeleteOne":        nil,
	"DisplayOverride.DeleteOneID":      nil,
	"INSERT INTO display_overrides":    {"insertDegradedEmergencyAlert"},
	"UPDATE display_overrides":         nil,
	"UPDATE display_assignments":       nil,
	"UPDATE sessions":                  nil,
	"UPDATE installations":             nil,
	"UPDATE prizegivings SET locked":   nil,
	"DELETE FROM display_assignments":  nil,
	"DELETE FROM display_overrides":    nil,
	"DELETE FROM session_runs":         nil,
	"INSERT INTO display_assignments":  nil,
	"INSERT INTO session_runs":         nil,
	"INSERT INTO session_published_ve": nil,
}

// revealCoverageReconcilers are the functions that reconcile the Program
// Output Reveal of an Event.
var revealCoverageReconcilers = []string{
	"reconcileEmergencyRevealPauses",
	"reconcilePrizegivingRevealPauses",
}

// revealCoverageExempt lists the callers of a writer that cannot change
// the Replace coverage, with the reason.
var revealCoverageExempt = map[string]string{
	"ActivateStageMessage": "a Stage Message is an Overlay, and it clears only Stage Messages",
	"GrantEventAccess":     "it sets the Display Groups of an Event Grant, not of a Display Assignment",
}

// storeSource is the call graph of the store package. It keys functions
// and methods by name only, so it joins methods of the same name. A method
// value counts as a call.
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
	var functions []*ast.FuncDecl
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
				functions = append(functions, function)
				source.callees[function.Name.Name] = make(map[string]struct{})
			}
		}
	}
	for _, function := range functions {
		name := function.Name.Name
		ast.Inspect(function.Body, func(node ast.Node) bool {
			for _, marker := range nodeMarkers(node) {
				if _, listed := revealCoverageWriters[marker]; listed &&
					!slices.Contains(source.writers[marker], name) {
					source.writers[marker] = append(source.writers[marker], name)
				}
			}
			if callee := referencedName(node); callee != "" {
				if _, defined := source.callees[callee]; defined {
					source.callees[name][callee] = struct{}{}
					if source.callers[callee] == nil {
						source.callers[callee] = make(map[string]struct{})
					}
					source.callers[callee][name] = struct{}{}
				}
			}
			return true
		})
	}
	return source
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

// referencedName returns the function that node calls or refers to. A
// selector can be a call or a method value, so every selector counts.
func referencedName(node ast.Node) string {
	switch node := node.(type) {
	case *ast.SelectorExpr:
		return node.Sel.Name
	case *ast.CallExpr:
		if function, ok := node.Fun.(*ast.Ident); ok {
			return function.Name
		}
	}
	return ""
}

// reconciles reports whether name reaches a reconciler or is exempt, or
// whether every caller of name reconciles.
func (source storeSource) reconciles(name string, visiting map[string]bool) bool {
	if _, exempt := revealCoverageExempt[name]; exempt || source.reaches(name) {
		return true
	}
	callers := source.callers[name]
	if len(callers) == 0 || visiting[name] {
		return false
	}
	visiting[name] = true
	defer delete(visiting, name)
	for caller := range callers {
		if !source.reconciles(caller, visiting) {
			return false
		}
	}
	return true
}

func (source storeSource) reaches(name string) bool {
	seen := map[string]bool{name: true}
	queue := []string{name}
	for len(queue) > 0 {
		next := queue[0]
		queue = queue[1:]
		if slices.Contains(revealCoverageReconcilers, next) {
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
// a routing input or a Replace Override. Each one must reconcile the
// Program Output Reveal, or be called only from functions that do. A new
// writer must be added to the list and must reconcile.
func TestRevealCoverageWritersReconcile(t *testing.T) {
	t.Parallel()
	source := loadStoreSource(t)
	for _, marker := range slices.Sorted(maps.Keys(revealCoverageWriters)) {
		want := slices.Sorted(slices.Values(revealCoverageWriters[marker]))
		got := slices.Sorted(slices.Values(source.writers[marker]))
		if !slices.Equal(got, want) {
			t.Errorf("writers of %q = %v, want %v", marker, got, want)
		}
		for _, writer := range got {
			if !source.reconciles(writer, make(map[string]bool)) {
				t.Errorf("writer %s of %q does not reconcile the Reveal coverage", writer, marker)
			}
		}
	}
}
