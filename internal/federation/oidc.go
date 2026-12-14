package federation

import (
	"context"
	"crypto/subtle"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

const (
	// PeeringDBProviderID is the reserved ID of the PeeringDB preset.
	PeeringDBProviderID = "peeringdb"
	// PeeringDBIssuer is the fixed issuer of the PeeringDB preset.
	PeeringDBIssuer = "https://auth.peeringdb.com/oauth2"
)

const (
	// oidcClockSkew is the skew allowed on the expiry and the not-before
	// time of an ID Token.
	oidcClockSkew = 60 * time.Second
	// oidcDiscoveryTimeout bounds one discovery of a provider.
	oidcDiscoveryTimeout = 10 * time.Second
	// oidcMinimumBackoff and oidcMaximumBackoff bound the time for which a
	// provider stays unavailable after a failed discovery.
	oidcMinimumBackoff = 5 * time.Second
	oidcMaximumBackoff = 5 * time.Minute
	maxLabelRunes      = 64
	maxSubjectBytes    = 1024
	maxIssuerBytes     = 2048
)

// oidcAlgorithms are the ID Token signature algorithms that Beamers accepts.
// A provider must advertise at least one of them.
var oidcAlgorithms = []string{oidc.RS256, oidc.ES256, oidc.EdDSA}

// reservedProviderIDs are the IDs of the named providers. A generic
// provider cannot use them.
var reservedProviderIDs = []string{sceneIDProviderID, PeeringDBProviderID}

// OIDCConfig is host-managed configuration of one OpenID Connect provider.
type OIDCConfig struct {
	ID                   string
	Label                string
	Issuer               string
	ClientID             string
	ClientSecret         string
	CallbackURL          string
	AllowAccountCreation bool
}

// OIDC authenticates Accounts through one OpenID Connect provider with the
// authorization code flow, PKCE (S256) and a nonce.
//
// Discovery happens at the first use and not at startup. One discovery runs
// at a time, its result is shared, and a failure makes the provider
// unavailable until a backoff deadline. Each provider has its own state.
type OIDC struct {
	config OIDCConfig
	client *http.Client
	now    func() time.Time

	mu       sync.Mutex
	ready    *oidcEndpoints
	inflight chan struct{}
	failures int
	retryAt  time.Time
	lastErr  error
}

type oidcEndpoints struct {
	oauth    oauth2.Config
	verifier *oidc.IDTokenVerifier
	// issuerParameter is true when the provider advertises the iss
	// parameter of the authorization response (RFC 9207).
	issuerParameter bool
}

// NewOIDC creates a generic OpenID Connect adapter. It makes no request.
func NewOIDC(config OIDCConfig, client *http.Client, now func() time.Time) (*OIDC, error) {
	if slices.Contains(reservedProviderIDs, config.ID) {
		return nil, fmt.Errorf("OpenID Connect provider ID %q is reserved", config.ID)
	}
	if reservedIssuer(config.Issuer) {
		return nil, fmt.Errorf("OpenID Connect provider %q cannot use the SceneID issuer", config.ID)
	}
	return newOIDC(config, client, now)
}

// NewPeeringDB creates the PeeringDB preset of the OpenID Connect adapter,
// with its fixed ID and issuer.
func NewPeeringDB(config Config, client *http.Client, now func() time.Time) (*OIDC, error) {
	return newOIDC(OIDCConfig{
		ID: PeeringDBProviderID, Label: "PeeringDB", Issuer: PeeringDBIssuer,
		ClientID: config.ClientID, ClientSecret: config.ClientSecret,
		CallbackURL: config.CallbackURL, AllowAccountCreation: config.AllowAccountCreation,
	}, client, now)
}

func newOIDC(config OIDCConfig, client *http.Client, now func() time.Time) (*OIDC, error) {
	if err := validateOIDCConfig(config); err != nil {
		return nil, err
	}
	if client == nil || now == nil {
		return nil, errors.New("OpenID Connect HTTP client and clock are required")
	}
	return &OIDC{config: config, client: boundedClient(client), now: now}, nil
}

func validateOIDCConfig(config OIDCConfig) error {
	switch {
	case !ValidProviderID(config.ID):
		return fmt.Errorf("OpenID Connect provider ID %q is invalid", config.ID)
	case !validLabel(config.Label):
		return fmt.Errorf("OpenID Connect provider %q needs a label of 1 to %d printable characters", config.ID, maxLabelRunes)
	case validateIssuer(config.Issuer) != nil:
		return fmt.Errorf("OpenID Connect provider %q issuer must be an HTTPS or loopback URL without a query", config.ID)
	case config.ClientID == "":
		return fmt.Errorf("OpenID Connect provider %q client ID is required", config.ID)
	case config.ClientSecret == "":
		return fmt.Errorf("OpenID Connect provider %q client secret is required", config.ID)
	case validateCallbackURL(config.CallbackURL, config.ID) != nil:
		return fmt.Errorf(
			"OpenID Connect provider %q callback URL must use the path %s and HTTPS or loopback",
			config.ID, CallbackPath(config.ID),
		)
	default:
		return nil
	}
}

// reservedIssuer reports whether an issuer names SceneID. Identities of
// SceneID are keyed by SceneIDIssuer, so a generic provider must not use it
// in any spelling.
func reservedIssuer(issuer string) bool {
	found, err := url.Parse(issuer)
	sceneID, _ := url.Parse(SceneIDIssuer)
	return err == nil && strings.EqualFold(strings.TrimSuffix(found.Hostname(), "."), sceneID.Hostname())
}

func validLabel(label string) bool {
	if label == "" || !utf8.ValidString(label) || utf8.RuneCountInString(label) > maxLabelRunes ||
		strings.TrimSpace(label) != label {
		return false
	}
	return !strings.ContainsFunc(label, func(char rune) bool { return !unicode.IsPrint(char) })
}

func validateIssuer(issuer string) error {
	if len(issuer) > maxIssuerBytes {
		return errors.New("issuer is too long")
	}
	if err := validateHTTPSURL(issuer); err != nil {
		return err
	}
	found, _ := url.Parse(issuer)
	if found.RawQuery != "" || found.ForceQuery {
		return errors.New("issuer has a query")
	}
	return nil
}

// ID returns the configured provider ID.
func (adapter *OIDC) ID() string { return adapter.config.ID }

// Issuer returns the configured issuer.
func (adapter *OIDC) Issuer() string { return adapter.config.Issuer }

// CallbackPath returns the canonical callback path of the provider.
func (adapter *OIDC) CallbackPath() string { return CallbackPath(adapter.config.ID) }

// Public returns the safe browser description of the provider.
func (adapter *OIDC) Public() PublicProvider {
	return PublicProvider{
		ID: adapter.config.ID, Label: adapter.config.Label,
		AllowAccountCreation: adapter.config.AllowAccountCreation,
	}
}

// Begin returns the authorization URL of a flow. It sends the state, the
// nonce and the S256 challenge of the PKCE verifier, and asks for the
// openid and profile scopes. A proof flow also sends prompt=login.
func (adapter *OIDC) Begin(ctx context.Context, flow Flow) (string, error) {
	if flow.State == "" || flow.Nonce == "" || flow.Verifier == "" {
		return "", errors.New("OpenID Connect flow needs a state, a nonce and a verifier")
	}
	endpoints, err := adapter.endpoints(ctx)
	if err != nil {
		return "", err
	}
	options := []oauth2.AuthCodeOption{
		oauth2.S256ChallengeOption(flow.Verifier),
		oauth2.SetAuthURLParam("nonce", flow.Nonce),
	}
	if flow.Proof {
		options = append(options, oauth2.SetAuthURLParam("prompt", "login"))
	}
	return endpoints.oauth.AuthCodeURL(flow.State, options...), nil
}

// Finish exchanges the authorization code once and verifies the ID Token.
func (adapter *OIDC) Finish(ctx context.Context, callback Callback, flow Flow) (Identity, error) {
	endpoints, err := adapter.endpoints(ctx)
	if err != nil {
		return Identity{}, err
	}
	// RFC 9207: an iss parameter must name the issuer, and a provider that
	// advertises the parameter must send it.
	if callback.IssuerPresent && callback.Issuer != adapter.config.Issuer {
		return Identity{}, errors.New("authorization response names another issuer")
	}
	if endpoints.issuerParameter && !callback.IssuerPresent {
		return Identity{}, errors.New("authorization response has no iss parameter")
	}
	if callback.Code == "" || flow.Nonce == "" || flow.Verifier == "" {
		return Identity{}, errors.New("authorization response is incomplete")
	}
	// The exchange runs once. A failure is never retried, because the code
	// is for one use.
	token, err := endpoints.oauth.Exchange(
		context.WithValue(ctx, oauth2.HTTPClient, adapter.client),
		callback.Code,
		oauth2.VerifierOption(flow.Verifier),
	)
	if err != nil {
		return Identity{}, exchangeError("exchange OpenID Connect authorization", err)
	}
	rawIDToken, _ := token.Extra("id_token").(string)
	if rawIDToken == "" {
		return Identity{}, errors.New("token response has no ID Token")
	}
	var keySetOutage bool
	verified, err := endpoints.verifier.Verify(
		context.WithValue(ctx, keySetOutageKey{}, &keySetOutage), rawIDToken,
	)
	if err != nil {
		if keySetOutage {
			return Identity{}, fmt.Errorf("verify ID Token: %w", ErrUnavailable)
		}
		return Identity{}, fmt.Errorf("verify ID Token: %w", err)
	}
	// Decode the verified payload again with strict JSON: names match
	// exactly and a duplicate name is an error.
	var payload jsontext.Value
	if err = verified.Claims(&payload); err != nil {
		return Identity{}, errors.New("read ID Token claims")
	}
	if claimErr := checkClaimNames(payload); claimErr != nil {
		return Identity{}, claimErr
	}
	var claims idTokenClaims
	if err = json.Unmarshal(payload, &claims); err != nil {
		return Identity{}, errors.New("decode ID Token claims")
	}
	return adapter.identity(claims, verified.Audience, flow)
}

// checkedClaims are the claims that Beamers or go-oidc reads.
var checkedClaims = []string{"iss", "sub", "aud", "azp", "nonce", "exp", "nbf", "iat", "auth_time"}

// checkClaimNames refuses claims with a name that differs from a checked
// claim only in case, such as "AUD". go-oidc decodes names without regard
// to case and the strict decode does not, so the two decodes could read
// different values for the same claim.
func checkClaimNames(payload jsontext.Value) error {
	var members map[string]jsontext.Value
	if err := json.Unmarshal(payload, &members); err != nil {
		return errors.New("decode ID Token claims")
	}
	for name := range members {
		for _, checked := range checkedClaims {
			if name != checked && strings.EqualFold(name, checked) {
				return errors.New("ID Token claim name differs from a checked claim in case")
			}
		}
	}
	return nil
}

// idTokenClaims are the claims that Beamers checks. A pointer tells an
// absent claim from a zero value.
type idTokenClaims struct {
	Issuer            *string  `json:"iss"`
	Subject           *string  `json:"sub"`
	Expiry            *float64 `json:"exp"`
	IssuedAt          *float64 `json:"iat"`
	NotBefore         *float64 `json:"nbf"`
	AuthTime          *float64 `json:"auth_time"`
	Nonce             *string  `json:"nonce"`
	AuthorizedParty   *string  `json:"azp"`
	Name              *string  `json:"name"`
	PreferredUsername *string  `json:"preferred_username"`
}

// identity applies the checks that go-oidc does not make: the exact issuer,
// the required claims, the expiry with skew, the authorized party, the nonce
// and, for a proof, the time of authentication.
func (adapter *OIDC) identity(claims idTokenClaims, audience []string, flow Flow) (Identity, error) {
	now := adapter.now()
	for _, date := range []*float64{claims.Expiry, claims.IssuedAt, claims.NotBefore, claims.AuthTime} {
		if date != nil && !validNumericDate(*date) {
			return Identity{}, errors.New("ID Token date is out of range")
		}
	}
	switch {
	case claims.Issuer == nil || *claims.Issuer != adapter.config.Issuer:
		return Identity{}, errors.New("ID Token issuer differs")
	case claims.Subject == nil || *claims.Subject == "" || len(*claims.Subject) > maxSubjectBytes:
		return Identity{}, errors.New("ID Token subject is invalid")
	case !slices.Contains(audience, adapter.config.ClientID):
		return Identity{}, errors.New("ID Token audience differs")
	case claims.AuthorizedParty != nil && *claims.AuthorizedParty != adapter.config.ClientID:
		return Identity{}, errors.New("ID Token authorized party differs")
	case len(audience) > 1 && claims.AuthorizedParty == nil:
		return Identity{}, errors.New("ID Token with several audiences has no authorized party")
	case claims.Expiry == nil || !now.Before(numericDate(*claims.Expiry).Add(oidcClockSkew)):
		return Identity{}, errors.New("ID Token is expired")
	case claims.NotBefore != nil && now.Add(oidcClockSkew).Before(numericDate(*claims.NotBefore)):
		return Identity{}, errors.New("ID Token is not valid yet")
	case claims.IssuedAt == nil:
		return Identity{}, errors.New("ID Token has no issue time")
	case claims.Nonce == nil || subtle.ConstantTimeCompare([]byte(*claims.Nonce), []byte(flow.Nonce)) != 1:
		return Identity{}, errors.New("ID Token nonce differs")
	case flow.Proof && claims.AuthTime == nil:
		return Identity{}, errors.New("ID Token of a proof has no time of authentication")
	}
	identity := Identity{Issuer: adapter.config.Issuer, Subject: *claims.Subject}
	if claims.AuthTime != nil {
		identity.AuthTime = numericDate(*claims.AuthTime)
	}
	switch {
	case claims.Name != nil && strings.TrimSpace(*claims.Name) != "":
		identity.DisplayName = *claims.Name
	case claims.PreferredUsername != nil:
		identity.DisplayName = *claims.PreferredUsername
	}
	return identity, nil
}

// maxNumericDate is the last second of the year 9999. A later date of a
// claim is refused.
const maxNumericDate = 253402300799

// validNumericDate reports whether a NumericDate is between 1970 and the
// end of the year 9999.
func validNumericDate(seconds float64) bool {
	return seconds >= 0 && seconds <= maxNumericDate
}

// numericDate converts a NumericDate that validNumericDate accepts.
func numericDate(seconds float64) time.Time {
	whole, fraction := math.Modf(seconds)
	return time.Unix(int64(whole), int64(fraction*float64(time.Second))).UTC()
}

// endpoints returns the discovered endpoints, and discovers them when no
// discovery has succeeded and no backoff is running.
func (adapter *OIDC) endpoints(ctx context.Context) (*oidcEndpoints, error) {
	for {
		adapter.mu.Lock()
		if adapter.ready != nil {
			ready := adapter.ready
			adapter.mu.Unlock()
			return ready, nil
		}
		if adapter.inflight == nil {
			if adapter.now().Before(adapter.retryAt) {
				lastErr := adapter.lastErr
				adapter.mu.Unlock()
				return nil, fmt.Errorf("discover OpenID Connect provider: %w: %w", lastErr, ErrUnavailable)
			}
			adapter.inflight = make(chan struct{})
			go adapter.discover(context.WithoutCancel(ctx), adapter.inflight)
		}
		inflight := adapter.inflight
		adapter.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("wait for OpenID Connect discovery: %w", ErrUnavailable)
		case <-inflight:
		}
	}
}

