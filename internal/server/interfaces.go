package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/dotwaffle/beamers/internal/auth"
	"github.com/dotwaffle/beamers/internal/frontend"
)

const (
	defaultRequestTimeout = 10 * time.Second
	uploadRequestTimeout  = 5 * time.Minute
	defaultRequestBytes   = 1 << 20
	maxUploadRequestBytes = (64 << 20) + (1 << 20)
	// maxEncodedCharacterBytes is the most bytes that a client sends for
	// one character of a text field. A four-byte UTF-8 character becomes
	// "%XX%XX%XX%XX" in a URL-encoded form, and a JSON client that escapes
	// it sends the surrogate pair "\uXXXX\uXXXX". Both are 12 bytes.
	maxEncodedCharacterBytes = 12
)

type interfaceKind uint8

const (
	unspecifiedInterface interfaceKind = iota
	crewInterface
	displayInterface
	publicInterface
	probeInterface
)

type interfacePolicy struct {
	logger               *slog.Logger
	listenerAddress      net.Addr
	trustedProxies       []netip.Prefix
	allowInsecureCrew    bool
	allowInsecureDisplay bool
	publicOnly           bool
	demo                 bool
}

type routeContract struct {
	kind               interfaceKind
	timeout            time.Duration
	maxBodyBytes       int64
	persistent         bool
	mutatesOnRead      bool
	browserWarningPage bool
	// plaintextWarning marks an HTML page that takes a credential, a Vote
	// or an upload. It shows a warning when a network peer can read it.
	plaintextWarning bool
	recoveryLimit    int
	// jsonErrors makes every error of the route, also one raised before the
	// handler, use the JSON form {"code", "message"}.
	jsonErrors bool
	// rejectDuringDrain refuses the route with shutdown maintenance while
	// the shutdown drain refuses mutations. The route stays a read.
	rejectDuringDrain bool
}

func crewRoute() routeContract {
	return routeContract{kind: crewInterface}
}

func displayRoute() routeContract {
	return routeContract{kind: displayInterface}
}

func publicRoute() routeContract {
	return routeContract{kind: publicInterface}
}

func browserPageRoute() routeContract {
	return routeContract{kind: publicInterface, browserWarningPage: true}
}

// accountPageRoute is a public browser page for registration, sign-in,
// recovery, Voting or uploads. ADR 0065 keeps these pages available over
// plain HTTP, with a visible warning.
func accountPageRoute() routeContract {
	return routeContract{kind: publicInterface, browserWarningPage: true, plaintextWarning: true}
}

func backstagePageRoute() routeContract {
	return routeContract{kind: crewInterface, browserWarningPage: true}
}

func probeRoute() routeContract {
	return routeContract{kind: probeInterface}
}

type routeMux struct {
	mux       *http.ServeMux
	handler   http.Handler
	contracts map[string]routeContract
}

func newRouteMux() *routeMux {
	mux := http.NewServeMux()
	return &routeMux{
		mux:       mux,
		handler:   mux,
		contracts: make(map[string]routeContract),
	}
}

func (routes *routeMux) Handle(
	pattern string,
	contract routeContract,
	handler http.Handler,
) {
	routes.register(pattern, contract)
	routes.mux.Handle(pattern, handler)
}

func (routes *routeMux) HandleFunc(
	pattern string,
	contract routeContract,
	handler http.HandlerFunc,
) {
	routes.register(pattern, contract)
	routes.mux.HandleFunc(pattern, handler)
}

func (routes *routeMux) register(pattern string, contract routeContract) {
	if pattern == "" || contract.timeout < 0 || contract.maxBodyBytes < 0 ||
		contract.persistent && contract.timeout != 0 ||
		contract.recoveryLimit < 0 ||
		contract.kind <= unspecifiedInterface || contract.kind > probeInterface {
		panic("invalid route contract")
	}
	if _, exists := routes.contracts[pattern]; exists {
		panic("duplicate route contract")
	}
	routes.contracts[pattern] = contract
}

func (routes *routeMux) ServeHTTP(response http.ResponseWriter, request *http.Request) {
	routes.handler.ServeHTTP(response, request)
}

// pattern returns the registered pattern that serves the request, or an
// empty string when no route matches.
func (routes *routeMux) pattern(request *http.Request) string {
	_, pattern := routes.mux.Handler(request)
	if _, ok := routes.contracts[pattern]; !ok {
		return ""
	}
	return pattern
}

