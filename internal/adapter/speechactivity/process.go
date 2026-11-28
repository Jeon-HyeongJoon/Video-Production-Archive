package speechactivity

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"math"
	"os"
	"os/exec"
	"strconv"

	"videoarchive/internal/core/mediaanalysis"
)

//go:embed detector.py
var detector string

// The children share an OS pipe. Both are direct children of the worker, so
// cancellation can kill a stalled decoder or interpreter independently on Windows.
func measure(ctx context.Context, cfg Config, input string, index, channels int, duration int64) *mediaanalysis.SpeechAssessment {
	run, cancel := context.WithCancel(ctx)
	defer cancel()
	reader, writer, err := os.Pipe()
	if err != nil {
		return review(index, "AUDIO_PIPE_UNAVAILABLE")
	}
	defer reader.Close()
	defer writer.Close()
	ffmpeg := exec.CommandContext(run, cfg.FFmpeg, "-nostdin", "-hide_banner", "-loglevel", "error",
		"-xerror", "-err_detect", "explode", "-protocol_whitelist", "file,pipe",
		"-i", input, "-map", "0:"+strconv.Itoa(index), "-vn", "-sn", "-dn",
		"-af", "aresample=async=1:first_pts=0", "-ar", "16000", "-ac", strconv.Itoa(channels),
		"-threads", "1", "-c:a", "pcm_f32le", "-f", "f32le", "pipe:1")
	ffmpeg.Stdout = writer
	python := exec.CommandContext(run, cfg.Python, "-I", "-c", detector, cfg.Model, modelSHA256, strconv.Itoa(channels), strconv.Itoa(maxRanges))
	var out boundedResult
	python.Stdin, python.Stdout = reader, &out
	if err := python.Start(); err != nil {
		return review(index, "PYTHON_RUNTIME_UNAVAILABLE")
	}
	reader.Close()
	if err := ffmpeg.Start(); err != nil {
		writer.Close()
		cancel()
		_ = python.Wait()
		return review(index, "FFMPEG_UNAVAILABLE")
	}
	writer.Close()
	inferErr := python.Wait()
	if inferErr != nil {
		cancel()
	}
	decodeErr := ffmpeg.Wait()
	var exit *exec.ExitError
	if errors.As(inferErr, &exit) {
		switch exit.ExitCode() {
		case 10:
			return review(index, "PYTHON_RUNTIME_UNAVAILABLE")
		case 11:
			return review(index, "MODEL_UNAVAILABLE_OR_MISMATCH")
		}
	}
	if decodeErr != nil || inferErr != nil {
		return review(index, "AUDIO_ANALYSIS_FAILED")
	}
	if out.overflow {
		return review(index, "INVALID_DETECTOR_EVIDENCE")
	}
	return assess(out.buffer.Bytes(), index, duration)
}

type boundedResult struct {
	buffer   bytes.Buffer
	overflow bool
}

func (b *boundedResult) Write(p []byte) (int, error) {
	const limit = 32 * 1024
	n := min(len(p), limit-b.buffer.Len())
	b.overflow = b.overflow || n < len(p)
	_, _ = b.buffer.Write(p[:n])
	return len(p), nil
}

type evidence struct {
	Digest        string    `json:"model_sha256"`
	Frames        int64     `json:"frames"`
	Windows       int       `json:"windows"`
	Speech        int64     `json:"speech"`
	Music         int64     `json:"music"`
	Crowd         int64     `json:"crowd"`
	Silence       int64     `json:"silence"`
	Uncertain     int64     `json:"uncertain"`
	First         int64     `json:"first_speech"`
	Ranges        [][]int64 `json:"ranges"`
	RangeOverflow *bool     `json:"range_overflow"`
}

const windowFrames = 15600

func (e evidence) valid() bool {
	if e.Digest != modelSHA256 || e.Frames <= 0 || e.Frames > math.MaxInt64/4 ||
		int64(e.Windows) != 1+(e.Frames-1)/windowFrames || e.RangeOverflow == nil ||
		e.Ranges == nil || len(e.Ranges) > maxRanges {
		return false
	}
	for _, count := range []int64{e.Speech, e.Music, e.Crowd, e.Silence, e.Uncertain} {
		if count < 0 || count > e.Frames {
			return false
		}
	}
	if e.Speech == 0 && e.Music+e.Crowd+e.Silence+e.Uncertain < e.Frames {
		return false
	}
	if e.Speech == 0 {
		return e.First == -1 && len(e.Ranges) == 0 && !*e.RangeOverflow
	}
	if e.First < 0 || e.First%windowFrames != 0 || e.First >= e.Frames || e.Speech > e.Frames-e.First {
		return false
	}
	if *e.RangeOverflow {
		return len(e.Ranges) == 0 && e.Windows >= 2*maxRanges+1
	}
	var total, previousEnd int64
	for i, pair := range e.Ranges {
		if len(pair) != 2 {
			return false
		}
		start, end := pair[0], pair[1]
		if start < 0 || start%windowFrames != 0 || end <= start || end > e.Frames ||
			end != e.Frames && end%windowFrames != 0 || i == 0 && start != e.First || i > 0 && start <= previousEnd {
			return false
		}
		total += end - start
		previousEnd = end
	}
	return total == e.Speech
}

// Millisecond conversion rounds the last (possibly fractional) millisecond up.
func millis(frames int64) int64 { return (frames + 15) / 16 }

func assess(raw []byte, index int, duration int64) *mediaanalysis.SpeechAssessment {
	e := evidence{Speech: -1, Music: -1, Crowd: -1, Silence: -1, Uncertain: -1, First: -2}
	if err := json.Unmarshal(raw, &e); err != nil || !e.valid() {
		return review(index, "INVALID_DETECTOR_EVIDENCE")
	}
	a := review(index, "UNCERTAIN_AUDIO")
	a.ModelSHA256, a.Windows = e.Digest, e.Windows
	a.AnalyzedMillis, a.SpeechMillis = millis(e.Frames), millis(e.Speech)
	a.MusicMillis, a.CrowdMillis = millis(e.Music), millis(e.Crowd)
	if e.First >= 0 {
		first := millis(e.First)
		a.FirstSpeechMillis = &first
	}
	// A clean decoder exit alone cannot prove complete coverage (for example a
	// shorter or truncated audio track in a longer video container).
	tolerance := min(int64(50), duration/100)
	difference := duration - a.AnalyzedMillis
	switch {
	case *e.RangeOverflow:
		a.Reason = "SPEECH_RANGE_LIMIT"
	case difference > tolerance || difference < -tolerance:
		a.Reason = "INCOMPLETE_AUDIO"
	case e.Speech > 0:
		a.Decision, a.Reason = mediaanalysis.SpeechTranscribe, "SPEECH_DETECTED"
		for _, pair := range e.Ranges {
			a.SpeechRanges = append(a.SpeechRanges, mediaanalysis.SpeechRange{StartMillis: millis(pair[0]), EndMillis: millis(pair[1])})
		}
	case e.Uncertain == 0:
		a.Decision = mediaanalysis.SpeechSkip
		switch {
		case e.Music > 0 && e.Crowd > 0:
			a.Reason = "MUSIC_AND_CROWD"
		case e.Music > 0:
			a.Reason = "MUSIC_OR_SINGING"
		case e.Crowd > 0:
			a.Reason = "CROWD_OR_APPLAUSE"
		default:
			a.Reason = "SILENCE"
		}
	}
	return a
}
