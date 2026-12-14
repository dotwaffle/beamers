package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/operations"
)

// TestUpgradeRequestAfterTheShutdownBudgetAnswersAnError guards the read
// of the upgrade authentication service under the application lock. A
// shutdown whose budget ended closes the prepared upgrade while a request
// still holds it. The request then uses the service that it read before,
// and answers with an error from the closed store. It does not read the
// cleared service field. The test replaces holdUpgradeRequest, so it does
// not run in parallel.
func TestUpgradeRequestAfterTheShutdownBudgetAnswersAnError(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	application, token := newPreparedUpgradeApplication(t, true, nil)
	reached, release := make(chan struct{}), make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	holdUpgradeRequests(t, func(context.Context) {
		close(reached)
		waitClosed(ctx, release)
	})
	requests := newUpgradeRequestGroup(t, cancel, releaseOnce)
	answer := requests.serveHeld(ctx, application, http.MethodGet, "/admin/upgrade", token)
	requireClosedWithin(ctx, t, reached, "the upgrade request reaches the hold")

	expired, expire := context.WithCancel(ctx)
	expire()
	if err := application.shutdown(expired); err != nil {
		t.Fatalf("shutdown after its budget: %v", err)
	}
	releaseOnce()
	got := receiveUpgradeAnswer(ctx, t, answer)
	if got.panicked != nil {
		t.Fatalf("upgrade request after the shutdown panicked: %v", got.panicked)
	}
	if got.code != http.StatusInternalServerError || !strings.Contains(got.body, "authentication unavailable") {
		t.Fatalf("upgrade request after the shutdown = %d %q, want 500 %q",
			got.code, got.body, "authentication unavailable")
	}
}

// TestShutdownWaitsForAnUpgradeRequest guards that the upgrade shell
// tracks its requests, and that a shutdown waits for them. The shutdown
// cancels a running upgrade request and starts its drain wait while the
// request is held. The upgrade stays open until the request ends, and the
// wait ends because the request ended. The request answers with the error
// of the cancel. The test replaces holdUpgradeRequest and
// waitShutdownDrain, so it does not run in parallel.
func TestShutdownWaitsForAnUpgradeRequest(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	application, token := newPreparedUpgradeApplication(t, true, nil)
	reached, woke, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	shutdownDone := make(chan struct{})
	holdUpgradeRequests(t, func(request context.Context) {
		close(reached)
		// Only a tracked request sees the cancel of the shutdown.
		select {
		case <-request.Done():
		case <-shutdownDone:
		case <-ctx.Done():
		}
		close(woke)
		waitClosed(ctx, release)
	})
	drainWaiting := make(chan struct{})
	drainWaitingOnce := sync.OnceFunc(func() { close(drainWaiting) })
	var drainEnded bool
	previousWait := waitShutdownDrain
	waitShutdownDrain = func(ctx context.Context, drained <-chan struct{}) bool {
		drainWaitingOnce()
		drainEnded = waitClosed(ctx, drained)
		return drainEnded
	}
	t.Cleanup(func() { waitShutdownDrain = previousWait })
	requests := newUpgradeRequestGroup(t, cancel, releaseOnce)
	answer := requests.serveHeld(ctx, application, http.MethodGet, "/admin/upgrade", token)
	requireClosedWithin(ctx, t, reached, "the upgrade request reaches the hold")

	var shutdownErr error
	requests.Go(func() {
		defer close(shutdownDone)
		shutdownErr = application.shutdown(ctx)
	})
	requireClosedWithin(ctx, t, woke, "the shutdown wakes the upgrade request")
	select {
	case <-drainWaiting:
	case <-shutdownDone:
		t.Fatal("the shutdown ended without a wait for the held upgrade request")
	case <-ctx.Done():
		t.Fatal("the shutdown did not start its drain wait")
	}
	requireUpgradeLocksHeld(ctx, t, application.config.DataDir)
	releaseOnce()
	got := receiveUpgradeAnswer(ctx, t, answer)
	if got.panicked != nil {
		t.Fatalf("upgrade request during the shutdown panicked: %v", got.panicked)
	}
	if got.code != http.StatusInternalServerError || !strings.Contains(got.body, "authentication unavailable") {
		t.Fatalf("upgrade request during the shutdown = %d %q, want 500 %q",
			got.code, got.body, "authentication unavailable")
	}
	requireClosedWithin(ctx, t, shutdownDone, "the shutdown ends after the upgrade request")
	if shutdownErr != nil {
		t.Fatalf("shutdown: %v", shutdownErr)
	}
	if !drainEnded {
		t.Fatal("the drain wait of the shutdown ended before the upgrade request")
	}
}

