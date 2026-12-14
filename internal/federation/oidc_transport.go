package federation

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
)

// maxProviderResponseBytes bounds each response body of an OpenID Connect
// provider: the discovery document, the key set and the token response.
const maxProviderResponseBytes = 256 << 10

// defaultProviderTimeout bounds each request to a provider when the client
// has no timeout. go-oidc fetches the key set without the context of the
// callback, so only the timeout of the client stops a provider that does
// not answer.
const defaultProviderTimeout = 10 * time.Second

var errResponseTooLarge = errors.New("identity provider response is too large")

// boundedClient copies a client and limits each response: the body is at
// most maxProviderResponseBytes, a server error becomes a transport error,
// and no redirect is followed. The copy keeps the transport, so it keeps its
// telemetry, and the timeout of the client, or defaultProviderTimeout when
// the client has none.
func boundedClient(client *http.Client) *http.Client {
	bounded := *client
	if bounded.Timeout <= 0 {
		bounded.Timeout = defaultProviderTimeout
	}
	base := client.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	bounded.Transport = boundedTransport{base: base}
	bounded.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &bounded
}

type boundedTransport struct {
	base http.RoundTripper
}

func (transport boundedTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	response, err := transport.base.RoundTrip(request)
	if err != nil {
		return nil, err
	}
	if response.StatusCode >= http.StatusInternalServerError {
		_ = response.Body.Close()
		return nil, fmt.Errorf("identity provider status %d", response.StatusCode)
	}
	response.Body = &boundedBody{body: response.Body, remaining: maxProviderResponseBytes}
	return response, nil
}

type boundedBody struct {
	body      io.ReadCloser
	remaining int64
}

func (body *boundedBody) Read(content []byte) (int, error) {
	if body.remaining < 0 {
		return 0, errResponseTooLarge
	}
	if int64(len(content)) > body.remaining+1 {
		content = content[:body.remaining+1]
	}
	count, err := body.body.Read(content)
	body.remaining -= int64(count)
	if body.remaining < 0 {
		return 0, errResponseTooLarge
	}
	return count, err
}

func (body *boundedBody) Close() error {
	return body.body.Close()
}

// keySetOutageKey carries a flag that outageKeySet sets when it could not
// fetch the key set. go-oidc does not keep the cause of a failed
// verification, so the flag tells an outage from a refused token.
type keySetOutageKey struct{}

// keySet is the key set interface of go-oidc.
type keySet interface {
	VerifySignature(ctx context.Context, jwt string) ([]byte, error)
}

type outageKeySet struct {
	inner keySet
}

func (keys outageKeySet) VerifySignature(ctx context.Context, jwt string) ([]byte, error) {
	payload, err := keys.inner.VerifySignature(ctx, jwt)
	if err != nil && keySetFailure(err) {
		if flag, ok := ctx.Value(keySetOutageKey{}).(*bool); ok {
			*flag = true
		}
	}
	return payload, err
}

// keySetFailure reports whether a verification failed because the key set
// could not be fetched, or because the callback ended first.
func keySetFailure(err error) bool {
	if _, ok := errors.AsType[*keySetFetchError](err); ok {
		return true
	}
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)
}

// keySetFetchError is a failed fetch of the key set. It has no text from
// the response, so the body of the provider does not get into the log.
type keySetFetchError struct {
	reason string
}

func (err *keySetFetchError) Error() string {
	return "fetch key set: " + err.reason
}

// keySetClient returns a copy of a client for the key set. Each failure of
// a fetch becomes a keySetFetchError: a transport error, a status other
// than 200, a body that cannot be read, and a body that is not a key set.
// go-oidc keeps the type of a transport error but formats the other
// failures, with the body, into plain text.
func keySetClient(client *http.Client) *http.Client {
	keys := *client
	base := client.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	keys.Transport = keySetTransport{base: base}
	return &keys
}

type keySetTransport struct {
	base http.RoundTripper
}

func (transport keySetTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	response, err := transport.base.RoundTrip(request)
	if err != nil {
		return nil, &keySetFetchError{reason: "request failed"}
	}
	defer func() {
		_ = response.Body.Close()
	}()
	if response.StatusCode != http.StatusOK {
		return nil, &keySetFetchError{reason: fmt.Sprintf("status %d", response.StatusCode)}
	}
	body, err := io.ReadAll(response.Body)
	if err != nil {
		return nil, &keySetFetchError{reason: "read failed"}
	}
	if !keySetShape(body) {
		return nil, &keySetFetchError{reason: "response is not a key set"}
	}
	response.Body = io.NopCloser(bytes.NewReader(body))
	return response, nil
}

// keySetShape reports whether a body is a JSON object with a keys array of
// objects. It does not decode the keys: go-oidc skips a key of a type or a
// curve that go-jose does not support, such as secp256k1 or Ed448, and a
// full decode here would refuse the whole set for that key.
func keySetShape(body []byte) bool {
	var set struct {
		Keys []json.RawMessage `json:"keys"`
	}
	if json.Unmarshal(body, &set) != nil || set.Keys == nil {
		return false
	}
	for _, key := range set.Keys {
		if !bytes.HasPrefix(bytes.TrimSpace(key), []byte("{")) {
			return false
		}
	}
	return true
}
