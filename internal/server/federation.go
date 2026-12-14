package server

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/dotwaffle/beamers/internal/auth"
	"github.com/dotwaffle/beamers/internal/federation"
)

const federationTokenBytes = 32

// federationPoolFullRetry is the Retry-After of a start that a full pool of
// pending flows refuses.
const federationPoolFullRetry = time.Minute

// federationProof binds a proof flow to the session that started it, the
// change and the target Account.
type federationProof struct {
	sessionHash [sha256.Size]byte
	change      auth.AuthorityChange
	accountID   int
}

type federationHandlers struct {
	authentication *auth.Service
	providers      *federation.Registry
	limiter        *authFailureLimiter
	logger         *slog.Logger
	random         io.Reader
	now            func() time.Time
	flows          *federationFlowTable
}

func registerFederationRoutes(
	mux *routeMux,
	authentication *auth.Service,
	providers *federation.Registry,
	limiter *authFailureLimiter,
	logger *slog.Logger,
) {
	if len(providers.Providers()) == 0 {
		return
	}
	handlers := &federationHandlers{
		authentication: authentication,
		providers:      providers,
		limiter:        limiter,
		logger:         logger,
		random:         rand.Reader,
		now:            time.Now,
		flows:          newFederationFlowTable(defaultFederationPoolLimits),
	}
	// A federated sign-in is a sign-in, so its pages warn over plain HTTP.
	route := accountPageRoute()
	route.maxBodyBytes = maxAuthBodyBytes
	mux.HandleFunc("/auth/federation/providers", publicRoute(), handlers.publicProviders)
	for _, provider := range providers.Providers() {
		// Each route and the binding cookie derive from the one canonical
		// callback path of the provider.
		mux.HandleFunc(
			federation.BeginPath(provider.ID()), route,
			func(response http.ResponseWriter, request *http.Request) {
				handlers.begin(response, request, provider)
			},
		)
		mux.HandleFunc(
			provider.CallbackPath(), accountPageRoute(),
			func(response http.ResponseWriter, request *http.Request) {
				handlers.callback(response, request, provider)
			},
		)
	}
}

func (handlers *federationHandlers) publicProviders(
	response http.ResponseWriter,
	request *http.Request,
) {
	if !frontendReadAllowed(response, request) {
		return
	}
	setAuthHeaders(response)
	response.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(response).Encode(handlers.providers.Public()); err != nil {
		handlers.logger.ErrorContext(
			request.Context(),
			"write federation providers",
			"component", "http",
			"error", err,
		)
	}
}

func (handlers *federationHandlers) begin(
	response http.ResponseWriter,
	request *http.Request,
	provider federation.Provider,
) {
	setAuthHeaders(response)
	purpose := purposeSignIn
	var (
		accountID     int
		proof         *federationProof
		proofReturnTo string
	)
	switch request.Method {
	case http.MethodGet:
		if request.URL.Query().Get("mode") != "" {
			http.Error(response, "invalid federation mode", http.StatusBadRequest)
			return
		}
	case http.MethodPost:
		if !validFormSubmission(response, request) {
			return
		}
		switch request.Form.Get("mode") {
		case "link":
			purpose = purposeLink
		case "proof":
			purpose = purposeProof
		default:
			http.Error(response, "invalid federation mode", http.StatusBadRequest)
			return
		}
		cookie, err := sessionCookie(request)
		if err != nil {
			http.Error(response, "authentication required", http.StatusUnauthorized)
			return
		}
		actor, err := handlers.authentication.Sessions().Authenticate(request.Context(), cookie.Value)
		if errors.Is(err, auth.ErrInvalidSession) {
			http.Error(response, "authentication required", http.StatusUnauthorized)
			return
		}
		if err != nil {
			handlers.failure(response, request, provider, "authenticate federation link", err)
			return
		}
		accountID = actor.ID
		if purpose == purposeProof {
			var valid bool
			proof, proofReturnTo, valid = federationProofRequest(request, actor, cookie.Value)
			if !valid {
				http.Error(response, "invalid proof request", http.StatusBadRequest)
				return
			}
		}
	default:
		frontendMethodNotAllowed(response, http.MethodGet+", "+http.MethodPost)
		return
	}
	var tokens [4]string
	for index := range tokens {
		token, err := handlers.newToken()
		if err != nil {
			handlers.failure(response, request, provider, "create federation flow", err)
			return
		}
		tokens[index] = token
	}
	state, binding, nonce, verifier := tokens[0], tokens[1], tokens[2], tokens[3]
	returnTo := safeFrontendReturnTo(request.URL.Query().Get("return_to"), "/")
	if proof != nil {
		returnTo = proofReturnTo
	}
	now := handlers.now().UTC()
	if !handlers.flows.remember(now, state, federationFlow{
		providerID:  provider.ID(),
		purpose:     purpose,
		client:      authClientAddress(request),
		bindingHash: sha256.Sum256([]byte(binding)),
		expiresAt:   now.Add(federationFlowTTL),
		accountID:   accountID,
		returnTo:    returnTo,
		nonce:       nonce,
		verifier:    verifier,
		proof:       proof,
	}) {
		writeAuthRateLimit(response, federationPoolFullRetry)
		return
	}
	authorizationURL, err := provider.Begin(request.Context(), federation.Flow{
		State: state, Nonce: nonce, Verifier: verifier, Proof: purpose == purposeProof,
	})
	if err != nil {
		handlers.flows.forget(state)
		if errors.Is(err, federation.ErrUnavailable) {
			handlers.logger.WarnContext(
				request.Context(),
				"identity provider unavailable",
				"component", "authentication",
				"provider", provider.ID(),
				"error", err,
			)
			http.Error(response, provider.Public().Label+" unavailable", http.StatusServiceUnavailable)
			return
		}
		handlers.failure(response, request, provider, "begin federation flow", err)
		return
	}
	//nolint:gosec // Plaintext cookies are confined to the loopback exception.
	http.SetCookie(response, &http.Cookie{
		Name: federationCookieName(state), Value: binding,
		Path:     provider.CallbackPath(),
		Expires:  now.Add(federationFlowTTL),
		HttpOnly: true, Secure: requestIsSecure(request), SameSite: http.SameSiteLaxMode,
	})
	http.Redirect(response, request, authorizationURL, http.StatusSeeOther)
}

