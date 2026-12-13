package server

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/metric/noop"
	"go.opentelemetry.io/otel/propagation"
	tracenoop "go.opentelemetry.io/otel/trace/noop"

	"github.com/dotwaffle/beamers/internal/backup"
	"github.com/dotwaffle/beamers/internal/localtls"
	"github.com/dotwaffle/beamers/internal/operations"
)

// TestRunServesHTTPSWithItsOwnAuthority proves that the self-signed mode
// needs no certificate file: a client that trusts the authority in the data
// directory reaches a Crew route over HTTPS.
func TestRunServesHTTPSWithItsOwnAuthority(t *testing.T) {
	t.Parallel()
	dataDir := filepath.Join(t.TempDir(), "installation")
	if err := operations.Initialize(t.Context(), dataDir); err != nil {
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
			TLSSelfSigned:  true,
			TLSNames:       []string{"127.0.0.1"},
		})
	}()
	t.Cleanup(cancel)

	authorityPath := filepath.Join(dataDir, localtls.DirectoryName, "authority.pem")
	var authorityPEM []byte
	deadline := time.Now().Add(10 * time.Second)
	for {
		found, err := os.ReadFile(authorityPath)
		if err == nil {
			authorityPEM = found
			break
		}
		select {
		case runErr := <-result:
			t.Fatalf("server stopped before it made an authority: %v", runErr)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("no authority certificate: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(authorityPEM) {
		t.Fatal("load authority certificate")
	}
	baseTransport, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		t.Fatal("default HTTP transport is not *http.Transport")
	}
	transport := baseTransport.Clone()
	transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots}
	client := &http.Client{Transport: transport, Timeout: time.Second}
	waitForHTTPSReady(t, client, address)

	request, err := http.NewRequestWithContext(
		t.Context(), http.MethodGet, "https://"+address+"/auth/session", http.NoBody,
	)
	if err != nil {
		t.Fatalf("create request: %v", err)
	}
	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("GET Crew route over HTTPS: %v", err)
	}
	if closeErr := response.Body.Close(); closeErr != nil {
		t.Fatalf("close response: %v", closeErr)
	}
	// The route answers as a Crew route over HTTPS, not as a plain HTTP one.
	if response.StatusCode != http.StatusUnauthorized ||
		response.Header.Get("Strict-Transport-Security") == "" {
		t.Fatalf("Crew response = %d, headers %v", response.StatusCode, response.Header)
	}

	cancel()
	if err = <-result; err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("stop server: %v", err)
	}
}

func TestRunRefusesConflictingTLSConfiguration(t *testing.T) {
	t.Parallel()
	tests := map[string]struct {
		config Config
		want   string
	}{
		"self-signed with a certificate file": {
			config: Config{TLSSelfSigned: true, TLSCertificate: "tls.crt", TLSPrivateKey: "tls.key"},
			want:   "cannot be configured together",
		},
		"Attachment Store inside the authority directory": {
			config: Config{TLSSelfSigned: true, AttachmentsDir: "tls/attachments"},
			want:   "must not be inside, equal to, or a parent of the tls directory",
		},
		"Attachment Store a parent of the authority directory": {
			config: Config{TLSSelfSigned: true, AttachmentsDir: "."},
			want:   "must not be inside, equal to, or a parent of the tls directory",
		},
		"names without the self-signed mode": {
			config: Config{TLSNames: []string{"beamers.venue.test"}},
			want:   "apply only to the self-signed mode",
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dataDir := filepath.Join(t.TempDir(), "installation")
			test.config.DataDir = dataDir
			if test.config.AttachmentsDir != "" {
				test.config.AttachmentsDir = filepath.Join(dataDir, test.config.AttachmentsDir)
			}
			test.config.ListenAddress = "127.0.0.1:0"
			test.config.Logger = slog.New(slog.DiscardHandler)
			test.config.BuildVersion = "test"
			test.config.ShutdownTimeout = 5 * time.Second
			test.config.TracerProvider = tracenoop.NewTracerProvider()
			test.config.MeterProvider = noop.NewMeterProvider()
			test.config.Propagator = propagation.TraceContext{}
			// A configuration that is not refused starts a server. The
			// deadline stops it, and the test then fails.
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			err := Run(ctx, test.config)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("Run error = %v, want %q", err, test.want)
			}
			// A refused configuration writes nothing.
			if _, statErr := os.Stat(dataDir); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("data directory after a refused configuration: %v", statErr)
			}
		})
	}
}

