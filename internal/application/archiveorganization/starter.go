package archiveorganization

import (
	"context"
	"errors"
	"strings"
	"time"

	"videoarchive/internal/adapter/storageinventory"
	appintake "videoarchive/internal/application/archiveintake"
	"videoarchive/internal/core/archive"
	coreintake "videoarchive/internal/core/archiveintake"
	"videoarchive/internal/core/archiverun"
	"videoarchive/internal/core/command"
	"videoarchive/internal/core/organization"
	"videoarchive/internal/core/resource"
	"videoarchive/internal/core/storage"
	"videoarchive/internal/core/vocabulary"
	"videoarchive/internal/core/worker"
)

var ErrStartRejected = errors.New("archive intake start request is invalid or not authorized by topology")

const StartActionCardCommand = "archive_run.start"

type IntakeRepository interface {
	appintake.Repository
	Session(context.Context, string) (coreintake.Session, error)
}

type StorageResolver interface {
	ResolveAccess(context.Context, string) (storage.Access, error)
}

type AnalyzerFactory interface {
	New(*archive.ReadOnlyStorageRoot) (MediaAnalyzer, error)
}

type WorkerInventory interface {
	Select(worker.Requirement, time.Time) (worker.Definition, error)
	Statuses(time.Time) []worker.Status
}

type StartRequest struct {
	ArchiveRunID              string
	IdempotencyKey            string
	SessionID                 string
	SourceVolumeID            string
	ExpectedCandidateRevision uint64
	ArchiveStorageID          string
	InputRevision             uint64
	FolderIDs                 []string
	ExpectedWorkerID          string
	ExpectedSourceStorageID   string
	ExpectedWorkspaceDriveID  string
	Actor                     command.Actor
	SelectedBy                command.Actor
	StartedAt                 time.Time
}

type Starter interface {
	Start(context.Context, StartRequest) (Result, error)
}

type StartService struct {
	intake                 *appintake.Service
	intakeRepository       IntakeRepository
	storage                StorageResolver
	workers                WorkerInventory
	catalog                Catalog
	receipts               ReceiptStore
	jobs                   JobBus
	archiveRuns            JobBus
	states                 SnapshotLoader
	analyzers              AnalyzerFactory
	preferWorkerInspection bool
	classificationRules    *organization.ClassificationRules
	now                    func() time.Time
}

func NewStartService(
	intakeRepository IntakeRepository,
	storageResolver StorageResolver,
	workers WorkerInventory,
	catalog Catalog,
	receipts ReceiptStore,
	jobs JobBus,
	archiveRuns JobBus,
	states SnapshotLoader,
	analyzers AnalyzerFactory,
	preferWorkerInspection bool,
	classificationRules *organization.ClassificationRules,
	now func() time.Time,
) (*StartService, error) {
	intake, err := appintake.NewService(intakeRepository)
	if err != nil || storageResolver == nil || workers == nil || catalog == nil || receipts == nil || jobs == nil || archiveRuns == nil || states == nil || now == nil {
		return nil, ErrStartRejected
	}
	if classificationRules == nil {
		classificationRules, err = organization.ParseClassificationRules([]byte(organization.DefaultClassificationYAML()))
		if err != nil {
			return nil, err
		}
	}
	return &StartService{
		intake: intake, intakeRepository: intakeRepository, storage: storageResolver, workers: workers,
		catalog: catalog, receipts: receipts, jobs: jobs, archiveRuns: archiveRuns, states: states, analyzers: analyzers,
		preferWorkerInspection: preferWorkerInspection, classificationRules: classificationRules, now: now,
	}, nil
}

