package server

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	"github.com/dotwaffle/beamers/internal/backup"
	"github.com/dotwaffle/beamers/internal/displaystream"
	"github.com/dotwaffle/beamers/internal/federation"
	"github.com/dotwaffle/beamers/internal/hostsocket"
	"github.com/dotwaffle/beamers/internal/localtls"
	"github.com/dotwaffle/beamers/internal/operations"
	"github.com/dotwaffle/beamers/internal/replication"
	"github.com/dotwaffle/beamers/internal/scheduledbackup"
	"github.com/dotwaffle/beamers/internal/telemetry"
)

// One pending refetch invalidation is sufficient. A second publication while
// it remains queued proves the subscriber is not draining and disconnects it.
const displaySubscriberQueueCapacity = 1

// Config contains the immutable service configuration.
type Config struct {
	DataDir         string
	AttachmentsDir  string
	ListenAddress   string
	BuildVersion    string
	ShutdownTimeout time.Duration
	Logger          *slog.Logger
	TracerProvider  trace.TracerProvider
	MeterProvider   metric.MeterProvider
	Propagator      propagation.TextMapPropagator
	Telemetry       *telemetry.Runtime
	ReplicaURL      string
	ReplicationSync func(context.Context) error
	TLSCertificate  string
	TLSPrivateKey   string
	// TLSSelfSigned serves HTTPS with a certificate from a local authority
	// that the service keeps in the data directory. TLSNames are the names of
	// that certificate. With no name, the service uses the names of the host.
	TLSSelfSigned   bool
	TLSNames        []string
	TrustedProxies  []netip.Prefix
	PublicListen    string
	InsecureCrew    bool
	InsecureDisplay bool
	Demo            bool
	EnablePprof     bool
	SceneID         *federation.Config
	// Backup holds the settings of the scheduled Backup. A zero Dir turns
	// it off.
	Backup scheduledbackup.Settings
}

