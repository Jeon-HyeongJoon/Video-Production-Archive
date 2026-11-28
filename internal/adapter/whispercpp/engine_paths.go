package whispercpp

import (
	"crypto/rand"
	"errors"
	"path"
	"path/filepath"
	"runtime"
	"unicode/utf8"

	"videoarchive/internal/core/archive"
)

// Only the native engine sees these paths. The canonical Transcript is always
// published through the original request and storage capability.
type chunkRequest struct {
	Request
	workingDirectory string
}

func prepareChunkRequest(request Request, canSetDirectory bool) (chunkRequest, func(), error) {
	engine := chunkRequest{Request: request}
	outputDirASCII := asciiPath(filepath.Dir(request.TemporaryOutputPath))
	if runtime.GOOS != "windows" || (!outputDirASCII && !canSetDirectory) || (outputDirASCII && asciiPath(request.ResolvedAudioPath) && asciiPath(request.ResolvedModelPath)) {
		return engine, func() {}, nil
	}
	root := request.OutputRoot
	parent := path.Dir(request.TemporaryArtifactPath)
	ownedRoot := root == nil
	if ownedRoot {
		var err error
		root, err = archive.OpenStorageRoot(filepath.Dir(request.TemporaryOutputPath))
		if err != nil {
			return engine, nil, err
		}
		parent = "."
	}
	work := path.Join(parent, ".whisper-"+rand.Text())
	if err := root.Mkdir(work, 0700); err != nil {
		if ownedRoot {
			_ = root.Close()
		}
		return engine, nil, err
	}
	cleanup := func() {
		_ = root.Remove(path.Join(work, "audio.wav"))
		_ = root.Remove(path.Join(work, "model.bin"))
		_ = root.Remove(work)
		if ownedRoot {
			_ = root.Close()
		}
	}
	engine.OutputRoot = root
	engine.TemporaryArtifactPath = path.Join(work, "engine.partial")
	resolvedTemp, err := root.ExternalProcessPath(engine.TemporaryArtifactPath)
	if err != nil {
		cleanup()
		return chunkRequest{}, nil, err
	}
	engine.TemporaryOutputPath = resolvedTemp
	dir := filepath.Dir(resolvedTemp)
	if !asciiPath(dir) {
		engine.workingDirectory = dir
	}
	prepareInput := func(source *archive.StorageRoot, relative, resolved, name string) (string, error) {
		if asciiPath(resolved) {
			return resolved, nil
		}
		if source == nil {
			var err error
			source, err = archive.OpenStorageRoot(filepath.Dir(resolved))
			if err != nil {
				return "", err
			}
			defer source.Close()
			relative = filepath.Base(resolved)
		}
		pinned, err := source.ExternalProcessPath(relative)
		if err != nil || filepath.Clean(pinned) != filepath.Clean(resolved) {
			return "", errors.Join(ErrInvalidRequest, err)
		}
		if engine.workingDirectory != "" {
			// Common Unicode ancestors can disappear from the command line
			// without making another copy of a long recording or model.
			if rel, err := filepath.Rel(dir, pinned); err == nil && len(rel) < 260 && asciiPath(rel) {
				return rel, nil
			}
		}
		size, sum, err := root.CopyFileFrom(source, relative, path.Join(work, name), 0600)
		if err != nil {
			return "", err
		}
		if name == "audio.wav" && (size != request.AudioArtifact.Artifact.Size || sum != request.AudioArtifact.Artifact.Checksum) {
			return "", ErrInvalidRequest
		}
		if engine.workingDirectory != "" {
			return name, nil
		}
		return root.ExternalProcessPath(path.Join(work, name))
	}
	engine.ResolvedAudioPath, err = prepareInput(request.InputRoot, request.AudioArtifact.Artifact.Path, request.ResolvedAudioPath, "audio.wav")
	if err == nil {
		engine.ResolvedModelPath, err = prepareInput(request.ModelRoot, request.ModelRelativePath, request.ResolvedModelPath, "model.bin")
	}
	if err != nil {
		cleanup()
		return chunkRequest{}, nil, err
	}
	return engine, cleanup, nil
}

func asciiPath(name string) bool {
	for i := 0; i < len(name); i++ {
		if name[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}
