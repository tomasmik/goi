package backups

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/tomasmik/goi/internal/contextio"
	"github.com/tomasmik/goi/internal/securefile"
)

type databaseArtifactFingerprint struct {
	Exists bool   `json:"exists"`
	SHA256 string `json:"sha256"`
}

type restoreReceipt struct {
	State                      string                      `json:"state"`
	BundleSHA256               string                      `json:"bundle_sha256"`
	OriginalDatabase           databaseArtifactFingerprint `json:"original_database"`
	OriginalPrevious           databaseArtifactFingerprint `json:"original_previous"`
	WorkspaceBaseline          bool                        `json:"workspace_baseline"`
	ExistingDatabaseWorkspaces []string                    `json:"existing_database_workspaces,omitempty"`
	ExistingImportWorkspaces   []string                    `json:"existing_import_workspaces,omitempty"`
	PreparedAt                 time.Time                   `json:"prepared_at"`
	AppliedAt                  time.Time                   `json:"applied_at,omitempty"`
}

func prepareRestoreReceipt(
	ctx context.Context,
	databasePath, importsPath, bundleChecksum string,
	now time.Time,
) (restoreReceipt, error) {
	originalDatabase, err := fingerprintDatabaseArtifacts(ctx, databasePath)
	if err != nil {
		return restoreReceipt{}, fmt.Errorf("fingerprint current database: %w", err)
	}
	originalPrevious, err := fingerprintDatabaseArtifacts(ctx, databasePath+".before-restore")
	if err != nil {
		return restoreReceipt{}, fmt.Errorf("fingerprint previous database: %w", err)
	}
	existingDatabaseWorkspaces, err := listRestoreWorkspaces(filepath.Dir(databasePath), maxReceiptWorkspaces)
	if err != nil {
		return restoreReceipt{}, fmt.Errorf("list database restore workspaces: %w", err)
	}
	existingImportWorkspaces, err := listRestoreWorkspaces(importsPath, maxReceiptWorkspaces)
	if err != nil {
		return restoreReceipt{}, fmt.Errorf("list import restore workspaces: %w", err)
	}
	return restoreReceipt{
		State:                      restorePrepared,
		BundleSHA256:               bundleChecksum,
		OriginalDatabase:           originalDatabase,
		OriginalPrevious:           originalPrevious,
		WorkspaceBaseline:          true,
		ExistingDatabaseWorkspaces: existingDatabaseWorkspaces,
		ExistingImportWorkspaces:   existingImportWorkspaces,
		PreparedAt:                 now.UTC(),
	}, nil
}

func restoreReplayMode(ctx context.Context, databasePath string, receipt restoreReceipt) (bool, error) {
	current, err := fingerprintDatabaseArtifacts(ctx, databasePath)
	if err != nil {
		return false, fmt.Errorf("fingerprint current database: %w", err)
	}
	previous, err := fingerprintDatabaseArtifacts(ctx, databasePath+".before-restore")
	if err != nil {
		return false, fmt.Errorf("fingerprint previous database: %w", err)
	}
	if fingerprintsEqual(current, receipt.OriginalDatabase) {
		return false, nil
	}
	if receipt.OriginalDatabase.Exists && fingerprintsEqual(previous, receipt.OriginalDatabase) {
		return true, nil
	}
	if !receipt.OriginalDatabase.Exists && current.Exists && fingerprintsEqual(previous, receipt.OriginalPrevious) {
		return true, nil
	}
	return false, errors.New("database files do not match the prepared restore state")
}

func listRestoreWorkspaces(directory string, limit int) ([]string, error) {
	entries, err := os.ReadDir(directory)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	workspaces := make([]string, 0)
	for _, entry := range entries {
		if !validRestoreWorkspaceName(entry.Name()) {
			continue
		}
		info, err := os.Lstat(filepath.Join(directory, entry.Name()))
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			continue
		}
		workspaces = append(workspaces, entry.Name())
		if limit > 0 && len(workspaces) > limit {
			return nil, errors.New("too many restore workspaces")
		}
	}
	sort.Strings(workspaces)
	return workspaces, nil
}

func cleanupReceiptRestoreWorkspaces(databasePath, importsPath string, receipt restoreReceipt) error {
	if !receipt.WorkspaceBaseline {
		return nil
	}
	return errors.Join(
		cleanupNewRestoreWorkspaces(filepath.Dir(databasePath), receipt.ExistingDatabaseWorkspaces),
		cleanupNewRestoreWorkspaces(importsPath, receipt.ExistingImportWorkspaces),
	)
}

func cleanupNewRestoreWorkspaces(directory string, existing []string) error {
	workspaces, err := listRestoreWorkspaces(directory, 0)
	if err != nil {
		return err
	}
	preserved := make(map[string]struct{}, len(existing))
	for _, name := range existing {
		preserved[name] = struct{}{}
	}
	var cleanupErrors []error
	changed := false
	for _, name := range workspaces {
		if _, ok := preserved[name]; ok {
			continue
		}
		changed = true
		if err := os.RemoveAll(filepath.Join(directory, name)); err != nil {
			cleanupErrors = append(cleanupErrors, fmt.Errorf("remove restore workspace %q: %w", name, err))
		}
	}
	if changed {
		if err := securefile.SyncDirectory(directory); err != nil {
			cleanupErrors = append(cleanupErrors, fmt.Errorf("sync restore workspace directory: %w", err))
		}
	}
	return errors.Join(cleanupErrors...)
}

