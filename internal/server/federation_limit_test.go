package server

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/dotwaffle/beamers/internal/auth"
	"github.com/dotwaffle/beamers/internal/federation"
)

// TestFederationCallbackCountsOnlyRejections proves that an outage of the
// provider and a cancel at the provider use no failure budget, that a
// rejected callback does, and that a successful callback resets the
// federation key of the client.
func TestFederationCallbackCountsOnlyRejections(t *testing.T) {
	t.Parallel()
	provider := newStubFederationProvider("alpha", "https://alpha.example")
	server := newFederationTestServer(t, provider)
	client := federationBrowserClient(t)

	finishWith := func(finish func(federation.Callback, federation.Flow) (federation.Identity, error), extra url.Values) int {
		t.Helper()
		provider.setFinish(finish)
		_, state := beginFederation(t, client, server.url, "alpha", nil)
		return finishFederation(t, client, server.url, "alpha", state, extra).StatusCode
	}
	outage := func(federation.Callback, federation.Flow) (federation.Identity, error) {
		return federation.Identity{}, fmt.Errorf("token endpoint: %w", federation.ErrUnavailable)
	}
	rejected := func(federation.Callback, federation.Flow) (federation.Identity, error) {
		return federation.Identity{}, errors.New("ID Token signature is invalid")
	}
	valid := func(federation.Callback, federation.Flow) (federation.Identity, error) {
		return federation.Identity{Issuer: "https://alpha.example", Subject: "limit-subject"}, nil
	}

	// More outages and cancels than any limit allow are not throttled.
	for attempt := range clientFailureLimit + 1 {
		if status := finishWith(outage, nil); status != http.StatusUnauthorized {
			t.Fatalf("outage %d status = %d", attempt, status)
		}
		if status := finishWith(valid, url.Values{"error": {"access_denied"}}); status != http.StatusUnauthorized {
			t.Fatalf("cancel %d status = %d", attempt, status)
		}
	}
	if status := finishWith(valid, nil); status != http.StatusSeeOther {
		t.Fatalf("callback after outages status = %d", status)
	}

	// Rejections count; a success between them resets the federation key.
	for attempt := range principalFailureLimit - 1 {
		if status := finishWith(rejected, nil); status != http.StatusUnauthorized {
			t.Fatalf("rejection %d status = %d", attempt, status)
		}
	}
	if status := finishWith(valid, nil); status != http.StatusSeeOther {
		t.Fatalf("callback after rejections status = %d", status)
	}
	for attempt := range principalFailureLimit - 1 {
		if status := finishWith(rejected, nil); status != http.StatusUnauthorized {
			t.Fatalf("rejection %d after reset status = %d", attempt, status)
		}
	}
	if status := finishWith(valid, nil); status != http.StatusSeeOther {
		t.Fatalf("callback after a reset and rejections status = %d", status)
	}

	// A full budget of rejections refuses even a valid flow.
	for attempt := range principalFailureLimit {
		if status := finishWith(rejected, nil); status != http.StatusUnauthorized {
			t.Fatalf("rejection %d before the limit status = %d", attempt, status)
		}
	}
	if status := finishWith(valid, nil); status != http.StatusTooManyRequests {
		t.Fatalf("callback with a used budget status = %d", status)
	}
}

// TestFederationCallbackSharesTheClientBudget proves that a callback with an
// unknown state and a binding cookie for that state counts against the
// client key of the local sign-in.
func TestFederationCallbackSharesTheClientBudget(t *testing.T) {
	t.Parallel()
	provider := newStubFederationProvider("alpha", "https://alpha.example")
	server := newFederationTestServer(t, provider)
	client := federationBrowserClient(t)
	base, _ := url.Parse(server.url + federation.CallbackPath("alpha"))
	client.Jar.SetCookies(base, []*http.Cookie{{
		Name: federationCookieName("unknown"), Value: strings.Repeat("B", 43),
		Path: federation.CallbackPath("alpha"),
	}})
	if status := finishFederation(t, client, server.url, "alpha", "unknown", nil).StatusCode; status != http.StatusUnauthorized {
		t.Fatalf("unknown state status = %d", status)
	}
	if count := clientFailures(server); count != 1 {
		t.Fatalf("client failures after one rejected callback = %d, want 1", count)
	}
}

