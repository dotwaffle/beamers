package programconnect

import (
	"errors"
	"testing"

	"connectrpc.com/connect"

	"github.com/dotwaffle/beamers/internal/displays"
	"github.com/dotwaffle/beamers/internal/programcontrol"
)

func TestConsumingDeliveryStateNarrowsToOperatorActions(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		state string
		want  string
	}{
		{name: "applied", state: displays.DeliveryApplied, want: displays.DeliveryApplied},
		{name: "offline", state: displays.DeliveryOffline, want: displays.DeliveryOffline},
		{name: "lagging", state: displays.DeliveryLagging, want: displays.DeliveryLagging},
		{name: "unstable", state: displays.DeliveryUnstable, want: displays.DeliveryLagging},
		{
			name:  "excessively skewed",
			state: displays.DeliveryExcessivelySkewed,
			want:  displays.DeliveryLagging,
		},
		{name: "unrecorded", state: "", want: displays.DeliveryLagging},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			if got := consumingDeliveryState(testCase.state); got != testCase.want {
				t.Fatalf("consumingDeliveryState(%q) = %q, want %q", testCase.state, got, testCase.want)
			}
		})
	}
}

func TestUnavailableStateAnswersAsAnInternalFailure(t *testing.T) {
	t.Parallel()
	_, err := (&Handler{}).channel(t.Context(), programcontrol.State{Unavailable: true}, true)
	var connectErr *connect.Error
	if !errors.Is(err, errChannelUnavailable) ||
		!errors.As(connectError(err), &connectErr) || connectErr.Code() != connect.CodeInternal {
		t.Fatalf("unavailable state = %v, want an internal answer", err)
	}
}

func TestRecordedStoreRefusalsKeepTheirConnectCodes(t *testing.T) {
	t.Parallel()
	for err, want := range map[error]connect.Code{
		programcontrol.ErrEventNotActive:     connect.CodeFailedPrecondition,
		programcontrol.ErrPrizegivingNotLive: connect.CodeFailedPrecondition,
		programcontrol.ErrEntryOrderLocked:   connect.CodeFailedPrecondition,
		programcontrol.ErrEntryOrderInvalid:  connect.CodeInvalidArgument,
		programcontrol.ErrEntryNotFound:      connect.CodeNotFound,
		programcontrol.ErrSessionNotFound:    connect.CodeNotFound,
	} {
		if got := connect.CodeOf(connectError(err)); got != want {
			t.Errorf("Connect code of %v = %v, want %v", err, got, want)
		}
	}
}
