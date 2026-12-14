package server

import (
	"context"
	"encoding/json"
	"errors"
	"html"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/dotwaffle/beamers/internal/backup"
	"github.com/dotwaffle/beamers/internal/displaystream"
	"github.com/dotwaffle/beamers/internal/federation"
	"github.com/dotwaffle/beamers/internal/hostsocket"
	"github.com/dotwaffle/beamers/internal/localtls"
	"github.com/dotwaffle/beamers/internal/operations"
	"github.com/dotwaffle/beamers/internal/programcontrol"
	"github.com/dotwaffle/beamers/internal/scheduledbackup"
)

type applicationConfig struct {
	Config
	Installation    *operations.Installation
	ListenerAddress net.Addr
	DisplayStream   *displaystream.Hub
	ProgramStream   *displaystream.Hub
	ScheduleStream  *displaystream.Hub
	VotingStream    *displaystream.Hub
	// Federation is the validated registry of configured identity
	// providers. It outlives a rebuild of the routes.
	Federation *federation.Registry
	// LocalAuthority is nil unless the self-signed mode is on.
	LocalAuthority *localtls.Manager
	// ScheduledBackup is the validated Backup directory of the scheduled
	// Backup, or nil when it is off.
	ScheduledBackup *scheduledbackup.Target
	// ScheduledBackupClock and ScheduledBackupHooks are seams of the
	// scheduler. Zero values have the production behavior.
	ScheduledBackupClock scheduledbackup.Clock
	ScheduledBackupHooks scheduledbackup.Hooks
}

var errRestoreInProgress = errors.New("restore already in progress")

// application keeps probes stable while normal routes are rebuilt after Restore.
type application struct {
	config applicationConfig
	// jsonResponses counts the JSON answers that a step before the route
	// handler writes.
	jsonResponses jsonResponseCounter

	mu              sync.Mutex
	installation    *operations.Installation
	handler         *routeMux
	accepting       bool
	maintenance     bool
	maintenanceKind string
	restoring       bool
	upgrade         *operations.Upgrade
	upgradeApplying bool
	rejectMutations bool
	rejectStreams   bool
	active          int
	nextRequest     uint64
	cancels         map[uint64]context.CancelCauseFunc
	persistent      map[uint64]bool
	drained         chan struct{}
	scheduleMetrics *scheduleStreamMetrics
	// closing is set when a shutdown starts, and it is never cleared. A
	// Restore or an upgrade that finishes later must not admit requests.
	closing bool
	// draining is set when the in-flight drain or a shutdown starts, and it
	// is never cleared. An admission after it keeps refusing mutations and
	// streams.
	draining bool
	// hostSocket accepts host commands. It is nil until Run creates it.
	hostSocket *hostsocket.Server
	// scheduledBackup is nil when the scheduled Backup is off. It is not
	// part of active: the request drain never waits for it.
	scheduledBackup *scheduledbackup.Scheduler
	// browserStaging keeps scheduled runs apart from browser staging. It
	// outlives the handlers that a Restore rebuilds.
	browserStaging *scheduledbackup.Exclusion
	// backupTokens are the live admissions of scheduled runs.
	// backupSections counts the open gated sections, and
	// backupSectionsDone is closed when it drops to zero.
	backupTokens       map[*backupToken]struct{}
	backupSections     int
	backupSectionsDone chan struct{}
}

func newUpgradeApplication(
	config applicationConfig,
	upgrade *operations.Upgrade,
) (*application, error) {
	jsonResponses, err := newJSONResponseCounter(config.MeterProvider)
	if err != nil {
		return nil, err
	}
	app := &application{
		config:          config,
		jsonResponses:   jsonResponses,
		maintenance:     true,
		maintenanceKind: "upgrade",
		upgrade:         upgrade,
		cancels:         make(map[uint64]context.CancelCauseFunc),
		persistent:      make(map[uint64]bool),
		drained:         closedChannel(),
		scheduleMetrics: &scheduleStreamMetrics{},
		browserStaging:  &scheduledbackup.Exclusion{},
	}
	app.scheduledBackup, _ = app.newScheduledBackup()
	app.handler = app.probeRoutes()
	app.handler.HandleFunc(
		"/admin/upgrade",
		crewRoute(),
		app.upgradePreview,
	)
	app.handler.HandleFunc(
		"/admin/upgrade/apply",
		routeContract{kind: crewInterface, recoveryLimit: 5},
		app.upgradeApply,
	)
	// A Display keeps its frame and shows Stale while the upgrade runs, so
	// its routes answer upgrade maintenance instead of 404 (ADR 0064).
	for path, contract := range map[string]routeContract{
		"/display":                displayPageRoute(),
		"/display/frame":          displayFrameRoute(),
		"/display/acknowledgment": displayAcknowledgmentRoute(),
		"/display/events":         displayEventsRoute(),
	} {
		app.handler.HandleFunc(path, contract, func(response http.ResponseWriter, request *http.Request) {
			app.serveMaintenanceFor(response, request, contract, "upgrade")
		})
	}
	// The Program control page keeps its last state and retries its
	// channel read while the upgrade runs, so its JSON routes answer
	// maintenance in the JSON form, not 404 (ADR 0062).
	for path, contract := range programJSONRouteContracts() {
		app.handler.HandleFunc(path, contract, func(response http.ResponseWriter, request *http.Request) {
			app.serveMaintenanceFor(response, request, contract, "upgrade")
		})
	}
	return app, nil
}

