package archiveintakeworkspace

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"path"
	"slices"
	"sort"
	"strings"
	"time"

	"videoarchive/internal/application/archiveworkspace"
	"videoarchive/internal/core/archive"
	"videoarchive/internal/core/archiveintake"
	"videoarchive/internal/core/archiverun"
	"videoarchive/internal/core/command"
	"videoarchive/internal/core/execution"
	"videoarchive/internal/core/job"
	"videoarchive/internal/core/mediaanalysis"
	"videoarchive/internal/core/organization"
	"videoarchive/internal/core/pipeline"
	"videoarchive/internal/core/storage"
	"videoarchive/internal/core/transcription"
	"videoarchive/internal/core/vocabulary"
	"videoarchive/internal/core/worker"
	"videoarchive/internal/core/workflow"
)

var ErrInvalidConfiguration = errors.New("archive intake workspace configuration is invalid")

type projectionDriveState struct {
	publishedPackages map[string]bool
	view              DriveView
	folders           map[string]FolderView
	discoveredFolders map[string]FolderView
}

type Store interface {
	Receipts(context.Context) ([]organization.ArchiveOrganizationReceipt, error)
	LatestDecisionForArchiveRun(context.Context, string, string) (organization.OrganizationDecision, error)
	FindOverrideReceipt(context.Context, string) (organization.OrganizationDecision, string, bool, error)
	AppendOverride(context.Context, string, string, string, organization.OrganizationDecision) error
}

type SnapshotLoader interface {
	Load(string) (command.Snapshot, error)
}

type SnapshotLister interface {
	ListSnapshots() ([]command.Snapshot, error)
}

type ArchiveStateReader interface {
	PackageState(context.Context, string, string) (archive.PackageState, error)
}

type IntakeSessionReader interface {
	Session(context.Context, string) (archiveintake.Session, error)
	ListSessions(context.Context) ([]archiveintake.Session, error)
}

type CandidateLister interface {
	ListCandidates(context.Context) ([]archiveintake.Candidate, error)
}

type StorageLister interface {
	ListAccess(context.Context) ([]storage.Access, error)
}

type WorkerStatusReader interface {
	Statuses(time.Time) []worker.Status
}

type Option func(*Service)

func WithClassificationRules(rules *organization.ClassificationRules) Option {
	return func(service *Service) { service.classificationRules = rules }
}

func WithArchiveStateReader(reader ArchiveStateReader) Option {
	return func(service *Service) { service.archiveStates = reader }
}

func WithIntakeSessions(reader IntakeSessionReader) Option {
	return func(service *Service) { service.intakeSessions = reader }
}

func WithInventory(candidates CandidateLister, storages StorageLister, workers WorkerStatusReader, now func() time.Time) Option {
	return func(service *Service) {
		service.candidates = candidates
		service.storages = storages
		service.workers = workers
		service.now = now
	}
}

func WithResolvedFolderStarter(starter ResolvedFolderStarter) Option {
	return func(service *Service) { service.resolvedFolders = starter }
}

type Service struct {
	classificationRules *organization.ClassificationRules
	store               Store
	jobs                SnapshotLoader
	archiveStates       ArchiveStateReader
	intakeSessions      IntakeSessionReader
	candidates          CandidateLister
	storages            StorageLister
	workers             WorkerStatusReader
	resolvedFolders     ResolvedFolderStarter
	now                 func() time.Time
}

func New(store Store, jobs SnapshotLoader, options ...Option) (*Service, error) {
	if store == nil || jobs == nil {
		return nil, ErrInvalidConfiguration
	}
	service := &Service{store: store, jobs: jobs}
	for _, option := range options {
		if option != nil {
			option(service)
		}
	}
	return service, nil
}

