package backups

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tomasmik/goi/internal/securefile"
)

type storedGoogleCredentials struct {
	RefreshToken string `json:"refresh_token"`
}

type googleTokenResponse struct {
	AccessToken  string `json:"access_token"`
	ExpiresIn    int64  `json:"expires_in"`
	RefreshToken string `json:"refresh_token"`
	Error        string `json:"error"`
	Description  string `json:"error_description"`
}

func (g *GoogleDrive) AuthorizationURL() (string, error) {
	if !g.Configured() {
		return "", errors.New("Google Drive is not configured")
	}
	stateBytes := make([]byte, 32)
	if _, err := rand.Read(stateBytes); err != nil {
		return "", fmt.Errorf("create OAuth state: %w", err)
	}
	state := base64.RawURLEncoding.EncodeToString(stateBytes)
	g.mu.Lock()
	g.authState = state
	g.stateExpiry = g.config.Now().Add(10 * time.Minute)
	g.mu.Unlock()
	values := url.Values{
		"client_id":              {g.client().ClientID},
		"redirect_uri":           {g.config.RedirectURL},
		"response_type":          {"code"},
		"scope":                  {googleDriveScope},
		"access_type":            {"offline"},
		"include_granted_scopes": {"true"},
		"prompt":                 {"consent"},
		"state":                  {state},
	}
	return g.config.AuthURL + "?" + values.Encode(), nil
}

func (g *GoogleDrive) Connect(ctx context.Context, state, code string) error {
	if !g.Configured() {
		return errors.New("Google Drive is not configured")
	}
	g.mu.Lock()
	wantState := g.authState
	stateExpiry := g.stateExpiry
	g.authState = ""
	g.stateExpiry = time.Time{}
	g.mu.Unlock()
	if wantState == "" || g.config.Now().After(stateExpiry) || subtle.ConstantTimeCompare([]byte(state), []byte(wantState)) != 1 {
		return errors.New("Google authorization expired; start the connection again")
	}
	code = strings.TrimSpace(code)
	if code == "" {
		return errors.New("Google did not return an authorization code")
	}
	client := g.client()
	values := url.Values{
		"client_id":     {client.ClientID},
		"client_secret": {client.ClientSecret},
		"code":          {code},
		"grant_type":    {"authorization_code"},
		"redirect_uri":  {g.config.RedirectURL},
	}
	token, err := g.exchangeToken(ctx, values)
	if err != nil {
		return err
	}
	if token.RefreshToken == "" {
		return errors.New("Google did not return offline access; reconnect and grant access")
	}
	if err := writeGoogleCredentials(g.config.CredentialPath, storedGoogleCredentials{RefreshToken: token.RefreshToken}); err != nil {
		return fmt.Errorf("save Google Drive credentials: %w", err)
	}
	g.mu.Lock()
	g.refreshToken = token.RefreshToken
	g.accessToken = token.AccessToken
	g.accessExpiry = g.config.Now().Add(time.Duration(token.ExpiresIn) * time.Second)
	g.mu.Unlock()
	g.folderMu.Lock()
	g.folderID = ""
	g.folderMu.Unlock()
	return nil
}

func (g *GoogleDrive) Disconnect() error {
	g.mu.Lock()
	if g.config.CredentialPath != "" {
		if err := os.Remove(g.config.CredentialPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			g.mu.Unlock()
			return fmt.Errorf("remove Google Drive credentials: %w", err)
		}
		if err := securefile.SyncDirectory(filepath.Dir(g.config.CredentialPath)); err != nil && !errors.Is(err, os.ErrNotExist) {
			g.mu.Unlock()
			return fmt.Errorf("sync Google Drive credential directory: %w", err)
		}
	}
	g.refreshToken = ""
	g.accessToken = ""
	g.accessExpiry = time.Time{}
	g.mu.Unlock()
	g.folderMu.Lock()
	g.folderID = ""
	g.folderMu.Unlock()
	return nil
}

