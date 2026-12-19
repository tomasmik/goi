package backups

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/tomasmik/goi/internal/contextio"
)

const googleDriveScope = "https://www.googleapis.com/auth/drive.file"

const (
	backupProperty           = "goi_backup"
	installationProperty     = "goi_installation"
	remoteListPageLimit      = 10
	maxGoogleCredentialBytes = 16 << 10
)

type RemoteBackup struct {
	ID                  string            `json:"id"`
	Name                string            `json:"name"`
	Size                int64             `json:"size,string"`
	CreatedAt           time.Time         `json:"createdTime"`
	AppProperties       map[string]string `json:"appProperties"`
	CurrentInstallation bool              `json:"-"`
}

type DriveClient interface {
	Configured() bool
	Connected() bool
	AuthorizationURL() (string, error)
	Connect(context.Context, string, string) error
	Disconnect() error
	Upload(context.Context, string, string) (RemoteBackup, error)
	List(context.Context) ([]RemoteBackup, error)
	ListCurrent(context.Context) ([]RemoteBackup, error)
	Download(context.Context, string, io.Writer) error
	Delete(context.Context, string) error
}

// GoogleDriveConfig sets up Drive backups. A ClientID and ClientSecret from the
// server environment take precedence over the client saved at ClientConfigPath
// and cannot be changed in settings.
type GoogleDriveConfig struct {
	ClientID         string
	ClientSecret     string
	ClientConfigPath string
	RedirectURL      string
	CredentialPath   string
	InstallationID   string
	HTTPClient       *http.Client
	AuthURL          string
	TokenURL         string
	APIURL           string
	UploadURL        string
	Now              func() time.Time
}

type GoogleDrive struct {
	config             GoogleDriveConfig
	environmentManaged bool

	mu           sync.Mutex
	refreshToken string
	accessToken  string
	accessExpiry time.Time
	authState    string
	stateExpiry  time.Time
	folderMu     sync.Mutex
	folderID     string
}

func NewGoogleDrive(config GoogleDriveConfig) (*GoogleDrive, error) {
	if config.HTTPClient == nil {
		config.HTTPClient = &http.Client{Timeout: 30 * time.Minute}
	}
	if config.AuthURL == "" {
		config.AuthURL = "https://accounts.google.com/o/oauth2/v2/auth"
	}
	if config.TokenURL == "" {
		config.TokenURL = "https://oauth2.googleapis.com/token"
	}
	if config.APIURL == "" {
		config.APIURL = "https://www.googleapis.com/drive/v3"
	}
	if config.UploadURL == "" {
		config.UploadURL = "https://www.googleapis.com/upload/drive/v3"
	}
	if config.Now == nil {
		config.Now = time.Now
	}
	client := storedGoogleClient{ClientID: strings.TrimSpace(config.ClientID), ClientSecret: strings.TrimSpace(config.ClientSecret)}
	environmentManaged := client.ClientID != "" || client.ClientSecret != ""
	if environmentManaged {
		if err := validateGoogleClient(client); err != nil {
			return nil, fmt.Errorf("validate environment Google client: %w", err)
		}
	} else if config.ClientConfigPath != "" {
		var err error
		if client, err = readGoogleClient(config.ClientConfigPath); err != nil {
			return nil, err
		}
	}
	if client.ClientID != "" && !validInstallationID(config.InstallationID) {
		return nil, errors.New("Google Drive installation ID is invalid")
	}
	config.ClientID, config.ClientSecret = client.ClientID, client.ClientSecret
	drive := &GoogleDrive{config: config, environmentManaged: environmentManaged}
	if !drive.Configured() {
		return drive, nil
	}
	credentials, err := readGoogleCredentials(config.CredentialPath)
	if err != nil {
		return nil, err
	}
	drive.refreshToken = credentials.RefreshToken
	return drive, nil
}

var ErrDriveAuthorization = errors.New("Google Drive access expired or was revoked; reconnect Google Drive in backup settings")

func (g *GoogleDrive) Configured() bool {
	client := g.client()
	return client.ClientID != "" && client.ClientSecret != "" && g.config.RedirectURL != "" &&
		g.config.CredentialPath != "" && validInstallationID(g.config.InstallationID)
}

