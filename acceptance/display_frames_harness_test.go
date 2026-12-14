package acceptance_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// The Display helpers read state through the frame endpoints, as the
// Display client does. Failure messages name the status and the error code
// only, never a frame body or a proof.

type displayFrameResponse struct {
	ProtocolVersion string `json:"protocol_version"`
	AssetVersion    string `json:"asset_version"`
	MarkupVersion   string `json:"markup_version"`
	Frame           struct {
		StreamID string `json:"stream_id"`
		Sequence uint64 `json:"sequence"`
		Digest   string `json:"digest"`
	} `json:"frame"`
	StreamID            string `json:"stream_id"`
	StreamPosition      uint64 `json:"stream_position"`
	ServerTime          string `json:"server_time"`
	NextRefreshAt       string `json:"next_refresh_at"`
	Main                string `json:"main"`
	Overlays            string `json:"overlays"`
	AcknowledgmentProof string `json:"acknowledgment_proof"`
}

type displayOverrideIdentity struct {
	ID       string
	Revision string
}

type displayRegionState struct {
	Name       string
	Widget     string
	Persistent bool
}

// displaySnapshotState is the state of one Display frame. The markup gives
// the rendered content and the Layout. The revision tuple comes from the
// payload of the acknowledgment proof, which the server signed for this
// frame. Absent values are empty strings.
type displaySnapshotState struct {
	ProtocolVersion       string
	AssetVersion          string
	MarkupVersion         string
	StreamID              string
	StreamPosition        string
	FrameSequence         uint64
	ActiveEventID         string
	ActivationGeneration  string
	PublishedRevision     string
	StageMessage          displayOverrideIdentity
	TechnicalDifficulties displayOverrideIdentity
	UrgentNotice          displayOverrideIdentity
	EmergencyAlert        displayOverrideIdentity
	Standby               bool
	AcknowledgmentProof   string
	ProgramOutputRevision string
	ProgramOutput         struct {
		Kind  string
		Title string
	}
	Composition struct {
		Layout struct {
			Key             string
			RotationSeconds int
			Regions         []displayRegionState
		}
	}
	Main     string
	Overlays string
}

// String names the frame and its revision tuple. It leaves out the proof
// and the markup, so a failure message holds neither.
func (state displaySnapshotState) String() string {
	return fmt.Sprintf(
		"{stream %s position %s sequence %d Event %s generation %s revision %s standby %t "+
			"stage message %v technical difficulties %v urgent notice %v emergency alert %v layout %s}",
		state.StreamID, state.StreamPosition, state.FrameSequence, state.ActiveEventID,
		state.ActivationGeneration, state.PublishedRevision, state.Standby, state.StageMessage,
		state.TechnicalDifficulties, state.UrgentNotice, state.EmergencyAlert, state.Composition.Layout.Key,
	)
}

type displayHealth struct {
	clockOffsetMilliseconds      int64
	clockUncertaintyMilliseconds int64
	rendererUnstable             bool
}

// requestDisplayFrame fetches one frame. It returns the status and the
// error code for a refusal.
func requestDisplayFrame(t *testing.T, client *http.Client, address string) (displayFrameResponse, jsonResponse) {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+address+"/display/frame", http.NoBody)
	if err != nil {
		t.Fatalf("create Display frame request: %v", err)
	}
	request.Header.Set("Accept", "application/json")
	response, err := client.Do(request)
	if err != nil {
		return displayFrameResponse{}, jsonResponse{err: err}
	}
	body, readErr := io.ReadAll(response.Body)
	closeErr := response.Body.Close()
	result := jsonResponse{header: response.Header.Clone(), status: response.StatusCode, body: string(body)}
	if err := errors.Join(readErr, closeErr); err != nil {
		result.err = err
		return displayFrameResponse{}, result
	}
	var frame displayFrameResponse
	if response.StatusCode == http.StatusOK {
		if err := json.Unmarshal(body, &frame); err != nil {
			result.err = errors.New("decode Display frame")
		}
	}
	return frame, result
}

// displayErrorCode returns the code of a JSON error answer.
func displayErrorCode(result jsonResponse) string {
	var decoded struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal([]byte(result.body), &decoded); err != nil {
		return ""
	}
	return decoded.Code
}

func readDisplaySnapshot(t *testing.T, client *http.Client, address string) displaySnapshotState {
	t.Helper()
	frame, result := requestDisplayFrame(t, client, address)
	if result.err != nil || result.status != http.StatusOK {
		t.Fatalf("Display frame = %d %q, %v", result.status, displayErrorCode(result), result.err)
	}
	return displayFrameState(t, frame)
}

