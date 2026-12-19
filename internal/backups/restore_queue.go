package backups

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/tomasmik/goi/internal/contextio"
	"github.com/tomasmik/goi/internal/database"
	"github.com/tomasmik/goi/internal/securefile"
)

const (
	pendingRestoreName      = "pending-restore" + BundleSuffix
	restoreQueueLockName    = "restore-queue.lock"
	restoreReceiptName      = "restore-receipt.json"
	restorePrepared         = "prepared"
	restoreApplied          = "applied"
	maxReceiptWorkspaces    = 64
	maxReceiptWorkspaceName = 128
	maxRestoreReceiptSize   = 4 << 10
)

var restoreQueueMu sync.Mutex

var (
	ErrPendingRestoreRetry = errors.New("pending restore must be retried before the server starts")
	ErrRestoreQueueBusy    = errors.New("restore queue is busy in another process")
)

type RestoreStatus struct {
	State      string    `json:"state"`
	OccurredAt time.Time `json:"occurred_at"`
	Message    string    `json:"message"`
}

func QueueRestore(ctx context.Context, dataDir string, source io.Reader) error {
	restoreQueueMu.Lock()
	defer restoreQueueMu.Unlock()

	if err := os.MkdirAll(dataDir, 0o750); err != nil {
		return fmt.Errorf("create data directory: %w", err)
	}
	queueLock, err := acquireRestoreQueueLock(dataDir)
	if err != nil {
		return err
	}
	defer queueLock.Close()
	if _, exists, err := readRestoreReceipt(dataDir); err != nil {
		return err
	} else if exists {
		return errors.New("the previous restore is still being finalized; restart Goi before queuing another")
	}
	pendingPath := filepath.Join(dataDir, pendingRestoreName)
	if _, err := os.Lstat(pendingPath); err == nil {
		return errors.New("a restore is already waiting for restart")
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect pending restore: %w", err)
	}

	temporary, err := os.CreateTemp(dataDir, ".pending-restore-*.zip")
	if err != nil {
		return fmt.Errorf("create restore upload: %w", err)
	}
	temporaryPath := temporary.Name()
	defer os.Remove(temporaryPath)
	limited := &io.LimitedReader{R: source, N: MaxBundleBytes + 1}
	written, copyErr := contextio.Copy(ctx, temporary, limited)
	closeErr := temporary.Close()
	if copyErr != nil || closeErr != nil {
		return fmt.Errorf("save restore upload: %w", errors.Join(copyErr, closeErr))
	}
	if written > MaxBundleBytes {
		return fmt.Errorf("backup bundle exceeds %d bytes", MaxBundleBytes)
	}
	if err := os.Chmod(temporaryPath, 0o640); err != nil {
		return fmt.Errorf("secure restore upload: %w", err)
	}
	if err := securefile.SyncFile(temporaryPath); err != nil {
		return fmt.Errorf("sync restore upload: %w", err)
	}
	if err := ValidateBundle(ctx, temporaryPath); err != nil {
		return fmt.Errorf("validate restore upload: %w", err)
	}
	if err := securefile.LinkNew(temporaryPath, pendingPath); err != nil {
		if errors.Is(err, os.ErrExist) {
			return errors.New("a restore is already waiting for restart")
		}
		return fmt.Errorf("queue restore: %w", err)
	}
	return nil
}

func CancelPendingRestore(dataDir string) error {
	restoreQueueMu.Lock()
	defer restoreQueueMu.Unlock()

	queueLock, err := acquireRestoreQueueLock(dataDir)
	if err != nil {
		return err
	}
	defer queueLock.Close()
	if _, exists, err := readRestoreReceipt(dataDir); err != nil {
		return err
	} else if exists {
		return errors.New("the restore is still being finalized; restart Goi to finish it")
	}
	path := filepath.Join(dataDir, pendingRestoreName)
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove pending restore: %w", err)
	}
	if err := securefile.SyncDirectory(dataDir); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("sync data directory: %w", err)
	}
	return writeRestoreStatus(dataDir, RestoreStatus{})
}

func ApplyPendingRestore(ctx context.Context, dataDir, databasePath string, now time.Time) (bool, error) {
	return applyPendingRestore(ctx, dataDir, databasePath, now, replaceRestoreReceipt)
}