func (g *GoogleDrive) client() storedGoogleClient {
	g.mu.Lock()
	defer g.mu.Unlock()
	return storedGoogleClient{ClientID: g.config.ClientID, ClientSecret: g.config.ClientSecret}
}

func (g *GoogleDrive) Connected() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.refreshToken != ""
}

func (g *GoogleDrive) List(ctx context.Context) ([]RemoteBackup, error) {
	return g.list(ctx, "")
}

func (g *GoogleDrive) ListCurrent(ctx context.Context) ([]RemoteBackup, error) {
	return g.list(ctx, fmt.Sprintf(" and appProperties has { key='%s' and value='%s' }", installationProperty, g.config.InstallationID))
}

func (g *GoogleDrive) list(ctx context.Context, extraQuery string) ([]RemoteBackup, error) {
	query := fmt.Sprintf("trashed = false and appProperties has { key='%s' and value='1' }", backupProperty) + extraQuery
	values := url.Values{
		"q":        {query},
		"spaces":   {"drive"},
		"orderBy":  {"createdTime desc"},
		"pageSize": {"100"},
		"fields":   {"nextPageToken,files(id,name,size,createdTime,appProperties)"},
	}
	type listResponse struct {
		NextPageToken string         `json:"nextPageToken"`
		Files         []RemoteBackup `json:"files"`
	}
	files := make([]RemoteBackup, 0)
	for page := 0; page < remoteListPageLimit; page++ {
		requestURL := g.config.APIURL + "/files?" + values.Encode()
		response, err := g.send(ctx, http.MethodGet, requestURL, nil, nil)
		if err != nil {
			return nil, err
		}
		if response.StatusCode != http.StatusOK {
			return nil, googleResponseError(response, "list Google Drive backups")
		}
		var result listResponse
		if err := decodeGoogleJSON(response, &result); err != nil {
			return nil, err
		}
		files = append(files, result.Files...)
		if result.NextPageToken == "" {
			for index := range files {
				files[index].CurrentInstallation = files[index].AppProperties[installationProperty] == g.config.InstallationID
			}
			return files, nil
		}
		values.Set("pageToken", result.NextPageToken)
	}
	return nil, errors.New("Google Drive returned too many backup pages")
}

func (g *GoogleDrive) Download(ctx context.Context, id string, destination io.Writer) error {
	if !validDriveID(id) {
		return errors.New("invalid Google Drive file ID")
	}
	requestURL := g.config.APIURL + "/files/" + url.PathEscape(id) + "?alt=media"
	response, err := g.send(ctx, http.MethodGet, requestURL, nil, nil)
	if err != nil {
		return err
	}
	if response.StatusCode != http.StatusOK {
		return googleResponseError(response, "download Google Drive backup")
	}
	defer response.Body.Close()
	limited := &io.LimitedReader{R: response.Body, N: MaxBundleBytes + 1}
	written, err := contextio.Copy(ctx, destination, limited)
	if err != nil {
		return err
	}
	if written > MaxBundleBytes {
		return errors.New("Google Drive backup exceeds the size limit")
	}
	return nil
}

func (g *GoogleDrive) Delete(ctx context.Context, id string) error {
	if !validDriveID(id) {
		return errors.New("invalid Google Drive file ID")
	}
	requestURL := g.config.APIURL + "/files/" + url.PathEscape(id)
	response, err := g.send(ctx, http.MethodDelete, requestURL, nil, nil)
	if err != nil {
		return err
	}
	if response.StatusCode != http.StatusNoContent {
		return googleResponseError(response, "delete old Google Drive backup")
	}
	return response.Body.Close()
}