func (service *Service) Projection(ctx context.Context) ([]DriveView, error) {
	receipts, err := service.store.Receipts(ctx)
	if err != nil {
		return nil, err
	}
	drives := make(map[string]*projectionDriveState)
	receiptsByRunID := make(map[string]organization.ArchiveOrganizationReceipt, len(receipts))
	for _, receipt := range receipts {
		receiptsByRunID[receipt.ID] = receipt
	}
	archiveRunsByDrive := make(map[string]archiverun.State)
	recoveredPublications := map[string][]job.State{}
	if snapshots, listErr := listSnapshots(service.jobs); listErr != nil {
		return nil, listErr
	} else {
		for _, snapshot := range snapshots {
			run, decodeErr := archiverun.Decode(snapshot)
			if decodeErr != nil {
				if recovered, err := job.Decode(snapshot); err == nil && recovered.TemplateName == pipeline.ArchivePublicationRecovery().Name {
					runID, _ := jobArchiveRunAndFolder(recovered)
					recoveredPublications[runID] = append(recoveredPublications[runID], recovered)
				}
				continue
			}
			driveID := run.SourceVolumeID
			current, found := archiveRunsByDrive[driveID]
			if !found || run.CreatedAt.After(current.CreatedAt) ||
				(run.CreatedAt.Equal(current.CreatedAt) && run.ID > current.ID) {
				archiveRunsByDrive[driveID] = run
			}
		}
	}
	selectedReceipts := make([]organization.ArchiveOrganizationReceipt, 0, len(archiveRunsByDrive))
	selectedDrives := make(map[string]bool, len(archiveRunsByDrive))
	for driveID, run := range archiveRunsByDrive {
		selectedDrives[driveID] = true
		if receipt, found := receiptsByRunID[run.ID]; found {
			selectedReceipts = append(selectedReceipts, receipt)
		}
	}
	for _, receipt := range latestArchiveRunReceipts(receipts) {
		if !selectedDrives[receipt.WorkspaceDriveID] {
			selectedReceipts = append(selectedReceipts, receipt)
		}
	}
	sort.Slice(selectedReceipts, func(i, j int) bool {
		return selectedReceipts[i].WorkspaceDriveID < selectedReceipts[j].WorkspaceDriveID
	})
	transcriptionJobs, err := service.transcriptionJobs()
	if err != nil {
		return nil, err
	}
	organizationJobs, err := service.organizationJobs()
	if err != nil {
		return nil, err
	}
	historyByDrive, err := service.workHistory(ctx, receipts, organizationJobs, transcriptionJobs)
	if err != nil {
		return nil, err
	}
	for _, receipt := range selectedReceipts {
		state := drives[receipt.WorkspaceDriveID]
		if state == nil {
			state = &projectionDriveState{view: DriveView{
				WorkspaceDriveID: receipt.WorkspaceDriveID, ArchiveRunID: receipt.ID, SessionID: receipt.SessionID,
				WorkerID: receipt.WorkerID, State: "IN_PROGRESS", InputRevision: receipt.InputRevision,
				FileCount: len(receipt.Files),
			}, folders: make(map[string]FolderView), discoveredFolders: make(map[string]FolderView)}
			drives[receipt.WorkspaceDriveID] = state
		} else if receipt.InputRevision >= state.view.InputRevision {
			state.view.ArchiveRunID = receipt.ID
			state.view.SessionID = receipt.SessionID
			state.view.WorkerID = receipt.WorkerID
			state.view.InputRevision = receipt.InputRevision
			state.view.FileCount = len(receipt.Files)
		}
		service.projectArchiveRun(&state.view, receipt)
		for _, j := range recoveredPublications[receipt.ID] {
			state.projectCatalog(j)
		}
		if service.intakeSessions != nil {
			intakeSession, sessionErr := service.intakeSessions.Session(ctx, receipt.SessionID)
			if sessionErr != nil {
				return nil, sessionErr
			}
			state.view.SourceVolumeID = intakeSession.VolumeID
			if state.view.SourceStorageID == "" {
				state.view.SourceStorageID = intakeSession.StorageID
			}
		}
		for _, coordinated := range receipt.Folders {
			decision, err := service.store.LatestDecisionForArchiveRun(ctx, receipt.ID, coordinated.Folder)
			if err != nil {
				return nil, err
			}
			folderJobID := coordinated.JobID
			if folderJobID == "" {
				if resolved, found := organizationJobs[receipt.ID+"\x00"+coordinated.Folder]; found {
					folderJobID = resolved.ID
				}
			}
			view := FolderView{
				ClassificationRulesSHA256: decision.ClassificationRulesSHA256,
				ClassificationEvidence:    decision.ClassificationEvidence, EventPreview: decision.EventPreview, SourceRole: decision.SourceRole, Folder: coordinated.Folder, DecisionID: decision.ID, InputRevision: decision.InputRevision,
				DecisionSequence: decision.Sequence, Disposition: decision.Disposition,
				ProfileReference:     decision.ProfileReference,
				HoldReasons:          append([]vocabulary.OrganizationHoldReason(nil), decision.HoldReasons...),
				WorkOptions:          workOptions(decision),
				ClassificationAssets: classificationAssets(decision),
				VideoCount:           folderVideoCount(receipt.Files, coordinated.Folder),
				EstimatedOutputBytes: estimatedOutputBytes(decision),
				JobID:                folderJobID,
			}
			// A stored render choice remains inspectable after disconnect or rescan.
			for _, asset := range view.ClassificationAssets {
				if asset.RenderSelection != nil {
					view.Videos = append(view.Videos, SourceVideoView{
						RenderSelection: asset.RenderSelection, Measurement: asset.measurement(), MetadataHint: asset.MetadataHint,
						RelativePath: asset.RelativePath, FileName: path.Base(asset.RelativePath), SizeBytes: uint64(asset.SizeBytes),
					})
				}
			}
			view.NoiseReview = organization.SummarizeNoise(decision, view.VideoCount)
			classificationState := workflow.Completed
			classificationWaitReason := vocabulary.WaitReason("")
			if decision.Disposition == vocabulary.OrganizationHold {
				classificationState = workflow.Waiting
				classificationWaitReason = vocabulary.WaitInput
			}
			view.Stages = append(view.Stages, StageView{
				ID: "classification", State: classificationState, WaitReason: classificationWaitReason,
				CompletedCount: completedItemCount(classificationState, 0, view.VideoCount), TotalCount: view.VideoCount,
			})
			var stageOneJob job.State
			var packages []storedOutput
			if view.JobID != "" {
				snapshot, err := service.jobs.Load(view.JobID)
				if err != nil {
					return nil, err
				}
				jobState, err := job.Decode(snapshot)
				if err != nil {
					return nil, err
				}
				stageOneJob = jobState
				state.projectCatalog(jobState)
				view.CurrentStepID = jobState.CurrentStepID
				view.StepState = currentStepState(jobState)
				view.Stages = append(view.Stages, projectStageOne(jobState, view.VideoCount)...)
				packages = storedOutputs(decision, jobState)
				// Older clients show the first package in the folder summary.
				if len(packages) > 0 {
					first := packages[0]
					view.ArchivePackageID, view.ArchiveState = first.output.ID, archive.PackageStored
					view.ArchiveDate, view.ArchiveDisplayName, view.ArchiveVideoFileName = first.presentation.ArchiveDate, first.presentation.DisplayName, first.presentation.VideoFileName
				}
				if view.ArchivePackageID != "" && service.archiveStates != nil {
					packageState, stateErr := service.archiveStates.PackageState(ctx, state.view.ArchiveStorageID, view.ArchivePackageID)
					if stateErr != nil {
						return nil, stateErr
					}
					if packageState.Valid() {
						view.ArchiveState = packageState
					}
				}
				view.CanAddTranscription = view.StepState == workflow.Completed && view.ArchiveState == archive.PackageStored && organization.TranscriptionEligible(decision, true)
			} else if decision.Disposition == vocabulary.OrganizationExcludeFromRun {
				view.CurrentStepID, view.StepState = "excluded_from_run", workflow.Completed
			} else if decision.Disposition == vocabulary.OrganizationHold {
				view.CurrentStepID = "resolve_classification"
				view.StepState = workflow.Waiting
			} else {
				view.CurrentStepID = "job_pending"
				view.StepState = workflow.Queued
				view.Stages = append(view.Stages, StageView{ID: "job_pending", State: workflow.Queued, TotalCount: view.VideoCount})
			}
			if stageTwo, ok := transcriptionJobs[receipt.ID+"\x00"+coordinated.Folder]; ok {
				for _, stageTwoJob := range stageTwo {
					state.projectCatalog(stageTwoJob)
					view.TranscriptQualities = append(view.TranscriptQualities, TranscriptQualities(stageTwoJob)...)
				}
				view.TranscriptionJobID = stageTwo[0].ID
				view.CurrentStepID, view.StepState = aggregateStageTwoState(stageTwo)
				view.Stages = append(view.Stages, projectStageTwoJobs(stageTwo)...)
				sort.Slice(view.TranscriptQualities, func(i, j int) bool {
					return view.TranscriptQualities[i].TranscriptID < view.TranscriptQualities[j].TranscriptID
				})
				view.CanAddTranscription = false
			}
			state.view.EventOutputEvidence = append(state.view.EventOutputEvidence, eventOutput(receipt.ID, decision, stageOneJob, packages, transcriptionJobs[receipt.ID+"\x00"+coordinated.Folder])...)
			view.Stages = orderedStages(view.Stages)
			previous, exists := state.folders[coordinated.Folder]
			if !exists || view.InputRevision > previous.InputRevision ||
				(view.InputRevision == previous.InputRevision && view.DecisionSequence > previous.DecisionSequence) {
				state.folders[coordinated.Folder] = view
			}
		}
	}
	for driveID, run := range archiveRunsByDrive {
		if _, found := receiptsByRunID[run.ID]; found {
			continue
		}
		state := drives[driveID]
		if state == nil {
			state = &projectionDriveState{folders: make(map[string]FolderView), discoveredFolders: make(map[string]FolderView)}
			drives[driveID] = state
		} else {
			state.folders = make(map[string]FolderView)
		}
		state.view.WorkspaceDriveID = driveID
		state.view.ArchiveRunID = run.ID
		state.view.ArchiveRunRevision = run.Revision
		state.view.WorkerID = run.WorkerID
		state.view.SourceVolumeID = driveID
		state.view.SourceStorageID = run.SourceStorageID
		state.view.ArchiveStorageID = run.ArchiveStorageID
		state.view.InputRevision = run.FolderDiscoveryRevision
		state.view.State = "IN_PROGRESS"
		state.view.FileCountUnknown = true
		for _, folderID := range run.FolderIDs {
			state.folders[folderID] = FolderView{Folder: folderID, InputRevision: run.FolderDiscoveryRevision, VideoCountUnknown: true}
		}
	}
	if err := service.mergeInventory(ctx, drives); err != nil {
		return nil, err
	}
	return projectDriveViews(drives, historyByDrive, transcriptionJobs), nil
}

// FolderInventory projects the latest Worker observations independently of work history.
func (service *Service) FolderInventory(ctx context.Context) ([]DriveView, error) {
	drives := make(map[string]*projectionDriveState)
	if err := service.mergeInventory(ctx, drives); err != nil {
		return nil, err
	}
	views := projectDriveViews(drives, nil, nil)
	for i := range views {
		views[i].State = "INVENTORY_ONLY"
		views[i].CatalogCountUnknown = true
	}
	return views, nil
}

