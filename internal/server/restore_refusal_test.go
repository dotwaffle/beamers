package server

import (
	"archive/zip"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.opentelemetry.io/otel/metric/noop"
	"go.opentelemetry.io/otel/propagation"
	tracenoop "go.opentelemetry.io/otel/trace/noop"

	"github.com/dotwaffle/beamers/internal/auth"
	"github.com/dotwaffle/beamers/internal/backup"
	"github.com/dotwaffle/beamers/internal/displaystream"
	"github.com/dotwaffle/beamers/internal/localtls"
	"github.com/dotwaffle/beamers/internal/operations"
)

// restoreRefusalFixture is an application with an Administrator session
// and a Sanitized Backup of its own installation.
type restoreRefusalFixture struct {
	application *application
	dataDir     string
	token       string
	archive     []byte
}

func newRestoreRefusalFixture(t *testing.T, configure ...func(*applicationConfig)) restoreRefusalFixture {
	t.Helper()
	ctx := t.Context()
	dataDir := filepath.Join(t.TempDir(), "installation")
	if err := operations.Initialize(ctx, dataDir); err != nil {
		t.Fatalf("initialize installation: %v", err)
	}
	installation, err := operations.OpenInstallation(ctx, dataDir)
	if err != nil {
		t.Fatalf("open installation: %v", err)
	}
	bootstrapToken, err := installation.Authentication().Accounts().IssueBootstrap(ctx)
	if err != nil {
		t.Fatalf("issue bootstrap: %v", err)
	}
	session, err := installation.Authentication().Accounts().BootstrapAdministrator(
		ctx, bootstrapToken, "Administrator", "correct horse battery staple", auth.CrewSession,
	)
	if err != nil {
		t.Fatalf("bootstrap Administrator: %v", err)
	}
	configuration, err := backup.LoadConfiguration(dataDir, "")
	if err != nil {
		t.Fatalf("load Backup configuration: %v", err)
	}
	archivePath := filepath.Join(t.TempDir(), "backup.zip")
	if _, _, err = installation.CreateBackup(ctx, backup.CreateInput{
		DataDir: dataDir, OutputPath: archivePath, Mode: backup.Sanitized, Configuration: configuration,
	}); err != nil {
		t.Fatalf("create Backup: %v", err)
	}
	archive, err := os.ReadFile(archivePath)
	if err != nil {
		t.Fatalf("read Backup: %v", err)
	}
	displayStream, err := displaystream.NewProcess(displaySubscriberQueueCapacity)
	if err != nil {
		t.Fatalf("create Display stream: %v", err)
	}
	programStream, err := displaystream.NewProcess(displaySubscriberQueueCapacity)
	if err != nil {
		t.Fatalf("create Program Output stream: %v", err)
	}
	config := applicationConfig{
		Config: Config{
			DataDir: dataDir, AttachmentsDir: filepath.Join(dataDir, "attachments"),
			BuildVersion: "test", Logger: slog.New(slog.DiscardHandler),
			TracerProvider: tracenoop.NewTracerProvider(),
			MeterProvider:  noop.NewMeterProvider(),
			Propagator:     propagation.TraceContext{},
		},
		Installation:    installation,
		ListenerAddress: &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 8080},
		DisplayStream:   displayStream,
		ProgramStream:   programStream,
	}
	for _, change := range configure {
		change(&config)
	}
	application, err := newApplication(ctx, config)
	if err != nil {
		_ = installation.Close()
		t.Fatalf("build application: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := application.Close(); closeErr != nil {
			t.Errorf("close application: %v", closeErr)
		}
	})
	return restoreRefusalFixture{application: application, dataDir: dataDir, token: session.Token, archive: archive}
}

// previewAPI posts archive to the Restore preview route of the API.
func (fixture restoreRefusalFixture) previewAPI(t *testing.T, archive []byte) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequestWithContext(
		t.Context(), http.MethodPost, "/admin/restores/preview", bytes.NewReader(archive),
	)
	request.Header.Set("Content-Type", "application/zip")
	request.AddCookie(&http.Cookie{Name: sessionCookieName, Value: fixture.token})
	response := httptest.NewRecorder()
	fixture.application.ServeHTTP(response, request)
	return response
}

// previewPage posts archive with the Restore form of the installation page.
func (fixture restoreRefusalFixture) previewPage(t *testing.T, archive []byte) *httptest.ResponseRecorder {
	t.Helper()
	csrf := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{7}, csrfTokenBytes))
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	for key, value := range map[string]string{"csrf_token": csrf, "action": "prepare-restore"} {
		if err := writer.WriteField(key, value); err != nil {
			t.Fatalf("write form field: %v", err)
		}
	}
	file, err := writer.CreateFormFile("backup", "backup.zip")
	if err != nil {
		t.Fatalf("create form file: %v", err)
	}
	if _, err = file.Write(archive); err != nil {
		t.Fatalf("write form file: %v", err)
	}
	if err = writer.Close(); err != nil {
		t.Fatalf("close form: %v", err)
	}
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/backstage/installation", &body)
	request.Header.Set("Content-Type", writer.FormDataContentType())
	request.AddCookie(&http.Cookie{Name: sessionCookieName, Value: fixture.token})
	request.AddCookie(&http.Cookie{Name: csrfCookieName, Value: csrf})
	response := httptest.NewRecorder()
	fixture.application.ServeHTTP(response, request)
	return response
}

