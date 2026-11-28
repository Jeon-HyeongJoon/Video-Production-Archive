package controlruntime

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"videoarchive/internal/adapter/bootconfig"
	"videoarchive/internal/adapter/ffprobe"
	"videoarchive/internal/adapter/httparchivist"
	"videoarchive/internal/adapter/httpcontrol"
	"videoarchive/internal/adapter/httpmcp"
	"videoarchive/internal/adapter/httpworker"
	"videoarchive/internal/adapter/notificationsse"
	"videoarchive/internal/adapter/ossecret"
	"videoarchive/internal/adapter/sqlitearchiveintake"
	"videoarchive/internal/adapter/sqlitearchiveorganization"
	"videoarchive/internal/adapter/sqlitearchiveworkspace"
	"videoarchive/internal/adapter/sqlitearchivist"
	"videoarchive/internal/adapter/sqlitecatalog"
	"videoarchive/internal/adapter/sqlitecommand"
	"videoarchive/internal/adapter/sqliteevidence"
	"videoarchive/internal/adapter/sqlitestorage"
	"videoarchive/internal/adapter/windowstask"
	"videoarchive/internal/adapter/windowsvolume"
	"videoarchive/internal/application/archiveintake"
	"videoarchive/internal/application/archiveintakeworkspace"
	"videoarchive/internal/application/archiveorganization"
	"videoarchive/internal/application/archivepreservation"
	"videoarchive/internal/application/archivetranscription"
	"videoarchive/internal/application/archivework"
	"videoarchive/internal/application/archiveworkspace"
	"videoarchive/internal/application/archivistadvisory"
	"videoarchive/internal/application/archivistcontrol"
	"videoarchive/internal/application/archivisthostactivation"
	"videoarchive/internal/application/capability"
	"videoarchive/internal/application/dispatchcoordinator"
	"videoarchive/internal/application/jobcontrol"
	"videoarchive/internal/application/systemstatus"
	"videoarchive/internal/application/workdiagnostics"
	"videoarchive/internal/application/workercapacity"
	"videoarchive/internal/application/workercontrol"
	"videoarchive/internal/application/workrecovery"
	"videoarchive/internal/core/archive"
	"videoarchive/internal/core/archiverun"
	"videoarchive/internal/core/archivistruntime"
	"videoarchive/internal/core/asset"
	"videoarchive/internal/core/command"
	"videoarchive/internal/core/job"
	"videoarchive/internal/core/mediaanalysis"
	"videoarchive/internal/core/notification"
	"videoarchive/internal/core/security"
	"videoarchive/internal/core/vocabulary"
	"videoarchive/internal/core/worker"
)

type SecretResolver interface {
	Resolve(reference string) (string, error)
}

type Dependencies struct {
	Secrets                SecretResolver
	Now                    func() time.Time
	ArchiveIntakeAnalyzers archiveorganization.AnalyzerFactory
	ArchivistHostStarter   archivisthostactivation.Starter
}

type credentialVerifier struct {
	resolver SecretResolver
}

func (verifier credentialVerifier) Verify(_ string, credentialReference, presentedCredential string) bool {
	want, err := verifier.resolver.Resolve(credentialReference)
	return err == nil && want != "" && len(want) == len(presentedCredential) &&
		subtle.ConstantTimeCompare([]byte(want), []byte(presentedCredential)) == 1
}

type Runtime struct {
	evidence               *sqliteevidence.Store
	configuration          bootconfig.Configuration
	catalog                *sqlitecatalog.Store
	archiveWorkspace       *sqlitearchiveworkspace.Store
	commands               *sqlitecommand.Store
	organization           *sqlitearchiveorganization.Store
	storage                *sqlitestorage.Repository
	archivistRuntime       *sqlitearchivist.Store
	archiveIntake          *sqlitearchiveintake.Repository
	archivists             *archivistcontrol.Service
	archiveIntakeWorkspace *archiveintakeworkspace.Service
	archiveTranscriptions  *archivetranscription.Service
	now                    func() time.Time
	workDiagnostics        *workdiagnostics.Service
	workRecovery           *workrecovery.Service
	archivistAdvisories    *archivistadvisory.Service
	advisorySignal         chan struct{}
	workerExecution        *workercontrol.Service
	handler                *httpcontrol.Handler
	mcpHandler             *httpmcp.Handler
	backgroundCancel       context.CancelFunc
	backgroundWait         sync.WaitGroup
}