// Run serves health endpoints until the context is canceled.
func Run(ctx context.Context, config Config) error {
	if config.BuildVersion == "" {
		return errors.New("server build version is required")
	}
	if config.ShutdownTimeout <= 0 {
		return errors.New("server shutdown timeout must be positive")
	}
	if (config.TLSCertificate == "") != (config.TLSPrivateKey == "") {
		return errors.New("TLS certificate and private key must be configured together")
	}
	if config.TLSSelfSigned && config.TLSCertificate != "" {
		return errors.New("the self-signed mode and a TLS certificate file cannot be configured together")
	}
	if len(config.TLSNames) != 0 && !config.TLSSelfSigned {
		return errors.New("TLS names apply only to the self-signed mode")
	}
	var (
		err     error
		sceneID *federation.SceneID
	)
	if config.SceneID != nil {
		transport := otelhttp.NewTransport(
			http.DefaultTransport,
			otelhttp.WithTracerProvider(config.TracerProvider),
			otelhttp.WithMeterProvider(config.MeterProvider),
			otelhttp.WithPropagators(config.Propagator),
		)
		sceneID, err = federation.NewSceneID(
			*config.SceneID,
			&http.Client{Transport: transport, Timeout: 5 * time.Second},
		)
		if err != nil {
			return err
		}
	}
	attachmentsDir := config.AttachmentsDir
	if attachmentsDir == "" {
		attachmentsDir = filepath.Join(config.DataDir, "attachments")
	}
	scheduledTarget, err := validateLayout(config, attachmentsDir)
	if err != nil {
		return err
	}
	displayStream, err := displaystream.NewProcess(displaySubscriberQueueCapacity)
	if err != nil {
		return err
	}
	scheduleStream, err := displaystream.NewProcess(displaySubscriberQueueCapacity)
	if err != nil {
		return err
	}
	programStream, err := displaystream.NewProcess(displaySubscriberQueueCapacity)
	if err != nil {
		return err
	}
	votingStream, err := displaystream.NewProcess(displaySubscriberQueueCapacity)
	if err != nil {
		return err
	}
	openConfig := operations.OpenConfig{
		DataDir: config.DataDir, AttachmentsDir: attachmentsDir,
		NotifyDisplays: displayStream.Notify,
		NotifySchedule: scheduleStream.Notify,
		NotifyProgram:  programStream.Notify,
		NotifyVoting:   votingStream.Notify,
	}
	if config.Telemetry != nil && config.Telemetry.Enabled() {
		openConfig.TracerProvider = config.TracerProvider
		openConfig.MeterProvider = config.MeterProvider
	}
	upgrade, upgradeErr := operations.PrepareUpgrade(ctx, openConfig)
	var installation *operations.Installation
	if upgradeErr != nil {
		if errors.Is(upgradeErr, operations.ErrInstallationInUse) {
			return upgradeErr
		}
		installation, err = operations.OpenInstallationWithConfig(ctx, openConfig)
		if err != nil {
			return err
		}
	}
	var startupErr error
	if installation != nil {
		startupErr = installation.StartupError()
	}
	listenAddress := config.ListenAddress
	if startupErr != nil {
		listenAddress, err = localRecoveryAddress(listenAddress)
		if err != nil {
			return errors.Join(err, installation.Close())
		}
		config.Logger.Error(
			"storage unavailable; entering local recovery mode",
			"component", "storage",
			"error", startupErr,
		)
	}
	listenConfig := net.ListenConfig{}
	listener, err := listenConfig.Listen(ctx, "tcp", listenAddress)
	if err != nil {
		return errors.Join(err, installation.Close(), upgrade.Close())
	}
	var publicListener net.Listener
	if config.PublicListen != "" && startupErr == nil {
		publicListener, err = listenConfig.Listen(ctx, "tcp", config.PublicListen)
		if err != nil {
			return errors.Join(err, listener.Close(), installation.Close(), upgrade.Close())
		}
	}
	var replica *replication.Adapter
	replicationSync := config.ReplicationSync
	replicationContext, cancelReplication := context.WithCancel(ctx)
	defer cancelReplication()
	if config.ReplicaURL != "" {
		replica = replication.New(replication.Config{
			DatabasePath:  filepath.Join(config.DataDir, "beamers.db"),
			Destination:   config.ReplicaURL,
			Logger:        config.Logger,
			MeterProvider: config.MeterProvider,
		})
		replicationSync = replica.Finalize
	}

	// The authority lives in the data directory. In local recovery mode the
	// directory can be empty or damaged, and a new file there would stop a
	// later init. The recovery listener is loopback only, so it uses HTTP.
	var localAuthority *localtls.Manager
	if config.TLSSelfSigned && startupErr != nil {
		config.Logger.Warn(
			"self-signed mode is off in local recovery mode; the loopback listener uses plain HTTP",
			"component", "tls",
		)
	}
	if config.TLSSelfSigned && startupErr == nil {
		localAuthority, err = openLocalAuthority(config)
		if err != nil {
			return errors.Join(
				err, listener.Close(), closeListener(publicListener), installation.Close(), upgrade.Close(),
			)
		}
	}
	// The receipt and the live Backup configuration record the names that
	// the server certificate holds, also the default names.
	config = withEffectiveTLSNames(config, localAuthority)
	appConfig := applicationConfig{
		ScheduledBackup: scheduledTarget,
		LocalAuthority:  localAuthority,
		Config:          config,
		ReplicationDone: replicationContext.Done(),
		Installation:    installation,
		ListenerAddress: listener.Addr(),
		DisplayStream:   displayStream,
		ProgramStream:   programStream,
		ScheduleStream:  scheduleStream,
		VotingStream:    votingStream,
		Replication:     replica,
		SceneID:         sceneID,
	}
	var application *application
	if upgrade != nil {
		application = newUpgradeApplication(appConfig, upgrade)
	} else {
		application, err = newApplication(ctx, appConfig)
		if err != nil {
			return errors.Join(err, listener.Close(), closeListener(publicListener), installation.Close())
		}
	}
	if startupErr == nil {
		recordedConfig := config
		recordedConfig.AttachmentsDir = attachmentsDir
		recordedConfig.ListenAddress = listenAddress
		if err = backup.RecordConfiguration(backupConfiguration(recordedConfig)); err != nil {
			closeContext, cancelClose := context.WithTimeout(context.WithoutCancel(ctx), config.ShutdownTimeout)
			defer cancelClose()
			return errors.Join(
				err,
				listener.Close(),
				closeListener(publicListener),
				application.shutdown(closeContext),
			)
		}
	}
	privateHandler := instrumentInboundHTTP(
		config,
		"beamers.private",
		protectInterfaces(application, interfacePolicy{
			logger:          config.Logger,
			listenerAddress: listener.Addr(), trustedProxies: config.TrustedProxies,
			allowInsecureCrew: config.InsecureCrew, allowInsecureDisplay: config.InsecureDisplay,
			demo: config.Demo,
		}),
	)
	httpServer := newHTTPServer(privateHandler)
	if localAuthority != nil {
		httpServer.TLSConfig = &tls.Config{
			GetCertificate: localAuthority.GetCertificate,
			MinVersion:     tls.VersionTLS12,
		}
		// The renewal replaces the certificate in memory and writes no
		// file. It ends when Run returns.
		renewalContext, stopRenewal := context.WithCancel(ctx)
		renewalDone := make(chan struct{})
		defer func() {
			stopRenewal()
			<-renewalDone
		}()
		go func() {
			defer close(renewalDone)
			renewLocalCertificate(renewalContext, localAuthority, localCertificateCheckInterval, config.Logger)
		}()
	}
	servesTLS := config.TLSCertificate != "" || localAuthority != nil
	var publicServer *http.Server
	if publicListener != nil {
		publicServer = newHTTPServer(instrumentInboundHTTP(
			config,
			"beamers.public",
			protectInterfaces(application, interfacePolicy{
				logger:          config.Logger,
				listenerAddress: publicListener.Addr(),
				trustedProxies:  config.TrustedProxies,
				publicOnly:      true,
			}),
		))
	}
	mode := "normal"
	if startupErr != nil {
		mode = "recovery"
	} else if upgrade != nil {
		mode = "upgrade"
	}
	if config.InsecureCrew {
		config.Logger.Warn(
			"insecure Crew mode enabled; credentials and sessions may be observed",
			"component", "interfaces",
		)
	}
	if config.InsecureDisplay {
		config.Logger.Warn(
			"insecure Display mode enabled; credentials and content may be observed",
			"component", "interfaces",
		)
	}
	scheme := "http"
	if servesTLS {
		scheme = "https"
	}
	config.Logger.Info(
		"server listening",
		"address", listener.Addr().String(),
		"mode", mode,
		"scheme", scheme,
	)
	warnPlaintextAccountRoutes(config.Logger, listener.Addr(), servesTLS, config.TrustedProxies)

	application.hostSocket = hostsocket.NewServer(config.DataDir, application, config.Logger)
	application.listenForHostCommands(ctx)
	defer func() {
		if closeErr := application.hostSocket.Close(); closeErr != nil {
			config.Logger.Warn("close host socket", "component", "host", "error", closeErr)
		}
	}()

	serveResult := make(chan error, 2)
	serving := 1
	go func() {
		if servesTLS {
			// In the self-signed mode both paths are empty, and the server
			// takes its certificate from TLSConfig.
			serveResult <- httpServer.ServeTLS(
				listener,
				config.TLSCertificate,
				config.TLSPrivateKey,
			)
			return
		}
		serveResult <- httpServer.Serve(listener)
	}()
	if publicServer != nil {
		config.Logger.Info(
			"public server listening",
			"address", publicListener.Addr().String(),
			"mode", mode,
			"scheme", "http",
		)
		warnPlaintextAccountRoutes(config.Logger, publicListener.Addr(), false, config.TrustedProxies)
		serving++
		go func() {
			serveResult <- publicServer.Serve(publicListener)
		}()
	}
	if startupErr == nil && upgrade == nil {
		application.startReplication(application.replicationContext()) //nolint:contextcheck // Replication follows the explicit server lifetime.
		application.startScheduledBackup()                             //nolint:contextcheck // The scheduled Backup follows the application, and shutdown stops it.
	}
	if upgrade != nil && !upgrade.Plan().RequiresApproval {
		result, upgradeErr := application.applyPreparedUpgrade(
			ctx,
			operations.UpgradeApproval{},
		)
		if upgradeErr != nil && !errors.Is(upgradeErr, context.Canceled) {
			config.Logger.Error(
				"automatic storage upgrade failed",
				"component", "storage",
				"rollback_backup", result.BackupPath,
				"error", upgradeErr,
			)
		}
	}

	select {
	case err := <-serveResult:
		// Refuse new work before the last replication sync, so nothing
		// commits after it.
		application.beginShutdown()
		cancelReplication()
		closeContext, cancel := context.WithTimeout(
			context.WithoutCancel(ctx),
			config.ShutdownTimeout,
		)
		defer cancel()
		var replicationErr error
		if replicationSync != nil {
			replicationErr = replicationSync(closeContext)
		}
		closeErr := errors.Join(httpServer.Close(), closeHTTPServer(publicServer))
		return errors.Join(
			normalizeServeError(err),
			closeErr,
			drainServeResults(closeContext, drainInput{
				logger:  config.Logger,
				results: serveResult,
				count:   serving - 1,
			}),
			replicationErr,
			application.shutdown(closeContext),
		)
	case <-ctx.Done():
		shutdownStarted := time.Now()
		shutdownDeadline := shutdownStarted.Add(config.ShutdownTimeout)
		shutdownContext, cancel := context.WithTimeout(context.WithoutCancel(ctx), config.ShutdownTimeout)
		defer cancel()

		activeRequests, drained := application.withdrawReadiness()
		logShutdown(
			config.Logger,
			shutdownStarted,
			shutdownDeadline,
			config.ShutdownTimeout,
			"readiness",
			"complete",
			"",
		)
		drainStatus := waitForTrafficDrain(
			shutdownContext,
			config.ShutdownTimeout,
			activeRequests,
			drained,
		)
		logShutdown(
			config.Logger,
			shutdownStarted,
			shutdownDeadline,
			config.ShutdownTimeout,
			"traffic_drain",
			drainStatus,
			"",
		)
		inFlightStatus := "skipped"
		if drainStatus == "timeout" && config.ShutdownTimeout >= 30*time.Second {
			activeRequests, drained = application.beginInFlightDrain()
			application.config.DisplayStream.Notify()
			application.config.ProgramStream.Notify()
			application.config.ScheduleStream.Notify()
			inFlightStatus = waitForInFlightDrain(
				shutdownContext,
				shutdownDeadline.Add(-10*time.Second),
				activeRequests,
				drained,
			)
		}
		logShutdown(
			config.Logger,
			shutdownStarted,
			shutdownDeadline,
			config.ShutdownTimeout,
			"in_flight",
			inFlightStatus,
			"",
		)
		application.beginShutdown()

		_, shutdownErr := finalizeShutdown(
			shutdownContext,
			shutdownFinalizers{
				http: func(ctx context.Context) error {
					return errors.Join(
						httpServer.Shutdown(ctx),
						shutdownHTTPServer(ctx, publicServer),
					)
				},
				forceHTTP: func() error {
					return errors.Join(httpServer.Close(), closeHTTPServer(publicServer))
				},
				replication: replicationSync,
				backup:      scheduledBackupFinalizer(application),
				telemetry:   telemetryFinalizer(config.Telemetry),
				storage:     application.shutdown,
			},
			func(result finalizerResult) {
				logShutdown(
					config.Logger,
					shutdownStarted,
					shutdownDeadline,
					config.ShutdownTimeout,
					"finalize",
					result.status(),
					result.name,
				)
			},
		)
		serveErr := drainServeResults(shutdownContext, drainInput{
			logger:  config.Logger,
			results: serveResult,
			count:   serving,
		})
		finalErr := errors.Join(shutdownErr, serveErr)
		logShutdown(
			config.Logger,
			shutdownStarted,
			shutdownDeadline,
			config.ShutdownTimeout,
			"shutdown",
			finalizerStatus(errors.Join(finalErr, shutdownContext.Err())),
			"",
		)
		return finalErr
	}
}

