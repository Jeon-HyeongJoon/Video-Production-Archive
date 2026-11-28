package workerexecutor

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	osexec "os/exec"
	"path"
	"sort"
	"strings"
	"time"

	"videoarchive/internal/adapter/archivebundle"
	"videoarchive/internal/adapter/archivecatalog"
	"videoarchive/internal/adapter/ffmpeg"
	"videoarchive/internal/adapter/ffprobe"
	"videoarchive/internal/adapter/organizedmedia"
	"videoarchive/internal/adapter/subtitlefile"
	"videoarchive/internal/adapter/transcripttext"
	"videoarchive/internal/adapter/whispercpp"
	"videoarchive/internal/adapter/workerconfig"
	"videoarchive/internal/application/workerclient"
	"videoarchive/internal/core/archive"
	"videoarchive/internal/core/execution"
	"videoarchive/internal/core/qc"
	"videoarchive/internal/core/subtitle"
	"videoarchive/internal/core/vocabulary"
	"videoarchive/internal/core/workflow"
)

var (
	ErrInvalidRegistry    = errors.New("production MediaOperation registry is invalid")
	ErrDuplicateOperation = errors.New("production MediaOperation has more than one Adapter")
)

type Handler interface {
	Operation() execution.Operation
	Execute(context.Context, execution.StepExecutionSpec, *workerconfig.StorageRoots) ([]execution.StepOutput, []string, error)
}

type detailedHandler interface {
	Handler
	ExecuteDetailed(context.Context, execution.StepExecutionSpec, *workerconfig.StorageRoots) ([]execution.StepOutput, []string, []execution.InspectedMedia, error)
}

// MediaOperationPort is the protocol-independent execution boundary shared by
// direct CLI and managed Runner Adapters.
type MediaOperationPort interface {
	ExecuteOperation(context.Context, execution.StepExecutionSpec, uint64) workerclient.ExecutionResult
}

type Registry struct {
	roots    *workerconfig.StorageRoots
	handlers map[execution.Operation]Handler
}

type executionAttemptContextKey struct{}

var _ workerclient.StepExecutor = (*Registry)(nil)
var _ MediaOperationPort = (*Registry)(nil)

func New(roots *workerconfig.StorageRoots, handlers ...Handler) (*Registry, error) {
	if roots == nil || len(handlers) == 0 {
		return nil, ErrInvalidRegistry
	}
	registry := &Registry{roots: roots, handlers: make(map[execution.Operation]Handler, len(handlers))}
	for _, handler := range handlers {
		if handler == nil || !handler.Operation().Valid() {
			return nil, ErrInvalidRegistry
		}
		if _, exists := registry.handlers[handler.Operation()]; exists {
			return nil, ErrDuplicateOperation
		}
		registry.handlers[handler.Operation()] = handler
	}
	return registry, nil
}

func (registry *Registry) Execute(ctx context.Context, assignment workerclient.Assignment) workerclient.ExecutionResult {
	spec := assignment.ExecutionSpec
	if spec.JobID != assignment.JobID || spec.StepID != assignment.StepID {
		return inputFailure("INVALID_STEP_EXECUTION_SPEC")
	}
	return registry.ExecuteOperation(ctx, spec, assignment.FencingToken)
}

