package clientutil

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"

	"golang.org/x/term"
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

// Get reads at most limit bytes of the 200 response to a GET of location.
func Get(ctx context.Context, client *http.Client, location string, limit int64) ([]byte, error) {
	var data bytes.Buffer
	if err := Download(ctx, client, location, limit, &data); err != nil {
		return nil, err
	}
	return data.Bytes(), nil
}

// Download copies at most limit bytes of the 200 response to a GET of location into destination.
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

// CopyLimited copies reader into writer, refusing more than limit bytes.
func CopyLimited(writer io.Writer, reader io.Reader, limit int64) error {
	copied, err := io.Copy(writer, io.LimitReader(reader, limit+1))
	if err == nil && copied > limit {
		return ErrContentTooLarge
	}
	return err
}

func IsFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

func LexicallyInside(path, root string) bool {
	relative, err := filepath.Rel(root, path)
	return err == nil && filepath.IsLocal(relative)
}

// PathInside reports whether path is dir or lies under it, once both have their symlinks resolved.
func PathInside(path, dir string) bool {
	if real, err := filepath.EvalSymlinks(path); err == nil {
		path = real
	}
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		dir = real
	}
	return LexicallyInside(path, dir)
}

// Relative is path relative to the working directory when that is shorter to read.
func Relative(path string) string {
	if working, err := os.Getwd(); err == nil {
		if rel, err := filepath.Rel(working, path); err == nil && filepath.IsLocal(rel) {
			return rel
		}
	}
	return path
}

// ProjectFile returns holon.yaml or holon.yml in dir, or "" when neither exists.
func ProjectFile(dir string) string {
	for _, name := range []string{"holon.yaml", "holon.yml"} {
		if _, err := os.Lstat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
			return filepath.Join(dir, name)
		}
	}
	return ""
}

func TerminalFile(stream any) (*os.File, bool) {
	file, ok := stream.(*os.File)
	return file, ok && term.IsTerminal(int(file.Fd()))
}