func applyPendingRestore(
	ctx context.Context,
	dataDir, databasePath string,
	now time.Time,
	markApplied func(string, restoreReceipt) error,
) (bool, error) {
	restoreQueueMu.Lock()
	defer restoreQueueMu.Unlock()

	queueLock, err := acquireRestoreQueueLock(dataDir)
	if err != nil {
		return false, retryPendingRestore(err)
	}
	defer queueLock.Close()
	receipt, receiptExists, err := readRestoreReceipt(dataDir)
	if err != nil {
		return false, retryPendingRestore(fmt.Errorf("read restore receipt: %w", err))
	}
	pendingPath := filepath.Join(dataDir, pendingRestoreName)
	bundleChecksum, queued, err := pendingBundleChecksum(ctx, dataDir, pendingPath, receipt, receiptExists)
	if err != nil || !queued {
		return false, err
	}

	databaseLock, err := database.AcquireLock(databasePath, true)
	if err != nil {
		return false, retryPendingRestore(err)
	}
	defer databaseLock.Close()
	importsPath := filepath.Join(dataDir, "imports")
	if receiptExists && receipt.State == restoreApplied {
		return true, finishAppliedRestore(dataDir, databasePath, importsPath, pendingPath, receipt)
	}

	preservePrevious := false
	if receiptExists {
		preservePrevious, err = restoreReplayMode(ctx, databasePath, receipt)
		if err != nil {
			return false, retryPendingRestore(err)
		}
	} else {
		receipt, err = prepareRestoreReceipt(ctx, databasePath, importsPath, bundleChecksum, now)
		if err != nil {
			return false, retryPendingRestore(fmt.Errorf("prepare restore receipt: %w", err))
		}
		if err := createRestoreReceipt(dataDir, receipt); err != nil {
			return false, retryPendingRestore(fmt.Errorf("record prepared restore: %w", err))
		}
	}

	err = restoreBundleUnderLock(ctx, pendingPath, databasePath, importsPath, databaseLock, preservePrevious)
	if err != nil {
		if !errors.Is(err, ErrInvalidBundle) {
			return false, retryPendingRestore(fmt.Errorf("apply pending restore: %w", err))
		}
		if removeErr := removeRestoreReceipt(dataDir); removeErr != nil {
			return false, retryPendingRestore(fmt.Errorf("clear prepared restore receipt: %w", removeErr))
		}
		return false, quarantineInvalidRestore(dataDir, pendingPath, now, err)
	}
	receipt.State = restoreApplied
	receipt.AppliedAt = now.UTC()
	if err := markApplied(dataDir, receipt); err != nil {
		return true, fmt.Errorf("record applied restore: %w", err)
	}
	return true, finishAppliedRestore(dataDir, databasePath, importsPath, pendingPath, receipt)
}

// pendingBundleChecksum checks the queued bundle against the receipt. queued
// is false when there is nothing to restore. An applied receipt whose bundle
// was already removed still counts as queued so the restore can finish.
func pendingBundleChecksum(ctx context.Context, dataDir, pendingPath string, receipt restoreReceipt, receiptExists bool) (checksum string, queued bool, err error) {
	_, err = os.Lstat(pendingPath)
	switch {
	case errors.Is(err, os.ErrNotExist) && receiptExists && receipt.State == restoreApplied:
		return "", true, nil
	case errors.Is(err, os.ErrNotExist) && receiptExists:
		return "", false, retryPendingRestore(errors.New("prepared restore receipt has no pending bundle"))
	case errors.Is(err, os.ErrNotExist):
		if err := securefile.SyncDirectory(dataDir); err != nil {
			return "", false, retryPendingRestore(fmt.Errorf("sync restore queue state: %w", err))
		}
		return "", false, nil
	case err != nil:
		return "", false, retryPendingRestore(fmt.Errorf("inspect pending restore: %w", err))
	}
	checksum, err = restoreFileChecksum(ctx, pendingPath)
	if err != nil {
		return "", false, retryPendingRestore(fmt.Errorf("checksum pending restore: %w", err))
	}
	if receiptExists && !strings.EqualFold(receipt.BundleSHA256, checksum) {
		return "", false, retryPendingRestore(errors.New("restore receipt does not match the pending bundle"))
	}
	return checksum, true, nil
}

func quarantineInvalidRestore(dataDir, pendingPath string, now time.Time, restoreErr error) error {
	return quarantineInvalidRestoreWithSync(dataDir, pendingPath, now, restoreErr, securefile.SyncDirectory)
}