func validRestoreWorkspaceName(name string) bool {
	return len(name) > len(".restore-") && len(name) <= maxReceiptWorkspaceName &&
		filepath.Base(name) == name && strings.HasPrefix(name, ".restore-")
}

func fingerprintDatabaseArtifacts(ctx context.Context, basePath string) (databaseArtifactFingerprint, error) {
	hash := sha256.New()
	exists := false
	for index, suffix := range []string{"", "-wal", "-shm"} {
		if err := ctx.Err(); err != nil {
			return databaseArtifactFingerprint{}, err
		}
		path := basePath + suffix
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			hash.Write([]byte{byte(index), 0})
			continue
		}
		if err != nil {
			return databaseArtifactFingerprint{}, err
		}
		if !info.Mode().IsRegular() {
			return databaseArtifactFingerprint{}, fmt.Errorf("%q is not a regular file", path)
		}
		exists = true
		hash.Write([]byte{byte(index), 1})
		var size [8]byte
		binary.BigEndian.PutUint64(size[:], uint64(info.Size()))
		hash.Write(size[:])
		file, err := os.Open(path)
		if err != nil {
			return databaseArtifactFingerprint{}, err
		}
		_, copyErr := contextio.Copy(ctx, hash, file)
		closeErr := file.Close()
		if copyErr != nil || closeErr != nil {
			return databaseArtifactFingerprint{}, errors.Join(copyErr, closeErr)
		}
	}
	return databaseArtifactFingerprint{
		Exists: exists,
		SHA256: hex.EncodeToString(hash.Sum(nil)),
	}, nil
}

func fingerprintsEqual(left, right databaseArtifactFingerprint) bool {
	return left.Exists == right.Exists && strings.EqualFold(left.SHA256, right.SHA256)
}

func readRestoreReceipt(dataDir string) (restoreReceipt, bool, error) {
	path := filepath.Join(dataDir, restoreReceiptName)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return restoreReceipt{}, false, nil
	}
	if err != nil {
		return restoreReceipt{}, false, err
	}
	if !info.Mode().IsRegular() {
		return restoreReceipt{}, false, errors.New("restore receipt is not a regular file")
	}
	if info.Size() > maxRestoreReceiptSize {
		return restoreReceipt{}, false, errors.New("restore receipt is too large")
	}
	contents, err := os.ReadFile(path)
	if err != nil {
		return restoreReceipt{}, false, err
	}
	var receipt restoreReceipt
	if err := json.Unmarshal(contents, &receipt); err != nil {
		return restoreReceipt{}, false, fmt.Errorf("parse restore receipt: %w", err)
	}
	if (receipt.State != restorePrepared && receipt.State != restoreApplied) ||
		!validSHA256(receipt.BundleSHA256) ||
		!validSHA256(receipt.OriginalDatabase.SHA256) ||
		!validSHA256(receipt.OriginalPrevious.SHA256) ||
		!validRestoreWorkspaceNames(receipt.ExistingDatabaseWorkspaces) ||
		!validRestoreWorkspaceNames(receipt.ExistingImportWorkspaces) ||
		receipt.PreparedAt.IsZero() ||
		(receipt.State == restorePrepared && !receipt.AppliedAt.IsZero()) ||
		(receipt.State == restoreApplied && receipt.AppliedAt.IsZero()) {
		return restoreReceipt{}, false, errors.New("restore receipt is invalid")
	}
	return receipt, true, nil
}

func validRestoreWorkspaceNames(names []string) bool {
	if len(names) > maxReceiptWorkspaces {
		return false
	}
	seen := make(map[string]struct{}, len(names))
	for _, name := range names {
		if !validRestoreWorkspaceName(name) {
			return false
		}
		if _, exists := seen[name]; exists {
			return false
		}
		seen[name] = struct{}{}
	}
	return true
}

func validSHA256(value string) bool {
	checksum, err := hex.DecodeString(value)
	return err == nil && len(checksum) == sha256.Size
}

func createRestoreReceipt(dataDir string, receipt restoreReceipt) error {
	contents, err := marshalRestoreReceipt(receipt)
	if err != nil {
		return err
	}
	err = securefile.WriteNew(filepath.Join(dataDir, restoreReceiptName), contents)
	if errors.Is(err, os.ErrExist) {
		return errors.New("restore receipt already exists")
	}
	return err
}

func replaceRestoreReceipt(dataDir string, receipt restoreReceipt) error {
	contents, err := marshalRestoreReceipt(receipt)
	if err != nil {
		return err
	}
	return securefile.Write(filepath.Join(dataDir, restoreReceiptName), contents)
}

func marshalRestoreReceipt(receipt restoreReceipt) ([]byte, error) {
	contents, err := json.Marshal(receipt)
	if err == nil && len(contents) > maxRestoreReceiptSize {
		err = errors.New("restore receipt is too large")
	}
	return contents, err
}

func removeRestoreReceipt(dataDir string) error {
	if err := os.Remove(filepath.Join(dataDir, restoreReceiptName)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return securefile.SyncDirectory(dataDir)
}
