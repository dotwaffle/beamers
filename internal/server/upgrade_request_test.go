package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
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
	t.Cleanup(releaseOnce)
	holdUpgradeRequests(t, func(context.Context) {
		close(reached)
		waitClosed(ctx, release)
	})
	answer := serveHeldUpgradeRequest(ctx, application, http.MethodGet, "/admin/upgrade", token)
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

// heldUpgradeRequestKey marks the context of the one upgrade request that
// holdUpgradeRequests holds.
type heldUpgradeRequestKey struct{}

// holdUpgradeRequests replaces holdUpgradeRequest until the test ends. The
// replacement calls hold only for a request that serveHeldUpgradeRequest
// sent.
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

// serveHeldUpgradeRequest sends one GET request with the session token to
// the application in a new goroutine, and marks it for the hold of
// holdUpgradeRequests. The answer arrives on the returned channel.
func serveHeldUpgradeRequest(
	ctx context.Context,
	application *application,
	method, path, token string,
) <-chan upgradeAnswer {
	request := httptest.NewRequestWithContext(
		context.WithValue(ctx, heldUpgradeRequestKey{}, true), method, path, nil,
	)
	request.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token})
	answer := make(chan upgradeAnswer, 1)
	go func() {
		response := httptest.NewRecorder()
		defer func() {
			answer <- upgradeAnswer{code: response.Code, body: response.Body.String(), panicked: recover()}
		}()
		application.ServeHTTP(response, request)
	}()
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
