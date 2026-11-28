package ffmpeg

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf16"

	"videoarchive/internal/core/rendering"
)

// Bound live source decoders and the Windows CreateProcess command line,
// including the executable, quoting, progress options and terminating NUL.
const sequenceBatchSize = 8
const windowsCommandLimit = 32767

type sequenceInput struct {
	audioStreamIndex *int
	path             string
	manifest         bool
}

func commandUnits(executable string, args []string) int {
	units := 1
	for _, arg := range append([]string{executable, "-nostats", "-progress", "pipe:1"}, args...) {
		// Conservative bound for Go's Windows argument quoting: an extra slash
		// for every backslash or quote, plus enclosing quotes and a separator.
		units += 3 + strings.Count(arg, "\\") + strings.Count(arg, "\"")
		for _, r := range arg {
			units += utf16.RuneLen(r)
		}
	}
	return units
}

type sequencePositionKey struct{}
type sequencePosition struct {
	first, total int
	offsetMillis int64
	mux          bool
}

func (renderer *SequenceRenderer) encodeSequence(ctx context.Context, request SequenceRequest, profile rendering.Profile, paths []string, chapters, marker string) (encodeErr error) {
	clips := request.Timeline.Clips
	inputs := make([]sequenceInput, len(paths))
	for i, p := range paths {
		inputs[i].path = p
		if stream, ok := request.AudioStreamIndexes[clips[i].OriginalAssetID]; ok {
			if stream < 0 {
				return ErrInvalidRequest
			}
			inputs[i].audioStreamIndex = &stream
		}
	}
	if len(inputs) <= sequenceBatchSize {
		args := sequenceArguments(inputs, clips, chapters, request.HasAudio, false, request.TemporaryOutputPath, profile)
		if commandUnits(renderer.executable, args) <= windowsCommandLimit {
			return renderer.runner.Run(ctx, renderer.executable, args)
		}
	}

	scratch := path.Join(path.Dir(marker), ".sequence-"+rand.Text())
	root := renderer.markerRoot
	if err := root.MkdirAll(scratch, 0700); err != nil {
		return err
	}
	defer func() { encodeErr = errors.Join(encodeErr, root.RemoveAll(scratch)) }()
	manifestPath := path.Join(scratch, "parts.ffconcat")
	manifestFile, err := root.ExternalProcessPath(manifestPath)
	if err != nil {
		return err
	}
	mux := []string{"-hide_banner", "-nostdin", "-y", "-f", "concat", "-safe", "1", "-i", manifestFile, "-f", "ffmetadata", "-i", chapters, "-map", "0:v:0", "-map_chapters", "1", "-c:v", "copy", "-video_track_timescale", "1000000"}
	if request.HasAudio {
		mux = append(mux, "-map", "0:a:0", "-c:a", profile.AudioEncoder, "-b:a", strconv.Itoa(profile.AudioBitRateKbps)+"k")
	}
	mux = append(mux, "-movflags", "+faststart+disable_chpl", "-f", profile.Container, request.TemporaryOutputPath)
	if commandUnits(renderer.executable, mux) > windowsCommandLimit {
		return fmt.Errorf("sequence destination and working paths exceed Windows command capacity")
	}

	var manifest strings.Builder
	manifest.WriteString("ffconcat version 1.0\n")
	var offset int64
	for first := 0; first < len(inputs); {
		if err := ctx.Err(); err != nil {
			return err
		}
		last := min(first+sequenceBatchSize, len(inputs))
		name := fmt.Sprintf("part-%06d.mov", first)
		output, err := root.ExternalProcessPath(path.Join(scratch, name))
		if err != nil {
			return err
		}
		args := sequenceArguments(inputs[first:last], clips[first:last], "", request.HasAudio, last < len(inputs), output, profile)
		for commandUnits(renderer.executable, args) > windowsCommandLimit {
			if last > first+1 {
				last--
			} else if !inputs[first].manifest {
				// A single long original path can exceed the process budget with
				// codec options. FFmpeg reads that local filename from a file.
				actual := filepath.ToSlash(inputs[first].path)
				if strings.ContainsAny(actual, "\r\n") {
					return fmt.Errorf("long sequence input path contains a line break")
				}
				alias := path.Join(scratch, fmt.Sprintf("source-%06d.ffconcat", first))
				quoted := strings.ReplaceAll(actual, "'", "'\\''")
				if err := root.WriteFile(alias, []byte("ffconcat version 1.0\nfile 'file:"+quoted+"'\n"), 0600); err != nil {
					return err
				}
				inputs[first].path, err = root.ExternalProcessPath(alias)
				if err != nil {
					return err
				}
				inputs[first].manifest = true
			} else {
				return fmt.Errorf("sequence working paths exceed Windows command capacity")
			}
			args = sequenceArguments(inputs[first:last], clips[first:last], "", request.HasAudio, last < len(inputs), output, profile)
		}
		position := sequencePosition{first: first, total: len(inputs), offsetMillis: offset}
		if err := renderer.runner.Run(context.WithValue(ctx, sequencePositionKey{}, position), renderer.executable, args); err != nil {
			return err
		}
		var length int64
		for _, clip := range clips[first:last] {
			length += clip.OutMillis - clip.InMillis
		}
		fmt.Fprintf(&manifest, "file '%s'\nduration %d.%03d\n", name, length/1000, length%1000)
		offset += length
		first = last
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := root.WriteFile(manifestPath, []byte(manifest.String()), 0600); err != nil {
		return err
	}
	return renderer.runner.Run(context.WithValue(ctx, sequencePositionKey{}, sequencePosition{mux: true}), renderer.executable, mux)
}
