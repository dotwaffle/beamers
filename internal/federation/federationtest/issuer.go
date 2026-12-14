// Package federationtest provides a fake OpenID Connect provider for tests.
// It serves discovery, a key set, an authorization endpoint that consents at
// once, and a token endpoint that checks the client, the redirect URI and
// the PKCE verifier.
package federationtest

import (
	"cmp"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	jose "github.com/go-jose/go-jose/v4"
)

// Identity is the person who signs in at the fake provider.
type Identity struct {
	Subject           string
	Name              string
	PreferredUsername string
	// AuthTime is the auth_time claim. A zero value omits the claim.
	AuthTime time.Time
}

// Options change the behavior of the fake provider.
type Options struct {
	// DiscoveryIssuer replaces the issuer of the discovery document.
	DiscoveryIssuer string
	// Algorithms are the advertised signature algorithms. The default is
	// the algorithm of the signing key.
	Algorithms []string
	// ChallengeMethods are the advertised PKCE methods. The default is S256.
	ChallengeMethods []string
	// IssuerParameter advertises and sends the iss parameter (RFC 9207).
	IssuerParameter bool
	// DiscoveryStatus, KeySetStatus and TokenStatus, when not zero, are the
	// status of each response of that endpoint.
	DiscoveryStatus int
	KeySetStatus    int
	TokenStatus     int
	// DiscoveryPadding adds this many bytes to the discovery document.
	DiscoveryPadding int
	// Claims changes the claims of each ID Token before it is signed.
	Claims func(claims map[string]any)
	// UnsignedAlgorithm signs the ID Token with "none" or with "HS256" and
	// the client secret as the key, in place of the signing key.
	UnsignedAlgorithm string
	// UnpublishedKey signs the ID Token with a key that the key set does
	// not contain.
	UnpublishedKey bool
	// AlterSignature changes the signature after the ID Token is signed.
	AlterSignature bool
	// TokenAuthMethods are the advertised client authentication methods.
	// The default is client_secret_basic. The token endpoint accepts only
	// the first method.
	TokenAuthMethods []string
	// Endpoints replace advertised endpoints, by the name of the member of
	// the discovery document, for example "token_endpoint".
	Endpoints map[string]string
	// TokenError is the OAuth error of a TokenStatus response.
	TokenError string
	// TokenRedirect and KeySetRedirect answer with a redirect to a copy of
	// the endpoint that serves a valid response, so only a client that
	// follows redirects gets the response.
	TokenRedirect  bool
	KeySetRedirect bool
	// KeySetBody replaces the body of the key set response, with the status
	// KeySetStatus or 200.
	KeySetBody string
	// ExtraKeys are raw JSON Web Keys that the key set publishes after the
	// keys of the issuer, for example keys of a type that go-jose does not
	// support.
	ExtraKeys []string
	// TokenPadding and KeySetPadding add this many bytes to a response.
	TokenPadding  int
	KeySetPadding int
	// KeySetDelay holds each key set response for this time, or until the
	// client goes away.
	KeySetDelay time.Duration
	// MoveDiscovery answers discovery with a redirect to a copy of the
	// document.
	MoveDiscovery bool
	// OmitIDToken sends a token response without an ID Token.
	OmitIDToken bool
}

// Counts are the requests that each endpoint received.
type Counts struct {
	Discovery int
	KeySet    int
	Token     int
}

type grant struct {
	redirectURI string
	challenge   string
	nonce       string
	prompt      string
	scope       string
	identity    Identity
}

// Issuer is a fake OpenID Connect provider on a loopback HTTP server.
type Issuer struct {
	server       *httptest.Server
	ClientID     string
	ClientSecret string

	mu         sync.Mutex
	now        func() time.Time
	signing    jose.JSONWebKey
	unused     jose.JSONWebKey
	published  []jose.JSONWebKey
	identity   Identity
	options    Options
	grants     map[string]grant
	counts     Counts
	nextCode   int
	lastPrompt string
	lastScope  string
}

// NewIssuer starts a fake provider with one RS256 key. Close stops it.
func NewIssuer(clientID, clientSecret string) (*Issuer, error) {
	issuer := &Issuer{
		ClientID: clientID, ClientSecret: clientSecret,
		now:      time.Now,
		identity: Identity{Subject: "subject", Name: "Fake Person"},
		grants:   make(map[string]grant),
	}
	signing, err := newKey("RS256", "key-1")
	if err != nil {
		return nil, err
	}
	unused, err := newKey("RS256", "key-unpublished")
	if err != nil {
		return nil, err
	}
	issuer.signing, issuer.unused = signing, unused
	issuer.published = []jose.JSONWebKey{signing.Public()}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", issuer.discovery)
	mux.HandleFunc("GET /moved-configuration", issuer.movedDiscovery)
	mux.HandleFunc("GET /jwks", issuer.keySet)
	mux.HandleFunc("GET /authorize", issuer.authorize)
	mux.HandleFunc("POST /token", issuer.token)
	issuer.server = httptest.NewServer(mux)
	return issuer, nil
}

