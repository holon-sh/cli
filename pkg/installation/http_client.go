package installation

import (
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
	"unicode/utf8"

	"k8s.io/utils/ptr"

	"github.com/holon-sh/cli/internal/clientutil"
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
	errResponseTooLarge  = errors.New("response too large")
)

type apiRequest struct {
	Host        protocol.Host
	Token       string
	Stream      io.Writer
	Body        io.Reader
	ContentType string
}

type httpError struct {
	StatusCode int
	Code       string
	Message    string
	Output     string
	MovedTo    string
}

func (e *httpError) Error() string {
	if e.Code == "" {
		return fmt.Sprintf("control API request returned status %d", e.StatusCode)
	}
	if e.Message != "" {
		return fmt.Sprintf("control API request returned status %d (%s): %s", e.StatusCode, e.Code, e.Message)
	}
	return fmt.Sprintf("control API request returned status %d (%s)", e.StatusCode, e.Code)
}

type apiClient struct {
	baseURL         string
	installationUID string
	client          *http.Client
}

func newAPIClient(origin string, transport *http.Client) *apiClient {
	client := *cmp.Or(transport, http.DefaultClient)
	client.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &apiClient{baseURL: origin, client: &client}
}

func (c *apiClient) send(ctx context.Context, path string, request apiRequest, result any) error {
	client := *c.client
	reqCtx := ctx
	method := http.MethodGet
	switch {
	case request.Body != nil:
		method = http.MethodPost
		var cancel context.CancelFunc
		reqCtx, cancel = context.WithTimeout(ctx, 5*time.Minute)
		defer cancel()
		client.Timeout = 0
	case request.Stream == nil:
		var cancel context.CancelFunc
		reqCtx, cancel = context.WithTimeout(ctx, defaultHTTPTimeout)
		defer cancel()
	default:
		client.Timeout = 0
	}
	origin, _ := protocol.HostOrigin(c.baseURL, request.Host, "")
	req, err := http.NewRequestWithContext(reqCtx, method, origin+path, request.Body)
	if err != nil {
		return err
	}
	if request.ContentType != "" {
		req.Header.Set(protocol.HeaderContentType, request.ContentType)
	}
	if c.installationUID != "" {
		req.Header.Set(protocol.HeaderInstallationUID, c.installationUID)
	}
	response, err := client.Do(clientutil.Bearer(req, origin, request.Token))
	if err != nil {
		return cmp.Or(reqCtx.Err(), err)
	}
	defer response.Body.Close()
	if request.Stream != nil && response.StatusCode == http.StatusOK {
		mediaType, _, err := mime.ParseMediaType(response.Header.Get(protocol.HeaderContentType))
		if err != nil || mediaType != "text/plain" {
			return errMalformedResponse
		}
		_, err = io.Copy(request.Stream, response.Body)
		return err
	}
	data, err := clientutil.ReadLimited(response.Body, maxHTTPBody)
	if errors.Is(err, clientutil.ErrContentTooLarge) {
		return errResponseTooLarge
	}
	if err != nil {
		return errMalformedResponse
	}
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		code, message := responseError(data, request.Token, response.StatusCode)
		failure := &httpError{StatusCode: response.StatusCode, Code: code, Message: message}
		var printed struct {
			Output string `json:"output"`
		}
		if message != "" && json.Unmarshal(data, &printed) == nil && (request.Token == "" || !strings.Contains(printed.Output, request.Token)) {
			failure.Output = printed.Output
		}
		if location, err := response.Location(); err == nil && location.Host != req.URL.Host &&
			(response.StatusCode == http.StatusMovedPermanently || response.StatusCode == http.StatusPermanentRedirect) {
			failure.MovedTo, _ = protocol.CanonicalOrigin("https://" + location.Host)
		}
		return failure
	}
	if result != nil {
		if err := json.Unmarshal(data, result); err != nil {
			return errMalformedResponse
		}
	}
	return nil
}