type applicationRequestContextKey struct{}

type applicationRequest struct {
	id       uint64
	detached bool
}

func newApplication(ctx context.Context, config applicationConfig) (*application, error) {
	if config.ScheduleStream == nil {
		var err error
		config.ScheduleStream, err = displaystream.NewProcess(displaySubscriberQueueCapacity)
		if err != nil {
			return nil, err
		}
	}
	if config.VotingStream == nil {
		var err error
		config.VotingStream, err = displaystream.NewProcess(displaySubscriberQueueCapacity)
		if err != nil {
			return nil, err
		}
	}
	jsonResponses, err := newJSONResponseCounter(config.MeterProvider)
	if err != nil {
		return nil, err
	}
	found := &application{
		config:          config,
		jsonResponses:   jsonResponses,
		installation:    config.Installation,
		accepting:       config.Installation.StartupError() == nil,
		cancels:         make(map[uint64]context.CancelCauseFunc),
		persistent:      make(map[uint64]bool),
		drained:         closedChannel(),
		scheduleMetrics: &scheduleStreamMetrics{},
		browserStaging:  &scheduledbackup.Exclusion{},
	}
	scheduler, err := found.newScheduledBackup()
	if err != nil {
		return nil, err
	}
	found.scheduledBackup = scheduler
	handler, err := found.buildHandler(ctx, config.Installation)
	if err != nil {
		return nil, err
	}
	found.handler = handler
	return found, nil
}

func (application *application) ServeHTTP(
	response http.ResponseWriter,
	request *http.Request,
) {
	application.mu.Lock()
	handler := application.handler
	contract, found := handler.contract(request)
	if !found {
		application.mu.Unlock()
		if prefersJSON(request) {
			application.countJSONRefusal(request, jsonCodeNotFound)
			writeJSONNotFound(response, request)
			return
		}
		http.NotFound(response, request)
		return
	}
	if contract.kind == probeInterface {
		application.mu.Unlock()
		handler.ServeHTTP(response, request)
		return
	}
	if application.closing {
		// The shutdown state is permanent. No later change of the other
		// lifecycle flags can admit a request.
		application.mu.Unlock()
		application.serveMaintenanceFor(response, request, contract, "shutdown")
		return
	}
	persistent := contract.persistent
	if application.maintenance {
		// The upgrade shell serves its routes in maintenance, also during a
		// drain. Its requests are tracked like each other request, so that
		// an apply and a shutdown wait for them before they close the
		// prepared upgrade that the requests can hold.
		if kind := application.maintenanceKind; kind != "upgrade" {
			application.mu.Unlock()
			application.serveMaintenanceFor(response, request, contract, kind)
			return
		}
	} else if (application.rejectMutations && (requestMutates(request, contract) || contract.rejectDuringDrain)) ||
		(application.rejectStreams && persistent) {
		application.mu.Unlock()
		application.serveMaintenanceFor(response, request, contract, "shutdown")
		return
	}
	if application.active == 0 {
		application.drained = make(chan struct{})
	}
	application.active++
	application.nextRequest++
	tracked := &applicationRequest{id: application.nextRequest}
	requestContext, cancel := context.WithCancelCause(request.Context())
	application.cancels[tracked.id] = cancel
	if persistent {
		application.persistent[tracked.id] = true
	}
	request = request.WithContext(context.WithValue(
		requestContext,
		applicationRequestContextKey{},
		tracked,
	))
	application.mu.Unlock()
	defer func() {
		cancel(nil)
		application.mu.Lock()
		if !tracked.detached {
			delete(application.cancels, tracked.id)
			delete(application.persistent, tracked.id)
			application.finishRequestLocked()
		}
		application.mu.Unlock()
	}()
	handler.ServeHTTP(response, request)
}