func (handlers *federationHandlers) callback(
	response http.ResponseWriter,
	request *http.Request,
	provider federation.Provider,
) {
	setAuthHeaders(response)
	if request.Method != http.MethodGet {
		frontendMethodNotAllowed(response, http.MethodGet)
		return
	}
	label := provider.Public().Label
	query := request.URL.Query()
	state := query.Get("state")
	cookieName := federationCookieName(state)
	binding, err := request.Cookie(cookieName)
	if err != nil {
		// A callback without the binding cookie of its state belongs to no
		// flow of this browser. It costs the address nothing, so a page of
		// another site cannot use up the budget of a visitor.
		http.Error(response, label+" authentication failed", http.StatusUnauthorized)
		return
	}
	// The limits are checked first, and a failure is counted only when the
	// callback is known to be rejected: an unknown state, a binding that
	// does not match, a response that fails validation, or a refusal of
	// the purpose. A cancel at the provider and an outage of the provider
	// count nothing.
	clientKey, federationKey := federationCallbackFailureKeys(request)
	if retryAfter, blocked := handlers.limiter.check(clientKey, federationKey); blocked {
		writeAuthRateLimit(response, retryAfter)
		return
	}
	clearFederationCookie(response, request, provider, cookieName)
	flow, ok := handlers.flows.take(handlers.now().UTC(), state, provider.ID(), binding.Value)
	if !ok {
		handlers.limiter.record(clientKey, federationKey)
		http.Error(response, label+" authentication failed", http.StatusUnauthorized)
		return
	}
	defer handlers.flows.finish(state)
	if query.Get("error") != "" || query.Get("code") == "" {
		http.Error(response, label+" authentication failed", http.StatusUnauthorized)
		return
	}
	issuer, issuerPresent := query["iss"]
	callback := federation.Callback{Code: query.Get("code"), IssuerPresent: issuerPresent}
	if issuerPresent {
		callback.Issuer = issuer[0]
	}
	identity, err := provider.Finish(request.Context(), callback, federation.Flow{
		State: state, Nonce: flow.nonce, Verifier: flow.verifier,
		Proof: flow.purpose == purposeProof,
	})
	// The identity key belongs to the namespace of the configured issuer.
	if err == nil && identity.Issuer != provider.Issuer() {
		err = errors.New("identity from another issuer")
	}
	if err != nil {
		unavailable := errors.Is(err, federation.ErrUnavailable)
		if !unavailable {
			handlers.limiter.record(clientKey, federationKey)
		}
		handlers.logger.InfoContext(
			request.Context(),
			"federation callback refused",
			"component", "authentication",
			"provider", provider.ID(),
			"purpose", flow.purpose.String(),
			"unavailable", unavailable,
			"error", federationLogError(err),
		)
		http.Error(response, label+" authentication failed", http.StatusUnauthorized)
		return
	}
	var outcome federationOutcome
	switch flow.purpose {
	case purposeProof:
		outcome = handlers.finishProof(response, request, provider, flow, identity)
	case purposeLink:
		outcome = handlers.finishLink(response, request, provider, flow, identity)
	case purposeSignIn:
		outcome = handlers.finishSignIn(response, request, provider, flow, identity)
	default:
		handlers.failure(response, request, provider, "dispatch federation callback", errors.New("unknown flow purpose"))
		return
	}
	switch outcome {
	case outcomeSucceeded:
		handlers.limiter.reset(federationKey)
	case outcomeRejected:
		handlers.limiter.record(clientKey, federationKey)
	case outcomeOther:
	}
}

