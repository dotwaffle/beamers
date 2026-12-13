package server

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/displaystream"
	"github.com/dotwaffle/beamers/internal/operations"
	"github.com/dotwaffle/beamers/internal/prizegivingtest"
)

// lockedBuffer is a log destination that is safe for concurrent writes.
type lockedBuffer struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (buffer *lockedBuffer) Write(data []byte) (int, error) {
	buffer.mu.Lock()
	defer buffer.mu.Unlock()
	return buffer.buffer.Write(data)
}

func (buffer *lockedBuffer) String() string {
	buffer.mu.Lock()
	defer buffer.mu.Unlock()
	return buffer.buffer.String()
}

// TestInitialInstallationLogsACancelLoss opens the installation with the
// configuration of the process start. A Cancel whose deadline leaves no time
// for a host pass leaves a completed Result unpublished, and the log records
// the loss.
func TestInitialInstallationLogsACancelLoss(t *testing.T) {
	fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
	fixture.TakeAndReveal(t, 0)
	cancelInput := fixture.CancelInput(t, fixture.Ceremonies[0].ID)
	if err := fixture.Storage.Close(); err != nil {
		t.Fatalf("close the fixture storage: %v", err)
	}
	// The fixture cleanup closes nothing more.
	fixture.Storage = nil
	streams := processStreams{}
	for _, hub := range []**displaystream.Hub{&streams.displays, &streams.schedule, &streams.program, &streams.voting} {
		created, err := displaystream.NewProcess(displaySubscriberQueueCapacity)
		if err != nil {
			t.Fatalf("create a stream: %v", err)
		}
		*hub = created
	}
	logs := &lockedBuffer{}
	config := Config{DataDir: fixture.DataDir, Logger: slog.New(slog.NewJSONHandler(logs, nil))}
	installation, err := operations.OpenInstallationWithConfig(
		t.Context(), initialOpenConfig(config, "", streams),
	)
	if err != nil {
		t.Fatalf("open the installation: %v", err)
	}
	defer func() {
		if closeErr := installation.Close(); closeErr != nil {
			t.Errorf("close the installation: %v", closeErr)
		}
	}()
	// The Reveal completed by the wall clock. The deadline is shorter than
	// the reserve of a Cancel and one minimum pass, so no pass runs.
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if _, err := installation.SessionControl().Cancel(ctx, fixture.Actor, cancelInput); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	if !strings.Contains(logs.String(), "Cancel left completed timed Results unpublished") {
		t.Fatalf("logs = %s, want the Cancel loss", logs.String())
	}
}