func (registry *Registry) ExecuteOperation(ctx context.Context, spec execution.StepExecutionSpec, executionToken uint64) workerclient.ExecutionResult {
	if spec.Validate() != nil || executionToken == 0 {
		return inputFailure("INVALID_STEP_EXECUTION_SPEC")
	}
	handler, exists := registry.handlers[spec.Operation]
	if !exists {
		return inputFailure("UNSUPPORTED_STEP_OPERATION")
	}
	reportPhase := func(status execution.ProgressStatus) {
		_ = execution.ReportProgress(ctx, execution.ProgressUpdate{Operation: spec.Operation, Status: status})
	}
	reportPhase(execution.ProgressCheckingInputs)
	for index, input := range spec.Inputs {
		root, registered := registry.roots.Root(input.StorageID)
		if !registered {
			return inputFailure("UNREGISTERED_STORAGE")
		}
		size, checksum, err := root.FileSHA256(input.RelativePath)
		if err != nil {
			if !root.Accessible() {
				failure, _ := storageFailure(archive.ErrStorageUnavailable, input.StorageID)
				return failure
			}
			code := "INPUT_CHECKSUM_UNAVAILABLE"
			if errors.Is(err, fs.ErrNotExist) {
				code = "INPUT_FILE_MISSING"
			}
			if errors.Is(err, fs.ErrPermission) {
				code = "INPUT_FILE_ACCESS_DENIED"
			}
			failure := inputFailure(code)
			failure.ErrorSummary = fmt.Sprintf("Input %d of %d could not be verified on its accessible registered Storage (%s)", index+1, len(spec.Inputs), code)
			return failure
		}
		if size <= 0 || checksum != input.Checksum {
			return inputFailure("INPUT_CHECKSUM_MISMATCH")
		}
	}
	for _, output := range spec.Outputs {
		if _, registered := registry.roots.Root(output.StorageID); !registered {
			return inputFailure("UNREGISTERED_STORAGE")
		}
	}
	if spec.Operation == execution.OperationVerifyArchiveCatalog {
		archiveRoot, ok := registry.roots.Root(spec.Parameters.ArchiveStorageID)
		if !ok {
			return inputFailure("UNREGISTERED_STORAGE")
		}
		if archiveRoot.Overlaps(registry.roots.MustRoot(spec.Outputs[0].StorageID)) {
			return inputFailure("VERIFICATION_REPORT_STORAGE_OVERLAPS_ARCHIVE")
		}
	}
	var outputs []execution.StepOutput
	var verificationReferences []string
	var inspectedMedia []execution.InspectedMedia
	var err error
	attemptContext := context.WithValue(ctx, executionAttemptContextKey{}, executionToken)
	attemptContext = execution.WithProcessContext(attemptContext, execution.ProcessContext{
		JobID: spec.JobID, StepID: spec.StepID, Operation: spec.Operation, FencingToken: executionToken,
	})
	releaseOutputLocks, lockErr := registry.acquireOutputLocks(attemptContext, spec)
	if lockErr != nil {
		if ctx.Err() != nil {
			return workerclient.ExecutionResult{
				ErrorClass: "STEP_EXECUTION_CANCELLED", LogReference: "media://output-lock-cancelled",
				Cancellation: &workerclient.CancellationExecutionResult{
					ProcessStopped: true, CleanupConfirmed: true, LogReference: "media://output-lock-cancelled",
				},
			}
		}
		if failure, classified := storageFailure(lockErr, operationStorageID(spec)); classified {
			return failure
		}
		return workerclient.ExecutionResult{
			FailureClass: workflow.FailureTransient, ErrorClass: "OUTPUT_LOCK_UNAVAILABLE",
			CauseCode: "OUTPUT_LOCK_UNAVAILABLE", ErrorSummary: "The media output lock could not be acquired",
			LogReference: "media://output-lock-failed",
		}
	}
	defer releaseOutputLocks()
	reportPhase(execution.ProgressExecuting)
	if detailed, ok := handler.(detailedHandler); ok {
		outputs, verificationReferences, inspectedMedia, err = detailed.ExecuteDetailed(attemptContext, spec, registry.roots)
	} else {
		outputs, verificationReferences, err = handler.Execute(attemptContext, spec, registry.roots)
	}
	if err != nil {
		if ctx.Err() != nil {
			cleanupConfirmed, externalEffects := registry.cleanupCancelledOutputs(spec, executionToken)
			return workerclient.ExecutionResult{
				ErrorClass: "STEP_EXECUTION_CANCELLED", LogReference: "worker://operation-cancelled",
				Cancellation: &workerclient.CancellationExecutionResult{
					ProcessStopped: true, CleanupConfirmed: cleanupConfirmed,
					ExternalEffectReferences: externalEffects, LogReference: "worker://operation-cancelled",
				},
			}
		}
		if errors.Is(err, errPublicationConflict) || errors.Is(err, ffmpeg.ErrSequenceOutputConflict) {
			return workerclient.ExecutionResult{FailureClass: workflow.FailureInput, ErrorClass: "PUBLICATION_EVIDENCE_CONFLICT", CauseCode: "PUBLICATION_EVIDENCE_CONFLICT", ErrorSummary: "Existing published or staged bytes could not be matched to the verified receipt", LogReference: "worker://publication-conflict"}
		}
		if errors.Is(err, errSourceChecksumMismatch) {
			return inputFailure("INPUT_CHECKSUM_MISMATCH")
		}
		if failure, classified := storageFailure(err, operationStorageID(spec)); classified {
			return failure
		}
		return operationFailureResult(spec, err)
	}
	reportPhase(execution.ProgressCheckingOutputs)
	validationWorkerID := "registry-validation"
	if len(inspectedMedia) > 0 {
		validationWorkerID = inspectedMedia[0].Observation.ObservedBy
	}
	if _, err := execution.NewStepOutputRecordWithInspections(
		spec, executionToken, validationWorkerID, time.Now().UTC(), outputs, verificationReferences, inspectedMedia,
	); err != nil {
		return inputFailure("INVALID_ADAPTER_OUTPUT")
	}
	return workerclient.ExecutionResult{
		Success: true, Outputs: outputs, VerificationReferences: verificationReferences, InspectedMedia: inspectedMedia,
		LogReference: "worker://operation-completed",
	}
}