// federationOutcome is the result of the purpose of a callback, for the
// failure limiter.
type federationOutcome int

const (
	// outcomeSucceeded resets the federation key of the client.
	outcomeSucceeded federationOutcome = iota
	// outcomeRejected counts a failure, for example a callback that does
	// not carry the session that started the flow.
	outcomeRejected
	// outcomeOther counts nothing: a refusal by policy, such as a closed
	// Registration Policy, or a failure of Beamers.
	outcomeOther
)

// maxFederationLogError bounds the error text of a refused callback in the
// log, because a provider can put its own text in an error.
const maxFederationLogError = 256

func federationLogError(err error) string {
	text := strings.ToValidUTF8(err.Error(), "")
	if len(text) <= maxFederationLogError {
		return text
	}
	cut := maxFederationLogError
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return text[:cut] + "..."
}

// finishSignIn signs in the identity, or creates its Account when the
// provider and the Registration Policy allow it. It is the only purpose that
// can create an Account or a session.
func (handlers *federationHandlers) finishSignIn(
	response http.ResponseWriter,
	request *http.Request,
	provider federation.Provider,
	flow federationFlow,
	identity federation.Identity,
) federationOutcome {
	label := provider.Public().Label
	session, _, err := handlers.authentication.Federation().FederatedSignIn(
		request.Context(),
		auth.FederatedSignInInput{
			Provider: provider.ID(), Issuer: identity.Issuer, Subject: identity.Subject,
			DisplayName:          identity.DisplayName,
			AllowAccountCreation: provider.Public().AllowAccountCreation,
			Purpose:              requestSessionPurpose(request),
		},
	)
	switch {
	case errors.Is(err, auth.ErrRegistrationClosed):
		http.Error(response, label+" Account creation is disabled", http.StatusForbidden)
		return outcomeOther
	case errors.Is(err, auth.ErrAuthenticationFailed):
		http.Error(response, label+" authentication failed", http.StatusUnauthorized)
		return outcomeRejected
	case err != nil:
		handlers.failure(response, request, provider, "complete federated sign-in", err)
		return outcomeOther
	default:
		setSessionCookie(response, request, session)
		http.Redirect(response, request, flow.returnTo, http.StatusSeeOther)
		return outcomeSucceeded
	}
}

func (handlers *federationHandlers) finishLink(
	response http.ResponseWriter,
	request *http.Request,
	provider federation.Provider,
	flow federationFlow,
	identity federation.Identity,
) federationOutcome {
	cookie, err := sessionCookie(request)
	if err != nil {
		http.Error(response, "authentication required", http.StatusUnauthorized)
		return outcomeRejected
	}
	actor, err := handlers.authentication.Sessions().Authenticate(request.Context(), cookie.Value)
	if errors.Is(err, auth.ErrInvalidSession) || err == nil && actor.ID != flow.accountID {
		http.Error(response, "authentication required", http.StatusUnauthorized)
		return outcomeRejected
	}
	if err != nil {
		handlers.failure(response, request, provider, "authenticate federation link callback", err)
		return outcomeOther
	}
	_, err = handlers.authentication.Federation().LinkFederatedIdentity(
		request.Context(),
		actor,
		provider.ID(),
		identity.Issuer,
		identity.Subject,
		"link-"+provider.ID()+"-"+base64.RawURLEncoding.EncodeToString(flow.bindingHash[:]),
	)
	switch {
	case errors.Is(err, auth.ErrCrewSessionRequired):
		http.Error(response, crewSessionRequiredMessage, http.StatusForbidden)
		return outcomeOther
	case errors.Is(err, auth.ErrAccountExists):
		http.Error(response, provider.Public().Label+" identity is linked to another Account", http.StatusConflict)
		return outcomeRejected
	case err != nil:
		handlers.failure(response, request, provider, "link Federated Identity", err)
		return outcomeOther
	default:
		http.Redirect(response, request, "/profile", http.StatusSeeOther)
		return outcomeSucceeded
	}
}