func (routes *routeMux) contract(request *http.Request) (routeContract, bool) {
	_, pattern := routes.mux.Handler(request)
	contract, ok := routes.contracts[pattern]
	return contract, ok
}

type interfaceRequestContextKey struct{}

type interfaceRequest struct {
	kind   interfaceKind
	secure bool
	// crewTransport is true when ADR 0030 permits Crew access over the
	// transport of this request. Only such a request starts a Crew session.
	crewTransport  bool
	clientAddress  string
	allowPlaintext bool
	publicOnly     bool
	trustedPeer    bool
}

type routeHandler interface {
	http.Handler
	contract(*http.Request) (routeContract, bool)
}

func protectInterfaces(
	next routeHandler,
	policy interfacePolicy,
) http.Handler {
	recoveryLimiter := newAuthFailureLimiter(time.Now, policy.logger)
	return http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		peer := remoteAddress(request.RemoteAddr)
		trustedPeer := addressInPrefixes(peer, policy.trustedProxies)
		secure := request.TLS != nil
		clientAddress := peer.String()
		if !peer.IsValid() {
			clientAddress = request.RemoteAddr
		}
		if trustedPeer {
			secure = forwardedSchemeIsHTTPS(request.Header.Values("X-Forwarded-Proto"))
			clientAddress = forwardedClientAddress(request.Header.Values("X-Forwarded-For"), peer, policy.trustedProxies)
		}
		setBrowserProtectionHeaders(response, secure)

		contract, found := next.contract(request)
		if !found {
			switch {
			case prefersJSON(request):
				countJSONRefusal(next, request, jsonCodeNotFound)
				writeJSONNotFound(response, request)
			case unmatchedBrowserRequest(request):
				serveBrowserRecovery(response, request, http.StatusNotFound)
			default:
				http.NotFound(response, request)
			}
			return
		}
		if contract.jsonErrors {
			// The server mints the ID before the first refusal, so each
			// error of a JSON route carries it. An inbound ID is ignored.
			request = withRequestID(request, rand.Text())
			response.Header().Set(requestIDHeader, requestIDFrom(request))
		}
		kind := contract.kind
		if policy.publicOnly && kind != publicInterface {
			switch {
			case contract.jsonErrors:
				countJSONRefusal(next, request, jsonCodeNotFound)
				writeJSONNotFound(response, request)
			case contract.browserWarningPage && acceptsHTML(request):
				serveBrowserRecovery(response, request, http.StatusNotFound)
			default:
				http.NotFound(response, request)
			}
			return
		}

		allowPlaintext := listenerIsLoopback(policy.listenerAddress) ||
			kind == publicInterface ||
			kind == probeInterface ||
			kind == crewInterface && policy.allowInsecureCrew ||
			kind == displayInterface && policy.allowInsecureDisplay
		if !secure && !allowPlaintext {
			if contract.jsonErrors {
				countJSONRefusal(next, request, jsonCodeForStatus(http.StatusForbidden))
			}
			serveRouteError(
				response,
				request,
				contract,
				http.StatusForbidden,
				"secure transport required",
			)
			return
		}

		warnings := insecureWarnings(kind, policy)
		details := interfaceRequest{
			kind: kind, secure: secure, clientAddress: clientAddress,
			crewTransport: secure || listenerIsLoopback(policy.listenerAddress) ||
				policy.allowInsecureCrew && !policy.publicOnly,
			allowPlaintext: allowPlaintext, publicOnly: policy.publicOnly,
			trustedPeer: trustedPeer,
		}
		requestContext := context.WithValue(
			request.Context(),
			interfaceRequestContextKey{},
			details,
		)
		if kind == crewInterface {
			// A Crew route accepts only a Crew session (ADR 0065).
			requestContext = auth.RequireCrewSession(requestContext)
		}
		cancel := func() {}
		if timeout := contract.requestTimeout(); timeout > 0 {
			requestContext, cancel = context.WithTimeout(requestContext, timeout)
		}
		defer cancel()
		request = request.WithContext(requestContext)
		if deadline, ok := requestContext.Deadline(); ok {
			controller := http.NewResponseController(response)
			if err := controller.SetReadDeadline(deadline); err != nil &&
				!errors.Is(err, http.ErrNotSupported) {
				serveRouteError(
					response,
					request,
					contract,
					http.StatusInternalServerError,
					"request deadline unavailable",
				)
				return
			}
			if err := controller.SetWriteDeadline(deadline); err != nil &&
				!errors.Is(err, http.ErrNotSupported) {
				serveRouteError(
					response,
					request,
					contract,
					http.StatusInternalServerError,
					"request deadline unavailable",
				)
				return
			}
			defer func() {
				// A later request on this keep-alive connection owns its deadline.
				_ = controller.SetReadDeadline(time.Time{})
				_ = controller.SetWriteDeadline(time.Time{})
			}()
		}
		if warnings != "" {
			response.Header().Set("Warning", `299 Beamers "`+warnings+`"`)
			response.Header().Set("X-Beamers-Insecure-Mode", warnings)
		}
		var recoveryResponse *statusResponse
		if key, limited := recoveryLimitKey(request, contract); limited &&
			request.Method == http.MethodPost &&
			sameOrigin(request) {
			if retryAfter, blocked := recoveryLimiter.reserve(key); blocked {
				writeAuthRateLimit(response, retryAfter)
				return
			}
			recoveryResponse = &statusResponse{
				ResponseWriter: response,
				status:         http.StatusOK,
			}
			response = recoveryResponse
			defer func() {
				if recoveryResponse.status != http.StatusUnauthorized &&
					recoveryResponse.status != http.StatusForbidden {
					recoveryLimiter.release(key)
				}
			}()
		}
		request.Body = http.MaxBytesReader(response, request.Body, contract.requestBodyLimit())
		// The plain HTTP warning goes only into an HTML page. Streams,
		// downloads and JSON responses carry no warning (ADR 0065).
		pageWarnings := warnings
		if contract.plaintextWarning && !contract.persistent && !policy.demo &&
			!secure && !requestFromThisHost(request, peer, trustedPeer) {
			pageWarnings = joinWarnings(pageWarnings, plaintextPageWarning)
		}
		var warningResponse *crewWarningResponse
		if pageWarnings != "" && contract.browserWarningPage {
			warningResponse = &crewWarningResponse{
				ResponseWriter: response,
				status:         http.StatusOK,
			}
			response = warningResponse
		}
		// The recovery page is inside the warning wrapper, so an error page
		// also carries the warning.
		if contract.browserWarningPage && !contract.persistent && acceptsHTML(request) {
			serveWithBrowserRecovery(next, response, request)
		} else {
			next.ServeHTTP(response, request)
		}
		// Not deferred: a handler that panics sends no buffered page.
		if warningResponse != nil {
			warningResponse.flush(pageWarnings)
		}
	})
}

