package server

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/dotwaffle/beamers/internal/displays"
	"github.com/dotwaffle/beamers/internal/displaystream"
)

type displayFrameTest struct {
	application *application
	stream      *displaystream.Hub
	credentials map[string]string
	displayIDs  map[string]int
}

func newDisplayFrameTest(t *testing.T, listener net.Addr) *displayFrameTest {
	t.Helper()
	app, sessionToken, installation, stream := newDiagnosticsTestApplication(t, listener)
	actor, err := installation.Authentication().Sessions().Authenticate(t.Context(), sessionToken)
	if err != nil {
		t.Fatalf("authenticate Administrator: %v", err)
	}
	test := &displayFrameTest{
		application: app, stream: stream,
		credentials: map[string]string{}, displayIDs: map[string]int{},
	}
	for _, name := range []string{"left", "right"} {
		enrollment, enrollErr := installation.Displays().EnrollmentForBrowser(t.Context(), "", "")
		if enrollErr != nil {
			t.Fatalf("issue %s Display Enrollment: %v", name, enrollErr)
		}
		claimed, claimErr := installation.Displays().ClaimEnrollment(t.Context(), actor, displays.ClaimInput{
			Code: enrollment.Code, Name: name, CommandID: "claim-" + name,
		})
		if claimErr != nil {
			t.Fatalf("claim %s Display: %v", name, claimErr)
		}
		test.credentials[name], test.displayIDs[name] = enrollment.Credential, claimed.ID
	}
	return test
}

func loopbackListener() net.Addr {
	return &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 8080}
}

func (test *displayFrameTest) get(t *testing.T, path, credential string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, http.NoBody)
	if credential != "" {
		request.AddCookie(&http.Cookie{Name: displayCookieName, Value: credential})
	}
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	response := httptest.NewRecorder()
	test.application.ServeHTTP(response, request)
	return response
}

func (test *displayFrameTest) frame(t *testing.T, name string) displayFrameResponse {
	t.Helper()
	response := test.get(t, "/display/frame", test.credentials[name], nil)
	if response.Code != http.StatusOK {
		t.Fatalf("%s frame status = %d, code %q", name, response.Code, jsonCode(t, response))
	}
	var body displayFrameResponse
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode %s frame: %v", name, err)
	}
	return body
}

func (test *displayFrameTest) acknowledge(
	t *testing.T,
	credential, body string,
	headers map[string]string,
) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/display/acknowledgment", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Sec-Fetch-Site", "same-origin")
	for name, value := range headers {
		if value == "" {
			request.Header.Del(name)
			continue
		}
		request.Header.Set(name, value)
	}
	if credential != "" {
		request.AddCookie(&http.Cookie{Name: displayCookieName, Value: credential})
	}
	response := httptest.NewRecorder()
	test.application.ServeHTTP(response, request)
	return response
}

func acknowledgmentBody(t *testing.T, proof string, unstable bool) string {
	t.Helper()
	encoded, err := json.Marshal(displayAcknowledgmentRequest{
		AcknowledgmentProof: proof, ClockOffsetMilliseconds: 5,
		ClockUncertaintyMilliseconds: 20, RendererUnstable: unstable,
	})
	if err != nil {
		t.Fatalf("encode acknowledgment: %v", err)
	}
	return string(encoded)
}

// jsonCode returns the code of a JSON error response. It never returns the
// body, so a failure message holds no frame or proof.
func jsonCode(t *testing.T, response *httptest.ResponseRecorder) string {
	t.Helper()
	if response.Header().Get("Content-Type") != "application/json" {
		return "not JSON"
	}
	var body struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		return "undecodable"
	}
	return body.Code
}