func TestSelfSignedDiagnosticsReportExpiryAndRenewalFailure(t *testing.T) {
	t.Parallel()
	if got := selfSignedDiagnostics(nil); got != nil {
		t.Fatalf("diagnostics without the self-signed mode = %+v, want none", got)
	}
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	dir := filepath.Join(t.TempDir(), localtls.DirectoryName)
	authority, err := localtls.Open(dir, []string{"beamers.venue.test"}, func() time.Time { return now })
	if err != nil {
		t.Fatalf("open authority: %v", err)
	}
	ready := selfSignedDiagnostics(authority)
	if ready.Mode != "self_signed" || ready.Status != "ready" ||
		len(ready.Names) != 1 || ready.Names[0] != "beamers.venue.test" ||
		len(ready.AuthorityFingerprint) != 64 ||
		!ready.ServerExpiresAt.Equal(now.Add(90*24*time.Hour)) ||
		!ready.AuthorityExpiresAt.After(ready.ServerExpiresAt) ||
		ready.RenewalError != "" || ready.RenewalFailedAt != nil {
		t.Fatalf("ready diagnostics = %+v", ready)
	}

	// The server certificate is past its end date and no renewal ran: the
	// status says so at once.
	now = now.Add(91 * 24 * time.Hour)
	if expired := selfSignedDiagnostics(authority); expired.Status != localtls.ServerExpired {
		t.Fatalf("status with an expired server certificate = %q", expired.Status)
	}
	if _, err = authority.RenewIfDue(); err != nil {
		t.Fatalf("renewal: %v", err)
	}
	if renewed := selfSignedDiagnostics(authority); renewed.Status != "ready" {
		t.Fatalf("status after the renewal = %q", renewed.Status)
	}

	// After the authority expires, the renewal fails and the status names
	// the authority.
	now = authority.Status().AuthorityNotAfter.Add(time.Second)
	if _, err = authority.RenewIfDue(); err == nil {
		t.Fatal("renewal under an expired authority worked")
	}
	failed := selfSignedDiagnostics(authority)
	if failed.Status != localtls.AuthorityExpired || failed.RenewalError == "" ||
		failed.RenewalFailedAt == nil || !failed.RenewalFailedAt.Equal(now) {
		t.Fatalf("diagnostics after a failed renewal = %+v", failed)
	}
}

// TestDiagnosticsReportTheSelfSignedCertificates proves that the diagnostics
// of an Administrator carry the TLS block.
func TestDiagnosticsReportTheSelfSignedCertificates(t *testing.T) {
	t.Parallel()
	application, session, _, _ := newDiagnosticsTestApplication(
		t, &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 8080},
	)
	authority, err := localtls.Open(
		filepath.Join(application.config.DataDir, localtls.DirectoryName),
		[]string{"beamers.venue.test"}, time.Now,
	)
	if err != nil {
		t.Fatalf("open authority: %v", err)
	}
	application.config.LocalAuthority = authority
	// The maintenance cycle builds the routes again with the authority.
	if err = application.runRestoreMaintenance(t.Context(), func() error { return nil }); err != nil {
		t.Fatalf("build the routes again: %v", err)
	}
	after, _ := authority.GetCertificate(nil)
	fingerprint := authority.Status().AuthorityFingerprint

	// The diagnostics of an Administrator report the certificates.
	request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/admin/diagnostics", http.NoBody)
	request.TLS = &tls.ConnectionState{}
	request.AddCookie(&http.Cookie{Name: sessionCookieName, Value: session})
	response := httptest.NewRecorder()
	application.ServeHTTP(response, request)
	var found struct {
		TLS *tlsDiagnostics `json:"tls"`
	}
	if err = json.Unmarshal(response.Body.Bytes(), &found); err != nil {
		t.Fatalf("decode diagnostics (%d): %v", response.Code, err)
	}
	if found.TLS == nil || found.TLS.Mode != "self_signed" || found.TLS.Status != "ready" ||
		found.TLS.AuthorityFingerprint != fingerprint ||
		!found.TLS.ServerExpiresAt.Equal(after.Leaf.NotAfter) {
		t.Fatalf("diagnostics TLS block = %+v", found.TLS)
	}
}