func (service *StartService) Start(ctx context.Context, request StartRequest) (Result, error) {
	request = normalizeStartRequest(request)
	if err := validateStartRequest(request); err != nil {
		return Result{}, err
	}
	scope, err := organization.FixFolderScope(organization.FixFolderScopeRequest{
		DiscoveryRevision: request.InputRevision, DiscoveredFolderIDs: request.FolderIDs, SelectAll: true,
	})
	if err != nil {
		return Result{}, errors.Join(ErrStartRejected, err)
	}
	candidate, err := service.intakeRepository.Candidate(ctx, request.SourceVolumeID)
	if err != nil {
		return Result{}, errors.Join(ErrStartRejected, err)
	}
	// Only boot-registered sources carry a Control-local root. A Worker observation carries stable IDs only.
	localInspection := candidate.Root != "" && service.analyzers != nil
	if localInspection && service.preferWorkerInspection {
		// Full audio analysis can outlive an HTTP request. Use the durable
		// inspection Job whenever the Worker has reported the selected inventory.
		for _, status := range service.workers.Statuses(service.now().UTC()) {
			if status.WorkerID == candidate.WorkerID {
				for _, observation := range status.Metrics.StorageObservations {
					if observation.StorageID == candidate.StorageID {
						localInspection = false
						break
					}
				}
				break
			}
		}
	}
	if !localInspection {
		if receipt, found, err := service.receipts.FindReceipt(ctx, request.IdempotencyKey); err != nil {
			return Result{}, err
		} else if found {
			// An exact retry of settled Worker work does not need a live drive or another inspection.
			session, err := service.intakeRepository.Session(ctx, receipt.SessionID)
			if err != nil {
				return Result{}, err
			}
			return replayStartReceipt(request, scope, session, receipt)
		}
	}
	if candidate.Revision != request.ExpectedCandidateRevision || !candidate.Connected {
		return Result{}, ErrStartRejected
	}
	if (request.ExpectedWorkerID != "" && request.ExpectedWorkerID != candidate.WorkerID) ||
		(request.ExpectedSourceStorageID != "" && request.ExpectedSourceStorageID != candidate.StorageID) ||
		(request.ExpectedWorkspaceDriveID != "" && request.ExpectedWorkspaceDriveID != candidate.VolumeID) {
		return Result{}, ErrStartRejected
	}
	archiveStorage, err := service.storage.ResolveAccess(ctx, request.ArchiveStorageID)
	if err != nil || archiveStorage.Role != vocabulary.StorageArchivePrimary || archiveStorage.StorageID == candidate.StorageID {
		return Result{}, errors.Join(ErrStartRejected, err)
	}
	definition, err := service.workers.Select(worker.Requirement{
		ProcessingKinds: []vocabulary.ProcessingKind{vocabulary.ProcessingInspect},
		StorageIDs:      []string{candidate.StorageID, archiveStorage.StorageID},
		PinnedWorkerID:  candidate.WorkerID,
	}, service.now().UTC())
	if err != nil || !definition.Enabled || definition.ID != candidate.WorkerID {
		return Result{}, ErrStartRejected
	}

	if !localInspection {
		return service.startWorkerInspection(ctx, request, candidate, archiveStorage)
	}
	return service.startLocalInspection(ctx, request, candidate, archiveStorage, scope)
}

func replayStartReceipt(request StartRequest, scope organization.FolderScope, session coreintake.Session, receipt organization.ArchiveOrganizationReceipt) (Result, error) {
	if receipt.ID != request.ArchiveRunID || receipt.SessionID != request.SessionID || receipt.WorkspaceDriveID != request.SourceVolumeID {
		return Result{}, command.ErrIdempotencyConflict
	}
	if session.CandidateRevision != request.ExpectedCandidateRevision ||
		(request.ExpectedWorkerID != "" && request.ExpectedWorkerID != session.WorkerID) ||
		(request.ExpectedSourceStorageID != "" && request.ExpectedSourceStorageID != session.StorageID) ||
		(request.ExpectedWorkspaceDriveID != "" && request.ExpectedWorkspaceDriveID != session.WorkspaceDriveID) {
		return Result{}, ErrStartRejected
	}
	expected := requestDigest(Request{ArchiveRunID: request.ArchiveRunID, InputRevision: request.InputRevision,
		Session: &appintake.SessionAccess{Session: session}, ArchiveStorageID: request.ArchiveStorageID, FolderScope: scope})
	if receipt.InputDigest != expected {
		return Result{}, command.ErrIdempotencyConflict
	}
	return Result{Receipt: receipt, Replayed: true}, nil
}

