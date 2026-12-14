package server

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	metricnoop "go.opentelemetry.io/otel/metric/noop"
	"go.opentelemetry.io/otel/propagation"
	tracenoop "go.opentelemetry.io/otel/trace/noop"
	_ "modernc.org/sqlite"

	"github.com/dotwaffle/beamers/internal/activation"
	"github.com/dotwaffle/beamers/internal/auth"
	"github.com/dotwaffle/beamers/internal/competition"
	"github.com/dotwaffle/beamers/internal/displaystream"
	"github.com/dotwaffle/beamers/internal/displayviews"
	"github.com/dotwaffle/beamers/internal/events"
	"github.com/dotwaffle/beamers/internal/operations"
	"github.com/dotwaffle/beamers/internal/rundown"
)

const (
	publicPollingInterval         = 12 * time.Second
	publicFreshnessBound          = 15 * time.Second
	capacityStageDuration         = 2 * time.Hour
	capacityTimerSkewBound        = 250 * time.Millisecond
	capacityCommandInterval       = time.Second
	capacityWarmup                = 5 * time.Second
	capacityCertificationDuration = 5 * time.Minute
	capacityEventSlug             = "capacity-event"
)

type capacityProfile struct {
	Name      string
	Envelope  capacityEnvelope
	Certified bool
}

func capacityProfileNamed(name string) (capacityProfile, error) {
	profile := capacityProfile{Name: name, Certified: true}
	switch name {
	case "small-conference":
		profile.Envelope = capacityEnvelope{
			Locations: 6, Lanes: 3, SessionsAndEntries: 75,
			Displays: 20, CrewConsoles: 10, PublicReaders: 500,
		}
	case "small-demoparty":
		profile.Envelope = capacityEnvelope{
			Locations: 4, Lanes: 2, SessionsAndEntries: 250,
			Displays: 15, CrewConsoles: 5, PublicReaders: 250,
		}
	case "large-conference":
		profile.Envelope = capacityEnvelope{
			Locations: 70, Lanes: 40, SessionsAndEntries: 1_500,
			Displays: 150, CrewConsoles: 75, PublicReaders: 10_000,
		}
	case "large-demoparty":
		profile.Envelope = capacityEnvelope{
			Locations: 4, Lanes: 4, SessionsAndEntries: 750,
			Displays: 30, CrewConsoles: 40, PublicReaders: 2_000,
		}
	case "rated":
		profile.Envelope = capacityEnvelope{
			Locations: 64, Lanes: 64, SessionsAndEntries: 5_000,
			Displays: 250, CrewConsoles: 100, PublicReaders: 10_000,
		}
	case "stress":
		profile.Certified = false
		profile.Envelope = capacityEnvelope{
			Locations: 64, Lanes: 64, SessionsAndEntries: 25_000,
			Displays: 500, CrewConsoles: 200, PublicReaders: 10_000,
		}
	default:
		return capacityProfile{}, fmt.Errorf("unknown capacity profile %q", name)
	}
	return profile, nil
}

func selectedCapacityProfile(t *testing.T) capacityProfile {
	t.Helper()
	name := os.Getenv("BEAMERS_CAPACITY_PROFILE")
	if name == "" {
		name = "stress"
	}
	profile, err := capacityProfileNamed(name)
	if err != nil {
		t.Fatal(err)
	}
	return profile
}

type capacityTarget struct {
	Origin             string           `json:"origin"`
	Profile            string           `json:"profile"`
	Envelope           capacityEnvelope `json:"envelope"`
	Hardware           capacityHardware `json:"hardware"`
	ServerHostname     string           `json:"server_hostname"`
	ProbeToken         string           `json:"probe_token"`
	SessionToken       string           `json:"session_token"`
	EventID            int              `json:"event_id"`
	LiveSessionID      int              `json:"live_session_id"`
	DisplayCredentials []string         `json:"display_credentials"`
}

func capacityCertificationError(profile capacityProfile, role string) error {
	if !profile.Certified {
		return fmt.Errorf("capacity profile %q is diagnostic only", profile.Name)
	}
	if role != "" && role != "combined" {
		return errors.New("capacity certification requires the combined hosted topology")
	}
	if os.Getenv("RUNNER_ENVIRONMENT") != "github-hosted" ||
		runtime.GOOS != "linux" ||
		runtime.GOARCH != "amd64" {
		return errors.New("capacity certification requires a GitHub-hosted Linux AMD64 runner")
	}
	return nil
}

func TestCapacityProfileRejectsUnknown(t *testing.T) {
	t.Parallel()
	if _, err := capacityProfileNamed("unknown"); err == nil {
		t.Fatal("unknown capacity profile accepted")
	}
}

func TestCapacityProfiles(t *testing.T) {
	t.Parallel()
	tests := map[string]capacityEnvelope{
		"small-conference": {
			Locations: 6, Lanes: 3, SessionsAndEntries: 75,
			Displays: 20, CrewConsoles: 10, PublicReaders: 500,
		},
		"small-demoparty": {
			Locations: 4, Lanes: 2, SessionsAndEntries: 250,
			Displays: 15, CrewConsoles: 5, PublicReaders: 250,
		},
		"large-conference": {
			Locations: 70, Lanes: 40, SessionsAndEntries: 1_500,
			Displays: 150, CrewConsoles: 75, PublicReaders: 10_000,
		},
		"large-demoparty": {
			Locations: 4, Lanes: 4, SessionsAndEntries: 750,
			Displays: 30, CrewConsoles: 40, PublicReaders: 2_000,
		},
	}
	for name, want := range tests {
		profile, err := capacityProfileNamed(name)
		if err != nil {
			t.Fatalf("capacityProfileNamed(%q): %v", name, err)
		}
		if profile.Name != name || profile.Envelope != want || !profile.Certified {
			t.Errorf("capacityProfileNamed(%q) = %+v, want certified %+v", name, profile, want)
		}
	}
}

func TestCapacityWorkflowProfiles(t *testing.T) {
	t.Parallel()
	workflow, err := os.ReadFile(
		filepath.Join("..", "..", ".github", "workflows", "capacity.yml"),
	)
	if err != nil {
		t.Fatal(err)
	}
	contents := string(workflow)
	profiles := []string{
		"small-conference",
		"small-demoparty",
		"large-conference",
		"large-demoparty",
	}
	for _, profile := range profiles {
		if count := strings.Count(contents, profile); count != 2 {
			t.Errorf("workflow contains profile %q %d times, want choice and all matrix", profile, count)
		}
	}
	const all = `["small-conference","small-demoparty","large-conference","large-demoparty","stress"]`
	if !strings.Contains(contents, all) {
		t.Error("workflow all matrix does not contain five secondary profiles")
	}
	for _, legacy := range []string{"netuk", "nova", "fosdem", "revision"} {
		if strings.Contains(contents, "- "+legacy) ||
			strings.Contains(contents, `"`+legacy+`"`) {
			t.Errorf("workflow retains legacy profile %q", legacy)
		}
	}
}

func TestCapacitySnapshotReadsTheStageTimerFrame(t *testing.T) {
	t.Parallel()
	fixture, err := os.ReadFile(filepath.Join("..", "displays", "testdata", "frames", "stage-timer.json"))
	if err != nil {
		t.Fatalf("read Stage Timer frame fixture: %v", err)
	}
	var frame displayFrameResponse
	if err = json.Unmarshal(fixture, &frame); err != nil {
		t.Fatalf("decode Stage Timer frame fixture: %v", err)
	}
	reordered := strings.Replace(frame.Main, `data-live-state-revision="4" data-session-id="41"`,
		`data-session-id="41" data-live-state-revision="4"`, 1)
	if reordered == frame.Main {
		t.Fatal("Stage Timer frame fixture has no Session attributes")
	}
	for _, main := range []string{frame.Main, reordered} {
		frame.Main = main
		snapshot := newCapacitySnapshot(frame)
		revision, revisionErr := capacityLiveRevision(snapshot, 41)
		if snapshot.StageTimer == nil || revisionErr != nil || revision != 4 {
			t.Fatalf("capacity snapshot timer %v, revision %d, %v; want an anchor and revision 4",
				snapshot.StageTimer, revision, revisionErr)
		}
		if _, parseErr := time.Parse(time.RFC3339Nano, snapshot.StageTimer.Anchor); parseErr != nil {
			t.Fatalf("parse Stage Timer anchor: %v", parseErr)
		}
	}
}

func TestCapacityLoadArrivalsRemainOrderedWithJitter(t *testing.T) {
	t.Parallel()
	started := time.Unix(0, 0)
	previous := started.Add(-time.Second)
	for arrival := range 200 {
		scheduled := capacityLoadArrival(
			started,
			arrival%100,
			arrival/100,
			100,
			2*time.Second,
		)
		if !scheduled.After(previous) {
			t.Fatalf("arrival %d at %s follows %s", arrival, scheduled, previous)
		}
		previous = scheduled
	}
}

func TestCapacityCertificationDurationCollectsRequiredCommands(t *testing.T) {
	t.Parallel()
	started := time.Unix(0, 0)
	deadline := started.Add(capacityCertificationDuration)
	samples := 0
	for capacityCommandArrival(started, samples, capacityCommandInterval).Before(deadline) {
		samples++
	}
	if samples < 200 {
		t.Fatalf("certification samples = %d, want at least 200", samples)
	}
}

func TestCapacityFreshnessStopsWhenCanceled(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	target := make(chan capacityFreshnessResult)
	done := make(chan struct{})
	go func() {
		observeCapacityFreshness(ctx, &capacityScheduleCache{}, "", time.Now(), target)
		close(done)
	}()
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("freshness observer did not stop")
	}
}

func TestCapacityBackgroundCancellationDoesNotReportError(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for range 1_000 {
		target := make(chan error, 1)
		sendCapacityError(ctx, target, ctx.Err())
		select {
		case err := <-target:
			t.Fatalf("canceled background load reported %v", err)
		default:
		}
	}
}

func TestCapacityScheduleCacheCoalescesRevalidation(t *testing.T) {
	t.Parallel()
	cache := capacityScheduleCache{
		expires:     time.Now().Add(publicPollingInterval),
		revalidated: "42",
	}
	if !cache.fresh(true, "42", time.Now()) {
		t.Error("cache missed a completed revalidation")
	}
	if cache.fresh(true, "43", time.Now()) {
		t.Error("cache suppressed an independent revalidation")
	}
}

func TestCapacityFixtureServesCanonicalPublicSchedule(t *testing.T) {
	t.Parallel()
	fixture := prepareCapacityFixture(t, capacityEnvelope{
		Locations: 2, Lanes: 2, SessionsAndEntries: 2,
		Displays: 1, CrewConsoles: 1, PublicReaders: 1,
	})
	application, _ := newCapacityApplication(t, fixture, nil)
	response := httptest.NewRecorder()
	application.ServeHTTP(
		response,
		httptest.NewRequestWithContext(
			t.Context(),
			http.MethodGet,
			"/events/"+capacityEventSlug+"/schedule",
			http.NoBody,
		),
	)
	if response.Code != http.StatusOK {
		t.Fatalf("canonical capacity Schedule = %d, want %d", response.Code, http.StatusOK)
	}
}

func TestCapacityFanoutSummarizesEachCommandFirst(t *testing.T) {
	t.Parallel()
	found := summarizeCapacityFanout([][]time.Duration{
		{10 * time.Millisecond, 20 * time.Millisecond, 30 * time.Millisecond},
		{100 * time.Millisecond, 200 * time.Millisecond, 300 * time.Millisecond},
	})
	if len(found.PerCommand) != 2 ||
		found.PerCommand[0].P50MS != 20 ||
		found.PerCommand[1].P95MS != 300 ||
		found.P50.P50MS != 20 ||
		found.P95.P95MS != 300 ||
		found.Maximum.MaxMS != 300 {
		t.Fatalf("fanout summary = %+v", found)
	}
}

func TestCapacityDisplayObjectivesUseCrossCommandSummaries(t *testing.T) {
	t.Parallel()
	commands := make([][]time.Duration, 100)
	for index := range commands {
		commands[index] = []time.Duration{200 * time.Millisecond}
	}
	commands[len(commands)-1] = []time.Duration{300 * time.Millisecond}
	if !capacityDisplayCommitWithinObjectives(summarizeCapacityFanout(commands)) {
		t.Fatal("one sub-2s outlier failed otherwise passing cross-command objectives")
	}
	commands[len(commands)-1] = []time.Duration{2_001 * time.Millisecond}
	if capacityDisplayCommitWithinObjectives(summarizeCapacityFanout(commands)) {
		t.Fatal("maximum-of-maxima objective accepted a Display over 2s")
	}
}

