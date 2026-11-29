package clientutil

import (
	"context"
	"fmt"
	"io"
	"net/http"
)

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
	var data []byte
	err := get(ctx, client, location, func(body io.Reader) error {
		var err error
		data, err = ReadLimited(body, limit)
		return err
	})
	return data, err
}

// GetTo copies the 200 response to dst and returns ErrContentTooLarge if it exceeds limit.
// On error dst may contain up to limit+1 bytes of the response.
func GetTo(ctx context.Context, client *http.Client, location string, dst io.Writer, limit int64) (int64, error) {
	var n int64
	err := get(ctx, client, location, func(body io.Reader) error {
		var err error
		n, err = io.Copy(dst, io.LimitReader(body, limit+1))
		if err == nil && n > limit {
			return ErrContentTooLarge
		}
		return err
	})
	return n, err
}

func get(ctx context.Context, client *http.Client, location string, read func(io.Reader) error) error {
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
	if err := read(response.Body); err != nil {
		return fmt.Errorf("GET %s: %w", location, err)
	}
	return nil
}
