package server

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	metricnoop "go.opentelemetry.io/otel/metric/noop"
	"go.opentelemetry.io/otel/propagation"
	tracenoop "go.opentelemetry.io/otel/trace/noop"

	"github.com/dotwaffle/beamers/internal/auth"
	"github.com/dotwaffle/beamers/internal/displaystream"
	"github.com/dotwaffle/beamers/internal/hostsocket"
	"github.com/dotwaffle/beamers/internal/operations"
	"github.com/dotwaffle/beamers/internal/store"
	"github.com/dotwaffle/beamers/internal/systemactor"
)

const upgradeTestPassword = "correct horse battery staple"

// TestRefusedUpgradeApprovalKeepsTheUpgradePrepared guards that the upgrade
// shell keeps its prepared upgrade when the upgrade refuses an approval. A
// preview then answers 200, and a complete approval applies the upgrade and
// starts the host socket. Each case breaks only one rule of the approval.
func TestRefusedUpgradeApprovalKeepsTheUpgradePrepared(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name     string
		blockers []string
		refused  func(digest string) map[string]any
		valid    func(digest string) map[string]any
		want     string
	}{
		{
			name: "wrong digest",
			refused: func(string) map[string]any {
				return upgradeApproval(strings.Repeat("0", 64), nil)
			},
			valid: func(digest string) map[string]any { return upgradeApproval(digest, nil) },
			want:  "does not match the exact preview",
		},
		{
			name: "missing acknowledgment",
			refused: func(digest string) map[string]any {
				return upgradeApproval(digest, map[string]any{"acknowledge_no_down_migration": false})
			},
			valid: func(digest string) map[string]any { return upgradeApproval(digest, nil) },
			want:  "no down migration exists",
		},
		{
			name:     "blank reason",
			blockers: []string{"Live Session"},
			refused: func(digest string) map[string]any {
				return upgradeApproval(digest, map[string]any{"force_live": true, "reason": "  \t "})
			},
			valid: func(digest string) map[string]any {
				return upgradeApproval(digest, map[string]any{
					"force_live": true, "reason": "planned maintenance",
				})
			},
			want: "mandatory reason",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			application, token := newPreparedUpgradeApplication(t, true, test.blockers)
			socket := hostsocket.Path(application.config.DataDir)
			requireNoHostSocket(t, socket, "before the apply")

			preview := serveUpgradeRoute(ctx, t, application, http.MethodGet, "/admin/upgrade", token, nil)
			if preview.Code != http.StatusOK {
				t.Fatalf("preview before the refusal = %d %q, want 200", preview.Code, preview.Body.String())
			}
			var plan operations.UpgradePlan
			if err := json.Unmarshal(preview.Body.Bytes(), &plan); err != nil || plan.PreviewDigest == "" {
				t.Fatalf("preview body = %q, %v; want a plan with a digest", preview.Body.String(), err)
			}

			refused := serveUpgradeRoute(ctx, t, application, http.MethodPost, "/admin/upgrade/apply",
				token, test.refused(plan.PreviewDigest))
			if refused.Code != http.StatusConflict || !strings.Contains(refused.Body.String(), test.want) {
				t.Fatalf("refused apply = %d %q, want 409 %q", refused.Code, refused.Body.String(), test.want)
			}
			requireNoHostSocket(t, socket, "after the refusal")
			requireUpgradeLocksHeld(ctx, t, application.config.DataDir)
			again := serveUpgradeRoute(ctx, t, application, http.MethodGet, "/admin/upgrade", token, nil)
			if again.Code != http.StatusOK || !bytes.Equal(again.Body.Bytes(), preview.Body.Bytes()) {
				t.Fatalf("preview after the refusal = %d %q, want 200 %q",
					again.Code, again.Body.String(), preview.Body.String())
			}

			applied := serveUpgradeRoute(ctx, t, application, http.MethodPost, "/admin/upgrade/apply",
				token, test.valid(plan.PreviewDigest))
			if applied.Code != http.StatusOK {
				t.Fatalf("apply after the refusal = %d %q, want 200", applied.Code, applied.Body.String())
			}
			var result operations.UpgradeResult
			if err := json.Unmarshal(applied.Body.Bytes(), &result); err != nil || result.BackupPath == "" {
				t.Fatalf("apply result = %q, %v; want a rollback Backup", applied.Body.String(), err)
			}
			application.mu.Lock()
			maintenance := application.maintenance
			application.mu.Unlock()
			if maintenance {
				t.Error("the application stays in maintenance after the upgrade")
			}
			requireHostSocketAccepts(ctx, t, socket)
		})
	}
}