func TestCapacityCertificationAcceptsHostedCombinedTopology(t *testing.T) {
	t.Setenv("RUNNER_ENVIRONMENT", "github-hosted")
	profile, err := capacityProfileNamed("rated")
	if err != nil {
		t.Fatal(err)
	}
	if err = capacityCertificationError(profile, "combined"); err != nil {
		t.Fatalf("GitHub-hosted combined certification rejected: %v", err)
	}
	t.Setenv("RUNNER_ENVIRONMENT", "self-hosted")
	if err = capacityCertificationError(profile, "combined"); err == nil {
		t.Fatal("self-hosted certification accepted")
	}
	t.Setenv("RUNNER_ENVIRONMENT", "github-hosted")
	if err = capacityCertificationError(profile, "generator"); err == nil {
		t.Fatal("remote certification accepted")
	}
	profile, err = capacityProfileNamed("stress")
	if err != nil {
		t.Fatal(err)
	}
	if err = capacityCertificationError(profile, "combined"); err == nil {
		t.Fatal("stress-profile certification accepted")
	}
}

func TestCapacityEvidenceRejectsIncompleteProvenanceAndUnboundedStress(t *testing.T) {
	t.Parallel()
	hardware := capacityHardware{
		GOOS: "linux", GOARCH: "amd64", CPUs: 4, CPUModel: "test",
		MemoryBytes: 8 << 30, StorageSource: "/dev/root", Filesystem: "ext4",
		NonRotational: true,
	}
	runner := capacityRunner{
		Environment: "github-hosted", Name: "runner", OS: "Linux", Arch: "X64",
		GitHubRunID: "1", GitHubSHA: strings.Repeat("a", 40),
	}
	if err := capacityProvenanceError(hardware, runner); err != nil {
		t.Fatalf("complete provenance rejected: %v", err)
	}
	hardware.CPUModel = ""
	if err := capacityProvenanceError(hardware, runner); err == nil {
		t.Fatal("missing CPU model accepted")
	}
	hardware.CPUModel = "test"
	envelope := capacityEnvelope{
		Displays: 500, CrewConsoles: 200, PublicReaders: 10_000,
	}
	// The combined stress peaks come from the hosted run at be7f38d.
	// A combined reader uses five goroutines and two files.
	combined := capacityResources{
		MaxProcessBytes: 1 << 30, MaxGoroutines: 54_472, MaxOpenFiles: 21_944,
	}
	// The stress envelope allows 10,800 connections. The server uses two
	// goroutines and one file for each, plus the 2,048 constant. The
	// combined process doubles the connection terms and adds 10,000
	// reader, 500 Display, and 3*5*200 Crew goroutines.
	const (
		combinedGoroutines = 58_748
		combinedFiles      = 23_648
		serverGoroutines   = 23_648
		serverFiles        = 12_848
	)
	resources := func(goroutines, files int) capacityResources {
		return capacityResources{
			MaxProcessBytes: 1 << 30, MaxGoroutines: goroutines, MaxOpenFiles: files,
		}
	}
	// A steady stream uses five combined goroutines. A leak adds one for
	// each reader.
	leak := 5*(envelope.PublicReaders+envelope.Displays) + envelope.PublicReaders
	tests := []struct {
		name               string
		resources          capacityResources
		generatorInProcess bool
		accept             bool
	}{
		{"combined stress peaks", combined, true, true},
		{"combined peaks from the server alone", combined, false, false},
		{"combined bounds", resources(combinedGoroutines, combinedFiles), true, true},
		{"combined goroutine bound plus one", resources(combinedGoroutines+1, combinedFiles), true, false},
		{"combined file bound plus one", resources(combinedGoroutines, combinedFiles+1), true, false},
		{"server bounds", resources(serverGoroutines, serverFiles), false, true},
		{"server goroutine bound plus one", resources(serverGoroutines+1, serverFiles), false, false},
		{"server file bound plus one", resources(serverGoroutines, serverFiles+1), false, false},
		{"one leaked goroutine per reader", resources(leak, combined.MaxOpenFiles), true, false},
		{"one more file per reader", resources(
			combined.MaxGoroutines,
			combined.MaxOpenFiles+envelope.PublicReaders,
		), true, false},
		{"unbounded memory", capacityResources{
			MaxProcessBytes: 7 << 30,
			MaxGoroutines:   combined.MaxGoroutines,
			MaxOpenFiles:    combined.MaxOpenFiles,
		}, true, false},
	}
	for _, test := range tests {
		err := capacityResourceBoundError(
			hardware,
			envelope,
			test.resources,
			test.generatorInProcess,
		)
		if test.accept && err != nil {
			t.Errorf("%s rejected: %v", test.name, err)
		}
		if !test.accept && err == nil {
			t.Errorf("%s accepted", test.name)
		}
	}
}

func TestCapacityEnvelope(t *testing.T) {
	t.Parallel()
	if os.Getenv("BEAMERS_CAPACITY_SOAK") != "1" {
		t.Skip("set BEAMERS_CAPACITY_SOAK=1 to run the reference capacity soak")
	}
	profile := selectedCapacityProfile(t)
	certify := os.Getenv("BEAMERS_CAPACITY_CERTIFY") == "1"
	role := os.Getenv("BEAMERS_CAPACITY_ROLE")
	if certify {
		if err := capacityCertificationError(profile, role); err != nil {
			t.Fatal(err)
		}
	}
	duration := capacityDuration(t, certify)
	switch role {
	case "", "combined":
		runCombinedCapacity(t, profile, duration, certify)
	case "server":
		serveCapacityTarget(t, profile, duration)
	case "generator":
		runRemoteCapacity(t, profile, duration, certify)
	default:
		t.Fatalf("unknown BEAMERS_CAPACITY_ROLE %q", role)
	}
}

func runCombinedCapacity(
	t *testing.T,
	profile capacityProfile,
	duration time.Duration,
	certify bool,
) {
	t.Helper()
	fixture := prepareCapacityFixture(t, profile.Envelope)
	backupLoad := newCapacityBackupLoad(t, os.Getenv("BEAMERS_CAPACITY_BACKUP"))
	application, displayStream := newCapacityApplication(t, fixture, backupLoad)
	probe := newCapacityProbe(t, application)
	origin := httptest.NewServer(probe)
	t.Cleanup(origin.Close)
	target := capacityTargetForFixture(
		t,
		origin.URL,
		profile,
		fixture,
		probe.token,
	)
	backupLoad.start(application)
	runCapacityLoad(t, target, duration, certify, true)
	backupLoad.verify(t)
	// prepareCapacityFixture always creates exactly two real Sessions; the
	// rest of the envelope is Competition Entries, so only the Entry
	// tested-maximum can be crossed here.
	if profile.Envelope.SessionsAndEntries-2 >= testedEntries {
		verifyCapacityWarning(
			t,
			application,
			fixture,
			displayStream,
			profile.Envelope,
		)
	}
}

func newCapacityApplication(
	t *testing.T,
	fixture capacityFixture,
	backupLoad *capacityBackupLoad,
) (*application, *displaystream.Hub) {
	t.Helper()
	displayStream := fixture.displayStream
	programStream, err := displaystream.NewProcess(displaySubscriberQueueCapacity)
	if err != nil {
		t.Fatalf("create Program Output stream: %v", err)
	}
	config := applicationConfig{
		Config: Config{
			DataDir: fixture.dataDir, AttachmentsDir: filepath.Join(fixture.dataDir, "attachments"),
			BuildVersion: "capacity", Logger: slog.New(slog.DiscardHandler),
			TracerProvider: tracenoop.NewTracerProvider(),
			MeterProvider:  metricnoop.NewMeterProvider(),
			Propagator:     propagation.TraceContext{},
		},
		Installation: fixture.installation,
		ListenerAddress: &net.TCPAddr{
			IP: net.ParseIP("127.0.0.1"), Port: 8080,
		},
		DisplayStream:  displayStream,
		ProgramStream:  programStream,
		ScheduleStream: fixture.scheduleStream,
	}
	backupLoad.configure(t, &config)
	application, err := newApplication(t.Context(), config)
	if err != nil {
		t.Fatalf("build capacity application: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := application.Close(); closeErr != nil {
			t.Errorf("close capacity application: %v", closeErr)
		}
	})
	return application, displayStream
}

// runCapacityLoad drives the workload against target. generatorInProcess
// tells whether the generator shares the process that the server probe
// samples.
func runCapacityLoad(
	t *testing.T,
	target capacityTarget,
	duration time.Duration,
	certify bool,
	generatorInProcess bool,
) {
	t.Helper()
	profile, err := capacityProfileNamed(target.Profile)
	if err != nil {
		t.Fatal(err)
	}
	if target.Envelope != profile.Envelope {
		t.Fatalf(
			"capacity target envelope = %+v, want profile %+v",
			target.Envelope,
			profile.Envelope,
		)
	}
	envelope := target.Envelope
	connections := capacityConnectionLimit(envelope)
	transport := &http.Transport{
		MaxIdleConns:        connections,
		MaxIdleConnsPerHost: connections,
		MaxConnsPerHost:     connections,
		IdleConnTimeout:     30 * time.Second,
	}
	t.Cleanup(transport.CloseIdleConnections)
	client := &http.Client{Transport: transport, Timeout: 30 * time.Second}
	cache := newCapacityScheduleCache(
		target.Origin+"/events/"+capacityEventSlug,
		client,
	)
	cacheServer := httptest.NewServer(cache)
	t.Cleanup(cacheServer.Close)
	primeCapacitySchedule(t, client, cacheServer.URL)

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	applied := make(chan capacityDisplayApplied, envelope.Displays)
	backgroundErr := make(chan error, 1)
	displayReady := make(chan struct{}, envelope.Displays)
	var displayRequests atomic.Int64
	startCapacityDisplays(
		ctx,
		client,
		target.Origin,
		target.DisplayCredentials,
		target.LiveSessionID,
		applied,
		displayReady,
		backgroundErr,
		&displayRequests,
	)
	waitForCapacityDisplays(t, displayReady, envelope.Displays, backgroundErr)

	authenticatedClient := &http.Client{
		Transport: capacityCookieTransport{
			base: transport,
			cookie: &http.Cookie{
				Name: sessionCookieName, Value: target.SessionToken,
			},
		},
		Timeout: 30 * time.Second,
	}
	var crewRequests atomic.Int64
	var publicRequests atomic.Int64
	publicReady := make(chan struct{})
	var loadGroup sync.WaitGroup
	loadGroup.Add(2)
	go func() {
		defer loadGroup.Done()
		runCapacityCrewLoad(
			ctx,
			authenticatedClient,
			target.Origin,
			target.EventID,
			envelope.CrewConsoles,
			backgroundErr,
			&crewRequests,
		)
	}()
	go func() {
		defer loadGroup.Done()
		runCapacityPublicLoad(
			ctx,
			client,
			cacheServer.URL,
			target.Origin,
			envelope.PublicReaders,
			backgroundErr,
			&publicRequests,
			publicReady,
		)
	}()
	select {
	case <-publicReady:
	case backgroundError := <-backgroundErr:
		t.Fatalf("start capacity public readers: %v", backgroundError)
	case <-time.After(publicPollingInterval + 30*time.Second):
		t.Fatal("capacity public readers did not become ready")
	}

	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatalf("create capacity Operations cookie jar: %v", err)
	}
	operationsClient := *authenticatedClient
	operationsClient.Jar = jar
	operationsClient.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	driver, err := newCapacityOperations(ctx, &operationsClient, target.Origin, target.EventID, target.LiveSessionID)
	if err != nil {
		t.Fatalf("open capacity Operations page: %v", err)
	}
	commandInterval := capacityCommandInterval
	fanoutTimeout := 3 * time.Second
	if !profile.Certified {
		commandInterval = 20 * time.Second
		fanoutTimeout = 30 * time.Second
	}
	metrics := runCapacityCommands(
		ctx,
		t,
		driver,
		cache,
		envelope.Displays,
		duration,
		commandInterval,
		fanoutTimeout,
		applied,
		backgroundErr,
	)
	cancel()
	loadGroup.Wait()
	select {
	case backgroundError := <-backgroundErr:
		t.Fatalf("capacity background load: %v", backgroundError)
	default:
	}

	generatorHostname, err := os.Hostname()
	if err != nil {
		t.Fatalf("read generator hostname: %v", err)
	}
	resources := readCapacityResources(t, client, target)
	runner := inspectCapacityRunner()
	report := capacityReport{
		Profile:  target.Profile,
		Hardware: target.Hardware,
		Runner:   runner,
		Duration: duration.String(),
		Envelope: envelope,
		Topology: capacityTopology{
			ServerHostname:    target.ServerHostname,
			GeneratorHostname: generatorHostname,
			SeparateMachines:  target.ServerHostname != generatorHostname,
		},
		Resources:               resources,
		LiveCommand:             summarizeCapacityLatency(metrics.liveCommands),
		DisplayCommit:           summarizeCapacityFanout(metrics.displayCommit),
		DisplayOperator:         summarizeCapacityFanout(metrics.displayOperator),
		StageTimerMaximumSkewMS: durationMilliseconds(metrics.maximumTimerSkew),
		PublicFreshness:         summarizeCapacityLatency(metrics.publicFreshness),
		CrewRequests:            crewRequests.Load(),
		DisplayRequests:         displayRequests.Load(),
		PublicRequests:          publicRequests.Load(),
	}
	writeCapacityReport(t, report)
	if certify {
		requireCapacityProvenance(t, target.Hardware, runner)
		report.Topology.Certified = verifyCapacityThresholds(t, metrics)
		writeCapacityReport(t, report)
	} else if profile.Name == "stress" {
		verifyCapacityResourceBounds(
			t,
			target.Hardware,
			envelope,
			resources,
			generatorInProcess,
		)
	}
	t.Logf("capacity report: %+v", report)
}

