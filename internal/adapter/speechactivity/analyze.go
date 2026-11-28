// Package speechactivity measures audio content on the worker using a pinned
// YAMNet model. The caller resolves the immutable source for external processing.
package speechactivity

import (
	"context"
	"os/exec"
	"time"

	"videoarchive/internal/core/mediaanalysis"
)

type Config struct {
	Python string
	FFmpeg string
	Model  string
}

const (
	method      = "yamnet-tflite-cpu@v1"
	modelSHA256 = "4d8b4a53282dc83ef04e3e7dbc4fbc98082e34e44ed798e16c3a0cdd4c584faf"
	maxRanges   = 512
)

func review(index int, reason string) *mediaanalysis.SpeechAssessment {
	return &mediaanalysis.SpeechAssessment{
		Decision: mediaanalysis.SpeechReview, Reason: reason, Method: method, StreamIndex: index,
	}
}

// Analyze returns REVIEW when the evidence cannot support an automatic decision.
// Cancellation belongs to the caller and is returned as an error.
func Analyze(ctx context.Context, cfg Config, resolvedInput string, inspection mediaanalysis.MediaInspection) (*mediaanalysis.SpeechAssessment, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if inspection.DurationMillis <= 0 {
		return review(-1, "UNKNOWN_DURATION"), nil
	}
	if len(inspection.AudioStreams) == 0 {
		return &mediaanalysis.SpeechAssessment{
			Decision: mediaanalysis.SpeechSkip, Reason: "NO_AUDIO_STREAM", Method: mediaanalysis.StreamHeaders, StreamIndex: -1,
		}, nil
	}
	if cfg.Model == "" || resolvedInput == "" {
		return review(-1, "MISSING_MODEL_OR_INPUT"), nil
	}
	if _, err := exec.LookPath(cfg.Python); err != nil {
		return review(-1, "PYTHON_UNAVAILABLE"), nil
	}
	if _, err := exec.LookPath(cfg.FFmpeg); err != nil {
		return review(-1, "FFMPEG_UNAVAILABLE"), nil
	}

	// Bound even a stalled decoder when the caller has no deadline.
	budget := 2*time.Minute + time.Duration(min(inspection.DurationMillis, int64((24*time.Hour)/time.Millisecond)))*time.Millisecond
	run, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	var best *mediaanalysis.SpeechAssessment
	for _, stream := range inspection.AudioStreams {
		current := analyzeTrack(run, cfg, resolvedInput, stream, inspection.DurationMillis)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if run.Err() != nil {
			return review(stream.Index, "ANALYSIS_TIMEOUT"), nil
		}
		switch current.Reason {
		case "SPEECH_RANGE_LIMIT", "MODEL_UNAVAILABLE_OR_MISMATCH", "PYTHON_RUNTIME_UNAVAILABLE":
			return current, nil
		}
		if best == nil || preferred(current, best) {
			best = current
		}
	}
	return best, nil
}

func analyzeTrack(ctx context.Context, cfg Config, input string, stream mediaanalysis.AudioStream, duration int64) *mediaanalysis.SpeechAssessment {
	if stream.Index < 0 || stream.Channels < 1 || stream.Channels > 32 {
		return review(stream.Index, "UNSUPPORTED_AUDIO_STREAM")
	}
	mono := measure(ctx, cfg, input, stream.Index, 1, duration)
	// The transcription extractor consumes FFmpeg's mono downmix. One speech
	// passage can survive the downmix while another is cancelled by phase.
	if stream.Channels == 1 || mono.Windows == 0 ||
		mono.Reason == "INCOMPLETE_AUDIO" || mono.Reason == "SPEECH_RANGE_LIMIT" {
		return mono
	}
	separate := measure(ctx, cfg, input, stream.Index, stream.Channels, duration)
	if separate.Decision == mediaanalysis.SpeechTranscribe && !covers(mono.SpeechRanges, separate.SpeechRanges) {
		separate.Decision = mediaanalysis.SpeechReview
		separate.Reason = "SPEECH_IN_ISOLATED_CHANNEL"
		separate.SpeechRanges = nil
		return separate
	}
	if separate.Decision == mediaanalysis.SpeechReview && (mono.Decision != mediaanalysis.SpeechTranscribe || separate.Reason != "UNCERTAIN_AUDIO") {
		return separate
	}
	return mono
}

// Independent channel and downmix classifications can place a boundary one
// window apart. Require each confirmed channel passage to overlap a mono
// passage and stay within that boundary tolerance.
func covers(mono, separate []mediaanalysis.SpeechRange) bool {
	const windowMillis = 975
	i := 0
	for _, r := range separate {
		for i < len(mono) && mono[i].EndMillis <= r.StartMillis {
			i++
		}
		if i == len(mono) || mono[i].StartMillis >= r.EndMillis ||
			mono[i].StartMillis-r.StartMillis > windowMillis || r.EndMillis-mono[i].EndMillis > windowMillis {
			return false
		}
	}
	return true
}

func preferred(candidate, best *mediaanalysis.SpeechAssessment) bool {
	if candidate.Decision != best.Decision {
		return candidate.Decision == mediaanalysis.SpeechTranscribe ||
			candidate.Decision == mediaanalysis.SpeechReview && best.Decision == mediaanalysis.SpeechSkip
	}
	if candidate.SpeechMillis != best.SpeechMillis {
		return candidate.SpeechMillis > best.SpeechMillis
	}
	candidateBackground := candidate.MusicMillis + candidate.CrowdMillis
	bestBackground := best.MusicMillis + best.CrowdMillis
	if candidateBackground != bestBackground {
		if candidate.Decision == mediaanalysis.SpeechTranscribe {
			return candidateBackground < bestBackground
		}
		return candidateBackground > bestBackground
	}
	return candidate.StreamIndex < best.StreamIndex
}