// asFormatTwo returns archive with format version 2 in its manifest.
func asFormatTwo(t *testing.T, archive []byte) []byte {
	t.Helper()
	reader, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
	if err != nil {
		t.Fatalf("read Backup: %v", err)
	}
	var output bytes.Buffer
	writer := zip.NewWriter(&output)
	for _, file := range reader.File {
		input, openErr := file.Open()
		if openErr != nil {
			t.Fatalf("open %s: %v", file.Name, openErr)
		}
		content, readErr := io.ReadAll(input)
		_ = input.Close()
		if readErr != nil {
			t.Fatalf("read %s: %v", file.Name, readErr)
		}
		if file.Name == "manifest.json" {
			var manifest map[string]json.RawMessage
			if err = json.Unmarshal(content, &manifest); err != nil {
				t.Fatalf("decode manifest: %v", err)
			}
			manifest["format_version"] = json.RawMessage("2")
			if content, err = json.Marshal(manifest); err != nil {
				t.Fatalf("encode manifest: %v", err)
			}
		}
		entry, createErr := writer.Create(file.Name)
		if createErr != nil {
			t.Fatalf("create %s: %v", file.Name, createErr)
		}
		if _, err = entry.Write(content); err != nil {
			t.Fatalf("write %s: %v", file.Name, err)
		}
	}
	if err = writer.Close(); err != nil {
		t.Fatalf("close archive: %v", err)
	}
	return output.Bytes()
}

// TestBothRestorePreviewsShowTheArchiveVersion proves that an Administrator
// sees the found and the supported format versions on both routes.
func TestBothRestorePreviewsShowTheArchiveVersion(t *testing.T) {
	t.Parallel()
	fixture := newRestoreRefusalFixture(t)
	formatTwo := asFormatTwo(t, fixture.archive)
	want := "backup archive format version 2 is not supported: this executable reads only format version 3"
	for name, response := range map[string]*httptest.ResponseRecorder{
		"API":               fixture.previewAPI(t, formatTwo),
		"installation page": fixture.previewPage(t, formatTwo),
	} {
		if response.Code != http.StatusUnprocessableEntity || !strings.Contains(response.Body.String(), want) {
			t.Errorf("%s preview of a format 2 Backup = %d: %s", name, response.Code, response.Body.String())
		}
	}
	// The installation page shows the message on its form, as a page.
	page := fixture.previewPage(t, formatTwo)
	if !strings.HasPrefix(page.Header().Get("Content-Type"), "text/html") ||
		!strings.Contains(page.Body.String(), "installation-restore-backup") {
		t.Errorf("installation page preview of a format 2 Backup is not the page with a field error: %s",
			page.Header().Get("Content-Type"))
	}
}

// TestBothRestorePreviewsShowAnUnusableHostAuthority proves that an
// Administrator sees the reason and the repair step on both routes, and
// never the content of a file.
func TestBothRestorePreviewsShowAnUnusableHostAuthority(t *testing.T) {
	t.Parallel()
	fixture := newRestoreRefusalFixture(t)
	authorityDir := filepath.Join(fixture.dataDir, localtls.DirectoryName)
	if err := os.Mkdir(authorityDir, 0o700); err != nil {
		t.Fatalf("create tls directory: %v", err)
	}
	const marker = "SECRET-CONTENT-MARKER"
	for _, name := range []string{localtls.AuthorityCertificateFile, localtls.AuthorityKeyFile} {
		if err := os.WriteFile(filepath.Join(authorityDir, name), []byte(marker), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	for name, response := range map[string]*httptest.ResponseRecorder{
		"API":               fixture.previewAPI(t, fixture.archive),
		"installation page": fixture.previewPage(t, fixture.archive),
	} {
		body := response.Body.String()
		if response.Code != http.StatusUnprocessableEntity ||
			!strings.Contains(body, "local certificate authority of this host is unusable") ||
			!strings.Contains(body, "does not start with a PEM block") ||
			!strings.Contains(body, "then prepare the Restore again") {
			t.Errorf("%s preview on an unusable authority = %d: %s", name, response.Code, body)
		}
		if strings.Contains(body, marker) {
			t.Errorf("%s preview shows the content of an authority file", name)
		}
	}
}

func TestOtherRestoreErrorsStayPrivate(t *testing.T) {
	t.Parallel()
	fixture := newRestoreRefusalFixture(t)
	response := fixture.previewAPI(t, []byte("not a ZIP archive"))
	if response.Code != http.StatusInternalServerError ||
		strings.TrimSpace(response.Body.String()) != "Restore unavailable" {
		t.Fatalf("preview of a damaged upload = %d: %s", response.Code, response.Body.String())
	}
}