// TestFederationCallbackWithoutCookieIsNotCharged proves that a callback
// without the binding cookie of its state uses no failure budget, so a page
// of another site cannot use up the budget of a visitor.
func TestFederationCallbackWithoutCookieIsNotCharged(t *testing.T) {
	t.Parallel()
	provider := newStubFederationProvider("alpha", "https://alpha.example")
	server := newFederationTestServer(t, provider)
	client := federationBrowserClient(t)
	for attempt := range clientFailureLimit + 1 {
		if status := finishFederation(t, client, server.url, "alpha", "unknown", nil).StatusCode; status != http.StatusUnauthorized {
			t.Fatalf("callback %d without a cookie status = %d", attempt, status)
		}
	}
	if count := clientFailures(server); count != 0 {
		t.Fatalf("client failures after callbacks without a cookie = %d, want 0", count)
	}
	_, state := beginFederation(t, client, server.url, "alpha", nil)
	if status := finishFederation(t, client, server.url, "alpha", state, nil).StatusCode; status != http.StatusSeeOther {
		t.Fatalf("valid callback after callbacks without a cookie status = %d", status)
	}
}

// TestFederationConcurrentCallbacksAreNotThrottled proves that the limiter
// counts a callback after its outcome: more successful callbacks at the
// same time than the federation limit get no 429.
func TestFederationConcurrentCallbacksAreNotThrottled(t *testing.T) {
	t.Parallel()
	const callbacks = principalFailureLimit + 1
	provider := newStubFederationProvider("alpha", "https://alpha.example")
	server := newFederationTestServer(t, provider)
	client := federationBrowserClient(t)
	var arrived atomic.Int32
	all := make(chan struct{})
	provider.setFinish(func(federation.Callback, federation.Flow) (federation.Identity, error) {
		if arrived.Add(1) == callbacks {
			close(all)
		}
		// Hold each callback until all of them are in the provider. The
		// timeout ends the test when a callback never arrives.
		select {
		case <-all:
		case <-time.After(5 * time.Second):
		}
		return federation.Identity{Issuer: "https://alpha.example", Subject: "concurrent-subject"}, nil
	})
	states := make([]string, callbacks)
	for index := range states {
		_, states[index] = beginFederation(t, client, server.url, "alpha", nil)
	}
	statuses := make(chan int, callbacks)
	var group sync.WaitGroup
	for _, state := range states {
		group.Go(func() {
			target := server.url + federation.CallbackPath("alpha") + "?" +
				url.Values{"state": {state}, "code": {"good-code"}}.Encode()
			request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, target, http.NoBody)
			if err != nil {
				statuses <- 0
				return
			}
			response, err := client.Do(request)
			if err != nil {
				statuses <- 0
				return
			}
			_ = response.Body.Close()
			statuses <- response.StatusCode
		})
	}
	group.Wait()
	close(statuses)
	for status := range statuses {
		if status != http.StatusSeeOther {
			t.Fatalf("concurrent callback status = %d, want %d", status, http.StatusSeeOther)
		}
	}
}