// connectRoutePathPrefix is the fixed prefix connect-go gives every
// generated RPC path (e.g. "/beamers.competition.v1.CompetitionService/...",
// from the ServiceName constants under gen/*/*connect). Connect routes
// already get their own span and metrics from otelconnect's interceptor
// (see registerConnectRoute); instrumenting them again here would record
// duplicate HTTP and RPC spans and duplicate, redundant metric families,
// which ADR 0035 explicitly calls out as something to avoid.
const connectRoutePathPrefix = "/beamers."

// instrumentInboundHTTP wraps a listener's handler with otelhttp so plain
// HTTP requests get request metrics and a server span, giving downstream
// otelsql database spans a parent. operation names the span/metric per
// listener (private vs. public) so the two are distinguishable in exported
// data. Connect RPC requests are excluded via WithFilter, since otelconnect
// already instruments them end to end.
func instrumentInboundHTTP(config Config, operation string, next http.Handler) http.Handler {
	return otelhttp.NewHandler(
		next,
		operation,
		otelhttp.WithTracerProvider(config.TracerProvider),
		otelhttp.WithMeterProvider(config.MeterProvider),
		otelhttp.WithPropagators(config.Propagator),
		otelhttp.WithFilter(func(request *http.Request) bool {
			return !strings.HasPrefix(request.URL.Path, connectRoutePathPrefix)
		}),
	)
}