// ExecuteDirect is the protocol-independent MediaOperation entry point used by
// the standalone CLI. Managed runners call Execute with their lease token; both
// paths reach the same output locking and Adapter registry.
func (registry *Registry) ExecuteDirect(ctx context.Context, spec execution.StepExecutionSpec, executionToken uint64) workerclient.ExecutionResult {
	return registry.ExecuteOperation(ctx, spec, executionToken)
}

func (registry *Registry) acquireOutputLocks(ctx context.Context, spec execution.StepExecutionSpec) (func(), error) {
	type target struct {
		key       string
		storageID string
		lockPath  string
	}
	unique := make(map[string]target, len(spec.Outputs))
	for _, output := range spec.Outputs {
		key := output.StorageID + "\x00" + output.RelativePath
		digest := sha256.Sum256([]byte(key))
		unique[key] = target{
			key: key, storageID: output.StorageID,
			lockPath: path.Join(".archive-locks", "media-operations", hex.EncodeToString(digest[:])+".lock"),
		}
	}
	targets := make([]target, 0, len(unique))
	for _, candidate := range unique {
		targets = append(targets, candidate)
	}
	sort.Slice(targets, func(i, j int) bool { return targets[i].key < targets[j].key })
	locks := make([]*archive.StorageLock, 0, len(targets))
	release := func() {
		for index := len(locks) - 1; index >= 0; index-- {
			_ = locks[index].Close()
		}
	}
	for _, candidate := range targets {
		root, registered := registry.roots.Root(candidate.storageID)
		if !registered {
			release()
			return func() {}, ErrInvalidRegistry
		}
		if err := root.MkdirAll(path.Dir(candidate.lockPath), 0o755); err != nil {
			release()
			return func() {}, err
		}
		lock, err := root.AcquireExclusiveLock(ctx, candidate.lockPath)
		if err != nil {
			release()
			return func() {}, err
		}
		locks = append(locks, lock)
	}
	return release, nil
}

func operationStorageID(spec execution.StepExecutionSpec) string {
	if len(spec.Outputs) > 0 {
		return spec.Outputs[0].StorageID
	}
	if len(spec.Inputs) > 0 {
		return spec.Inputs[0].StorageID
	}
	return ""
}

func storageFailure(err error, storageID string) (workerclient.ExecutionResult, bool) {
	if errors.Is(err, archive.ErrStorageFull) && storageID != "" {
		return workerclient.ExecutionResult{
			FailureClass: workflow.FailureResource, WaitReason: vocabulary.WaitDevice, WaitTargetStorageID: storageID,
			ErrorClass: "STORAGE_FULL", CauseCode: "STORAGE_FULL", ErrorSummary: "The target Storage has insufficient free space",
			LogReference: "worker://storage-full",
		}, true
	}
	if errors.Is(err, archive.ErrStorageUnavailable) && storageID != "" {
		return workerclient.ExecutionResult{
			FailureClass: workflow.FailureResource, WaitReason: vocabulary.WaitDevice, WaitTargetStorageID: storageID,
			ErrorClass: "STORAGE_UNAVAILABLE", CauseCode: "STORAGE_UNAVAILABLE", ErrorSummary: "The required Storage is unavailable",
			LogReference: "worker://storage-unavailable",
		}, true
	}
	return workerclient.ExecutionResult{}, false
}

