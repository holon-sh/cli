package installation

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/holon-sh/protocol"
	"github.com/holon-sh/protocol/runtimecontract"
)

type githubIdentity struct{ url, token string }

func (m *Client) githubAssertion(ctx context.Context) (string, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, m.github.url+"&audience="+url.QueryEscape(m.info.OAuth.Issuer), nil)
	if err != nil {
		return "", err
	}
	request.Header.Set(protocol.HeaderAuthorization, "Bearer "+m.github.token)
	status, body, err := m.identityRequest(request)
	var issued struct{ Value string }
	if err != nil || status != http.StatusOK || json.Unmarshal(body, &issued) != nil || issued.Value == "" {
		return "", fmt.Errorf("GitHub Actions issued no identity token: %w", cmp.Or(ctx.Err(), err, fmt.Errorf("HTTP %d", status)))
	}
	return issued.Value, nil
}

func (m *Client) githubRefused(assertion string) error {
	var claims struct{ Sub string }
	_ = runtimecontract.DecodeContextClaims(assertion, &claims)
	host := strings.TrimPrefix(m.client.baseURL, protocol.HTTPSPrefix)
	link := "https://holonlabs.io/cloud/?" + url.Values{"connect": {host}, "subject": {claims.Sub}}.Encode()
	return fmt.Errorf("%s does not trust GitHub Actions subject %s; connect it at %s", host, claims.Sub, link)
}