func TestDisplayFrameServesTheFrameOfItsOwnDisplay(t *testing.T) {
	t.Parallel()
	test := newDisplayFrameTest(t, loopbackListener())
	response := test.get(t, "/display/frame", test.credentials["left"], nil)
	if response.Code != http.StatusOK {
		t.Fatalf("frame status = %d", response.Code)
	}
	for header, want := range map[string]string{
		"Cache-Control":              "no-store",
		"Content-Type":               "application/json",
		"X-Beamers-Display-Asset":    displays.AssetVersion(),
		"X-Beamers-Display-Protocol": "beamers.display.v1",
		"X-Beamers-Display-Markup":   displays.MarkupContractVersion,
	} {
		if got := response.Header().Get(header); got != want {
			t.Errorf("frame header %s = %q, want %q", header, got, want)
		}
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(response.Body.Bytes(), &fields); err != nil {
		t.Fatalf("decode frame: %v", err)
	}
	for _, name := range []string{
		"protocol_version", "asset_version", "markup_version", "frame", "stream_id",
		"stream_position", "server_time", "main", "overlays", "acknowledgment_proof",
	} {
		if _, ok := fields[name]; !ok {
			t.Errorf("frame has no %s", name)
		}
	}
	// An unassigned Display shows Standby, which has no boundary.
	if _, ok := fields["next_refresh_at"]; ok {
		t.Error("Standby frame names a next refresh")
	}
	left := test.frame(t, "left")
	right := test.frame(t, "right")
	if left.Frame.StreamID != test.stream.Cursor().StreamID || right.Frame.Sequence <= left.Frame.Sequence {
		t.Fatalf("frame identities left %d, right %d are not ordered on the process stream",
			left.Frame.Sequence, right.Frame.Sequence)
	}
	if _, err := time.Parse(displayFrameTimeLayout, left.ServerTime); err != nil {
		t.Fatalf("server time %q: %v", left.ServerTime, err)
	}
	for name, frame := range map[string]displayFrameResponse{"left": left, "right": right} {
		state, err := test.stream.VerifyAcknowledgmentProof(frame.AcknowledgmentProof)
		if err != nil || state.DisplayID != int64(test.displayIDs[name]) || state.FrameDigest != frame.Frame.Digest ||
			state.ProtocolVersion != frame.ProtocolVersion || state.AssetVersion != displays.AssetVersion() {
			t.Fatalf("%s proof does not name its own Display and frame", name)
		}
		if !strings.HasPrefix(frame.Main, "<main") || !strings.Contains(frame.Main, `data-display-id="`) {
			t.Fatalf("%s frame main is not a main element", name)
		}
	}

	// The proof of the left Display is refused for the right Display.
	refused := test.acknowledge(t, test.credentials["right"], acknowledgmentBody(t, left.AcknowledgmentProof, false), nil)
	if refused.Code != http.StatusBadRequest || jsonCode(t, refused) != codeInvalidAcknowledgment {
		t.Fatalf("proof of another Display = %d %q", refused.Code, jsonCode(t, refused))
	}
	accepted := test.acknowledge(t, test.credentials["left"], acknowledgmentBody(t, left.AcknowledgmentProof, false), nil)
	if accepted.Code != http.StatusNoContent {
		t.Fatalf("own proof = %d %q", accepted.Code, jsonCode(t, accepted))
	}
	for _, unstable := range []bool{false, true} {
		retry := test.acknowledge(t, test.credentials["left"], acknowledgmentBody(t, left.AcknowledgmentProof, unstable), nil)
		if retry.Code != http.StatusNoContent {
			t.Fatalf("retry of own proof, unstable %t = %d %q", unstable, retry.Code, jsonCode(t, retry))
		}
	}
}

func TestDisplayAcknowledgmentRefusesStaleAndForgedProofs(t *testing.T) {
	t.Parallel()
	test := newDisplayFrameTest(t, loopbackListener())
	older := test.frame(t, "left")
	newer := test.frame(t, "left")
	if response := test.acknowledge(t, test.credentials["left"], acknowledgmentBody(t, newer.AcknowledgmentProof, false), nil); response.Code != http.StatusNoContent {
		t.Fatalf("newer frame = %d %q", response.Code, jsonCode(t, response))
	}
	if response := test.acknowledge(t, test.credentials["left"], acknowledgmentBody(t, older.AcknowledgmentProof, false), nil); response.Code != http.StatusConflict || jsonCode(t, response) != codeStaleFrame {
		t.Fatalf("older frame = %d %q, want 409 stale_frame", response.Code, jsonCode(t, response))
	}

	forged := []byte(newer.AcknowledgmentProof)
	forged[len(forged)-2] ^= 1
	other, err := displaystream.New("other", 1)
	if err != nil {
		t.Fatalf("create other hub: %v", err)
	}
	otherProcess := other.AcknowledgmentProof(displaystream.ProofState{DisplayID: int64(test.displayIDs["left"])})
	before := test.frame(t, "left")
	test.stream.RotateProofEpoch()
	for name, proof := range map[string]string{
		"forged MAC":      string(forged),
		"other process":   otherProcess,
		"before rotation": before.AcknowledgmentProof,
	} {
		response := test.acknowledge(t, test.credentials["left"], acknowledgmentBody(t, proof, false), nil)
		if response.Code != http.StatusBadRequest || jsonCode(t, response) != codeInvalidAcknowledgment {
			t.Errorf("%s = %d %q, want 400 invalid_acknowledgment", name, response.Code, jsonCode(t, response))
		}
	}
}

func TestDisplayFrameRoutesRefuseUnknownCredentialsWithoutState(t *testing.T) {
	t.Parallel()
	test := newDisplayFrameTest(t, loopbackListener())
	unknown := strings.Repeat("A", 43)
	for _, credential := range []string{"", unknown} {
		response := test.get(t, "/display/frame", credential, nil)
		if response.Code != http.StatusUnauthorized || jsonCode(t, response) != codeDisplayAuthentication {
			t.Fatalf("frame with credential length %d = %d %q", len(credential), response.Code, jsonCode(t, response))
		}
	}
	proof := test.frame(t, "left").AcknowledgmentProof
	response := test.acknowledge(t, unknown, acknowledgmentBody(t, proof, false), nil)
	if response.Code != http.StatusUnauthorized || jsonCode(t, response) != codeDisplayAuthentication {
		t.Fatalf("acknowledgment with an unknown credential = %d %q", response.Code, jsonCode(t, response))
	}
	// The credential is checked before the proof.
	forged := test.acknowledge(t, unknown, acknowledgmentBody(t, "v1.forged.proof", false), nil)
	if forged.Code != http.StatusUnauthorized || jsonCode(t, forged) != codeDisplayAuthentication {
		t.Fatalf("unknown credential with a forged proof = %d %q, want 401", forged.Code, jsonCode(t, forged))
	}
	if count := test.stream.AcknowledgmentRecordCount(); count != 0 {
		t.Fatalf("unknown credential created %d ledger records", count)
	}
}

func TestDisplayAcknowledgmentRefusesBadRequestsInJSON(t *testing.T) {
	t.Parallel()
	test := newDisplayFrameTest(t, loopbackListener())
	credential := test.credentials["left"]
	proof := test.frame(t, "left").AcknowledgmentProof
	valid := acknowledgmentBody(t, proof, false)
	cases := []struct {
		name    string
		body    string
		headers map[string]string
		status  int
		code    string
	}{
		{name: "unknown field", body: `{"acknowledgment_proof":"` + proof + `","extra":1}`, status: http.StatusBadRequest, code: codeInvalidAcknowledgment},
		{name: "trailing data", body: valid + `{}`, status: http.StatusBadRequest, code: codeInvalidAcknowledgment},
		{name: "missing proof", body: `{}`, status: http.StatusBadRequest, code: codeInvalidAcknowledgment},
		{name: "oversized", body: `{"acknowledgment_proof":"` + strings.Repeat("A", displayAcknowledgmentBodyBytes) + `"}`, status: http.StatusBadRequest, code: codeInvalidAcknowledgment},
		{name: "not JSON", body: valid, headers: map[string]string{"Content-Type": "text/plain"}, status: http.StatusBadRequest, code: codeInvalidAcknowledgment},
		{name: "cross site", body: valid, headers: map[string]string{"Sec-Fetch-Site": "cross-site"}, status: http.StatusForbidden, code: codeCrossOriginRequest},
		{name: "same site", body: valid, headers: map[string]string{"Sec-Fetch-Site": "same-site"}, status: http.StatusForbidden, code: codeCrossOriginRequest},
		{name: "no origin evidence", body: valid, headers: map[string]string{"Sec-Fetch-Site": ""}, status: http.StatusForbidden, code: codeCrossOriginRequest},
		{name: "other origin", body: valid, headers: map[string]string{"Sec-Fetch-Site": "", "Origin": "http://elsewhere.test"}, status: http.StatusForbidden, code: codeCrossOriginRequest},
		{name: "same origin header", body: valid, headers: map[string]string{"Sec-Fetch-Site": "", "Origin": "http://example.com"}, status: http.StatusNoContent},
	}
	for _, testCase := range cases {
		response := test.acknowledge(t, credential, testCase.body, testCase.headers)
		if response.Code != testCase.status {
			t.Errorf("%s status = %d, want %d", testCase.name, response.Code, testCase.status)
			continue
		}
		if testCase.code != "" && jsonCode(t, response) != testCase.code {
			t.Errorf("%s code = %q, want %q", testCase.name, jsonCode(t, response), testCase.code)
		}
	}
	method := test.get(t, "/display/acknowledgment", credential, nil)
	if method.Code != http.StatusMethodNotAllowed || jsonCode(t, method) != codeMethodNotAllowed {
		t.Fatalf("GET acknowledgment = %d %q", method.Code, jsonCode(t, method))
	}
}

// TestDisplayFrameRoutesAnswerEarlyErrorsInJSON covers an error that the
// interface protection raises before the handler runs.
func TestDisplayFrameRoutesAnswerEarlyErrorsInJSON(t *testing.T) {
	t.Parallel()
	reached := false
	handler := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true })
	protected := protectInterfaces(testRouteMux(handler, map[string]routeContract{
		"/display/frame": {kind: displayInterface, jsonErrors: true},
		"/display":       {kind: displayInterface, browserWarningPage: true},
	}), interfacePolicy{
		logger:          slog.New(slog.DiscardHandler),
		listenerAddress: &net.TCPAddr{IP: net.ParseIP("192.0.2.10"), Port: 8080},
	})
	serve := func(path string) *httptest.ResponseRecorder {
		request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, http.NoBody)
		request.Header.Set("Accept", "text/plain")
		response := httptest.NewRecorder()
		protected.ServeHTTP(response, request)
		return response
	}
	frame := serve("/display/frame")
	if frame.Code != http.StatusForbidden || jsonCode(t, frame) != jsonCodePermissionDenied {
		t.Fatalf("plain HTTP frame = %d %q, want 403 permission_denied", frame.Code, jsonCode(t, frame))
	}
	page := serve("/display")
	if page.Code != http.StatusForbidden || page.Header().Get("Content-Type") == "application/json" {
		t.Fatalf("plain HTTP entry document = %d %q, want the plain text error",
			page.Code, page.Header().Get("Content-Type"))
	}
	if reached {
		t.Fatal("a plain HTTP request reached the handler")
	}
}