// TestRefusedUpgradeDuringAShutdownClosesTheUpgrade guards that an apply
// that the upgrade refuses after a shutdown started closes the prepared
// upgrade. The shutdown can have read the field already, so the upgrade
// must not go back to the application. The test replaces applyUpgrade, so
// it does not run in parallel.
func TestRefusedUpgradeDuringAShutdownClosesTheUpgrade(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	application, _ := newPreparedUpgradeApplication(t, true, nil)
	previous := applyUpgrade
	applyUpgrade = func(
		ctx context.Context, upgrade *operations.Upgrade, approval operations.UpgradeApproval,
	) (operations.UpgradeResult, error) {
		application.beginShutdown()
		return upgrade.Apply(ctx, approval)
	}
	t.Cleanup(func() { applyUpgrade = previous })

	_, err := application.applyPreparedUpgrade(ctx, operations.UpgradeApproval{})
	if !errors.Is(err, operations.ErrUpgradeNotStarted) {
		t.Fatalf("apply without approval: error = %v, want %v", err, operations.ErrUpgradeNotStarted)
	}
	application.mu.Lock()
	kept, applying := application.upgrade, application.upgradeApplying
	application.mu.Unlock()
	if kept != nil || applying {
		t.Errorf("application after the refusal: upgrade %p, applying %t; want none", kept, applying)
	}
	installation, err := operations.OpenInstallation(ctx, application.config.DataDir)
	if err != nil {
		t.Fatalf("open the installation after the refusal: %v", err)
	}
	if err = installation.Close(); err != nil {
		t.Fatalf("close installation: %v", err)
	}
}

// TestFailedUpgradeReportsTheKeptFailedDatabase guards that an HTTP apply
// whose installed database fails validation names the kept failed database
// in its result and logs the path as a warning. The test reads the result
// through its own type, so that it also guards the JSON field name.
func TestFailedUpgradeReportsTheKeptFailedDatabase(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	application, token := newPreparedUpgradeApplication(t, true, nil)
	logs := breakInstalledUpgradeValidation(ctx, t, application)
	preview := serveUpgradeRoute(ctx, t, application, http.MethodGet, "/admin/upgrade", token, nil)
	var plan struct {
		PreviewDigest string `json:"preview_digest"`
	}
	if err := json.Unmarshal(preview.Body.Bytes(), &plan); err != nil {
		t.Fatalf("preview body = %q: %v", preview.Body.String(), err)
	}

	failed := serveUpgradeRoute(ctx, t, application, http.MethodPost, "/admin/upgrade/apply",
		token, upgradeApproval(plan.PreviewDigest, nil))
	var body struct {
		Result struct {
			FailedDatabase string `json:"failed_database"`
		} `json:"result"`
	}
	if err := json.Unmarshal(failed.Body.Bytes(), &body); err != nil || failed.Code != http.StatusConflict {
		t.Fatalf("failed apply = %d %q, %v; want 409 JSON", failed.Code, failed.Body.String(), err)
	}
	requireKeptFailedDatabaseReport(t, body.Result.FailedDatabase, logs.String())
}

