package ffmpeg

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"videoarchive/internal/core/archive"
	"videoarchive/internal/core/execution"
	"videoarchive/internal/core/organization"
	"videoarchive/internal/core/rendering"
	"videoarchive/internal/core/vocabulary"
)

type SequenceRequest struct {
	RenditionID           string
	MarkerArtifactID      string
	Timeline              organization.SourceTimeline
	ResolvedInputPaths    map[string]string
	AudioStreamIndexes    map[string]int
	HasAudio              bool
	TemporaryOutputPath   string
	PublishedOutputPath   string
	ArtifactPath          string
	TemporaryArtifactPath string
	OutputRoot            *archive.StorageRoot
	TemporaryMarkerPath   string
	PublishedMarkerPath   string
	Profile               rendering.Profile
}

type SequenceResult struct {
	Rendition      rendering.Rendition
	MarkerArtifact archive.Artifact
}

var ErrSequenceOutputConflict = errors.New("existing sequence output differs from verified replacement")

type SequenceRenderer struct {
	executable       string
	processorVersion string
	workerID         string
	runner           execution.Runner
	verifier         execution.Verifier
	publisher        execution.Publisher
	markerRoot       *archive.StorageRoot
	clock            func() time.Time
}

func NewSequenceRenderer(executable, processorVersion, workerID string, runner execution.Runner, verifier execution.Verifier, publisher execution.Publisher, markerRoot *archive.StorageRoot) (*SequenceRenderer, error) {
	if strings.TrimSpace(executable) == "" || strings.TrimSpace(processorVersion) == "" || strings.TrimSpace(workerID) == "" ||
		runner == nil || verifier == nil || publisher == nil || markerRoot == nil {
		return nil, ErrInvalidRequest
	}
	return &SequenceRenderer{
		executable: strings.TrimSpace(executable), processorVersion: strings.TrimSpace(processorVersion), workerID: strings.TrimSpace(workerID),
		runner: runner, verifier: verifier, publisher: publisher, markerRoot: markerRoot, clock: func() time.Time { return time.Now().UTC() },
	}, nil
}