func Open(ctx context.Context, configuration bootconfig.Configuration, version string) (*Runtime, error) {
	return OpenWithDependencies(ctx, configuration, version, Dependencies{Secrets: ossecret.New(), Now: time.Now})
}

func OpenWithDependencies(ctx context.Context, configuration bootconfig.Configuration, version string, dependencies Dependencies) (*Runtime, error) {
	if dependencies.Secrets == nil || dependencies.Now == nil {
		return nil, errors.New("control runtime dependencies are incomplete")
	}
	if err := os.MkdirAll(filepath.Dir(configuration.DatabasePath), 0o750); err != nil {
		return nil, fmt.Errorf("create database directory: %w", err)
	}
	catalogStore, err := sqlitecatalog.Open(configuration.DatabasePath)
	if err != nil {
		return nil, err
	}
	runtime := &Runtime{configuration: configuration, catalog: catalogStore, now: dependencies.Now}
	fail := func(cause error) (*Runtime, error) {
		runtime.Close()
		return nil, cause
	}
	archiveWorkspaceStore, err := sqlitearchiveworkspace.Open(configuration.DatabasePath)
	if err != nil {
		return fail(err)
	}
	runtime.archiveWorkspace = archiveWorkspaceStore
	commandStore, err := sqlitecommand.Open(configuration.DatabasePath)
	if err != nil {
		return fail(err)
	}
	runtime.commands = commandStore
	runtime.evidence, err = sqliteevidence.Open(configuration.DatabasePath)
	if err != nil {
		return fail(err)
	}
	organizationStore, err := sqlitearchiveorganization.Open(configuration.DatabasePath)
	if err != nil {
		return fail(err)
	}
	runtime.organization = organizationStore
	archiveIntakeRepository, err := sqlitearchiveintake.Open(configuration.DatabasePath)
	if err != nil {
		return fail(err)
	}
	runtime.archiveIntake = archiveIntakeRepository
	storageRepository, err := sqlitestorage.Open(configuration.DatabasePath)
	if err != nil {
		return fail(err)
	}
	runtime.storage = storageRepository
	archivistRuntimeStore, err := sqlitearchivist.Open(configuration.DatabasePath)
	if err != nil {
		return fail(err)
	}
	runtime.archivistRuntime = archivistRuntimeStore
	for _, topology := range configuration.Storages {
		if err := storageRepository.Register(ctx, topology); err != nil {
			return fail(err)
		}
	}
	queries, err := archiveworkspace.NewQueryService(archiveWorkspaceStore)
	if err != nil {
		return fail(err)
	}
	queries.SetStepObservationReader(commandStore)
	jobHandler, err := job.NewHandler(dependencies.Now)
	if err != nil {
		return fail(err)
	}
	executor := command.NewAuthorizedCreatingExecutor(commandStore, func(envelope command.Envelope) error {
		if envelope.Actor.Type == vocabulary.ActorSystem && envelope.Actor.ID == "archive-intake-coordinator" && envelope.RequestedVia == "APPLICATION" {
			return nil
		}
		if envelope.Actor.Type == vocabulary.ActorSystem && envelope.Actor.ID == archivetranscription.CoordinatorActorID && envelope.RequestedVia == "APPLICATION" {
			return nil
		}
		if !security.Authorize(security.Request{
			ActorType: envelope.Actor.Type, Role: security.Operator, Action: security.Process,
			AuthMode:           configuration.Access.Mode,
			ArchivistMCPDirect: envelope.Actor.Type == command.ArchivistActor && envelope.RequestedVia == "mcp",
		}) {
			return errors.New("job command is not authorized")
		}
		return nil
	}, jobHandler.Handle)
	observedJobs, err := capability.NewCommandObserver(executor, runtime.evidence, true)
	if err != nil {
		return fail(err)
	}
	jobCommands, err := jobcontrol.New(observedJobs, commandStore, archiveWorkspaceStore)
	if err != nil {
		return fail(err)
	}
	if err := jobcontrol.RebuildProjections(ctx, commandStore, archiveWorkspaceStore); err != nil {
		return fail(err)
	}
	workerRegistry := worker.NewRegistry(configuration.Workers, credentialVerifier{resolver: dependencies.Secrets}, configuration.HeartbeatTTL)
	archiveIntakeSelection, err := archiveintake.NewService(archiveIntakeRepository)
	if err != nil {
		return fail(err)
	}
	resolvedFolders, err := archiveorganization.NewResolvedFolderService(coordinatorJobBus{service: jobCommands})
	if err != nil {
		return fail(err)
	}
	archiveIntakeWorkspace, err := archiveintakeworkspace.New(
		organizationStore, commandStore,
		archiveintakeworkspace.WithArchiveStateReader(commandStore),
		archiveintakeworkspace.WithIntakeSessions(archiveIntakeRepository),
		archiveintakeworkspace.WithClassificationRules(configuration.ClassificationRules),
		archiveintakeworkspace.WithInventory(archiveIntakeRepository, storageRepository, workerRegistry, dependencies.Now),
		archiveintakeworkspace.WithResolvedFolderStarter(resolvedFolders),
	)
	if err != nil {
		return fail(err)
	}
	runtime.archiveIntakeWorkspace = archiveIntakeWorkspace
	workQueries, err := archivework.NewWithFailureAcknowledgments(commandStore, queries, archiveIntakeWorkspace, dependencies.Now)
	if err != nil {
		return fail(err)
	}
	batchHandler, batchErr := archiverun.NewHandler(dependencies.Now)
	if batchErr != nil {
		return fail(batchErr)
	}
	batchExecutor := command.NewAuthorizedCreatingExecutor(commandStore, func(envelope command.Envelope) error {
		return authorizeArchiveRunEnvelope(envelope, configuration.Access.Mode)
	}, batchHandler.Handle)
	batchCommands, err := capability.NewCommandObserver(batchExecutor, runtime.evidence, false)
	if err != nil {
		return fail(err)
	}
	for _, topology := range configuration.Storages {
		if topology.Role != vocabulary.StorageSourceMedia {
			continue
		}
		workerID := sourceWorkerID(configuration.Workers, topology.StorageID)
		candidate, buildErr := archiveorganization.BuildStaticCandidate(topology, workerID, dependencies.Now())
		if buildErr != nil {
			return fail(buildErr)
		}
		if _, candidateErr := archiveIntakeRepository.Candidate(ctx, topology.VolumeID); errors.Is(candidateErr, sqlitearchiveintake.ErrRecordNotFound) {
			if saveErr := archiveIntakeRepository.SaveCandidate(ctx, candidate); saveErr != nil {
				return fail(saveErr)
			}
		} else if candidateErr != nil {
			return fail(candidateErr)
		}
	}
	var analyzerFactory archiveorganization.AnalyzerFactory
	if configuration.ArchiveOrganization != nil {
		analyzerFactory = localArchiveIntakeAnalyzerFactory{
			executable: configuration.ArchiveOrganization.FFprobe.Executable,
			version:    configuration.ArchiveOrganization.FFprobe.Version,
		}
		if dependencies.ArchiveIntakeAnalyzers != nil {
			analyzerFactory = dependencies.ArchiveIntakeAnalyzers
		}
	}
	archiveRuns, err := archiveorganization.NewStartService(
		archiveIntakeRepository, storageRepository, workerRegistry, catalogStore, organizationStore,
		coordinatorJobBus{service: jobCommands}, batchCommands, commandStore, analyzerFactory, dependencies.ArchiveIntakeAnalyzers == nil, configuration.ClassificationRules, dependencies.Now,
	)
	if err != nil {
		return fail(err)
	}
	stageOneProjection, projectionErr := archivetranscription.NewJobStageOneProjection(organizationStore, commandStore)
	if projectionErr != nil {
		return fail(projectionErr)
	}
	archiveTranscriptions, projectionErr := archivetranscription.New(commandStore, stageOneProjection, coordinatorJobBus{service: jobCommands})
	if projectionErr != nil {
		return fail(projectionErr)
	}
	runtime.archiveTranscriptions = archiveTranscriptions
	dispatcher, err := dispatchcoordinator.New(commandStore, workerRegistry, archiveWorkspaceStore, dependencies.Now, configuration.HeartbeatTTL, time.Minute)
	if err != nil {
		return fail(err)
	}
	workerCapacity, err := workercapacity.New(workerRegistry, commandStore, dependencies.Now)
	if err != nil {
		return fail(err)
	}
	if err := jobCommands.SetDispatcher(dispatcher); err != nil {
		return fail(err)
	}
	inspectionCompletion, err := archiveorganization.NewInspectionCompletionCoordinator(
		catalogStore, organizationStore, coordinatorJobBus{service: jobCommands}, commandStore,
	)
	if err != nil {
		return fail(err)
	}
	workerExecution, err := workercontrol.New(commandStore, archiveWorkspaceStore, dispatcher, dependencies.Now, inspectionCompletion)
	if err != nil {
		return fail(err)
	}
	workerExecution.SetEvidenceSink(runtime.evidence)
	runtime.workerExecution = workerExecution
	volumeInventory, err := archiveintake.NewInventoryService(archiveIntakeRepository)
	if err != nil {
		return fail(err)
	}
	workerAPI, err := httpworker.NewWithExecutionAndVolumes(workerRegistry, dependencies.Now, dispatcher, workerExecution, volumeInventory)
	if err != nil {
		return fail(err)
	}
	archivistHostRegistry := archivistruntime.NewHostRegistry(
		configuration.ArchivistHosts, credentialVerifier{resolver: dependencies.Secrets}, configuration.RuntimeHeartbeatTTL,
	)
	archivists, err := archivistcontrol.New(archivistRuntimeStore, archivistHostRegistry, dependencies.Now, configuration.ArchivistTurnLeaseTTL)
	if err != nil {
		return fail(err)
	}
	archivists.SetEvidenceSink(runtime.evidence)
	runtime.archivists = archivists
	workDiagnostics, err := workdiagnostics.New(workQueries, queries, workerCapacity, commandStore, dependencies.Now, 10*time.Minute)
	if err != nil {
		return fail(err)
	}
	runtime.workDiagnostics = workDiagnostics
	systemStatus, err := systemstatus.New(workQueries, workerCapacity, archivists, workDiagnostics, commandStore, dependencies.Now)
	if err != nil {
		return fail(err)
	}
	systemStatus.SetDestinationReaders(storageRepository, commandStore)
	systemStatus.SetCapabilityReader(sqliteevidence.ControlReader{Primary: runtime.evidence, ControlDB: configuration.DatabasePath})
	workRecovery, err := workrecovery.New(workDiagnostics, jobCommands, commandStore)
	if err != nil {
		return fail(err)
	}
	runtime.workRecovery = workRecovery
	archivistAdvisories, err := archivistadvisory.New(archivists, archiveIntakeWorkspace, workDiagnostics, archivists)
	if err != nil {
		return fail(err)
	}
	runtime.archivistAdvisories = archivistAdvisories
	runtime.advisorySignal = make(chan struct{}, 1)
	workerAPI.SetInventoryObserved(func() {
		select {
		case runtime.advisorySignal <- struct{}{}:
		default:
		}
	})
	hostStarter := dependencies.ArchivistHostStarter
	if hostStarter == nil {
		hostStarter, err = windowstask.New(configuration.ArchivistHostTasks, windowstask.OSCommandRunner{})
		if err != nil {
			return fail(err)
		}
	}
	hostActivation, err := archivisthostactivation.New(archivists, hostStarter)
	if err != nil {
		return fail(err)
	}
	archivistAPI, err := httparchivist.New(archivists)
	if err != nil {
		return fail(err)
	}
	var mcpArchiveIntake httpmcp.ArchiveIntakeWorkspace
	var mcpArchiveIntakeSelector httpmcp.ArchiveIntakeSelector
	var mcpArchiveRuns httpmcp.ArchiveRunStarter
	var mcpArchiveTranscriptions httpmcp.ArchiveTranscriptionStarter
	if archiveRuns != nil && archiveTranscriptions != nil {
		mcpArchiveIntake = archiveIntakeWorkspace
		mcpArchiveIntakeSelector = archiveIntakeSelection
		mcpArchiveRuns = archiveRuns
		mcpArchiveTranscriptions = archiveTranscriptions
	}
	mcpHandler, err := httpmcp.New(httpmcp.Configuration{
		Evidence:   runtime.evidence,
		Work:       workQueries,
		Archivists: archivists, Catalog: catalogStore, ArchiveWorkspace: queries, Commands: jobCommands,
		Drives: mcpArchiveIntake, IntakeSelector: mcpArchiveIntakeSelector,
		ArchiveRuns: mcpArchiveRuns, ArchiveTranscriptions: mcpArchiveTranscriptions,
		WorkDiagnostics:     workDiagnostics,
		WorkFailureEvidence: workDiagnostics,
		WorkRecovery:        workRecovery,
		SystemStatus:        systemStatus,
	})
	if err != nil {
		return fail(err)
	}
	runtime.mcpHandler = mcpHandler
	handler, err := httpcontrol.New(httpcontrol.Configuration{
		Evidence: runtime.evidence, Now: runtime.now,
		Preservation: &archivepreservation.Service{Store: commandStore, Storages: configuration.Storages, Device: windowsvolume.PreservationDevice},
		Access:       configuration.Access, TrustedProxies: configuration.TrustedProxies,
		Catalog: catalogStore, ArchiveWorkspace: queries, ArchiveWork: workQueries, Notifications: notificationsse.New(&notification.Feed{}),
		Commands: jobCommands, WorkerAPI: workerAPI, Workers: workerCapacity,
		ArchivistAPI: archivistAPI, Archivists: archivists, ArchivistHostActivation: hostActivation,
		Drives: archiveIntakeWorkspace, ArchiveIntake: archiveIntakeSelection,
		ArchiveRuns: archiveRuns, ArchiveTranscriptions: archiveTranscriptions,
		AllowedOrigins: configuration.AllowedOrigins, Version: version,
	})
	if err != nil {
		return fail(err)
	}
	runtime.handler = handler
	backgroundContext, backgroundCancel := context.WithCancel(ctx)
	runtime.backgroundCancel = backgroundCancel
	runtime.backgroundWait.Add(1)
	go func() {
		defer runtime.backgroundWait.Done()
		runtime.monitorWorkerCompletions(backgroundContext)
	}()
	runtime.backgroundWait.Add(1)
	go func() {
		defer runtime.backgroundWait.Done()
		runtime.monitorArchiveRuns(backgroundContext)
	}()
	return runtime, nil
}

