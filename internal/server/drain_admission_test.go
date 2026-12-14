package server

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/operations"
	"github.com/dotwaffle/beamers/internal/prizegivingtest"
	"github.com/dotwaffle/beamers/internal/programcontrol"
)

// drainedCommandProbe is the path of a JSON command route. A mutation on it
// during the drain gets the shutdown maintenance answer.
const drainedCommandProbe = "/crew/program/7/take"

// requireDrainKept checks that the application still refuses mutations
// after an admission that came after the drain started.
func requireDrainKept(t *testing.T, application *application) {
	t.Helper()
	application.mu.Lock()
	rejectMutations, rejectStreams := application.rejectMutations, application.rejectStreams
	application.mu.Unlock()
	if !rejectMutations || !rejectStreams {
		t.Fatalf("after the admission: reject mutations %t, reject streams %t, want both", rejectMutations, rejectStreams)
	}
	if got, want := serveMaintenanceProbe(t, application, http.MethodPost, drainedCommandProbe), wantJSONMaintenance("shutdown"); got != want {
		t.Fatalf("POST %s after the admission = %+v, want %+v", drainedCommandProbe, got, want)
	}
}

// TestRestoreAdmissionKeepsTheDrain guards that a Restore which admits the
// reopened installation after the in-flight drain started keeps refusing
// mutations.
func TestRestoreAdmissionKeepsTheDrain(t *testing.T) {
	application, _, _, _ := newDiagnosticsTestApplication(
		t, &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 8080},
	)
	if err := application.runRestoreMaintenance(t.Context(), func() error {
		application.beginInFlightDrain()
		return nil
	}); err != nil {
		t.Fatalf("run Restore maintenance: %v", err)
	}
	requireDrainKept(t, application)
}

// TestAbortedRestoreKeepsTheDrain guards the abort branch of beginRestore:
// a Restore that gives up its wait after the drain started keeps refusing
// mutations.
func TestAbortedRestoreKeepsTheDrain(t *testing.T) {
	application, _, _, _ := newDiagnosticsTestApplication(
		t, &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 8080},
	)
	// A running host command keeps the Restore waiting.
	_, _, finish, err := application.beginHostCommand(t.Context())
	if err != nil {
		t.Fatalf("begin host command: %v", err)
	}
	defer finish()
	restoreContext, cancel := context.WithCancel(t.Context())
	restoreDone := make(chan error, 1)
	go func() {
		_, beginErr := application.beginRestore(restoreContext)
		restoreDone <- beginErr
	}()
	waitForRestoring(t, application)
	application.beginInFlightDrain()
	cancel()
	if beginErr := <-restoreDone; beginErr == nil {
		t.Fatal("the canceled Restore began")
	}
	requireDrainKept(t, application)
}

// TestUpgradeAdmissionKeepsTheDrain guards that an upgrade which admits the
// upgraded installation after the drain started keeps refusing mutations.
func TestUpgradeAdmissionKeepsTheDrain(t *testing.T) {
	application := newUpgradeAdmissionApplication(t)
	application.beginInFlightDrain()
	if _, err := application.applyPreparedUpgrade(t.Context(), operations.UpgradeApproval{}); err != nil {
		t.Fatalf("apply the prepared upgrade: %v", err)
	}
	requireDrainKept(t, application)
}

// waitForRestoring waits until a Restore has entered Maintenance Mode.
func waitForRestoring(t *testing.T, application *application) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		application.mu.Lock()
		restoring := application.restoring
		application.mu.Unlock()
		if restoring {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("the Restore did not enter Maintenance Mode")
}

// newUpgradeAdmissionApplication returns an application in upgrade
// maintenance whose prepared upgrade applies with no change. The
// installation is closed, so the upgrade admission opens it again.
func newUpgradeAdmissionApplication(t *testing.T) *application {
	t.Helper()
	application, _, installation, _ := newDiagnosticsTestApplication(
		t, &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 8080},
	)
	previous := applyUpgrade
	applyUpgrade = func(
		context.Context, *operations.Upgrade, operations.UpgradeApproval,
	) (operations.UpgradeResult, error) {
		return operations.UpgradeResult{}, nil
	}
	t.Cleanup(func() { applyUpgrade = previous })
	application.mu.Lock()
	application.installation = nil
	application.upgrade = &operations.Upgrade{}
	application.maintenance = true
	application.maintenanceKind = "upgrade"
	application.mu.Unlock()
	if err := installation.Close(); err != nil {
		t.Fatalf("close installation: %v", err)
	}
	return application
}