func closeListener(listener net.Listener) error {
	if listener == nil {
		return nil
	}
	return listener.Close()
}

func shutdownHTTPServer(ctx context.Context, server *http.Server) error {
	if server == nil {
		return nil
	}
	return server.Shutdown(ctx)
}

func closeHTTPServer(server *http.Server) error {
	if server == nil {
		return nil
	}
	return server.Close()
}

func waitForTrafficDrain(
	ctx context.Context,
	budget time.Duration,
	activeRequests int,
	drained <-chan struct{},
) string {
	if budget < 30*time.Second || activeRequests == 0 {
		return "skipped"
	}
	drainContext, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	select {
	case <-drained:
		return "complete"
	case <-drainContext.Done():
		return finalizerStatus(context.Cause(drainContext))
	}
}

func waitForInFlightDrain(
	ctx context.Context,
	reserveStarts time.Time,
	activeRequests int,
	drained <-chan struct{},
) string {
	if activeRequests == 0 {
		return "complete"
	}
	drainContext, cancel := context.WithDeadline(ctx, reserveStarts)
	defer cancel()
	select {
	case <-drained:
		return "complete"
	case <-drainContext.Done():
		return finalizerStatus(context.Cause(drainContext))
	}
}

type finalizerResult struct {
	name           string
	err            error
	statusOverride string
}