func (application *application) readiness(
	response http.ResponseWriter,
	request *http.Request,
) {
	if !probeMethodAllowed(response, request) {
		return
	}
	setProbeHeaders(response)
	application.mu.Lock()
	accepting := application.accepting
	installation := application.installation
	application.mu.Unlock()
	if !accepting || installation == nil {
		http.Error(response, "not ready", http.StatusServiceUnavailable)
		return
	}
	probeContext, cancel := context.WithTimeout(request.Context(), 2*time.Second)
	defer cancel()
	if err := installation.Ready(probeContext); err != nil {
		application.config.Logger.LogAttrs(
			request.Context(),
			slog.LevelError,
			"readiness storage probe failed",
			slog.String("component", "storage"),
			slog.Any("error", err),
		)
		http.Error(response, "not ready", http.StatusServiceUnavailable)
		return
	}
	recovered, err := installation.Recover(probeContext)
	if err != nil {
		application.config.Logger.LogAttrs(
			request.Context(),
			slog.LevelError,
			"storage recovery flush failed",
			slog.String("component", "storage"),
			slog.Any("error", err),
		)
		http.Error(response, "not ready", http.StatusServiceUnavailable)
		return
	}
	if recovered {
		application.config.Logger.InfoContext(
			request.Context(),
			"persisted degraded Emergency Alert evidence",
			"component", "storage",
		)
		application.config.DisplayStream.Notify()
	}
	response.WriteHeader(http.StatusOK)
	_, _ = response.Write([]byte("ready\n"))
}

func (application *application) contract(
	request *http.Request,
) (routeContract, bool) {
	application.mu.Lock()
	handler := application.handler
	application.mu.Unlock()
	return handler.contract(request)
}

func (application *application) cancelPreparedRestore(
	ctx context.Context,
	journalPath string,
) error {
	return application.runRestoreMaintenance(ctx, func() error {
		return backup.CancelPreparedRestore(ctx, journalPath)
	})
}

func (application *application) runRestoreMaintenance(
	ctx context.Context,
	operation func() error,
) error {
	installation, err := application.beginRestore(ctx)
	if err != nil {
		return err
	}
	// The installation lock is released next, so stop the host socket first.
	application.closeHostSocket()
	if err = installation.Close(); err != nil {
		application.setUnavailable(installation)
		return err
	}
	operationErr := operation()
	reopened, openErr := operations.OpenInstallationWithConfig(ctx, application.openConfig())
	if openErr != nil {
		application.setUnavailable(nil)
		return errors.Join(operationErr, openErr)
	}
	handler, buildErr := application.buildHandler(ctx, reopened)
	if buildErr != nil {
		application.setUnavailable(reopened)
		return errors.Join(operationErr, buildErr)
	}

	application.mu.Lock()
	if application.closing {
		// A shutdown started during the Restore. It has taken the old
		// installation, so close the new one here and admit nothing.
		application.restoring = false
		application.mu.Unlock()
		return errors.Join(operationErr, reopened.Close())
	}
	application.installation = reopened
	application.handler = handler
	// No acknowledgment proof issued before the Restore verifies after it.
	application.config.DisplayStream.RotateProofEpoch()
	application.maintenance = false
	application.maintenanceKind = ""
	application.restoring = false
	application.accepting = reopened.StartupError() == nil
	application.rejectMutations = application.draining
	application.rejectStreams = application.draining
	application.startTimedRevealsLocked()
	application.config.DisplayStream.Notify()
	application.config.ScheduleStream.Notify()
	application.mu.Unlock()
	// The Restore replaced the data directory, and the socket file with it.
	application.listenForHostCommands(context.WithoutCancel(ctx))
	return operationErr
}

func (application *application) beginRestore(
	ctx context.Context,
) (*operations.Installation, error) {
	application.mu.Lock()
	if application.closing {
		application.mu.Unlock()
		return nil, errApplicationClosing
	}
	if application.restoring {
		application.mu.Unlock()
		return nil, errRestoreInProgress
	}
	application.restoring = true
	application.maintenance = true
	application.maintenanceKind = "restore"
	application.accepting = false
	application.detachRequestLocked(ctx)
	for _, cancel := range application.cancels {
		cancel(errors.New("installation entering Restore maintenance"))
	}
	drained := application.drained
	backupSections := application.closeBackupGateLocked()
	installation := application.installation
	// The Restore closes this installation, which joins the reconciler.
	application.stopTimedRevealsLocked()
	application.mu.Unlock()
	// Wait for the requests and for the gated section of a scheduled run.
	// A scheduled run outside a section is canceled and does not wait.
	if waitClosed(ctx, drained) && waitClosed(ctx, backupSections) {
		return installation, nil
	}
	application.mu.Lock()
	application.restoring = false
	if application.closing {
		// A shutdown started. Its state stays.
		application.mu.Unlock()
		return nil, context.Cause(ctx)
	}
	application.maintenance = false
	application.maintenanceKind = ""
	application.accepting = installation != nil && installation.StartupError() == nil
	application.rejectMutations = application.draining
	application.rejectStreams = application.draining
	application.startTimedRevealsLocked()
	application.mu.Unlock()
	return nil, context.Cause(ctx)
}