func (service *StartService) startLocalInspection(ctx context.Context, request StartRequest, candidate coreintake.Candidate, archiveStorage storage.Access, folderScope organization.FolderScope) (Result, error) {
	var sessionAccess *appintake.SessionAccess
	stored, sessionErr := service.intakeRepository.Session(ctx, request.SessionID)
	if sessionErr == nil {
		if stored.VolumeID != candidate.VolumeID || stored.CandidateRevision != candidate.Revision || stored.StorageID != candidate.StorageID ||
			stored.WorkerID != candidate.WorkerID {
			return Result{}, ErrStartRejected
		}
		if receipt, found, err := service.receipts.FindReceipt(ctx, request.IdempotencyKey); err != nil {
			return Result{}, err
		} else if found {
			return replayStartReceipt(request, folderScope, stored, receipt)
		}
		root, err := archive.OpenReadOnlyStorageRoot(candidate.Root)
		if err != nil {
			return Result{}, err
		}
		sessionAccess = &appintake.SessionAccess{Session: stored, Root: root}
	} else {
		var err error
		sessionAccess, err = service.intake.Select(ctx, appintake.SelectRequest{
			SessionID: request.SessionID, VolumeID: request.SourceVolumeID,
			ExpectedCandidateRevision: request.ExpectedCandidateRevision, Actor: request.SelectedBy, SelectedAt: request.StartedAt,
		})
		if err != nil {
			return Result{}, errors.Join(ErrStartRejected, err)
		}
	}
	defer sessionAccess.Close()
	analyzer, err := service.analyzers.New(sessionAccess.Root)
	if err != nil {
		return Result{}, err
	}
	coordinator, err := NewCoordinator(service.catalog, service.receipts, service.jobs, analyzer)
	if err != nil {
		return Result{}, err
	}
	inventory, err := storageinventory.ScanSource(ctx, sessionAccess.Root)
	if err != nil || inventory.DiscoveryRevision != request.InputRevision {
		return Result{}, errors.Join(ErrStartRejected, err)
	}
	run, _, err := service.ensureArchiveRun(request, candidate, archiveStorage.StorageID, inventory, folderScope)
	if err != nil {
		return Result{}, err
	}
	return coordinator.Execute(ctx, Request{
		ArchiveRunID: request.ArchiveRunID, IdempotencyKey: request.IdempotencyKey, InputRevision: request.InputRevision,
		PolicyVersion: run.ClassificationPolicy, ClassificationRulesYAML: run.ClassificationRulesYAML,
		Contexts: run.ClassificationContexts, FolderScope: folderScope, Session: sessionAccess, ArchiveStorageID: archiveStorage.StorageID,
		ActorID: request.Actor.ID, StartedAt: request.StartedAt,
		ExecutionPriority: resource.Immediate,
	})
}

// Both inspection paths resume with the selection and rules stored on the first successful create.
func (service *StartService) ensureArchiveRun(request StartRequest, candidate coreintake.Candidate, archiveStorageID string, inventory worker.StorageObservation, scope organization.FolderScope) (archiverun.State, bool, error) {
	snapshot, err := service.states.Load(request.ArchiveRunID)
	existed := err == nil
	if errors.Is(err, command.ErrTargetNotFound) {
		_, createErr := service.archiveRuns.Execute(command.Envelope{
			CommandID: request.ArchiveRunID + ":create", CommandType: archiverun.CreateCommand,
			Actor: request.Actor, RequestedVia: selectionRequestedVia(request.Actor), TargetID: request.ArchiveRunID, ExpectedRevision: 0,
			IdempotencyKey: request.IdempotencyKey + ":archive-run",
			Parameters: map[string]any{
				"classification_policy":     organization.DrivePolicyVersion,
				"classification_rules_yaml": service.classificationRules.YAML(),
				"classification_contexts":   service.selectedContexts(candidate.VolumeID, inventory, scope),
				"start_idempotency_key":     request.IdempotencyKey,
				"worker_id":                 candidate.WorkerID,
				"source_storage_id":         candidate.StorageID,
				"source_volume_id":          candidate.VolumeID,
				"source_physical_device_id": candidate.PhysicalDeviceID,
				"archive_storage_id":        archiveStorageID,
				"folder_discovery_revision": request.InputRevision,
				"folder_ids":                scope.FolderIDs(),
				"selected_by":               request.SelectedBy,
			}, Reason: "explicitly selected archive run",
		})
		if createErr != nil && !errors.Is(createErr, command.ErrIdempotencyConflict) && !errors.Is(createErr, command.ErrRevisionConflict) {
			return archiverun.State{}, false, errors.Join(ErrStartRejected, createErr)
		}
		existed = createErr != nil
		snapshot, err = service.states.Load(request.ArchiveRunID)
		if err != nil && createErr != nil {
			return archiverun.State{}, false, errors.Join(createErr, err)
		}
	}
	if err != nil {
		return archiverun.State{}, false, err
	}
	run, err := archiverun.Decode(snapshot)
	if err != nil {
		return archiverun.State{}, false, err
	}
	if !sameRunSelection(run, request.IdempotencyKey, candidate.WorkerID, candidate.StorageID, candidate.VolumeID, candidate.PhysicalDeviceID, archiveStorageID, scope, request.SelectedBy) {
		return archiverun.State{}, false, command.ErrIdempotencyConflict
	}
	return run, existed, nil
}

func BuildStaticCandidate(topology storage.Topology, workerID string, observedAt time.Time) (coreintake.Candidate, error) {
	candidate := coreintake.Candidate{
		VolumeID: topology.VolumeID, Revision: 1, PhysicalDeviceID: topology.PhysicalDeviceID,
		WorkerID: strings.TrimSpace(workerID), StorageID: topology.StorageID, Root: topology.Root,
		Connected: true, ObservedAt: observedAt.UTC(),
	}
	if topology.Role != vocabulary.StorageSourceMedia || candidate.Validate() != nil {
		return coreintake.Candidate{}, ErrStartRejected
	}
	return candidate, nil
}

var _ Starter = (*StartService)(nil)