// URL is the issuer of the fake provider.
func (issuer *Issuer) URL() string { return issuer.server.URL }

// Close stops the server of the fake provider.
func (issuer *Issuer) Close() { issuer.server.Close() }

// SetClock sets the clock of the ID Token times.
func (issuer *Issuer) SetClock(now func() time.Time) {
	issuer.mu.Lock()
	defer issuer.mu.Unlock()
	issuer.now = now
}

// SetIdentity sets the person who signs in next.
func (issuer *Issuer) SetIdentity(identity Identity) {
	issuer.mu.Lock()
	defer issuer.mu.Unlock()
	issuer.identity = identity
}

// SetOptions changes the options.
func (issuer *Issuer) SetOptions(change func(*Options)) {
	issuer.mu.Lock()
	defer issuer.mu.Unlock()
	change(&issuer.options)
}

// Counts returns the requests that each endpoint received.
func (issuer *Issuer) Counts() Counts {
	issuer.mu.Lock()
	defer issuer.mu.Unlock()
	return issuer.counts
}

// LastAuthorization returns the prompt and the scope of the last
// authorization request.
func (issuer *Issuer) LastAuthorization() (prompt, scope string) {
	issuer.mu.Lock()
	defer issuer.mu.Unlock()
	return issuer.lastPrompt, issuer.lastScope
}

// RotateKey adds a new signing key of an algorithm (RS256, ES256 or EdDSA)
// and signs with it. The key set keeps the old keys.
func (issuer *Issuer) RotateKey(algorithm string) error {
	issuer.mu.Lock()
	defer issuer.mu.Unlock()
	key, err := newKey(algorithm, "key-"+strconv.Itoa(len(issuer.published)+1))
	if err != nil {
		return err
	}
	issuer.signing = key
	issuer.published = append(issuer.published, key.Public())
	return nil
}

func newKey(algorithm, keyID string) (jose.JSONWebKey, error) {
	var (
		private crypto.Signer
		err     error
	)
	switch algorithm {
	case "RS256":
		private, err = rsa.GenerateKey(rand.Reader, 2048)
	case "ES256":
		private, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	case "EdDSA":
		_, private, err = ed25519.GenerateKey(rand.Reader)
	default:
		return jose.JSONWebKey{}, fmt.Errorf("unsupported fake key algorithm %q", algorithm)
	}
	if err != nil {
		return jose.JSONWebKey{}, err
	}
	return jose.JSONWebKey{Key: private, KeyID: keyID, Algorithm: algorithm, Use: "sig"}, nil
}

// Authorize answers an authorization URL as a person who consents at once.
// It returns the query of the redirect to the callback.
func (issuer *Issuer) Authorize(authorizationURL string) (url.Values, error) {
	found, err := url.Parse(authorizationURL)
	if err != nil {
		return nil, err
	}
	if !strings.HasPrefix(authorizationURL, issuer.URL()+"/authorize?") {
		return nil, fmt.Errorf("authorization URL %q is not at the fake provider", authorizationURL)
	}
	query := found.Query()
	issuer.mu.Lock()
	defer issuer.mu.Unlock()
	switch {
	case query.Get("client_id") != issuer.ClientID:
		return nil, errors.New("unknown client")
	case query.Get("response_type") != "code":
		return nil, errors.New("response type is not code")
	case query.Get("code_challenge_method") != "S256" || query.Get("code_challenge") == "":
		return nil, errors.New("authorization request has no S256 challenge")
	case query.Get("state") == "" || query.Get("redirect_uri") == "":
		return nil, errors.New("authorization request has no state or redirect URI")
	}
	issuer.nextCode++
	code := "code-" + strconv.Itoa(issuer.nextCode)
	issuer.lastPrompt, issuer.lastScope = query.Get("prompt"), query.Get("scope")
	issuer.grants[code] = grant{
		redirectURI: query.Get("redirect_uri"), challenge: query.Get("code_challenge"),
		nonce: query.Get("nonce"), prompt: query.Get("prompt"), scope: query.Get("scope"),
		identity: issuer.identity,
	}
	callback := url.Values{"code": {code}, "state": {query.Get("state")}}
	if issuer.options.IssuerParameter {
		callback.Set("iss", issuer.URL())
	}
	return callback, nil
}