func (renderer *SequenceRenderer) Render(ctx context.Context, request SequenceRequest) (_ SequenceResult, renderErr error) {
	profile, err := rendering.NewProfile(request.Profile)
	if err != nil || profile.TargetVideoBitRateKbps != 20_000 || request.Timeline.Validate() != nil {
		return SequenceResult{}, ErrInvalidRequest
	}
	artifactPath, artifactPathOK := normalizeArtifactPath(request.ArtifactPath)
	temporaryMarkerPath, temporaryMarkerOK := normalizeArtifactPath(request.TemporaryMarkerPath)
	publishedMarkerPath, publishedMarkerOK := normalizeArtifactPath(request.PublishedMarkerPath)
	if strings.TrimSpace(request.RenditionID) == "" || strings.TrimSpace(request.MarkerArtifactID) == "" ||
		strings.TrimSpace(request.TemporaryOutputPath) == "" || strings.TrimSpace(request.PublishedOutputPath) == "" ||
		!artifactPathOK || !temporaryMarkerOK || !publishedMarkerOK || strings.EqualFold(temporaryMarkerPath, publishedMarkerPath) ||
		strings.EqualFold(filepath.Clean(request.TemporaryOutputPath), filepath.Clean(request.PublishedOutputPath)) ||
		filepath.Clean(filepath.Dir(request.TemporaryOutputPath)) != filepath.Clean(filepath.Dir(request.PublishedOutputPath)) ||
		path.Dir(temporaryMarkerPath) != path.Dir(publishedMarkerPath) {
		return SequenceResult{}, ErrInvalidRequest
	}
	if request.OutputRoot != nil {
		temporaryArtifactPath, temporaryOK := normalizeArtifactPath(request.TemporaryArtifactPath)
		temporaryResolved, temporaryErr := request.OutputRoot.ExternalProcessPath(temporaryArtifactPath)
		publishedResolved, publishedErr := request.OutputRoot.ExternalProcessPath(artifactPath)
		if !temporaryOK || temporaryArtifactPath == artifactPath || path.Dir(temporaryArtifactPath) != path.Dir(artifactPath) ||
			temporaryErr != nil || publishedErr != nil || filepath.Clean(temporaryResolved) != filepath.Clean(request.TemporaryOutputPath) ||
			filepath.Clean(publishedResolved) != filepath.Clean(request.PublishedOutputPath) {
			return SequenceResult{}, ErrInvalidRequest
		}
	}
	inputPaths := make([]string, 0, len(request.Timeline.Clips))
	rootOriginalAssetIDs := make([]string, 0, len(request.Timeline.Clips))
	for _, clip := range request.Timeline.Clips {
		inputPath := strings.TrimSpace(request.ResolvedInputPaths[clip.OriginalAssetID])
		if inputPath == "" || strings.EqualFold(filepath.Clean(request.TemporaryOutputPath), filepath.Clean(inputPath)) {
			return SequenceResult{}, ErrInvalidRequest
		}
		inputPaths = append(inputPaths, inputPath)
		rootOriginalAssetIDs = append(rootOriginalAssetIDs, clip.OriginalAssetID)
	}
	if request.OutputRoot != nil {
		if dir := path.Dir(artifactPath); dir != "." {
			if err := request.OutputRoot.MkdirAll(dir, 0o755); err != nil {
				return SequenceResult{}, err
			}
		}
	} else if err := os.MkdirAll(filepath.Dir(request.PublishedOutputPath), 0o755); err != nil {
		return SequenceResult{}, err
	}
	// Reuse this attempt's marker temporary path for the muxer's chapter input.
	// The final sidecar is staged here after the encoder has closed its input.
	defer func() {
		if renderErr != nil {
			renderErr = errors.Join(renderErr, removeTemporaryFile(renderer.markerRoot, temporaryMarkerPath, ""))
		}
	}()
	if dir := path.Dir(temporaryMarkerPath); dir != "." {
		if err := renderer.markerRoot.MkdirAll(dir, 0o755); err != nil {
			return SequenceResult{}, err
		}
	}
	if err := renderer.markerRoot.WriteFile(temporaryMarkerPath, chapterMetadata(request.Timeline), 0600); err != nil {
		return SequenceResult{}, err
	}
	chapterPath, err := renderer.markerRoot.ExternalProcessPath(temporaryMarkerPath)
	if err != nil {
		return SequenceResult{}, err
	}
	defer func() {
		if renderErr != nil {
			renderErr = errors.Join(renderErr, removeTemporaryFile(request.OutputRoot, request.TemporaryArtifactPath, request.TemporaryOutputPath))
		}
	}()
	if err := renderer.encodeSequence(ctx, request, profile, inputPaths, chapterPath, temporaryMarkerPath); err != nil {
		return SequenceResult{}, errors.Join(ErrRenderFailed, err)
	}
	if err := renderer.verifier.Verify(request.TemporaryOutputPath); err != nil {
		return SequenceResult{}, errors.Join(ErrRenderFailed, err)
	}
	markerPayload, err := json.Marshal(struct {
		SchemaVersion uint32                      `json:"schema_version"`
		Timeline      organization.SourceTimeline `json:"timeline"`
	}{SchemaVersion: 1, Timeline: request.Timeline})
	if err != nil {
		return SequenceResult{}, errors.Join(ErrRenderFailed, err)
	}
	if err := renderer.markerRoot.WriteFile(temporaryMarkerPath, markerPayload, 0o600); err != nil {
		return SequenceResult{}, errors.Join(ErrRenderFailed, err)
	}
	readBack, err := renderer.markerRoot.ReadFile(temporaryMarkerPath)
	if err != nil || string(readBack) != string(markerPayload) {
		return SequenceResult{}, errors.Join(ErrRenderFailed, err)
	}
	// Preflight both published names under the Worker's output locks before
	// publishing a missing member of the pair.
	markerExists, err := matchingSequenceFileExists(renderer.markerRoot, publishedMarkerPath, temporaryMarkerPath)
	if err != nil {
		return SequenceResult{}, errors.Join(ErrRenderFailed, err)
	}
	currentVideo, stagedVideo := artifactPath, request.TemporaryArtifactPath
	if request.OutputRoot == nil {
		currentVideo, stagedVideo = request.PublishedOutputPath, request.TemporaryOutputPath
	}
	videoExists, err := matchingSequenceFileExists(request.OutputRoot, currentVideo, stagedVideo)
	if err != nil {
		return SequenceResult{}, errors.Join(ErrRenderFailed, err)
	}
	if err := ctx.Err(); err != nil {
		return SequenceResult{}, err
	}
	if videoExists {
		err = removeTemporaryFile(request.OutputRoot, request.TemporaryArtifactPath, request.TemporaryOutputPath)
	} else {
		err = renderer.publisher.Publish(request.TemporaryOutputPath, request.PublishedOutputPath)
	}
	if err != nil {
		return SequenceResult{}, errors.Join(ErrRenderFailed, err)
	}
	if markerExists {
		err = renderer.markerRoot.Remove(temporaryMarkerPath)
	} else {
		err = renderer.markerRoot.Rename(temporaryMarkerPath, publishedMarkerPath)
	}
	if err != nil {
		return SequenceResult{}, errors.Join(ErrRenderFailed, err)
	}

	var videoSize int64
	var videoChecksum string
	if request.OutputRoot != nil {
		videoSize, videoChecksum, err = request.OutputRoot.FileSHA256(artifactPath)
	} else {
		videoSize, videoChecksum, err = hashFile(request.PublishedOutputPath)
	}
	if err != nil || videoSize <= 0 {
		return SequenceResult{}, errors.Join(ErrRenderFailed, err)
	}
	markerDigest := sha256.Sum256(markerPayload)
	sort.Strings(rootOriginalAssetIDs)
	createdAt := renderer.clock()
	provenance := archive.Provenance{
		RootOriginalAssetIDs: rootOriginalAssetIDs, InputTimelineID: request.Timeline.ID, InputArtifactIDs: []string{},
		ProcessingKind: vocabulary.ProcessingRender, ProcessorVersion: renderer.processorVersion,
		ProfileVersion: profile.Reference(), CreatedBy: renderer.workerID, CreatedAt: createdAt,
	}
	videoArtifact := archive.Artifact{
		ID: strings.TrimSpace(request.RenditionID), Path: artifactPath, Size: videoSize, Checksum: videoChecksum, Origin: provenance,
	}
	rendition, err := rendering.NewRendition(videoArtifact, profile)
	if err != nil {
		return SequenceResult{}, err
	}
	markerArtifact := archive.Artifact{
		ID: strings.TrimSpace(request.MarkerArtifactID), Path: publishedMarkerPath, Size: int64(len(markerPayload)),
		Checksum: hex.EncodeToString(markerDigest[:]), Origin: provenance,
	}
	if err := markerArtifact.ValidateDerived(); err != nil {
		return SequenceResult{}, err
	}
	return SequenceResult{Rendition: rendition, MarkerArtifact: markerArtifact}, nil
}

