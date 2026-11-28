package ffprobe

import (
	"context"
	"os"
	"path/filepath"

	"videoarchive/internal/adapter/speechactivity"
	"videoarchive/internal/core/mediaanalysis"
)

// InspectForOrganization adds audio-content evidence to the source inspection
// used by intake. Output QC and package reconstruction only need stream headers.
func (inspector *Inspector) InspectForOrganization(ctx context.Context, request Request, ffmpeg string) (mediaanalysis.MediaInspection, error) {
	inspection, err := inspector.Inspect(ctx, request)
	if err != nil {
		return mediaanalysis.MediaInspection{}, err
	}
	if len(inspection.AudioStreams) == 0 {
		inspection.SpeechAssessment = &mediaanalysis.SpeechAssessment{
			Decision: mediaanalysis.SpeechSkip, Reason: "NO_AUDIO_STREAM", Method: mediaanalysis.StreamHeaders, StreamIndex: -1,
		}
	} else {
		if ffmpeg == "" {
			ffmpeg = os.Getenv("ARCHIVE_SPEECH_FFMPEG")
			if ffmpeg == "" {
				ffmpeg = filepath.Join(filepath.Dir(inspector.executable), "ffmpeg"+filepath.Ext(inspector.executable))
			}
		}
		cfg := speechactivity.Config{Python: os.Getenv("ARCHIVE_SPEECH_PYTHON"), Model: os.Getenv("ARCHIVE_SPEECH_MODEL"), FFmpeg: ffmpeg}
		if request.BeforeSpeechAssessment != nil {
			request.BeforeSpeechAssessment()
		}
		inspection.SpeechAssessment, err = speechactivity.Analyze(ctx, cfg, request.ResolvedInputPath, inspection)
		if err != nil {
			return mediaanalysis.MediaInspection{}, err
		}
	}
	return mediaanalysis.NewMediaInspection(inspection)
}
