package server

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"go.opentelemetry.io/otel/metric/noop"
	"go.opentelemetry.io/otel/propagation"
	tracenoop "go.opentelemetry.io/otel/trace/noop"

	"github.com/dotwaffle/beamers/internal/hostsocket"
	"github.com/dotwaffle/beamers/internal/operations"
	"github.com/dotwaffle/beamers/internal/store"
)

// TestRunAcceptsHostCommandsWhileItHoldsTheInstallationLock proves the path
// that ADR 0066 decides for a running service. The offline path is refused
// because the service holds the lock, and the socket executes the command.
func TestRunAcceptsHostCommandsWhileItHoldsTheInstallationLock(t *testing.T) {
	t.Parallel()
	// A Unix-domain socket address has a short length limit, which the path
	// of t.TempDir can exceed.
	root, err := os.MkdirTemp("", "hc") //nolint:usetesting // See the comment above.
	if err != nil {
		t.Fatalf("create data directory root: %v", err)
	}
	t.Cleanup(func() {
		if removeErr := os.RemoveAll(root); removeErr != nil {
			t.Errorf("remove data directory root: %v", removeErr)
		}
	})
	if !hostsocket.Supported() {
		t.Skip("this platform cannot verify the user of a peer")
	}
	// Probe for Unix-domain sockets apart from the service, so a service that
	// creates no socket fails this test and does not skip it.
	var listenConfig net.ListenConfig
	probe, probeErr := listenConfig.Listen(t.Context(), "unix", filepath.Join(root, "probe.sock"))
	if errors.Is(probeErr, syscall.EPERM) {
		t.Skip("this environment forbids Unix-domain sockets")
	}
	if probeErr != nil {
		t.Fatalf("probe Unix-domain sockets: %v", probeErr)
	}
	if closeErr := probe.Close(); closeErr != nil {
		t.Fatalf("close socket probe: %v", closeErr)
	}
	dataDir := filepath.Join(root, "d")
	if err = operations.Initialize(t.Context(), dataDir); err != nil {
		t.Fatalf("initialize installation: %v", err)
	}
	address := reserveTCPAddress(t)
	ctx, cancel := context.WithCancel(t.Context())
	result := make(chan error, 1)
	go func() {
		result <- Run(ctx, Config{
			DataDir: dataDir, ListenAddress: address,
			BuildVersion: "test", ShutdownTimeout: 5 * time.Second,
			Logger:         slog.New(slog.DiscardHandler),
			TracerProvider: tracenoop.NewTracerProvider(),
			MeterProvider:  noop.NewMeterProvider(),
			Propagator:     propagation.TraceContext{},
		})
	}()
	stopped := false
	stop := func() {
		if stopped {
			return
		}
		stopped = true
		cancel()
		if runErr := <-result; runErr != nil && !errors.Is(runErr, context.Canceled) {
			t.Errorf("run server: %v", runErr)
		}
	}
	t.Cleanup(stop)
	waitForReady(t, address)
	if _, statErr := os.Stat(hostsocket.Path(dataDir)); statErr != nil {
		t.Fatalf("the service created no host socket: %v", statErr)
	}

	offlineErr := operations.RunHostCommandOffline(t.Context(), dataDir, func(
		context.Context, hostsocket.Commands, string,
	) error {
		t.Error("the offline path ran while the service held the installation lock")
		return nil
	})
	if !errors.Is(offlineErr, store.ErrInstallationInUse) {
		t.Fatalf("offline host command error = %v, want %v", offlineErr, store.ErrInstallationInUse)
	}

	client := hostsocket.NewClient(dataDir)
	issued, err := client.RecoverAccount(t.Context(), hostsocket.RecoverRequest{Account: "Ada", Create: true})
	if err != nil {
		t.Fatalf("host recovery through the socket: %v", err)
	}
	if issued.Token == "" || !issued.Created || issued.Handle != "ada" {
		t.Fatalf("host recovery result = %+v", issued)
	}
	var refusal *hostsocket.CommandError
	if _, err = client.GrantAdministrator(
		t.Context(), hostsocket.GrantRequest{Account: "nobody"},
	); !errors.As(err, &refusal) {
		t.Fatalf("grant for a missing Account error = %v, want a refusal", err)
	}

	stop()
	// The socket file stays after a shutdown, and nothing listens on it.
	if _, err = client.RecoverAccount(
		t.Context(), hostsocket.RecoverRequest{Account: "ada"},
	); !errors.Is(err, hostsocket.ErrNotServing) {
		t.Fatalf("host command after shutdown error = %v, want %v", err, hostsocket.ErrNotServing)
	}
}

