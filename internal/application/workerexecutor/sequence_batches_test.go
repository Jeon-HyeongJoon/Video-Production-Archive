package workerexecutor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf16"

	"videoarchive/internal/adapter/ffmpeg"
	"videoarchive/internal/core/archive"
	"videoarchive/internal/core/organization"
	"videoarchive/internal/core/rendering"
)

type sequenceRunnerFunc func(context.Context, string, []string) error

func (f sequenceRunnerFunc) Run(ctx context.Context, exe string, args []string) error {
	return f(ctx, exe, args)
}

type sequencePayloadVerifier []byte

func (v sequencePayloadVerifier) Verify(p string) error {
	data, err := os.ReadFile(p)
	if err != nil {
		return err
	}
	if !slices.Equal(data, []byte(v)) {
		return errors.New("unexpected staged video")
	}
	return nil
}

func verifyLongSequenceCommands(t *testing.T) {
	// Fixed camera inventory size, Windows paths including quotes for ffconcat,
	// whitespace and a non-BMP character requiring two UTF-16 code units.
	const count = 499
	paths := make([]string, count)
	timeline := organization.SourceTimeline{ID: "TIMELINE", Revision: 1, DecisionID: "DECISION"}
	resolved := make(map[string]string)
	for i := range count {
		paths[i] = fmt.Sprintf("D:\\카메라 4K 🐋\\%s\\C%04d.MP4", strings.Repeat("기록 보관 폴더\\", 9), i+1)
		if i == count-1 {
			paths[i] = "D:\\카메라's 🐋\\" + strings.Repeat(strings.Repeat("가", 200)+"\\", 160) + "매우 긴 원본.MP4"
		}
		id := fmt.Sprintf("CAM-%04d", i+1)
		resolved[id] = paths[i]
		if i > 0 {
			timeline.Markers = append(timeline.Markers, organization.CutMarker{BeforeClipID: timeline.Clips[i-1].OriginalAssetID, AfterClipID: id, AtMillis: int64(i) * 100})
		}
		timeline.Clips = append(timeline.Clips, organization.SourceClip{OriginalAssetID: id, Sequence: uint32(i + 1), OutMillis: 100})
	}
	if len(utf16.Encode([]rune(strings.Join(paths, " ")))) <= 32767 {
		t.Fatal("fixture fits in one Windows command")
	}
	for _, interrupt := range []bool{false, true} {
		t.Run(fmt.Sprintf("cancel=%v", interrupt), func(t *testing.T) {
			dir := t.TempDir()
			root, err := archive.OpenStorageRoot(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			profile, err := rendering.OrganizationProfile(20_000)
			if err != nil {
				t.Fatal(err)
			}
			consumed, maxInputs, maxUnits := 0, 0, 0
			var parts []string
			var muxed bool
			payload := []byte("verified")
			runner := sequenceRunnerFunc(func(ctx context.Context, exe string, args []string) error {
				units := 1
				for _, arg := range append([]string{exe, "-nostats", "-progress", "pipe:1"}, args...) {
					units += len(utf16.Encode([]rune(arg))) + strings.Count(arg, "\\") + strings.Count(arg, "\"") + 3
				}
				maxUnits = max(maxUnits, units)
				if maxUnits > 32767 {
					t.Fatalf("command requires %d UTF-16 units", maxUnits)
				}
				var inputs []string
				for i, a := range args {
					if a == "-i" {
						inputs = append(inputs, args[i+1])
					}
				}
				if idx := slices.Index(args, "-c:v"); idx >= 0 && args[idx+1] == "copy" {
					if len(inputs) != 2 || consumed != count {
						t.Fatal("unexpected concat inputs", inputs, consumed)
					}
					doc, err := os.ReadFile(inputs[0])
					if err != nil {
						t.Fatal(err)
					}
					if string(doc) != "ffconcat version 1.0\n"+strings.Join(parts, "") {
						t.Fatal("final mux received different batch order or durations")
					}
					meta, err := os.ReadFile(inputs[1])
					if err != nil {
						t.Fatal(err)
					}
					if strings.Count(string(meta), "[CHAPTER]") != count || !strings.Contains(string(meta), "START=49800\nEND=49900\ntitle=CAM-0499\n") {
						t.Fatal("incomplete chapter input")
					}
					muxed = true
				} else {
					maxInputs = max(maxInputs, len(inputs))
					if len(inputs) == 0 || maxInputs > 8 {
						t.Fatal("source decoder count", len(inputs))
					}
					for _, in := range inputs {
						if strings.HasSuffix(in, ".ffconcat") {
							spec, err := os.ReadFile(in)
							if err != nil {
								t.Fatal(err)
							}
							want := "ffconcat version 1.0\nfile 'file:" + strings.ReplaceAll(filepath.ToSlash(paths[consumed]), "'", "'\\''") + "'\n"
							if string(spec) != want {
								t.Fatal("long path alias does not identify its source")
							}
						} else if in != paths[consumed] {
							t.Fatalf("wrong original %d", consumed)
						}
						consumed++
					}
					parts = append(parts, fmt.Sprintf("file '%s'\nduration 0.%03d\n", filepath.Base(args[len(args)-1]), len(inputs)*100))
				}
				if err := os.WriteFile(args[len(args)-1], payload, 0600); err != nil {
					return err
				}
				if interrupt && len(parts) == 2 {
					cancel()
					return ctx.Err()
				}
				return nil
			})
			r, err := ffmpeg.NewSequenceRenderer("C:\\Program Files\\ffmpeg.exe", "ffmpeg-9.0.2", "WORKER", runner, sequencePayloadVerifier(payload), ffmpeg.AtomicPublisher{}, root)
			if err != nil {
				t.Fatal(err)
			}
			temp, err := root.ExternalProcessPath("video.partial")
			if err != nil {
				t.Fatal(err)
			}
			published, err := root.ExternalProcessPath("video.mp4")
			if err != nil {
				t.Fatal(err)
			}
			request := ffmpeg.SequenceRequest{RenditionID: "VIDEO", MarkerArtifactID: "MARKERS", Timeline: timeline, ResolvedInputPaths: resolved, HasAudio: true, Profile: profile,
				TemporaryOutputPath: temp, PublishedOutputPath: published, ArtifactPath: "video.mp4", TemporaryArtifactPath: "video.partial", OutputRoot: root,
				TemporaryMarkerPath: "cuts.partial", PublishedMarkerPath: "cuts.json"}
			_, err = r.Render(ctx, request)
			var want []string
			if interrupt {
				if !errors.Is(err, context.Canceled) || muxed {
					t.Fatalf("cancelled batch: %v muxed=%v", err, muxed)
				}
			} else {
				if err != nil || !muxed {
					t.Fatalf("batch: %v muxed=%v", err, muxed)
				}
				want = []string{"cuts.json", "video.mp4"}
			}
			files, err := os.ReadDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			var names []string
			for _, f := range files {
				names = append(names, f.Name())
			}
			if !slices.Equal(names, want) {
				t.Fatal("files after render", names, want)
			}
			t.Logf("originals=%d batches=%d max_inputs=%d max_command_utf16_upper_bound=%d", consumed, len(parts), maxInputs, maxUnits)
		})
	}
}
