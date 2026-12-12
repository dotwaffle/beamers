package server

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	_ "github.com/dotwaffle/beamers/ent/runtime"
	"github.com/dotwaffle/beamers/internal/auth"
	"github.com/dotwaffle/beamers/internal/backup"
	"github.com/dotwaffle/beamers/internal/localtls"
	"github.com/dotwaffle/beamers/internal/operations"
)

func TestAdministratorDownloadsFullFidelityBackupAfterReauthentication(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "installation")
	if err := operations.Initialize(t.Context(), dataDir); err != nil {
		t.Fatalf("initialize installation: %v", err)
	}
	installation, err := operations.OpenInstallation(t.Context(), dataDir)
	if err != nil {
		t.Fatalf("open installation: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := installation.Close(); closeErr != nil {
			t.Errorf("close installation: %v", closeErr)
		}
	})
	bootstrapToken, err := installation.Authentication().IssueBootstrap(t.Context())
	if err != nil {
		t.Fatalf("issue bootstrap: %v", err)
	}
	session, err := installation.Authentication().BootstrapAdministrator(
		t.Context(),
		bootstrapToken,
		"Administrator",
		"correct horse battery staple", auth.CrewSession)

	if err != nil {
		t.Fatalf("bootstrap Administrator: %v", err)
	}

	// The host has only one authority file. The Backup succeeds without the
	// authority, and the download logs why.
	authorityDir := filepath.Join(dataDir, localtls.DirectoryName)
	if err = os.Mkdir(authorityDir, 0o700); err != nil {
		t.Fatalf("create authority directory: %v", err)
	}
	if err = os.WriteFile(filepath.Join(authorityDir, localtls.AuthorityCertificateFile), []byte("x"), 0o644); err != nil {
		t.Fatalf("write authority certificate: %v", err)
	}
	var logs bytes.Buffer
	mux := newRouteMux()
	registerBackupRoutes(
		mux,
		installation,
		dataDir,
		filepath.Join(dataDir, "attachments"),
		backup.Configuration{
			DataDir: dataDir, AttachmentsDir: filepath.Join(dataDir, "attachments"),
			ListenAddress: "0.0.0.0:8443",
		},
		nil,
		slog.New(slog.NewTextHandler(&logs, nil)),
		&net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 8080},
		nil,
	)
	requestBody, err := json.Marshal(map[string]any{
		"mode":                            backup.FullFidelity,
		"password":                        "correct horse battery staple",
		"acknowledge_unencrypted_secrets": true,
	})
	if err != nil {
		t.Fatalf("encode Backup request: %v", err)
	}
	request := httptest.NewRequestWithContext(
		t.Context(),
		http.MethodPost,
		"/admin/backups",
		bytes.NewReader(requestBody),
	)
	request.Header.Set("Content-Type", "application/json")
	request.AddCookie(&http.Cookie{Name: sessionCookieName, Value: session.Token})
	response := httptest.NewRecorder()
	mux.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("Backup response = %d: %s", response.Code, response.Body.String())
	}
	if response.Header().Get("X-Beamers-Backup-Mode") != string(backup.FullFidelity) {
		t.Fatalf("Backup mode header = %q", response.Header().Get("X-Beamers-Backup-Mode"))
	}
	archivePath := filepath.Join(t.TempDir(), "downloaded.zip")
	if err = os.WriteFile(archivePath, response.Body.Bytes(), 0o600); err != nil {
		t.Fatalf("write downloaded Backup: %v", err)
	}
	manifest, err := backup.Verify(t.Context(), archivePath)
	if err != nil {
		t.Fatalf("verify downloaded Backup: %v", err)
	}
	if manifest.Authority != nil ||
		!strings.Contains(logs.String(), "Full-Fidelity Backup holds no local certificate authority") ||
		!strings.Contains(logs.String(), "has no authority-key.pem") {
		t.Fatalf("download of an unusable authority = %+v, logs %s", manifest.Authority, logs.String())
	}
	if err = os.RemoveAll(authorityDir); err != nil {
		t.Fatalf("remove authority directory: %v", err)
	}
	if manifest.Mode != backup.FullFidelity ||
		manifest.Configuration.Version != 2 ||
		manifest.Configuration.ListenAddress != "0.0.0.0:8443" ||
		manifest.ConfigurationSHA256 == "" {
		t.Fatalf("downloaded Backup manifest = %+v", manifest)
	}
	restoredDataDir := filepath.Join(t.TempDir(), "restored")
	restoredConfiguration, err := backup.LoadConfiguration(restoredDataDir, "")
	if err != nil {
		t.Fatalf("load Restore configuration: %v", err)
	}
	if _, err = backup.Restore(t.Context(), backup.RestoreInput{
		InputPath: archivePath, DataDir: restoredDataDir,
		Configuration:                       restoredConfiguration,
		AcknowledgeConfigurationDifferences: true,
	}); err != nil {
		t.Fatalf("Restore downloaded Backup: %v", err)
	}
	restored, err := operations.OpenInstallation(t.Context(), restoredDataDir)
	if err != nil {
		t.Fatalf("open Full-Fidelity Restore: %v", err)
	}
	if _, err = restored.Authentication().SignIn(
		t.Context(),
		"Administrator",
		"correct horse battery staple", auth.CrewSession); err != nil {
		_ = restored.Close()
		t.Fatalf("sign in after Full-Fidelity Restore: %v", err)
	}
	if err = restored.Close(); err != nil {
		t.Fatalf("close Full-Fidelity Restore: %v", err)
	}

	requestBody, err = json.Marshal(map[string]any{
		"mode":     backup.FullFidelity,
		"password": "correct horse battery staple",
	})
	if err != nil {
		t.Fatalf("encode unacknowledged request: %v", err)
	}
	request = httptest.NewRequestWithContext(
		t.Context(),
		http.MethodPost,
		"/admin/backups",
		bytes.NewReader(requestBody),
	)
	request.Header.Set("Content-Type", "application/json")
	request.AddCookie(&http.Cookie{Name: sessionCookieName, Value: session.Token})
	response = httptest.NewRecorder()
	mux.ServeHTTP(response, request)
	if response.Code != http.StatusUnprocessableEntity {
		t.Fatalf("unacknowledged Backup response = %d: %s", response.Code, response.Body.String())
	}
}

func TestBackupConfigurationRecordsSelfSignedModeAndNoReplication(t *testing.T) {
	configuration := backupConfiguration(Config{
		DataDir:       filepath.Join(t.TempDir(), "data"),
		ReplicaURL:    "https://operator:secret@example.test/replica",
		TLSSelfSigned: true,
		TLSNames:      []string{"beamers.venue.test", "192.0.2.10"},
	})
	if !configuration.TLSSelfSigned ||
		!slices.Equal(configuration.TLSNames, []string{"beamers.venue.test", "192.0.2.10"}) {
		t.Fatalf("self-signed configuration = %+v", configuration)
	}
	content, err := json.Marshal(configuration)
	if err != nil {
		t.Fatalf("encode configuration: %v", err)
	}
	if strings.Contains(string(content), "replica") {
		t.Fatalf("configuration records replication: %s", content)
	}
}