func (result finalizerResult) status() string {
	if result.statusOverride != "" {
		return result.statusOverride
	}
	return finalizerStatus(result.err)
}

type shutdownFinalizer struct {
	name string
	run  func(context.Context) error
}

type shutdownFinalizers struct {
	http        func(context.Context) error
	forceHTTP   func() error
	replication func(context.Context) error
	// backup joins the scheduled Backup. It returns when its context ends,
	// also when the run is still blocked, so it is not part of the wait for
	// the synchronization finalizers.
	backup    func(context.Context) error
	telemetry func(context.Context) error
	storage   func(context.Context) error
}

func finalizeShutdown(
	ctx context.Context,
	finalizers shutdownFinalizers,
	observe func(finalizerResult),
) (bool, error) {
	httpContext, cancelHTTP := shutdownPhaseContext(ctx, 1, 4)
	httpTimedOut, httpErr := runFinalizers(
		httpContext,
		[]shutdownFinalizer{{name: "http", run: finalizers.http}},
		observe,
	)
	cancelHTTP()
	if httpTimedOut && finalizers.forceHTTP != nil {
		httpErr = errors.Join(httpErr, finalizers.forceHTTP())
	}

	synchronization := make([]shutdownFinalizer, 0, 2)
	if finalizers.replication == nil {
		observe(finalizerResult{name: "replication", statusOverride: "skipped"})
	} else {
		synchronization = append(synchronization, shutdownFinalizer{
			name: "replication",
			run:  finalizers.replication,
		})
	}
	if finalizers.telemetry == nil {
		observe(finalizerResult{name: "telemetry", statusOverride: "skipped"})
	} else {
		synchronization = append(synchronization, shutdownFinalizer{
			name: "telemetry",
			run:  finalizers.telemetry,
		})
	}
	var synchronizationWait sync.WaitGroup
	for index := range synchronization {
		run := synchronization[index].run
		synchronizationWait.Add(1)
		synchronization[index].run = func(ctx context.Context) error {
			defer synchronizationWait.Done()
			return run(ctx)
		}
	}
	if finalizers.backup == nil {
		observe(finalizerResult{name: "backup", statusOverride: "skipped"})
	} else {
		synchronization = append(synchronization, shutdownFinalizer{
			name: "backup",
			run:  finalizers.backup,
		})
	}
	syncContext, cancelSync := shutdownPhaseContext(ctx, 3, 4)
	syncTimedOut, syncErr := runFinalizers(syncContext, synchronization, observe)
	cancelSync()
	if syncTimedOut {
		synchronizationStopped := make(chan struct{})
		go func() {
			synchronizationWait.Wait()
			close(synchronizationStopped)
		}()
		select {
		case <-synchronizationStopped:
		case <-ctx.Done():
			observe(finalizerResult{name: "storage", statusOverride: "skipped"})
			return true, errors.Join(httpErr, syncErr)
		}
	}

	storageTimedOut, storageErr := runFinalizers(
		ctx,
		[]shutdownFinalizer{{name: "storage", run: finalizers.storage}},
		observe,
	)
	return httpTimedOut || storageTimedOut, errors.Join(httpErr, syncErr, storageErr)
}

