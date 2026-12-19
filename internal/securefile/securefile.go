package securefile

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// Write atomically replaces path with contents.
func Write(path string, contents []byte) error {
	temporaryPath, err := writeTemporary(path, contents)
	if err != nil {
		return err
	}
	defer os.Remove(temporaryPath)
	if err := os.Rename(temporaryPath, path); err != nil {
		return err
	}
	return SyncDirectory(filepath.Dir(path))
}

// WriteNew atomically creates path with contents and fails with os.ErrExist
// when path already exists.
func WriteNew(path string, contents []byte) error {
	temporaryPath, err := writeTemporary(path, contents)
	if err != nil {
		return err
	}
	defer os.Remove(temporaryPath)
	return LinkNew(temporaryPath, path)
}

// LinkNew publishes a fully written temporary file at path without replacing
// an existing file, then removes the temporary name.
func LinkNew(temporaryPath, path string) error {
	if err := os.Link(temporaryPath, path); err != nil {
		return err
	}
	directory := filepath.Dir(path)
	err := os.Remove(temporaryPath)
	if err == nil {
		err = SyncDirectory(directory)
	}
	if err != nil {
		return errors.Join(err, os.Remove(path), SyncDirectory(directory))
	}
	return nil
}

func writeTemporary(path string, contents []byte) (string, error) {
	directory := filepath.Dir(path)
	if err := os.MkdirAll(directory, 0o750); err != nil {
		return "", err
	}
	temporary, err := os.CreateTemp(directory, ".goi-private-*")
	if err != nil {
		return "", err
	}
	temporaryPath := temporary.Name()
	err = temporary.Chmod(0o600)
	if err == nil {
		_, err = temporary.Write(contents)
	}
	if err == nil {
		err = temporary.Sync()
	}
	if err = errors.Join(err, temporary.Close()); err != nil {
		os.Remove(temporaryPath)
		return "", err
	}
	return temporaryPath, nil
}

func SyncFile(path string) error {
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return errors.Join(err, file.Close())
	}
	return file.Close()
}

func SyncDirectory(path string) error {
	directory, err := os.Open(path)
	if err != nil {
		return err
	}
	if err := directory.Sync(); err != nil {
		return errors.Join(err, directory.Close())
	}
	return directory.Close()
}

// ResolvePath resolves symlinks in the longest existing prefix of path, so
// paths that do not exist yet can still be compared.
func ResolvePath(path string) (string, error) {
	absolutePath, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	var missingParts []string
	currentPath := absolutePath
	for {
		resolvedPath, err := filepath.EvalSymlinks(currentPath)
		if err == nil {
			for index := len(missingParts) - 1; index >= 0; index-- {
				resolvedPath = filepath.Join(resolvedPath, missingParts[index])
			}
			return filepath.Clean(resolvedPath), nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(currentPath)
		if parent == currentPath {
			return filepath.Clean(absolutePath), nil
		}
		missingParts = append(missingParts, filepath.Base(currentPath))
		currentPath = parent
	}
}

func Contains(directory, path string) bool {
	relative, err := filepath.Rel(directory, path)
	return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}