// TestFederationRunningCallbacksHoldTheirFlows proves that a callback keeps
// the place of its flow in the pool until it ends, so the pools bound the
// callbacks that run at the same time.
func TestFederationRunningCallbacksHoldTheirFlows(t *testing.T) {
	t.Parallel()
	perClient := defaultFederationPoolLimits[federationSignInPool].perClient
	provider := newStubFederationProvider("alpha", "https://alpha.example")
	server := newFederationTestServer(t, provider)
	client := federationBrowserClient(t)
	arrived := make(chan struct{}, perClient)
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseAll := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseAll()
	provider.setFinish(func(_ federation.Callback, flow federation.Flow) (federation.Identity, error) {
		arrived <- struct{}{}
		select {
		case <-release:
		case <-time.After(10 * time.Second):
		}
		return federation.Identity{Issuer: "https://alpha.example", Subject: "held-" + flow.State}, nil
	})
	states := make([]string, perClient)
	for index := range states {
		_, states[index] = beginFederation(t, client, server.url, "alpha", nil)
	}
	statuses := make(chan int, perClient)
	var group sync.WaitGroup
	for _, state := range states {
		group.Go(func() {
			target := server.url + federation.CallbackPath("alpha") + "?" +
				url.Values{"state": {state}, "code": {"good-code"}}.Encode()
			request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, target, http.NoBody)
			if err != nil {
				statuses <- 0
				return
			}
			response, err := client.Do(request)
			if err != nil {
				statuses <- 0
				return
			}
			_ = response.Body.Close()
			statuses <- response.StatusCode
		})
	}
	for range perClient {
		select {
		case <-arrived:
		case <-time.After(10 * time.Second):
			t.Fatal("the callbacks did not all reach the provider")
		}
	}
	if reply, _ := beginFederation(t, client, server.url, "alpha", nil); reply.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("begin while %d callbacks run status = %d, want %d", perClient, reply.StatusCode, http.StatusTooManyRequests)
	}
	releaseAll()
	group.Wait()
	close(statuses)
	for status := range statuses {
		if status != http.StatusSeeOther {
			t.Fatalf("held callback status = %d, want %d", status, http.StatusSeeOther)
		}
	}
	if reply, _ := beginFederation(t, client, server.url, "alpha", nil); reply.StatusCode != http.StatusSeeOther {
		t.Fatalf("begin after the callbacks ended status = %d, want %d", reply.StatusCode, http.StatusSeeOther)
	}
}

// TestFederationRefusedLinkCountsAsARejection proves that a link callback
// without the session that started the flow counts as a rejection, and
// that the federation key is reset only after the purpose succeeds.
func TestFederationRefusedLinkCountsAsARejection(t *testing.T) {
	t.Parallel()
	provider := newStubFederationProvider("alpha", "https://alpha.example")
	server := newFederationTestServer(t, provider)
	signedIn, csrf := signedInFederationClient(t, server.url, server.administrator.Token)
	callbackURL, _ := url.Parse(server.url + federation.CallbackPath("alpha"))
	for attempt := range principalFailureLimit {
		_, state := beginFederation(t, signedIn, server.url, "alpha", url.Values{
			"mode": {"link"}, "csrf_token": {csrf},
		})
		// The callback arrives with the binding cookie but without the
		// session cookie.
		anonymous := federationBrowserClient(t)
		for _, cookie := range signedIn.Jar.Cookies(callbackURL) {
			if cookie.Name == federationCookieName(state) {
				cookie.Path = federation.CallbackPath("alpha")
				anonymous.Jar.SetCookies(callbackURL, []*http.Cookie{cookie})
			}
		}
		if status := finishFederation(t, anonymous, server.url, "alpha", state, nil).StatusCode; status != http.StatusUnauthorized {
			t.Fatalf("link %d without a session status = %d", attempt, status)
		}
	}
	provider.mu.Lock()
	finished := len(provider.finished)
	provider.mu.Unlock()
	if finished != principalFailureLimit {
		t.Fatalf("link callbacks that reached the provider = %d, want %d", finished, principalFailureLimit)
	}
	client := federationBrowserClient(t)
	_, state := beginFederation(t, client, server.url, "alpha", nil)
	if status := finishFederation(t, client, server.url, "alpha", state, nil).StatusCode; status != http.StatusTooManyRequests {
		t.Fatalf("callback after refused links status = %d, want %d", status, http.StatusTooManyRequests)
	}
}

// requireRejectionsBlock runs one refused callback for each failure of the
// federation limit, and then proves that a valid sign-in from the same
// address is refused with status 429.
func requireRejectionsBlock(
	t *testing.T,
	server federationTestServer,
	provider *stubFederationProvider,
	refused func() int,
	want int,
) {
	t.Helper()
	for attempt := range principalFailureLimit {
		if status := refused(); status != want {
			t.Fatalf("refused callback %d status = %d, want %d", attempt, status, want)
		}
	}
	provider.setFinish(func(federation.Callback, federation.Flow) (federation.Identity, error) {
		return federation.Identity{Issuer: provider.issuer, Subject: "valid-after-rejections"}, nil
	})
	client := federationBrowserClient(t)
	_, state := beginFederation(t, client, server.url, provider.id, nil)
	if status := finishFederation(t, client, server.url, provider.id, state, nil).StatusCode; status != http.StatusTooManyRequests {
		t.Fatalf("valid callback after refused callbacks status = %d, want %d", status, http.StatusTooManyRequests)
	}
}

