package speechactivity

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"videoarchive/internal/core/mediaanalysis"
)

// Requirement: SPH-001
func TestOfflineSpeechAssessment(t *testing.T) {
	if os.Getenv("ARCHIVE_SPEECH_ACCEPTANCE") != "1" {
		t.Skip("set ARCHIVE_SPEECH_ACCEPTANCE=1 after deploy/speech-activity/install.py --with-acceptance-audio")
	}
	cfg := Config{os.Getenv("ARCHIVE_SPEECH_PYTHON"), os.Getenv("ARCHIVE_FFMPEG_PATH"), os.Getenv("ARCHIVE_SPEECH_MODEL")}
	if cfg.Python == "" || cfg.FFmpeg == "" || cfg.Model == "" {
		t.Fatal("set ARCHIVE_SPEECH_PYTHON, ARCHIVE_FFMPEG_PATH and ARCHIVE_SPEECH_MODEL")
	}
	dir := filepath.Dir(cfg.Model)
	speech := filepath.Join(dir, "jfk.wav")
	singing := filepath.Join(dir, "fishin.ogg")
	music := filepath.Join(dir, "nutcracker.ogg")
	clapping := filepath.Join(dir, "clapping.wav")
	fixture := func(t *testing.T, filename string, args ...string) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), filename)
		args = append([]string{"-nostdin", "-loglevel", "error"}, args...)
		args = append(args, "-ar", "16000", "-c:a", "pcm_s16le", path)
		if out, err := exec.CommandContext(t.Context(), cfg.FFmpeg, args...).CombinedOutput(); err != nil {
			t.Fatalf("prepare %s: %v: %s", filename, err, out)
		}
		return path
	}
	measure := func(t *testing.T, config Config, path string, duration int64, channels ...int) *mediaanalysis.SpeechAssessment {
		t.Helper()
		inspection := mediaanalysis.MediaInspection{DurationMillis: duration}
		for index, count := range channels {
			if count > 0 {
				inspection.AudioStreams = append(inspection.AudioStreams, mediaanalysis.AudioStream{Index: index, Channels: count})
			}
		}
		start := time.Now()
		got, err := Analyze(t.Context(), config, path, inspection)
		if err != nil || got == nil {
			t.Fatalf("Analyze(%s): %v, %v", filepath.Base(path), got, err)
		}
		t.Logf("%s in %s: %+v", filepath.Base(path), time.Since(start).Round(time.Millisecond), got)
		return got
	}
	t.Run("genuine speech and quiet microphone", func(t *testing.T) {
		quiet := fixture(t, "quiet.wav", "-i", speech, "-af", "volume=0.025")
		for _, path := range []string{speech, quiet} {
			got := measure(t, cfg, path, 11000, 1)
			if got.Decision != mediaanalysis.SpeechTranscribe || got.ModelSHA256 != modelSHA256 ||
				got.AnalyzedMillis != 11000 || got.Windows != 12 || got.SpeechMillis < 8000 ||
				len(got.SpeechRanges) == 0 || got.FirstSpeechMillis == nil || *got.FirstSpeechMillis > 975 {
				t.Fatal("expected a confirmed speech passage on track 0")
			}
		}
	})
	t.Run("audio starts after video", func(t *testing.T) {
		path := fixture(t, "delayed.mkv", "-f", "lavfi", "-i", "color=c=black:s=64x64:r=10:d=14.9",
			"-itsoffset", "3.9", "-i", speech, "-map", "0:v", "-map", "1:a", "-c:v", "mpeg4", "-ac", "1")
		got := measure(t, cfg, path, 14900, 0, 1)
		if got.Decision != mediaanalysis.SpeechTranscribe || got.StreamIndex != 1 || got.AnalyzedMillis != 14900 ||
			got.FirstSpeechMillis == nil || *got.FirstSpeechMillis != 3900 ||
			len(got.SpeechRanges) != 1 || got.SpeechRanges[0].EndMillis != 14900 {
			t.Fatal("expected speech positions on the video's presentation timeline")
		}
	})
	t.Run("music singing applause and silence", func(t *testing.T) {
		for _, tc := range []struct {
			name, source, offset string
			millis               int64
			reason               string
		}{
			{"music", music, "3", 7000, "MUSIC_OR_SINGING"},
			{"singing", singing, "40", 7000, "MUSIC_OR_SINGING"},
			{"applause", clapping, "0", 5000, "CROWD_OR_APPLAUSE"},
			{"silence", "", "", 7000, "SILENCE"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				args := []string{"-ss", tc.offset, "-i", tc.source}
				if tc.source == "" {
					args = []string{"-f", "lavfi", "-i", "anullsrc=r=16000:cl=mono"}
				}
				path := fixture(t, "audio.wav", append(args, "-t", "7", "-ac", "1")...)
				got := measure(t, cfg, path, tc.millis, 1)
				if got.Decision != mediaanalysis.SpeechSkip || got.Reason != tc.reason || got.SpeechMillis != 0 ||
					got.FirstSpeechMillis != nil || len(got.SpeechRanges) != 0 || got.AnalyzedMillis != tc.millis ||
					got.ModelSHA256 != modelSHA256 || tc.reason == "MUSIC_OR_SINGING" && got.MusicMillis == 0 ||
					tc.reason == "CROWD_OR_APPLAUSE" && got.CrowdMillis == 0 {
					t.Fatal("expected complete non-speech evidence")
				}
			})
		}
	})
	t.Run("late speech over music on second track", func(t *testing.T) {
		// Track 0 stays silent. Track 1 plays music for 20s with commentary
		// between 8s and 16s. Both tracks are real PCM in the same container.
		path := fixture(t, "tracks.mka", "-f", "lavfi", "-i", "anullsrc=r=16000:cl=mono",
			"-ss", "3", "-i", music, "-i", speech, "-filter_complex",
			"[1:a]aresample=16000,volume=0.10[bed];[2:a]atrim=duration=8,adelay=8000[talk];[bed][talk]amix=inputs=2:normalize=0[program]",
			"-map", "0:a", "-map", "[program]", "-ac", "1", "-t", "20")
		got := measure(t, cfg, path, 20000, 1, 1)
		if got.Decision != mediaanalysis.SpeechTranscribe || got.StreamIndex != 1 || got.AnalyzedMillis < 19950 || got.AnalyzedMillis > 20050 ||
			got.FirstSpeechMillis == nil || *got.FirstSpeechMillis < 6825 || *got.FirstSpeechMillis > 10000 ||
			got.MusicMillis == 0 || got.SpeechMillis < 3900 || got.SpeechMillis > 9750 || len(got.SpeechRanges) == 0 ||
			got.SpeechRanges[0].StartMillis != *got.FirstSpeechMillis || got.SpeechRanges[len(got.SpeechRanges)-1].EndMillis > 17550 {
			t.Fatal("expected only the commentary passage on the second track")
		}
	})
	t.Run("speech lost in downmix", func(t *testing.T) {
		for _, filter := range []string{
			"pan=stereo|c0=c0|c1=-1*c0",
			"aeval='val(0)|if(lt(t,3.9),val(0),-val(0))':c=stereo",
		} {
			stereo := fixture(t, "phase.wav", "-i", speech, "-af", filter)
			got := measure(t, cfg, stereo, 11000, 2)
			if got.Decision != mediaanalysis.SpeechReview || got.Reason != "SPEECH_IN_ISOLATED_CHANNEL" || got.SpeechMillis <= 0 || len(got.SpeechRanges) != 0 {
				t.Fatal("expected channel conflict to require review")
			}
		}
	})
	t.Run("disjoint interval limit and cancellation during analysis", func(t *testing.T) {
		// 513 real passages separated by 1.95s of silence. Loop the short
		// pattern in a FLAC fixture to exercise the full streaming boundary.
		pattern := fixture(t, "pattern.wav", "-i", speech, "-af", "atrim=duration=2.925,apad=pad_dur=1.95")
		path := filepath.Join(t.TempDir(), "many.flac")
		if out, err := exec.CommandContext(t.Context(), cfg.FFmpeg, "-nostdin", "-v", "error",
			"-stream_loop", "512", "-i", pattern, "-c:a", "flac", path).CombinedOutput(); err != nil {
			t.Fatalf("prepare repeated audio: %v: %s", err, out)
		}
		const duration = 513 * 4875
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		inspection := mediaanalysis.MediaInspection{DurationMillis: duration, AudioStreams: []mediaanalysis.AudioStream{{Channels: 1}}}
		if result, err := Analyze(ctx, cfg, path, inspection); result != nil || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal("expected both subprocesses to stop when the caller's deadline expires")
		}
		got := measure(t, cfg, path, duration, 1)
		if got.Decision != mediaanalysis.SpeechReview || got.Reason != "SPEECH_RANGE_LIMIT" ||
			len(got.SpeechRanges) != 0 || got.Windows != 513*5 || got.AnalyzedMillis != duration {
			t.Fatal("expected complete coverage and explicit interval overflow")
		}
	})
	t.Run("incomplete or unavailable evidence", func(t *testing.T) {
		if got := measure(t, cfg, clapping, 17000, 1); got.Decision != mediaanalysis.SpeechReview || got.Reason != "INCOMPLETE_AUDIO" || got.AnalyzedMillis != 5000 {
			t.Fatal("expected review of short decoded stream")
		}
		invalid := cfg
		invalid.Model = clapping
		if got := measure(t, invalid, speech, 11000, 1); got.Decision != mediaanalysis.SpeechReview || got.Reason != "MODEL_UNAVAILABLE_OR_MISMATCH" || got.ModelSHA256 != "" {
			t.Fatal("expected review for mismatched model bytes")
		}
		if got := measure(t, cfg, filepath.Join(t.TempDir(), "missing"), 11000, 1); got.Decision != mediaanalysis.SpeechReview || got.Windows != 0 {
			t.Fatal("expected review after decoder failure")
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if result, err := Analyze(ctx, cfg, speech, mediaanalysis.MediaInspection{}); result != nil || !errors.Is(err, context.Canceled) {
			t.Fatal("expected cancellation to propagate")
		}
	})
}