func TestDisplayPreflightIsReadOnly(t *testing.T) {
	t.Parallel()
	test := newDisplayFrameTest(t, loopbackListener())
	database, err := sql.Open("sqlite", filepath.Join(test.application.config.DataDir, "beamers.db"))
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	enrollments := func() int {
		t.Helper()
		var count int
		if err := database.QueryRowContext(t.Context(), "SELECT count(*) FROM display_enrollments").Scan(&count); err != nil {
			t.Fatalf("count Enrollments: %v", err)
		}
		return count
	}
	before := enrollments()
	preflight := test.get(t, "/display", strings.Repeat("A", 43), map[string]string{
		displayPreflightHeader: "1", "Accept": "text/html",
	})
	if preflight.Code != http.StatusUnauthorized || len(preflight.Result().Cookies()) != 0 {
		t.Fatalf("preflight with an unknown credential = %d with %d cookies", preflight.Code, len(preflight.Result().Cookies()))
	}
	if after := enrollments(); after != before {
		t.Fatalf("preflight stored %d Enrollments", after-before)
	}
	known := test.get(t, "/display", test.credentials["left"], map[string]string{displayPreflightHeader: "1"})
	if known.Code != http.StatusOK || known.Header().Get(displayMarkupHeader) != displays.MarkupContractVersion {
		t.Fatalf("preflight with a known credential = %d, markup %q", known.Code, known.Header().Get(displayMarkupHeader))
	}
	// Without the header, an unknown credential still enters Enrollment.
	page := test.get(t, "/display", strings.Repeat("A", 43), map[string]string{"Accept": "text/html"})
	if page.Code != http.StatusOK || len(page.Result().Cookies()) == 0 || enrollments() != before+1 {
		t.Fatalf("Enrollment page = %d with %d cookies", page.Code, len(page.Result().Cookies()))
	}
}