func capacityTargetForFixture(
	t *testing.T,
	origin string,
	profile capacityProfile,
	fixture capacityFixture,
	probeToken string,
) capacityTarget {
	t.Helper()
	hostname, err := os.Hostname()
	if err != nil {
		t.Fatalf("read server hostname: %v", err)
	}
	return capacityTarget{
		Origin:             origin,
		Profile:            profile.Name,
		Envelope:           profile.Envelope,
		Hardware:           inspectCapacityHardware(t, fixture.dataDir),
		ServerHostname:     hostname,
		ProbeToken:         probeToken,
		SessionToken:       fixture.sessionToken,
		EventID:            fixture.eventID,
		LiveSessionID:      fixture.liveSessionID,
		DisplayCredentials: fixture.displayCredentials,
	}
}

func serveCapacityTarget(
	t *testing.T,
	profile capacityProfile,
	duration time.Duration,
) {
	t.Helper()
	fixture := prepareCapacityFixture(t, profile.Envelope)
	application, _ := newCapacityApplication(t, fixture, nil)
	probe := newCapacityProbe(t, application)
	address := os.Getenv("BEAMERS_CAPACITY_LISTEN")
	if address == "" {
		address = "127.0.0.1:8080"
	}
	var listenConfig net.ListenConfig
	listener, err := listenConfig.Listen(t.Context(), "tcp", address)
	if err != nil {
		t.Fatalf("listen for capacity generator: %v", err)
	}
	t.Cleanup(func() {
		_ = listener.Close()
	})
	origin := os.Getenv("BEAMERS_CAPACITY_ORIGIN")
	if origin == "" {
		origin = "http://" + listener.Addr().String()
	}
	target := capacityTargetForFixture(t, origin, profile, fixture, probe.token)
	targetPath := os.Getenv("BEAMERS_CAPACITY_TARGET")
	if targetPath == "" {
		t.Fatal("BEAMERS_CAPACITY_TARGET is required for the capacity server")
	}
	writeCapacityTarget(t, targetPath, target)

	server := &http.Server{
		Handler:           probe,
		ReadHeaderTimeout: 5 * time.Second,
	}
	serveErr := make(chan error, 1)
	go func() {
		serveErr <- server.Serve(listener)
	}()
	t.Logf("capacity server ready; copy %s securely to the generator", targetPath)
	select {
	case <-probe.done:
	case err = <-serveErr:
		if !errors.Is(err, http.ErrServerClosed) {
			t.Fatalf("serve capacity target: %v", err)
		}
	case <-time.After(duration + 5*time.Minute):
		t.Fatal("capacity generator did not finish before the server deadline")
	}
	shutdownCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err = server.Shutdown(shutdownCtx); err != nil {
		t.Fatalf("shut down capacity server: %v", err)
	}
}

func runRemoteCapacity(
	t *testing.T,
	profile capacityProfile,
	duration time.Duration,
	certify bool,
) {
	t.Helper()
	targetPath := os.Getenv("BEAMERS_CAPACITY_TARGET")
	if targetPath == "" {
		t.Fatal("BEAMERS_CAPACITY_TARGET is required for the capacity generator")
	}
	target := readCapacityTarget(t, targetPath)
	if err := validateCapacityTarget(target); err != nil {
		t.Fatal(err)
	}
	if target.Profile != profile.Name {
		t.Fatalf(
			"capacity target profile = %q, generator profile = %q",
			target.Profile,
			profile.Name,
		)
	}
	t.Cleanup(func() {
		finishCapacityTarget(t, target)
	})
	runCapacityLoad(t, target, duration, certify, false)
}

func validateCapacityTarget(target capacityTarget) error {
	profile, err := capacityProfileNamed(target.Profile)
	if err != nil {
		return err
	}
	if target.Envelope != profile.Envelope ||
		target.ProbeToken == "" ||
		target.SessionToken == "" ||
		target.EventID <= 0 ||
		target.LiveSessionID <= 0 ||
		len(target.DisplayCredentials) != target.Envelope.Displays {
		return errors.New("capacity target is incomplete or does not match its profile")
	}
	origin, err := url.Parse(target.Origin)
	if err != nil || origin.Hostname() == "" {
		return errors.New("capacity target has an invalid origin")
	}
	if origin.Scheme == "https" {
		return nil
	}
	address := net.ParseIP(origin.Hostname())
	if origin.Scheme != "http" ||
		(origin.Hostname() != "localhost" && (address == nil || !address.IsLoopback())) {
		return errors.New("capacity target must use HTTPS or a loopback HTTP tunnel")
	}
	return nil
}

func writeCapacityTarget(t *testing.T, path string, target capacityTarget) {
	t.Helper()
	encoded, err := json.MarshalIndent(target, "", "  ")
	if err != nil {
		t.Fatalf("encode capacity target: %v", err)
	}
	if err = os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("create capacity target directory: %v", err)
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatalf("create capacity target without overwrite: %v", err)
	}
	_, writeErr := file.Write(append(encoded, '\n'))
	closeErr := file.Close()
	if err = errors.Join(writeErr, closeErr); err != nil {
		t.Fatalf("write capacity target: %v", err)
	}
}

func readCapacityTarget(t *testing.T, path string) capacityTarget {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("inspect capacity target: %v", err)
	}
	if info.Mode().Perm()&0o077 != 0 {
		t.Fatal("capacity target must not be readable by group or other users")
	}
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read capacity target: %v", err)
	}
	var target capacityTarget
	if err = json.Unmarshal(content, &target); err != nil {
		t.Fatalf("decode capacity target: %v", err)
	}
	return target
}

const capacityProbeHeader = "X-Beamers-Capacity-Probe"

type capacityProbe struct {
	next      http.Handler
	token     string
	resources *capacityResourceSampler
	done      chan struct{}
	finish    sync.Once
}

func newCapacityProbe(t *testing.T, next http.Handler) *capacityProbe {
	t.Helper()
	var token [32]byte
	if _, err := rand.Read(token[:]); err != nil {
		t.Fatalf("create capacity probe token: %v", err)
	}
	return &capacityProbe{
		next:      next,
		token:     hex.EncodeToString(token[:]),
		resources: newCapacityResourceSampler(t.Context()),
		done:      make(chan struct{}),
	}
}

func (probe *capacityProbe) ServeHTTP(response http.ResponseWriter, request *http.Request) {
	switch request.URL.Path {
	case "/capacity-probe/resources":
		if request.Method != http.MethodGet ||
			request.Header.Get(capacityProbeHeader) != probe.token {
			http.NotFound(response, request)
			return
		}
		resources, err := probe.resources.current()
		if err != nil {
			http.Error(response, "capacity resource evidence unavailable", http.StatusServiceUnavailable)
			return
		}
		response.Header().Set("Content-Type", "application/json")
		if err = json.NewEncoder(response).Encode(resources); err != nil {
			return
		}
	case "/capacity-probe/finish":
		if request.Method != http.MethodPost ||
			request.Header.Get(capacityProbeHeader) != probe.token {
			http.NotFound(response, request)
			return
		}
		probe.finish.Do(func() {
			close(probe.done)
		})
		response.WriteHeader(http.StatusNoContent)
	default:
		probe.next.ServeHTTP(response, request)
	}
}

type capacityResources struct {
	MaxHeapAllocBytes int64 `json:"max_heap_alloc_bytes"`
	MaxProcessBytes   int64 `json:"max_process_bytes"`
	MaxGoroutines     int   `json:"max_goroutines"`
	MaxOpenFiles      int   `json:"max_open_files"`
}

type capacityResourceSampler struct {
	mu           sync.Mutex
	currentValue capacityResources
	err          error
}

func newCapacityResourceSampler(ctx context.Context) *capacityResourceSampler {
	sampler := &capacityResourceSampler{}
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			if err := sampler.sample(); err != nil {
				sampler.fail(err)
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	return sampler
}

func (sampler *capacityResourceSampler) sample() error {
	var memory runtime.MemStats
	runtime.ReadMemStats(&memory)
	var usage syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &usage); err != nil {
		return fmt.Errorf("read process resource use: %w", err)
	}
	openFiles, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		return fmt.Errorf("count process file descriptors: %w", err)
	}
	sampler.mu.Lock()
	defer sampler.mu.Unlock()
	sampler.currentValue.MaxHeapAllocBytes = max(
		sampler.currentValue.MaxHeapAllocBytes,
		int64(memory.Alloc),
	)
	sampler.currentValue.MaxProcessBytes = max(
		sampler.currentValue.MaxProcessBytes,
		usage.Maxrss*1024,
	)
	sampler.currentValue.MaxGoroutines = max(
		sampler.currentValue.MaxGoroutines,
		runtime.NumGoroutine(),
	)
	sampler.currentValue.MaxOpenFiles = max(
		sampler.currentValue.MaxOpenFiles,
		len(openFiles),
	)
	return nil
}

func (sampler *capacityResourceSampler) fail(err error) {
	sampler.mu.Lock()
	defer sampler.mu.Unlock()
	if sampler.err == nil {
		sampler.err = err
	}
}

func (sampler *capacityResourceSampler) current() (capacityResources, error) {
	if err := sampler.sample(); err != nil {
		sampler.fail(err)
	}
	sampler.mu.Lock()
	defer sampler.mu.Unlock()
	return sampler.currentValue, sampler.err
}

func readCapacityResources(
	t *testing.T,
	client *http.Client,
	target capacityTarget,
) capacityResources {
	t.Helper()
	request, err := http.NewRequestWithContext(
		t.Context(),
		http.MethodGet,
		target.Origin+"/capacity-probe/resources",
		http.NoBody,
	)
	if err != nil {
		t.Fatalf("create capacity resource request: %v", err)
	}
	request.Header.Set(capacityProbeHeader, target.ProbeToken)
	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("read capacity resources: %v", err)
	}
	if response.StatusCode != http.StatusOK {
		_ = response.Body.Close()
		t.Fatalf("capacity resources status = %d", response.StatusCode)
	}
	var resources capacityResources
	decodeErr := json.NewDecoder(response.Body).Decode(&resources)
	closeErr := response.Body.Close()
	if err = errors.Join(decodeErr, closeErr); err != nil {
		t.Fatalf("decode capacity resources: %v", err)
	}
	if resources.MaxHeapAllocBytes == 0 ||
		resources.MaxProcessBytes == 0 ||
		resources.MaxGoroutines == 0 {
		t.Fatalf("capacity resource evidence = %+v", resources)
	}
	return resources
}

func finishCapacityTarget(t *testing.T, target capacityTarget) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(
		ctx,
		http.MethodPost,
		target.Origin+"/capacity-probe/finish",
		http.NoBody,
	)
	if err != nil {
		t.Errorf("create capacity finish request: %v", err)
		return
	}
	request.Header.Set(capacityProbeHeader, target.ProbeToken)
	response, err := (&http.Client{Timeout: 5 * time.Second}).Do(request)
	if err != nil {
		t.Errorf("finish capacity target: %v", err)
		return
	}
	if closeErr := response.Body.Close(); closeErr != nil {
		t.Errorf("close capacity finish response: %v", closeErr)
	}
	if response.StatusCode != http.StatusNoContent {
		t.Errorf("capacity finish status = %d", response.StatusCode)
	}
}