func matchingSequenceFileExists(root *archive.StorageRoot, published, staged string) (bool, error) {
	stat := os.Lstat
	hash := hashFile
	if root != nil {
		stat = root.Stat
		hash = root.FileSHA256
	}
	info, err := stat(published)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() {
		return false, ErrSequenceOutputConflict
	}
	size, sum, err := hash(published)
	if err != nil {
		return false, err
	}
	newSize, newSum, err := hash(staged)
	if err != nil {
		return false, err
	}
	if size != newSize || sum != newSum {
		return false, ErrSequenceOutputConflict
	}
	return true, nil
}

// Each clip occupies one MP4 chapter. The initial chapter names the first
// source; all subsequent chapter starts are the timeline's interior cuts.
func chapterMetadata(timeline organization.SourceTimeline) []byte {
	var metadata strings.Builder
	metadata.WriteString(";FFMETADATA1\n")
	escape := strings.NewReplacer("\\", "\\\\", "=", "\\=", ";", "\\;", "#", "\\#", "\n", "\\\n")
	var start int64
	for _, clip := range timeline.Clips {
		end := start + clip.OutMillis - clip.InMillis
		fmt.Fprintf(&metadata, "[CHAPTER]\nTIMEBASE=1/1000\nSTART=%d\nEND=%d\ntitle=%s\n", start, end, escape.Replace(clip.OriginalAssetID))
		start = end
	}
	return []byte(metadata.String())
}