func projectDriveViews(drives map[string]*projectionDriveState, historyByDrive map[string]*driveWorkHistory, transcriptionJobs map[string][]job.State) []DriveView {
	result := make([]DriveView, 0, len(drives))
	for _, state := range drives {
		if !state.view.ConnectionState.Valid() {
			state.view.ConnectionState = vocabulary.VolumeUnknown
		}
		if state.view.ConnectionWorkerID == "" {
			state.view.ConnectionWorkerID = state.view.WorkerID
		}
		if history := historyByDrive[state.view.WorkspaceDriveID]; history != nil {
			state.view.CompletedWork = append(state.view.CompletedWork, history.completed...)
			state.view.HoldsByArchiveRun = history.holdsByRun
		}
		discoveredFolderNames := make([]string, 0, len(state.discoveredFolders))
		for folder := range state.discoveredFolders {
			discoveredFolderNames = append(discoveredFolderNames, folder)
		}
		sort.Strings(discoveredFolderNames)
		for _, folder := range discoveredFolderNames {
			state.view.DiscoveredFolders = append(state.view.DiscoveredFolders, state.discoveredFolders[folder])
		}
		state.view.DiscoveredFolderCount = len(state.view.DiscoveredFolders)
		folderNames := make([]string, 0, len(state.folders))
		for folder := range state.folders {
			folderNames = append(folderNames, folder)
		}
		sort.Strings(folderNames)
		for _, folder := range folderNames {
			state.view.Folders = append(state.view.Folders, state.folders[folder])
		}
		state.view.FolderCount = len(state.view.Folders)
		state.view.StageOneRemaining, state.view.StageTwoRemaining, state.view.HoldCount,
			state.view.EligibleTranscriptionCount = summarizeFolders(&state.view, transcriptionJobs)
		if state.view.ArchiveRunID != "" {
			state.view.ArchiveRunState = archiveRunState(state.view)
			state.view.State = driveStateName(state.view)
			if state.view.FolderDiscoveryRevision != 0 && state.view.FolderDiscoveryRevision != state.view.InputRevision {
				state.view.State = "CONTENT_CHANGED"
			}
		} else {
			state.view.State = "UNCLASSIFIED"
		}
		result = append(result, state.view)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].WorkspaceDriveID < result[j].WorkspaceDriveID })
	return result
}

type driveWorkHistory struct {
	completed  []CompletedWorkView
	holdsByRun map[string]int
}

func (service *Service) workHistory(
	ctx context.Context,
	receipts []organization.ArchiveOrganizationReceipt,
	organizationJobs map[string]job.State,
	transcriptionJobs map[string][]job.State,
) (map[string]*driveWorkHistory, error) {
	result := make(map[string]*driveWorkHistory)
	seenPackages := make(map[string]bool)
	for _, receipt := range receipts {
		history := result[receipt.WorkspaceDriveID]
		if history == nil {
			history = &driveWorkHistory{holdsByRun: make(map[string]int)}
			result[receipt.WorkspaceDriveID] = history
		}
		for _, coordinated := range receipt.Folders {
			decision, err := service.store.LatestDecisionForArchiveRun(ctx, receipt.ID, coordinated.Folder)
			if err != nil {
				return nil, err
			}
			if decision.Disposition == vocabulary.OrganizationHold {
				history.holdsByRun[receipt.ID]++
			}
			jobState, found := organizationJobs[receipt.ID+"\x00"+coordinated.Folder]
			if coordinated.JobID != "" && (!found || jobState.ID != coordinated.JobID) {
				snapshot, loadErr := service.jobs.Load(coordinated.JobID)
				if loadErr != nil {
					return nil, loadErr
				}
				jobState, loadErr = job.Decode(snapshot)
				if loadErr != nil {
					return nil, loadErr
				}
				found = true
			}
			if !found || !completedJob(jobState) {
				continue
			}
			proofs := workPublicationEvidence(receipt.ID, decision, jobState, transcriptionJobs[receipt.ID+"\x00"+coordinated.Folder])
			for _, pkg := range storedOutputs(decision, jobState) {
				output := pkg.output
				if seenPackages[output.ID] || pkg.presentation.VideoFileName == "" {
					continue
				}
				packageState := archive.PackageStored
				if service.archiveStates != nil {
					storedState, stateErr := service.archiveStates.PackageState(ctx, output.StorageID, output.ID)
					if stateErr != nil {
						return nil, stateErr
					}
					if storedState.Valid() {
						packageState = storedState
					}
				}
				seenPackages[output.ID] = true
				history.completed = append(history.completed, CompletedWorkView{
					WorkPublicationEvidence: proofs[output.ID],
					ArchiveRunID:            receipt.ID, Folder: decision.Folder, JobID: jobState.ID,
					Disposition: decision.Disposition, ProfileReference: pkg.profile,
					SourceVideoCount: len(pkg.originalIDs), ArchiveStorageID: output.StorageID,
					ArchivePackageID: output.ID, ArchiveDate: pkg.presentation.ArchiveDate,
					ArchiveDisplayName: pkg.presentation.DisplayName, ArchiveVideoFileName: pkg.presentation.VideoFileName,
					ArchiveRelativePath: pkg.directory, ArchiveState: packageState, CompletedAt: pkg.recordedAt,
				})
			}
		}
	}
	for _, history := range result {
		sort.Slice(history.completed, func(i, j int) bool {
			left, right := history.completed[i], history.completed[j]
			if !left.CompletedAt.Equal(right.CompletedAt) {
				return left.CompletedAt.After(right.CompletedAt)
			}
			return left.ArchivePackageID < right.ArchivePackageID
		})
	}
	return result, nil
}

