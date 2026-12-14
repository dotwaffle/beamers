package server

import (
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"time"

	"github.com/dotwaffle/beamers/internal/auth"
	"github.com/dotwaffle/beamers/internal/federation"
	"github.com/dotwaffle/beamers/internal/frontend"
)

// authorityPath is the page that confirms a change of Administrator authority
// with a fresh proof.
const authorityPath = "/backstage/administration/authority"

// authorityRequest names one change of Administrator authority.
type authorityRequest struct {
	change  auth.AuthorityChange
	account auth.Account
}

// authorityChangeNames maps the name of a change in a form or a URL to the
// change.
var authorityChangeNames = map[string]auth.AuthorityChange{
	"grant":  auth.AuthorityGrant,
	"revoke": auth.AuthorityRevoke,
}

// authority shows and executes one change of Administrator authority. ADR
// 0066 requires a fresh proof that is bound to the session, the action and
// the target Account.
func (handlers administrationHandlers) authority(
	response http.ResponseWriter,
	request *http.Request,
) {
	actor, ok := handlers.browser.browserAccount(response, request)
	if !ok {
		return
	}
	if !actor.Administrator {
		http.Error(response, "Administrator authority required", http.StatusForbidden)
		return
	}
	prologue, ok := handlers.browser.backstagePagePrologue(response, request, actor)
	if !ok {
		return
	}
	var values url.Values
	switch request.Method {
	case http.MethodGet, http.MethodHead:
		values = request.URL.Query()
	case http.MethodPost:
		if !handlers.browser.validForm(response, request) {
			return
		}
		values = request.Form
	default:
		frontendMethodNotAllowed(response, http.MethodGet+", "+http.MethodHead+", "+http.MethodPost)
		return
	}
	target, found, err := handlers.authorityRequest(request, actor, values)
	if err != nil {
		handlers.browser.frontendError(response, request, "list Accounts", err)
		return
	}
	if !found {
		http.Error(response, "Account not found", http.StatusNotFound)
		return
	}
	if request.Method != http.MethodPost {
		handlers.renderAuthority(response, request, actor, prologue, target, http.StatusOK, nil)
		return
	}
	handlers.submitAuthority(response, request, actor, prologue, target)
}

// authorityRequest reads the change and the enabled target Account.
func (handlers administrationHandlers) authorityRequest(
	request *http.Request,
	actor auth.Account,
	values url.Values,
) (authorityRequest, bool, error) {
	change, known := authorityChangeNames[values.Get("change")]
	// A value that is not a number gives zero, which names no Account.
	accountID, _ := strconv.Atoi(values.Get("account_id"))
	if !known || accountID < 1 {
		return authorityRequest{}, false, nil
	}
	accounts, err := handlers.browser.authentication.Accounts().ListAccounts(request.Context(), actor)
	if err != nil {
		return authorityRequest{}, false, err
	}
	for _, account := range accounts {
		if account.ID == accountID {
			return authorityRequest{change: change, account: account}, true, nil
		}
	}
	return authorityRequest{}, false, nil
}

func (handlers administrationHandlers) submitAuthority(
	response http.ResponseWriter,
	request *http.Request,
	actor auth.Account,
	prologue backstagePrologue,
	target authorityRequest,
) {
	cookie, err := sessionCookie(request)
	if err != nil {
		http.Redirect(response, request, "/sign-in", http.StatusSeeOther)
		return
	}
	authentication := handlers.browser.authentication
	if password := request.Form.Get("password"); password != "" {
		if !handlers.proveWithPassword(response, request, actor, prologue, target, cookie.Value, password) {
			return
		}
	}
	commandID := request.Form.Get("command_id")
	if target.change == auth.AuthorityGrant {
		err = authentication.Administrators().GrantAdministrator(request.Context(), actor, cookie.Value, target.account.ID, commandID)
	} else {
		err = authentication.Administrators().RevokeAdministrator(request.Context(), actor, cookie.Value, target.account.ID, commandID)
	}
	if err == nil {
		http.Redirect(response, request, "/backstage/administration", http.StatusSeeOther)
		return
	}
	status, message, known := authorityError(err)
	if !known {
		handlers.browser.frontendError(response, request, "change Administrator authority", err)
		return
	}
	handlers.renderAuthority(response, request, actor, prologue, target, status, frontend.FormErrors{{
		FieldID: "authority-password", Label: "Administrator authority", Message: message,
	}})
}