func sequenceFilters(inputs []sequenceInput, clips []organization.SourceClip, hasAudio, padLast bool, profile rendering.Profile) string {
	// Place the first picture of each clip on the same millisecond clock
	// as its chapter. A/V concat alone advances by decoded packet duration,
	// including AAC padding and fractional frame rounding at each cut.
	var filters, videoInputs, audioInputs strings.Builder
	var startMillis int64
	for i, clip := range clips {
		length := clip.OutMillis - clip.InMillis
		fmt.Fprintf(&filters, "[%d:v:0]trim=start=%dms:end=%dms,settb=AVTB,setpts=PTS-STARTPTS+%d[v%d];",
			i, clip.InMillis, clip.OutMillis, startMillis*1000, i)
		fmt.Fprintf(&videoInputs, "[v%d]", i)
		if hasAudio {
			stream := "a:0"
			align := ""
			if inputs[i].audioStreamIndex != nil {
				stream = strconv.Itoa(*inputs[i].audioStreamIndex)
				align = "aresample=async=1:first_pts=0,"
			}
			fmt.Fprintf(&filters, "[%d:%s]%satrim=start=%dms:end=%dms,asetpts=PTS-STARTPTS", i, stream, align, clip.InMillis, clip.OutMillis)
			if padLast || i < len(clips)-1 {
				fmt.Fprintf(&filters, ",apad=whole_dur=%dms", length)
			}
			fmt.Fprintf(&filters, "[a%d];", i)
			fmt.Fprintf(&audioInputs, "[a%d]", i)
		}
		startMillis += length
	}
	if hasAudio {
		fmt.Fprintf(&filters, "%sconcat=n=%d:v=0:a=1[acat];", audioInputs.String(), len(clips))
	}
	fmt.Fprintf(&filters, "%sinterleave=n=%d,scale=%d:%d:force_original_aspect_ratio=decrease:force_divisible_by=2[v]", videoInputs.String(), len(clips), profile.MaxWidth, profile.MaxHeight)
	return filters.String()
}

func sequenceArguments(inputs []sequenceInput, clips []organization.SourceClip, chapterPath string, hasAudio, padLast bool, outputPath string, profile rendering.Profile) []string {
	arguments := []string{"-hide_banner", "-nostdin", "-y"}
	part := chapterPath == ""
	for _, input := range inputs {
		if part {
			arguments = append(arguments, "-threads", "2")
		}
		if input.manifest {
			arguments = append(arguments, "-f", "concat", "-safe", "0", "-protocol_whitelist", "file")
		}
		arguments = append(arguments, "-i", input.path)
	}
	if part {
		arguments = append(arguments, "-map_chapters", "-1")
	} else {
		arguments = append(arguments, "-f", "ffmetadata", "-i", chapterPath, "-map_chapters", strconv.Itoa(len(inputs)))
	}
	arguments = append(arguments, "-filter_complex", sequenceFilters(inputs, clips, hasAudio, padLast, profile), "-map", "[v]", "-fps_mode:v", "vfr", "-enc_time_base:v", "1:1000000")
	if hasAudio {
		arguments = append(arguments, "-map", "[acat]")
	} else {
		arguments = append(arguments, "-an")
	}
	bitRate := strconv.Itoa(profile.TargetVideoBitRateKbps) + "k"
	arguments = append(arguments, "-c:v", profile.VideoEncoder, "-b:v", bitRate, "-maxrate", bitRate,
		"-bufsize", strconv.Itoa(profile.TargetVideoBitRateKbps*2)+"k", "-pix_fmt", profile.PixelFormat,
		"-threads", strconv.Itoa(profile.ThreadCount), "-video_track_timescale", "1000000")
	if part {
		// Independent reorder windows can overlap when adjacent parts have
		// different frame intervals. Keep decode and presentation clocks equal.
		arguments = append(arguments, "-bf", "0")
		if hasAudio {
			arguments = append(arguments, "-c:a", "pcm_f32le", "-ar", "48000")
		}
		return append(arguments, "-f", "mov", outputPath)
	}
	if hasAudio {
		arguments = append(arguments, "-c:a", profile.AudioEncoder, "-b:a", strconv.Itoa(profile.AudioBitRateKbps)+"k")
	}
	return append(arguments, "-movflags", "+faststart+disable_chpl", "-f", profile.Container, outputPath)
}
