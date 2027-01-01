package clientutil

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
)

var ErrContentTooLarge = errors.New("content exceeds the size limit")

type RoundTripFunc func(*http.Request) (*http.Response, error)

func (f RoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Bearer returns a copy of request that carries token only if it goes to origin (scheme://host), redirects included.
func Bearer(request *http.Request, origin, token string) *http.Request {
	request = request.Clone(request.Context())
	if token != "" && request.URL.Scheme+"://"+request.URL.Host == origin {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	return request
}

// Get reads at most limit bytes of the 200 response to a GET of location.
func Get(ctx context.Context, client *http.Client, location string, limit int64) ([]byte, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, location, nil)
	if err != nil {
		return nil, err
	}
	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: HTTP %d", location, response.StatusCode)
	}
	data, err := ReadLimited(response.Body, limit)
	if err != nil {
		return nil, fmt.Errorf("GET %s: %w", location, err)
	}
	return data, nil
}

// SendJSON sends body to location with token, and reads the JSON of the 200 response into result.
func SendJSON(ctx context.Context, client *http.Client, method, location, token string, body []byte, result any) error {
	request, err := http.NewRequestWithContext(ctx, method, location, bytes.NewReader(body))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	data, err := ReadLimited(response.Body, 1<<20)
	if err == nil && response.StatusCode != http.StatusOK {
		err = fmt.Errorf("HTTP %d: %s", response.StatusCode, bytes.TrimSpace(data))
	}
	if err == nil {
		err = json.Unmarshal(data, result)
	}
	if err != nil {
		return fmt.Errorf("%s %s: %w", method, location, err)
	}
	return nil
}

// GitHubToken returns the identity token for audience that GitHub Actions issues to the job this runs in.
func GitHubToken(ctx context.Context, client *http.Client, audience string) (string, error) {
	endpoint := os.Getenv("ACTIONS_ID_TOKEN_REQUEST_URL")
	if endpoint == "" {
		return "", errors.New("GitHub Actions issues an identity token only to a job with the permission id-token: write")
	}
	var issued struct{ Value string }
	err := SendJSON(ctx, client, http.MethodGet, endpoint+"&audience="+url.QueryEscape(audience), os.Getenv("ACTIONS_ID_TOKEN_REQUEST_TOKEN"), nil, &issued)
	if err != nil || issued.Value == "" {
		return "", fmt.Errorf("GitHub Actions issued no identity token: %w", cmp.Or(err, errors.New("its answer has none")))
	}
	return issued.Value, nil
}

func ReadLimited(reader io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(reader, limit+1))
	if err == nil && int64(len(data)) > limit {
		return nil, ErrContentTooLarge
	}
	return data, err
}

func ReadRegularFile(p, label string, limit int64) ([]byte, error) {
	info, err := os.Lstat(p)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", label, err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s must be a regular file, not a symlink or directory: %s", label, p)
	}
	file, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return ReadLimited(file, limit)
}

// PathInside reports whether path is dir or lies under it, once both have their symlinks resolved.
func PathInside(path, dir string) bool {
	if real, err := filepath.EvalSymlinks(path); err == nil {
		path = real
	}
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		dir = real
	}
	relative, err := filepath.Rel(dir, path)
	return err == nil && filepath.IsLocal(relative)
}
