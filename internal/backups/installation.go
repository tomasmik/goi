package backups

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/tomasmik/goi/internal/securefile"
)

const (
	installationIDFile     = "installation-id"
	maxInstallationIDBytes = 128
)

func LoadOrCreateInstallationID(dataDir string) (string, error) {
	if err := os.MkdirAll(dataDir, 0o750); err != nil {
		return "", fmt.Errorf("create data directory: %w", err)
	}
	path := filepath.Join(dataDir, installationIDFile)
	installationID, err := readInstallationID(path)
	if err == nil {
		if err := securefile.SyncDirectory(dataDir); err != nil {
			return "", fmt.Errorf("sync installation ID directory: %w", err)
		}
		return installationID, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}

	random := make([]byte, 16)
	if _, err := rand.Read(random); err != nil {
		return "", fmt.Errorf("create installation ID: %w", err)
	}
	installationID = hex.EncodeToString(random)
	err = securefile.WriteNew(path, []byte(installationID+"\n"))
	if errors.Is(err, os.ErrExist) {
		return readInstallationID(path)
	}
	if err != nil {
		return "", fmt.Errorf("save installation ID: %w", err)
	}
	return installationID, nil
}

func readInstallationID(path string) (string, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("installation ID is not a regular file")
	}
	if info.Size() > maxInstallationIDBytes {
		return "", errors.New("installation ID file is too large")
	}
	contents, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read installation ID: %w", err)
	}
	if len(contents) > maxInstallationIDBytes {
		return "", errors.New("installation ID file is too large")
	}
	installationID := strings.TrimSpace(string(contents))
	if !validInstallationID(installationID) {
		return "", errors.New("installation ID is invalid")
	}
	return installationID, nil
}

func validInstallationID(value string) bool {
	decoded, err := hex.DecodeString(value)
	return err == nil && len(decoded) == 16 && value == strings.ToLower(value)
}