// detachRequestLocked ends the tracking of the request that ctx belongs
// to, if any. A Restore or an apply that runs inside a request calls it
// before it waits for the drain, so that it does not wait for itself. A
// shutdown does not cancel or wait for the detached request. The caller
// holds application.mu.
func (application *application) detachRequestLocked(ctx context.Context) {
	current, ok := ctx.Value(applicationRequestContextKey{}).(*applicationRequest)
	if !ok {
		return
	}
	if _, tracked := application.cancels[current.id]; !tracked {
		return
	}
	current.detached = true
	delete(application.cancels, current.id)
	delete(application.persistent, current.id)
	application.finishRequestLocked()
}

// waitClosed waits until done is closed or ctx is done. It reports
// whether done closed.
func waitClosed(ctx context.Context, done <-chan struct{}) bool {
	select {
	case <-done:
		return true
	case <-ctx.Done():
		return false
	}
}

// applyUpgrade applies a prepared upgrade. A test replaces it to reach the
// upgrade admission without a schema change.
var applyUpgrade = func(
	ctx context.Context,
	upgrade *operations.Upgrade,
	approval operations.UpgradeApproval,
) (operations.UpgradeResult, error) {
	return upgrade.Apply(ctx, approval)
}

// waitShutdownDrain is the wait of a shutdown for the tracked requests. A
// test replaces it to see when the shutdown starts to wait.
var waitShutdownDrain = waitClosed

// errApplicationClosing means a shutdown started, so no Restore and no
// upgrade can begin.
var errApplicationClosing = errors.New("the service is shutting down")

func (application *application) finishRequestLocked() {
	application.active--
	if application.active == 0 {
		close(application.drained)
	}
}

func (application *application) setUnavailable(installation *operations.Installation) {
	application.mu.Lock()
	application.installation = installation
	application.accepting = false
	application.maintenance = true
	application.maintenanceKind = "restore"
	application.restoring = false
	application.rejectMutations = true
	application.rejectStreams = true
	application.mu.Unlock()
}

func (application *application) applyPreparedUpgrade(
	ctx context.Context,
	approval operations.UpgradeApproval,
) (operations.UpgradeResult, error) {
	application.mu.Lock()
	if application.closing {
		application.mu.Unlock()
		return operations.UpgradeResult{}, errApplicationClosing
	}
	if application.upgradeApplying || application.upgrade == nil {
		application.mu.Unlock()
		return operations.UpgradeResult{}, errors.New("upgrade is not available")
	}
	// From here, each new upgrade request refuses. A request admitted
	// before can hold the prepared upgrade and its authentication service,
	// and the upgrade closes them. So wait for those requests, but not for
	// the request of this apply.
	application.upgradeApplying = true
	application.detachRequestLocked(ctx)
	drained := application.drained
	backupSections := application.closeBackupGateLocked()
	application.mu.Unlock()
	if waitClosed(ctx, drained) {
		waitClosed(ctx, backupSections)
	}
	application.mu.Lock()
	// A wait can return on its channel although ctx ended at the same time,
	// so check ctx here, under the lock, before the apply takes the upgrade.
	if cause := context.Cause(ctx); cause != nil {
		application.upgradeApplying = false
		application.mu.Unlock()
		return operations.UpgradeResult{}, cause
	}
	if application.closing {
		// A shutdown started during the wait. The prepared upgrade stays in
		// the application, and the shutdown closes it.
		application.upgradeApplying = false
		application.mu.Unlock()
		return operations.UpgradeResult{}, errApplicationClosing
	}
	upgrade := application.upgrade
	application.upgrade = nil
	application.mu.Unlock()

	// The upgrade can release the installation lock, on a failure and when
	// the installation opens again. Stop the host socket first. A completed
	// upgrade starts it again.
	application.closeHostSocket()
	result, err := applyUpgrade(ctx, upgrade, approval)
	// Log here, so that the HTTP apply and the automatic upgrade both
	// report a failed database that the rollback kept.
	logFailedDatabaseKept(ctx, application.config.Logger, result)
	if errors.Is(err, operations.ErrUpgradeNotStarted) {
		// The upgrade kept the installation lock and changed nothing, so
		// the application holds the prepared upgrade again.
		return result, errors.Join(err, application.returnPreparedUpgrade(upgrade))
	}
	if err != nil {
		application.mu.Lock()
		application.upgradeApplying = false
		application.mu.Unlock()
		return result, err
	}
	reopened, err := operations.OpenInstallationWithConfig(ctx, application.openConfig())
	if err != nil {
		application.mu.Lock()
		application.upgradeApplying = false
		application.mu.Unlock()
		return result, err
	}
	handler, err := application.buildHandler(ctx, reopened)
	if err != nil {
		err = errors.Join(err, reopened.Close())
		application.mu.Lock()
		application.upgradeApplying = false
		application.mu.Unlock()
		return result, err
	}
	application.mu.Lock()
	if application.closing {
		// A shutdown started during the upgrade. Admit nothing.
		application.upgradeApplying = false
		application.mu.Unlock()
		return result, reopened.Close()
	}
	application.installation = reopened
	application.handler = handler
	application.accepting = true
	application.maintenance = false
	application.maintenanceKind = ""
	application.upgradeApplying = false
	application.rejectMutations = application.draining
	application.rejectStreams = application.draining
	application.startTimedRevealsLocked()
	application.mu.Unlock()
	application.listenForHostCommands(context.WithoutCancel(ctx))
	// The upgrade application starts with no installation, so the
	// scheduler starts here.
	application.startScheduledBackup() //nolint:contextcheck // The scheduled Backup follows the application, not the upgrade request.
	return result, nil
}