func quarantineInvalidRestoreWithSync(
	dataDir, pendingPath string,
	now time.Time,
	restoreErr error,
	syncDir func(string) error,
) error {
	failedName := "failed-restore-" + now.UTC().Format("20060102T150405.000000000Z") + BundleSuffix
	failedPath := filepath.Join(dataDir, failedName)
	if err := os.Rename(pendingPath, failedPath); err != nil {
		return retryPendingRestore(errors.Join(
			fmt.Errorf("apply pending restore: %w", restoreErr),
			fmt.Errorf("quarantine invalid restore: %w", err),
		))
	}
	if err := syncDir(dataDir); err != nil {
		return retryPendingRestore(errors.Join(
			fmt.Errorf("apply pending restore: %w", restoreErr),
			fmt.Errorf("sync quarantined restore: %w", err),
		))
	}
	statusErr := writeRestoreStatus(dataDir, RestoreStatus{
		State:      "failed",
		OccurredAt: now.UTC(),
		Message:    restoreErr.Error(),
	})
	return errors.Join(fmt.Errorf("apply pending restore: %w", restoreErr), statusErr)
}

func finishAppliedRestore(dataDir, databasePath, importsPath, pendingPath string, receipt restoreReceipt) error {
	if receipt.State != restoreApplied || receipt.AppliedAt.IsZero() {
		return errors.New("restore receipt is not applied")
	}
	if err := cleanupReceiptRestoreWorkspaces(databasePath, importsPath, receipt); err != nil {
		return fmt.Errorf("clean applied restore workspaces: %w", err)
	}
	if err := os.Remove(pendingPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove applied restore bundle: %w", err)
	}
	if err := securefile.SyncDirectory(dataDir); err != nil {
		return fmt.Errorf("sync applied restore: %w", err)
	}
	if err := writeRestoreStatus(dataDir, RestoreStatus{
		State:      "success",
		OccurredAt: receipt.AppliedAt,
		Message:    "Restore completed.",
	}); err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(dataDir, restoreReceiptName)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove restore receipt: %w", err)
	}
	return securefile.SyncDirectory(dataDir)
}

func ReadRestoreStatus(dataDir string) (RestoreStatus, error) {
	pendingPath := filepath.Join(dataDir, pendingRestoreName)
	if info, err := os.Lstat(pendingPath); err == nil {
		if !info.Mode().IsRegular() {
			return RestoreStatus{}, errors.New("pending restore is not a regular file")
		}
		return RestoreStatus{State: "pending", Message: "Restart Goi to apply the restore."}, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return RestoreStatus{}, fmt.Errorf("inspect pending restore: %w", err)
	}
	contents, err := os.ReadFile(filepath.Join(dataDir, "restore-status.json"))
	if errors.Is(err, os.ErrNotExist) {
		return RestoreStatus{}, nil
	}
	if err != nil {
		return RestoreStatus{}, fmt.Errorf("read restore status: %w", err)
	}
	if len(contents) > 16<<10 {
		return RestoreStatus{}, errors.New("restore status is too large")
	}
	var status RestoreStatus
	if err := json.Unmarshal(contents, &status); err != nil {
		return RestoreStatus{}, fmt.Errorf("parse restore status: %w", err)
	}
	if status.State == "pending" {
		return RestoreStatus{}, nil
	}
	return status, nil
}

func writeRestoreStatus(dataDir string, status RestoreStatus) error {
	path := filepath.Join(dataDir, "restore-status.json")
	if status.State == "" {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return securefile.SyncDirectory(dataDir)
	}
	contents, err := json.Marshal(status)
	if err != nil {
		return err
	}
	return securefile.Write(path, contents)
}

func acquireRestoreQueueLock(dataDir string) (*database.Lock, error) {
	lock, err := database.AcquireExclusiveFileLock(filepath.Join(dataDir, restoreQueueLockName))
	if errors.Is(err, database.ErrFileLockInUse) {
		return nil, fmt.Errorf("%w: %w", ErrRestoreQueueBusy, err)
	}
	if err != nil {
		return nil, fmt.Errorf("lock restore queue: %w", err)
	}
	return lock, nil
}

func retryPendingRestore(err error) error {
	return fmt.Errorf("%w: %w", ErrPendingRestoreRetry, err)
}

func restoreFileChecksum(ctx context.Context, path string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	hash := sha256.New()
	_, copyErr := contextio.Copy(ctx, hash, file)
	closeErr := file.Close()
	if copyErr != nil || closeErr != nil {
		return "", errors.Join(copyErr, closeErr)
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}