func BenchmarkCapacityDisplaySnapshotFanout(b *testing.B) {
	profile, err := capacityProfileNamed("rated")
	if err != nil {
		b.Fatal(err)
	}
	envelope := profile.Envelope
	fixture := prepareCapacityFixture(b, envelope)
	displayStream, err := displaystream.NewProcess(displaySubscriberQueueCapacity)
	if err != nil {
		b.Fatalf("create Display stream: %v", err)
	}
	programStream, err := displaystream.NewProcess(displaySubscriberQueueCapacity)
	if err != nil {
		b.Fatalf("create Program Output stream: %v", err)
	}
	application, err := newApplication(b.Context(), applicationConfig{
		Config: Config{
			DataDir: fixture.dataDir, AttachmentsDir: filepath.Join(fixture.dataDir, "attachments"),
			BuildVersion: "benchmark", Logger: slog.New(slog.DiscardHandler),
			TracerProvider: tracenoop.NewTracerProvider(),
			MeterProvider:  metricnoop.NewMeterProvider(),
			Propagator:     propagation.TraceContext{},
		},
		Installation: fixture.installation,
		ListenerAddress: &net.TCPAddr{
			IP: net.ParseIP("127.0.0.1"), Port: 8080,
		},
		DisplayStream: displayStream,
		ProgramStream: programStream,
	})
	if err != nil {
		b.Fatalf("build capacity application: %v", err)
	}
	b.Cleanup(func() {
		if closeErr := application.Close(); closeErr != nil {
			b.Errorf("close capacity application: %v", closeErr)
		}
	})
	origin := httptest.NewServer(application)
	b.Cleanup(origin.Close)
	transport := &http.Transport{
		MaxIdleConns:        envelope.Displays,
		MaxIdleConnsPerHost: envelope.Displays,
		MaxConnsPerHost:     envelope.Displays,
	}
	b.Cleanup(transport.CloseIdleConnections)
	client := &http.Client{Transport: transport, Timeout: 30 * time.Second}

	for _, benchmark := range []struct {
		name  string
		limit int
	}{
		{name: "mode=serialized", limit: 1},
		{name: "mode=pooled", limit: envelope.Displays},
	} {
		b.Run(benchmark.name, func(b *testing.B) {
			for b.Loop() {
				semaphore := make(chan struct{}, benchmark.limit)
				var failed atomic.Bool
				var requests sync.WaitGroup
				for _, credential := range fixture.displayCredentials {
					requests.Go(func() {
						semaphore <- struct{}{}
						_, _, snapshotErr := fetchCapacitySnapshot(
							b.Context(),
							client,
							origin.URL,
							credential,
						)
						<-semaphore
						if snapshotErr != nil {
							failed.Store(true)
						}
					})
				}
				requests.Wait()
				if failed.Load() {
					b.Fatal("fetch capacity Display Snapshot")
				}
			}
			b.ReportMetric(float64(envelope.Displays), "snapshots/op")
		})
	}
}

type capacityFixture struct {
	dataDir            string
	scheduleStream     *displaystream.Hub
	displayStream      *displaystream.Hub
	installation       *operations.Installation
	actor              auth.Account
	sessionToken       string
	eventID            int
	liveSessionID      int
	competitionID      int
	displayCredentials []string
}

func prepareCapacityFixture(tb testing.TB, envelope capacityEnvelope) capacityFixture {
	tb.Helper()
	t := tb
	dataDir := filepath.Join(t.TempDir(), "installation")
	if err := operations.Initialize(t.Context(), dataDir); err != nil {
		t.Fatalf("initialize capacity installation: %v", err)
	}
	installation, err := operations.OpenInstallation(t.Context(), dataDir)
	if err != nil {
		t.Fatalf("open capacity installation: %v", err)
	}
	bootstrap, err := installation.Authentication().Accounts().IssueBootstrap(t.Context())
	if err != nil {
		t.Fatalf("issue capacity bootstrap: %v", err)
	}
	const password = "correct horse battery staple"
	session, err := installation.Authentication().Accounts().BootstrapAdministrator(
		t.Context(),
		bootstrap,
		"Capacity Administrator",
		password, auth.CrewSession)

	if err != nil {
		t.Fatalf("bootstrap capacity Administrator: %v", err)
	}
	now := time.Now().UTC()
	event, err := installation.Events().Create(t.Context(), session.Account, events.CreateInput{
		Name: "Capacity Event", PlannedStartDate: now.Format(time.DateOnly),
		PlannedEndDate: now.AddDate(0, 0, 1).Format(time.DateOnly),
		Timezone:       "UTC", EventLocale: "en-US", ContentLanguage: "en",
		EventDayBoundary: "06:00", EntryDefaultDisposition: "Included",
		CommandID: "capacity-create-event",
	})
	if err != nil {
		t.Fatalf("create capacity Event: %v", err)
	}
	if _, err = installation.Events().GrantEventAccess(
		t.Context(),
		session.Account,
		event.ID,
		session.Account.ID,
		"Producer",
		"capacity-grant-producer",
	); err != nil {
		t.Fatalf("grant capacity Producer: %v", err)
	}
	actor, err := installation.Authentication().Sessions().Authenticate(
		t.Context(),
		session.Token,
	)
	if err != nil {
		t.Fatalf("refresh capacity authorization: %v", err)
	}
	session.Account = actor
	event, err = installation.Events().Update(t.Context(), actor, event.ID, events.CreateInput{
		Name: event.Name, Public: true, PublicSlug: capacityEventSlug,
		PlannedStartDate: event.PlannedStartDate, PlannedEndDate: event.PlannedEndDate,
		Timezone: event.Timezone, EventLocale: event.EventLocale,
		ContentLanguage: event.ContentLanguage, EventDayBoundary: event.EventDayBoundary,
		EntryDefaultDisposition:        event.EntryDefaultDisposition,
		SubmissionEligibility:          event.SubmissionEligibility,
		VotingMethod:                   event.VotingMethod,
		SelfVotePolicy:                 event.SelfVotePolicy,
		TargetAdjustmentPresetsSeconds: event.TargetAdjustmentPresetsSeconds,
		CommandID:                      "capacity-publish-event", ExpectedRevision: event.Revision,
	})
	if err != nil {
		t.Fatalf("publish capacity Event: %v", err)
	}
	edit := capacityDraft(event.ID, now, envelope)
	if _, err = installation.RundownCommands().EditDraft(
		t.Context(),
		session.Account,
		edit,
	); err != nil {
		t.Fatalf("stage capacity Rundown: %v", err)
	}
	preview, err := installation.RundownQueries().PublishPreview(
		t.Context(),
		session.Account,
		rundown.PublishPreviewInput{EventID: event.ID},
	)
	if err != nil {
		t.Fatalf("preview capacity Rundown: %v", err)
	}
	if len(preview.ValidationFailures) != 0 {
		t.Fatalf("capacity Publish validation = %v", preview.ValidationFailures)
	}
	if _, err = installation.RundownCommands().Publish(
		t.Context(),
		session.Account,
		rundown.PublishInput{
			EventID:   event.ID,
			CommandID: "capacity-publish-rundown",
			Confirmation: rundown.PublishConfirmation{
				DraftRevision:      preview.DraftRevision,
				PublishedRevision:  preview.PublishedRevision,
				ChangeIDs:          preview.ChangeIDs,
				Fingerprint:        preview.Fingerprint,
				AffectedDisplayIDs: preview.AffectedDisplayIDs,
			},
		},
	); err != nil {
		t.Fatalf("publish capacity Rundown: %v", err)
	}
	published, err := installation.RundownQueries().CrewRundown(
		t.Context(),
		session.Account,
		event.ID,
	)
	if err != nil {
		t.Fatalf("load capacity Rundown: %v", err)
	}
	var liveSessionID, competitionID, locationID int
	for _, location := range published.Locations {
		if location.Name == "Location 01" {
			locationID = location.ID
		}
	}
	for _, item := range published.Sessions {
		switch item.Title {
		case "Capacity Stage":
			liveSessionID = item.ID
		case "Capacity Competition":
			competitionID = item.ID
		}
	}
	if liveSessionID == 0 || competitionID == 0 || locationID == 0 {
		t.Fatalf(
			"capacity identities = live %d competition %d location %d",
			liveSessionID,
			competitionID,
			locationID,
		)
	}
	if err = installation.Close(); err != nil {
		t.Fatalf("close capacity fixture before bulk load: %v", err)
	}
	credentials := bulkLoadCapacityRecords(
		t,
		filepath.Join(dataDir, "beamers.db"),
		event.ID,
		competitionID,
		locationID,
		envelope,
	)
	// The commands notify the Displays and the public Schedule through
	// the installation, so the reopened installation owns the streams that
	// the capacity application serves.
	scheduleStream, err := displaystream.NewProcess(displaySubscriberQueueCapacity)
	if err != nil {
		t.Fatalf("create capacity Schedule stream: %v", err)
	}
	displayStream, err := displaystream.NewProcess(displaySubscriberQueueCapacity)
	if err != nil {
		t.Fatalf("create capacity Display stream: %v", err)
	}
	installation, err = operations.OpenInstallationWithConfig(t.Context(), operations.OpenConfig{
		DataDir:          dataDir,
		NotifyDisplays:   displayStream.Notify,
		NotifySchedule:   scheduleStream.Notify,
		SchedulePosition: func() uint64 { return scheduleStream.Cursor().Position },
		RundownPosition: func() uint64 {
			return displayStream.Cursor().Position + scheduleStream.Cursor().Position
		},
	})
	if err != nil {
		t.Fatalf("reopen capacity installation: %v", err)
	}
	actor, err = installation.Authentication().Sessions().Authenticate(
		t.Context(),
		session.Token,
	)
	if err != nil {
		t.Fatalf("authenticate capacity session: %v", err)
	}
	preflight, err := installation.Activation().Preflight(
		t.Context(),
		actor,
		event.ID,
	)
	if err != nil {
		t.Fatalf("preflight capacity Event: %v", err)
	}
	if len(preflight.Blockers) != 0 {
		t.Fatalf("capacity Activation blockers = %+v", preflight.Blockers)
	}
	if _, err = installation.Activation().Activate(
		t.Context(),
		actor,
		activation.ActivateInput{
			EventID:      event.ID,
			CommandID:    "capacity-activate-event",
			Confirmation: preflight.Confirmation,
		},
	); err != nil {
		t.Fatalf("activate capacity Event: %v", err)
	}
	counts, err := installation.Capacity(t.Context())
	if err != nil {
		t.Fatalf("count capacity fixture: %v", err)
	}
	if counts.Locations != envelope.Locations ||
		counts.Lanes != envelope.Lanes ||
		counts.Displays != envelope.Displays ||
		counts.Sessions+counts.Entries != envelope.SessionsAndEntries {
		t.Fatalf("capacity fixture counts = %+v", counts)
	}
	return capacityFixture{
		dataDir:            dataDir,
		scheduleStream:     scheduleStream,
		displayStream:      displayStream,
		installation:       installation,
		actor:              actor,
		sessionToken:       session.Token,
		eventID:            event.ID,
		liveSessionID:      liveSessionID,
		competitionID:      competitionID,
		displayCredentials: credentials,
	}
}

func capacityDraft(
	eventID int,
	now time.Time,
	envelope capacityEnvelope,
) rundown.EditDraftInput {
	locations := make([]rundown.LocationDraftInput, 0, envelope.Locations)
	lanes := make([]rundown.LaneDraftInput, 0, envelope.Lanes)
	for index := 1; index <= envelope.Locations; index++ {
		locationRef := fmt.Sprintf("location-%02d", index)
		locations = append(locations, rundown.LocationDraftInput{
			Ref:  locationRef,
			Name: fmt.Sprintf("Location %02d", index),
		})
	}
	for index := 1; index <= envelope.Lanes; index++ {
		locationRef := fmt.Sprintf("location-%02d", (index-1)%envelope.Locations+1)
		lanes = append(lanes, rundown.LaneDraftInput{
			Ref:      fmt.Sprintf("lane-%02d", index),
			Name:     fmt.Sprintf("Lane %02d", index),
			Location: rundown.TargetRef{Ref: locationRef},
		})
	}
	start := now.Add(-time.Minute)
	return rundown.EditDraftInput{
		EventID:   eventID,
		CommandID: "capacity-stage-rundown",
		Locations: locations,
		Lanes:     lanes,
		Sessions: []rundown.SessionDraftInput{
			{
				Ref:                "capacity-stage",
				Title:              "Capacity Stage",
				Type:               rundown.SessionPresentation,
				AudienceVisibility: rundown.AudiencePublic,
				PlannedStart:       start,
				PlannedEnd:         start.Add(capacityStageDuration),
				TimingPolicy:       rundown.TimingFixedDuration,
				MinimumDuration:    time.Minute,
				StartBoundary:      rundown.BoundarySoft,
				EndBoundary:        rundown.BoundarySoft,
				Lanes:              []rundown.TargetRef{{Ref: "lane-01"}},
				Locations:          []rundown.TargetRef{{Ref: "location-01"}},
			},
			{
				Ref:                "capacity-competition",
				Title:              "Capacity Competition",
				Type:               rundown.SessionCompetition,
				AudienceVisibility: rundown.AudiencePublic,
				PlannedStart:       start.Add(3 * time.Hour),
				PlannedEnd:         start.Add(5 * time.Hour),
				TimingPolicy:       rundown.TimingFixedDuration,
				MinimumDuration:    time.Minute,
				StartBoundary:      rundown.BoundarySoft,
				EndBoundary:        rundown.BoundarySoft,
				SubmissionDeadline: now.Add(time.Hour),
				EntryDefault:       rundown.EntryIncluded,
				Lanes:              []rundown.TargetRef{{Ref: "lane-02"}},
				Locations:          []rundown.TargetRef{{Ref: "location-02"}},
			},
		},
	}
}