// returnPreparedUpgrade gives a prepared upgrade back to the application
// after an apply that did not start. After a shutdown starts, this function
// closes the upgrade, because the shutdown can have read the field already.
func (application *application) returnPreparedUpgrade(upgrade *operations.Upgrade) error {
	application.mu.Lock()
	application.upgradeApplying = false
	if !application.closing {
		application.upgrade = upgrade
		application.mu.Unlock()
		return nil
	}
	application.mu.Unlock()
	return upgrade.Close()
}

// Close stops the application inside one shutdown budget of its own. A
// shutdown with a deadline calls shutdown directly.
func (application *application) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), application.config.ShutdownTimeout)
	defer cancel()
	return application.shutdown(ctx)
}

// shutdown is the one shutdown path of the application: the context
// cancel, a listener failure, and Close. It closes the gates, cancels the
// tracked requests and the scheduled Backup, waits for them until ctx ends,
// and then releases storage. A scheduled run that is blocked on the Backup
// directory when ctx ends is left behind.
func (application *application) shutdown(ctx context.Context) error {
	application.beginShutdown()
	// Close the host socket while this process still owns the installation.
	// After the lock is released, the path can belong to a later service.
	var socketErr error
	if application.hostSocket != nil {
		socketErr = application.hostSocket.Close()
	}
	// A shutdown after a serve failure reaches this point without a drain.
	// The shutdown canceled each tracked request, so wait for them to return
	// before storage closes under them.
	application.mu.Lock()
	active, drained := application.active, application.drained
	application.mu.Unlock()
	if active > 0 {
		waitShutdownDrain(ctx, drained)
	}
	application.mu.Lock()
	reconciling := application.installation
	application.mu.Unlock()
	if err := reconciling.WaitTimedReveals(ctx); err != nil && application.config.Logger != nil {
		application.config.Logger.Warn(
			"timed Reveal reconciler left behind at shutdown",
			slog.String("component", "program"),
			slog.String("error", err.Error()),
		)
	}
	if err := application.stopScheduledBackup(ctx); err != nil && application.config.Logger != nil {
		application.config.Logger.Warn(
			"scheduled Backup left behind at shutdown",
			slog.String("component", "backup"),
			slog.String("error", err.Error()),
		)
	}
	application.mu.Lock()
	installation := application.installation
	application.installation = nil
	upgrade := application.upgrade
	application.upgrade = nil
	application.mu.Unlock()
	var installationErr error
	if installation != nil {
		installationErr = installation.Close()
	}
	return errors.Join(socketErr, installationErr, upgrade.Close())
}

func (application *application) beginShutdown() {
	application.mu.Lock()
	defer application.mu.Unlock()
	application.closing = true
	application.draining = true
	application.accepting = false
	application.maintenance = true
	application.maintenanceKind = "shutdown"
	application.rejectMutations = true
	application.rejectStreams = true
	application.stopTimedRevealsLocked()
	for _, cancel := range application.cancels {
		cancel(errors.New("application closing"))
	}
	// The sections that are open end soon: their run is canceled. The
	// shutdown waits for them when it joins the scheduler.
	application.closeBackupGateLocked()
	application.scheduledBackup.Stop()
}

