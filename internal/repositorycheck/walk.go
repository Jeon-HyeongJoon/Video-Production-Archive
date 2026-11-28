// Package repositorycheck scopes development checks to one source checkout.
package repositorycheck

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
)

// Root finds the enclosing Go module starting from the working directory.
func Root() (string, error) {
	directory, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(directory, "go.mod")); err == nil {
			return directory, nil
		}
		parent := filepath.Dir(directory)
		if parent == directory {
			return "", errors.New("go.mod not found")
		}
		directory = parent
	}
}

// WalkDir includes untracked work in root and leaves independent Git checkouts to their own checks.
func WalkDir(root string, visit fs.WalkDirFunc) error {
	return filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err == nil && entry.IsDir() && path != root {
			if entry.Name() == ".git" {
				return filepath.SkipDir
			}
			switch _, markerErr := os.Lstat(filepath.Join(path, ".git")); {
			case markerErr == nil:
				return filepath.SkipDir
			case !errors.Is(markerErr, fs.ErrNotExist):
				return markerErr
			}
		}
		return visit(path, entry, err)
	})
}