func (registry *Registry) cleanupCancelledOutputs(spec execution.StepExecutionSpec, fencingToken uint64) (bool, []string) {
	cleanupConfirmed := true
	externalEffects := make([]string, 0)
	for _, output := range spec.Outputs {
		root, registered := registry.roots.Root(output.StorageID)
		if !registered {
			cleanupConfirmed = false
			continue
		}
		partial := temporaryOutputPathForToken(output.RelativePath, fencingToken)
		if exists, err := root.Exists(partial); err != nil {
			cleanupConfirmed = false
		} else if exists {
			if spec.Operation == execution.OperationRenderRecording || spec.Operation == execution.OperationRenderSourceSequence {
				// Each renderer already removed the files it started. Other
				// targets in the batch can still hold prior publication evidence.
				cleanupConfirmed = false
			} else if root.RemoveAll(partial) != nil {
				cleanupConfirmed = false
			}
		}
		if exists, err := root.Exists(output.RelativePath); err != nil {
			cleanupConfirmed = false
		} else if exists {
			externalEffects = append(externalEffects, output.StorageID+":"+output.RelativePath)
			cleanupConfirmed = false
		}
	}
	return cleanupConfirmed, externalEffects
}

func temporaryOutputPath(ctx context.Context, published string) string {
	fencingToken, _ := ctx.Value(executionAttemptContextKey{}).(uint64)
	return temporaryOutputPathForToken(published, fencingToken)
}

func temporaryOutputPathForToken(published string, fencingToken uint64) string {
	if fencingToken == 0 {
		return published + ".partial"
	}
	return fmt.Sprintf("%s.partial.f%d", published, fencingToken)
}

func inputFailure(errorClass string) workerclient.ExecutionResult {
	return workerclient.ExecutionResult{
		FailureClass: workflow.FailureInput, ErrorClass: errorClass, CauseCode: errorClass,
		ErrorSummary: "The Worker rejected the typed execution input", LogReference: "worker://input-rejected",
	}
}

func operationFailureResult(spec execution.StepExecutionSpec, err error) workerclient.ExecutionResult {
	causeCode, summary, exitCode := operationFailureDetails(spec.Operation, err)
	var processFailure *execution.ProcessFailure
	var processLog *execution.ProcessLogArtifact
	logReference := "worker://operation-failed"
	if errors.As(err, &processFailure) && processFailure.Artifact.Validate() == nil {
		artifact := processFailure.Artifact
		processLog = &artifact
		logReference = artifact.Reference
	}
	class, errorClass := workflow.FailureTransient, "STEP_EXECUTION_FAILED"
	if errors.Is(err, subtitle.ErrNoTimedCues) {
		class, errorClass = workflow.FailureInput, "SUBTITLE_TIMING_REVIEW_REQUIRED"
	}
	var failedQC *qc.Failure
	if errors.As(err, &failedQC) {
		if processLog == nil {
			logReference = "worker://qc-check-failed"
		}
		return workerclient.ExecutionResult{FailureClass: workflow.FailureInput, ErrorClass: "QC_CHECK_FAILED", CauseCode: "QC_CHECK_FAILED", ErrorSummary: failedQC.Error(), QCFailure: failedQC, LogReference: logReference, ProcessLog: processLog, ProcessExitCode: exitCode}
	}
	var decode *ffmpeg.DecodeFailure
	if errors.As(err, &decode) {
		class, errorClass = workflow.FailureInput, "SOURCE_DECODE_FAILED"
		causeCode, summary = errorClass, decode.Error()
		// Archive Intake asset IDs are opaque. Keep arbitrary legacy identifiers
		// out of summaries while preserving the index into their saved spec.
		var assetID string
		i := int(decode.InputIndex) - 1
		if timeline := spec.Parameters.SourceTimeline; timeline != nil && i >= 0 && i < len(timeline.Clips) {
			assetID = timeline.Clips[i].OriginalAssetID
		} else if i >= 0 && i < len(spec.Inputs) {
			assetID = spec.Inputs[i].OriginalAssetID
		}
		if len(assetID) == len("ASSET-")+24 && strings.HasPrefix(assetID, "ASSET-") {
			if _, err := hex.DecodeString(assetID[len("ASSET-"):]); err == nil {
				summary += " · " + assetID
			}
		}
	}
	return workerclient.ExecutionResult{
		FailureClass: class, ErrorClass: errorClass,
		CauseCode: causeCode, ErrorSummary: summary, ProcessExitCode: exitCode,
		LogReference: logReference, ProcessLog: processLog,
	}
}