// TestApplyWaitsForAnUpgradeRequest guards that an apply waits for each
// upgrade request that it did not admit itself before the upgrade closes
// the prepared upgrade. A preview that holds the upgrade when the apply
// starts completes with 200, and the upgrade starts only after the preview
// ends. The apply does not wait for its own request. The test replaces
// holdUpgradeRequest and applyUpgrade, so it does not run in parallel.
func TestApplyWaitsForAnUpgradeRequest(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	application, token := newPreparedUpgradeApplication(t, true, nil)
	waiting := startApplyBehindAHeldPreview(ctx, ctx, t, application, token)
	waiting.release()
	if got := receiveUpgradeAnswer(ctx, t, waiting.held); got.panicked != nil || got.code != http.StatusOK ||
		!strings.Contains(got.body, waiting.digest) {
		t.Errorf("held preview = %d %q, panic %v; want 200 with the plan", got.code, got.body, got.panicked)
	}
	if got := receiveUpgradeAnswer(ctx, t, waiting.applied); got.panicked != nil || got.code != http.StatusOK {
		t.Fatalf("apply = %d %q, panic %v; want 200", got.code, got.body, got.panicked)
	}
	if *waiting.activeAtApply != 0 {
		t.Errorf("active requests when the upgrade started = %d, want 0", *waiting.activeAtApply)
	}
}

// TestApplyOvertakenByAShutdownLeavesTheUpgrade guards that an apply does
// not take the prepared upgrade when a shutdown started during its wait for
// upgrade requests. The apply refuses, and the upgrade stays in the
// application for the shutdown to close. The test replaces
// holdUpgradeRequest and applyUpgrade, so it does not run in parallel.
func TestApplyOvertakenByAShutdownLeavesTheUpgrade(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	application, token := newPreparedUpgradeApplication(t, true, nil)
	waiting := startApplyBehindAHeldPreview(ctx, ctx, t, application, token)
	application.beginShutdown()
	waiting.release()
	if got := receiveUpgradeAnswer(ctx, t, waiting.held); got.panicked != nil {
		t.Errorf("held preview panicked: %v", got.panicked)
	}
	if got := receiveUpgradeAnswer(ctx, t, waiting.applied); got.panicked != nil ||
		got.code != http.StatusConflict || !strings.Contains(got.body, errApplicationClosing.Error()) {
		t.Fatalf("apply = %d %q, panic %v; want 409 %q",
			got.code, got.body, got.panicked, errApplicationClosing)
	}
	select {
	case <-waiting.applyStarted:
		t.Error("the upgrade started after the shutdown")
	default:
	}
	application.mu.Lock()
	kept, applying := application.upgrade, application.upgradeApplying
	application.mu.Unlock()
	if kept == nil || applying {
		t.Errorf("application after the refusal: upgrade %p, applying %t; want the upgrade, not applying",
			kept, applying)
	}
}

// TestCanceledApplyWaitKeepsTheUpgradePrepared guards that an apply whose
// request ends during its wait for upgrade requests leaves the prepared
// upgrade in the application. A later preview answers 200. The test
// replaces holdUpgradeRequest and applyUpgrade, so it does not run in
// parallel.
func TestCanceledApplyWaitKeepsTheUpgradePrepared(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	applyContext, cancelApply := context.WithCancel(ctx)
	defer cancelApply()
	application, token := newPreparedUpgradeApplication(t, true, nil)
	waiting := startApplyBehindAHeldPreview(ctx, applyContext, t, application, token)
	cancelApply()
	if got := receiveUpgradeAnswer(ctx, t, waiting.applied); got.panicked != nil ||
		got.code != http.StatusConflict || !strings.Contains(got.body, context.Canceled.Error()) {
		t.Fatalf("canceled apply = %d %q, panic %v; want 409 %q",
			got.code, got.body, got.panicked, context.Canceled)
	}
	waiting.release()
	if got := receiveUpgradeAnswer(ctx, t, waiting.held); got.panicked != nil || got.code != http.StatusOK {
		t.Errorf("held preview = %d %q, panic %v; want 200", got.code, got.body, got.panicked)
	}
	again := serveUpgradeRoute(ctx, t, application, http.MethodGet, "/admin/upgrade", token, nil)
	if again.Code != http.StatusOK || !strings.Contains(again.Body.String(), waiting.digest) {
		t.Fatalf("preview after the canceled apply = %d %q, want 200 with the plan", again.Code, again.Body.String())
	}
	select {
	case <-waiting.applyStarted:
		t.Error("the canceled apply started the upgrade")
	default:
	}
}