// discover runs one discovery on a context that the request cannot cancel,
// so that a canceled request cannot fail the discovery that other requests
// wait for.
func (adapter *OIDC) discover(parent context.Context, done chan struct{}) {
	ctx, cancel := context.WithTimeout(parent, oidcDiscoveryTimeout)
	defer cancel()
	endpoints, err := adapter.fetchEndpoints(ctx)
	adapter.mu.Lock()
	defer adapter.mu.Unlock()
	if err == nil {
		adapter.ready = endpoints
		adapter.failures = 0
	} else {
		adapter.failures++
		backoff := oidcMinimumBackoff << min(adapter.failures-1, 6)
		adapter.retryAt = adapter.now().Add(min(backoff, oidcMaximumBackoff))
		adapter.lastErr = err
	}
	adapter.inflight = nil
	close(done)
}

type discoveryDocument struct {
	Issuer                string   `json:"issuer"`
	AuthorizationEndpoint string   `json:"authorization_endpoint"`
	TokenEndpoint         string   `json:"token_endpoint"`
	JWKSURI               string   `json:"jwks_uri"`
	SigningAlgorithms     []string `json:"id_token_signing_alg_values_supported"`
	ChallengeMethods      []string `json:"code_challenge_methods_supported"`
	TokenAuthMethods      []string `json:"token_endpoint_auth_methods_supported"`
	IssuerParameter       bool     `json:"authorization_response_iss_parameter_supported"`
}

