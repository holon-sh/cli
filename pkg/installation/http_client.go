package installation

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"

	bridgeproxy "github.com/holon-sh/mcp-bridge/proxy"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"k8s.io/utils/ptr"

	"github.com/holon-sh/cli/internal/clientutil"
	"github.com/holon-sh/cli/pkg/typegen"
	"github.com/holon-sh/protocol"
)

const (
	defaultHTTPTimeout = 15 * time.Second
	maxHTTPBody        = 512 << 10
	maxRequestBody     = 64 << 10
	maxInfoField       = 4096
)

var (
	errInvalidIssuer     = errors.New("invalid issuer")
	errMalformedResponse = errors.New("malformed response")
)

type apiRequest struct {
	Host        protocol.Host
	Token       string
	Stream      io.Writer
	Body        io.Reader
	ContentType string
}

type httpError struct {
	StatusCode                        int
	Code, Message, Output, MovedTo    string
}

func (e *httpError) Error() string {
	text := fmt.Sprintf("control API request returned status %d", e.StatusCode)
	if e.Code != "" {
		text += strings.TrimSuffix(fmt.Sprintf(" (%s): %s", e.Code, e.Message), ": ")
	}
	return text
}

func noRedirectClient(transport *http.Client) *http.Client {
	client := *cmp.Or(transport, http.DefaultClient)
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &client
}

func (m *Client) send(ctx context.Context, path string, request apiRequest, result any) error {
	client, method, timeout := *m.httpClient, http.MethodGet, defaultHTTPTimeout
	if request.Body != nil {
		method, client.Timeout, timeout = http.MethodPost, 0, 5*time.Minute
	} else if request.Stream != nil {
		client.Timeout, timeout = 0, 0
	}
	reqCtx := ctx
	if timeout > 0 {
		var cancel context.CancelFunc
		reqCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	origin, _ := protocol.HostOrigin(m.origin, request.Host, "")
	req, err := http.NewRequestWithContext(reqCtx, method, origin+path, request.Body)
	if err != nil {
		return err
	}
	if request.ContentType != "" {
		req.Header.Set(protocol.HeaderContentType, request.ContentType)
	}
	if m.info.Installation.UID != "" {
		req.Header.Set(protocol.HeaderInstallationUID, m.info.Installation.UID)
	}
	response, err := client.Do(clientutil.Bearer(req, origin, request.Token))
	if err != nil {
		return cmp.Or(reqCtx.Err(), err)
	}
	defer response.Body.Close()
	if request.Stream != nil && response.StatusCode == http.StatusOK {
		if mediaType, _, err := mime.ParseMediaType(response.Header.Get(protocol.HeaderContentType)); err != nil || mediaType != "text/plain" {
			return errMalformedResponse
		}
		_, err = io.Copy(request.Stream, response.Body)
		return err
	}
	data, err := readResponseBody(response, req.URL.Host, request.Token, maxHTTPBody)
	if err != nil {
		return err
	}
	if result != nil && json.Unmarshal(data, result) != nil {
		return errMalformedResponse
	}
	return nil
}

func readResponseBody(response *http.Response, requestHost, token string, limit int64) ([]byte, error) {
	data, err := clientutil.ReadLimited(response.Body, limit)
	if err != nil {
		if errors.Is(err, clientutil.ErrContentTooLarge) || requestHost == "" {
			return nil, err
		}
		return nil, errMalformedResponse
	}
	if response.StatusCode >= http.StatusOK && response.StatusCode < http.StatusMultipleChoices {
		return data, nil
	}
	code, message := responseError(data, token, response.StatusCode)
	failure := &httpError{StatusCode: response.StatusCode, Code: code, Message: message}
	var printed struct{ Output string }
	if message != "" && json.Unmarshal(data, &printed) == nil && (token == "" || !strings.Contains(printed.Output, token)) {
		failure.Output = printed.Output
	}
	if requestHost != "" && (response.StatusCode == http.StatusMovedPermanently || response.StatusCode == http.StatusPermanentRedirect) {
		if location, err := response.Location(); err == nil && location.Host != requestHost {
			failure.MovedTo, _ = protocol.CanonicalOrigin("https://" + location.Host)
		}
	}
	return nil, failure
}

func (m *Client) Call(ctx context.Context, host protocol.Host, tool string, input, output any) error {
	token, err := m.bearerToken(ctx, "")
	if err != nil {
		return err
	}
	origin, _ := protocol.HostOrigin(m.origin, host, "")
	data, err := json.Marshal(input)
	if err != nil {
		return err
	}
	if len(data) > maxRequestBody {
		return clientutil.ErrContentTooLarge
	}
	timeout := defaultHTTPTimeout
	if tool == protocol.ToolCreateSession || tool == protocol.ToolUpdateSession || tool == protocol.ToolDeleteSession {
		timeout = 5 * time.Minute
	} else if request, ok := input.(protocol.GetSessionRequest); ok && request.Revision != "" {
		timeout = max(timeout, sessionWait+15*time.Second)
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	client := *m.httpClient
	client.Transport = &controlTransport{base: cmp.Or(client.Transport, http.DefaultTransport), origin: origin, token: token, installation: m.info.Installation.UID}
	session, err := mcp.NewClient(&mcp.Implementation{Name: "holon", Version: "cli"}, nil).Connect(ctx,
		&mcp.StreamableClientTransport{Endpoint: origin + protocol.MCPPath, HTTPClient: &client, DisableStandaloneSSE: true},
		&mcp.ClientSessionOptions{ProtocolVersion: bridgeproxy.CurrentVersion})
	if err != nil {
		return err
	}
	defer func() { _ = session.Close() }()
	result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: json.RawMessage(data)})
	if err != nil {
		return err
	}
	encoded, err := json.Marshal(result.StructuredContent)
	if err != nil || string(encoded) == "null" {
		return errMalformedResponse
	}
	if result.IsError {
		if code, message := responseError(encoded, token, http.StatusBadRequest); code != "" {
			return &protocol.Error{Code: code, Message: message}
		}
		return errors.New("control tool rejected the request")
	}
	if output != nil {
		if err := json.Unmarshal(encoded, output); err != nil {
			return fmt.Errorf("%w: %w", errMalformedResponse, err)
		}
	}
	return nil
}

