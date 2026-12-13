package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/auth"
	"github.com/dotwaffle/beamers/internal/backup"
	"github.com/dotwaffle/beamers/internal/operations"
)

func TestParseLogLevel(t *testing.T) {
	for value, want := range map[string]slog.Level{
		"debug": slog.LevelDebug,
		"info":  slog.LevelInfo,
		"INFO":  slog.LevelInfo,
		"warn":  slog.LevelWarn,
		"error": slog.LevelError,
	} {
		got, err := parseLogLevel(value)
		if err != nil {
			t.Errorf("parseLogLevel(%q) error = %v", value, err)
			continue
		}
		if got != want {
			t.Errorf("parseLogLevel(%q) = %v, want %v", value, got, want)
		}
	}
	if _, err := parseLogLevel("verbose"); err == nil {
		t.Error("parseLogLevel(\"verbose\") unexpectedly succeeded")
	}
}

func TestWatchLogLevelSIGHUPTogglesDebug(t *testing.T) {
	var level slog.LevelVar
	level.Set(slog.LevelWarn)
	var logged bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logged, nil))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stop := watchLogLevelSIGHUP(ctx, watchLogLevelSIGHUPInput{
		Level:           &level,
		ConfiguredLevel: slog.LevelWarn,
		Logger:          logger,
	})
	defer stop()

	if err := syscall.Kill(syscall.Getpid(), syscall.SIGHUP); err != nil {
		t.Fatalf("send SIGHUP: %v", err)
	}
	waitForLevel(t, &level, slog.LevelDebug)

	if err := syscall.Kill(syscall.Getpid(), syscall.SIGHUP); err != nil {
		t.Fatalf("send SIGHUP: %v", err)
	}
	waitForLevel(t, &level, slog.LevelWarn)
}

func waitForLevel(t *testing.T, level *slog.LevelVar, want slog.Level) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if level.Level() == want {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("log level = %v, want %v", level.Level(), want)
}

func TestDemoTimelineUsesAnExplicitAnchor(t *testing.T) {
	anchor := time.Date(2026, 7, 30, 14, 37, 0, 0, time.FixedZone("test", 2*60*60))
	timeline := newDemoTimeline(anchor)

	eventNow := time.Date(2026, 7, 30, 12, 0, 0, 0, time.UTC)
	if !timeline.eventNow.Equal(eventNow) {
		t.Fatalf("demo Event now = %s, want %s", timeline.eventNow, eventNow)
	}
	if want := eventNow.Add(-4 * time.Hour); !timeline.dayOne().Equal(want) {
		t.Fatalf("demo day one = %s, want %s", timeline.dayOne(), want)
	}
	if want := eventNow.Add(-5 * time.Hour); !timeline.now().Equal(want) {
		t.Fatalf("initial demo seed clock = %s, want %s", timeline.now(), want)
	}
	timeline.advanceToEvent()
	if !timeline.now().Equal(eventNow) {
		t.Fatalf("advanced demo seed clock = %s, want %s", timeline.now(), eventNow)
	}
}

func TestServeCommandExportsItsTerminalError(t *testing.T) {
	exported := make(chan struct{}, 1)
	collector := httptest.NewServer(http.HandlerFunc(func(
		response http.ResponseWriter,
		request *http.Request,
	) {
		if request.URL.Path == "/v1/logs" {
			exported <- struct{}{}
		}
		response.WriteHeader(http.StatusOK)
	}))
	defer collector.Close()

	var stdout, stderr bytes.Buffer
	if code := run(
		t.Context(),
		[]string{
			"serve",
			"--otlp-endpoint", collector.URL,
			"--shutdown-timeout", "0",
		},
		&stdout,
		&stderr,
	); code != 1 {
		t.Fatalf("serve exit = %d, want 1; stderr = %s", code, stderr.String())
	}
	select {
	case <-exported:
	default:
		t.Fatal("serve terminal error was not exported")
	}
}

func TestLoadSceneIDConfigReadsSecretFromFile(t *testing.T) {
	secretFile := filepath.Join(t.TempDir(), "sceneid-secret")
	if err := os.WriteFile(secretFile, []byte("secret-value\r\n"), 0o600); err != nil {
		t.Fatalf("write SceneID secret: %v", err)
	}
	config, err := loadSceneIDConfig(
		"client-id",
		secretFile,
		"https://beamers.example/auth/federation/sceneid/callback",
		true,
	)
	if err != nil {
		t.Fatalf("load SceneID config: %v", err)
	}
	if config.ClientID != "client-id" ||
		config.ClientSecret != "secret-value" ||
		config.CallbackURL != "https://beamers.example/auth/federation/sceneid/callback" ||
		!config.AllowAccountCreation {
		t.Fatalf("SceneID config = %+v", config)
	}
}