func shutdownPhaseContext(
	ctx context.Context,
	numerator, denominator int,
) (context.Context, context.CancelFunc) {
	deadline, found := ctx.Deadline()
	if !found {
		return context.WithCancel(ctx)
	}
	remaining := time.Until(deadline)
	return context.WithDeadline(
		ctx,
		time.Now().Add(remaining*time.Duration(numerator)/time.Duration(denominator)),
	)
}

func runFinalizers(
	ctx context.Context,
	finalizers []shutdownFinalizer,
	observe func(finalizerResult),
) (bool, error) {
	results := make(chan finalizerResult, len(finalizers))
	pending := make(map[string]shutdownFinalizer, len(finalizers))
	for _, finalizer := range finalizers {
		pending[finalizer.name] = finalizer
		go func() {
			results <- finalizerResult{
				name: finalizer.name,
				err:  finalizer.run(ctx),
			}
		}()
	}
	var foundErr error
	for len(pending) > 0 {
		select {
		case result := <-results:
			_, expected := pending[result.name]
			if !expected {
				continue
			}
			delete(pending, result.name)
			foundErr = errors.Join(foundErr, result.err)
			observe(result)
		case <-ctx.Done():
			for name := range pending {
				result := finalizerResult{name: name, err: context.Cause(ctx)}
				observe(result)
				foundErr = errors.Join(foundErr, result.err)
			}
			return true, foundErr
		}
	}
	return false, foundErr
}