// TestRestoreRotatesTheAcknowledgmentEpoch runs the Restore cutover and
// checks that a proof issued before it no longer verifies, while the stream
// keeps its identity.
func TestRestoreRotatesTheAcknowledgmentEpoch(t *testing.T) {
	t.Parallel()
	test := newDisplayFrameTest(t, loopbackListener())
	before := test.frame(t, "left")
	cursor := test.stream.Cursor()
	if err := test.application.runRestoreMaintenance(t.Context(), func() error { return nil }); err != nil {
		t.Fatalf("run Restore cutover: %v", err)
	}
	response := test.acknowledge(t, test.credentials["left"], acknowledgmentBody(t, before.AcknowledgmentProof, false), nil)
	if response.Code != http.StatusBadRequest || jsonCode(t, response) != codeInvalidAcknowledgment {
		t.Fatalf("proof from before the Restore = %d %q, want 400", response.Code, jsonCode(t, response))
	}
	if after := test.stream.Cursor(); after.StreamID != cursor.StreamID || after.Position < cursor.Position {
		t.Fatalf("stream after Restore = %+v, want the same stream at or after %+v", after, cursor)
	}
	fresh := test.frame(t, "left")
	if response := test.acknowledge(t, test.credentials["left"], acknowledgmentBody(t, fresh.AcknowledgmentProof, false), nil); response.Code != http.StatusNoContent {
		t.Fatalf("proof after the Restore = %d %q", response.Code, jsonCode(t, response))
	}
}