func (adapter *OIDC) fetchEndpoints(ctx context.Context) (*oidcEndpoints, error) {
	wellKnown := strings.TrimSuffix(adapter.config.Issuer, "/") + "/.well-known/openid-configuration"
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, wellKnown, http.NoBody)
	if err != nil {
		return nil, errors.New("create discovery request")
	}
	response, err := adapter.client.Do(request)
	if err != nil {
		return nil, fmt.Errorf("request discovery document: %w", err)
	}
	defer func() {
		_ = response.Body.Close()
	}()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("discovery document status %d", response.StatusCode)
	}
	var document discoveryDocument
	if err = json.UnmarshalRead(response.Body, &document); err != nil {
		return nil, fmt.Errorf("decode discovery document: %w", err)
	}
	// The key set outlives this request, so it gets no value of the
	// request, such as its trace.
	return adapter.checkDiscovery(document) //nolint:contextcheck // See above.
}

// checkDiscovery accepts a discovery document only for the exact configured
// issuer, with HTTPS or loopback endpoints, the S256 PKCE method, a
// supported signature algorithm and a supported client authentication.
func (adapter *OIDC) checkDiscovery(document discoveryDocument) (*oidcEndpoints, error) {
	if document.Issuer != adapter.config.Issuer {
		return nil, errors.New("discovery document names another issuer")
	}
	for _, endpoint := range []string{
		document.AuthorizationEndpoint, document.TokenEndpoint, document.JWKSURI,
	} {
		if err := validateHTTPSURL(endpoint); err != nil {
			return nil, errors.New("discovery document endpoint is not HTTPS or loopback")
		}
	}
	if !slices.Contains(document.ChallengeMethods, "S256") {
		return nil, errors.New("provider does not support PKCE with S256")
	}
	var algorithms []string
	for _, algorithm := range document.SigningAlgorithms {
		if slices.Contains(oidcAlgorithms, algorithm) && !slices.Contains(algorithms, algorithm) {
			algorithms = append(algorithms, algorithm)
		}
	}
	if len(algorithms) == 0 {
		return nil, errors.New("provider supports none of RS256, ES256 and EdDSA")
	}
	authStyle, err := tokenAuthStyle(document.TokenAuthMethods)
	if err != nil {
		return nil, err
	}
	keySet := outageKeySet{inner: oidc.NewRemoteKeySet(
		oidc.ClientContext(context.Background(), keySetClient(adapter.client)), document.JWKSURI,
	)}
	return &oidcEndpoints{
		oauth: oauth2.Config{
			ClientID: adapter.config.ClientID, ClientSecret: adapter.config.ClientSecret,
			Endpoint: oauth2.Endpoint{
				AuthURL: document.AuthorizationEndpoint, TokenURL: document.TokenEndpoint,
				AuthStyle: authStyle,
			},
			RedirectURL: adapter.config.CallbackURL,
			Scopes:      []string{oidc.ScopeOpenID, "profile"},
		},
		verifier: oidc.NewVerifier(adapter.config.Issuer, keySet, &oidc.Config{
			ClientID:             adapter.config.ClientID,
			SupportedSigningAlgs: algorithms,
			// Beamers checks the expiry with its own skew and clock.
			SkipExpiryCheck: true,
			Now:             adapter.now,
		}),
		issuerParameter: document.IssuerParameter,
	}, nil
}

// tokenAuthStyle picks one client authentication. An explicit style keeps
// the oauth2 package from a second exchange with another style.
func tokenAuthStyle(methods []string) (oauth2.AuthStyle, error) {
	switch {
	case len(methods) == 0 || slices.Contains(methods, "client_secret_basic"):
		return oauth2.AuthStyleInHeader, nil
	case slices.Contains(methods, "client_secret_post"):
		return oauth2.AuthStyleInParams, nil
	default:
		return 0, errors.New("provider supports no client secret authentication")
	}
}
