package server

import (
	"net"
	"net/http"

	"connectrpc.com/connect"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	"github.com/dotwaffle/beamers/gen/beamers/competition/v1/competitionv1connect"
	"github.com/dotwaffle/beamers/internal/auth"
	"github.com/dotwaffle/beamers/internal/competition"
	"github.com/dotwaffle/beamers/internal/competitionconnect"
)

const (
	// competitionBodyAllowanceBytes is the earlier Competition RPC limit. It
	// stays as the allowance for the fields that have no fixed size.
	competitionBodyAllowanceBytes = 128 << 10
	// maxCompetitionRPCBodyBytes bounds one Competition RPC. An Entry holds
	// three text fields of 10,000 characters: the Technical Failure reason,
	// the resolution Crew Reason, and the public disqualification message.
	// No request carries more text: CreateEntry and UpdateEntry carry a
	// name of 200 characters and two texts of 10,000. A JSON client that
	// escapes each four-byte character as a surrogate pair sends 12 bytes
	// for it, so 30,000 characters are 360,000 bytes.
	maxCompetitionRPCBodyBytes = maxEncodedCharacterBytes*30_000 + competitionBodyAllowanceBytes
)

func registerCompetitionRoutes(
	mux *routeMux,
	authentication *auth.Service,
	service *competition.Service,
	listenerAddress net.Addr,
	tracerProvider trace.TracerProvider,
	meterProvider metric.MeterProvider,
	propagator propagation.TextMapPropagator,
) error {
	adapter, err := competitionconnect.NewHandler(service)
	if err != nil {
		return err
	}
	return registerConnectRoute(mux, connectRouteConfig{
		name: "competition", authentication: authentication, listenerAddress: listenerAddress,
		tracerProvider: tracerProvider, meterProvider: meterProvider, propagator: propagator,
		errorInterceptor:      competitionconnect.ErrorInterceptor(),
		validationInterceptor: competitionconnect.ValidationInterceptor(),
		maxBodyBytes:          maxCompetitionRPCBodyBytes,
		contract:              crewRoute(),
		build: func(options ...connect.HandlerOption) (string, http.Handler) {
			return competitionv1connect.NewCompetitionServiceHandler(adapter, options...)
		},
	})
}