// reconcilerCalls counts the starts and the stops of the timed Reveal
// reconciler.
type reconcilerCalls struct {
	mu            sync.Mutex
	starts, stops int
}

func (calls *reconcilerCalls) counts() (int, int) {
	calls.mu.Lock()
	defer calls.mu.Unlock()
	return calls.starts, calls.stops
}

// recordReconciler replaces the start and the stop of the reconciler with
// counters until the test ends. No reconciler runs.
func recordReconciler(t *testing.T) *reconcilerCalls {
	t.Helper()
	calls := &reconcilerCalls{}
	previousStart, previousStop := startTimedReveals, stopTimedReveals
	t.Cleanup(func() { startTimedReveals, stopTimedReveals = previousStart, previousStop })
	startTimedReveals = func(*operations.Installation, programcontrol.TimedRevealConfig) {
		calls.mu.Lock()
		defer calls.mu.Unlock()
		calls.starts++
	}
	stopTimedReveals = func(*operations.Installation) {
		calls.mu.Lock()
		defer calls.mu.Unlock()
		calls.stops++
	}
	return calls
}

func newReconcilerTestApplication(t *testing.T) *application {
	t.Helper()
	application, _, _, _ := newDiagnosticsTestApplication(
		t, &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 8080},
	)
	return application
}

// abortRestore starts a Restore that waits for a host command, runs
// between, and cancels the Restore.
func abortRestore(t *testing.T, application *application, between func()) {
	t.Helper()
	_, _, finish, err := application.beginHostCommand(t.Context())
	if err != nil {
		t.Fatalf("begin host command: %v", err)
	}
	defer finish()
	restoreContext, cancel := context.WithCancel(t.Context())
	restoreDone := make(chan error, 1)
	go func() {
		_, beginErr := application.beginRestore(restoreContext)
		restoreDone <- beginErr
	}()
	waitForRestoring(t, application)
	between()
	cancel()
	if beginErr := <-restoreDone; beginErr == nil {
		t.Fatal("the canceled Restore began")
	}
}

// TestRestoreAdmissionStartsTheReconciler checks that each admission of an
// installation starts the reconciler.
func TestRestoreAdmissionStartsTheReconciler(t *testing.T) {
	t.Run("Restore", func(t *testing.T) {
		application := newReconcilerTestApplication(t)
		calls := recordReconciler(t)
		if err := application.runRestoreMaintenance(t.Context(), func() error { return nil }); err != nil {
			t.Fatalf("run Restore maintenance: %v", err)
		}
		if starts, stops := calls.counts(); starts != 1 || stops != 1 {
			t.Fatalf("starts = %d, stops = %d, want 1 and 1", starts, stops)
		}
	})
	t.Run("aborted Restore", func(t *testing.T) {
		application := newReconcilerTestApplication(t)
		calls := recordReconciler(t)
		abortRestore(t, application, func() {})
		if starts, _ := calls.counts(); starts != 1 {
			t.Fatalf("starts = %d, want 1", starts)
		}
	})
	t.Run("upgrade", func(t *testing.T) {
		application := newUpgradeAdmissionApplication(t)
		calls := recordReconciler(t)
		if _, err := application.applyPreparedUpgrade(t.Context(), operations.UpgradeApproval{}); err != nil {
			t.Fatalf("apply the prepared upgrade: %v", err)
		}
		if starts, _ := calls.counts(); starts != 1 {
			t.Fatalf("starts = %d, want 1", starts)
		}
	})
}