func authorizeArchiveRunEnvelope(envelope command.Envelope, authMode security.AuthMode) error {
	if envelope.Actor.Type == vocabulary.ActorHuman && envelope.RequestedVia != "APPLICATION" {
		return errors.New("archive run command is not authorized")
	}
	if !security.Authorize(security.Request{
		ActorType: envelope.Actor.Type, Role: security.Operator, Action: security.Process,
		AuthMode:           authMode,
		ArchivistMCPDirect: envelope.Actor.Type == vocabulary.ActorArchivist && envelope.RequestedVia == "mcp",
	}) {
		return errors.New("archive run command is not authorized")
	}
	return nil
}

func (runtime *Runtime) Handler() http.Handler { return runtime.handler }

func (runtime *Runtime) MCPHandler() http.Handler { return runtime.mcpHandler }

func (runtime *Runtime) Run(ctx context.Context) error {
	controlListener, err := net.Listen("tcp", runtime.configuration.Settings.ListenAddress)
	if err != nil {
		return err
	}
	mcpListener, err := net.Listen("tcp", runtime.configuration.Settings.MCPListenAddress)
	if err != nil {
		controlListener.Close()
		return err
	}
	controlServer := &http.Server{
		Handler: runtime.handler, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 90 * time.Second,
	}
	mcpServer := &http.Server{
		Handler: runtime.mcpHandler, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 90 * time.Second,
	}
	result := make(chan error, 2)
	serve := func(server *http.Server, listener net.Listener) {
		err := server.Serve(listener)
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		result <- err
	}
	go serve(controlServer, controlListener)
	go serve(mcpServer, mcpListener)
	go runtime.monitorArchivistAdvisories(ctx)
	shutdown := func() error {
		shutdownContext, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return errors.Join(controlServer.Shutdown(shutdownContext), mcpServer.Shutdown(shutdownContext))
	}
	select {
	case <-ctx.Done():
		if err := shutdown(); err != nil {
			return err
		}
		return errors.Join(<-result, <-result)
	case err := <-result:
		shutdownErr := shutdown()
		return errors.Join(err, shutdownErr, <-result)
	}
}