type controlTransport struct {
	base                        http.RoundTripper
	origin, token, installation string
}

func (t *controlTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	request = clientutil.Bearer(request, t.origin, t.token)
	request.Header.Set(protocol.HeaderInstallationUID, t.installation)
	response, err := t.base.RoundTrip(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	data, err := readResponseBody(response, "", t.token, 2*typegen.MaxContractBytes+maxHTTPBody)
	if err != nil {
		return nil, err
	}
	response.Body = io.NopCloser(bytes.NewReader(data))
	return response, nil
}

var errorStatuses = map[string]int{
	"not_found": http.StatusNotFound, "forbidden": http.StatusForbidden, "invalid_request": http.StatusBadRequest,
	"conflict": http.StatusConflict, "baseline_unknown": http.StatusConflict,
	"precondition_failed": http.StatusPreconditionFailed, "precondition_required": http.StatusPreconditionRequired,
}

func HTTPStatus(err error) int {
	if failure, ok := errors.AsType[*protocol.Error](err); ok {
		return cmp.Or(errorStatuses[failure.Code], http.StatusServiceUnavailable)
	}
	failure, _ := errors.AsType[*httpError](err)
	return ptr.Deref(failure, httpError{}).StatusCode
}

func resumable(err error) bool {
	if status := HTTPStatus(err); status != 0 {
		return status >= http.StatusInternalServerError
	}
	return !errors.Is(err, errMalformedResponse) && !errors.Is(err, clientutil.ErrContentTooLarge)
}

func responseError(data []byte, token string, status int) (string, string) {
	var value protocol.ErrorResponse
	if json.Unmarshal(data, &value) != nil || value.Error.Code == "" || len(value.Error.Code) > 128 ||
		strings.Trim(value.Error.Code, "abcdefghijklmnopqrstuvwxyz0123456789_-") != "" {
		return "", ""
	}
	message := value.Error.Message
	if status < http.StatusBadRequest || status >= http.StatusInternalServerError ||
		strings.ContainsFunc(message, unicode.IsControl) || token != "" && strings.Contains(message, token) {
		message = ""
	}
	return value.Error.Code, message
}

func (m *Client) fetchInfo(ctx context.Context) (protocol.Info, error) {
	var info protocol.Info
	if err := m.send(ctx, protocol.APIPathInfo, apiRequest{Host: protocol.BaseHost}, &info); err != nil {
		if failure, ok := errors.AsType[*httpError](err); ok && failure.MovedTo != "" {
			return protocol.Info{}, fmt.Errorf("this installation moved to %s; run holon login %s", failure.MovedTo, failure.MovedTo)
		}
		return protocol.Info{}, err
	}
	if err := validateInfo(info); err != nil {
		return protocol.Info{}, err
	}
	expectedAdmin, _ := protocol.HostOrigin(m.origin, protocol.AdminHost, "")
	if info.Installation.Origin != m.origin || info.Installation.Validate() != nil || info.OAuth != nil && info.OAuth.AdminAudience != expectedAdmin {
		return protocol.Info{}, errMalformedResponse
	}
	return info, nil
}

func validateInfo(info protocol.Info) error {
	if len(info.Version) > maxInfoField || !protocol.ValidImageRepositoryPrefix(info.ImageRepositoryPrefix) {
		return errMalformedResponse
	}
	if info.OAuth == nil {
		return nil
	}
	oauth := info.OAuth
	audience, err := url.Parse(oauth.AdminAudience)
	if !validText(oauth.CLIClientID, 1024, 0x20) || strings.TrimSpace(oauth.CLIClientID) == "" ||
		len(oauth.AdminAudience) > maxInfoField || err != nil || !audience.IsAbs() || strings.Contains(oauth.AdminAudience, "#") {
		return errMalformedResponse
	}
	if issuer, ok := parseHTTPSURL(oauth.Issuer); !ok || strings.TrimSpace(oauth.Issuer) != oauth.Issuer || issuer.RawQuery != "" || issuer.RawPath != "" {
		return errInvalidIssuer
	}
	return nil
}

func parseHTTPSURL(raw string) (*url.URL, bool) {
	u, err := url.Parse(raw)
	return u, err == nil && u.Scheme == "https" && u.Host != "" && u.User == nil && u.Fragment == ""
}

func httpsURL(raw string) bool { _, ok := parseHTTPSURL(raw); return ok }