func completedWorkRelativePath(output execution.StepOutput, target execution.OutputTarget) string {
	relativePath := strings.TrimSpace(output.RelativePath)
	if relativePath == "" {
		relativePath = strings.TrimSpace(target.RelativePath)
	}
	if relativePath == "" {
		return ""
	}
	clean := path.Clean(strings.ReplaceAll(relativePath, `\`, "/"))
	if clean == "." || clean == ".." || path.IsAbs(clean) || strings.HasPrefix(clean, "../") {
		return ""
	}
	directory := path.Dir(clean)
	if directory == "." {
		return ""
	}
	return directory
}

func workOptions(decision organization.OrganizationDecision) []WorkOptionView {
	if decision.Disposition != vocabulary.OrganizationHold {
		return nil
	}
	options := organization.AvailableWorkOptions(decision)
	views := make([]WorkOptionView, 0, len(options))
	for _, option := range options {
		views = append(views, WorkOptionView{
			Disposition: option.Disposition, TargetVideoBitRateKbps: option.TargetVideoBitRateKbps,
		})
	}
	return views
}

func latestArchiveRunReceipts(receipts []organization.ArchiveOrganizationReceipt) []organization.ArchiveOrganizationReceipt {
	byDrive := make(map[string]organization.ArchiveOrganizationReceipt)
	for _, receipt := range receipts {
		current, found := byDrive[receipt.WorkspaceDriveID]
		if !found || receipt.CompletedAt.After(current.CompletedAt) ||
			(receipt.CompletedAt.Equal(current.CompletedAt) && receipt.ID > current.ID) {
			byDrive[receipt.WorkspaceDriveID] = receipt
		}
	}
	latest := make([]organization.ArchiveOrganizationReceipt, 0, len(byDrive))
	for _, receipt := range byDrive {
		latest = append(latest, receipt)
	}
	sort.Slice(latest, func(i, j int) bool { return latest[i].WorkspaceDriveID < latest[j].WorkspaceDriveID })
	return latest
}

func (service *Service) mergeInventory(ctx context.Context, drives map[string]*projectionDriveState) error {
	if service.candidates == nil || service.storages == nil || service.workers == nil || service.now == nil {
		return nil
	}
	candidates, err := service.candidates.ListCandidates(ctx)
	if err != nil {
		return err
	}
	accesses, err := service.storages.ListAccess(ctx)
	if err != nil {
		return err
	}
	projectionTime := service.now().UTC()
	statuses := service.workers.Statuses(projectionTime)
	previewDate := projectionTime.Format("2006-01-02")
	var sessions []archiveintake.Session
	if service.intakeSessions != nil {
		sessions, err = service.intakeSessions.ListSessions(ctx)
		if err != nil {
			return err
		}
	}
	statusByWorker := make(map[string]worker.Status, len(statuses))
	candidateByVolume := make(map[string]archiveintake.Candidate, len(candidates))
	observations := make(map[string]worker.StorageObservation)
	attachedVolumes := make(map[string]worker.AttachedVolumeObservation)
	for _, status := range statuses {
		statusByWorker[status.WorkerID] = status
		for _, observation := range status.Metrics.StorageObservations {
			observations[status.WorkerID+"\x00"+observation.StorageID] = observation
		}
		for _, volume := range status.Metrics.AttachedVolumes {
			attachedVolumes[status.WorkerID+"\x00"+volume.StorageID] = volume
		}
	}
	for _, candidate := range candidates {
		candidateByVolume[candidate.VolumeID] = candidate
		state := drives[candidate.VolumeID]
		if state == nil {
			state = &projectionDriveState{view: DriveView{
				WorkspaceDriveID: candidate.VolumeID, WorkerID: candidate.WorkerID,
				SourceVolumeID: candidate.VolumeID, SourceStorageID: candidate.StorageID,
				CandidateRevision: candidate.Revision, State: "UNCLASSIFIED",
			}, folders: make(map[string]FolderView), discoveredFolders: make(map[string]FolderView)}
			drives[candidate.VolumeID] = state
		}
		state.view.CandidateRevision = candidate.Revision
		var selectionSession archiveintake.Session
		for _, session := range sessions {
			if session.WorkspaceDriveID != candidate.VolumeID || session.VolumeID != candidate.VolumeID ||
				session.StorageID != candidate.StorageID || session.WorkerID != candidate.WorkerID ||
				session.CandidateRevision != candidate.Revision {
				continue
			}
			if selectionSession.ID == "" || session.SelectedAt.After(selectionSession.SelectedAt) ||
				(session.SelectedAt.Equal(selectionSession.SelectedAt) && session.ID > selectionSession.ID) {
				selectionSession = session
			}
		}
		if selectionSession.ID != "" {
			session := selectionSession
			state.view.SelectionSessionID = session.ID
			if state.view.ArchiveRunID == "" {
				state.view.SessionID = session.ID
			}
		}
		if state.view.SourceVolumeID == "" {
			state.view.SourceVolumeID = candidate.VolumeID
		}
		if state.view.SourceStorageID == "" {
			state.view.SourceStorageID = candidate.StorageID
		}
		observation, found := observations[candidate.WorkerID+"\x00"+candidate.StorageID]
		if !found {
			continue
		}
		state.view.FolderDiscoveryState = observation.DiscoveryState
		state.view.DiscoveryGap = observation.DiscoveryGap
		state.view.FolderDiscoveryRevision = observation.DiscoveryRevision
		state.view.DiscoveredFileCount = 0
		contexts := service.classificationRules.InspectListing(candidate.VolumeID, observation)
		originals := make(organization.CameraOriginalIndex)
		if observation.DiscoveryState == vocabulary.FolderDiscoveryReady {
			state.view.DiscoveredDirectories = observation.Directories
			for _, folder := range observation.Folders {
				for _, video := range folder.Videos {
					originals.Observe(video.RelativePath, video.SizeBytes)
				}
			}
		}
		for _, folder := range observation.Folders {
			videos := make([]SourceVideoView, 0, len(folder.Videos))
			originalNames := make([]string, 0, len(folder.Videos))
			for _, video := range folder.Videos {
				videos = append(videos, SourceVideoView{
					RelativePath: video.RelativePath, FileName: video.FileName,
					SizeBytes: video.SizeBytes, ModifiedAt: video.ModifiedAt,
				})
				originalNames = append(originalNames, video.FileName)
			}
			role := service.classificationRules.AssessSourceRole(folder.Folder, originalNames)
			if role.Role == organization.RoleProxy {
				for i, video := range videos {
					if original := originals.Match(video.RelativePath, video.SizeBytes); original != "" {
						videos[i].MatchedOriginal = original
						role.MatchedProxies++
					}
				}
				role.UnpairedProxies = folder.VideoCount - role.MatchedProxies
			}
			view := FolderView{
				SourceRole: &role, Folder: folder.Folder, InputRevision: observation.DiscoveryRevision,
				VideoCount: folder.VideoCount, EstimatedOutputBytes: folder.InputBytes, Videos: videos,
			}
			if context := contexts[folder.Folder]; context != nil {
				view.CopyCandidates = context.CopyCandidates
				view.EventPreview = context.Preview
				view.Placement = context.Placement
				for i, v := range videos {
					switch {
					case v.MatchedOriginal != "":
						videos[i].ContextEvidence = &ContextEvidence{"MATCHED_PROXY", v.MatchedOriginal}
					case organization.CameraProxyDirectory(folder.Folder):
						videos[i].ContextEvidence = &ContextEvidence{"UNPAIRED_PROXY", folder.Folder}
					case context.EditorialWitness != "":
						videos[i].ContextEvidence = &ContextEvidence{"EDITORIAL_INPUT", context.EditorialWitness}
					}
				}
			}
			if preview, previewErr := archive.PreviewFlatPackage(previewDate, folder.Folder, originalNames, folder.VideoCount); previewErr == nil {
				if view.Placement != nil && view.EventPreview != nil {
					p := view.Placement
					first := p.Output(folder.Folder, videos[0].RelativePath)
					preview.FirstIndividualDirectoryPattern, preview.FirstIndividualVideoFileName = p.Directory, first.Video
					preview.CombinedDirectoryPattern, preview.CombinedVideoFileName = p.Directory, view.EventPreview.Video
					if view.EventPreview.Video == first.Video {
						preview.MinimumResultCount = folder.VideoCount
					}
				}
				view.ExpectedResult = preview
			}
			state.view.DiscoveredFileCount += folder.VideoCount
			state.discoveredFolders[folder.Folder] = view
			if scoped, exists := state.folders[folder.Folder]; exists && state.view.ArchiveRunID != "" {
				if scoped.VideoCountUnknown {
					if scoped.InputRevision != observation.DiscoveryRevision || observation.DiscoveryState != vocabulary.FolderDiscoveryReady ||
						state.view.WorkerID != candidate.WorkerID || state.view.SourceStorageID != candidate.StorageID {
						continue
					}
					scoped.VideoCountUnknown = false
				}
				if scoped.InputRevision != observation.DiscoveryRevision && len(scoped.Videos) > 0 && scoped.Videos[0].RenderSelection != nil {
					continue
				}
				scoped.VideoCount = folder.VideoCount
				if scoped.DecisionID == "" || scoped.EstimatedOutputBytes == 0 {
					scoped.EstimatedOutputBytes = folder.InputBytes
				}
				scoped.Videos = append([]SourceVideoView(nil), videos...)
				if scoped.InputRevision == observation.DiscoveryRevision {
					scoped.CopyCandidates = view.CopyCandidates
					if scoped.DecisionID == "" {
						scoped.EventPreview = view.EventPreview
					}
					if scoped.SourceRole == nil {
						scoped.SourceRole = view.SourceRole
					}
					inspections := make(map[string]ClassificationAssetView, len(scoped.ClassificationAssets))
					for _, asset := range scoped.ClassificationAssets {
						inspections[asset.RelativePath] = asset
					}
					for i, video := range scoped.Videos {
						asset, ok := inspections[video.RelativePath]
						if !ok || len(asset.VideoStreams) == 0 {
							continue
						}
						if scoped.SourceRole != nil && scoped.SourceRole.Role == organization.RoleProxy {
							scoped.Videos[i].MatchedOriginal = asset.MatchedOriginal
						}
						scoped.Videos[i].RenderSelection = asset.RenderSelection
						scoped.Videos[i].MetadataHint = asset.MetadataHint
						scoped.Videos[i].Measurement = asset.measurement()
					}
				} else {
					for i := range scoped.Videos {
						scoped.Videos[i].MatchedOriginal = ""
						scoped.Videos[i].ContextEvidence = nil
					}
				}
				state.folders[folder.Folder] = scoped
			}
			if state.view.ArchiveRunID == "" {
				state.folders[folder.Folder] = view
			}
		}
		if state.view.ArchiveRunID == "" {
			state.view.InputRevision = observation.DiscoveryRevision
			state.view.FileCount = state.view.DiscoveredFileCount
		} else if state.view.FileCountUnknown {
			// Before the organization receipt, only the selected folders in the
			// same discovery revision establish the run's file count.
			measured, files := 0, 0
			for _, folder := range state.folders {
				if !folder.VideoCountUnknown {
					measured++
					files += folder.VideoCount
				}
			}
			if measured == len(state.folders) {
				state.view.FileCount, state.view.FileCountUnknown = files, false
			}
		}
	}
	for _, state := range drives {
		connectionWorkerID := state.view.WorkerID
		candidate, hasCandidate := candidateByVolume[state.view.WorkspaceDriveID]
		if hasCandidate {
			connectionWorkerID = candidate.WorkerID
		}
		state.view.ConnectionWorkerID = connectionWorkerID
		state.view.ConnectionState = vocabulary.VolumeUnknown
		status, found := statusByWorker[connectionWorkerID]
		workerLive := found && liveWorkerState(status.State)
		if found {
			state.view.ConnectionObservedAt = status.Metrics.ObservedAt
			if state.view.ConnectionObservedAt.IsZero() {
				state.view.ConnectionObservedAt = status.LastHeartbeat
			}
		}
		source, sourceObserved := attachedVolumes[connectionWorkerID+"\x00"+state.view.SourceStorageID]
		sourceMatches := sourceObserved && source.VolumeID == state.view.WorkspaceDriveID
		if workerLive {
			if sourceMatches && (!hasCandidate || candidate.Connected) {
				state.view.ConnectionState = vocabulary.VolumeConnected
			} else {
				state.view.ConnectionState = vocabulary.VolumeDisconnected
			}
		}
		seenStorageIDs := make(map[string]bool)
		if sourceObserved {
			state.view.StorageCandidates = append(state.view.StorageCandidates, StorageView{
				StorageID: source.StorageID, Role: vocabulary.StorageSourceMedia,
				WorkspaceDriveID: source.VolumeID, AccessKind: vocabulary.StorageAccessAttachedVolume,
				Accessible: state.view.ConnectionState == vocabulary.VolumeConnected,
				Model:      source.Model, Label: source.Label, FileSystem: source.FileSystem,
				CapacityBytes: source.CapacityBytes, FreeBytes: source.FreeBytes,
			})
			seenStorageIDs[source.StorageID] = true
		} else if state.view.SourceStorageID != "" {
			state.view.StorageCandidates = append(state.view.StorageCandidates, StorageView{
				StorageID: state.view.SourceStorageID, Role: vocabulary.StorageSourceMedia,
				WorkspaceDriveID: state.view.WorkspaceDriveID, AccessKind: vocabulary.StorageAccessAttachedVolume,
				Accessible: false,
			})
			seenStorageIDs[state.view.SourceStorageID] = true
		}
		// Every other attached data volume is also an explicit archive target
		// candidate. The source logical volume itself is excluded by identity;
		// choosing a candidate still belongs to the human start command.
		for _, attached := range status.Metrics.AttachedVolumes {
			if seenStorageIDs[attached.ArchiveStorageID] || attached.VolumeID == state.view.WorkspaceDriveID {
				continue
			}
			state.view.StorageCandidates = append(state.view.StorageCandidates, StorageView{
				StorageID: attached.ArchiveStorageID, Role: vocabulary.StorageArchivePrimary,
				WorkspaceDriveID: attached.VolumeID, AccessKind: vocabulary.StorageAccessAttachedVolume, Accessible: workerLive,
				Model: attached.Model, Label: attached.Label, FileSystem: attached.FileSystem,
				CapacityBytes: attached.CapacityBytes, FreeBytes: attached.FreeBytes,
			})
			seenStorageIDs[attached.ArchiveStorageID] = true
		}
		for _, access := range accesses {
			if !status.Metrics.AccessibleStorageIDs[access.StorageID] ||
				seenStorageIDs[access.StorageID] ||
				(access.Role != vocabulary.StorageSourceMedia && access.Role != vocabulary.StorageArchivePrimary) {
				continue
			}
			observation, observed := observations[connectionWorkerID+"\x00"+access.StorageID]
			accessKind := observation.AccessKind
			if !accessKind.Valid() {
				accessKind = vocabulary.StorageAccessLocal
			}
			state.view.StorageCandidates = append(state.view.StorageCandidates, StorageView{
				StorageID: access.StorageID, Role: access.Role, WorkspaceDriveID: access.WorkspaceDriveID,
				AccessKind: accessKind, Accessible: workerLive && observed && observation.Connected,
				CapacityBytes: observation.CapacityBytes, FreeBytes: observation.FreeBytes,
			})
			seenStorageIDs[access.StorageID] = true
		}
		sort.Slice(state.view.StorageCandidates, func(i, j int) bool {
			return state.view.StorageCandidates[i].StorageID < state.view.StorageCandidates[j].StorageID
		})
	}
	return nil
}

func liveWorkerState(state string) bool {
	switch state {
	case "ONLINE", "BUSY", "DRAINING":
		return true
	default:
		return false
	}
}

func listSnapshots(loader SnapshotLoader) ([]command.Snapshot, error) {
	lister, ok := loader.(SnapshotLister)
	if !ok {
		return nil, nil
	}
	return lister.ListSnapshots()
}

func folderVideoCount(files []organization.CoordinatedFile, folder string) int {
	count := 0
	for _, file := range files {
		fileFolder := path.Dir(file.RelativePath)
		if fileFolder == "." {
			fileFolder = "root"
		}
		if fileFolder == folder {
			count++
		}
	}
	return count
}

func estimatedOutputBytes(decision organization.OrganizationDecision) uint64 {
	var total uint64
	if decision.Disposition == vocabulary.OrganizationAsIs {
		for _, input := range decision.Inputs {
			if input.Inspection.SizeBytes > 0 {
				total += uint64(input.Inspection.SizeBytes)
			}
		}
		return total
	}
	if decision.Disposition != vocabulary.OrganizationRenderRecordings && decision.Disposition != vocabulary.OrganizationCompileSourceSequence {
		return 0
	}
	for _, input := range decision.Inputs {
		profile := decision.ProfileReference
		if input.RenderSelection != nil {
			profile = input.RenderSelection.ProfileReference
		}
		bitRate := int64(6_000_000)
		if decision.Disposition == vocabulary.OrganizationCompileSourceSequence || strings.Contains(strings.ToLower(profile), "20mbps") {
			bitRate = 20_000_000
		}
		if input.Inspection.DurationMillis > 0 {
			total += uint64(input.Inspection.DurationMillis * bitRate / 8 / 1000)
		}
	}
	return total
}

func classificationAssets(decision organization.OrganizationDecision) []ClassificationAssetView {
	assets := make([]ClassificationAssetView, 0, len(decision.Inputs))
	for _, input := range decision.Inputs {
		inspection := input.Inspection
		hint := input.MetadataHint
		if decision.ClassificationRulesSHA256 == "" {
			hint = organization.SourceMetadataHint(decision.Folder, inspection)
		}
		assets = append(assets, ClassificationAssetView{
			SpeechAssessment: inspection.SpeechAssessment,
			RenderSelection:  input.RenderSelection, MatchedOriginal: input.MatchedOriginal, InspectionID: inspection.ID, MetadataHint: hint,
			OriginalAssetID: input.OriginalAssetID, RelativePath: input.RelativePath,
			Checksum: inspection.OriginalChecksum, DurationMillis: inspection.DurationMillis,
			SizeBytes: inspection.SizeBytes, BitRate: inspection.BitRate,
			Containers:   append([]string(nil), inspection.Containers...),
			VideoStreams: append([]mediaanalysis.VideoStream(nil), inspection.VideoStreams...),
			AudioStreams: append([]mediaanalysis.AudioStream(nil), inspection.AudioStreams...),
		})
	}
	return assets
}

func (service *Service) projectArchiveRun(view *DriveView, receipt organization.ArchiveOrganizationReceipt) {
	if view == nil || receipt.ID == "" || receipt.ID != view.ArchiveRunID {
		return
	}
	view.ArchiveRunRevision = 1
	snapshot, err := service.jobs.Load(receipt.ID)
	if err != nil {
		return
	}
	archiveRun, err := archiverun.Decode(snapshot)
	if err != nil {
		return
	}
	view.ArchiveRunRevision = archiveRun.Revision
	view.SourceStorageID = archiveRun.SourceStorageID
	view.ArchiveStorageID = archiveRun.ArchiveStorageID
}

func (service *Service) transcriptionJobs() (map[string][]job.State, error) {
	result := make(map[string][]job.State)
	lister, ok := service.jobs.(SnapshotLister)
	if !ok {
		return result, nil
	}
	snapshots, err := lister.ListSnapshots()
	if err != nil {
		return nil, err
	}
	for _, snapshot := range snapshots {
		state, err := job.Decode(snapshot)
		if err != nil || (state.TemplateName != "archive-transcription" && state.TemplateName != pipeline.ArchiveTranscriptionRecoveryName) {
			continue
		}
		archiveRunID, folder := jobArchiveRunAndFolder(state)
		if archiveRunID == "" || folder == "" {
			continue
		}
		key := archiveRunID + "\x00" + folder
		result[key] = append(result[key], state)
	}
	for key := range result {
		jobs := result[key]
		replaced := make(map[string]bool)
		for _, item := range jobs {
			if item.RecoverySource != nil && item.RecoverySource.ActionCode == job.RecoveryActionRetryTranscriptionShortPath {
				replaced[item.RecoverySource.JobID] = true
			}
		}
		active := jobs[:0]
		for _, item := range jobs {
			if !replaced[item.ID] {
				active = append(active, item)
			}
		}
		sort.Slice(active, func(i, j int) bool { return active[i].ID < active[j].ID })
		result[key] = active
	}
	return result, nil
}

func (service *Service) organizationJobs() (map[string]job.State, error) {
	result := make(map[string]job.State)
	lister, ok := service.jobs.(SnapshotLister)
	if !ok {
		return result, nil
	}
	snapshots, err := lister.ListSnapshots()
	if err != nil {
		return nil, err
	}
	for _, snapshot := range snapshots {
		state, err := job.Decode(snapshot)
		if err != nil || !strings.HasPrefix(state.TemplateName, "archive-intake-") {
			continue
		}
		archiveRunID, folder := jobArchiveRunAndFolder(state)
		if archiveRunID == "" || folder == "" {
			continue
		}
		key := archiveRunID + "\x00" + folder
		previous, found := result[key]
		if !found || state.Revision > previous.Revision {
			result[key] = state
		}
	}
	return result, nil
}

func jobArchiveRunAndFolder(state job.State) (string, string) {
	for _, step := range state.Steps {
		if step.ExecutionSpec == nil {
			continue
		}
		parameters := step.ExecutionSpec.Parameters
		if parameters.ArchiveRunID != "" && parameters.MediaFolder != "" {
			return parameters.ArchiveRunID, parameters.MediaFolder
		}
	}
	return "", ""
}

func currentStepState(state job.State) workflow.StepState {
	for _, step := range state.Steps {
		if step.Workflow.ID == state.CurrentStepID {
			return step.Workflow.State
		}
	}
	if completedJob(state) {
		return workflow.Completed
	}
	return workflow.Queued
}

func completedJob(state job.State) bool {
	if len(state.Steps) == 0 {
		return false
	}
	for _, step := range state.Steps {
		if step.Workflow.State != workflow.Completed {
			return false
		}
	}
	return true
}

func (drive *projectionDriveState) projectCatalog(state job.State) {
	view := &drive.view
	for _, step := range state.Steps {
		if (step.Workflow.ID != "archive_catalog" && step.Workflow.ID != "reconcile_archive_publication") || step.Workflow.State != workflow.Completed {
			continue
		}
		spec := step.ExecutionSpec
		if spec != nil && ((spec.Parameters.ArchiveRunID != "" && spec.Parameters.ArchiveRunID != view.ArchiveRunID) || (view.ArchiveStorageID != "" && spec.Parameters.ArchiveStorageID != "" && spec.Parameters.ArchiveStorageID != view.ArchiveStorageID)) {
			continue
		}
		at := step.LastEventAt
		record := step.OutputRecord
		if record != nil && !record.RecordedAt.IsZero() {
			at = record.RecordedAt
		}
		if at.After(view.CatalogUpdatedAt) {
			view.CatalogUpdatedAt = at
		}
		if record == nil || spec == nil || spec.Parameters.ArchiveRunID != view.ArchiveRunID || len(record.Outputs) != 1 {
			view.CatalogCountUnknown = true
			continue
		}
		output := record.Outputs[0]
		var ids []string
		if p := record.CatalogPublication; p != nil {
			if p.Matches(view.ArchiveRunID, spec.Parameters.ArchiveStorageID, output) {
				for _, pkg := range p.Packages {
					ids = append(ids, pkg.PackageID)
				}
			}
		} else if output.Kind == execution.OutputArchiveCatalog && output.StorageID == spec.Parameters.ArchiveStorageID && record.ValidateFor(*spec) == nil {
			ref := output.VerificationReference(execution.OperationWriteArchiveCatalog)
			if slices.Contains(record.VerificationReferences, ref) {
				for _, input := range spec.Inputs {
					if input.StorageID != output.StorageID || input.ArtifactID == "" || (input.Kind != execution.OutputArchiveRevision && input.Kind != execution.OutputOrganizedMedia) {
						ids = nil
						break
					}
					ids = append(ids, input.ArtifactID)
				}
			}
		}
		if len(ids) == 0 {
			view.CatalogCountUnknown = true
			continue
		}
		if drive.publishedPackages == nil {
			drive.publishedPackages = map[string]bool{}
		}
		for _, id := range ids {
			drive.publishedPackages[output.StorageID+"\x00"+id] = true
		}
		view.CatalogRowCount = len(drive.publishedPackages)
	}
}

func projectStageOne(state job.State, total int) []StageView {
	stages := make([]StageView, 0, len(state.Steps))
	for _, step := range state.Steps {
		id := ""
		switch step.Workflow.ID {
		case "source_timeline":
			id = "markers"
		case "render", "sequence_render":
			id = "render"
		case "qc":
			id = "qc"
		case "organize":
			id = "archive"
		}
		if id != "" {
			stages = append(stages, stageView(id, step, total))
		}
	}
	return stages
}

func projectStageTwo(state job.State, total int) []StageView {
	stages := make([]StageView, 0, len(state.Steps))
	for _, step := range state.Steps {
		id := ""
		switch step.Workflow.ID {
		case "audio", "transcript", "subtitle", "transcript_text":
			id = step.Workflow.ID
		case "archive_package_revision":
			id = "add"
		}
		if id != "" {
			stages = append(stages, stageView(id, step, total))
		}
	}
	return stages
}

func projectStageTwoJobs(states []job.State) []StageView {
	byID := make(map[string][]StageView)
	for _, state := range states {
		for _, stage := range projectStageTwo(state, 1) {
			byID[stage.ID] = append(byID[stage.ID], stage)
		}
	}
	result := make([]StageView, 0, len(byID))
	for id, values := range byID {
		aggregate := StageView{ID: id, State: workflow.Completed, TotalCount: len(states)}
		if len(values) == 1 {
			aggregate.Items = values[0].Items
		}
		for _, value := range values {
			if value.TotalCount > 1 {
				aggregate.TotalCount += value.TotalCount - 1
			}
			aggregate.CompletedCount += value.CompletedCount
		}
		aggregate.State, aggregate.WaitReason, aggregate.WaitTargetStorageID = aggregateStageViews(values)
		result = append(result, aggregate)
	}
	return orderedStages(result)
}

func aggregateStageViews(values []StageView) (workflow.StepState, vocabulary.WaitReason, string) {
	for _, desired := range []workflow.StepState{
		workflow.Failed, workflow.Waiting, workflow.Running, workflow.Verifying,
		workflow.Reserved, workflow.Paused, workflow.Queued, workflow.Cancelled,
	} {
		var selected *StageView
		for index := range values {
			if values[index].State == desired {
				selected = &values[index]
				break
			}
		}
		if selected == nil {
			continue
		}
		if desired != workflow.Waiting {
			return desired, "", ""
		}
		reason, target := selected.WaitReason, selected.WaitTargetStorageID
		for _, value := range values {
			if value.State == workflow.Waiting && (value.WaitReason != reason || value.WaitTargetStorageID != target) {
				return desired, "", ""
			}
		}
		return desired, reason, target
	}
	return workflow.Completed, "", ""
}

func aggregateStageTwoState(states []job.State) (string, workflow.StepState) {
	// Folder display stages omit the independent catalog record. Derive the
	// current state from each Job's actual step, including final publication.
	current := make([]StageView, 0, len(states))
	for _, state := range states {
		id := state.CurrentStepID
		if id == "archive_package_revision" {
			id = "add"
		}
		current = append(current, StageView{ID: id, State: currentStepState(state)})
	}
	status, _, _ := aggregateStageViews(current)
	if status != workflow.Completed {
		for _, step := range orderedStages(current) {
			if step.State == status {
				return step.ID, status
			}
		}
	}
	return "archive_catalog", workflow.Completed
}

// TranscriptQualities reads validated assessments persisted with a completed transcript step.
func TranscriptQualities(state job.State) []TranscriptQualityView {
	for _, step := range state.Steps {
		if step.Workflow.ID != "transcript" || step.Workflow.State != workflow.Completed || step.ExecutionSpec == nil || step.OutputRecord == nil {
			continue
		}
		originals := make(map[string]string, len(step.ExecutionSpec.Outputs))
		for _, target := range step.ExecutionSpec.Outputs {
			originals[target.ID] = target.OriginalAssetID
		}
		result := make([]TranscriptQualityView, 0, len(step.OutputRecord.Outputs))
		for _, output := range step.OutputRecord.Outputs {
			if output.Kind != execution.OutputTranscript || output.TranscriptQuality == nil || output.TranscriptQuality.Validate() != nil {
				continue
			}
			quality := output.TranscriptQuality
			result = append(result, TranscriptQualityView{
				UndecodableTextCount: quality.UndecodableTextCount, UndecodablePositionsMillis: append([]int64(nil), quality.UndecodablePositionsMillis...),
				UnresolvedTimingCount: quality.UnresolvedTimingCount, UnresolvedPositionsMillis: append([]int64(nil), quality.UnresolvedPositionsMillis...),
				RepeatedRunCount: quality.RepeatedRunCount, RepeatedPositionsMillis: append([]int64(nil), quality.RepeatedPositionsMillis...),
				TranscriptID: output.ID, OriginalAssetID: originals[output.ID], State: quality.State,
				Reasons:        append([]transcription.QualityReason(nil), quality.Reasons...),
				DurationMillis: quality.DurationMillis, SegmentCount: quality.SegmentCount,
				TextCharacterCount: quality.TextCharacterCount,
			})
		}
		sort.Slice(result, func(i, j int) bool { return result[i].TranscriptID < result[j].TranscriptID })
		return result
	}
	return nil
}

func stageView(id string, step job.Step, total int) StageView {
	waitTargetStorageID := ""
	if step.Workflow.State == workflow.Waiting && step.Workflow.WaitReason == vocabulary.WaitDevice {
		waitTargetStorageID = step.WaitTargetStorageID
	}
	completed := completedItemCount(step.Workflow.State, step.Progress, total)
	items := archiveworkspace.ObservedItems(step)
	if items != nil {
		completed, total = items.Completed, items.Total
	}
	return StageView{
		ID: id, Items: items, State: step.Workflow.State, WaitReason: step.Workflow.WaitReason,
		WaitTargetStorageID: waitTargetStorageID,
		CompletedCount:      completed, TotalCount: total,
	}
}

func completedItemCount(state workflow.StepState, progress float64, total int) int {
	if total <= 0 {
		return 0
	}
	if state == workflow.Completed {
		return total
	}
	if progress <= 0 {
		return 0
	}
	if progress >= 1 {
		return total
	}
	completed := int(progress * float64(total))
	if completed < 0 {
		return 0
	}
	if completed > total {
		return total
	}
	return completed
}

var stageOrder = map[string]int{
	"classification": 0, "markers": 1, "render": 2, "qc": 3, "archive": 4,
	"audio": 5, "transcript": 6, "subtitle": 7, "transcript_text": 8, "add": 9,
	"job_pending": 10,
}

func orderedStages(stages []StageView) []StageView {
	result := append([]StageView(nil), stages...)
	sort.SliceStable(result, func(i, j int) bool {
		left, leftFound := stageOrder[result[i].ID]
		right, rightFound := stageOrder[result[j].ID]
		if !leftFound {
			left = len(stageOrder) + 1
		}
		if !rightFound {
			right = len(stageOrder) + 1
		}
		return left < right
	})
	return result
}

func summarizeFolders(drive *DriveView, transcriptionJobs map[string][]job.State) (stageOneRemaining, stageTwoRemaining, holds, eligible int) {
	for _, folder := range drive.Folders {
		if folder.Disposition == vocabulary.OrganizationExcludeFromRun {
			continue
		}
		if folder.Disposition == vocabulary.OrganizationHold {
			holds++
			continue
		}
		stageOneTerminal := (folder.ArchiveState.Valid() && folder.StepState == workflow.Completed) || folder.StepState == workflow.Failed || folder.StepState == workflow.Cancelled
		if folder.TranscriptionJobID == "" && !stageOneTerminal {
			stageOneRemaining++
		}
		if folder.CanAddTranscription {
			eligible++
		}
		// One failed transcription can share a folder with another Job that
		// still has work. Count the folder once until every Job settles.
		if slices.ContainsFunc(transcriptionJobs[drive.ArchiveRunID+"\x00"+folder.Folder], func(state job.State) bool {
			step := currentStepState(state)
			return step != workflow.Completed && step != workflow.Failed && step != workflow.Cancelled
		}) {
			stageTwoRemaining++
		}
	}
	return
}

func archiveRunState(view DriveView) string {
	if view.StageOneRemaining > 0 {
		return "STAGE_ONE_RUNNING"
	}
	if view.StageTwoRemaining > 0 {
		return "STAGE_TWO_RUNNING"
	}
	for _, folder := range view.Folders {
		if folder.CanAddTranscription && folder.TranscriptionJobID == "" {
			return "TRANSCRIPTION_READY"
		}
	}
	return "COMPLETED"
}

func driveStateName(view DriveView) string {
	if view.StageOneRemaining > 0 || view.StageTwoRemaining > 0 {
		return "IN_PROGRESS"
	}
	if view.HoldCount > 0 {
		return "HAS_HOLD"
	}
	return "COMPLETED"
}

func (service *Service) Override(ctx context.Context, request OverrideCommand) (organization.OrganizationDecision, error) {
	if strings.TrimSpace(request.CommandID) == "" || strings.TrimSpace(request.DecisionID) == "" ||
		strings.TrimSpace(request.IdempotencyKey) == "" || strings.TrimSpace(request.ArchiveRunID) == "" || strings.TrimSpace(request.WorkspaceDriveID) == "" ||
		strings.TrimSpace(request.Folder) == "" || request.ExpectedInputRevision == 0 ||
		(request.Actor.Type != vocabulary.ActorHuman && request.Actor.Type != vocabulary.ActorArchivist) ||
		strings.TrimSpace(request.Actor.ID) == "" || request.OccurredAt.IsZero() || !request.Disposition.Valid() {
		return organization.OrganizationDecision{}, organization.ErrInvalidDecision
	}
	digest, err := overrideDigest(request)
	if err != nil {
		return organization.OrganizationDecision{}, err
	}
	stored, storedDigest, found, err := service.store.FindOverrideReceipt(ctx, request.IdempotencyKey)
	if err != nil {
		return organization.OrganizationDecision{}, err
	}
	if found {
		if storedDigest != digest {
			return organization.OrganizationDecision{}, command.ErrIdempotencyConflict
		}
		if err := service.continueResolvedFolder(ctx, request.ArchiveRunID, request.IdempotencyKey, stored, request.OccurredAt); err != nil {
			return organization.OrganizationDecision{}, err
		}
		return stored, nil
	}
	latest, err := service.store.LatestDecisionForArchiveRun(ctx, request.ArchiveRunID, request.Folder)
	if err != nil {
		return organization.OrganizationDecision{}, err
	}
	noise := organization.NoiseCandidateKind(latest.Folder, latest.SourceRole) != ""
	if request.WorkspaceDriveID != latest.WorkspaceDriveID || ((noise || request.ExpectedDecisionID != "") && request.ExpectedDecisionID != latest.ID) {
		return organization.OrganizationDecision{}, organization.ErrStaleInputRevision
	}
	history, err := organization.NewDecisionHistory(latest)
	if err != nil {
		return organization.OrganizationDecision{}, err
	}
	reason := strings.TrimSpace(request.Reason)
	basis := append([]string(nil), request.Basis...)
	if request.Actor.Type == vocabulary.ActorHuman {
		if reason == "" {
			reason = "explicit operator classification"
		}
		if noise || len(basis) == 0 {
			basis = append(basis, "previous-decision:"+latest.ID)
		}
	}
	decision, err := history.RecordOverride(organization.OverrideRequest{
		DecisionID: request.DecisionID, ExpectedInputRevision: request.ExpectedInputRevision,
		Disposition: request.Disposition, TargetVideoBitRateKbps: request.TargetVideoBitRateKbps,
		DecidedByType: request.Actor.Type, DecidedBy: request.Actor.ID,
		Reason: reason, Basis: basis, DecidedAt: request.OccurredAt,
	})
	if err != nil {
		return organization.OrganizationDecision{}, err
	}
	if err := service.store.AppendOverride(ctx, request.IdempotencyKey, digest, latest.ID, decision); err != nil {
		return organization.OrganizationDecision{}, err
	}
	if err := service.continueResolvedFolder(ctx, request.ArchiveRunID, request.IdempotencyKey, decision, request.OccurredAt); err != nil {
		return organization.OrganizationDecision{}, err
	}
	return decision, nil
}

func (service *Service) continueResolvedFolder(ctx context.Context, archiveRunID, idempotencyKey string, decision organization.OrganizationDecision, occurredAt time.Time) error {
	if decision.Disposition == vocabulary.OrganizationHold || decision.Disposition == vocabulary.OrganizationExcludeFromRun {
		return nil
	}
	if service.resolvedFolders == nil {
		return ErrInvalidConfiguration
	}
	receipts, err := service.store.Receipts(ctx)
	if err != nil {
		return err
	}
	for _, receipt := range receipts {
		if receipt.ID != archiveRunID || receipt.WorkspaceDriveID != decision.WorkspaceDriveID || receipt.InputRevision != decision.InputRevision {
			continue
		}
		containsFolder := false
		for _, folder := range receipt.Folders {
			if folder.Folder == decision.Folder {
				containsFolder = true
				break
			}
		}
		if !containsFolder {
			continue
		}
		snapshot, err := service.jobs.Load(receipt.ID)
		if err != nil {
			return err
		}
		archiveRun, err := archiverun.Decode(snapshot)
		if err != nil {
			return err
		}
		_, err = service.resolvedFolders.StartResolvedFolder(ctx, receipt.SessionID, idempotencyKey, archiveRun, decision, occurredAt)
		return err
	}
	return command.ErrTargetNotFound
}

func overrideDigest(request OverrideCommand) (string, error) {
	payload, err := json.Marshal(struct {
		ExpectedDecisionID     string                             `json:"expected_decision_id,omitempty"`
		DecisionID             string                             `json:"decision_id"`
		ArchiveRunID           string                             `json:"archive_run_id"`
		WorkspaceDriveID       string                             `json:"workspace_drive_id"`
		Folder                 string                             `json:"folder"`
		ExpectedInputRevision  uint64                             `json:"expected_input_revision"`
		Disposition            vocabulary.OrganizationDisposition `json:"disposition"`
		TargetVideoBitRateKbps int                                `json:"target_video_bitrate_kbps"`
		Actor                  command.Actor                      `json:"actor"`
		Reason                 string                             `json:"reason"`
		Basis                  []string                           `json:"basis"`
	}{
		ExpectedDecisionID: request.ExpectedDecisionID, DecisionID: request.DecisionID, ArchiveRunID: request.ArchiveRunID, WorkspaceDriveID: request.WorkspaceDriveID, Folder: request.Folder,
		ExpectedInputRevision: request.ExpectedInputRevision, Disposition: request.Disposition,
		TargetVideoBitRateKbps: request.TargetVideoBitRateKbps, Actor: request.Actor,
		Reason: strings.TrimSpace(request.Reason), Basis: append([]string(nil), request.Basis...),
	})
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(payload)
	return hex.EncodeToString(digest[:]), nil
}