func (runtime *Runtime) monitorArchivistAdvisories(ctx context.Context) {
	if runtime == nil || runtime.archivistAdvisories == nil {
		return
	}
	health := newMonitorHealth(runtime.commands, runtime.now)
	evaluate := func() {
		health.observe(ctx, monitorKey{operation: "ARCHIVIST_ADVISORY"}, 0, runtime.now(), runtime.archivistAdvisories.Evaluate(ctx))
	}
	evaluate()
	// Inventory commits wake this monitor immediately. The low-frequency tick
	// reconciles missed signals after restarts and evaluates time-based work
	// progress diagnostics without depending on an open browser.
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			evaluate()
		case <-runtime.advisorySignal:
			evaluate()
		}
	}
}

// Track outages per monitored operation and run. The set contains only open outages.
type monitorKey struct{ operation, runID string }
type monitorHealth struct {
	writeFailed bool
	last        map[monitorKey]string
	store       *sqlitecommand.Store
	now         func() time.Time
}

func newMonitorHealth(store *sqlitecommand.Store, now func() time.Time) monitorHealth {
	return monitorHealth{last: make(map[monitorKey]string), store: store, now: now}
}
func monitorCause(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, context.DeadlineExceeded):
		return "DEADLINE_EXCEEDED"
	case errors.Is(err, command.ErrRevisionConflict):
		return "REVISION_CONFLICT"
	case errors.Is(err, command.ErrTargetNotFound), errors.Is(err, sql.ErrNoRows):
		return "RECORD_MISSING"
	case errors.Is(err, archivetranscription.ErrInvalidStoredResult):
		return "STORED_RESULT_INVALID"
	case errors.Is(err, archivetranscription.ErrStageOneProjection):
		return "STAGE_ONE_PROJECTION_INCOMPLETE"
	case errors.Is(err, archivistcontrol.ErrSessionBusy):
		return "ARCHIVIST_SESSION_BUSY"
	case errors.Is(err, archive.ErrStorageFull):
		return "STORAGE_FULL"
	case errors.Is(err, os.ErrPermission):
		return "ACCESS_DENIED"
	default:
		return "CAUSE_UNCLASSIFIED"
	}
}
func (health *monitorHealth) observe(ctx context.Context, key monitorKey, revision uint64, started time.Time, err error) {
	cause := monitorCause(err)
	if ctx.Err() != nil {
		return
	}
	if last, known := health.last[key]; known && last == cause {
		return
	}
	changed, persistErr := health.store.RecordMonitorTransition(ctx, key.operation, key.runID, revision, cause, started, health.now().UTC())
	if persistErr != nil {
		if ctx.Err() == nil && !health.writeFailed {
			slog.Warn("Control monitor evidence write failed", "operation", key.operation)
			health.writeFailed = true
		}
		return
	}
	if health.writeFailed {
		slog.Info("Control monitor evidence writes resumed", "operation", key.operation)
		health.writeFailed = false
	}
	health.last[key] = cause
	if !changed {
		return
	}
	fields := []any{"operation", key.operation}
	if key.runID != "" {
		fields = append(fields, "archive_run_id", key.runID, "revision", revision)
	}
	if cause != "" {
		slog.Warn("Archive Control monitor failed", append(fields, "cause_code", cause)...)
	} else {
		slog.Info("Archive Control monitor recovered", fields...)
	}
}