// proveWithPassword records a fresh proof from the password of the actor. It
// writes the response and returns false when the proof fails. Each wrong
// password counts against the client and against the actor.
func (handlers administrationHandlers) proveWithPassword(
	response http.ResponseWriter,
	request *http.Request,
	actor auth.Account,
	prologue backstagePrologue,
	target authorityRequest,
	sessionToken string,
	password string,
) bool {
	clientKey, actorKey := authorityProofFailureKeys(request, actor.ID)
	limiter := handlers.browser.limiter
	if retryAfter, blocked := limiter.reserve(clientKey, actorKey); blocked {
		writeAuthRateLimit(response, retryAfter)
		return false
	}
	err := handlers.browser.authentication.Proofs().ProveWithPassword(
		request.Context(), actor, sessionToken, target.change, target.account.ID, password,
	)
	switch {
	case err == nil:
		limiter.release(clientKey, actorKey)
		limiter.reset(actorKey)
		return true
	case errors.Is(err, auth.ErrAuthenticationFailed):
		handlers.renderAuthority(
			response, request, actor, prologue, target, http.StatusUnauthorized,
			frontend.FormErrors{{
				FieldID: "authority-password", Label: "Password", Message: "The password is not correct.",
			}},
		)
	case errors.Is(err, auth.ErrAuthenticationBusy):
		limiter.release(clientKey, actorKey)
		writeAuthRateLimit(response, time.Second)
	default:
		limiter.release(clientKey, actorKey)
		handlers.browser.frontendError(response, request, "verify the password of the Administrator", err)
	}
	return false
}

// authorityError maps a refusal of a change of Administrator authority to a
// status and a message.
func authorityError(err error) (int, string, bool) {
	switch {
	case errors.Is(err, auth.ErrFreshProofRequired):
		return http.StatusUnauthorized, "Authenticate again to make this change.", true
	case errors.Is(err, auth.ErrLastAdministrator):
		return http.StatusConflict, "This Account is the last usable Administrator.", true
	case errors.Is(err, auth.ErrAdministratorUnchanged):
		return http.StatusConflict, "The Account already has this authority.", true
	case errors.Is(err, auth.ErrAdministratorAccountNotFound):
		return http.StatusNotFound, "The Account is not enabled.", true
	case errors.Is(err, auth.ErrAdministratorRequired):
		return http.StatusForbidden, "Administrator authority required.", true
	case errors.Is(err, auth.ErrCommandConflict), errors.Is(err, auth.ErrInvalidAccountDetails):
		return http.StatusConflict, "The request changed. Try again.", true
	case errors.Is(err, auth.ErrStorageDegraded):
		return http.StatusServiceUnavailable, "Storage is degraded. No change of authority is accepted.", true
	default:
		return 0, "", false
	}
}

// renderAuthority renders the page with a new Command ID, so a second attempt
// is a new command.
func (handlers administrationHandlers) renderAuthority(
	response http.ResponseWriter,
	request *http.Request,
	actor auth.Account,
	prologue backstagePrologue,
	target authorityRequest,
	status int,
	formErrors frontend.FormErrors,
) {
	commandID, err := planningCommandID(handlers.browser.random)
	if err != nil {
		handlers.browser.frontendError(response, request, "create authority command identity", err)
		return
	}
	authentication := handlers.browser.authentication
	passwordActive, err := authentication.Credentials().PasswordActive(request.Context(), actor)
	if err != nil {
		handlers.browser.frontendError(response, request, "read the password state", err)
		return
	}
	credentials, err := authentication.Credentials().WebAuthnCredentials(request.Context(), actor)
	if err != nil {
		handlers.browser.frontendError(response, request, "list WebAuthn Credentials", err)
		return
	}
	securityKey := slices.ContainsFunc(credentials, func(credential auth.WebAuthnCredential) bool {
		return !credential.Revoked
	})
	identities, err := authentication.ListFederatedIdentities(request.Context(), actor)
	if err != nil {
		handlers.browser.frontendError(response, request, "list Federated Identities", err)
		return
	}
	proofProviders := handlers.browser.proofProviders(identities)
	var proofExpiresAt time.Time
	proven := false
	if cookie, cookieErr := sessionCookie(request); cookieErr == nil {
		proofExpiresAt, proven = authentication.Proofs().FreshProofExpiry(
			cookie.Value, target.change, target.account.ID,
		)
	}
	handlers.browser.render(
		response,
		request,
		status,
		frontend.AdministrationAuthority(frontend.AdministrationAuthorityPage{
			AccountName:    actor.Name,
			CSRFToken:      prologue.CSRFToken,
			ReducedEffects: prologue.ReducedEffects,
			Navigation:     prologue.Navigation,
			Grant:          target.change == auth.AuthorityGrant,
			Target:         target.account,
			CommandID:      commandID,
			PasswordActive: passwordActive,
			SecurityKey:    securityKey,
			ProofProviders: proofProviders,
			ProofExpiresAt: proofExpiresAt,
			Proven:         proven,
			Errors:         formErrors,
		}),
	)
}

// proofProviders returns the configured providers that can confirm the
// Administrator: each one whose issuer matches an active Federated Identity
// of the Administrator. An identity of a removed provider offers nothing.
func (handlers frontendHandlers) proofProviders(identities []auth.FederatedIdentity) []federation.PublicProvider {
	var providers []federation.PublicProvider
	for _, provider := range handlers.federation.Providers() {
		if slices.ContainsFunc(identities, func(identity auth.FederatedIdentity) bool {
			return !identity.Revoked && identity.Issuer == provider.Issuer()
		}) {
			providers = append(providers, provider.Public())
		}
	}
	return providers
}