func bulkLoadCapacityRecords(
	tb testing.TB,
	databasePath string,
	eventID int,
	competitionID int,
	locationID int,
	envelope capacityEnvelope,
) []string {
	tb.Helper()
	t := tb
	database, err := sql.Open("sqlite", databasePath)
	if err != nil {
		t.Fatalf("open capacity database: %v", err)
	}
	defer func() {
		if closeErr := database.Close(); closeErr != nil {
			t.Errorf("close capacity database: %v", closeErr)
		}
	}()
	transaction, err := database.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatalf("begin capacity bulk load: %v", err)
	}
	defer func() {
		_ = transaction.Rollback()
	}()
	entryStatement, err := transaction.PrepareContext(
		t.Context(),
		`INSERT INTO competition_entries
			(name, public_details, disposition, created_at, event_id, competition_session_id)
		 VALUES (?, ?, 'Included', ?, ?, ?)`,
	)
	if err != nil {
		t.Fatalf("prepare capacity Entries: %v", err)
	}
	defer func() {
		if closeErr := entryStatement.Close(); closeErr != nil {
			t.Errorf("close capacity Entry statement: %v", closeErr)
		}
	}()
	for index := 1; index <= envelope.SessionsAndEntries-2; index++ {
		if _, err = entryStatement.ExecContext(
			t.Context(),
			fmt.Sprintf("Entry %05d", index),
			"Capacity fixture",
			time.Unix(int64(index), 0).UTC(),
			eventID,
			competitionID,
		); err != nil {
			t.Fatalf("insert capacity Entry %d: %v", index, err)
		}
	}
	displayStatement, err := transaction.PrepareContext(
		t.Context(),
		`INSERT INTO displays (name, created_at, enrolled_at) VALUES (?, ?, ?)`,
	)
	if err != nil {
		t.Fatalf("prepare capacity Displays: %v", err)
	}
	defer func() {
		if closeErr := displayStatement.Close(); closeErr != nil {
			t.Errorf("close capacity Display statement: %v", closeErr)
		}
	}()
	credentialStatement, err := transaction.PrepareContext(
		t.Context(),
		`INSERT INTO display_credentials (token_hash, created_at, display_id)
		 VALUES (?, ?, ?)`,
	)
	if err != nil {
		t.Fatalf("prepare capacity Display credentials: %v", err)
	}
	defer func() {
		if closeErr := credentialStatement.Close(); closeErr != nil {
			t.Errorf("close capacity Display credential statement: %v", closeErr)
		}
	}()
	assignmentStatement, err := transaction.PrepareContext(
		t.Context(),
		`INSERT INTO display_assignments
			(view_key, display_group_keys, created_at, updated_at, display_id, event_id, location_id)
		 VALUES (?, '[]', ?, ?, ?, ?, ?)`,
	)
	if err != nil {
		t.Fatalf("prepare capacity Display Assignments: %v", err)
	}
	defer func() {
		if closeErr := assignmentStatement.Close(); closeErr != nil {
			t.Errorf("close capacity Display Assignment statement: %v", closeErr)
		}
	}()
	credentials := make([]string, 0, envelope.Displays)
	for index := 1; index <= envelope.Displays; index++ {
		now := time.Unix(int64(index), 0).UTC()
		result, execErr := displayStatement.ExecContext(
			t.Context(),
			fmt.Sprintf("Display %03d", index),
			now,
			now,
		)
		if execErr != nil {
			t.Fatalf("insert capacity Display %d: %v", index, execErr)
		}
		displayID, execErr := result.LastInsertId()
		if execErr != nil {
			t.Fatalf("read capacity Display %d identity: %v", index, execErr)
		}
		tokenBytes := sha256.Sum256(fmt.Appendf(nil, "capacity-display-%d", index))
		token := base64.RawURLEncoding.EncodeToString(tokenBytes[:])
		tokenHash := sha256.Sum256([]byte(token))
		if _, execErr = credentialStatement.ExecContext(
			t.Context(),
			hex.EncodeToString(tokenHash[:]),
			now,
			displayID,
		); execErr != nil {
			t.Fatalf("insert capacity Display credential %d: %v", index, execErr)
		}
		if _, execErr = assignmentStatement.ExecContext(
			t.Context(),
			displayviews.StageTimer,
			now,
			now,
			displayID,
			eventID,
			locationID,
		); execErr != nil {
			t.Fatalf("insert capacity Display Assignment %d: %v", index, execErr)
		}
		credentials = append(credentials, token)
	}
	if err = transaction.Commit(); err != nil {
		t.Fatalf("commit capacity bulk load: %v", err)
	}
	return credentials
}

type capacityCookieTransport struct {
	base   http.RoundTripper
	cookie *http.Cookie
}

func (transport capacityCookieTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	cloned := request.Clone(request.Context())
	cloned.AddCookie(transport.cookie)
	return transport.base.RoundTrip(cloned)
}

type capacityDisplayApplied struct {
	at               time.Time
	clockOffset      time.Duration
	clockUncertainty time.Duration
	timerAnchor      time.Time
	liveRevision     int64
}

func startCapacityDisplays(
	ctx context.Context,
	client *http.Client,
	baseURL string,
	credentials []string,
	liveSessionID int,
	applied chan<- capacityDisplayApplied,
	ready chan<- struct{},
	backgroundErr chan<- error,
	requests *atomic.Int64,
) {
	for _, credential := range credentials {
		go runCapacityDisplay(
			ctx,
			client,
			baseURL,
			credential,
			liveSessionID,
			applied,
			ready,
			backgroundErr,
			requests,
		)
	}
}

func runCapacityDisplay(
	ctx context.Context,
	client *http.Client,
	baseURL string,
	credential string,
	liveSessionID int,
	applied chan<- capacityDisplayApplied,
	ready chan<- struct{},
	backgroundErr chan<- error,
	requests *atomic.Int64,
) {
	snapshot, clock, err := fetchCapacitySnapshot(ctx, client, baseURL, credential)
	if err != nil {
		sendCapacityError(ctx, backgroundErr, err)
		return
	}
	for range 2 {
		if clock.uncertainty <= capacityTimerSkewBound {
			break
		}
		var candidate capacityClock
		snapshot, candidate, err = fetchCapacitySnapshot(ctx, client, baseURL, credential)
		if err != nil {
			sendCapacityError(ctx, backgroundErr, err)
			return
		}
		clock = clock.selectSample(candidate)
	}
	request, err := http.NewRequestWithContext(
		ctx,
		http.MethodGet,
		baseURL+"/display/events?stream_id="+snapshot.StreamID+
			"&after="+snapshot.StreamPosition,
		http.NoBody,
	)
	if err != nil {
		sendCapacityError(ctx, backgroundErr, err)
		return
	}
	request.AddCookie(&http.Cookie{Name: displayCookieName, Value: credential})
	streamClient := &http.Client{Transport: client.Transport}
	response, err := streamClient.Do(request)
	if err != nil {
		sendCapacityError(ctx, backgroundErr, fmt.Errorf("open Display stream: %w", err))
		return
	}
	defer func() {
		if closeErr := response.Body.Close(); closeErr != nil && ctx.Err() == nil {
			sendCapacityError(
				ctx,
				backgroundErr,
				fmt.Errorf("close Display stream: %w", closeErr),
			)
		}
	}()
	if response.StatusCode != http.StatusOK {
		sendCapacityError(
			ctx,
			backgroundErr,
			fmt.Errorf("Display stream status = %d", response.StatusCode),
		)
		return
	}
	select {
	case ready <- struct{}{}:
	case <-ctx.Done():
		return
	}
	reader := bufio.NewReader(response.Body)
	for {
		if err = readCapacityInvalidation(reader); err != nil {
			if ctx.Err() == nil {
				sendCapacityError(ctx, backgroundErr, err)
			}
			return
		}
		snapshot, candidateClock, snapshotErr := fetchCapacitySnapshot(
			ctx,
			client,
			baseURL,
			credential,
		)
		if snapshotErr != nil {
			sendCapacityError(ctx, backgroundErr, snapshotErr)
			return
		}
		clock = clock.selectSample(candidateClock)
		if snapshot.StageTimer == nil {
			sendCapacityError(
				ctx,
				backgroundErr,
				errors.New("capacity Display has no Stage Timer after live command"),
			)
			return
		}
		timerAnchor, parseErr := time.Parse(time.RFC3339Nano, snapshot.StageTimer.Anchor)
		if parseErr != nil {
			sendCapacityError(ctx, backgroundErr, fmt.Errorf("parse Stage Timer anchor: %w", parseErr))
			return
		}
		liveRevision, parseErr := capacityLiveRevision(snapshot, liveSessionID)
		if parseErr != nil {
			sendCapacityError(ctx, backgroundErr, parseErr)
			return
		}
		requests.Add(1)
		select {
		case applied <- capacityDisplayApplied{
			at:               time.Now(),
			clockOffset:      clock.offset(),
			clockUncertainty: clock.uncertainty,
			timerAnchor:      timerAnchor,
			liveRevision:     liveRevision,
		}:
		case <-ctx.Done():
			return
		}
		if ackErr := acknowledgeCapacitySnapshot(
			ctx,
			client,
			baseURL,
			credential,
			snapshot,
			clock,
		); ackErr != nil {
			sendCapacityError(ctx, backgroundErr, ackErr)
			return
		}
		requests.Add(1)
	}
}

func readCapacityInvalidation(reader *bufio.Reader) error {
	event := ""
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return fmt.Errorf("read Display invalidation: %w", err)
		}
		line = strings.TrimSpace(line)
		if value, found := strings.CutPrefix(line, "event:"); found {
			event = strings.TrimSpace(value)
		}
		if line == "" && event == "invalidate" {
			return nil
		}
	}
}

// capacitySnapshot is the part of one Display frame that the soak reads.
// The Stage Timer values come from the bind attributes of the frame markup.
type capacitySnapshot struct {
	ServerTime          string
	StreamID            string
	StreamPosition      string
	AcknowledgmentProof string
	StageTimer          *struct {
		Anchor string
	}
	Sessions []struct {
		ID                string
		LiveStateRevision string
	}
}

var (
	capacityTimerAnchorPattern = regexp.MustCompile(`data-timer-anchor="([^"]+)"`)
	capacityTimerRegionPattern = regexp.MustCompile(
		`data-session-id="([0-9]+)"[^>]*data-live-state-revision="([0-9]+)"` +
			`|data-live-state-revision="([0-9]+)"[^>]*data-session-id="([0-9]+)"`,
	)
)

// newCapacitySnapshot reads the Stage Timer anchor and the live Session
// revision from the frame markup. templ writes spread attributes in an
// unspecified order, so the pattern accepts both orders.
func newCapacitySnapshot(frame displayFrameResponse) capacitySnapshot {
	snapshot := capacitySnapshot{
		ServerTime:          frame.ServerTime,
		StreamID:            frame.StreamID,
		StreamPosition:      strconv.FormatUint(frame.StreamPosition, 10),
		AcknowledgmentProof: frame.AcknowledgmentProof,
	}
	if anchor := capacityTimerAnchorPattern.FindStringSubmatch(frame.Main); anchor != nil {
		snapshot.StageTimer = &struct{ Anchor string }{Anchor: anchor[1]}
	}
	if region := capacityTimerRegionPattern.FindStringSubmatch(frame.Main); region != nil {
		id, revision := region[1], region[2]
		if id == "" {
			id, revision = region[4], region[3]
		}
		snapshot.Sessions = append(snapshot.Sessions, struct {
			ID                string
			LiveStateRevision string
		}{ID: id, LiveStateRevision: revision})
	}
	return snapshot
}

type capacityClock struct {
	localReference  time.Time
	serverReference time.Time
	uncertainty     time.Duration
}

func (clock capacityClock) selectSample(candidate capacityClock) capacityClock {
	if candidate.uncertainty <= capacityTimerSkewBound ||
		candidate.uncertainty < clock.uncertainty {
		return candidate
	}
	return clock
}

func (clock capacityClock) offset() time.Duration {
	now := time.Now()
	return clock.serverReference.Add(now.Sub(clock.localReference)).Sub(now)
}

func fetchCapacitySnapshot(
	ctx context.Context,
	client *http.Client,
	baseURL string,
	credential string,
) (capacitySnapshot, capacityClock, error) {
	started := time.Now()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/display/frame", http.NoBody)
	if err != nil {
		return capacitySnapshot{}, capacityClock{}, err
	}
	request.AddCookie(&http.Cookie{Name: displayCookieName, Value: credential})
	response, err := client.Do(request)
	if err != nil {
		return capacitySnapshot{}, capacityClock{}, fmt.Errorf("fetch Display frame: %w", err)
	}
	if response.StatusCode != http.StatusOK {
		_ = response.Body.Close()
		return capacitySnapshot{}, capacityClock{}, fmt.Errorf("fetch Display frame = %d", response.StatusCode)
	}
	var frame displayFrameResponse
	decodeErr := json.NewDecoder(response.Body).Decode(&frame)
	closeErr := response.Body.Close()
	if err = errors.Join(decodeErr, closeErr); err != nil {
		return capacitySnapshot{}, capacityClock{}, fmt.Errorf("decode Display frame: %w", err)
	}
	snapshot := newCapacitySnapshot(frame)
	finished := time.Now()
	serverTime, err := time.Parse(time.RFC3339Nano, snapshot.ServerTime)
	if err != nil {
		return capacitySnapshot{}, capacityClock{}, fmt.Errorf("parse Display server time: %w", err)
	}
	midpoint := finished.Add(-finished.Sub(started) / 2)
	return snapshot, capacityClock{
		localReference:  midpoint,
		serverReference: serverTime,
		uncertainty:     finished.Sub(started) / 2,
	}, nil
}