// TestHostCommandsRefuseWhileAuthorityCannotChange proves the limit of ADR
// 0066: no change of authority in Maintenance Mode or during a shutdown.
func TestHostCommandsRefuseWhileAuthorityCannotChange(t *testing.T) {
	t.Parallel()
	application, _, installation, _ := newDiagnosticsTestApplication(
		t, &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 8080},
	)
	request := hostsocket.RecoverRequest{Account: "Grace", Create: true}

	if _, err := application.RecoverAccount(t.Context(), "uid 0 (root)", request); err != nil {
		t.Fatalf("host recovery on a healthy installation: %v", err)
	}

	application.beginShutdown()
	if _, err := application.RecoverAccount(
		t.Context(), "uid 0 (root)", request,
	); !errors.Is(err, hostsocket.ErrUnavailable) {
		t.Fatalf("host recovery during shutdown error = %v, want %v", err, hostsocket.ErrUnavailable)
	}

	application.setUnavailable(installation)
	if _, err := application.GrantAdministrator(
		t.Context(), "uid 0 (root)", hostsocket.GrantRequest{Account: "grace"},
	); !errors.Is(err, hostsocket.ErrUnavailable) {
		t.Fatalf("host grant in Maintenance Mode error = %v, want %v", err, hostsocket.ErrUnavailable)
	}
}