func HTTPStatus(err error) int {
	if failure, ok := errors.AsType[*protocol.Error](err); ok {
		switch failure.Code {
		case "not_found":
			return http.StatusNotFound
		case "forbidden":
			return http.StatusForbidden
		case "invalid_request":
			return http.StatusBadRequest
		case "conflict", "baseline_unknown":
			return http.StatusConflict
		case "precondition_failed":
			return http.StatusPreconditionFailed
		case "precondition_required":
			return http.StatusPreconditionRequired
		default:
			return http.StatusServiceUnavailable
		}
	}
	failure, _ := errors.AsType[*httpError](err)
	return ptr.Deref(failure, httpError{}).StatusCode
}

func resumable(err error) bool {
	if status := HTTPStatus(err); status != 0 {
		return status >= http.StatusInternalServerError
	}
	return !errors.Is(err, errMalformedResponse) && !errors.Is(err, errResponseTooLarge)
}

func responseError(data []byte, token string, status int) (string, string) {
	var value protocol.ErrorResponse
	if json.Unmarshal(data, &value) != nil {
		return "", ""
	}
	if value.Error.Code == "" || len(value.Error.Code) > 128 || strings.Trim(value.Error.Code, "abcdefghijklmnopqrstuvwxyz0123456789_-") != "" {
		return "", ""
	}
	message := value.Error.Message
	if status < http.StatusBadRequest || status >= http.StatusInternalServerError ||
		strings.ContainsFunc(message, unicode.IsControl) || token != "" && strings.Contains(message, token) {
		message = ""
	}
	return value.Error.Code, message
}

func (c *apiClient) serves(ctx context.Context, location, origin, token string) bool {
	ctx, cancel := context.WithTimeout(ctx, defaultHTTPTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodHead, location, nil)
	if err != nil {
		return false
	}
	response, err := c.client.Do(clientutil.Bearer(request, origin, token))
	if err != nil {
		return false
	}
	response.Body.Close()
	return response.StatusCode < http.StatusBadRequest
}

func (c *apiClient) Info(ctx context.Context) (protocol.Info, error) {
	var info protocol.Info
	if err := c.send(ctx, protocol.APIPathInfo, apiRequest{Host: protocol.BaseHost}, &info); err != nil {
		if failure, ok := errors.AsType[*httpError](err); ok && failure.MovedTo != "" {
			return protocol.Info{}, fmt.Errorf("this installation moved to %s; run holon login %s", failure.MovedTo, failure.MovedTo)
		}
		return protocol.Info{}, err
	}
	if err := validateInfo(info); err != nil {
		return protocol.Info{}, err
	}
	if info.Installation.Origin != c.baseURL || info.Installation.Validate() != nil {
		return protocol.Info{}, errMalformedResponse
	}
	expectedAdmin, _ := protocol.HostOrigin(c.baseURL, protocol.AdminHost, "")
	if info.OAuth != nil && info.OAuth.AdminAudience != expectedAdmin {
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
	if !validClientID(oauth.CLIClientID) || len(oauth.AdminAudience) > maxInfoField ||
		err != nil || !audience.IsAbs() || strings.Contains(oauth.AdminAudience, "#") {
		return errMalformedResponse
	}
	issuer, _ := url.Parse(oauth.Issuer)
	if !httpsURL(oauth.Issuer) || strings.TrimSpace(oauth.Issuer) != oauth.Issuer ||
		issuer.RawQuery != "" || issuer.RawPath != "" {
		return errInvalidIssuer
	}
	return nil
}

func httpsURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "https" && u.Host != "" && u.User == nil && u.Fragment == ""
}

func validClientID(value string) bool {
	return len(value) <= 1024 && utf8.ValidString(value) && strings.TrimSpace(value) != "" &&
		!strings.ContainsFunc(value, func(r rune) bool { return r < 0x20 || r == 0x7f })
}
