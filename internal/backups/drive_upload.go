package backups

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
)

func (g *GoogleDrive) Upload(ctx context.Context, path, name string) (RemoteBackup, error) {
	if !validLocalName(name) {
		return RemoteBackup{}, errors.New("invalid Google Drive backup filename")
	}
	file, err := os.Open(path)
	if err != nil {
		return RemoteBackup{}, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return RemoteBackup{}, err
	}
	if !info.Mode().IsRegular() || info.Size() < 1 {
		return RemoteBackup{}, errors.New("Google Drive backup is not a non-empty regular file")
	}
	return g.uploadFile(ctx, file, info.Size(), name, true)
}

func (g *GoogleDrive) uploadFile(ctx context.Context, file *os.File, size int64, name string, retryStaleFolder bool) (RemoteBackup, error) {
	folderID, err := g.backupFolder(ctx)
	if err != nil {
		return RemoteBackup{}, err
	}
	metadata := map[string]any{
		"name":     name,
		"mimeType": "application/zip",
		"parents":  []string{folderID},
		"appProperties": map[string]string{
			backupProperty:       "1",
			installationProperty: g.config.InstallationID,
			"format":             "1",
		},
	}
	body, err := json.Marshal(metadata)
	if err != nil {
		return RemoteBackup{}, err
	}
	requestURL := g.config.UploadURL + "/files?uploadType=resumable&fields=id,name,size,createdTime"
	response, err := g.send(ctx, http.MethodPost, requestURL, body, http.Header{
		"X-Upload-Content-Type":   {"application/zip"},
		"X-Upload-Content-Length": {strconv.FormatInt(size, 10)},
	})
	if err != nil {
		return RemoteBackup{}, err
	}
	location := response.Header.Get("Location")
	if response.StatusCode != http.StatusOK || location == "" {
		if retryStaleFolder && response.StatusCode == http.StatusNotFound {
			response.Body.Close()
			g.clearBackupFolder(folderID)
			return g.uploadFile(ctx, file, size, name, false)
		}
		return RemoteBackup{}, googleResponseError(response, "start Google Drive upload")
	}
	response.Body.Close()
	return g.uploadContent(ctx, location, file, size)
}

func (g *GoogleDrive) uploadContent(ctx context.Context, sessionURL string, file *os.File, size int64) (RemoteBackup, error) {
	offset := int64(0)
	for attempt := 0; attempt < 4; attempt++ {
		if _, err := file.Seek(offset, io.SeekStart); err != nil {
			return RemoteBackup{}, err
		}
		token, err := g.accessTokenFor(ctx)
		if err != nil {
			return RemoteBackup{}, err
		}
		length := size - offset
		request, err := http.NewRequestWithContext(ctx, http.MethodPut, sessionURL, io.NewSectionReader(file, offset, length))
		if err != nil {
			return RemoteBackup{}, err
		}
		request.ContentLength = length
		request.Header.Set("Authorization", "Bearer "+token)
		request.Header.Set("Content-Type", "application/zip")
		request.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", offset, size-1, size))
		response, err := g.config.HTTPClient.Do(request)
		if err != nil {
			newOffset, completed, statusErr := g.queryUpload(ctx, sessionURL, size)
			if statusErr == nil && completed != nil {
				return *completed, nil
			}
			if statusErr == nil && newOffset >= offset && newOffset < size {
				offset = newOffset
			}
			continue
		}
		if response.StatusCode == http.StatusOK || response.StatusCode == http.StatusCreated {
			return decodeCompletedUpload(response)
		}
		if response.StatusCode == http.StatusUnauthorized {
			response.Body.Close()
			g.invalidateAccessToken()
			continue
		}
		if response.StatusCode == 308 {
			newOffset := int64(0)
			var err error
			if received := response.Header.Get("Range"); received != "" {
				newOffset, err = uploadOffset(received)
			}
			response.Body.Close()
			if err != nil || newOffset < offset || newOffset > size {
				return RemoteBackup{}, errors.New("Google Drive returned an invalid upload position")
			}
			if newOffset == size {
				_, completed, err := g.queryUpload(ctx, sessionURL, size)
				if err != nil || completed == nil {
					return RemoteBackup{}, errors.New("Google Drive did not confirm the completed upload")
				}
				return *completed, nil
			}
			offset = newOffset
			continue
		}
		if response.StatusCode >= 500 {
			response.Body.Close()
			newOffset, completed, err := g.queryUpload(ctx, sessionURL, size)
			if err == nil && completed != nil {
				return *completed, nil
			}
			if err == nil && newOffset >= offset && newOffset < size {
				offset = newOffset
				continue
			}
			return RemoteBackup{}, errors.New("Google Drive upload was interrupted; the local backup was kept")
		}
		return RemoteBackup{}, googleResponseError(response, "upload Google Drive backup")
	}
	return RemoteBackup{}, errors.New("Google Drive upload was interrupted; the local backup was kept")
}

func (g *GoogleDrive) queryUpload(ctx context.Context, sessionURL string, size int64) (int64, *RemoteBackup, error) {
	token, err := g.accessTokenFor(ctx)
	if err != nil {
		return 0, nil, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPut, sessionURL, http.NoBody)
	if err != nil {
		return 0, nil, err
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Content-Range", fmt.Sprintf("bytes */%d", size))
	request.ContentLength = 0
	response, err := g.config.HTTPClient.Do(request)
	if err != nil {
		return 0, nil, err
	}
	if response.StatusCode == http.StatusOK || response.StatusCode == http.StatusCreated {
		completed, err := decodeCompletedUpload(response)
		if err != nil {
			return 0, nil, err
		}
		return size, &completed, nil
	}
	defer response.Body.Close()
	if response.StatusCode != 308 {
		return 0, nil, fmt.Errorf("upload status returned HTTP %d", response.StatusCode)
	}
	if response.Header.Get("Range") == "" {
		return 0, nil, nil
	}
	offset, err := uploadOffset(response.Header.Get("Range"))
	return offset, nil, err
}

func decodeCompletedUpload(response *http.Response) (RemoteBackup, error) {
	var completed RemoteBackup
	if err := decodeGoogleJSON(response, &completed); err != nil {
		return RemoteBackup{}, err
	}
	if !validDriveID(completed.ID) {
		return RemoteBackup{}, errors.New("Google Drive returned an invalid backup file ID")
	}
	return completed, nil
}

func uploadOffset(value string) (int64, error) {
	const prefix = "bytes=0-"
	if !strings.HasPrefix(value, prefix) {
		return 0, errors.New("missing upload range")
	}
	last, err := strconv.ParseInt(strings.TrimPrefix(value, prefix), 10, 64)
	if err != nil || last < 0 {
		return 0, errors.New("invalid upload range")
	}
	return last + 1, nil
}