func (runtime *Runtime) monitorArchiveRuns(ctx context.Context) {
	if runtime == nil || runtime.archiveIntakeWorkspace == nil || runtime.archiveTranscriptions == nil || runtime.now == nil {
		return
	}
	health := newMonitorHealth(runtime.commands, runtime.now)
	project := func() {
		projectionStarted := runtime.now()
		views, err := runtime.archiveIntakeWorkspace.Projection(ctx)
		health.observe(ctx, monitorKey{operation: "ARCHIVE_RUN_PROJECTION"}, 0, projectionStarted, err)
		if err != nil {
			return
		}
		seen := make(map[string]bool, len(health.last))
		for _, view := range views {
			if view.ArchiveRunID == "" || view.ArchiveRunRevision == 0 {
				continue
			}
			seen[view.ArchiveRunID] = true
			// Preserve the stage-one completion recall before the automatic
			// continuation makes TRANSCRIPTION_READY a transient state.
			if runtime.archivists != nil {
				recallStarted := runtime.now()
				err := runtime.archivists.RecallArchiveRunProjection(
					ctx, view.ArchiveRunID, view.ArchiveRunRevision, view.ArchiveRunState, view.HoldCount,
				)
				if errors.Is(err, archivistcontrol.ErrArchiveRunNotBound) {
					err = nil
				}
				health.observe(ctx, monitorKey{"ARCHIVIST_RECALL", view.ArchiveRunID}, view.ArchiveRunRevision, recallStarted, err)
				if err != nil {
					continue
				}
			}
			if view.ArchiveRunState != "TRANSCRIPTION_READY" {
				continue
			}
			transcriptionStarted := runtime.now()
			actor := command.Actor{Type: vocabulary.ActorSystem, ID: archivetranscription.CoordinatorActorID}
			err := capability.Observe(ctx, runtime.evidence, capability.Input{Name: "archive.transcription.auto_start", Version: 1, Command: command.Envelope{TargetID: view.ArchiveRunID, Actor: actor, RequestedVia: "coordinator"}}, runtime.now, func() (capability.Reference, error) {
				result, err := runtime.archiveTranscriptions.Start(ctx, archivetranscription.StartRequest{
					ArchiveRunID: view.ArchiveRunID, ExpectedArchiveRunRevision: view.ArchiveRunRevision,
					IdempotencyKey: "archiveRun:transcription:auto:" + view.ArchiveRunID + ":" + fmt.Sprint(view.ArchiveRunRevision),
					Actor:          actor,
					StartedAt:      runtime.now(),
				})
				if err != nil {
					return capability.Reference{}, errors.Join(err, &command.ExecutionFailure{Code: monitorCause(err), Message: "automatic transcription start"})
				}
				return capability.Reference{ResultID: result.ArchiveRunID, ResultIDs: result.JobIDs}, nil
			})
			if errors.Is(err, archivetranscription.ErrStageOneIncomplete) {
				err = nil
			}
			health.observe(ctx, monitorKey{"AUTO_TRANSCRIPTION_START", view.ArchiveRunID}, view.ArchiveRunRevision, transcriptionStarted, err)
		}
		for key := range health.last {
			if key.runID != "" && !seen[key.runID] {
				delete(health.last, key)
			}
		}
	}
	project()
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			project()
		}
	}
}