func serveRouteError(
	response http.ResponseWriter,
	request *http.Request,
	contract routeContract,
	status int,
	message string,
) {
	if contract.jsonErrors {
		writeJSONError(response, status, jsonError{
			Code: jsonCodeForStatus(status), Message: message,
			RequestID: requestIDFrom(request),
		})
		return
	}
	if contract.browserWarningPage && acceptsHTML(request) && browserRecoveryStatus(status) {
		serveBrowserRecovery(response, request, status)
		return
	}
	http.Error(response, message, status)
}

func unmatchedBrowserRequest(request *http.Request) bool {
	if !acceptsHTML(request) {
		return false
	}
	if strings.HasPrefix(request.URL.Path, "/results/") &&
		(strings.HasSuffix(request.URL.Path, ".json") ||
			strings.HasSuffix(request.URL.Path, ".txt")) {
		return false
	}
	for _, prefix := range []string{
		"/admin/",
		"/api/",
		"/assets/",
		"/auth/",
		"/beamers.",
		"/crew/",
		"/diagnostics",
		"/display",
		"/livez",
		"/public/",
		"/readyz",
		"/schedule/events",
		"/upload/",
	} {
		if strings.HasPrefix(request.URL.Path, prefix) {
			return false
		}
	}
	return true
}

func acceptsHTML(request *http.Request) bool {
	for _, value := range request.Header.Values("Accept") {
		for item := range strings.SplitSeq(value, ",") {
			mediaType, parameters, err := mime.ParseMediaType(strings.TrimSpace(item))
			if err != nil || mediaType != "text/html" {
				continue
			}
			quality := 1.0
			if value := parameters["q"]; value != "" {
				quality, err = strconv.ParseFloat(value, 64)
			}
			if err == nil && quality > 0 {
				return true
			}
		}
	}
	return false
}