func (g *GoogleDrive) backupFolder(ctx context.Context) (string, error) {
	g.folderMu.Lock()
	defer g.folderMu.Unlock()
	if g.folderID != "" {
		return g.folderID, nil
	}
	query := fmt.Sprintf(
		"trashed = false and mimeType = 'application/vnd.google-apps.folder' and appProperties has { key='goi_type' and value='backup_folder' } and appProperties has { key='%s' and value='%s' }",
		installationProperty,
		g.config.InstallationID,
	)
	values := url.Values{
		"q":        {query},
		"spaces":   {"drive"},
		"pageSize": {"2"},
		"fields":   {"files(id)"},
	}
	requestURL := g.config.APIURL + "/files?" + values.Encode()
	response, err := g.send(ctx, http.MethodGet, requestURL, nil, nil)
	if err != nil {
		return "", err
	}
	if response.StatusCode != http.StatusOK {
		return "", googleResponseError(response, "find Google Drive backup folder")
	}
	var result struct {
		Files []struct {
			ID string `json:"id"`
		} `json:"files"`
	}
	if err := decodeGoogleJSON(response, &result); err != nil {
		return "", err
	}
	if len(result.Files) > 0 && validDriveID(result.Files[0].ID) {
		g.folderID = result.Files[0].ID
		return g.folderID, nil
	}
	metadata, err := json.Marshal(map[string]any{
		"name":     "Goi Backups",
		"mimeType": "application/vnd.google-apps.folder",
		"appProperties": map[string]string{
			"goi_type":           "backup_folder",
			installationProperty: g.config.InstallationID,
		},
	})
	if err != nil {
		return "", err
	}
	requestURL = g.config.APIURL + "/files?fields=id"
	response, err = g.send(ctx, http.MethodPost, requestURL, metadata, nil)
	if err != nil {
		return "", err
	}
	if response.StatusCode != http.StatusOK {
		return "", googleResponseError(response, "create Google Drive backup folder")
	}
	var folder struct {
		ID string `json:"id"`
	}
	if err := decodeGoogleJSON(response, &folder); err != nil {
		return "", err
	}
	if !validDriveID(folder.ID) {
		return "", errors.New("Google Drive returned an invalid folder ID")
	}
	g.folderID = folder.ID
	return g.folderID, nil
}

func (g *GoogleDrive) clearBackupFolder(folderID string) {
	g.folderMu.Lock()
	if g.folderID == folderID {
		g.folderID = ""
	}
	g.folderMu.Unlock()
}

// send makes an authorized Drive API request. A JSON body is resent on the
// retry after an expired access token.
func (g *GoogleDrive) send(ctx context.Context, method, requestURL string, jsonBody []byte, header http.Header) (*http.Response, error) {
	for attempt := 0; ; attempt++ {
		token, err := g.accessTokenFor(ctx)
		if err != nil {
			return nil, err
		}
		var body io.Reader
		if jsonBody != nil {
			body = bytes.NewReader(jsonBody)
		}
		request, err := http.NewRequestWithContext(ctx, method, requestURL, body)
		if err != nil {
			return nil, err
		}
		for key, values := range header {
			request.Header[key] = values
		}
		request.Header.Set("Authorization", "Bearer "+token)
		if jsonBody != nil {
			request.Header.Set("Content-Type", "application/json; charset=UTF-8")
		}
		response, err := g.config.HTTPClient.Do(request)
		if err != nil || response.StatusCode != http.StatusUnauthorized || attempt == 1 {
			return response, err
		}
		response.Body.Close()
		g.invalidateAccessToken()
	}
}

func googleResponseError(response *http.Response, action string) error {
	defer response.Body.Close()
	contents, _ := io.ReadAll(io.LimitReader(response.Body, 64<<10))
	var result struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal(contents, &result)
	if result.Error.Message == "" {
		result.Error.Message = http.StatusText(response.StatusCode)
	}
	return fmt.Errorf("%s: %s", action, result.Error.Message)
}

func decodeGoogleJSON(response *http.Response, destination any) error {
	defer response.Body.Close()
	decoder := json.NewDecoder(io.LimitReader(response.Body, 1<<20))
	if err := decoder.Decode(destination); err != nil {
		return fmt.Errorf("decode Google response: %w", err)
	}
	return nil
}

func validDriveID(id string) bool {
	if len(id) < 1 || len(id) > 200 {
		return false
	}
	for _, character := range id {
		if (character >= 'a' && character <= 'z') || (character >= 'A' && character <= 'Z') ||
			(character >= '0' && character <= '9') || character == '-' || character == '_' {
			continue
		}
		return false
	}
	return true
}