func operationFailureDetails(operation execution.Operation, err error) (string, string, *int) {
	code := string(operation) + "_FAILED"
	summary := map[execution.Operation]string{
		execution.OperationInspectMedia:                "Media inspection operation failed",
		execution.OperationRenderRecording:             "Recording render operation failed",
		execution.OperationRenderSourceSequence:        "Source sequence render operation failed",
		execution.OperationQCRendition:                 "Rendition quality verification failed",
		execution.OperationOrganizeMedia:               "Archive media organization operation failed",
		execution.OperationExtractSpeechAudio:          "Speech audio extraction operation failed",
		execution.OperationTranscribeAudio:             "Speech transcription operation failed",
		execution.OperationWriteSubtitle:               "Subtitle publication operation failed",
		execution.OperationWriteTranscriptText:         "Transcript text publication operation failed",
		execution.OperationReviseArchivePackage:        "Archive package revision operation failed",
		execution.OperationWriteArchiveCatalog:         "Archive Catalog publication operation failed",
		execution.OperationVerifyArchiveCatalog:        "Archive Catalog verification operation failed",
		execution.OperationRebuildArchiveCatalog:       "Archive Catalog rebuild operation failed",
		execution.OperationReconcileArchivePublication: "Archive publication recovery operation failed",
	}[operation]
	if summary == "" {
		code = "MEDIA_OPERATION_FAILED"
		summary = "Media operation failed"
	}
	var exitError *osexec.ExitError
	if errors.Is(err, ffmpeg.ErrQCDecodeExecution) {
		var exitCode *int
		if errors.As(err, &exitError) {
			code := exitError.ExitCode()
			exitCode = &code
		}
		return "QC_DECODE_EXECUTION_FAILED", "FFmpeg could not complete the full video and audio decode", exitCode
	}
	if errors.As(err, &exitError) {
		exitCode := exitError.ExitCode()
		if operation == execution.OperationQCRendition && errors.Is(err, ffprobe.ErrProbeFailed) {
			return "FFPROBE_EXECUTION_FAILED", "FFprobe could not read the QC target stream headers", &exitCode
		}
		if operation == execution.OperationTranscribeAudio {
			var openFailure *whispercpp.OutputOpenFailure
			if errors.As(err, &openFailure) {
				cause := "WHISPER_OUTPUT_OPEN_FAILED"
				if openFailure.WindowsPathUnits >= 260 {
					cause = execution.WhisperLongOutputOpenFailed
				}
				return cause, openFailure.Error(), &exitCode
			}
			if errors.Is(err, whispercpp.ErrInvalidModel) {
				return "WHISPER_MODEL_INVALID", "Whisper rejected the configured model file signature", &exitCode
			}
		}
		return "PROCESS_EXIT_NONZERO", summary, &exitCode
	}
	if causeCode, causeSummary, classified := typedFailureCause(err); classified {
		return causeCode, causeSummary, nil
	}
	return code, summary, nil
}