func acknowledgeCapacitySnapshot(
	ctx context.Context,
	client *http.Client,
	baseURL string,
	credential string,
	snapshot capacitySnapshot,
	clock capacityClock,
) error {
	body, err := json.Marshal(map[string]any{
		"acknowledgment_proof":           snapshot.AcknowledgmentProof,
		"clock_offset_milliseconds":      clock.offset().Milliseconds(),
		"clock_uncertainty_milliseconds": clock.uncertainty.Milliseconds(),
		"renderer_unstable":              false,
	})
	if err != nil {
		return err
	}
	request, err := http.NewRequestWithContext(
		ctx, http.MethodPost, baseURL+"/display/acknowledgment", bytes.NewReader(body),
	)
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Sec-Fetch-Site", "same-origin")
	request.AddCookie(&http.Cookie{Name: displayCookieName, Value: credential})
	response, err := client.Do(request)
	if err != nil {
		return fmt.Errorf("acknowledge Display frame: %w", err)
	}
	if response.StatusCode != http.StatusNoContent {
		_ = response.Body.Close()
		return fmt.Errorf("acknowledge Display frame = %d", response.StatusCode)
	}
	return response.Body.Close()
}

func capacityLiveRevision(snapshot capacitySnapshot, sessionID int) (int64, error) {
	for _, session := range snapshot.Sessions {
		id, err := strconv.Atoi(session.ID)
		if err != nil {
			return 0, fmt.Errorf("parse Display Session ID: %w", err)
		}
		if id != sessionID {
			continue
		}
		revision, err := strconv.ParseInt(session.LiveStateRevision, 10, 64)
		if err != nil {
			return 0, fmt.Errorf("parse Display Session revision: %w", err)
		}
		return revision, nil
	}
	return 0, errors.New("live Session missing from Display Snapshot")
}

func waitForCapacityDisplays(
	t *testing.T,
	ready <-chan struct{},
	want int,
	backgroundErr <-chan error,
) {
	t.Helper()
	for range want {
		select {
		case err := <-backgroundErr:
			t.Fatalf("start capacity Displays: %v", err)
		case <-ready:
		case <-time.After(30 * time.Second):
			t.Fatalf("capacity Displays ready fewer than %d", want)
		}
	}
}

func runCapacityCrewLoad(
	ctx context.Context,
	client *http.Client,
	baseURL string,
	eventID int,
	consoles int,
	backgroundErr chan<- error,
	requests *atomic.Int64,
) {
	sessionsPage := fmt.Sprintf("%s/backstage/events/%d/sessions", baseURL, eventID)
	started := time.Now()
	var group sync.WaitGroup
	for arrival := 0; ; arrival++ {
		index := arrival % consoles
		cycle := arrival / consoles
		if !waitForCapacityArrival(
			ctx,
			capacityLoadArrival(started, index, cycle, consoles, 2*time.Second),
		) {
			break
		}
		group.Go(func() {
			err := capacityCrewPageGET(ctx, client, sessionsPage)
			if err != nil && ctx.Err() == nil {
				sendCapacityError(ctx, backgroundErr, fmt.Errorf("Crew console: %w", err))
				return
			}
			if err == nil {
				requests.Add(1)
			}
		})
	}
	group.Wait()
}

// capacityCrewPageGET loads the Sessions page, the crew view of the Crew
// Rundown.
func capacityCrewPageGET(ctx context.Context, client *http.Client, page string) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, page, http.NoBody)
	if err != nil {
		return err
	}
	request.Header.Set("Accept", "text/html")
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	_, readErr := io.Copy(io.Discard, response.Body)
	if err := errors.Join(readErr, response.Body.Close()); err != nil {
		return err
	}
	if response.StatusCode != http.StatusOK || response.Request.URL.String() != page {
		return fmt.Errorf("GET Sessions page = %d at %s", response.StatusCode, response.Request.URL)
	}
	return nil
}

func runCapacityPublicLoad(
	ctx context.Context,
	client *http.Client,
	baseURL string,
	streamURL string,
	readers int,
	backgroundErr chan<- error,
	requests *atomic.Int64,
	ready chan<- struct{},
) {
	var readyReaders atomic.Int64
	var group sync.WaitGroup
	started := time.Now()
	for index := range readers {
		group.Go(func() {
			if !waitForCapacityArrival(
				ctx,
				capacityLoadArrival(started, index, 0, readers, publicPollingInterval),
			) {
				return
			}
			request, err := http.NewRequestWithContext(
				ctx, http.MethodGet, streamURL+"/schedule/events", http.NoBody,
			)
			if err != nil {
				sendCapacityError(ctx, backgroundErr, err)
				return
			}
			streamClient := &http.Client{Transport: client.Transport}
			response, err := streamClient.Do(request)
			if err != nil {
				sendCapacityError(ctx, backgroundErr, fmt.Errorf("open public Schedule stream: %w", err))
				return
			}
			defer func() {
				if closeErr := response.Body.Close(); closeErr != nil && ctx.Err() == nil {
					sendCapacityError(ctx, backgroundErr, closeErr)
				}
			}()
			if response.StatusCode != http.StatusOK {
				sendCapacityError(
					ctx,
					backgroundErr,
					fmt.Errorf("public Schedule stream status = %d", response.StatusCode),
				)
				return
			}
			if readyReaders.Add(1) == int64(readers) {
				close(ready)
			}
			reader := bufio.NewReader(response.Body)
			representative := index%100 == 0
			for {
				invalidation, readErr := readCapacityScheduleInvalidation(reader)
				if readErr != nil {
					if ctx.Err() == nil {
						sendCapacityError(ctx, backgroundErr, readErr)
					}
					return
				}
				if !representative {
					continue
				}
				if err = resnapshotCapacitySchedule(
					ctx,
					client,
					baseURL,
					invalidation,
				); err != nil {
					sendCapacityError(ctx, backgroundErr, err)
					return
				}
				requests.Add(1)
			}
		})
	}
	group.Wait()
}

func readCapacityScheduleInvalidation(reader *bufio.Reader) (string, error) {
	event, id := "", ""
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return "", fmt.Errorf("read public Schedule invalidation: %w", err)
		}
		line = strings.TrimSpace(line)
		if value, found := strings.CutPrefix(line, "event:"); found {
			event = strings.TrimSpace(value)
		}
		if value, found := strings.CutPrefix(line, "id:"); found {
			id = strings.TrimSpace(value)
		}
		if line == "" && event == "schedule" {
			return id, nil
		}
	}
}

func resnapshotCapacitySchedule(
	ctx context.Context,
	client *http.Client,
	baseURL string,
	invalidation string,
) error {
	request, err := http.NewRequestWithContext(
		ctx, http.MethodGet, baseURL+"/schedule", http.NoBody,
	)
	if err != nil {
		return err
	}
	request.Header.Set("Cache-Control", "no-cache")
	request.Header.Set("X-Beamers-Capacity-Invalidation", invalidation)
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	_, readErr := io.Copy(io.Discard, response.Body)
	closeErr := response.Body.Close()
	if joinedErr := errors.Join(readErr, closeErr); joinedErr != nil {
		return joinedErr
	}
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("public Schedule resnapshot status = %d", response.StatusCode)
	}
	return nil
}

func capacityLoadArrival(
	started time.Time,
	index int,
	cycle int,
	workers int,
	interval time.Duration,
) time.Time {
	spacing := interval / time.Duration(workers)
	arrival := cycle*workers + index
	jitter := time.Duration((arrival*137)%201-100) * spacing / 400
	return started.Add(time.Duration(arrival)*spacing + jitter)
}