// TestApplyWithAnEndedContextKeepsTheUpgrade guards that an apply whose
// context ended does not take the prepared upgrade, also when its waits
// can return on their channels. No request is active and no Backup section
// is open, so each wait has both of its cases ready. The apply refuses with
// the cancel each time, and the upgrade stays prepared. The test replaces
// applyUpgrade, so it does not run in parallel.
func TestApplyWithAnEndedContextKeepsTheUpgrade(t *testing.T) {
	application, _ := newPreparedUpgradeApplication(t, true, nil)
	started := 0
	previous := applyUpgrade
	applyUpgrade = func(
		context.Context, *operations.Upgrade, operations.UpgradeApproval,
	) (operations.UpgradeResult, error) {
		started++
		// Give the upgrade back, so that each attempt finds it again.
		return operations.UpgradeResult{}, fmt.Errorf("%w: test", operations.ErrUpgradeNotStarted)
	}
	t.Cleanup(func() { applyUpgrade = previous })
	ended, end := context.WithCancel(t.Context())
	end()
	// Each wait chooses at random between its ready cases, so try often
	// enough to reach each choice.
	for range 64 {
		if _, err := application.applyPreparedUpgrade(ended, operations.UpgradeApproval{}); !errors.Is(err, context.Canceled) {
			t.Fatalf("apply with an ended context: error = %v, want %v", err, context.Canceled)
		}
	}
	if started != 0 {
		t.Errorf("the upgrade started %d times with an ended context, want 0", started)
	}
	application.mu.Lock()
	kept, applying := application.upgrade, application.upgradeApplying
	application.mu.Unlock()
	if kept == nil || applying {
		t.Errorf("application after the refusals: upgrade %p, applying %t; want the upgrade, not applying",
			kept, applying)
	}
}

// applyBehindAHeldPreview is an apply that waits for a held preview.
type applyBehindAHeldPreview struct {
	digest string
	// release lets the held preview go on.
	release func()
	// held and applied receive the answers of the preview and the apply.
	held, applied <-chan upgradeAnswer
	// applyStarted is closed when the upgrade starts. activeAtApply is the
	// number of active requests at that time. Read it only after the
	// answer of the apply.
	applyStarted  <-chan struct{}
	activeAtApply *int
}

// startApplyBehindAHeldPreview starts a preview that holds the prepared
// upgrade of application, and then an apply with applyContext. It returns
// when the apply waits for the preview. It stops the test when the apply
// does not wait in the correct way, or does not start within 30 seconds.
func startApplyBehindAHeldPreview(
	ctx, applyContext context.Context,
	t *testing.T,
	application *application,
	token string,
) *applyBehindAHeldPreview {
	t.Helper()
	preview := serveUpgradeRoute(ctx, t, application, http.MethodGet, "/admin/upgrade", token, nil)
	var plan operations.UpgradePlan
	if err := json.Unmarshal(preview.Body.Bytes(), &plan); err != nil || plan.PreviewDigest == "" {
		t.Fatalf("preview = %d %q, %v; want a plan with a digest", preview.Code, preview.Body.String(), err)
	}
	approval, err := json.Marshal(upgradeApproval(plan.PreviewDigest, nil))
	if err != nil {
		t.Fatalf("encode approval: %v", err)
	}

	ctx, cancelRequests := context.WithCancel(ctx)
	applyContext, cancelApply := context.WithCancel(applyContext)
	reached, release := make(chan struct{}), make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	holdUpgradeRequests(t, func(context.Context) {
		close(reached)
		waitClosed(ctx, release)
	})
	applyStarted := make(chan struct{})
	activeAtApply := -1
	previous := applyUpgrade
	applyUpgrade = func(
		ctx context.Context, upgrade *operations.Upgrade, approval operations.UpgradeApproval,
	) (operations.UpgradeResult, error) {
		application.mu.Lock()
		activeAtApply = application.active
		application.mu.Unlock()
		close(applyStarted)
		return upgrade.Apply(ctx, approval)
	}
	t.Cleanup(func() { applyUpgrade = previous })
	requests := newUpgradeRequestGroup(t, func() { cancelRequests(); cancelApply() }, releaseOnce)

	held := requests.serveHeld(ctx, application, http.MethodGet, "/admin/upgrade", token)
	requireClosedWithin(ctx, t, reached, "the preview reaches the hold")
	applied := requests.serve(
		applyContext, application, http.MethodPost, "/admin/upgrade/apply", token, approval,
	)
	// The apply refuses new upgrade requests and stops counting itself in
	// one step. It then waits for the held preview and keeps the upgrade in
	// the application until the preview ends.
	waitContext, stopWait := context.WithTimeout(ctx, 30*time.Second)
	defer stopWait()
	if !waitForApplication(waitContext, application, applyStarted, func() bool {
		return application.upgradeApplying
	}) {
		t.Fatal("the apply did not start")
	}
	select {
	case <-applyStarted:
		t.Fatal("the upgrade started while a preview held the prepared upgrade")
	default:
	}
	application.mu.Lock()
	active, kept := application.active, application.upgrade
	application.mu.Unlock()
	if active != 1 {
		t.Fatalf("active requests while the apply waits = %d, want 1: the held preview only", active)
	}
	if kept == nil {
		t.Fatal("the apply took the upgrade while a preview held it")
	}
	return &applyBehindAHeldPreview{
		digest: plan.PreviewDigest, release: releaseOnce, held: held, applied: applied,
		applyStarted: applyStarted, activeAtApply: &activeAtApply,
	}
}