func (issuer *Issuer) authorize(response http.ResponseWriter, request *http.Request) {
	callback, err := issuer.Authorize(issuer.URL() + request.URL.RequestURI())
	if err != nil {
		http.Error(response, err.Error(), http.StatusBadRequest)
		return
	}
	//nolint:gosec // A test fake returns to the redirect URI of the test client, as a provider does.
	http.Redirect(response, request, request.URL.Query().Get("redirect_uri")+"?"+callback.Encode(), http.StatusFound)
}

func (issuer *Issuer) discovery(response http.ResponseWriter, request *http.Request) {
	issuer.mu.Lock()
	issuer.counts.Discovery++
	options := issuer.options
	issuer.mu.Unlock()
	if options.DiscoveryStatus != 0 {
		response.WriteHeader(options.DiscoveryStatus)
		return
	}
	if options.MoveDiscovery {
		http.Redirect(response, request, "/moved-configuration", http.StatusFound)
		return
	}
	issuer.movedDiscovery(response, request)
}

// movedDiscovery serves the discovery document.
func (issuer *Issuer) movedDiscovery(response http.ResponseWriter, _ *http.Request) {
	issuer.mu.Lock()
	options := issuer.options
	algorithm := issuer.signing.Algorithm
	issuer.mu.Unlock()
	document := map[string]any{
		"issuer":                                cmp.Or(options.DiscoveryIssuer, issuer.URL()),
		"authorization_endpoint":                issuer.URL() + "/authorize",
		"token_endpoint":                        issuer.URL() + "/token",
		"jwks_uri":                              issuer.URL() + "/jwks",
		"response_types_supported":              []string{"code"},
		"subject_types_supported":               []string{"public"},
		"id_token_signing_alg_values_supported": orDefault(options.Algorithms, []string{algorithm}),
		"code_challenge_methods_supported":      orDefault(options.ChallengeMethods, []string{"S256"}),
		"token_endpoint_auth_methods_supported": orDefault(options.TokenAuthMethods, []string{"client_secret_basic"}),
	}
	for name, endpoint := range options.Endpoints {
		document[name] = endpoint
	}
	if options.IssuerParameter {
		document["authorization_response_iss_parameter_supported"] = true
	}
	if options.DiscoveryPadding > 0 {
		document["padding"] = strings.Repeat("x", options.DiscoveryPadding)
	}
	writeJSON(response, http.StatusOK, document)
}

func (issuer *Issuer) keySet(response http.ResponseWriter, request *http.Request) {
	issuer.mu.Lock()
	issuer.counts.KeySet++
	options := issuer.options
	keys := jose.JSONWebKeySet{Keys: append([]jose.JSONWebKey(nil), issuer.published...)}
	issuer.mu.Unlock()
	if options.KeySetDelay > 0 {
		select {
		case <-time.After(options.KeySetDelay):
		case <-request.Context().Done():
			return
		}
	}
	switch {
	case options.KeySetBody != "":
		response.WriteHeader(cmp.Or(options.KeySetStatus, http.StatusOK))
		_, _ = response.Write([]byte(options.KeySetBody))
	case options.KeySetStatus != 0:
		response.WriteHeader(options.KeySetStatus)
	case options.KeySetRedirect && request.URL.Query().Get("moved") == "":
		http.Redirect(response, request, "/jwks?moved=1", http.StatusFound)
	case len(options.ExtraKeys) > 0:
		writeJSON(response, http.StatusOK, map[string]any{"keys": withExtraKeys(keys.Keys, options.ExtraKeys)})
	case options.KeySetPadding > 0:
		writeJSON(response, http.StatusOK, map[string]any{
			"keys": keys.Keys, "padding": strings.Repeat("x", options.KeySetPadding),
		})
	default:
		writeJSON(response, http.StatusOK, keys)
	}
}

