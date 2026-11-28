package ffmpeg

import (
	"context"
	"errors"
	"strings"

	"videoarchive/internal/adapter/processprogress"
	"videoarchive/internal/core/execution"
	"videoarchive/internal/core/qc"
)

var ErrQCDecodeExecution = errors.New("FFmpeg full A/V decode did not complete")

// FFmpeg 6.1.1 can report invalid packets and still exit successfully.
type invalidDataWithZeroExit struct{}

func (invalidDataWithZeroExit) Error() string {
	return "FFmpeg reported invalid media data and exited with status zero"
}
func (invalidDataWithZeroExit) ExitCode() int { return 0 }

// DecodeOutput reads every mapped video and audio stream to EOF. Only a
// decoder/demuxer rejection of input data is a measured media failure.
func DecodeOutput(ctx context.Context, runner execution.StreamRunner, executable, input string) (qc.DecodeStatus, error) {
	arguments := []string{"-hide_banner", "-nostdin", "-v", "error", "-nostats", "-progress", "pipe:1", "-xerror", "-max_error_rate", "0", "-err_detect", "explode", "-threads", "4", "-i", input,
		"-map", "0:v", "-map", "0:a?", "-abort_on", "empty_output_stream", "-f", "null", "-"}
	var completed, invalidData bool
	progress := processprogress.Lines{OnLine: func(line string) {
		if line == "progress=end" {
			completed = true
		}
	}}
	diagnostic := processprogress.Lines{MaxLineBytes: 2048, OnLine: func(line string) {
		// Match process diagnostics only, without exporting paths or raw stderr.
		_, message, ok := strings.Cut(line, "] ")
		if ok && (strings.Contains(message, "[dec:") && strings.Contains(message, "Invalid data found when processing input") ||
			strings.HasSuffix(message, "decoder: Invalid data found when processing input") ||
			strings.HasPrefix(message, "Invalid NAL unit size (") || message == "Error decoding AAC frame header." ||
			strings.HasPrefix(message, "Packet corrupt (") ||
			strings.Contains(message, "corrupt input packet in stream ") || strings.Contains(message, "corrupt decoded frame")) {
			invalidData = true
		}
	}}
	err := runner.RunStreams(ctx, executable, arguments, &progress, &diagnostic)
	progress.Flush()
	diagnostic.Flush()
	if ctx.Err() != nil {
		return qc.DecodeNotRun, ctx.Err()
	}
	if err != nil {
		var exit interface{ ExitCode() int }
		if errors.As(err, &exit) && exit.ExitCode() != 0 && invalidData {
			return qc.DecodeInvalidData, err
		}
		return qc.DecodeNotRun, errors.Join(ErrQCDecodeExecution, err)
	}
	if invalidData {
		return qc.DecodeInvalidData, invalidDataWithZeroExit{}
	}
	if !completed {
		return qc.DecodeNotRun, ErrQCDecodeExecution
	}
	return qc.DecodeCompleted, nil
}
