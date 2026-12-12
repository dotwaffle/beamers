package server

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dotwaffle/beamers/internal/operations"
)

func TestUpgradeMaintenanceRejectsUnregisteredRoutes(t *testing.T) {
	application := newUpgradeApplication(applicationConfig{}, nil)
	for _, path := range []string{
		"/admin/events?event=1",
		"/beamers.display.v1.DisplayService/GetSnapshot",
		"/unknown",
	} {
		response := httptest.NewRecorder()
		application.ServeHTTP(
			response,
			httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, http.NoBody),
		)
		if response.Code != http.StatusNotFound ||
			response.Header().Get("X-Beamers-Maintenance") != "" {
			t.Errorf(
				"GET %s = %d, headers %v; want unclassified 404",
				path,
				response.Code,
				response.Header(),
			)
		}
	}
}

func TestLogAuthorityOmittedWarnsOnlyWithAReason(t *testing.T) {
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	logAuthorityOmitted(t.Context(), logger, operations.UpgradeResult{})
	if logs.Len() != 0 {
		t.Fatalf("log without a reason = %s", logs.String())
	}
	logAuthorityOmitted(t.Context(), logger, operations.UpgradeResult{AuthorityOmitted: "the tls directory has no authority.pem"})
	if !strings.Contains(logs.String(), "holds no local certificate authority") ||
		!strings.Contains(logs.String(), "the tls directory has no authority.pem") {
		t.Fatalf("log with a reason = %s", logs.String())
	}
}
