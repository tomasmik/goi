package backups

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestGoogleDriveRejectsDesktopClientJSON(t *testing.T) {
	drive, err := NewGoogleDrive(GoogleDriveConfig{
		RedirectURL:      "https://goi.example/settings/backups/google/callback",
		CredentialPath:   filepath.Join(t.TempDir(), "google-drive.json"),
		InstallationID:   testInstallationID,
		ClientConfigPath: filepath.Join(t.TempDir(), GoogleDriveClientFilename),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := drive.SaveClient(strings.NewReader(`{"installed":{"client_id":"client","client_secret":"secret"}}`)); err == nil || !strings.Contains(err.Error(), "Web application") {
		t.Fatalf("desktop client error = %v", err)
	}
}

func TestGoogleDriveSavesAndRemovesClient(t *testing.T) {
	directory := t.TempDir()
	callback := "https://goi.example/settings/backups/google/callback"
	config := GoogleDriveConfig{
		RedirectURL:      callback,
		CredentialPath:   filepath.Join(directory, "google-drive.json"),
		InstallationID:   testInstallationID,
		ClientConfigPath: filepath.Join(directory, GoogleDriveClientFilename),
	}
	drive, err := NewGoogleDrive(config)
	if err != nil {
		t.Fatal(err)
	}
	client := `{"web":{"client_id":"client","client_secret":"secret","redirect_uris":["` + callback + `"]}}`
	if err := drive.SaveClient(strings.NewReader(client)); err != nil {
		t.Fatal(err)
	}
	if !drive.Configured() {
		t.Fatal("drive is not configured after saving a client")
	}
	reopened, err := NewGoogleDrive(config)
	if err != nil || !reopened.Configured() {
		t.Fatalf("reopened drive configured = %t, %v, want saved client", reopened != nil && reopened.Configured(), err)
	}
	if err := drive.RemoveClient(); err != nil {
		t.Fatal(err)
	}
	if drive.Configured() {
		t.Fatal("drive is still configured after removing its client")
	}
}