func (application *application) beginInFlightDrain() (int, <-chan struct{}) {
	application.mu.Lock()
	defer application.mu.Unlock()
	application.draining = true
	application.rejectMutations = true
	application.rejectStreams = true
	application.stopTimedRevealsLocked()
	for id := range application.persistent {
		if cancel := application.cancels[id]; cancel != nil {
			cancel(errors.New("persistent stream closing"))
		}
	}
	return application.active, application.drained
}

// Test seams for the timed Reveal reconciler. A test replaces them to see
// when the application starts and stops it.
var (
	startTimedReveals = (*operations.Installation).StartTimedReveals
	stopTimedReveals  = (*operations.Installation).StopTimedReveals
)

// startTimedRevealsLocked starts the timed Reveal reconciler of the admitted
// installation. The caller holds application.mu. It starts nothing during a
// shutdown, a drain, or maintenance, or for an installation that failed to
// start.
func (application *application) startTimedRevealsLocked() {
	installation := application.installation
	if application.closing || application.draining || application.maintenance ||
		installation == nil || installation.StartupError() != nil {
		return
	}
	config := application.openConfig()
	startTimedReveals(installation, programcontrol.TimedRevealConfig{
		Logger: config.Logger, MeterProvider: config.MeterProvider,
	})
}

// stopTimedRevealsLocked stops the timed Reveal reconciler of the admitted
// installation and does not wait. The caller holds application.mu.
func (application *application) stopTimedRevealsLocked() {
	if application.installation != nil {
		stopTimedReveals(application.installation)
	}
}

func (application *application) withdrawReadiness() (int, <-chan struct{}) {
	application.mu.Lock()
	defer application.mu.Unlock()
	application.accepting = false
	return application.active, application.drained
}

func requestMutates(request *http.Request, contract routeContract) bool {
	if request.Method == http.MethodGet {
		return contract.mutatesOnRead
	}
	return request.Method != http.MethodHead
}

func (application *application) openConfig() operations.OpenConfig {
	config := operations.OpenConfig{
		DataDir: application.config.DataDir, AttachmentsDir: application.config.AttachmentsDir,
		NotifyDisplays: application.config.DisplayStream.Notify,
		NotifySchedule: application.config.ScheduleStream.Notify,
		SchedulePosition: func() uint64 {
			return application.config.ScheduleStream.Cursor().Position
		},
		// Both cursors only ever advance, so their sum advances whenever either
		// stream reports a change the Crew Rundown can show.
		RundownPosition: func() uint64 {
			return application.config.DisplayStream.Cursor().Position +
				application.config.ScheduleStream.Cursor().Position
		},
		NotifyProgram: application.config.ProgramStream.Notify,
		NotifyVoting:  application.config.VotingStream.Notify,
		Logger:        application.config.Logger,
	}
	if application.config.Telemetry != nil && application.config.Telemetry.Enabled() {
		config.TracerProvider = application.config.TracerProvider
		config.MeterProvider = application.config.MeterProvider
	}
	return config
}

// serveMaintenanceFor counts the JSON answer of a lifecycle refusal, then
// writes it.
func (application *application) serveMaintenanceFor(
	response http.ResponseWriter,
	request *http.Request,
	contract routeContract,
	kind string,
) {
	if contract.jsonErrors {
		application.countJSONRefusal(request, jsonCodeMaintenance)
	}
	serveMaintenanceFor(response, request, contract, kind)
}

// countJSONRefusal counts a JSON answer that the application or
// protectInterfaces writes before the route handler runs.
func (application *application) countJSONRefusal(request *http.Request, code string) {
	application.mu.Lock()
	handler, responses := application.handler, application.jsonResponses
	application.mu.Unlock()
	route := jsonUnmatchedRoute
	if handler != nil {
		if pattern := handler.pattern(request); pattern != "" {
			route = pattern
		}
	}
	responses.add(request.Context(), route, request.Method, code)
}

// serveMaintenanceFor refuses a request during a shutdown, a maintenance
// cycle or a drain. A JSON route gets the JSON form with the code
// maintenance, also for GET; every other route gets serveMaintenance.
func serveMaintenanceFor(
	response http.ResponseWriter,
	request *http.Request,
	contract routeContract,
	kind string,
) {
	if !contract.jsonErrors {
		serveMaintenance(response, request, kind)
		return
	}
	if kind == "" {
		kind = "restore"
	}
	response.Header().Set("Retry-After", "1")
	response.Header().Set("X-Beamers-Maintenance", kind)
	writeJSONError(response, http.StatusServiceUnavailable, jsonError{
		Code: jsonCodeMaintenance, Message: "maintenance in progress",
		RequestID: requestIDFrom(request),
	})
}