func TestDisplayInvalidationNamesTheMarkupVersion(t *testing.T) {
	t.Parallel()
	invalidation := newDisplayInvalidation(displaystream.Cursor{StreamID: "s", Position: 2}, displays.Snapshot{})
	encoded, err := json.Marshal(invalidation)
	if err != nil {
		t.Fatalf("encode invalidation: %v", err)
	}
	if !bytes.Contains(encoded, []byte(`"markup_version":"`+displays.MarkupContractVersion+`"`)) {
		t.Fatalf("invalidation %s has no markup version", encoded)
	}
}

func TestDisplayRefusalLogIsRateLimited(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	refusals := newDisplayRefusalLog(func() time.Time { return now })
	var output bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&output, nil))
	for range 5 {
		refusals.log(t.Context(), logger, "Display frame refused", codeDisplayAuthentication, nil)
	}
	refusals.log(t.Context(), logger, "Display frame refused", codeStaleFrame, nil)
	now = now.Add(displayRefusalLogInterval)
	refusals.log(t.Context(), logger, "Display frame refused", codeDisplayAuthentication, nil)
	now = now.Add(displayRefusalLogInterval)
	refusals.log(t.Context(), logger, "Display frame refused", codeDisplayAuthentication, nil)
	lines := strings.Split(strings.TrimSpace(output.String()), "\n")
	if len(lines) != 4 || !strings.Contains(lines[3], "suppressed=0") {
		t.Fatalf("refusal log lines = %d, want 4 and the last with suppressed=0:\n%s", len(lines), output.String())
	}
	if !strings.Contains(lines[2], "suppressed=4") {
		t.Fatalf("refusal line after the interval = %q, want suppressed=4", lines[2])
	}
}
