package clientutil

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
)

var ErrContentTooLarge = errors.New("content exceeds the size limit")

// Bearer returns a copy of request that carries token only if it goes to origin (scheme://host), redirects included.
func Bearer(request *http.Request, origin, token string) *http.Request {
	request = request.Clone(request.Context())
	if token != "" && request.URL.Scheme+"://"+request.URL.Host == origin {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	return request
}

func Get(ctx context.Context, client *http.Client, location string, limit int64) ([]byte, error) {
	var data bytes.Buffer
	if err := Download(ctx, client, location, limit, &data); err != nil {
		return nil, err
	}
	return data.Bytes(), nil
}

func Download(ctx context.Context, client *http.Client, location string, limit int64, destination io.Writer) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, location, nil)
	if err != nil {
		return err
	}
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s: HTTP %d", location, response.StatusCode)
	}
	if err := CopyLimited(destination, response.Body, limit); err != nil {
		return fmt.Errorf("GET %s: %w", location, err)
	}
	return nil
}

func ReadLimited(reader io.Reader, limit int64) ([]byte, error) {
	var data bytes.Buffer
	if err := CopyLimited(&data, reader, limit); err != nil {
		return nil, err
	}
	return data.Bytes(), nil
}

func CopyLimited(writer io.Writer, reader io.Reader, limit int64) error {
	copied, err := io.Copy(writer, io.LimitReader(reader, limit+1))
	if err == nil && copied > limit {
		return ErrContentTooLarge
	}
	return err
}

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
