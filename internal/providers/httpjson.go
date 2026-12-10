package providers

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
)

// errNotFound is returned by getJSON for a 404 answer.
var errNotFound = fmt.Errorf("not found")

// getJSON sends a GET request and decodes a 200 answer into out. It returns
// errNotFound for 404 and an error for every other status.
func getJSON(ctx context.Context, client *http.Client, url string, header http.Header, out any) (http.Header, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	for k, v := range header {
		req.Header[k] = v
	}
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		_, _ = io.Copy(io.Discard, resp.Body)
		return resp.Header, errNotFound
	case resp.StatusCode != http.StatusOK:
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return resp.Header, fmt.Errorf("GET %s: %s: %s", req.URL.Path, resp.Status, body)
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return resp.Header, fmt.Errorf("GET %s: decode: %w", req.URL.Path, err)
	}
	return resp.Header, nil
}