// TestFailedAutomaticUpgradeReportsTheKeptFailedDatabase guards the
// automatic upgrade path, which Run takes for a plan that requires no
// approval. The apply logs the path of the kept failed database as a
// warning and names it in its result.
func TestFailedAutomaticUpgradeReportsTheKeptFailedDatabase(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	application, _ := newPreparedUpgradeApplication(t, false, nil)
	logs := breakInstalledUpgradeValidation(ctx, t, application)
	result, err := application.applyPreparedUpgrade(ctx, operations.UpgradeApproval{})
	if err == nil {
		t.Fatal("automatic upgrade with an invalid installed database succeeded")
	}
	requireKeptFailedDatabaseReport(t, result.FailedDatabase, logs.String())
}

// breakInstalledUpgradeValidation gives the source of the prepared upgrade a
// second installation identity after it opened. The installed database then
// fails the startup validation, and the upgrade rolls back. The function
// also sends the logs of the application to the returned buffer.
func breakInstalledUpgradeValidation(ctx context.Context, t *testing.T, application *application) *bytes.Buffer {
	t.Helper()
	logs := &bytes.Buffer{}
	application.config.Logger = slog.New(slog.NewTextHandler(logs, nil))
	database, err := sql.Open("sqlite", filepath.Join(application.config.DataDir, "beamers.db"))
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	_, err = database.ExecContext(ctx, "INSERT INTO installations (created_at) VALUES (CURRENT_TIMESTAMP)")
	if closeErr := database.Close(); err != nil || closeErr != nil {
		t.Fatalf("add second installation identity: %v, %v", err, closeErr)
	}
	return logs
}

// requireKeptFailedDatabaseReport proves that kept names an existing
// failed database, and that one warning line of logs gives its path.
func requireKeptFailedDatabaseReport(t *testing.T, kept, logs string) {
	t.Helper()
	if filepath.Base(kept) != "failed.db" {
		t.Fatalf("result names failed database %q, want a failed.db path", kept)
	}
	if _, err := os.Stat(kept); err != nil {
		t.Errorf("kept failed database: %v", err)
	}
	for line := range strings.Lines(logs) {
		if strings.Contains(line, "kept the failed database") && strings.Contains(line, kept) {
			if !strings.Contains(line, "level=WARN") {
				t.Errorf("failed database log line = %q, want level WARN", line)
			}
			return
		}
	}
	t.Errorf("log = %q, want the path of the kept failed database", logs)
}

// upgradeApproval returns an apply body that approves the plan with digest.
// The values of changes replace or add fields.
func upgradeApproval(digest string, changes map[string]any) map[string]any {
	body := map[string]any{
		"password":                      upgradeTestPassword,
		"approve_consequences":          true,
		"acknowledge_no_down_migration": true,
		"preview_digest":                digest,
	}
	maps.Copy(body, changes)
	return body
}