// scheduledBackupFinalizer cancels the scheduled Backup and joins it inside
// the synchronization phase. It is nil when the scheduled Backup is off.
func scheduledBackupFinalizer(application *application) func(context.Context) error {
	if application.scheduledBackup == nil {
		return nil
	}
	return application.stopScheduledBackup
}

func telemetryFinalizer(runtime *telemetry.Runtime) func(context.Context) error {
	if runtime == nil || !runtime.Enabled() {
		return nil
	}
	return runtime.Shutdown
}

func logShutdown(
	logger *slog.Logger,
	started time.Time,
	deadline time.Time,
	budget time.Duration,
	phase string,
	status string,
	finalizer string,
) {
	elapsed := time.Since(started)
	remaining := max(time.Until(deadline), 0)
	attributes := []any{
		"component", "shutdown",
		"phase", phase,
		"status", status,
		"budget_ms", budget.Milliseconds(),
		"elapsed_ms", elapsed.Milliseconds(),
		"remaining_ms", remaining.Milliseconds(),
	}
	if finalizer != "" {
		attributes = append(attributes, "finalizer", finalizer)
	}
	logger.Info("shutdown progress", attributes...)
}

func finalizerStatus(err error) string {
	switch {
	case err == nil:
		return "complete"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	default:
		return "error"
	}
}

func localRecoveryAddress(address string) (string, error) {
	_, port, err := net.SplitHostPort(address)
	if err != nil {
		return "", errors.Join(errors.New("parse recovery listen address"), err)
	}
	return net.JoinHostPort("127.0.0.1", port), nil
}

func liveness(response http.ResponseWriter, request *http.Request) {
	if !probeMethodAllowed(response, request) {
		return
	}
	setProbeHeaders(response)
	response.WriteHeader(http.StatusOK)
	_, _ = response.Write([]byte("live\n"))
}

func probeMethodAllowed(response http.ResponseWriter, request *http.Request) bool {
	if request.Method == http.MethodGet || request.Method == http.MethodHead {
		return true
	}
	response.Header().Set("Allow", "GET, HEAD")
	http.Error(response, "method not allowed", http.StatusMethodNotAllowed)
	return false
}

func setProbeHeaders(response http.ResponseWriter) {
	response.Header().Set("Cache-Control", "no-store")
	response.Header().Set("Content-Type", "text/plain; charset=utf-8")
}

type drainInput struct {
	logger  *slog.Logger
	results <-chan error
	count   int
}

// drainServeResults collects the result of every serve goroutine. A listener
// that stopped for its own reason, rather than because shutdown closed it, is
// reported instead of being left unread behind the first result.
func drainServeResults(ctx context.Context, input drainInput) error {
	var found error
	for range input.count {
		select {
		case result := <-input.results:
			err := normalizeServeError(result)
			if err == nil {
				continue
			}
			input.logger.ErrorContext(
				ctx,
				"server stopped serving",
				slog.String("component", "server"),
				slog.String("error", err.Error()),
			)
			found = errors.Join(found, err)
		case <-ctx.Done():
			input.logger.Warn(
				"server shutdown ended before every listener stopped",
				slog.String("component", "server"),
			)
			return found
		}
	}
	return found
}