func displayFrameState(t *testing.T, frame displayFrameResponse) displaySnapshotState {
	t.Helper()
	state := displaySnapshotState{
		ProtocolVersion: frame.ProtocolVersion, AssetVersion: frame.AssetVersion,
		MarkupVersion: frame.MarkupVersion, StreamID: frame.StreamID,
		StreamPosition: strconv.FormatUint(frame.StreamPosition, 10),
		FrameSequence:  frame.Frame.Sequence, AcknowledgmentProof: frame.AcknowledgmentProof,
		Main: frame.Main, Overlays: frame.Overlays,
	}
	tuple := displayProofTuple(t, frame.AcknowledgmentProof)
	state.ActiveEventID = displayInteger(tuple.ActiveEventID)
	state.ActivationGeneration = displayInteger(tuple.ActivationGeneration)
	state.PublishedRevision = displayInteger(tuple.PublishedRevision)
	state.StageMessage = displayOverrideIdentity{displayInteger(tuple.StageMessageID), displayInteger(tuple.StageMessageRevision)}
	state.TechnicalDifficulties = displayOverrideIdentity{
		displayInteger(tuple.TechnicalDifficultiesID), displayInteger(tuple.TechnicalDifficultiesRevision),
	}
	state.UrgentNotice = displayOverrideIdentity{displayInteger(tuple.UrgentNoticeID), displayInteger(tuple.UrgentNoticeRevision)}
	state.EmergencyAlert = displayOverrideIdentity{displayInteger(tuple.EmergencyAlertID), displayInteger(tuple.EmergencyAlertRevision)}
	state.Standby = tuple.Standby
	readDisplayMarkup(t, &state)
	return state
}

type displayProofPayload struct {
	ActiveEventID                 int64 `json:"active_event_id"`
	ActivationGeneration          int64 `json:"activation_generation"`
	PublishedRevision             int64 `json:"published_revision"`
	StageMessageID                int64 `json:"stage_message_id"`
	StageMessageRevision          int64 `json:"stage_message_revision"`
	TechnicalDifficultiesID       int64 `json:"technical_difficulties_id"`
	TechnicalDifficultiesRevision int64 `json:"technical_difficulties_revision"`
	UrgentNoticeID                int64 `json:"urgent_notice_id"`
	UrgentNoticeRevision          int64 `json:"urgent_notice_revision"`
	EmergencyAlertID              int64 `json:"emergency_alert_id"`
	EmergencyAlertRevision        int64 `json:"emergency_alert_revision"`
	Standby                       bool  `json:"standby"`
}

// displayProofTuple reads the revision tuple that the server signed into
// the proof payload. The Display client treats the proof as opaque. The
// tests read it to check which state the server issued.
func displayProofTuple(t *testing.T, proof string) displayProofPayload {
	t.Helper()
	parts := strings.Split(proof, ".")
	if len(parts) != 3 || parts[0] != "v1" {
		t.Fatal("Display acknowledgment proof is not a v1 proof")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatal("Display acknowledgment proof payload is not base64url")
	}
	var tuple displayProofPayload
	if err := json.Unmarshal(payload, &tuple); err != nil {
		t.Fatal("Display acknowledgment proof payload is not JSON")
	}
	return tuple
}

func displayInteger(value int64) string {
	if value == 0 {
		return ""
	}
	return strconv.FormatInt(value, 10)
}

// readDisplayMarkup reads the Layout and the Program Output from the frame
// markup.
func readDisplayMarkup(t *testing.T, state *displaySnapshotState) {
	t.Helper()
	decoder := xml.NewDecoder(strings.NewReader("<root>" + state.Main + "</root>"))
	decoder.Strict = false
	decoder.AutoClose = xml.HTMLAutoClose
	decoder.Entity = xml.HTMLEntity
	var widget string
	var inProgramTitle bool
	for {
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			return
		}
		if err != nil {
			t.Fatal("Display frame markup does not parse")
		}
		switch element := token.(type) {
		case xml.StartElement:
			attributes := map[string]string{}
			for _, attribute := range element.Attr {
				attributes[attribute.Name.Local] = attribute.Value
			}
			switch element.Name.Local {
			case "main":
				state.Composition.Layout.Key = attributes["data-layout"]
				state.ProgramOutputRevision = attributes["data-program-output-revision"]
				state.ProgramOutput.Kind = attributes["data-program-output-kind"]
			case "section", "div":
				// A Stage Timer Region that holds more than one block
				// is a div.
				if name, ok := attributes["data-region"]; ok {
					widget = attributes["data-widget"]
					state.Composition.Layout.Regions = append(state.Composition.Layout.Regions, displayRegionState{
						Name: name, Widget: widget, Persistent: attributes["data-persistent"] == "true",
					})
					if seconds, ok := attributes["data-rotation-seconds"]; ok {
						state.Composition.Layout.RotationSeconds, _ = strconv.Atoi(seconds)
					}
				}
			case "h2":
				inProgramTitle = widget == "program-output"
			}
		case xml.CharData:
			if inProgramTitle {
				state.ProgramOutput.Title += string(element)
			}
		case xml.EndElement:
			if element.Name.Local == "h2" {
				inProgramTitle = false
			}
		}
	}
}