// newPreparedUpgradeApplication returns the upgrade shell of an installation
// with one Administrator. Its prepared upgrade has requiresApproval and
// blockers. The function also returns the session token of the
// Administrator.
func newPreparedUpgradeApplication(
	t *testing.T,
	requiresApproval bool,
	blockers []string,
) (*application, string) {
	t.Helper()
	dataDir := filepath.Join(t.TempDir(), "installation")
	if err := operations.Initialize(t.Context(), dataDir); err != nil {
		t.Fatalf("initialize installation: %v", err)
	}
	installation, err := operations.OpenInstallation(t.Context(), dataDir)
	if err != nil {
		t.Fatalf("open installation: %v", err)
	}
	bootstrapToken, err := installation.Authentication().Accounts().IssueBootstrap(t.Context())
	if err != nil {
		_ = installation.Close()
		t.Fatalf("issue bootstrap: %v", err)
	}
	session, err := installation.Authentication().Accounts().BootstrapAdministrator(
		t.Context(), bootstrapToken, "Administrator", upgradeTestPassword, auth.CrewSession,
	)
	if closeErr := installation.Close(); err != nil || closeErr != nil {
		t.Fatalf("bootstrap Administrator: %v, close: %v", err, closeErr)
	}
	streams := make([]*displaystream.Hub, 4)
	for index := range streams {
		if streams[index], err = displaystream.NewProcess(displaySubscriberQueueCapacity); err != nil {
			t.Fatalf("create stream: %v", err)
		}
	}
	upgrade, err := operations.PrepareCurrentSchemaUpgradeForTest(
		t.Context(), operations.OpenConfig{DataDir: dataDir}, requiresApproval, blockers,
	)
	if err != nil {
		t.Fatalf("prepare upgrade: %v", err)
	}
	logger := slog.New(slog.DiscardHandler)
	application, err := newUpgradeApplication(applicationConfig{
		Config: Config{
			DataDir: dataDir, AttachmentsDir: filepath.Join(dataDir, "attachments"),
			BuildVersion: "test", Logger: logger, ShutdownTimeout: 5 * time.Second,
			TracerProvider: tracenoop.NewTracerProvider(),
			MeterProvider:  metricnoop.NewMeterProvider(),
			Propagator:     propagation.TraceContext{},
		},
		ListenerAddress: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 8080},
		DisplayStream:   streams[0], ProgramStream: streams[1],
		ScheduleStream: streams[2], VotingStream: streams[3],
	}, upgrade)
	if err != nil {
		_ = upgrade.Close()
		t.Fatalf("start the upgrade shell: %v", err)
	}
	// Run starts the host socket of the upgrade shell in the same way.
	application.hostSocket = hostsocket.NewServer(dataDir, application, logger)
	application.listenForHostCommands(t.Context())
	t.Cleanup(func() {
		if closeErr := application.Close(); closeErr != nil {
			t.Errorf("close application: %v", closeErr)
		}
	})
	return application, session.Token
}

// serveUpgradeRoute sends one request with the session token to the
// application. A body is sent as JSON.
func serveUpgradeRoute(
	ctx context.Context,
	t *testing.T,
	application *application,
	method, path, token string,
	body map[string]any,
) *httptest.ResponseRecorder {
	t.Helper()
	var encoded []byte
	if body != nil {
		var err error
		if encoded, err = json.Marshal(body); err != nil {
			t.Fatalf("encode request: %v", err)
		}
	}
	request := httptest.NewRequestWithContext(ctx, method, path, bytes.NewReader(encoded))
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	request.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token})
	response := httptest.NewRecorder()
	application.ServeHTTP(response, request)
	return response
}

// requireUpgradeLocksHeld proves that the prepared upgrade still holds both
// locks of the installation: the exclusive access to its roots, and the
// installation lock of the store. It probes each lock alone.
func requireUpgradeLocksHeld(ctx context.Context, t *testing.T, dataDir string) {
	t.Helper()
	release, err := store.HoldExclusiveAccess(dataDir)
	if err == nil {
		_ = release()
	}
	if !errors.Is(err, store.ErrInstallationInUse) {
		t.Errorf("exclusive access after the refusal: error = %v, want %v", err, store.ErrInstallationInUse)
	}
	source, err := store.Open(systemactor.NewContext(ctx, systemactor.HostMaintenance), dataDir)
	if source != nil {
		_ = source.Close()
	}
	if !errors.Is(err, store.ErrInstallationInUse) {
		t.Errorf("store open after the refusal: error = %v, want %v", err, store.ErrInstallationInUse)
	}
}

// requireNoHostSocket proves that no host socket file exists. The upgrade
// shell has no installation, so it does not start the socket.
func requireNoHostSocket(t *testing.T, path, when string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("host socket %s: %v, want no socket", when, err)
	}
}

// requireHostSocketAccepts proves that the host socket accepts a
// connection. It does nothing on a platform without the host socket.
func requireHostSocketAccepts(ctx context.Context, t *testing.T, path string) {
	t.Helper()
	if !hostsocket.Supported() {
		return
	}
	var dialer net.Dialer
	connection, err := dialer.DialContext(ctx, "unix", path)
	if err != nil {
		t.Fatalf("host socket after the upgrade: %v", err)
	}
	if err = connection.Close(); err != nil {
		t.Fatalf("close host socket connection: %v", err)
	}
}
