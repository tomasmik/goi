package backups

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/tomasmik/goi/internal/securefile"
)

const GoogleDriveClientFilename = "google-drive-client.json"

const maxGoogleClientFileBytes = 64 << 10

type DriveManager interface {
	DriveClient
	CallbackURL() string
	EnvironmentManaged() bool
	SaveClient(io.Reader) error
	RemoveClient() error
}

type storedGoogleClient struct {
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
}

type downloadedGoogleClient struct {
	Web struct {
		ClientID     string   `json:"client_id"`
		ClientSecret string   `json:"client_secret"`
		RedirectURIs []string `json:"redirect_uris"`
	} `json:"web"`
}

func (g *GoogleDrive) CallbackURL() string {
	return g.config.RedirectURL
}

func (g *GoogleDrive) EnvironmentManaged() bool {
	return g.environmentManaged
}

func (g *GoogleDrive) SaveClient(source io.Reader) error {
	if g.environmentManaged {
		return errors.New("Google Drive is managed by the server environment")
	}
	downloaded, err := parseDownloadedGoogleClient(source)
	if err != nil {
		return err
	}
	if !slices.Contains(downloaded.Web.RedirectURIs, g.config.RedirectURL) {
		return fmt.Errorf("add %s as an authorized redirect URI in Google, then download the client JSON again", g.config.RedirectURL)
	}
	client := storedGoogleClient{
		ClientID:     strings.TrimSpace(downloaded.Web.ClientID),
		ClientSecret: strings.TrimSpace(downloaded.Web.ClientSecret),
	}
	if err := validateGoogleClient(client); err != nil {
		return err
	}
	if !validInstallationID(g.config.InstallationID) {
		return errors.New("Google Drive installation ID is invalid")
	}
	credentials, err := readGoogleCredentials(g.config.CredentialPath)
	if err != nil {
		return err
	}

	g.mu.Lock()
	defer g.mu.Unlock()
	if g.refreshToken != "" {
		return errors.New("disconnect Google Drive before replacing its OAuth client")
	}
	if err := writeGoogleClient(g.config.ClientConfigPath, client); err != nil {
		return fmt.Errorf("save Google OAuth client: %w", err)
	}
	g.config.ClientID, g.config.ClientSecret = client.ClientID, client.ClientSecret
	g.refreshToken = credentials.RefreshToken
	g.authState = ""
	return nil
}

func (g *GoogleDrive) RemoveClient() error {
	if g.environmentManaged {
		return errors.New("Google Drive is managed by the server environment")
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.refreshToken != "" {
		return errors.New("disconnect Google Drive before removing its OAuth client")
	}
	if err := os.Remove(g.config.ClientConfigPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove Google OAuth client: %w", err)
	}
	if err := securefile.SyncDirectory(filepath.Dir(g.config.ClientConfigPath)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("sync Google OAuth client directory: %w", err)
	}
	g.config.ClientID, g.config.ClientSecret = "", ""
	g.authState = ""
	return nil
}

func parseDownloadedGoogleClient(source io.Reader) (downloadedGoogleClient, error) {
	contents, err := io.ReadAll(io.LimitReader(source, maxGoogleClientFileBytes+1))
	if err != nil {
		return downloadedGoogleClient{}, fmt.Errorf("read Google OAuth client: %w", err)
	}
	if len(contents) > maxGoogleClientFileBytes {
		return downloadedGoogleClient{}, errors.New("Google OAuth client JSON is too large")
	}
	var downloaded downloadedGoogleClient
	if err := json.Unmarshal(contents, &downloaded); err != nil {
		return downloadedGoogleClient{}, errors.New("Google OAuth client JSON is invalid")
	}
	if downloaded.Web.ClientID == "" && downloaded.Web.ClientSecret == "" {
		return downloadedGoogleClient{}, errors.New("choose an OAuth client JSON for a Web application")
	}
	return downloaded, nil
}

func validateGoogleClient(client storedGoogleClient) error {
	client.ClientID = strings.TrimSpace(client.ClientID)
	client.ClientSecret = strings.TrimSpace(client.ClientSecret)
	if client.ClientID == "" || client.ClientSecret == "" {
		return errors.New("Google OAuth client ID and secret are required")
	}
	if len(client.ClientID) > 4096 || len(client.ClientSecret) > 4096 {
		return errors.New("Google OAuth client credentials are too long")
	}
	if strings.ContainsAny(client.ClientID, "\r\n") || strings.ContainsAny(client.ClientSecret, "\r\n") {
		return errors.New("Google OAuth client credentials must each be one line")
	}
	return nil
}

func readGoogleClient(path string) (storedGoogleClient, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return storedGoogleClient{}, nil
	}
	if err != nil {
		return storedGoogleClient{}, fmt.Errorf("inspect Google OAuth client: %w", err)
	}
	if !info.Mode().IsRegular() {
		return storedGoogleClient{}, errors.New("Google OAuth client is not a regular file")
	}
	if info.Size() > maxGoogleClientFileBytes {
		return storedGoogleClient{}, errors.New("Google OAuth client is too large")
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return storedGoogleClient{}, fmt.Errorf("secure Google OAuth client: %w", err)
	}
	contents, err := os.ReadFile(path)
	if err != nil {
		return storedGoogleClient{}, fmt.Errorf("read Google OAuth client: %w", err)
	}
	var client storedGoogleClient
	if err := json.Unmarshal(contents, &client); err != nil {
		return storedGoogleClient{}, fmt.Errorf("parse Google OAuth client: %w", err)
	}
	client.ClientID = strings.TrimSpace(client.ClientID)
	client.ClientSecret = strings.TrimSpace(client.ClientSecret)
	if err := validateGoogleClient(client); err != nil {
		return storedGoogleClient{}, fmt.Errorf("validate Google OAuth client: %w", err)
	}
	return client, nil
}

func writeGoogleClient(path string, client storedGoogleClient) error {
	contents, err := json.Marshal(client)
	if err != nil {
		return err
	}
	return securefile.Write(path, contents)
}