func typedFailureCause(err error) (string, string, bool) {
	var conflict *archivebundle.SourceMetadataConflict
	if errors.As(err, &conflict) {
		return "ARCHIVE_SOURCE_METADATA_MISMATCH", conflict.Error(), true
	}
	type classification struct {
		target  error
		code    string
		summary string
	}
	classifications := []classification{
		{archivebundle.ErrStoredFileMismatch, "ARCHIVE_PACKAGE_FILE_MISMATCH", "Published archive file size or SHA-256 differs from the stored revision"},
		{archivebundle.ErrPackageExists, "ARCHIVE_PACKAGE_ALREADY_EXISTS", "The Archive Package already exists"},
		{archivebundle.ErrLayoutPathMismatch, "PACKAGE_LAYOUT_PATH_MISMATCH", "The saved metadata path differs from the archive package layout"},
		{archivebundle.ErrPackageState, "ARCHIVE_PACKAGE_STATE_INVALID", "The Archive Package state does not permit this operation"},
		{archivebundle.ErrInvalidRequest, "ARCHIVE_PACKAGE_REQUEST_INVALID", "The Archive Package request failed validation"},
		{archivecatalog.ErrCatalogReconciliation, "ARCHIVE_CATALOG_RECONCILIATION_FAILED", "Archive Catalog reconciliation failed"},
		{archivecatalog.ErrCatalogReviewStale, "ARCHIVE_CATALOG_REVIEW_STALE", "The destination or reviewed catalog changed; verify the current destination before retrying"},
		{archivecatalog.ErrInvalidRequest, "ARCHIVE_CATALOG_REQUEST_INVALID", "The Archive Catalog request failed validation"},
		{archivecatalog.ErrPublishFailed, "ARCHIVE_CATALOG_PUBLISH_FAILED", "Archive Catalog publication failed"},
		{organizedmedia.ErrInvalidRequest, "ORGANIZED_MEDIA_REQUEST_INVALID", "The organized media request failed validation"},
		{organizedmedia.ErrPublishFailed, "ORGANIZED_MEDIA_PUBLISH_FAILED", "Organized media publication failed"},
		{ffmpeg.ErrInvalidRequest, "FFMPEG_REQUEST_INVALID", "The FFmpeg request failed validation"},
		{ffmpeg.ErrRenderFailed, "FFMPEG_RENDER_FAILED", "FFmpeg rendering failed"},
		{ffmpeg.ErrAudioExtractionFailed, "FFMPEG_AUDIO_EXTRACTION_FAILED", "FFmpeg audio extraction failed"},
		{ffprobe.ErrInvalidRequest, "FFPROBE_REQUEST_INVALID", "The FFprobe request failed validation"},
		{ffprobe.ErrProbeFailed, "FFPROBE_EXECUTION_FAILED", "FFprobe execution failed"},
		{ffprobe.ErrInvalidOutput, "FFPROBE_OUTPUT_INVALID", "FFprobe returned invalid structured output"},
		{whispercpp.ErrChunkPlan, "WHISPER_CHUNK_PLAN_FAILED", "Speech audio could not be read or divided into chunks"},
		{whispercpp.ErrOutputRead, "WHISPER_OUTPUT_UNAVAILABLE", "The transcription process produced no readable result"},
		{whispercpp.ErrOutputInvalid, "WHISPER_OUTPUT_INVALID", "The transcription result failed validation"},
		{whispercpp.ErrPublish, "TRANSCRIPT_PUBLISH_FAILED", "The validated transcript could not be published"},
		{whispercpp.ErrInvalidRequest, "WHISPER_REQUEST_INVALID", "The speech transcription request failed validation"},
		{whispercpp.ErrTranscriptionFailed, "WHISPER_TRANSCRIPTION_FAILED", "Speech transcription failed"},
		{subtitle.ErrNoTimedCues, "SUBTITLE_TIMING_REVIEW_REQUIRED", "Review point timestamps in the saved transcript before publishing subtitles"},
		{subtitlefile.ErrInvalidRequest, "SUBTITLE_REQUEST_INVALID", "The subtitle request failed validation"},
		{subtitlefile.ErrPublishFailed, "SUBTITLE_PUBLISH_FAILED", "Subtitle publication failed"},
		{transcripttext.ErrInvalidRequest, "TRANSCRIPT_TEXT_REQUEST_INVALID", "The transcript text request failed validation"},
		{transcripttext.ErrPublishFailed, "TRANSCRIPT_TEXT_PUBLISH_FAILED", "Transcript text publication failed"},
	}
	for _, candidate := range classifications {
		if errors.Is(err, candidate.target) {
			return candidate.code, candidate.summary, true
		}
	}
	return "", "", false
}
