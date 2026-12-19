package backups

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/tomasmik/goi/internal/securefile"
)

type LocalFile struct {
	Name      string
	Size      int64
	CreatedAt time.Time
}

func PrepareLocalDirectory(path string) error {
	if err := os.MkdirAll(path, 0o750); err != nil {
		return fmt.Errorf("create local backup directory: %w", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("inspect local backup directory: %w", err)
	}
	if !info.IsDir() {
		return errors.New("local backup path is not a directory")
	}
	probe, err := os.CreateTemp(path, ".goi-write-test-*")
	if err != nil {
		return fmt.Errorf("local backup directory is not writable: %w", err)
	}
	probePath := probe.Name()
	if err := errors.Join(probe.Close(), os.Remove(probePath)); err != nil {
		return fmt.Errorf("clean local backup write test: %w", err)
	}
	return nil
}

func ListLocal(backupDir string) ([]LocalFile, error) {
	entries, err := os.ReadDir(backupDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read local backups: %w", err)
	}
	files := make([]LocalFile, 0, len(entries))
	for _, entry := range entries {
		if !validLocalName(entry.Name()) || entry.IsDir() {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return nil, fmt.Errorf("inspect local backup %q: %w", entry.Name(), err)
		}
		if !info.Mode().IsRegular() {
			continue
		}
		files = append(files, LocalFile{Name: entry.Name(), Size: info.Size(), CreatedAt: info.ModTime()})
	}
	sort.Slice(files, func(i, j int) bool {
		if files[i].CreatedAt.Equal(files[j].CreatedAt) {
			return files[i].Name > files[j].Name
		}
		return files[i].CreatedAt.After(files[j].CreatedAt)
	})
	return files, nil
}

func LocalPath(backupDir, name string) (string, error) {
	if !validLocalName(name) {
		return "", errors.New("invalid backup filename")
	}
	path := filepath.Join(backupDir, name)
	info, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("backup is not a regular file")
	}
	return path, nil
}

func PruneLocalBefore(backupDir string, cutoff time.Time) error {
	files, err := ListLocal(backupDir)
	if err != nil {
		return err
	}
	var pruneErrors []error
	removed := false
	for _, file := range files {
		if !file.CreatedAt.Before(cutoff) {
			continue
		}
		path, err := LocalPath(backupDir, file.Name)
		if err != nil {
			pruneErrors = append(pruneErrors, err)
			continue
		}
		if err := os.Remove(path); err != nil {
			pruneErrors = append(pruneErrors, fmt.Errorf("remove local backup %q: %w", file.Name, err))
			continue
		}
		removed = true
	}
	if removed {
		if err := securefile.SyncDirectory(backupDir); err != nil {
			pruneErrors = append(pruneErrors, err)
		}
	}
	return errors.Join(pruneErrors...)
}

func validLocalName(name string) bool {
	return filepath.Base(name) == name && strings.HasPrefix(name, "goi-") && strings.HasSuffix(name, BundleSuffix)
}