func (runtime *Runtime) monitorWorkerCompletions(ctx context.Context) {
	if runtime == nil || runtime.workerExecution == nil {
		return
	}
	health := newMonitorHealth(runtime.commands, runtime.now)
	reconcile := func() {
		health.observe(ctx, monitorKey{operation: "WORKER_COMPLETION_DELIVERY"}, 0, runtime.now(), runtime.workerExecution.ReconcileCompletions(ctx))
	}
	reconcile()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			reconcile()
		}
	}
}

func (runtime *Runtime) Close() error {
	if runtime.backgroundCancel != nil {
		runtime.backgroundCancel()
		runtime.backgroundCancel = nil
		runtime.backgroundWait.Wait()
	}
	var combined error
	if runtime.evidence != nil {
		combined = errors.Join(combined, runtime.evidence.Close())
	}
	if runtime.archiveIntake != nil {
		combined = errors.Join(combined, runtime.archiveIntake.Close())
	}
	if runtime.organization != nil {
		combined = errors.Join(combined, runtime.organization.Close())
	}
	if runtime.archivistRuntime != nil {
		combined = errors.Join(combined, runtime.archivistRuntime.Close())
	}
	if runtime.storage != nil {
		combined = errors.Join(combined, runtime.storage.Close())
	}
	if runtime.archiveWorkspace != nil {
		combined = errors.Join(combined, runtime.archiveWorkspace.Close())
	}
	if runtime.commands != nil {
		combined = errors.Join(combined, runtime.commands.Close())
	}
	if runtime.catalog != nil {
		combined = errors.Join(combined, runtime.catalog.Close())
	}
	return combined
}