type browserRecoveryResponse struct {
	http.ResponseWriter
	request     *http.Request
	status      int
	wroteHeader bool
	recovering  bool
}

// Unwrap exposes the wrapped writer so http.NewResponseController still finds
// flushing and deadline support beneath the recovery page wrapper.
func (response *browserRecoveryResponse) Unwrap() http.ResponseWriter {
	return response.ResponseWriter
}

func (response *browserRecoveryResponse) WriteHeader(status int) {
	if response.wroteHeader {
		return
	}
	response.status = status
	response.wroteHeader = true
	response.recovering = browserRecoveryStatus(status)
	if !response.recovering {
		response.ResponseWriter.WriteHeader(status)
	}
}

func (response *browserRecoveryResponse) Write(content []byte) (int, error) {
	if !response.wroteHeader {
		response.WriteHeader(http.StatusOK)
	}
	if response.recovering {
		return len(content), nil
	}
	return response.ResponseWriter.Write(content)
}

func (response *browserRecoveryResponse) flush() {
	if response.recovering {
		serveBrowserRecovery(response.ResponseWriter, response.request, response.status)
	}
}

// serveWithBrowserRecovery replaces a refused or failed browser page with
// the recovery page.
func serveWithBrowserRecovery(next http.Handler, response http.ResponseWriter, request *http.Request) {
	recoveryResponse := &browserRecoveryResponse{ResponseWriter: response, request: request}
	defer recoveryResponse.flush()
	next.ServeHTTP(recoveryResponse, request)
}

func browserRecoveryStatus(status int) bool {
	return status == http.StatusForbidden ||
		status == http.StatusNotFound ||
		status == http.StatusInternalServerError
}

func serveBrowserRecovery(
	response http.ResponseWriter,
	request *http.Request,
	status int,
) {
	title, message := browserRecoveryCopy(status)
	var content bytes.Buffer
	if err := frontend.RecoveryPage(title, message).Render(request.Context(), &content); err != nil {
		http.Error(response, http.StatusText(status), status)
		return
	}
	response.Header().Del("Content-Length")
	response.Header().Set("Cache-Control", "no-store")
	response.Header().Set("Content-Type", "text/html; charset=utf-8")
	response.WriteHeader(status)
	if request.Method != http.MethodHead {
		_, _ = response.Write(content.Bytes())
	}
}

func browserRecoveryCopy(status int) (string, string) {
	switch status {
	case http.StatusForbidden:
		return "Access denied", "You do not have access to this page."
	case http.StatusNotFound:
		return "Page not found", "The page could not be found."
	default:
		return "Something went wrong", "Beamers could not load this page."
	}
}

type statusResponse struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

// Unwrap exposes the wrapped writer so http.NewResponseController still finds
// flushing and deadline support beneath the status recorder.
func (response *statusResponse) Unwrap() http.ResponseWriter {
	return response.ResponseWriter
}

func (response *statusResponse) WriteHeader(status int) {
	if response.wroteHeader {
		return
	}
	response.status = status
	response.wroteHeader = true
	response.ResponseWriter.WriteHeader(status)
}

func (response *statusResponse) Write(content []byte) (int, error) {
	if !response.wroteHeader {
		response.WriteHeader(http.StatusOK)
	}
	return response.ResponseWriter.Write(content)
}

type crewWarningResponse struct {
	http.ResponseWriter
	body        bytes.Buffer
	status      int
	wroteHeader bool
}

// Unwrap exposes the wrapped writer so http.NewResponseController still finds
// flushing and deadline support beneath the warning page wrapper.
func (response *crewWarningResponse) Unwrap() http.ResponseWriter {
	return response.ResponseWriter
}

func (response *crewWarningResponse) WriteHeader(status int) {
	if response.wroteHeader {
		return
	}
	response.status = status
	response.wroteHeader = true
}

func (response *crewWarningResponse) Write(content []byte) (int, error) {
	response.wroteHeader = true
	return response.body.Write(content)
}