// TestRunRefusesAnIncompleteAuthority proves that the service stops, and
// makes no second authority, when one of the two authority files is missing.
func TestRunRefusesAnIncompleteAuthority(t *testing.T) {
	t.Parallel()
	dataDir := filepath.Join(t.TempDir(), "installation")
	if err := operations.Initialize(t.Context(), dataDir); err != nil {
		t.Fatalf("initialize installation: %v", err)
	}
	authorityDir := filepath.Join(dataDir, localtls.DirectoryName)
	if err := os.Mkdir(authorityDir, 0o700); err != nil {
		t.Fatalf("create authority directory: %v", err)
	}
	if err := os.WriteFile(filepath.Join(authorityDir, "authority-key.pem"), []byte("key"), 0o600); err != nil {
		t.Fatalf("write authority key: %v", err)
	}
	address := reserveTCPAddress(t)
	// A start that is not refused runs a server. The deadline stops it, and
	// the test then fails.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	err := Run(ctx, Config{
		DataDir: dataDir, ListenAddress: address,
		BuildVersion: "test", ShutdownTimeout: 5 * time.Second,
		Logger:         slog.New(slog.DiscardHandler),
		TracerProvider: tracenoop.NewTracerProvider(),
		MeterProvider:  noop.NewMeterProvider(),
		Propagator:     propagation.TraceContext{},
		TLSSelfSigned:  true,
		TLSNames:       []string{"127.0.0.1"},
	})
	if !errors.Is(err, localtls.ErrAuthorityIncomplete) {
		t.Fatalf("Run error = %v, want %v", err, localtls.ErrAuthorityIncomplete)
	}
	if _, statErr := os.Stat(filepath.Join(authorityDir, "authority.pem")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("the service made an authority certificate: %v", statErr)
	}
	// The failed start released the listener.
	listener, listenErr := (&net.ListenConfig{}).Listen(t.Context(), "tcp", address)
	if listenErr != nil {
		t.Fatalf("listen after a refused start: %v", listenErr)
	}
	if closeErr := listener.Close(); closeErr != nil {
		t.Fatalf("close listener: %v", closeErr)
	}
}

// TestSelfSignedModeWritesNothingInLocalRecoveryMode proves that a start
// with no installation leaves the data directory as it was, so a later init
// still works.
func TestSelfSignedModeWritesNothingInLocalRecoveryMode(t *testing.T) {
	t.Parallel()
	dataDir := filepath.Join(t.TempDir(), "installation")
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
			TLSSelfSigned:  true,
			TLSNames:       []string{"127.0.0.1"},
		})
	}()
	t.Cleanup(cancel)
	// The recovery listener answers over plain HTTP.
	client := &http.Client{Timeout: time.Second}
	deadline := time.Now().Add(10 * time.Second)
	for {
		request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+address+"/livez", http.NoBody)
		if err != nil {
			t.Fatalf("create request: %v", err)
		}
		response, err := client.Do(request)
		if err == nil {
			_ = response.Body.Close()
			break
		}
		select {
		case runErr := <-result:
			t.Fatalf("server stopped: %v", runErr)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("recovery listener did not answer over HTTP: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := os.Stat(filepath.Join(dataDir, localtls.DirectoryName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the self-signed mode wrote into a data directory with no installation: %v", err)
	}
	cancel()
	if err := <-result; err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("stop server: %v", err)
	}
	if err := operations.Initialize(t.Context(), dataDir); err != nil {
		t.Fatalf("init after a start in the self-signed mode: %v", err)
	}
}

// TestTheReceiptRecordsTheDefaultTLSNames proves that a start with no
// --tls-name records the names that the server certificate holds, so a
// Restore onto another host shows the difference.
func TestTheReceiptRecordsTheDefaultTLSNames(t *testing.T) {
	t.Parallel()
	dataDir := filepath.Join(t.TempDir(), "installation")
	if err := operations.Initialize(t.Context(), dataDir); err != nil {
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
			TLSSelfSigned:  true,
		})
	}()
	defer func() {
		cancel()
		if err := <-result; err != nil {
			t.Errorf("Run: %v", err)
		}
	}()
	var configuration backup.Configuration
	deadline := time.Now().Add(10 * time.Second)
	for {
		var err error
		// A receipt of an earlier start can exist. Wait for this start.
		configuration, err = backup.LoadConfiguration(dataDir, "")
		if err == nil && configuration.TLSSelfSigned {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no configuration receipt: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !configuration.TLSSelfSigned || !slices.Contains(configuration.TLSNames, "localhost") {
		t.Fatalf("receipt TLS names = %v; want the default names", configuration.TLSNames)
	}
}

func TestWithEffectiveTLSNamesUsesTheNamesOfTheCertificate(t *testing.T) {
	t.Parallel()
	manager, err := localtls.Open(t.TempDir(), []string{"Beamers.Test", "0:0:0:0:0:0:0:1"}, time.Now)
	if err != nil {
		t.Fatalf("open local authority: %v", err)
	}
	config := withEffectiveTLSNames(Config{TLSNames: []string{"given"}}, manager)
	if !slices.Equal(config.TLSNames, []string{"::1", "beamers.test"}) {
		t.Fatalf("effective names = %v", config.TLSNames)
	}
	if config = withEffectiveTLSNames(Config{TLSNames: []string{"given"}}, nil); !slices.Equal(config.TLSNames, []string{"given"}) {
		t.Fatalf("names without an authority = %v", config.TLSNames)
	}
}