// waitForApplication waits until condition holds under application.mu, or
// until done is closed. It reports whether either happened before ctx ended.
func waitForApplication(
	ctx context.Context,
	application *application,
	done <-chan struct{},
	condition func() bool,
) bool {
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		application.mu.Lock()
		holds := condition()
		application.mu.Unlock()
		if holds {
			return true
		}
		select {
		case <-done:
			return true
		case <-ctx.Done():
			return false
		case <-ticker.C:
		}
	}
}

// heldUpgradeRequestKey marks the context of the one upgrade request that
// holdUpgradeRequests holds.
type heldUpgradeRequestKey struct{}

// holdUpgradeRequests replaces holdUpgradeRequest until the test ends. The
// replacement calls hold only for a request that serveHeld sent.
func holdUpgradeRequests(t *testing.T, hold func(ctx context.Context)) {
	t.Helper()
	previous := holdUpgradeRequest
	holdUpgradeRequest = func(ctx context.Context) {
		if ctx.Value(heldUpgradeRequestKey{}) != nil {
			hold(ctx)
		}
	}
	t.Cleanup(func() { holdUpgradeRequest = previous })
}

// upgradeAnswer is the answer of an upgrade request that a goroutine
// served. panicked is the value of a panic of the handler.
type upgradeAnswer struct {
	code     int
	body     string
	panicked any
}

// upgradeRequestGroup runs the background work of a test: its upgrade
// requests and its shutdown. Make it after the test replaced its hooks. Its
// cleanup then runs before the hooks go back: it cancels and releases the
// requests, and waits until each goroutine of the group returned.
type upgradeRequestGroup struct {
	sync.WaitGroup
}

// newUpgradeRequestGroup returns a group whose cleanup calls cancel and
// release, and then waits for the group.
func newUpgradeRequestGroup(t *testing.T, cancel, release func()) *upgradeRequestGroup {
	t.Helper()
	group := &upgradeRequestGroup{}
	t.Cleanup(func() {
		cancel()
		release()
		group.Wait()
	})
	return group
}

// serveHeld sends one GET request with the session token to the
// application in a goroutine of the group, and marks it for the hold of
// holdUpgradeRequests. The answer arrives on the returned channel.
func (group *upgradeRequestGroup) serveHeld(
	ctx context.Context,
	application *application,
	method, path, token string,
) <-chan upgradeAnswer {
	return group.serve(
		context.WithValue(ctx, heldUpgradeRequestKey{}, true), application, method, path, token, nil,
	)
}

// serve sends one request with the session token to the application in a
// goroutine of the group. A body is sent as JSON. The answer arrives on the
// returned channel.
func (group *upgradeRequestGroup) serve(
	ctx context.Context,
	application *application,
	method, path, token string,
	body []byte,
) <-chan upgradeAnswer {
	request := httptest.NewRequestWithContext(ctx, method, path, bytes.NewReader(body))
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	request.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token})
	answer := make(chan upgradeAnswer, 1)
	group.Go(func() {
		response := httptest.NewRecorder()
		defer func() {
			answer <- upgradeAnswer{code: response.Code, body: response.Body.String(), panicked: recover()}
		}()
		application.ServeHTTP(response, request)
	})
	return answer
}

// receiveUpgradeAnswer waits for answer until ctx ends.
func receiveUpgradeAnswer(ctx context.Context, t *testing.T, answer <-chan upgradeAnswer) upgradeAnswer {
	t.Helper()
	select {
	case got := <-answer:
		return got
	case <-ctx.Done():
		t.Fatal("the upgrade request did not answer")
		return upgradeAnswer{}
	}
}

// requireClosedWithin waits until done is closed, and stops the test when
// ctx ends first.
func requireClosedWithin(ctx context.Context, t *testing.T, done <-chan struct{}, what string) {
	t.Helper()
	if !waitClosed(ctx, done) {
		t.Fatalf("%s: %v", what, context.Cause(ctx))
	}
}