func (response *crewWarningResponse) flush(warnings string) {
	content := response.body.Bytes()
	if strings.HasPrefix(response.Header().Get("Content-Type"), "text/html") {
		if bodyStart := bytes.Index(content, []byte("<body")); bodyStart >= 0 {
			if tagEnd := bytes.IndexByte(content[bodyStart:], '>'); tagEnd >= 0 {
				insertAt := bodyStart + tagEnd + 1
				banner := []byte(`<aside role="alert" style="padding:1rem;color:#fff;` +
					`background:#8b0000;font:700 1rem/1.4 system-ui">` +
					`Security warning: ` + warnings +
					`; network peers may observe credentials, sessions, or Display content.` +
					`</aside>`)
				content = append(content[:insertAt], append(banner, content[insertAt:]...)...)
				response.Header().Del("Content-Length")
			}
		}
	}
	response.ResponseWriter.WriteHeader(response.status)
	_, _ = response.ResponseWriter.Write(content)
}

func recoveryLimitKey(
	request *http.Request,
	contract routeContract,
) (authFailureKey, bool) {
	if contract.recoveryLimit == 0 {
		return authFailureKey{}, false
	}
	return authFailureKey{
		value: "recovery|" + request.URL.Path + "|" + requestClientAddress(request),
		limit: contract.recoveryLimit,
	}, true
}

// plaintextPageWarning is the warning for an Account page over plain HTTP.
const plaintextPageWarning = "this page uses plain HTTP"

func joinWarnings(warnings, warning string) string {
	if warnings == "" {
		return warning
	}
	return warnings + "; " + warning
}

// requestFromThisHost reports whether a process on this host sent the
// request directly, so no network peer can read it. See requestIsLocal.
func requestFromThisHost(request *http.Request, peer netip.Addr, trustedPeer bool) bool {
	if !peer.IsValid() || !peer.IsLoopback() || trustedPeer {
		return false
	}
	for _, name := range forwardingHeaders {
		if len(request.Header.Values(name)) != 0 {
			return false
		}
	}
	return true
}

func insecureWarnings(kind interfaceKind, policy interfacePolicy) string {
	var warnings []string
	if policy.demo {
		warnings = append(warnings, "demo mode uses plaintext transport and shared credentials")
	}
	if policy.allowInsecureCrew && kind == crewInterface {
		warnings = append(warnings, "insecure Crew mode enabled")
	}
	if policy.allowInsecureDisplay && (kind == displayInterface || kind == crewInterface) {
		warnings = append(warnings, "insecure Display mode enabled")
	}
	return strings.Join(warnings, "; ")
}

func setBrowserProtectionHeaders(response http.ResponseWriter, secure bool) {
	response.Header().Set(
		"Content-Security-Policy",
		"default-src 'self'; base-uri 'none'; connect-src 'self'; "+
			"font-src 'self'; form-action 'self'; frame-ancestors 'none'; "+
			"img-src 'self' data:; object-src 'none'; script-src 'self'; "+
			"style-src 'self' 'unsafe-inline'",
	)
	response.Header().Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
	response.Header().Set("Referrer-Policy", "same-origin")
	response.Header().Set("X-Content-Type-Options", "nosniff")
	response.Header().Set("X-Frame-Options", "DENY")
	if secure {
		response.Header().Set("Strict-Transport-Security", "max-age=31536000")
	}
}

func (contract routeContract) requestBodyLimit() int64 {
	if contract.maxBodyBytes > 0 {
		return contract.maxBodyBytes
	}
	return defaultRequestBytes
}

func (contract routeContract) requestTimeout() time.Duration {
	switch {
	case contract.persistent:
		return 0
	case contract.timeout > 0:
		return contract.timeout
	}
	return defaultRequestTimeout
}

func requestIsSecure(request *http.Request) bool {
	if details, ok := request.Context().Value(interfaceRequestContextKey{}).(interfaceRequest); ok {
		return details.secure
	}
	return request.TLS != nil
}

// requestSessionPurpose returns the purpose of a session that starts with
// this request. A request without interface details starts a public session.
func requestSessionPurpose(request *http.Request) auth.SessionPurpose {
	details, ok := request.Context().Value(interfaceRequestContextKey{}).(interfaceRequest)
	if ok && details.crewTransport {
		return auth.CrewSession
	}
	return auth.PublicSession
}

