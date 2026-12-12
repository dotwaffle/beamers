package scheduledbackup

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	_ "github.com/dotwaffle/beamers/ent/runtime"
	"github.com/dotwaffle/beamers/internal/backup"
	"github.com/dotwaffle/beamers/internal/localtls"
	"github.com/dotwaffle/beamers/internal/store"
	"github.com/dotwaffle/beamers/internal/systemactor"
)

// fakeClock is a Clock that moves only when a test advances it. Each new
// timer is announced on created, so a test knows when the loop waits.
type fakeClock struct {
	mu      sync.Mutex
	now     time.Time
	timers  []*fakeTimer
	created chan time.Time
}

func newFakeClock(now time.Time) *fakeClock {
	return &fakeClock{now: now, created: make(chan time.Time, 64)}
}

func (clock *fakeClock) Now() time.Time {
	clock.mu.Lock()
	defer clock.mu.Unlock()
	return clock.now
}

func (clock *fakeClock) NewTimer(duration time.Duration) Timer {
	clock.mu.Lock()
	defer clock.mu.Unlock()
	timer := &fakeTimer{clock: clock, deadline: clock.now.Add(duration), channel: make(chan time.Time, 1)}
	clock.timers = append(clock.timers, timer)
	clock.created <- timer.deadline
	return timer
}

// advance moves the clock and fires each timer that is due.
func (clock *fakeClock) advance(duration time.Duration) {
	clock.mu.Lock()
	defer clock.mu.Unlock()
	clock.now = clock.now.Add(duration)
	kept := clock.timers[:0]
	for _, timer := range clock.timers {
		if timer.deadline.After(clock.now) {
			kept = append(kept, timer)
			continue
		}
		timer.channel <- clock.now
	}
	clock.timers = kept
}

type fakeTimer struct {
	clock    *fakeClock
	deadline time.Time
	channel  chan time.Time
}

func (timer *fakeTimer) C() <-chan time.Time { return timer.channel }

func (timer *fakeTimer) Stop() bool {
	timer.clock.mu.Lock()
	defer timer.clock.mu.Unlock()
	for index, found := range timer.clock.timers {
		if found == timer {
			timer.clock.timers = append(timer.clock.timers[:index], timer.clock.timers[index+1:]...)
			return true
		}
	}
	return false
}

// waitForTimer waits until the loop made its next timer.
func waitForTimer(t *testing.T, clock *fakeClock) time.Time {
	t.Helper()
	select {
	case deadline := <-clock.created:
		return deadline
	case <-time.After(60 * time.Second):
		t.Fatal("the scheduler made no timer")
		return time.Time{}
	}
}

// testGate is a Gate that a test closes and opens.
type testGate struct {
	mu       sync.Mutex
	closed   bool
	tokens   map[*testToken]bool
	sections int
	entered  int
	schema   int
}

func newTestGate(schema int) *testGate {
	return &testGate{tokens: make(map[*testToken]bool), schema: schema}
}

func (gate *testGate) Admit(cancel context.CancelCauseFunc) (Token, error) {
	gate.mu.Lock()
	defer gate.mu.Unlock()
	if gate.closed {
		return nil, ErrUnavailable
	}
	token := &testToken{gate: gate, cancel: cancel}
	gate.tokens[token] = true
	return token, nil
}

// close revokes each live token, as a Restore does.
func (gate *testGate) close() {
	gate.mu.Lock()
	defer gate.mu.Unlock()
	gate.closed = true
	for token := range gate.tokens {
		token.revoked = true
		token.cancel(errors.New("gate closed"))
	}
	gate.tokens = make(map[*testToken]bool)
}

func (gate *testGate) open() {
	gate.mu.Lock()
	defer gate.mu.Unlock()
	gate.closed = false
}

func (gate *testGate) enteredCount() int {
	gate.mu.Lock()
	defer gate.mu.Unlock()
	return gate.entered
}

type testToken struct {
	gate    *testGate
	cancel  context.CancelCauseFunc
	revoked bool
}

func (token *testToken) Enter(ctx context.Context) (func(), error) {
	token.gate.mu.Lock()
	defer token.gate.mu.Unlock()
	if token.revoked {
		return nil, ErrRevoked
	}
	if ctx.Err() != nil {
		return nil, context.Cause(ctx)
	}
	token.gate.sections++
	token.gate.entered++
	var once sync.Once
	return func() {
		once.Do(func() {
			token.gate.mu.Lock()
			token.gate.sections--
			token.gate.mu.Unlock()
		})
	}, nil
}

func (token *testToken) Check(ctx context.Context) error {
	token.gate.mu.Lock()
	defer token.gate.mu.Unlock()
	if token.revoked {
		return ErrRevoked
	}
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	return nil
}

func (token *testToken) SchemaVersion() int { return token.gate.schema }

func (token *testToken) Release() {
	token.gate.mu.Lock()
	defer token.gate.mu.Unlock()
	delete(token.gate.tokens, token)
}

// fixture is an initialized installation, a Backup directory, and a
// scheduler with a fake clock and a fake gate.
type fixture struct {
	target    Target
	gate      *testGate
	clock     *fakeClock
	exclusion *Exclusion
	hooks     Hooks
}

var testStart = time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)

// templateDir is an initialized installation that each fixture copies, so
// that the schema is built once per test binary.
var templateDir string

func TestMain(m *testing.M) {
	os.Exit(runTests(m))
}

