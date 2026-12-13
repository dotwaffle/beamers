package server

import (
	"context"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/operations"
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
