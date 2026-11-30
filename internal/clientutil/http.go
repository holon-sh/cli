package clientutil

import (
	"bytes"
	"cmp"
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
	if copied, err := io.Copy(destination, io.LimitReader(response.Body, limit+1)); err != nil || copied > limit {
		return fmt.Errorf("GET %s: %w", location, cmp.Or(err, ErrContentTooLarge))
	}
	return nil
}