func serveMaintenance(
	response http.ResponseWriter,
	request *http.Request,
	kind string,
) {
	if kind == "" {
		kind = "restore"
	}
	response.Header().Set("Cache-Control", "no-store")
	response.Header().Set("Retry-After", "1")
	response.Header().Set("X-Beamers-Maintenance", kind)
	if request.Method != http.MethodGet && request.Method != http.MethodHead {
		http.Error(response, "maintenance in progress", http.StatusServiceUnavailable)
		return
	}
	response.Header().Set("Content-Type", "text/html; charset=utf-8")
	response.WriteHeader(http.StatusServiceUnavailable)
	if request.Method == http.MethodHead {
		return
	}
	_, _ = response.Write([]byte(`<!doctype html>
<html lang="en">
<head><meta charset="utf-8"><meta name="viewport" content="width=device-width">
<meta http-equiv="refresh" content="1">
<title>Beamers maintenance</title></head>
<body><main><h1>Installation maintenance</h1>
<p>Maintenance state: <strong>` + html.EscapeString(kind) + `</strong></p>
<p role="status">Beamers will return to this page when storage is ready.</p></main>
</body></html>`))
}

func closedChannel() chan struct{} {
	found := make(chan struct{})
	close(found)
	return found
}

func (application *application) buildHandler(
	ctx context.Context,
	installation *operations.Installation,
) (*routeMux, error) {
	mux := application.probeRoutes()
	if startupErr := installation.StartupError(); startupErr != nil {
		mux.HandleFunc("/diagnostics", crewRoute(), func(
			response http.ResponseWriter,
			request *http.Request,
		) {
			if !probeMethodAllowed(response, request) {
				return
			}
			if !requestIsLocal(request) {
				http.NotFound(response, request)
				return
			}
			detail := strings.ToValidUTF8(startupErr.Error(), "")
			if len(detail) > 512 {
				detail = strings.ToValidUTF8(detail[:512], "")
			}
			storage := "unavailable"
			switch {
			case errors.Is(startupErr, operations.ErrUninitialized):
				storage = "uninitialized"
			case errors.Is(startupErr, operations.ErrUnsupportedSchema):
				storage = "unsupported_schema"
			}
			body, err := json.Marshal(map[string]string{
				"mode": "recovery", "storage": storage, "detail": detail,
			})
			if err != nil {
				http.Error(response, "diagnostics unavailable", http.StatusInternalServerError)
				return
			}
			response.Header().Set("Cache-Control", "no-store")
			response.Header().Set("Content-Type", "application/json")
			_, _ = response.Write(append(body, '\n'))
		})
		// Recovery mode deliberately exposes only local diagnostics and stable probes.
		return mux, nil //nolint:nilerr // StartupError selects the restricted handler.
	}
	if err := installation.RecordInterfaceModes(
		ctx,
		application.config.InsecureCrew,
		application.config.InsecureDisplay,
	); err != nil {
		return nil, err
	}
	diagnostics := registerDiagnosticsRoutes(
		mux,
		installation.Authentication(),
		installation,
		installation.Displays(),
		application.config.DisplayStream,
		application.config.ProgramStream,
		application.config.ScheduleStream,
		application.config.VotingStream,
		application.scheduleMetrics,
		application.config.Telemetry,
		application.config.Logger,
		application.config.ListenerAddress,
		application.config.DataDir,
		application.config.AttachmentsDir,
		application.config.MeterProvider,
		application.config.LocalAuthority,
		application.scheduledBackup,
	)
	if application.config.EnablePprof {
		registerPprofRoutes(mux, pprofGuardInput{
			Authentication:  installation.Authentication(),
			Logger:          application.config.Logger,
			ListenerAddress: application.config.ListenerAddress,
		})
	}
	authenticationLimiter := newAuthFailureLimiter(time.Now, application.config.Logger)
	registerAuthenticationRoutes(
		mux,
		installation.Authentication(),
		application.config.Logger,
		application.config.ListenerAddress,
		authenticationLimiter,
	)
	registerFederationRoutes(
		mux,
		installation.Authentication(),
		application.config.Federation,
		authenticationLimiter,
		application.config.Logger,
	)
	var sceneID *federation.PublicProvider
	if provider, found := application.config.Federation.Provider("sceneid"); found {
		public := provider.Public()
		sceneID = &public
	}
	if err := registerFrontendRoutes(
		mux,
		installation.Authentication(),
		authenticationLimiter,
		installation.RundownQueries(),
		installation.Events(),
		application.config.Logger,
		sceneID,
	); err != nil {
		return nil, err
	}
	registerThemeRoutes(
		mux,
		installation.Authentication(),
		installation.Themes(),
		installation.EventThemes(),
		application.config.Logger,
	)
	registerPlanningRoutes(
		mux,
		installation.Authentication(),
		installation.Events(),
		installation.Attachments(),
		installation.RundownCommands(),
		installation.RundownQueries(),
		installation.SessionControl(),
		application.config.Logger,
	)
	registerAdministrationRoutes(
		mux,
		installation.Authentication(),
		installation.Events(),
		installation.Activation(),
		installation.RundownQueries(),
		application.config.Logger,
		authenticationLimiter,
	)
	registerVotingRoutes(
		mux,
		installation.Authentication(),
		installation.Events(),
		installation.Voting(),
		authenticationLimiter,
		application.config.VotingStream,
		application.config.Logger,
	)
	registerOperationRoutes(
		mux,
		installation.Authentication(),
		installation.Activation(),
		installation.Events(),
		installation.RundownQueries(),
		installation.SessionControl(),
		installation.Competition(),
		installation.Displays(),
		application.config.DisplayStream,
		installation.ScheduleBaselineQueries(),
		installation.ScheduleBaselineCommands(),
		application.config.Logger,
	)
	registerControlRoutes(
		mux,
		installation.Authentication(),
		installation.Events(),
		installation.RundownQueries(),
		installation.Overrides(),
		application.config.DisplayStream,
		application.config.BuildVersion,
		application.config.Logger,
	)
	registerEntryRoutes(
		mux,
		installation.Authentication(),
		installation.Competition(),
		installation.Presentation(),
		installation.Voting(),
		installation.Attachments(),
		installation.ProgramControl(),
		installation.Events(),
		installation.RundownQueries(),
		application.config.Logger,
		authenticationLimiter,
	)
	registerResultsFrontendRoutes(
		mux,
		installation.Authentication(),
		installation.Results(),
		application.config.Logger,
	)
	archives := registerBackupRoutes(
		mux,
		installation,
		application.config.DataDir,
		application.config.AttachmentsDir,
		backupConfiguration(application.config.Config),
		application.cancelPreparedRestore,
		application.config.Logger,
		application.config.ListenerAddress,
		application.browserStaging,
	)
	registerInstallationFrontendRoutes(mux, diagnostics, archives)
	registerFinalFilesRoutes(
		mux,
		installation,
		application.config.Logger,
		application.config.ListenerAddress,
	)
	registerEventRoutes(
		mux,
		installation.Authentication(),
		installation.Events(),
		application.config.Logger,
		application.config.ListenerAddress,
	)
	registerAttachmentRoutes(
		mux,
		installation.Authentication(),
		installation.Attachments(),
		application.config.Logger,
		application.config.ListenerAddress,
	)
	registerOverrideRoutes(
		mux,
		installation.Authentication(),
		installation.Overrides(),
		application.config.BuildVersion,
		application.config.Logger,
		application.config.ListenerAddress,
	)
	registerScheduleRoutes(
		mux,
		installation.Authentication(),
		installation.Events(),
		installation.Schedule(),
		installation.Competition(),
		installation.Presentation(),
		installation.Voting(),
		application.config.ScheduleStream,
		application.scheduleMetrics,
		application.config.Logger,
	)
	registerDisplayRoutes(
		mux,
		installation.Authentication(),
		installation.Displays(),
		application.config.DisplayStream,
		application.config.BuildVersion,
		application.config.Logger,
		application.config.ListenerAddress,
	)
	if err := registerDisplayFrameRoutes(
		mux,
		installation.Displays(),
		application.config.DisplayStream,
		application.config.Logger,
		application.config.ListenerAddress,
		application.config.MeterProvider,
	); err != nil {
		return nil, err
	}
	registerResultsRoutes(
		mux,
		installation.Authentication(),
		installation.Events(),
		installation.Results(),
		application.config.Logger,
	)
	if err := registerProgramControlRoutes(
		mux,
		installation.Authentication(),
		installation.ProgramControl(),
		installation.Displays(),
		application.config.DisplayStream,
		application.config.ProgramStream,
		application.config.ListenerAddress,
		application.config.MeterProvider,
		application.config.BuildVersion,
		application.config.Logger,
	); err != nil {
		return nil, err
	}
	mux.handler = requireCompatibleClientBuild(application.config.BuildVersion, mux.handler)
	return mux, nil
}

func (application *application) probeRoutes() *routeMux {
	mux := newRouteMux()
	mux.HandleFunc("/livez", probeRoute(), liveness)
	mux.HandleFunc("/readyz", probeRoute(), application.readiness)
	return mux
}