func TestLoadSceneIDConfigRequiresCompleteCredentials(t *testing.T) {
	if _, err := loadSceneIDConfig("client-id", "", "", false); err == nil {
		t.Fatal("incomplete SceneID config accepted")
	}
	if _, err := loadSceneIDConfig("", "", "", true); err == nil {
		t.Fatal("SceneID creation policy without credentials accepted")
	}
}

func TestBackupCommandCreatesAndVerifiesSanitizedArchive(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "installation")
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	if code := run(
		t.Context(),
		[]string{"init", "--data-dir", dataDir},
		&stdout,
		&stderr,
	); code != 0 {
		t.Fatalf("initialize exit = %d, stderr = %s", code, stderr.String())
	}
	installation, err := operations.OpenInstallation(t.Context(), dataDir)
	if err != nil {
		t.Fatalf("open installation: %v", err)
	}
	bootstrapToken, err := installation.Authentication().Accounts().IssueBootstrap(t.Context())
	if err != nil {
		t.Fatalf("issue Administrator bootstrap: %v", err)
	}
	if _, err = installation.Authentication().Accounts().BootstrapAdministrator(
		t.Context(),
		bootstrapToken,
		"Administrator",
		"correct horse battery staple", auth.CrewSession); err != nil {
		t.Fatalf("bootstrap Administrator: %v", err)
	}
	if err = installation.Close(); err != nil {
		t.Fatalf("close installation: %v", err)
	}
	listenConfig := net.ListenConfig{}
	listener, err := listenConfig.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve native listener: %v", err)
	}
	listenAddress := listener.Addr().String()
	if err = listener.Close(); err != nil {
		t.Fatalf("release native listener: %v", err)
	}
	serveContext, cancelServe := context.WithCancel(t.Context())
	defer cancelServe()
	serveDone := make(chan int, 1)
	var serveStderr bytes.Buffer
	go func() {
		serveDone <- run(
			serveContext,
			[]string{
				"serve",
				"--data-dir", dataDir,
				"--listen", listenAddress,
				"--trusted-proxy", "127.0.0.1",
				"--insecure-crew",
				"--shutdown-timeout", "15s",
			},
			&bytes.Buffer{},
			&serveStderr,
		)
	}()
	waitForNativeReadiness(t, listenAddress, serveDone, &serveStderr)
	cancelServe()
	if code := <-serveDone; code != 0 {
		t.Fatalf("serve exit = %d, stderr = %s", code, serveStderr.String())
	}

	archivePath := filepath.Join(t.TempDir(), "installation.beamers-backup")
	stdout.Reset()
	stderr.Reset()
	if code := run(
		t.Context(),
		[]string{
			"backup",
			"--data-dir", dataDir,
			"--output", archivePath,
		},
		&stdout,
		&stderr,
	); code != 0 {
		t.Fatalf("backup exit = %d, stderr = %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "created Sanitized Backup") ||
		!strings.Contains(stdout.String(), archivePath) {
		t.Fatalf("backup output = %q", stdout.String())
	}

	stdout.Reset()
	stderr.Reset()
	if code := run(
		t.Context(),
		[]string{"backup", "verify", "--input", archivePath},
		&stdout,
		&stderr,
	); code != 0 {
		t.Fatalf("verify Backup exit = %d, stderr = %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "verified Sanitized Backup") ||
		!strings.Contains(stdout.String(), "format 3") {
		t.Fatalf("verify Backup output = %q", stdout.String())
	}
	verified, err := backup.Verify(t.Context(), archivePath)
	if err != nil {
		t.Fatalf("read verified Backup manifest: %v", err)
	}
	if verified.Configuration.ListenAddress != listenAddress ||
		verified.Configuration.ShutdownTimeout != 15*time.Second ||
		!verified.Configuration.InsecureCrew ||
		verified.Configuration.Version != 2 ||
		len(verified.Configuration.TrustedProxies) != 1 {
		t.Fatalf("effective native configuration = %+v", verified.Configuration)
	}
	// The receipt of version 2 does not record replication.
	receipt, err := os.ReadFile(filepath.Join(dataDir, ".beamers-service-configuration.json"))
	if err != nil {
		t.Fatalf("read configuration receipt: %v", err)
	}
	if bytes.Contains(receipt, []byte("replica")) {
		t.Fatalf("configuration receipt records replication: %s", receipt)
	}

	stdout.Reset()
	stderr.Reset()
	if code := run(
		t.Context(),
		[]string{
			"backup",
			"--data-dir", dataDir,
			"--output", archivePath,
		},
		&stdout,
		&stderr,
	); code == 0 {
		t.Fatal("second Backup unexpectedly replaced its output")
	}

	restoredDataDir := filepath.Join(t.TempDir(), "restored")
	stdout.Reset()
	stderr.Reset()
	if code := run(
		t.Context(),
		[]string{
			"restore",
			"--input", archivePath,
			"--data-dir", restoredDataDir,
			"--acknowledge-configuration-differences",
		},
		&stdout,
		&stderr,
	); code != 0 {
		t.Fatalf("Restore exit = %d, stderr = %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "restored Sanitized Backup") ||
		!strings.Contains(stderr.String(), "local certificate authority: none") {
		t.Fatalf("Restore output = %q, %q", stdout.String(), stderr.String())
	}
	restored, err := operations.OpenInstallation(t.Context(), restoredDataDir)
	if err != nil {
		t.Fatalf("reopen restored installation: %v", err)
	}
	if err = restored.Ready(t.Context()); err != nil {
		t.Fatalf("restored installation readiness: %v", err)
	}
	if _, err = restored.Authentication().Sessions().SignIn(
		t.Context(),
		"Administrator",
		"correct horse battery staple", auth.CrewSession); !errors.Is(err, auth.ErrAuthenticationFailed) {
		t.Fatalf("restored old credential error = %v", err)
	}
	restoredBootstrap, err := restored.Authentication().Accounts().IssueBootstrap(t.Context())
	if err != nil {
		t.Fatalf("issue restored bootstrap: %v", err)
	}
	if _, err = restored.Authentication().Accounts().BootstrapAdministrator(
		t.Context(),
		restoredBootstrap,
		"Administrator",
		"new correct horse battery staple", auth.CrewSession); err != nil {
		t.Fatalf("re-bootstrap restored Administrator: %v", err)
	}
	if err = restored.Close(); err != nil {
		t.Fatalf("close restored installation: %v", err)
	}

	stdout.Reset()
	stderr.Reset()
	if code := run(
		t.Context(),
		[]string{
			"restore",
			"--input", archivePath,
			"--data-dir", restoredDataDir,
		},
		&stdout,
		&stderr,
	); code == 0 {
		t.Fatal("second Restore unexpectedly replaced its target")
	}

	stdout.Reset()
	stderr.Reset()
	if code := run(
		t.Context(),
		[]string{
			"restore", "preview",
			"--input", archivePath,
			"--data-dir", restoredDataDir,
		},
		&stdout,
		&stderr,
	); code != 0 {
		t.Fatalf("preview replacement exit = %d, stderr = %s", code, stderr.String())
	}
	var plan backup.RestorePlan
	if err = json.Unmarshal(stdout.Bytes(), &plan); err != nil {
		t.Fatalf("decode replacement plan: %v", err)
	}
	if plan.JournalPath == "" ||
		plan.DataQuarantine == "" ||
		!plan.RequiresConfigurationAcknowledgment {
		t.Fatalf("replacement plan = %+v", plan)
	}

	stdout.Reset()
	stderr.Reset()
	if code := run(
		t.Context(),
		[]string{"restore", "cancel", "--journal", plan.JournalPath},
		&stdout,
		&stderr,
	); code == 0 {
		t.Fatal("unacknowledged prepared Restore unexpectedly canceled")
	}
	stdout.Reset()
	stderr.Reset()
	if code := run(
		t.Context(),
		[]string{
			"restore", "cancel",
			"--journal", plan.JournalPath,
			"--acknowledge-abandon-prepared",
		},
		&stdout,
		&stderr,
	); code != 0 {
		t.Fatalf("cancel prepared Restore exit = %d, stderr = %s", code, stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	if code := run(
		t.Context(),
		[]string{
			"restore", "preview",
			"--input", archivePath,
			"--data-dir", restoredDataDir,
		},
		&stdout,
		&stderr,
	); code != 0 {
		t.Fatalf("preview after cancellation exit = %d, stderr = %s", code, stderr.String())
	}
	if err = json.Unmarshal(stdout.Bytes(), &plan); err != nil {
		t.Fatalf("decode replacement plan after cancellation: %v", err)
	}

	stdout.Reset()
	stderr.Reset()
	if code := run(
		t.Context(),
		[]string{"restore", "apply", "--journal", plan.JournalPath},
		&stdout,
		&stderr,
	); code == 0 {
		t.Fatal("unacknowledged replacement unexpectedly applied")
	}
	stdout.Reset()
	stderr.Reset()
	if code := run(
		t.Context(),
		[]string{
			"restore", "apply",
			"--journal", plan.JournalPath,
			"--acknowledge-replacement",
			"--acknowledge-configuration-differences",
		},
		&stdout,
		&stderr,
	); code != 0 {
		t.Fatalf("apply replacement exit = %d, stderr = %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "restored Sanitized Backup") {
		t.Fatalf("replacement output = %q", stdout.String())
	}
}

func waitForNativeReadiness(
	t *testing.T,
	address string,
	serveDone <-chan int,
	stderr *bytes.Buffer,
) {
	t.Helper()
	client := &http.Client{Timeout: 100 * time.Millisecond}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case code := <-serveDone:
			t.Fatalf("serve exited before readiness with %d: %s", code, stderr.String())
		default:
		}
		request, err := http.NewRequestWithContext(
			t.Context(),
			http.MethodGet,
			"http://"+address+"/readyz",
			http.NoBody,
		)
		if err != nil {
			t.Fatalf("create readiness request: %v", err)
		}
		response, err := client.Do(request)
		if err == nil {
			_ = response.Body.Close()
			if response.StatusCode == http.StatusOK {
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("serve did not become ready")
}

// TestHelpRequestsSucceed proves that a request for help exits 0 and logs no
// failure, for the program and for each kind of command.
func TestHelpRequestsSucceed(t *testing.T) {
	tests := [][]string{
		{"-h"},
		{"help"},
		{"init", "-h"},
		{"bootstrap", "-h"},
		{"admin", "-h"},
		{"admin", "grant", "-h"},
		{"admin", "recover", "-h"},
		{"serve", "-h"},
		{"demo", "-h"},
		{"backup", "-h"},
		{"backup", "verify", "-h"},
		{"restore", "preview", "-h"},
		{"upgrade", "preview", "-h"},
		{"export-final-files", "preview", "-h"},
	}
	for _, args := range tests {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			if code := run(t.Context(), args, &stdout, &stderr); code != 0 {
				t.Errorf("exit code = %d, want 0", code)
			}
			if strings.Contains(stderr.String(), "command failed") {
				t.Errorf("help logged a failure: %s", stderr.String())
			}
			if stdout.Len()+stderr.Len() == 0 {
				t.Error("help wrote nothing")
			}
		})
	}
}

// TestAdminCommandsRunWhileTheServiceIsStopped proves the offline path of the
// host commands: a recovery prints a setup token once, and a refusal fails.
func TestAdminCommandsRunWhileTheServiceIsStopped(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "installation")
	var stdout, stderr bytes.Buffer
	if code := run(t.Context(), []string{"init", "--data-dir", dataDir}, &stdout, &stderr); code != 0 {
		t.Fatalf("init exit code = %d: %s", code, stderr.String())
	}

	tests := []struct {
		name       string
		args       []string
		wantCode   int
		wantStdout string
		wantStderr string
	}{
		{
			name:       "recover a missing Account",
			args:       []string{"admin", "recover", "--data-dir", dataDir, "--account", "ada"},
			wantCode:   1,
			wantStderr: "enabled Account not found",
		},
		{
			name:       "recover with a new Administrator",
			args:       []string{"admin", "recover", "--data-dir", dataDir, "--account", "Ada", "--create"},
			wantStdout: "Setup token for ada:",
		},
		{
			name:       "grant to an Administrator",
			args:       []string{"admin", "grant", "--data-dir", dataDir, "--account", "ada"},
			wantCode:   1,
			wantStderr: "administrator authority is unchanged",
		},
		{
			name:       "no Account named",
			args:       []string{"admin", "grant", "--data-dir", dataDir},
			wantCode:   1,
			wantStderr: "-account is required",
		},
		{
			name:       "unknown admin command",
			args:       []string{"admin", "revoke"},
			wantCode:   1,
			wantStderr: "unknown admin command",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			stdout.Reset()
			stderr.Reset()
			if code := run(t.Context(), test.args, &stdout, &stderr); code != test.wantCode {
				t.Fatalf("exit code = %d, want %d: %s", code, test.wantCode, stderr.String())
			}
			if !strings.Contains(stdout.String(), test.wantStdout) {
				t.Errorf("stdout = %q, want it to contain %q", stdout.String(), test.wantStdout)
			}
			if !strings.Contains(stderr.String(), test.wantStderr) {
				t.Errorf("stderr = %q, want it to contain %q", stderr.String(), test.wantStderr)
			}
		})
	}
}

func TestServeCommandValidatesTheTLSMode(t *testing.T) {
	tests := map[string]struct {
		flags []string
		want  string
	}{
		"unknown mode": {
			flags: []string{"--tls", "automatic"},
			want:  `unknown TLS mode \"automatic\"`,
		},
		"self-signed with a certificate file": {
			flags: []string{"--tls", "self-signed", "--tls-cert", "tls.crt", "--tls-key", "tls.key"},
			want:  "cannot be configured together",
		},
		"name without the self-signed mode": {
			flags: []string{"--tls-name", "beamers.venue.test"},
			want:  "apply only to the self-signed mode",
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			dataDir := filepath.Join(t.TempDir(), "installation")
			arguments := append([]string{"serve", "--data-dir", dataDir, "--listen", "127.0.0.1:0"}, test.flags...)
			var stdout, stderr bytes.Buffer
			// A configuration that is not refused starts a server. The
			// deadline stops it, and the test then fails.
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			if code := run(ctx, arguments, &stdout, &stderr); code != 1 {
				t.Fatalf("serve exit = %d, want 1; stderr = %s", code, stderr.String())
			}
			if !strings.Contains(stderr.String(), test.want) {
				t.Fatalf("serve stderr = %s, want %q", stderr.String(), test.want)
			}
			if _, err := os.Stat(dataDir); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("data directory after a refused configuration: %v", err)
			}
		})
	}
}

func TestPrintRestoreAuthorityShowsTheSourceAndTheWarning(t *testing.T) {
	var output bytes.Buffer
	printRestoreAuthority(&output, backup.AuthorityFromArchive, "the local certificate authority has expired")
	want := "local certificate authority: archive\nWARNING: the local certificate authority has expired\n"
	if output.String() != want {
		t.Fatalf("output = %q, want %q", output.String(), want)
	}
	output.Reset()
	printRestoreAuthority(&output, backup.AuthorityFromHost, "")
	if output.String() != "local certificate authority: host\n" {
		t.Fatalf("output without a warning = %q", output.String())
	}
}

func TestServeCommandValidatesTheScheduledBackup(t *testing.T) {
	tests := map[string]struct {
		flags []string
		mode  os.FileMode
		want  string
	}{
		"an interval without a directory": {
			flags: []string{"--backup-interval", "1h"},
			want:  "--backup-interval needs --backup-dir",
		},
		"retention without a directory": {
			flags: []string{"--backup-keep-last", "3", "--backup-sanitized"},
			want:  "--backup-keep-last, --backup-sanitized needs --backup-dir",
		},
		"an interval below one minute": {
			flags: []string{"--backup-interval", "30s"},
			mode:  0o700,
			want:  "at least 1m0s",
		},
		"keep-last zero": {
			flags: []string{"--backup-keep-last", "0"},
			mode:  0o700,
			want:  "keep-last",
		},
		"a directory open to other users": {
			mode: 0o755,
			want: "gives access to group or other users",
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			dataDir := filepath.Join(root, "installation")
			arguments := []string{"serve", "--data-dir", dataDir, "--listen", "127.0.0.1:0"}
			if test.mode != 0 {
				backupDir := filepath.Join(root, "backups")
				if err := os.Mkdir(backupDir, test.mode); err != nil {
					t.Fatalf("create Backup directory: %v", err)
				}
				if err := os.Chmod(backupDir, test.mode); err != nil {
					t.Fatalf("chmod Backup directory: %v", err)
				}
				arguments = append(arguments, "--backup-dir", backupDir)
			}
			arguments = append(arguments, test.flags...)
			var stdout, stderr bytes.Buffer
			// A configuration that is not refused starts a server. The
			// deadline stops it, and the test then fails.
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			if code := run(ctx, arguments, &stdout, &stderr); code != 1 {
				t.Fatalf("serve exit = %d, want 1; stderr = %s", code, stderr.String())
			}
			if !strings.Contains(stderr.String(), test.want) {
				t.Fatalf("serve stderr = %s, want %q", stderr.String(), test.want)
			}
			if _, err := os.Stat(dataDir); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("data directory after a refused configuration: %v", err)
			}
		})
	}
}

func TestServeRefusesTheRemovedReplicaURLFlag(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := run(
		t.Context(),
		[]string{
			"serve",
			"--data-dir", filepath.Join(t.TempDir(), "data"),
			"--replica-url", "file:///mnt/offsite/beamers.db",
		},
		&stdout,
		&stderr,
	)
	if code == 0 || !strings.Contains(stderr.String(), "replica-url") {
		t.Fatalf("exit = %d, stderr = %q, want the flag refused as unknown", code, stderr.String())
	}
}