func normalizeServeError(err error) error {
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// plaintextAccountRoutes reports whether a listener serves the Account routes
// to network peers over plain HTTP. A loopback listener has no network peer.
// With a trusted proxy the service cannot know the scheme of a listener, so
// each affected page carries the warning for its own request.
func plaintextAccountRoutes(address net.Addr, servesTLS bool, trustedProxies []netip.Prefix) bool {
	return !servesTLS && !listenerIsLoopback(address) && len(trustedProxies) == 0
}

// warnPlaintextAccountRoutes logs one warning for a listener that accepts
// registration, sign-in, recovery, Voting and uploads over plain HTTP
// (ADR 0065).
func warnPlaintextAccountRoutes(
	logger *slog.Logger,
	address net.Addr,
	servesTLS bool,
	trustedProxies []netip.Prefix,
) {
	if !plaintextAccountRoutes(address, servesTLS, trustedProxies) {
		return
	}
	logger.Warn(
		"listener accepts sign-in, registration, recovery, Voting and uploads over plain HTTP; "+
			"network peers can read passwords, sessions and Votes",
		"component", "interfaces",
		"address", address.String(),
	)
}

// localCertificateCheckInterval is how often the service checks whether the
// self-signed server certificate is due for renewal.
const localCertificateCheckInterval = time.Hour

// withEffectiveTLSNames returns config with the normalized names of the
// server certificate of authority. With no authority, config is unchanged.
func withEffectiveTLSNames(config Config, authority *localtls.Manager) Config {
	if authority != nil {
		config.TLSNames = authority.Status().Names
	}
	return config
}

// openLocalAuthority loads or creates the local certificate authority and
// the server certificate of the self-signed mode (ADR 0065).
func openLocalAuthority(config Config) (*localtls.Manager, error) {
	names := config.TLSNames
	if len(names) == 0 {
		names = localtls.DefaultNames()
	}
	manager, err := localtls.Open(filepath.Join(config.DataDir, localtls.DirectoryName), names, time.Now)
	if err != nil {
		return nil, fmt.Errorf("self-signed mode: %w", err)
	}
	status := manager.Status()
	config.Logger.Info(
		"self-signed mode: install the authority certificate on each Crew device and Display",
		"component", "tls",
		"authority", status.AuthorityPath,
		"authority_sha256", status.AuthorityFingerprint,
		"authority_expires", status.AuthorityNotAfter.Format(time.RFC3339),
		"server_expires", status.ServerNotAfter.Format(time.RFC3339),
		"names", status.Names,
	)
	return manager, nil
}

// renewLocalCertificate checks at each interval whether the self-signed
// server certificate is due for renewal, until ctx is done.
func renewLocalCertificate(
	ctx context.Context,
	authority *localtls.Manager,
	interval time.Duration,
	logger *slog.Logger,
) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		attempted, err := authority.RenewIfDue()
		switch {
		case err != nil:
			logger.ErrorContext(ctx, "renew self-signed server certificate", "component", "tls", "error", err)
		case attempted:
			logger.InfoContext(ctx, "renewed self-signed server certificate", "component", "tls")
		}
	}
}

// validateLayout checks the directories of the installation at startup.
// Paths are compared after scheduledbackup.ResolvePath. The operator
// deletes the authority directory to replace the authority, so nothing else
// can live there. It returns the target of the scheduled Backup, or nil
// when the scheduled Backup is off.
func validateLayout(config Config, attachmentsDir string) (*scheduledbackup.Target, error) {
	if config.Backup.Dir != "" {
		// Validate also checks the tls name of the data directory.
		target, err := scheduledbackup.Validate(scheduledbackup.ValidateInput{
			Settings:       config.Backup,
			DataDir:        config.DataDir,
			AttachmentsDir: attachmentsDir,
			UID:            os.Geteuid(),
		})
		if err != nil {
			return nil, fmt.Errorf("scheduled Backup: %w", err)
		}
		return &target, nil
	}
	if !config.TLSSelfSigned {
		return nil, nil
	}
	dataDir, err := scheduledbackup.ResolvePath(config.DataDir)
	if err != nil {
		return nil, fmt.Errorf("data directory: %w", err)
	}
	resolvedAttachments, err := scheduledbackup.ResolvePath(attachmentsDir)
	if err != nil {
		return nil, fmt.Errorf("resolve the Attachment Store: %w", err)
	}
	if err = scheduledbackup.CheckAttachmentStore(dataDir, resolvedAttachments, localtls.DirectoryName); err != nil {
		return nil, fmt.Errorf("self-signed mode: %w", err)
	}
	return nil, nil
}
