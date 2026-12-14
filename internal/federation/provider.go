// Package federation authenticates Accounts through configured identity providers.
package federation

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"slices"
	"time"

	"golang.org/x/oauth2"
)

// ErrUnavailable marks a failure of the provider or of the network, such as
// a timeout, a refused connection or a server error. Each other error of an
// adapter is a refusal of the response that the browser brought back.
var ErrUnavailable = errors.New("identity provider unavailable")

// Provider authenticates Accounts through one configured identity provider.
//
// The issuer and the exact subject of an Identity are the identity key. The
// provider ID is configuration: it names the routes and the browser labels,
// and it can change without a change of identity.
type Provider interface {
	// ID is the stable configuration name of the provider.
	ID() string
	// Issuer is the identity namespace of the subjects of the provider.
	Issuer() string
	// CallbackPath is the one path at which the provider returns the browser.
	CallbackPath() string
	// Public is the safe browser description of the provider.
	Public() PublicProvider
	// Begin returns the authorization URL for one flow.
	Begin(ctx context.Context, flow Flow) (string, error)
	// Finish verifies one authorization response for the flow that began it.
	Finish(ctx context.Context, callback Callback, flow Flow) (Identity, error)
}

// Config is host-managed SceneID configuration.
type Config struct {
	ClientID             string `json:"client_id"`
	ClientSecret         string `json:"client_secret"`
	CallbackURL          string `json:"callback_url"`
	AllowAccountCreation bool   `json:"allow_account_creation"`
}

// PublicProvider is the non-secret browser description of a configured provider.
type PublicProvider struct {
	ID                   string `json:"id"`
	Label                string `json:"label"`
	AllowAccountCreation bool   `json:"allow_account_creation"`
}

// Flow holds the server-held values of one authorization flow that an
// adapter needs.
type Flow struct {
	// State binds the authorization response to the flow.
	State string
	// Nonce binds an ID Token to the flow.
	Nonce string
	// Verifier is the PKCE code verifier of the flow.
	Verifier string
	// Proof is true for a fresh proof of an Administrator. An adapter that
	// can ask for a new entry of the credential asks for it.
	Proof bool
}

// Callback contains one provider authorization response.
type Callback struct {
	Code string
	// Issuer is the iss parameter of the response (RFC 9207). IssuerPresent
	// tells an empty parameter from an absent one.
	Issuer        string
	IssuerPresent bool
}

// Identity contains one verified subject and its mutable display name.
type Identity struct {
	// Issuer and Subject are the identity key. The adapter keeps the subject
	// exactly as the provider gives it.
	Issuer      string
	Subject     string
	DisplayName string
	// AuthTime is the time at which the person last entered a credential at
	// the provider. It is zero when the provider does not give it.
	AuthTime time.Time
}

// BeginPath returns the path that starts a flow for a provider ID.
func BeginPath(id string) string {
	return "/auth/federation/" + id + "/begin"
}

// CallbackPath returns the canonical callback path for a provider ID.
func CallbackPath(id string) string {
	return "/auth/federation/" + id + "/callback"
}

// ValidProviderID reports whether an ID has 1 to 64 characters of a to z,
// 0 to 9 and inner hyphens.
func ValidProviderID(id string) bool {
	if id == "" || len(id) > 64 {
		return false
	}
	for index, char := range id {
		if char >= 'a' && char <= 'z' || char >= '0' && char <= '9' ||
			char == '-' && index > 0 && index < len(id)-1 {
			continue
		}
		return false
	}
	return true
}

func validateConfig(config Config) error {
	switch {
	case config.ClientID == "":
		return errors.New("SceneID client ID is required")
	case config.ClientSecret == "":
		return errors.New("SceneID client secret is required")
	case validateCallbackURL(config.CallbackURL, sceneIDProviderID) != nil:
		return errors.New("SceneID callback URL must use the fixed callback path and HTTPS or loopback")
	default:
		return nil
	}
}

func validateCallbackURL(value, id string) error {
	if err := validateHTTPSURL(value); err != nil {
		return err
	}
	found, _ := url.Parse(value)
	if found.Path != CallbackPath(id) || found.RawQuery != "" {
		return errors.New("federation callback URL is invalid")
	}
	return nil
}

func validateHTTPSURL(value string) error {
	found, err := url.Parse(value)
	if err != nil || found.User != nil || found.Host == "" || found.Fragment != "" {
		return errors.New("federation URL is invalid")
	}
	if found.Scheme == "https" {
		return nil
	}
	host := found.Hostname()
	if found.Scheme == "http" && (host == "localhost" || net.ParseIP(host).IsLoopback()) {
		return nil
	}
	return errors.New("federation URL requires HTTPS")
}

// exchangeError classifies a failed authorization code exchange. A token
// response with status 400 refuses the code, because the request of the
// client caused it, unless its OAuth error names a fault of the client
// configuration or of the provider. Every other failure, such as a refused
// client, a rate limit, a redirect, a transport error or a server error, is
// an outage of the provider.
func exchangeError(message string, err error) error {
	found, ok := errors.AsType[*oauth2.RetrieveError](err)
	if ok && found.Response != nil && found.Response.StatusCode == http.StatusBadRequest &&
		!slices.Contains(providerFaultCodes, found.ErrorCode) {
		return errors.New(message)
	}
	return fmt.Errorf("%s: %w", message, ErrUnavailable)
}

// providerFaultCodes are the OAuth errors of a status 400 token response
// that are an outage and not a refused code.
var providerFaultCodes = []string{
	"invalid_client", "unauthorized_client", "temporarily_unavailable", "server_error",
}