type coordinatorJobBus struct {
	service *jobcontrol.Service
}

func (bus coordinatorJobBus) Execute(envelope command.Envelope) (command.Result, error) {
	return bus.service.Execute(context.Background(), envelope)
}

type localArchiveIntakeAnalyzerFactory struct {
	executable string
	version    string
}

func (factory localArchiveIntakeAnalyzerFactory) New(root *archive.ReadOnlyStorageRoot) (archiveorganization.MediaAnalyzer, error) {
	if root == nil || factory.executable == "" || factory.version == "" {
		return nil, archiveorganization.ErrStartRejected
	}
	return localArchiveIntakeAnalyzer{root: root, executable: factory.executable, version: factory.version}, nil
}

type localArchiveIntakeAnalyzer struct {
	root       *archive.ReadOnlyStorageRoot
	executable string
	version    string
}

func (analyzer localArchiveIntakeAnalyzer) Inspect(ctx context.Context, inspectionID string, original asset.OriginalAsset, relativePath, workerID string) (mediaanalysis.MediaInspection, error) {
	resolved, err := analyzer.root.ExternalProcessPath(relativePath)
	if err != nil {
		return mediaanalysis.MediaInspection{}, err
	}
	inspector, err := ffprobe.NewInspector(analyzer.executable, analyzer.version, workerID, ffprobe.OSRunner{})
	if err != nil {
		return mediaanalysis.MediaInspection{}, err
	}
	return inspector.InspectForOrganization(ctx, ffprobe.Request{
		InspectionID: inspectionID, OriginalAssetID: original.ID,
		OriginalChecksum: original.Checksum, ResolvedInputPath: resolved,
	}, "")
}

func sourceWorkerID(definitions []worker.Definition, storageID string) string {
	var ids []string
	for _, definition := range definitions {
		if definition.Enabled && definition.AllowedStorageIDs[storageID] && definition.ProcessingKinds[vocabulary.ProcessingInspect] {
			ids = append(ids, definition.ID)
		}
	}
	sort.Strings(ids)
	if len(ids) == 0 {
		return ""
	}
	return ids[0]
}