// TestFederationRefusedSignInCountsAsARejection proves that a sign-in that
// the authentication layer refuses, here for a disabled Account, counts.
func TestFederationRefusedSignInCountsAsARejection(t *testing.T) {
	t.Parallel()
	provider := newStubFederationProvider("alpha", "https://alpha.example")
	server := newFederationTestServer(t, provider)
	session, _, err := server.installation.Authentication().Federation().FederatedSignIn(
		t.Context(), auth.FederatedSignInInput{
			Provider: "alpha", Issuer: provider.issuer, Subject: "disabled", DisplayName: "Disabled Person",
			AllowAccountCreation: true, Purpose: auth.PublicSession,
		},
	)
	if err != nil {
		t.Fatalf("create Account: %v", err)
	}
	if err = server.installation.Authentication().Accounts().DisableAccount(
		t.Context(), server.administrator.Account, session.Account.ID, "disable-refused-sign-in", "access_revoked",
	); err != nil {
		t.Fatalf("disable Account: %v", err)
	}
	provider.setFinish(func(federation.Callback, federation.Flow) (federation.Identity, error) {
		return federation.Identity{Issuer: provider.issuer, Subject: "disabled"}, nil
	})
	client := federationBrowserClient(t)
	requireRejectionsBlock(t, server, provider, func() int {
		_, state := beginFederation(t, client, server.url, "alpha", nil)
		return finishFederation(t, client, server.url, "alpha", state, nil).StatusCode
	}, http.StatusUnauthorized)
}

// TestFederationLinkOfAnotherAccountCountsAsARejection proves that a link
// of an identity that belongs to another Account counts.
func TestFederationLinkOfAnotherAccountCountsAsARejection(t *testing.T) {
	t.Parallel()
	provider := newStubFederationProvider("alpha", "https://alpha.example")
	server := newFederationTestServer(t, provider)
	if _, _, err := server.installation.Authentication().Federation().FederatedSignIn(
		t.Context(), auth.FederatedSignInInput{
			Provider: "alpha", Issuer: provider.issuer, Subject: "taken", DisplayName: "Other Person",
			AllowAccountCreation: true, Purpose: auth.PublicSession,
		},
	); err != nil {
		t.Fatalf("create the other Account: %v", err)
	}
	provider.setFinish(func(federation.Callback, federation.Flow) (federation.Identity, error) {
		return federation.Identity{Issuer: provider.issuer, Subject: "taken"}, nil
	})
	signedIn, csrf := signedInFederationClient(t, server.url, server.administrator.Token)
	requireRejectionsBlock(t, server, provider, func() int {
		_, state := beginFederation(t, signedIn, server.url, "alpha", url.Values{
			"mode": {"link"}, "csrf_token": {csrf},
		})
		return finishFederation(t, signedIn, server.url, "alpha", state, nil).StatusCode
	}, http.StatusConflict)
}

// TestFederationCallbackPassesTheIssuerParameter proves that the callback
// gives the provider the iss parameter of RFC 9207, and tells an empty
// parameter from an absent one.
func TestFederationCallbackPassesTheIssuerParameter(t *testing.T) {
	t.Parallel()
	provider := newStubFederationProvider("alpha", "https://alpha.example")
	server := newFederationTestServer(t, provider)
	client := federationBrowserClient(t)
	var mu sync.Mutex
	var received federation.Callback
	provider.setFinish(func(callback federation.Callback, _ federation.Flow) (federation.Identity, error) {
		mu.Lock()
		defer mu.Unlock()
		received = callback
		return federation.Identity{Issuer: "https://alpha.example", Subject: "issuer-subject"}, nil
	})
	for name, test := range map[string]struct {
		extra url.Values
		want  federation.Callback
	}{
		"present": {
			extra: url.Values{"iss": {"https://alpha.example"}},
			want:  federation.Callback{Code: "good-code", Issuer: "https://alpha.example", IssuerPresent: true},
		},
		"empty": {
			extra: url.Values{"iss": {""}},
			want:  federation.Callback{Code: "good-code", IssuerPresent: true},
		},
		"absent": {want: federation.Callback{Code: "good-code"}},
	} {
		_, state := beginFederation(t, client, server.url, "alpha", nil)
		if status := finishFederation(t, client, server.url, "alpha", state, test.extra).StatusCode; status != http.StatusSeeOther {
			t.Fatalf("%s: callback status = %d", name, status)
		}
		mu.Lock()
		got := received
		mu.Unlock()
		if got != test.want {
			t.Fatalf("%s: callback = %+v, want %+v", name, got, test.want)
		}
	}
}