func runTests(m *testing.M) int {
	root, err := os.MkdirTemp("", "scheduledbackup-template-")
	if err != nil {
		panic(err)
	}
	defer func() { _ = os.RemoveAll(root) }()
	templateDir = filepath.Join(root, "installation")
	ctx := systemactor.NewContext(context.Background(), systemactor.HostMaintenance)
	if err = store.Initialize(ctx, templateDir); err != nil {
		panic(err)
	}
	return m.Run()
}

// copyInstallation copies the template installation to dataDir.
func copyInstallation(t *testing.T, dataDir string) {
	t.Helper()
	if err := os.Mkdir(dataDir, 0o700); err != nil {
		t.Fatalf("create data directory: %v", err)
	}
	entries, err := os.ReadDir(templateDir)
	if err != nil {
		t.Fatalf("list template: %v", err)
	}
	for _, entry := range entries {
		content, readErr := os.ReadFile(filepath.Join(templateDir, entry.Name()))
		if readErr != nil {
			t.Fatalf("read template: %v", readErr)
		}
		if err = os.WriteFile(filepath.Join(dataDir, entry.Name()), content, 0o600); err != nil {
			t.Fatalf("copy template: %v", err)
		}
	}
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	root := t.TempDir()
	dataDir := filepath.Join(root, "installation")
	copyInstallation(t, dataDir)
	backupDir := filepath.Join(root, "backups")
	if err := os.Mkdir(backupDir, 0o700); err != nil {
		t.Fatalf("create Backup directory: %v", err)
	}
	target, err := Validate(ValidateInput{
		Settings: Settings{Dir: backupDir, Interval: MinimumInterval, KeepLast: 8, KeepDays: 7},
		DataDir:  dataDir, UID: os.Geteuid(),
	})
	if err != nil {
		t.Fatalf("validate settings: %v", err)
	}
	schema, err := store.CurrentSchemaVersion()
	if err != nil {
		t.Fatalf("current schema: %v", err)
	}
	return &fixture{
		target:    target,
		gate:      newTestGate(schema),
		clock:     newFakeClock(testStart),
		exclusion: &Exclusion{},
		hooks: Hooks{
			// Small values: a test writes kilobytes, never the real reserve.
			ReserveBytes: 1 << 10,
			BlockBytes:   4 << 10,
			DataFree:     func(string) (uint64, error) { return 1 << 40, nil },
			Random:       bytes.NewReader(bytes.Repeat([]byte{0xab}, 64)),
		},
	}
}

func (fixture *fixture) scheduler(t *testing.T) *Scheduler {
	t.Helper()
	configuration, err := backup.LoadConfiguration(fixture.target.DataDir, fixture.target.AttachmentsDir)
	if err != nil {
		t.Fatalf("load configuration: %v", err)
	}
	scheduler, err := New(Input{
		Target:        fixture.target,
		Gate:          fixture.gate,
		Exclusion:     fixture.exclusion,
		Configuration: configuration,
		Clock:         fixture.clock,
		Hooks:         fixture.hooks,
	})
	if err != nil {
		t.Fatalf("new scheduler: %v", err)
	}
	t.Cleanup(func() {
		scheduler.Stop()
		if waitErr := scheduler.Wait(context.Background()); waitErr != nil {
			t.Errorf("wait for scheduler: %v", waitErr)
		}
	})
	return scheduler
}

// runNow runs one run on the calling goroutine and returns the last
// attempt.
func (fixture *fixture) runNow(t *testing.T, scheduler *Scheduler) Attempt {
	t.Helper()
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	scheduler.runOnce(ctx, cancel, true)
	status := scheduler.Status()
	if status.LastAttempt == nil {
		t.Fatal("the run recorded no attempt")
	}
	return *status.LastAttempt
}

// archives returns the names in the Backup directory.
func (fixture *fixture) archives(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(fixture.target.Dir)
	if err != nil {
		t.Fatalf("list Backup directory: %v", err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

// stagingEntries returns the names under the staging root.
func (fixture *fixture) stagingEntries(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(fixture.target.DataDir, StagingDirName))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatalf("list staging: %v", err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

// pauser pauses a run at one named point until the test releases it.
type pauser struct {
	point    string
	reached  chan struct{}
	release  chan struct{}
	once     sync.Once
	honorCtx bool
}

func newPauser(point string, honorCtx bool) *pauser {
	return &pauser{point: point, reached: make(chan struct{}), release: make(chan struct{}), honorCtx: honorCtx}
}

func (pause *pauser) hook(ctx context.Context, point string) error {
	if point != pause.point {
		return nil
	}
	first := false
	pause.once.Do(func() { first = true })
	if !first {
		return nil
	}
	close(pause.reached)
	if pause.honorCtx {
		select {
		case <-pause.release:
		case <-ctx.Done():
			return context.Cause(ctx)
		}
		return nil
	}
	<-pause.release
	return nil
}

func (pause *pauser) waitReached(t *testing.T) {
	t.Helper()
	select {
	case <-pause.reached:
	case <-time.After(60 * time.Second):
		t.Fatalf("the run did not reach %s", pause.point)
	}
}

// writeAuthority creates a local certificate authority in dataDir.
func writeAuthority(t *testing.T, dataDir string) {
	t.Helper()
	if _, err := localtls.Open(
		filepath.Join(dataDir, localtls.DirectoryName),
		[]string{"beamers.venue.test"},
		time.Now,
	); err != nil {
		t.Fatalf("create test authority: %v", err)
	}
}