func waitForCapacityArrival(ctx context.Context, scheduled time.Time) bool {
	timer := time.NewTimer(max(time.Until(scheduled), 0))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

type capacityMetrics struct {
	liveCommands     []time.Duration
	displayCommit    [][]time.Duration
	displayOperator  [][]time.Duration
	publicFreshness  []time.Duration
	maximumTimerSkew time.Duration
}

func runCapacityCommands(
	ctx context.Context,
	t *testing.T,
	driver *capacityOperations,
	cache *capacityScheduleCache,
	displays int,
	duration time.Duration,
	commandInterval time.Duration,
	fanoutTimeout time.Duration,
	applied <-chan capacityDisplayApplied,
	backgroundErr <-chan error,
) capacityMetrics {
	t.Helper()
	started := time.Now()
	deadline := started.Add(duration)
	metrics := capacityMetrics{}
	revision := int64(0)
	freshnessResults := make(chan capacityFreshnessResult, 512)
	commandIndex := 0
	for {
		scheduled := capacityCommandArrival(started, commandIndex, commandInterval)
		if scheduled.After(deadline) {
			break
		}
		fingerprint := ""
		if commandIndex > 0 {
			var err error
			fingerprint, err = driver.previewAdjustTarget(ctx, revision, time.Second)
			if err != nil {
				t.Fatalf("preview capacity target adjustment: %v", err)
			}
		}
		select {
		case <-ctx.Done():
			t.Fatal("capacity soak canceled")
		case <-time.After(max(time.Until(scheduled), 0)):
		}
		if lag := time.Since(scheduled); lag > commandInterval {
			t.Fatalf("capacity generator fell %s behind fixed-rate arrivals", lag)
		}
		previousETag := cache.etag()
		commandStarted := time.Now()
		if err := executeCapacityCommand(ctx, driver, commandIndex, revision, fingerprint); err != nil {
			t.Fatalf("execute capacity command %d: %v", commandIndex, err)
		}
		// The command ends with its 303. The timing reads that follow are
		// not part of the command latency.
		commandCompleted := time.Now()
		metrics.liveCommands = append(
			metrics.liveCommands,
			commandCompleted.Sub(commandStarted),
		)
		command, err := readCapacityCommandTiming(ctx, driver, commandIndex)
		if err != nil {
			t.Fatalf("read capacity command %d timing: %v", commandIndex, err)
		}
		revision = command.revision
		operatorFanout := make([]time.Duration, 0, displays)
		commitFanout := make([]time.Duration, 0, displays)
		clockOffsets := make([]time.Duration, 0, displays)
		for range displays {
			select {
			case result := <-applied:
				if result.liveRevision != revision {
					t.Fatalf(
						"Display live revision = %d, want committed %d",
						result.liveRevision,
						revision,
					)
				}
				operatorFanout = append(
					operatorFanout,
					max(result.at.Sub(commandStarted), 0),
				)
				commitFanout = append(
					commitFanout,
					max(result.at.Sub(command.serverAt.Add(-result.clockOffset)), 0),
				)
				clockOffsets = append(clockOffsets, result.clockOffset)
				timerSkew := absoluteDuration(
					result.timerAnchor.Sub(command.timerAnchor),
				) + result.clockUncertainty
				metrics.maximumTimerSkew = max(
					metrics.maximumTimerSkew,
					timerSkew,
				)
			case err := <-backgroundErr:
				t.Fatalf("capacity Display application: %v", err)
			case <-time.After(fanoutTimeout):
				t.Fatalf(
					"capacity Displays did not apply committed output within %s",
					fanoutTimeout,
				)
			}
		}
		metrics.displayOperator = append(metrics.displayOperator, operatorFanout)
		metrics.displayCommit = append(metrics.displayCommit, commitFanout)
		go observeCapacityFreshness(
			ctx,
			cache,
			previousETag,
			command.serverAt.Add(-medianCapacityDuration(clockOffsets)),
			freshnessResults,
		)
		commandIndex++
	}
	for range commandIndex {
		select {
		case <-ctx.Done():
			t.Fatal("capacity soak canceled")
		case err := <-backgroundErr:
			t.Fatalf("capacity background load: %v", err)
		case result := <-freshnessResults:
			if result.err != nil {
				t.Fatal(result.err)
			}
			metrics.publicFreshness = append(metrics.publicFreshness, result.latency)
		}
	}
	return metrics
}

func medianCapacityDuration(values []time.Duration) time.Duration {
	sorted := slices.Clone(values)
	slices.Sort(sorted)
	return sorted[len(sorted)/2]
}

type capacityCommandResult struct {
	revision    int64
	serverAt    time.Time
	timerAnchor time.Time
}

// executeCapacityCommand posts the Start form for the first command and
// the confirmed Adjust Target form for each later one.
func executeCapacityCommand(
	ctx context.Context,
	driver *capacityOperations,
	index int,
	revision int64,
	fingerprint string,
) error {
	if index == 0 {
		return driver.start(ctx, "capacity-start-session")
	}
	return driver.adjustTarget(
		ctx, fmt.Sprintf("capacity-adjust-target-%04d", index), revision, time.Second, fingerprint,
	)
}

// readCapacityCommandTiming reads the committed timing of a command from
// the pages: the Actual Start of a Start, and the adjustment time and the
// new Forecast End of an Adjust Target.
func readCapacityCommandTiming(
	ctx context.Context,
	driver *capacityOperations,
	index int,
) (capacityCommandResult, error) {
	timing, err := driver.readTiming(ctx)
	if err != nil {
		return capacityCommandResult{}, err
	}
	if timing.actualStart.IsZero() {
		return capacityCommandResult{}, errors.New("started Session has no valid Actual Start")
	}
	if index == 0 {
		return capacityCommandResult{
			revision:    timing.revision,
			serverAt:    timing.actualStart,
			timerAnchor: timing.actualStart.Add(capacityStageDuration),
		}, nil
	}
	if timing.adjustedAt.IsZero() || timing.forecastEnd.IsZero() {
		return capacityCommandResult{}, errors.New("adjusted Session has invalid timing evidence")
	}
	return capacityCommandResult{
		revision:    timing.revision,
		serverAt:    timing.adjustedAt,
		timerAnchor: timing.forecastEnd,
	}, nil
}

func capacityCommandArrival(
	started time.Time,
	index int,
	interval time.Duration,
) time.Time {
	if index == 0 {
		return started.Add(capacityWarmup)
	}
	jitter := time.Duration((index*137)%501-250) * time.Millisecond
	return started.Add(
		capacityWarmup + time.Duration(index)*interval + jitter,
	)
}

type capacityFreshnessResult struct {
	latency time.Duration
	err     error
}

func observeCapacityFreshness(
	ctx context.Context,
	cache *capacityScheduleCache,
	previousETag string,
	committed time.Time,
	target chan<- capacityFreshnessResult,
) {
	deadline := committed.Add(publicFreshnessBound + time.Second)
	for time.Now().Before(deadline) {
		// The latency ends when the cache took the new ETag, not when this
		// poll saw it: the poll starts only after the Display fanout and the
		// timing reads of the command.
		if etag, changedAt := cache.etagChange(); etag != "" && etag != previousETag {
			sendCapacityFreshnessResult(
				ctx,
				target,
				capacityFreshnessResult{latency: max(changedAt.Sub(committed), 0)},
			)
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(100 * time.Millisecond):
		}
	}
	sendCapacityFreshnessResult(ctx, target, capacityFreshnessResult{
		err: fmt.Errorf("public Schedule remained stale beyond %s", publicFreshnessBound),
	})
}

func sendCapacityFreshnessResult(
	ctx context.Context,
	target chan<- capacityFreshnessResult,
	result capacityFreshnessResult,
) {
	select {
	case target <- result:
	case <-ctx.Done():
	}
}

type capacityScheduleCache struct {
	mu        sync.RWMutex
	origin    string
	client    *http.Client
	body      []byte
	etagValue string
	// etagChanged is the time at which refresh took the current ETag.
	etagChanged time.Time
	expires     time.Time
	revalidated string
}

func newCapacityScheduleCache(origin string, client *http.Client) *capacityScheduleCache {
	return &capacityScheduleCache{origin: origin, client: client}
}

func (cache *capacityScheduleCache) ServeHTTP(
	response http.ResponseWriter,
	request *http.Request,
) {
	revalidate := request.Header.Get("Cache-Control") == "no-cache"
	invalidation := request.Header.Get("X-Beamers-Capacity-Invalidation")
	cache.mu.RLock()
	if cache.fresh(revalidate, invalidation, time.Now()) {
		etag := cache.etagValue
		body := cache.body
		cache.mu.RUnlock()
		writeCapacityScheduleCache(response, request, etag, body)
		return
	}
	cache.mu.RUnlock()

	cache.mu.Lock()
	if !cache.fresh(revalidate, invalidation, time.Now()) {
		if err := cache.refresh(request.Context()); err != nil {
			cache.mu.Unlock()
			http.Error(response, err.Error(), http.StatusBadGateway)
			return
		}
		cache.revalidated = invalidation
	}
	etag := cache.etagValue
	body := cache.body
	cache.mu.Unlock()
	writeCapacityScheduleCache(response, request, etag, body)
}

func (cache *capacityScheduleCache) fresh(
	revalidate bool,
	invalidation string,
	now time.Time,
) bool {
	return now.Before(cache.expires) &&
		(!revalidate || invalidation != "" && invalidation == cache.revalidated)
}

func writeCapacityScheduleCache(
	response http.ResponseWriter,
	request *http.Request,
	etag string,
	body []byte,
) {
	response.Header().Set("Cache-Control", "public, max-age=12")
	response.Header().Set("Content-Type", "text/html; charset=utf-8")
	response.Header().Set("ETag", etag)
	if request.Method == http.MethodHead {
		return
	}
	_, _ = response.Write(body)
}

func (cache *capacityScheduleCache) refresh(ctx context.Context) error {
	request, err := http.NewRequestWithContext(
		ctx,
		http.MethodGet,
		cache.origin+"/schedule",
		http.NoBody,
	)
	if err != nil {
		return err
	}
	if cache.etagValue != "" {
		request.Header.Set("If-None-Match", cache.etagValue)
	}
	response, err := cache.client.Do(request)
	if err != nil {
		return err
	}
	if response.StatusCode == http.StatusNotModified {
		if closeErr := response.Body.Close(); closeErr != nil {
			return closeErr
		}
		cache.expires = time.Now().Add(publicPollingInterval)
		return nil
	}
	if response.StatusCode != http.StatusOK {
		_ = response.Body.Close()
		return fmt.Errorf("origin Schedule status = %d", response.StatusCode)
	}
	body, err := io.ReadAll(response.Body)
	closeErr := response.Body.Close()
	if joinedErr := errors.Join(err, closeErr); joinedErr != nil {
		return joinedErr
	}
	etag := response.Header.Get("ETag")
	if etag == "" {
		return errors.New("origin Schedule has no ETag")
	}
	cache.body = body
	if etag != cache.etagValue {
		cache.etagValue, cache.etagChanged = etag, time.Now()
	}
	cache.expires = time.Now().Add(publicPollingInterval)
	return nil
}

func (cache *capacityScheduleCache) etag() string {
	cache.mu.RLock()
	defer cache.mu.RUnlock()
	return cache.etagValue
}

// etagChange returns the current ETag and the time at which the cache took
// it.
func (cache *capacityScheduleCache) etagChange() (string, time.Time) {
	cache.mu.RLock()
	defer cache.mu.RUnlock()
	return cache.etagValue, cache.etagChanged
}

func primeCapacitySchedule(t *testing.T, client *http.Client, baseURL string) {
	t.Helper()
	request, err := http.NewRequestWithContext(
		t.Context(),
		http.MethodGet,
		baseURL+"/schedule",
		http.NoBody,
	)
	if err != nil {
		t.Fatalf("create capacity Schedule cache request: %v", err)
	}
	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("prime capacity Schedule cache: %v", err)
	}
	body, readErr := io.ReadAll(response.Body)
	closeErr := response.Body.Close()
	if err = errors.Join(readErr, closeErr); err != nil {
		t.Fatalf("read capacity Schedule cache: %v", err)
	}
	if response.StatusCode != http.StatusOK || response.Header.Get("ETag") == "" {
		t.Fatalf(
			"prime capacity Schedule cache = %d, ETag %q, body %q",
			response.StatusCode,
			response.Header.Get("ETag"),
			body,
		)
	}
}

func verifyCapacityThresholds(t *testing.T, metrics capacityMetrics) bool {
	t.Helper()
	passed := true
	live := summarizeCapacityLatency(metrics.liveCommands)
	if live.Samples < 200 {
		passed = false
		t.Errorf("live command samples = %d, want at least 200", live.Samples)
	}
	if live.P50MS > 100 {
		passed = false
		t.Errorf("durable live command p50 = %dms, want <= 100ms", live.P50MS)
	}
	if live.P95MS > 250 {
		passed = false
		t.Errorf("durable live command p95 = %dms, want <= 250ms", live.P95MS)
	}
	if live.P99MS > 500 {
		passed = false
		t.Errorf("durable live command p99 = %dms, want <= 500ms", live.P99MS)
	}
	if live.MaxMS > 2_000 {
		passed = false
		t.Errorf("durable live command maximum = %dms, want <= 2000ms", live.MaxMS)
	}
	displayCommit := summarizeCapacityFanout(metrics.displayCommit)
	if !capacityDisplayCommitWithinObjectives(displayCommit) {
		passed = false
		t.Errorf(
			"commit-to-Display fanout summary = %+v, want p50/p95/p99/max <= 250/500/1000/2000ms",
			displayCommit,
		)
	}
	displayOperator := summarizeCapacityFanout(metrics.displayOperator)
	if displayOperator.P95.P95MS > 750 {
		passed = false
		t.Errorf(
			"operator-to-Display fanout summary = %+v, want p95 <= 750ms",
			displayOperator,
		)
	}
	if metrics.maximumTimerSkew > capacityTimerSkewBound {
		passed = false
		t.Errorf(
			"Stage Timer maximum skew = %s, want <= 250ms",
			metrics.maximumTimerSkew,
		)
	}
	freshness := summarizeCapacityLatency(metrics.publicFreshness)
	if freshness.P50MS > 7_000 ||
		freshness.P95MS > 13_000 ||
		freshness.MaxMS > 15_000 {
		passed = false
		t.Errorf(
			"public freshness = %+v, want p50/p95/max <= 7000/13000/15000ms",
			freshness,
		)
	}
	return passed
}

func capacityDisplayCommitWithinObjectives(display capacityFanout) bool {
	return display.P50.P50MS <= 250 &&
		display.P95.P95MS <= 500 &&
		display.P99.P99MS <= 1_000 &&
		display.Maximum.MaxMS <= 2_000
}

func verifyCapacityWarning(
	t *testing.T,
	application http.Handler,
	fixture capacityFixture,
	stream *displaystream.Hub,
	envelope capacityEnvelope,
) {
	t.Helper()
	before, err := fixture.installation.Capacity(t.Context())
	if err != nil {
		t.Fatalf("count capacity before warning: %v", err)
	}
	created, err := fixture.installation.Competition().CreateEntry(
		t.Context(),
		fixture.actor,
		competition.CreateEntryInput{
			EventID:       fixture.eventID,
			SessionID:     fixture.competitionID,
			CommandID:     "capacity-cross-tested-count",
			Name:          "Beyond tested envelope",
			PublicDetails: "retained without refusal",
		},
	)
	if err != nil {
		t.Fatalf("create Entry beyond tested envelope: %v", err)
	}
	if created.ID == 0 {
		t.Fatal("Entry beyond tested envelope was not retained")
	}
	after, err := fixture.installation.Capacity(t.Context())
	if err != nil {
		t.Fatalf("count capacity after warning: %v", err)
	}
	if after.Sessions+after.Entries != before.Sessions+before.Entries+1 {
		t.Fatalf("capacity count after accepted Entry = %+v, before %+v", after, before)
	}
	response := httptest.NewRecorder()
	request := httptest.NewRequestWithContext(
		t.Context(),
		http.MethodGet,
		"/diagnostics",
		http.NoBody,
	)
	// Local diagnostics answer only a direct client on this host.
	request.RemoteAddr = "127.0.0.1:1"
	application.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("capacity diagnostics status = %d", response.Code)
	}
	var diagnostics normalDiagnosticsResponse
	if err = json.NewDecoder(response.Body).Decode(&diagnostics); err != nil {
		t.Fatalf("decode capacity diagnostics: %v", err)
	}
	if diagnostics.Capacity.Status != "warning" ||
		!slices.ContainsFunc(
			diagnostics.Capacity.Warnings,
			func(warning capacityWarning) bool {
				return warning.Code == "entries" && warning.Observed == after.Entries
			},
		) {
		t.Fatalf("capacity diagnostics = %+v", diagnostics.Capacity)
	}
	if stream.SubscriberCount() > envelope.Displays {
		t.Fatalf("capacity warning refused or duplicated Display streams")
	}
}

func sendCapacityError(
	ctx context.Context,
	target chan<- error,
	err error,
) {
	if ctx.Err() != nil {
		return
	}
	select {
	case target <- err:
	default:
	}
}

func capacityDuration(t *testing.T, certify bool) time.Duration {
	t.Helper()
	value := os.Getenv("BEAMERS_CAPACITY_DURATION")
	if value == "" {
		value = "1m"
	}
	duration, err := time.ParseDuration(value)
	if err != nil || duration < time.Minute || duration > 30*time.Minute {
		t.Fatalf("BEAMERS_CAPACITY_DURATION must be between 1m and 30m")
	}
	if certify && duration < capacityCertificationDuration {
		t.Fatalf(
			"certification capacity duration must be at least %s",
			capacityCertificationDuration,
		)
	}
	return duration
}

type capacityHardware struct {
	GOOS          string `json:"goos"`
	GOARCH        string `json:"goarch"`
	CPUs          int    `json:"cpus"`
	CPUModel      string `json:"cpu_model"`
	MemoryBytes   int64  `json:"memory_bytes"`
	StorageSource string `json:"storage_source"`
	Filesystem    string `json:"filesystem"`
	NonRotational bool   `json:"non_rotational_storage"`
}