// sessionCookie returns the cookie that carries the session of the request.
// A Crew route reads only the Crew cookie. Other routes prefer the Crew
// cookie, because a Crew session also has the authority of an attendee.
func sessionCookie(request *http.Request) (*http.Cookie, error) {
	cookie, err := request.Cookie(sessionCookieName)
	if err == nil {
		return cookie, nil
	}
	details, ok := request.Context().Value(interfaceRequestContextKey{}).(interfaceRequest)
	if ok && details.kind == crewInterface {
		return nil, err
	}
	return request.Cookie(publicSessionCookieName)
}

// sessionTokens returns each session token that the request carries.
func sessionTokens(request *http.Request) []string {
	// The standard cookie parser returns no cookie at all for a request with
	// very many cookies, and a sign-out would then revoke nothing. Read the
	// header here, so each session cookie counts, also two of one name.
	var tokens []string
	for _, header := range request.Header.Values("Cookie") {
		for pair := range strings.SplitSeq(header, ";") {
			// The standard parser trims the name, so a name with a space
			// before "=" authenticates. Trim it here too.
			name, value, found := strings.Cut(pair, "=")
			name = strings.TrimSpace(name)
			if found && (name == sessionCookieName || name == publicSessionCookieName) {
				tokens = append(tokens, strings.Trim(strings.TrimSpace(value), `"`))
			}
		}
	}
	return tokens
}

func requestPlaintextAllowed(request *http.Request) bool {
	details, ok := request.Context().Value(interfaceRequestContextKey{}).(interfaceRequest)
	return ok && details.allowPlaintext
}

// forwardingHeaders are the headers that a reverse proxy adds to a request.
var forwardingHeaders = []string{
	"Forwarded", "Via", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto", "X-Real-Ip",
}

// requestIsLocal reports whether a process on this host sent the request
// directly. A loopback listener alone does not prove that, because a reverse
// proxy on the same host connects from a loopback address for a remote client.
// The peer must be a loopback address that is not a trusted proxy, and the
// request must carry no forwarding header. A proxy that is not configured as
// trusted and adds no such header cannot be told apart from a local client.
func requestIsLocal(request *http.Request) bool {
	details, _ := request.Context().Value(interfaceRequestContextKey{}).(interfaceRequest)
	return requestFromThisHost(request, remoteAddress(request.RemoteAddr), details.trustedPeer)
}

func requestClientAddress(request *http.Request) string {
	if details, ok := request.Context().Value(interfaceRequestContextKey{}).(interfaceRequest); ok &&
		details.clientAddress != "" {
		return details.clientAddress
	}
	return authClientAddressFromRemote(request.RemoteAddr)
}

// forwardedSchemeIsHTTPS reports whether a trusted proxy forwarded HTTPS. A
// request with more than one scheme, in one header line or in several, is
// not HTTPS: the proxy kept a value that the client supplied.
func forwardedSchemeIsHTTPS(values []string) bool {
	return len(values) == 1 && strings.EqualFold(strings.TrimSpace(values[0]), "https")
}

func forwardedClientAddress(values []string, peer netip.Addr, trusted []netip.Prefix) string {
	addresses := make([]netip.Addr, 0, len(values)+1)
	for _, value := range values {
		for part := range strings.SplitSeq(value, ",") {
			address, err := netip.ParseAddr(strings.TrimSpace(part))
			if err != nil {
				return peer.String()
			}
			addresses = append(addresses, address.Unmap())
		}
	}
	addresses = append(addresses, peer)
	for _, address := range slices.Backward(addresses) {
		if !addressInPrefixes(address, trusted) {
			return address.String()
		}
	}
	if len(addresses) > 0 {
		return addresses[0].String()
	}
	return peer.String()
}

func remoteAddress(value string) netip.Addr {
	host, _, err := net.SplitHostPort(value)
	if err == nil {
		value = host
	}
	address, err := netip.ParseAddr(value)
	if err != nil {
		return netip.Addr{}
	}
	return address.Unmap()
}

func addressInPrefixes(address netip.Addr, prefixes []netip.Prefix) bool {
	if !address.IsValid() {
		return false
	}
	for _, prefix := range prefixes {
		if prefix.Contains(address) {
			return true
		}
	}
	return false
}