func clientFailures(server federationTestServer) int {
	server.limiter.mutex.Lock()
	defer server.limiter.mutex.Unlock()
	return server.limiter.failures["client|127.0.0.1"].count
}

// TestFederationLogErrorIsBounded proves that the log of a refused callback
// keeps at most maxFederationLogError bytes of the error, cut at a rune.
func TestFederationLogErrorIsBounded(t *testing.T) {
	t.Parallel()
	short := errors.New("ID Token nonce differs")
	if got := federationLogError(short); got != short.Error() {
		t.Fatalf("short error = %q, want %q", got, short.Error())
	}
	long := errors.New(strings.Repeat("é", maxFederationLogError))
	got := federationLogError(long)
	if len(got) > maxFederationLogError+len("...") || !utf8.ValidString(got) || !strings.HasSuffix(got, "...") {
		t.Fatalf("long error logged as %d bytes, valid %t", len(got), utf8.ValidString(got))
	}
}

// TestFederationCheckDeniesAnUnseenClientWhenFull proves that check, as
// reserve does, denies a key that it has not seen when the table is full.
func TestFederationCheckDeniesAnUnseenClientWhenFull(t *testing.T) {
	t.Parallel()
	start := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	limiter := newAuthFailureLimiter(func() time.Time { return start }, nil)
	for index := range maxAuthFailureEntries {
		limiter.failures["live|"+strconv.Itoa(index)] = authFailureState{started: start, count: 1}
	}
	limiter.lastPrune = start
	if _, blocked := limiter.check(authFailureKey{value: "federation|unseen", limit: principalFailureLimit}); !blocked {
		t.Fatal("check allowed an unseen key with a full table")
	}
	if _, blocked := limiter.check(authFailureKey{value: "live|0", limit: principalFailureLimit}); blocked {
		t.Fatal("check denied a seen key below its limit")
	}
}

// TestFederationStaleProofCountsAsARejection proves that a proof that the
// authentication layer refuses as not fresh counts.
func TestFederationStaleProofCountsAsARejection(t *testing.T) {
	t.Parallel()
	provider := newStubFederationProvider("alpha", "https://alpha.example")
	server := newFederationTestServer(t, provider)
	authentication := server.installation.Authentication()
	target, _, err := authentication.Federation().FederatedSignIn(t.Context(), auth.FederatedSignInInput{
		Provider: "alpha", Issuer: provider.issuer, Subject: "target", DisplayName: "Target Person",
		AllowAccountCreation: true, Purpose: auth.PublicSession,
	})
	if err != nil {
		t.Fatalf("create target Account: %v", err)
	}
	if _, err = authentication.Federation().LinkFederatedIdentity(
		t.Context(), server.administrator.Account, "alpha", provider.issuer, "administrator", "link-stale-proof",
	); err != nil {
		t.Fatalf("link Administrator: %v", err)
	}
	// An identity of an issuer other than SceneID without a time of
	// authentication is not a fresh proof.
	provider.setFinish(func(federation.Callback, federation.Flow) (federation.Identity, error) {
		return federation.Identity{Issuer: provider.issuer, Subject: "administrator"}, nil
	})
	signedIn, csrf := signedInFederationClient(t, server.url, server.administrator.Token)
	requireRejectionsBlock(t, server, provider, func() int {
		_, state := beginFederation(t, signedIn, server.url, "alpha", url.Values{
			"mode": {"proof"}, "csrf_token": {csrf},
			"change": {"grant"}, "account_id": {strconv.Itoa(target.Account.ID)},
		})
		return finishFederation(t, signedIn, server.url, "alpha", state, nil).StatusCode
	}, http.StatusUnauthorized)
	if authentication.Proofs().HasFreshProof(server.administrator.Token, auth.AuthorityGrant, target.Account.ID) {
		t.Fatal("a stale proof was recorded")
	}
}