func (issuer *Issuer) token(response http.ResponseWriter, request *http.Request) {
	issuer.mu.Lock()
	defer issuer.mu.Unlock()
	issuer.counts.Token++
	switch {
	case issuer.options.TokenStatus != 0 && issuer.options.TokenError != "":
		writeJSON(response, issuer.options.TokenStatus, map[string]string{"error": issuer.options.TokenError})
		return
	case issuer.options.TokenStatus != 0:
		response.WriteHeader(issuer.options.TokenStatus)
		return
	case issuer.options.TokenRedirect && request.URL.Query().Get("moved") == "":
		http.Redirect(response, request, "/token?moved=1", http.StatusTemporaryRedirect)
		return
	}
	if err := request.ParseForm(); err != nil {
		writeJSON(response, http.StatusBadRequest, map[string]string{"error": "invalid_request"})
		return
	}
	clientID, secret, ok := request.BasicAuth()
	if method := orDefault(issuer.options.TokenAuthMethods, []string{"client_secret_basic"})[0]; method == "client_secret_post" {
		clientID, secret = request.PostForm.Get("client_id"), request.PostForm.Get("client_secret")
		ok = !hasBasicAuth(request)
	}
	if !ok || clientID != issuer.ClientID || secret != issuer.ClientSecret {
		writeJSON(response, http.StatusUnauthorized, map[string]string{"error": "invalid_client"})
		return
	}
	code := request.PostForm.Get("code")
	found, exists := issuer.grants[code]
	delete(issuer.grants, code)
	verifier := sha256.Sum256([]byte(request.PostForm.Get("code_verifier")))
	if !exists || request.PostForm.Get("grant_type") != "authorization_code" ||
		request.PostForm.Get("redirect_uri") != found.redirectURI ||
		base64.RawURLEncoding.EncodeToString(verifier[:]) != found.challenge {
		writeJSON(response, http.StatusBadRequest, map[string]string{"error": "invalid_grant"})
		return
	}
	idToken, err := issuer.idTokenLocked(found)
	if err != nil {
		writeJSON(response, http.StatusInternalServerError, map[string]string{"error": "server_error"})
		return
	}
	body := map[string]any{
		"access_token": "access-" + code, "token_type": "Bearer", "expires_in": 300,
		"id_token": idToken,
	}
	if issuer.options.OmitIDToken {
		delete(body, "id_token")
	}
	if issuer.options.TokenPadding > 0 {
		body["padding"] = strings.Repeat("x", issuer.options.TokenPadding)
	}
	writeJSON(response, http.StatusOK, body)
}

func hasBasicAuth(request *http.Request) bool {
	_, _, ok := request.BasicAuth()
	return ok
}

func (issuer *Issuer) idTokenLocked(found grant) (string, error) {
	now := issuer.now()
	claims := map[string]any{
		"iss": issuer.URL(), "sub": found.identity.Subject, "aud": issuer.ClientID,
		"exp": now.Add(5 * time.Minute).Unix(), "iat": now.Unix(),
	}
	if found.nonce != "" {
		claims["nonce"] = found.nonce
	}
	if found.identity.Name != "" {
		claims["name"] = found.identity.Name
	}
	if found.identity.PreferredUsername != "" {
		claims["preferred_username"] = found.identity.PreferredUsername
	}
	if !found.identity.AuthTime.IsZero() {
		claims["auth_time"] = found.identity.AuthTime.Unix()
	}
	if issuer.options.Claims != nil {
		issuer.options.Claims(claims)
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	switch issuer.options.UnsignedAlgorithm {
	case "none":
		header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`))
		return header + "." + base64.RawURLEncoding.EncodeToString(payload) + ".", nil
	case "HS256":
		// The client secret is the key, repeated to the minimum length.
		secret := []byte(issuer.ClientSecret)
		for len(secret) < sha256.Size {
			secret = append(secret, issuer.ClientSecret...)
		}
		return sign(jose.SigningKey{Algorithm: jose.HS256, Key: secret}, payload)
	}
	key := issuer.signing
	if issuer.options.UnpublishedKey {
		key = issuer.unused
	}
	signed, err := sign(jose.SigningKey{Algorithm: jose.SignatureAlgorithm(key.Algorithm), Key: key}, payload)
	if err != nil || !issuer.options.AlterSignature {
		return signed, err
	}
	content, signature, _ := strings.Cut(signed[strings.Index(signed, ".")+1:], ".")
	altered := []byte(signature)
	altered[0] ^= 'A' ^ 'B'
	return signed[:strings.Index(signed, ".")+1] + content + "." + string(altered), nil
}

func sign(key jose.SigningKey, payload []byte) (string, error) {
	signer, err := jose.NewSigner(key, (&jose.SignerOptions{}).WithType("JWT"))
	if err != nil {
		return "", err
	}
	signed, err := signer.Sign(payload)
	if err != nil {
		return "", err
	}
	return signed.CompactSerialize()
}

func writeJSON(response http.ResponseWriter, status int, value any) {
	body, err := json.Marshal(value)
	if err != nil {
		http.Error(response, "encode response", http.StatusInternalServerError)
		return
	}
	response.Header().Set("Content-Type", "application/json")
	response.WriteHeader(status)
	_, _ = response.Write(body)
}

func orDefault(values, fallback []string) []string {
	if values != nil {
		return values
	}
	return fallback
}

// withExtraKeys returns the keys followed by the raw extra keys.
func withExtraKeys(keys []jose.JSONWebKey, extra []string) []any {
	all := make([]any, 0, len(keys)+len(extra))
	for _, key := range keys {
		all = append(all, key)
	}
	for _, key := range extra {
		all = append(all, jsontext.Value(key))
	}
	return all
}