func inspectCapacityHardware(t *testing.T, dataPath string) capacityHardware {
	t.Helper()
	hardware := capacityHardware{
		GOOS:        runtime.GOOS,
		GOARCH:      runtime.GOARCH,
		CPUs:        runtime.GOMAXPROCS(0),
		CPUModel:    linuxCPUModel(),
		MemoryBytes: linuxMemoryBytes(),
	}
	hardware.StorageSource, hardware.Filesystem = linuxMount(dataPath)
	hardware.NonRotational = linuxNonRotational(dataPath) ||
		githubHostedNonRotational(hardware.StorageSource, hardware.Filesystem)
	if hardware.Filesystem == "tmpfs" {
		hardware.NonRotational = false
	}
	return hardware
}

func linuxCPUModel() string {
	content, err := os.ReadFile("/proc/cpuinfo")
	if err != nil {
		return ""
	}
	for line := range strings.SplitSeq(string(content), "\n") {
		name, value, found := strings.Cut(line, ":")
		if found && strings.TrimSpace(name) == "model name" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func githubHostedNonRotational(source, filesystem string) bool {
	return os.Getenv("RUNNER_ENVIRONMENT") == "github-hosted" &&
		source == "/dev/root" &&
		filesystem == "ext4"
}

func TestGitHubHostedNonRotational(t *testing.T) {
	t.Setenv("RUNNER_ENVIRONMENT", "github-hosted")
	if !githubHostedNonRotational("/dev/root", "ext4") {
		t.Fatal("GitHub-hosted synthetic root should use its documented SSD")
	}
	t.Setenv("RUNNER_ENVIRONMENT", "self-hosted")
	if githubHostedNonRotational("/dev/root", "ext4") {
		t.Fatal("self-hosted synthetic root must be inspected")
	}
}

func linuxMount(path string) (string, string) {
	content, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return "", ""
	}
	path, err = filepath.Abs(path)
	if err != nil {
		return "", ""
	}
	var source, filesystem, selected string
	for line := range strings.SplitSeq(string(content), "\n") {
		fields := strings.Fields(line)
		separator := slices.Index(fields, "-")
		if len(fields) < 5 || separator < 0 || separator+2 >= len(fields) {
			continue
		}
		mountPoint := strings.ReplaceAll(fields[4], `\040`, " ")
		if path != mountPoint &&
			!strings.HasPrefix(path, strings.TrimSuffix(mountPoint, "/")+"/") {
			continue
		}
		if len(mountPoint) <= len(selected) {
			continue
		}
		selected = mountPoint
		filesystem = fields[separator+1]
		source = fields[separator+2]
	}
	return source, filesystem
}

func linuxNonRotational(path string) bool {
	var status syscall.Stat_t
	if err := syscall.Stat(path, &status); err != nil {
		return false
	}
	device := status.Dev
	major := (device&0x00000000000fff00)>>8 |
		(device&0xfffff00000000000)>>32
	minor := device&0x00000000000000ff |
		(device&0x00000ffffff00000)>>12
	devicePath := fmt.Sprintf("/sys/dev/block/%d:%d", major, minor)
	value, err := os.ReadFile(filepath.Join(devicePath, "queue", "rotational"))
	if err != nil {
		resolved, resolveErr := filepath.EvalSymlinks(devicePath)
		if resolveErr != nil {
			return false
		}
		value, err = os.ReadFile(filepath.Join(
			filepath.Dir(resolved),
			"queue",
			"rotational",
		))
	}
	return err == nil && strings.TrimSpace(string(value)) == "0"
}

func linuxMemoryBytes() int64 {
	content, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0
	}
	var total int64
	for line := range strings.SplitSeq(string(content), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 3 && fields[0] == "MemTotal:" && fields[2] == "kB" {
			kilobytes, parseErr := strconv.ParseInt(fields[1], 10, 64)
			if parseErr == nil {
				total = kilobytes * 1024
			}
			break
		}
	}
	limit, err := os.ReadFile("/sys/fs/cgroup/memory.max")
	if err != nil {
		return total
	}
	limited, err := strconv.ParseInt(strings.TrimSpace(string(limit)), 10, 64)
	if err == nil && limited > 0 && (total == 0 || limited < total) {
		return limited
	}
	return total
}

type capacityRunner struct {
	Environment string `json:"environment"`
	Name        string `json:"name"`
	OS          string `json:"os"`
	Arch        string `json:"arch"`
	GitHubRunID string `json:"github_run_id"`
	GitHubSHA   string `json:"github_sha"`
}

func inspectCapacityRunner() capacityRunner {
	return capacityRunner{
		Environment: os.Getenv("RUNNER_ENVIRONMENT"),
		Name:        os.Getenv("RUNNER_NAME"),
		OS:          os.Getenv("RUNNER_OS"),
		Arch:        os.Getenv("RUNNER_ARCH"),
		GitHubRunID: os.Getenv("GITHUB_RUN_ID"),
		GitHubSHA:   os.Getenv("GITHUB_SHA"),
	}
}

func requireCapacityProvenance(
	t *testing.T,
	hardware capacityHardware,
	runner capacityRunner,
) {
	t.Helper()
	if err := capacityProvenanceError(hardware, runner); err != nil {
		t.Fatal(err)
	}
}

func capacityProvenanceError(
	hardware capacityHardware,
	runner capacityRunner,
) error {
	if hardware.CPUs <= 0 ||
		hardware.CPUModel == "" ||
		hardware.MemoryBytes <= 0 ||
		hardware.StorageSource == "" ||
		hardware.Filesystem == "" ||
		runner.Environment != "github-hosted" ||
		runner.Name == "" ||
		runner.OS != "Linux" ||
		runner.Arch != "X64" ||
		runner.GitHubRunID == "" ||
		runner.GitHubSHA == "" {
		return fmt.Errorf(
			"capacity certification provenance is incomplete: hardware=%+v runner=%+v",
			hardware,
			runner,
		)
	}
	return nil
}

func verifyCapacityResourceBounds(
	t *testing.T,
	hardware capacityHardware,
	envelope capacityEnvelope,
	resources capacityResources,
	generatorInProcess bool,
) {
	t.Helper()
	err := capacityResourceBoundError(hardware, envelope, resources, generatorInProcess)
	if err != nil {
		t.Fatal(err)
	}
}

// capacityConnectionLimit is the most connections that the generator
// opens to the server.
// Each public reader and Display holds one event stream.
// The remaining connections carry the requests of Displays, Crew
// consoles, the Schedule cache, and the Operations driver.
func capacityConnectionLimit(envelope capacityEnvelope) int {
	return envelope.Displays + envelope.CrewConsoles + envelope.PublicReaders + 100
}

// capacityResourceBoundError bounds the sampled peaks by the connections
// that the generator can open to the server.
//
// In the server, each connection uses one socket and at most two
// goroutines: conn.serve, and the connReader background read while a
// handler runs.
// When the generator runs in the sampled process, each connection also
// uses the client socket and the Transport readLoop and writeLoop.
// The generator then also adds one goroutine for each public reader and
// Display.
// Each Crew request in flight adds three generator goroutines: the
// request, the client timeout watcher, and the legacy cancellation wait
// that the wrapping capacityCookieTransport causes.
// Crew requests start every two seconds for each console, whether or not
// the earlier request is complete.
// The bound allows five overlapping console cycles. This is an
// engineering allowance for a slow origin, not a measured percentile.
//
// The constant covers the runtime, the SQLite pools and the per-query
// goroutines that they limit, the Schedule cache, and the Operations
// driver.
func capacityResourceBoundError(
	hardware capacityHardware,
	envelope capacityEnvelope,
	resources capacityResources,
	generatorInProcess bool,
) error {
	connections := capacityConnectionLimit(envelope)
	maxGoroutines := 2*connections + 2_048
	maxOpenFiles := connections + 2_048
	if generatorInProcess {
		maxGoroutines += 2*connections +
			envelope.PublicReaders +
			envelope.Displays +
			3*5*envelope.CrewConsoles
		maxOpenFiles += connections
	}
	if hardware.MemoryBytes <= 0 ||
		resources.MaxProcessBytes > hardware.MemoryBytes*8/10 ||
		resources.MaxGoroutines > maxGoroutines ||
		resources.MaxOpenFiles > maxOpenFiles {
		return fmt.Errorf(
			"capacity stress resources exceed bounds: hardware=%+v envelope=%+v resources=%+v",
			hardware,
			envelope,
			resources,
		)
	}
	return nil
}

type capacityLatency struct {
	Samples int   `json:"samples"`
	P50MS   int64 `json:"p50_ms"`
	P95MS   int64 `json:"p95_ms"`
	P99MS   int64 `json:"p99_ms"`
	MaxMS   int64 `json:"max_ms"`
}

type capacityFanout struct {
	PerCommand []capacityLatency `json:"per_command"`
	P50        capacityLatency   `json:"p50_across_commands"`
	P95        capacityLatency   `json:"p95_across_commands"`
	P99        capacityLatency   `json:"p99_across_commands"`
	Maximum    capacityLatency   `json:"maximum_across_commands"`
}

func summarizeCapacityFanout(commands [][]time.Duration) capacityFanout {
	found := capacityFanout{PerCommand: make([]capacityLatency, 0, len(commands))}
	p50 := make([]time.Duration, 0, len(commands))
	p95 := make([]time.Duration, 0, len(commands))
	p99 := make([]time.Duration, 0, len(commands))
	maximum := make([]time.Duration, 0, len(commands))
	for _, command := range commands {
		summary := summarizeCapacityLatency(command)
		found.PerCommand = append(found.PerCommand, summary)
		p50 = append(p50, time.Duration(summary.P50MS)*time.Millisecond)
		p95 = append(p95, time.Duration(summary.P95MS)*time.Millisecond)
		p99 = append(p99, time.Duration(summary.P99MS)*time.Millisecond)
		maximum = append(maximum, time.Duration(summary.MaxMS)*time.Millisecond)
	}
	found.P50 = summarizeCapacityLatency(p50)
	found.P95 = summarizeCapacityLatency(p95)
	found.P99 = summarizeCapacityLatency(p99)
	found.Maximum = summarizeCapacityLatency(maximum)
	return found
}

func summarizeCapacityLatency(values []time.Duration) capacityLatency {
	if len(values) == 0 {
		return capacityLatency{}
	}
	sorted := slices.Clone(values)
	slices.Sort(sorted)
	return capacityLatency{
		Samples: len(sorted),
		P50MS:   durationMilliseconds(capacityPercentile(sorted, 50)),
		P95MS:   durationMilliseconds(capacityPercentile(sorted, 95)),
		P99MS:   durationMilliseconds(capacityPercentile(sorted, 99)),
		MaxMS:   durationMilliseconds(sorted[len(sorted)-1]),
	}
}

func capacityPercentile(sorted []time.Duration, percentile int) time.Duration {
	index := int(math.Ceil(float64(percentile)*float64(len(sorted))/100)) - 1
	return sorted[max(index, 0)]
}

func durationMilliseconds(value time.Duration) int64 {
	return int64(math.Ceil(float64(value) / float64(time.Millisecond)))
}

func absoluteDuration(value time.Duration) time.Duration {
	if value < 0 {
		return -value
	}
	return value
}

type capacityEnvelope struct {
	Locations          int `json:"locations"`
	Lanes              int `json:"lanes"`
	Displays           int `json:"displays"`
	CrewConsoles       int `json:"crew_consoles"`
	SessionsAndEntries int `json:"sessions_and_entries"`
	PublicReaders      int `json:"public_readers"`
}

type capacityTopology struct {
	ServerHostname    string `json:"server_hostname"`
	GeneratorHostname string `json:"generator_hostname"`
	SeparateMachines  bool   `json:"separate_machines"`
	Certified         bool   `json:"certified"`
}

type capacityReport struct {
	Profile                 string            `json:"profile"`
	Hardware                capacityHardware  `json:"hardware"`
	Runner                  capacityRunner    `json:"runner"`
	Duration                string            `json:"duration"`
	Envelope                capacityEnvelope  `json:"envelope"`
	Topology                capacityTopology  `json:"topology"`
	Resources               capacityResources `json:"resources"`
	LiveCommand             capacityLatency   `json:"live_command"`
	DisplayCommit           capacityFanout    `json:"display_commit"`
	DisplayOperator         capacityFanout    `json:"display_operator"`
	StageTimerMaximumSkewMS int64             `json:"stage_timer_maximum_skew_ms"`
	PublicFreshness         capacityLatency   `json:"public_freshness"`
	CrewRequests            int64             `json:"crew_requests"`
	DisplayRequests         int64             `json:"display_requests"`
	PublicRequests          int64             `json:"public_requests"`
}

func writeCapacityReport(t *testing.T, report capacityReport) {
	t.Helper()
	path := os.Getenv("BEAMERS_CAPACITY_REPORT")
	if path == "" {
		return
	}
	encoded, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		t.Fatalf("encode capacity report: %v", err)
	}
	if err = os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("create capacity report directory: %v", err)
	}
	if err = os.WriteFile(path, append(encoded, '\n'), 0o644); err != nil {
		t.Fatalf("write capacity report: %v", err)
	}
}