// readDisplayFrameFixture reads the markup of a golden frame fixture of the
// displays package.
func readDisplayFrameFixture(t *testing.T, name string) displaySnapshotState {
	t.Helper()
	encoded, err := os.ReadFile(filepath.Join(
		"..", "internal", "displays", "testdata", "frames", name+".json",
	))
	if err != nil {
		t.Fatalf("read frame fixture %s: %v", name, err)
	}
	var fixture struct {
		Main     string `json:"main"`
		Overlays string `json:"overlays"`
	}
	if err = json.Unmarshal(encoded, &fixture); err != nil {
		t.Fatalf("decode frame fixture %s: %v", name, err)
	}
	return displaySnapshotState{Main: fixture.Main, Overlays: fixture.Overlays}
}

// TestReadDisplayMarkupKeepsTheStageTimerGroup checks that a frame with
// a Stage Timer for each of two Live Sessions reads as the same Layout as
// the frame with one Live Session.
func TestReadDisplayMarkupKeepsTheStageTimerGroup(t *testing.T) {
	t.Parallel()
	for _, test := range []struct{ one, two string }{
		{"stage-timer", "stage-timer-two-live"},
		{"crew-overview", "crew-overview-two-live"},
	} {
		t.Run(test.two, func(t *testing.T) {
			t.Parallel()
			one := readDisplayFrameFixture(t, test.one)
			readDisplayMarkup(t, &one)
			two := readDisplayFrameFixture(t, test.two)
			readDisplayMarkup(t, &two)
			if !slices.ContainsFunc(two.Composition.Layout.Regions, func(region displayRegionState) bool {
				return region.Widget == "stage-timer"
			}) {
				t.Fatalf("%s Regions %v have no Stage Timer", test.two, two.Composition.Layout.Regions)
			}
			if !slices.Equal(one.Composition.Layout.Regions, two.Composition.Layout.Regions) ||
				one.Composition.Layout.Key != two.Composition.Layout.Key {
				t.Fatalf(
					"%s Layout %s %v, want %s %v",
					test.two, two.Composition.Layout.Key, two.Composition.Layout.Regions,
					one.Composition.Layout.Key, one.Composition.Layout.Regions,
				)
			}
		})
	}
}

func acknowledgeDisplaySnapshot(t *testing.T, client *http.Client, address string, snapshot displaySnapshotState) {
	t.Helper()
	acknowledgeDisplaySnapshotWithHealth(t, client, address, snapshot, displayHealth{})
}

func acknowledgeDisplaySnapshotWithHealth(
	t *testing.T,
	client *http.Client,
	address string,
	snapshot displaySnapshotState,
	health displayHealth,
) {
	t.Helper()
	result := requestDisplayAcknowledgment(t, client, address, snapshot, health)
	if result.err != nil || result.status != http.StatusNoContent {
		t.Fatalf("acknowledge Display frame = %d %q, %v", result.status, displayErrorCode(result), result.err)
	}
}

// requestDisplayAcknowledgment acknowledges the frame of snapshot with the
// headers that a same-origin fetch of the Display client sends.
func requestDisplayAcknowledgment(
	t *testing.T,
	client *http.Client,
	address string,
	snapshot displaySnapshotState,
	health displayHealth,
) jsonResponse {
	t.Helper()
	encoded, err := json.Marshal(map[string]any{
		"acknowledgment_proof":           snapshot.AcknowledgmentProof,
		"clock_offset_milliseconds":      health.clockOffsetMilliseconds,
		"clock_uncertainty_milliseconds": health.clockUncertaintyMilliseconds,
		"renderer_unstable":              health.rendererUnstable,
	})
	if err != nil {
		t.Fatalf("encode Display acknowledgment: %v", err)
	}
	return postDisplayAcknowledgment(t, client, address, encoded, nil)
}

func postDisplayAcknowledgment(
	t *testing.T,
	client *http.Client,
	address string,
	body []byte,
	headers map[string]string,
) jsonResponse {
	t.Helper()
	request, err := http.NewRequestWithContext(
		t.Context(), http.MethodPost, "http://"+address+"/display/acknowledgment", bytes.NewReader(body),
	)
	if err != nil {
		t.Fatalf("create Display acknowledgment request: %v", err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Sec-Fetch-Site", "same-origin")
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	response, err := client.Do(request)
	if err != nil {
		return jsonResponse{err: err}
	}
	responseBody, readErr := io.ReadAll(response.Body)
	closeErr := response.Body.Close()
	return jsonResponse{
		header: response.Header.Clone(), status: response.StatusCode,
		body: string(responseBody), err: errors.Join(readErr, closeErr),
	}
}