// TestRestoreWaitsForARunningHostCommand proves that a host command is a
// tracked request: a Restore cancels it and waits for it before it closes
// storage, and admits no new host command.
func TestRestoreWaitsForARunningHostCommand(t *testing.T) {
	t.Parallel()
	application, _, _, _ := newDiagnosticsTestApplication(
		t, &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 8080},
	)
	commandContext, _, finish, err := application.beginHostCommand(t.Context())
	if err != nil {
		t.Fatalf("begin host command: %v", err)
	}

	restoreReady := make(chan error, 1)
	go func() {
		_, beginErr := application.beginRestore(t.Context())
		restoreReady <- beginErr
	}()
	select {
	case <-commandContext.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the Restore did not cancel the running host command")
	}
	select {
	case beginErr := <-restoreReady:
		t.Fatalf("the Restore did not wait for the host command: %v", beginErr)
	case <-time.After(50 * time.Millisecond):
	}
	if _, _, _, admitErr := application.beginHostCommand(t.Context()); !errors.Is(admitErr, hostsocket.ErrUnavailable) {
		t.Fatalf("host command during a Restore error = %v, want %v", admitErr, hostsocket.ErrUnavailable)
	}

	finish()
	select {
	case beginErr := <-restoreReady:
		if beginErr != nil {
			t.Fatalf("begin Restore: %v", beginErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the Restore did not continue after the host command finished")
	}
}

// TestCloseWaitsForARunningHostCommand proves that a shutdown without a
// drain, as after a serve failure, cancels a running host command and waits
// for it before it closes storage.
func TestCloseWaitsForARunningHostCommand(t *testing.T) {
	t.Parallel()
	application, _, _, _ := newDiagnosticsTestApplication(
		t, &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 8080},
	)
	application.config.ShutdownTimeout = 30 * time.Second
	commandContext, _, finish, err := application.beginHostCommand(t.Context())
	if err != nil {
		t.Fatalf("begin host command: %v", err)
	}
	closed := make(chan error, 1)
	go func() { closed <- application.Close() }()
	select {
	case <-commandContext.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the shutdown did not cancel the running host command")
	}
	select {
	case closeErr := <-closed:
		t.Fatalf("the shutdown did not wait for the host command: %v", closeErr)
	case <-time.After(50 * time.Millisecond):
	}
	finish()
	select {
	case closeErr := <-closed:
		if closeErr != nil {
			t.Fatalf("close application: %v", closeErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the shutdown did not continue after the host command finished")
	}
}

// TestRestoreThatFinishesAfterAShutdownAdmitsNothing proves that the shutdown
// state is permanent: a Restore that completes later does not open the
// installation for requests or host commands.
func TestRestoreThatFinishesAfterAShutdownAdmitsNothing(t *testing.T) {
	t.Parallel()
	application, _, _, _ := newDiagnosticsTestApplication(
		t, &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 8080},
	)
	_ = application.runRestoreMaintenance(t.Context(), func() error {
		// The shutdown starts while the Restore holds the installation.
		application.beginShutdown()
		return nil
	})
	application.mu.Lock()
	accepting, maintenance := application.accepting, application.maintenance
	application.mu.Unlock()
	if accepting || !maintenance {
		t.Fatalf("after a Restore that outlived a shutdown: accepting %t, maintenance %t", accepting, maintenance)
	}
	if _, _, _, err := application.beginHostCommand(t.Context()); !errors.Is(err, hostsocket.ErrUnavailable) {
		t.Fatalf("host command after a shutdown error = %v, want %v", err, hostsocket.ErrUnavailable)
	}
}

// TestRestoreThatTimesOutAfterAShutdownAdmitsNothing proves that a Restore
// which gives up its wait for running requests keeps the shutdown state.
func TestRestoreThatTimesOutAfterAShutdownAdmitsNothing(t *testing.T) {
	t.Parallel()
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
	// Wait until the Restore has entered Maintenance Mode.
	for range 500 {
		application.mu.Lock()
		restoring := application.restoring
		application.mu.Unlock()
		if restoring {
			break
		}
		time.Sleep(time.Millisecond)
	}
	application.beginShutdown()
	cancel()
	if beginErr := <-restoreDone; beginErr == nil {
		t.Fatal("the canceled Restore began")
	}
	application.mu.Lock()
	accepting, maintenance, rejectMutations := application.accepting, application.maintenance, application.rejectMutations
	application.mu.Unlock()
	if accepting || !maintenance || !rejectMutations {
		t.Fatalf(
			"after a Restore that timed out during a shutdown: accepting %t, maintenance %t, reject mutations %t",
			accepting, maintenance, rejectMutations,
		)
	}
}

// TestNothingIsAdmittedAfterAShutdownStarts checks the admission points
// themselves: with every other lifecycle flag cleared, a request, a host
// command, a Restore and an upgrade are all refused once a shutdown started.
func TestNothingIsAdmittedAfterAShutdownStarts(t *testing.T) {
	t.Parallel()
	application, _, _, _ := newDiagnosticsTestApplication(
		t, &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 8080},
	)
	application.beginShutdown()
	application.mu.Lock()
	application.accepting = true
	application.maintenance = false
	application.maintenanceKind = ""
	application.rejectMutations = false
	application.rejectStreams = false
	application.mu.Unlock()

	response := httptest.NewRecorder()
	application.ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", http.NoBody))
	if response.Code != http.StatusServiceUnavailable {
		t.Errorf("request after a shutdown started: status %d, want %d", response.Code, http.StatusServiceUnavailable)
	}
	if _, _, _, err := application.beginHostCommand(t.Context()); !errors.Is(err, hostsocket.ErrUnavailable) {
		t.Errorf("host command error = %v, want %v", err, hostsocket.ErrUnavailable)
	}
	if _, err := application.beginRestore(t.Context()); !errors.Is(err, errApplicationClosing) {
		t.Errorf("Restore error = %v, want %v", err, errApplicationClosing)
	}
	if _, err := application.applyPreparedUpgrade(t.Context(), operations.UpgradeApproval{}); !errors.Is(err, errApplicationClosing) {
		t.Errorf("upgrade error = %v, want %v", err, errApplicationClosing)
	}
}

// TestHostSocketDoesNotStartDuringARestore proves that a socket start which
// an earlier Restore delayed does not run while a later Restore holds the
// installation. That Restore stopped the socket to release the lock.
func TestHostSocketDoesNotStartDuringARestore(t *testing.T) {
	t.Parallel()
	if !hostsocket.Supported() {
		t.Skip("this platform cannot verify the user of a peer")
	}
	application, _, _, _ := newDiagnosticsTestApplication(
		t, &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 8080},
	)
	dataDir := application.config.DataDir
	application.hostSocket = hostsocket.NewServer(dataDir, application, slog.New(slog.DiscardHandler))
	t.Cleanup(func() { _ = application.hostSocket.Close() })
	if _, err := application.beginRestore(t.Context()); err != nil {
		t.Fatalf("begin Restore: %v", err)
	}
	application.listenForHostCommands(t.Context())
	if _, err := os.Lstat(hostsocket.Path(dataDir)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("host socket during a Restore: %v, want no socket", err)
	}
}
