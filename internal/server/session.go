package server

import (
	"net"
	"net/http"

	"connectrpc.com/connect"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	"github.com/dotwaffle/beamers/gen/beamers/session/v1/sessionv1connect"
	"github.com/dotwaffle/beamers/internal/auth"
	"github.com/dotwaffle/beamers/internal/sessionconnect"
	"github.com/dotwaffle/beamers/internal/sessioncontrol"
)

// maxSessionControlRPCBodyBytes bounds one Session Control RPC. The largest
// fixed text is in CancelSession: a public message and Crew notes of 10,000
// characters each. A JSON client that escapes each four-byte character as
// "\uXXXX\uXXXX" sends 12 bytes for it, so the text is 12 x (10,000 +
// 10,000) = 240,000 bytes. The earlier 64 KiB limit stays as the allowance
// for the other fields.
const maxSessionControlRPCBodyBytes = maxEncodedCharacterBytes*(10_000+10_000) + 64<<10

func registerSessionControlRoutes(
	mux *routeMux,
	authentication *auth.Service,
	service *sessioncontrol.Service,
	listenerAddress net.Addr,
	tracerProvider trace.TracerProvider,
	meterProvider metric.MeterProvider,
	propagator propagation.TextMapPropagator,
) error {
	adapter, err := sessionconnect.NewHandler(service)
	if err != nil {
		return err
	}
	return registerConnectRoute(mux, connectRouteConfig{
		name: "session control", authentication: authentication, listenerAddress: listenerAddress,
		tracerProvider: tracerProvider, meterProvider: meterProvider, propagator: propagator,
		errorInterceptor:      sessionconnect.ErrorInterceptor(),
		validationInterceptor: sessionconnect.ValidationInterceptor(),
		maxBodyBytes:          maxSessionControlRPCBodyBytes,
		contract:              crewRoute(),
		build: func(options ...connect.HandlerOption) (string, http.Handler) {
			return sessionv1connect.NewSessionControlServiceHandler(adapter, options...)
		},
	})
}