func (g *GoogleDrive) accessTokenFor(ctx context.Context) (string, error) {
	g.mu.Lock()
	if g.accessToken != "" && g.config.Now().Add(time.Minute).Before(g.accessExpiry) {
		token := g.accessToken
		g.mu.Unlock()
		return token, nil
	}
	refreshToken := g.refreshToken
	g.mu.Unlock()
	if refreshToken == "" {
		return "", errors.New("Google Drive is not connected")
	}
	client := g.client()
	values := url.Values{
		"client_id":     {client.ClientID},
		"client_secret": {client.ClientSecret},
		"refresh_token": {refreshToken},
		"grant_type":    {"refresh_token"},
	}
	token, err := g.exchangeToken(ctx, values)
	if err != nil {
		return "", err
	}
	g.mu.Lock()
	if g.refreshToken != refreshToken {
		g.mu.Unlock()
		return "", errors.New("Google Drive was disconnected while authorization was refreshing")
	}
	g.accessToken = token.AccessToken
	g.accessExpiry = g.config.Now().Add(time.Duration(token.ExpiresIn) * time.Second)
	g.mu.Unlock()
	return token.AccessToken, nil
}

func (g *GoogleDrive) exchangeToken(ctx context.Context, values url.Values) (googleTokenResponse, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, g.config.TokenURL, strings.NewReader(values.Encode()))
	if err != nil {
		return googleTokenResponse{}, err
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response, err := g.config.HTTPClient.Do(request)
	if err != nil {
		return googleTokenResponse{}, fmt.Errorf("request Google access token: %w", err)
	}
	var token googleTokenResponse
	if err := decodeGoogleJSON(response, &token); err != nil {
		return googleTokenResponse{}, err
	}
	if token.Error == "invalid_grant" && values.Get("grant_type") == "refresh_token" {
		return googleTokenResponse{}, ErrDriveAuthorization
	}
	if response.StatusCode != http.StatusOK || token.AccessToken == "" || token.ExpiresIn < 1 {
		message := token.Description
		if message == "" {
			message = token.Error
		}
		if message == "" {
			message = fmt.Sprintf("HTTP %d", response.StatusCode)
		}
		return googleTokenResponse{}, fmt.Errorf("Google authorization failed: %s", message)
	}
	return token, nil
}

func (g *GoogleDrive) invalidateAccessToken() {
	g.mu.Lock()
	g.accessToken = ""
	g.accessExpiry = time.Time{}
	g.mu.Unlock()
}

func readGoogleCredentials(path string) (storedGoogleCredentials, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return storedGoogleCredentials{}, nil
	}
	if err != nil {
		return storedGoogleCredentials{}, fmt.Errorf("inspect Google Drive credentials: %w", err)
	}
	if !info.Mode().IsRegular() {
		return storedGoogleCredentials{}, errors.New("Google Drive credentials are not a regular file")
	}
	if info.Size() > maxGoogleCredentialBytes {
		return storedGoogleCredentials{}, errors.New("Google Drive credential file is too large")
	}
	if info.Mode().Perm() != 0o600 {
		if err := os.Chmod(path, 0o600); err != nil {
			return storedGoogleCredentials{}, fmt.Errorf("secure Google Drive credentials: %w", err)
		}
	}
	contents, err := os.ReadFile(path)
	if err != nil {
		return storedGoogleCredentials{}, fmt.Errorf("read Google Drive credentials: %w", err)
	}
	if len(contents) > maxGoogleCredentialBytes {
		return storedGoogleCredentials{}, errors.New("Google Drive credential file is too large")
	}
	var credentials storedGoogleCredentials
	if err := json.Unmarshal(contents, &credentials); err != nil {
		return storedGoogleCredentials{}, fmt.Errorf("parse Google Drive credentials: %w", err)
	}
	return credentials, nil
}

func writeGoogleCredentials(path string, credentials storedGoogleCredentials) error {
	contents, err := json.Marshal(credentials)
	if err != nil {
		return err
	}
	if len(contents) > maxGoogleCredentialBytes {
		return errors.New("Google Drive credentials are too large")
	}
	return securefile.Write(path, contents)
}