// federationProofRequest reads the change and the target Account of a proof
// flow from the form of an Administrator. It returns the page that confirms
// the change, where the flow ends.
func federationProofRequest(
	request *http.Request,
	actor auth.Account,
	sessionToken string,
) (*federationProof, string, bool) {
	changeName := request.Form.Get("change")
	change, known := authorityChangeNames[changeName]
	accountID, _ := strconv.Atoi(request.Form.Get("account_id"))
	if !actor.Administrator || !known || accountID < 1 {
		return nil, "", false
	}
	return &federationProof{
		sessionHash: sha256.Sum256([]byte(sessionToken)),
		change:      change,
		accountID:   accountID,
	}, authorityPath + "?change=" + changeName + "&account_id=" + strconv.Itoa(accountID), true
}

// finishProof records the fresh proof of a proof flow. The callback must
// carry the session that started the flow, and the subject must already be
// linked to that Administrator. It creates no session, no Account and no
// link. The confirm page then executes the change with a CSRF-protected form.
func (handlers *federationHandlers) finishProof(
	response http.ResponseWriter,
	request *http.Request,
	provider federation.Provider,
	flow federationFlow,
	identity federation.Identity,
) federationOutcome {
	cookie, err := sessionCookie(request)
	if err != nil {
		http.Error(response, "authentication required", http.StatusUnauthorized)
		return outcomeRejected
	}
	sessionHash := sha256.Sum256([]byte(cookie.Value))
	actor, err := handlers.authentication.Sessions().Authenticate(request.Context(), cookie.Value)
	if errors.Is(err, auth.ErrInvalidSession) || err == nil && (actor.ID != flow.accountID ||
		subtle.ConstantTimeCompare(sessionHash[:], flow.proof.sessionHash[:]) != 1) {
		http.Error(response, "authentication required", http.StatusUnauthorized)
		return outcomeRejected
	}
	if err != nil {
		handlers.failure(response, request, provider, "authenticate federation proof callback", err)
		return outcomeOther
	}
	err = handlers.authentication.Proofs().ProveWithFederatedIdentity(
		request.Context(), actor, cookie.Value, flow.proof.change, flow.proof.accountID,
		identity.Issuer, identity.Subject, identity.AuthTime,
	)
	switch {
	case errors.Is(err, auth.ErrAdministratorRequired):
		http.Error(response, "Administrator authority required", http.StatusForbidden)
		return outcomeRejected
	case errors.Is(err, auth.ErrFreshProofRequired):
		http.Error(response, provider.Public().Label+" did not confirm a recent sign-in. Try again.", http.StatusUnauthorized)
		return outcomeRejected
	case errors.Is(err, auth.ErrAuthenticationFailed):
		http.Error(response, "This "+provider.Public().Label+" identity is not linked to your Account", http.StatusUnauthorized)
		return outcomeRejected
	case err != nil:
		handlers.failure(response, request, provider, "record federation proof", err)
		return outcomeOther
	default:
		http.Redirect(response, request, flow.returnTo, http.StatusSeeOther)
		return outcomeSucceeded
	}
}

func (handlers *federationHandlers) newToken() (string, error) {
	content := make([]byte, federationTokenBytes)
	if _, err := io.ReadFull(handlers.random, content); err != nil {
		return "", errors.New("generate federation proof")
	}
	return base64.RawURLEncoding.EncodeToString(content), nil
}

func clearFederationCookie(
	response http.ResponseWriter,
	request *http.Request,
	provider federation.Provider,
	name string,
) {
	//nolint:gosec // Plaintext cookies are confined to the loopback exception.
	http.SetCookie(response, &http.Cookie{
		Name:    name,
		Path:    provider.CallbackPath(),
		Expires: time.Unix(1, 0).UTC(), MaxAge: -1,
		HttpOnly: true, Secure: requestIsSecure(request), SameSite: http.SameSiteLaxMode,
	})
}

func (handlers *federationHandlers) failure(
	response http.ResponseWriter,
	request *http.Request,
	provider federation.Provider,
	operation string,
	err error,
) {
	handlers.logger.ErrorContext(
		request.Context(),
		operation,
		"component", "authentication",
		"provider", provider.ID(),
		"error", err,
	)
	http.Error(response, provider.Public().Label+" unavailable", http.StatusInternalServerError)
}