func TestDrainStopsTheReconciler(t *testing.T) {
	for name, begin := range map[string]func(*application){
		"in-flight drain": func(application *application) { application.beginInFlightDrain() },
		"shutdown":        (*application).beginShutdown,
	} {
		t.Run(name, func(t *testing.T) {
			application := newReconcilerTestApplication(t)
			calls := recordReconciler(t)
			begin(application)
			if _, stops := calls.counts(); stops != 1 {
				t.Fatalf("stops = %d, want 1", stops)
			}
		})
	}
}

func TestAdmissionDuringDrainStartsNoReconciler(t *testing.T) {
	requireNoStart := func(t *testing.T, calls *reconcilerCalls) {
		t.Helper()
		if starts, _ := calls.counts(); starts != 0 {
			t.Fatalf("starts = %d, want 0", starts)
		}
	}
	t.Run("Restore", func(t *testing.T) {
		application := newReconcilerTestApplication(t)
		calls := recordReconciler(t)
		if err := application.runRestoreMaintenance(t.Context(), func() error {
			application.beginInFlightDrain()
			return nil
		}); err != nil {
			t.Fatalf("run Restore maintenance: %v", err)
		}
		requireNoStart(t, calls)
	})
	t.Run("aborted Restore", func(t *testing.T) {
		application := newReconcilerTestApplication(t)
		calls := recordReconciler(t)
		abortRestore(t, application, func() { application.beginInFlightDrain() })
		requireNoStart(t, calls)
	})
	t.Run("upgrade", func(t *testing.T) {
		application := newUpgradeAdmissionApplication(t)
		calls := recordReconciler(t)
		application.beginInFlightDrain()
		if _, err := application.applyPreparedUpgrade(t.Context(), operations.UpgradeApproval{}); err != nil {
			t.Fatalf("apply the prepared upgrade: %v", err)
		}
		requireNoStart(t, calls)
	})
}

// TestChannelReadIsServedDuringTheDrain checks that the in-flight drain
// serves the Program channel read of a signed-in operator, because the read
// commits nothing. The timed Reveal of A completed and is not published, so
// a read that published it would change the evidence.
func TestChannelReadIsServedDuringTheDrain(t *testing.T) {
	clock := prizegivingtest.Start.Add(time.Minute)
	found := newTimedRevealApplication(t, newEventLog(), func() time.Time { return clock })
	fixture := found.fixture
	token := fixture.CrewSession(t, clock.Add(time.Hour))
	before := readEvidence(t, fixture)
	found.beginInFlightDrain()
	ceremony := fixture.Ceremonies[0].ID
	request := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
		fmt.Sprintf("/crew/program/%d/channel?event_id=%d", ceremony, fixture.EventID), http.NoBody)
	request.TLS = &tls.ConnectionState{}
	request.Header.Set(clientBuildHeader, "test")
	request.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token})
	response := httptest.NewRecorder()
	found.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("channel read during the drain = %d %s, want 200", response.Code, response.Body.String())
	}
	var answer programJSONChannelAnswer
	if err := json.Unmarshal(response.Body.Bytes(), &answer); err != nil {
		t.Fatalf("decode the channel read: %v", err)
	}
	output := answer.Channel.ProgramOutput
	if answer.Channel.SessionID != ceremony || output == nil || output.Result == nil ||
		output.Result.Status != "Revealed" {
		t.Fatalf("channel = %+v, want Ceremony %d with A Revealed on Program Output", answer.Channel, ceremony)
	}
	if after := readEvidence(t, fixture); after != before {
		t.Fatalf("evidence after the read = %+v, want %+v", after, before)
	}
}

// evidence is what a write by the channel read would change.
type evidence struct {
	receipts, audits, publications int
	states                         string
}

func readEvidence(t *testing.T, fixture *prizegivingtest.Fixture) evidence {
	t.Helper()
	return evidence{
		receipts:     fixture.Count(t, `SELECT count(*) FROM command_receipts`),
		audits:       fixture.Count(t, `SELECT count(*) FROM audit_entries`),
		publications: fixture.Count(t, `SELECT count(*) FROM results_publications`),
		states:       fmt.Sprintf("%+v", fixture.StoredStates(t, 0)),
	}
}
