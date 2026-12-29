package installation

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/gofrs/flock"
	bridgeproxy "github.com/holon-sh/mcp-bridge/proxy"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/opencontainers/go-digest"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/clientcredentials"

	"github.com/holon-sh/cli/internal/clientutil"
	"github.com/holon-sh/cli/internal/manifest"
	"github.com/holon-sh/cli/pkg/typegen"
	"github.com/holon-sh/protocol"
	"github.com/holon-sh/protocol/runtimecontract"
)

const (
	defaultHTTPTimeout     = 15 * time.Second
	maxHTTPBody            = 512 << 10
	maxRequestBody         = 64 << 10
	maxOAuthToken          = 16 << 10
	maxStateBytes          = 16 << 10
	maxCredentialBytes     = 4 * maxOAuthToken
	accessSafety           = 30 * time.Second
	discoveryTimeout       = 10 * time.Second
	maxDiscoveryBytes      = 64 << 10
	maxPollIntervalSeconds = int64(time.Hour / time.Second)
	privateDirPerm         = 0o700
	privateFilePerm        = 0o600
)

var (
	errMalformedResponse        = errors.New("malformed response")
	errOAuthFailed              = errors.New("OAuth request failed")
	errNotAuthenticated         = errors.New("not signed in")
	errCredentialUnavailable    = errors.New("credential store unavailable")
	errCredentialChanged        = errors.New("credentials changed by another process")
	errEndpointChanged          = errors.New("authentication endpoint changed")
	errDeviceExpired            = errors.New("device authorization expired")
	errRefreshFailed            = errors.New("token refresh failed")
	errReauthenticationRequired = errors.New("sign-in expired")
	statusByCode                = map[string]int{
		"not_found": http.StatusNotFound, "forbidden": http.StatusForbidden,
		"invalid_request": http.StatusBadRequest, "conflict": http.StatusConflict,
		"baseline_unknown": http.StatusConflict, "precondition_failed": http.StatusPreconditionFailed,
		"precondition_required": http.StatusPreconditionRequired,
	}
)

type httpError struct {
	StatusCode                     int
	Code, Message, Output, MovedTo string
}

func (e *httpError) Error() string {
	if e.Code == "" {
		return fmt.Sprintf("control API request returned status %d", e.StatusCode)
	}
	return strings.TrimSuffix(fmt.Sprintf("control API request returned status %d (%s): %s", e.StatusCode, e.Code, e.Message), ": ")
}

func signedOut(err error) bool {
	return errors.Is(err, errReauthenticationRequired) || errors.Is(err, errNotAuthenticated) || errors.Is(err, errEndpointChanged)
}

func HTTPStatus(err error) int {
	if failure, ok := errors.AsType[*protocol.Error](err); ok {
		return cmp.Or(statusByCode[failure.Code], http.StatusServiceUnavailable)
	}
	if failure, ok := errors.AsType[*httpError](err); ok {
		return failure.StatusCode
	}
	return 0
}

type ClientConfig struct {
	Origin      string
	ConfigDir   string
	Output      io.Writer
	Interactive bool
	HTTPClient  *http.Client
	file        string
	noManifest  bool
}

type authState struct {
	OAuth   protocol.OAuthInfo       `json:"oauth"`
	Version string                   `json:"version"`
	Refresh string                   `json:"refresh"`
	Access  map[string]*oauth2.Token `json:"access,omitempty"`
}

func credentialTarget(info *protocol.OAuthInfo) protocol.OAuthInfo {
	return protocol.OAuthInfo{Issuer: info.Issuer, AdminAudience: info.AdminAudience, CLIClientID: info.CLIClientID}
}

type Client struct {
	hookSent    map[string]time.Time
	machine     *clientcredentials.Config
	assertion   func(context.Context) (string, error)
	output      io.Writer
	interactive bool
	mu          sync.Mutex
	state       authState
	statePath   string
	baseURL     string
	httpClient  *http.Client
	info        protocol.Info
}

func NewClient(ctx context.Context, config ClientConfig) (*Client, error) {
	manager, err := newLocalAuthManager(config)
	if err != nil {
		return nil, err
	}
	if err := manager.connect(ctx, protocol.DevHost); err != nil {
		return nil, err
	}
	return manager, nil
}

func (m *Client) connect(ctx context.Context, host protocol.Host) error {
	if _, err := fmt.Fprintf(m.output, "Running against %s\n", m.baseURL); err != nil {
		return err
	}
	var info protocol.Info
	for {
		err := m.sendJSON(ctx, host, protocol.APIPathInfo, "", nil, &info)
		if err == nil {
			break
		}
		failure, ok := errors.AsType[*httpError](err)
		if ok && host != protocol.BaseHost {
			host = protocol.BaseHost
			continue
		}
		if ok && failure.MovedTo != "" {
			return fmt.Errorf("this installation moved to %s; run holon login %s", failure.MovedTo, failure.MovedTo)
		}
		return err
	}
	if err := validateInfo(info); err != nil {
		return err
	}
	expectedAdmin, _ := protocol.HostOrigin(m.baseURL, protocol.AdminHost, "")
	if info.Installation.Origin != m.baseURL || info.Installation.Validate() != nil || info.OAuth != nil && info.OAuth.AdminAudience != expectedAdmin {
		return errMalformedResponse
	}
	if m.machine != nil && m.assertion == nil && info.OAuth == nil {
		return errors.New("service-account authentication requires an identity-enabled installation")
	}
	m.info = info
	return nil
}

func (m *Client) clientWithTimeout(timeout time.Duration) *http.Client {
	client := *m.httpClient
	client.Timeout = timeout
	return &client
}

func (m *Client) oauthCtx(ctx context.Context) context.Context {
	return context.WithValue(ctx, oauth2.HTTPClient, m.clientWithTimeout(defaultHTTPTimeout))
}

func newLocalAuthManager(config ClientConfig) (*Client, error) {
	manager := &Client{
		state: authState{Access: map[string]*oauth2.Token{}}, output: cmp.Or(config.Output, io.Discard),
		interactive: config.Interactive, hookSent: map[string]time.Time{},
	}
	id, hasID := os.LookupEnv("HOLON_CLIENT_ID")
	secret, hasSecret := os.LookupEnv("HOLON_CLIENT_SECRET")
	if hasID || hasSecret {
		if !validToken(id) || !validToken(secret) {
			return nil, errors.New("service-account authentication requires HOLON_CLIENT_ID and HOLON_CLIENT_SECRET together")
		}
		manager.machine = &clientcredentials.Config{ClientID: id, ClientSecret: secret, AuthStyle: oauth2.AuthStyleInHeader}
	} else if token := os.Getenv("HOLON_ID_TOKEN"); token != "" {
		manager.assertion = func(context.Context) (string, error) { return token, nil }
	} else if request := os.Getenv("ACTIONS_ID_TOKEN_REQUEST_URL"); request != "" {
		runner := os.Getenv("ACTIONS_ID_TOKEN_REQUEST_TOKEN")
		manager.assertion = func(ctx context.Context) (string, error) { return manager.githubAssertion(ctx, request, runner) }
	}
	if manager.assertion != nil {
		manager.machine = &clientcredentials.Config{AuthStyle: oauth2.AuthStyleInParams}
	}
	dir, err := clientConfigDir(config.ConfigDir)
	var origin string
	if err == nil {
		origin, err = resolveOrigin(config, dir, nil)
	}
	if err != nil {
		return nil, err
	}
	client := *cmp.Or(config.HTTPClient, http.DefaultClient)
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	manager.baseURL, manager.httpClient = origin, &client
	manager.statePath = filepath.Join(dir, "remotes", digest.FromBytes([]byte(origin)).Encoded()+".tokens.json")
	return manager, nil
}

func (m *Client) loginInteractive(ctx context.Context) error {
	if m.machine != nil {
		return errors.New("service-account credentials are supplied by the environment")
	}
	if m.info.OAuth == nil {
		_, err := fmt.Fprintln(m.output, "Connected to "+m.baseURL+" (authentication disabled)")
		return err
	}
	before, _ := m.readState()
	refresh, err := m.deviceToken(ctx)
	if err != nil {
		return err
	}
	state := authState{OAuth: credentialTarget(m.info.OAuth), Version: rand.Text(), Refresh: refresh}
	return m.withLock(ctx, func() error {
		if saved, _ := m.readState(); saved.Version != before.Version {
			return errCredentialChanged
		}
		if err := m.writeState(state, ""); err != nil {
			return err
		}
		m.state = state
		return nil
	})
}

func (m *Client) cachedOrDiscover(ctx context.Context, audience string) (*oauth2.Token, *oauth2.Config, error) {
	// A response may omit expires_in per [RFC 6749 §5.1]. Its zero Expiry fails this check, so the token is renewed.
	//
	// [RFC 6749 §5.1]: https://www.rfc-editor.org/rfc/rfc6749.html#section-5.1
	if cached := m.state.Access[audience]; cached != nil && time.Until(cached.Expiry) > accessSafety {
		return cached, nil, nil
	}
	config, _, err := m.discover(ctx, *m.info.OAuth)
	return nil, config, err
}

func (m *Client) token(ctx context.Context, audience string) (*oauth2.Token, error) {
	state, err := m.readState()
	if err != nil {
		return nil, err
	}
	switch {
	case m.state.Version != "" && m.state.Version != state.Version:
		return nil, errCredentialChanged
	case state.OAuth != credentialTarget(m.info.OAuth):
		return nil, errEndpointChanged
	case !validToken(state.Refresh):
		return nil, errReauthenticationRequired
	}
	for _, tok := range state.Access {
		if tok == nil || !validOAuthToken(tok) {
			return nil, errReauthenticationRequired
		}
	}
	m.state = state
	cached, config, err := m.cachedOrDiscover(ctx, audience)
	if err != nil || cached != nil {
		return cached, err
	}
	tok, err := m.renewToken(ctx, config, m.state.Refresh, audience)
	if err != nil {
		return nil, err
	}
	m.state.Refresh, tok.RefreshToken = tok.RefreshToken, ""
	if m.state.Access == nil {
		m.state.Access = map[string]*oauth2.Token{}
	}
	m.state.Access[audience] = tok
	return tok, m.writeState(m.state, audience)
}

func (m *Client) readState() (authState, error) {
	var data []byte
	err := withPrivateDir(m.statePath, false, func(root *os.Root, name string) error {
		info, err := root.Lstat(name)
		if errors.Is(err, fs.ErrNotExist) {
			return errNotAuthenticated
		}
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != privateFilePerm {
			return errCredentialUnavailable
		}
		file, err := root.Open(name)
		if err != nil {
			return errCredentialUnavailable
		}
		defer func() { _ = file.Close() }()
		if opened, err := file.Stat(); err != nil || !os.SameFile(info, opened) || opened.Mode().Perm() != privateFilePerm {
			return errCredentialUnavailable
		}
		if data, err = clientutil.ReadLimited(file, maxCredentialBytes); err != nil {
			return errCredentialUnavailable
		}
		return nil
	})
	if err != nil {
		return authState{}, err
	}
	var state authState
	if err := protocol.DecodeJSONFields(data, &state, "oauth"); err != nil {
		return authState{}, errReauthenticationRequired
	}
	if state.Version == "" {
		return authState{}, errCredentialUnavailable
	}
	if validateInfo(protocol.Info{OAuth: &state.OAuth}) != nil {
		return authState{}, errReauthenticationRequired
	}
	return state, nil
}

func (m *Client) renewToken(ctx context.Context, config *oauth2.Config, refreshToken, audience string) (*oauth2.Token, error) {
	// TokenSource cannot name the resource of [RFC 8707 §2.2], so this overrides the grant of a client credentials
	// request, which the library allows. It still retains an omitted refresh token per [RFC 6749 §6].
	//
	// [RFC 8707 §2.2]: https://www.rfc-editor.org/rfc/rfc8707.html#section-2.2
	// [RFC 6749 §6]: https://www.rfc-editor.org/rfc/rfc6749.html#section-6
	refresh := clientcredentials.Config{
		ClientID: config.ClientID, TokenURL: config.Endpoint.TokenURL, AuthStyle: config.Endpoint.AuthStyle,
		EndpointParams: url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refreshToken}, "resource": {audience}},
	}
	response, err := refresh.Token(m.oauthCtx(ctx))
	if err != nil || !validOAuthToken(response) {
		if failure := oauthFailure(ctx, err); ctx.Err() != nil || errors.Is(failure, errReauthenticationRequired) {
			return nil, failure
		}
		return nil, errRefreshFailed
	}
	return response, nil
}

func (m *Client) logout(ctx context.Context) error {
	if m.machine != nil {
		return errors.New("service-account credentials are supplied by the environment; unset HOLON_CLIENT_ID and HOLON_CLIENT_SECRET")
	}
	return m.withLock(ctx, func() error {
		revokeErr := m.revokeRefreshTokens(ctx)
		if err := withPrivateDir(m.statePath, false, func(root *os.Root, name string) error {
			if err := root.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return errCredentialUnavailable
			}
			return nil
		}); err != nil {
			return errors.Join(err, revokeErr)
		}
		if revokeErr != nil {
			return fmt.Errorf("credentials removed locally, but refresh tokens may still be valid at the identity provider: %w", revokeErr)
		}
		return nil
	})
}

// Revocation follows [RFC 7009 §2.1] with the public client's identifier.
//
// [RFC 7009 §2.1]: https://www.rfc-editor.org/rfc/rfc7009.html#section-2.1
func (m *Client) revokeRefreshTokens(ctx context.Context) error {
	state, err := m.readState()
	if errors.Is(err, errNotAuthenticated) {
		return nil
	}
	var endpoint string
	if err == nil {
		_, endpoint, err = m.discover(ctx, state.OAuth)
	}
	if err != nil {
		return err
	}
	if endpoint == "" {
		return fmt.Errorf("%w: issuer does not advertise a revocation endpoint", errOAuthFailed)
	}
	form := url.Values{"token": {state.Refresh}, "token_type_hint": {"refresh_token"}, "client_id": {state.OAuth.CLIClientID}}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	// The response body is ignored per [RFC 7009 §2.2], and could echo the token.
	//
	// [RFC 7009 §2.2]: https://www.rfc-editor.org/rfc/rfc7009.html#section-2.2
	status, _, err := m.identityRequest(request)
	if err == nil && status != http.StatusOK {
		err = fmt.Errorf("%w: HTTP %d", errOAuthFailed, status)
	}
	return err
}

// discover reads the issuer's metadata at the [OIDC Discovery §4] path, which differs from RFC 8414 for path issuers,
// and returns its revocation endpoint beside the client configuration.
//
// [OIDC Discovery §4]: https://openid.net/specs/openid-connect-discovery-1_0.html#ProviderConfig
func (m *Client) discover(ctx context.Context, oauth protocol.OAuthInfo) (*oauth2.Config, string, error) {
	var metadata struct {
		Issuer     string `json:"issuer"`
		Token      string `json:"token_endpoint"`
		Device     string `json:"device_authorization_endpoint"`
		Revocation string `json:"revocation_endpoint"`
	}
	body, err := clientutil.Get(ctx, m.clientWithTimeout(discoveryTimeout), strings.TrimSuffix(oauth.Issuer, "/")+"/.well-known/openid-configuration", maxDiscoveryBytes)
	if err != nil || json.Unmarshal(body, &metadata) != nil || metadata.Issuer != oauth.Issuer {
		return nil, "", cmp.Or(ctx.Err(), fmt.Errorf("OIDC discovery: %w", errOAuthFailed))
	}
	if !httpsURL(metadata.Token) || metadata.Device != "" && !httpsURL(metadata.Device) || metadata.Revocation != "" && !httpsURL(metadata.Revocation) {
		return nil, "", errMalformedResponse
	}
	return &oauth2.Config{
		ClientID: oauth.CLIClientID, Scopes: []string{"openid", "offline_access"},
		Endpoint: oauth2.Endpoint{TokenURL: metadata.Token, DeviceAuthURL: metadata.Device, AuthStyle: oauth2.AuthStyleInParams},
	}, metadata.Revocation, nil
}

func (m *Client) identityRequest(request *http.Request) (int, []byte, error) {
	response, err := m.clientWithTimeout(discoveryTimeout).Do(request)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = response.Body.Close() }()
	data, err := clientutil.ReadLimited(response.Body, maxDiscoveryBytes)
	return response.StatusCode, data, err
}

// validOAuthToken checks the parameters of a successful response per [RFC 6749 §5.1]: access_token and a
// case-insensitive token_type are required, refresh_token is optional, and expires_in is only recommended.
//
// [RFC 6749 §5.1]: https://www.rfc-editor.org/rfc/rfc6749.html#section-5.1
func validOAuthToken(token *oauth2.Token) bool {
	return validToken(token.AccessToken) && strings.EqualFold(token.TokenType, "Bearer") &&
		(token.RefreshToken == "" || validToken(token.RefreshToken))
}

func oauthFailure(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return errDeviceExpired
	}
	if failure, ok := errors.AsType[*oauth2.RetrieveError](err); ok {
		_ = failure.Response.Body.Close()
		switch {
		case failure.ErrorCode == "access_denied":
			return errors.New("device authorization denied")
		case failure.ErrorCode == "expired_token":
			return errDeviceExpired
		case failure.ErrorCode == "invalid_grant" || failure.Response.StatusCode == http.StatusUnauthorized:
			return errReauthenticationRequired
		}
		return fmt.Errorf("%w: HTTP %d", errOAuthFailed, failure.Response.StatusCode)
	}
	return errOAuthFailed
}

func validPrintable(value string, maxLen int) bool {
	return value != "" && len(value) <= maxLen && !strings.ContainsFunc(value, func(r rune) bool { return r < 0x20 || r == 0x7f })
}

func validToken(value string) bool {
	return value != "" && len(value) <= maxOAuthToken && strings.TrimSpace(value) == value &&
		!strings.ContainsFunc(value, func(r rune) bool { return r < 0x21 || r == 0x7f })
}

func (m *Client) withLock(ctx context.Context, fn func() error) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if os.MkdirAll(filepath.Dir(m.statePath), privateDirPerm) != nil {
		return errCredentialUnavailable
	}
	lock := flock.New(m.statePath+".lock", flock.SetPermissions(privateFilePerm))
	if locked, _ := lock.TryLockContext(ctx, 25*time.Millisecond); !locked {
		return cmp.Or(ctx.Err(), errCredentialUnavailable)
	}
	defer func() { _ = lock.Unlock() }()
	return fn()
}

func writePrivateFile(path string, create bool, data []byte) error {
	return withPrivateDir(path, create, func(root *os.Root, target string) error {
		name := ".auth-" + rand.Text()
		file, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, privateFilePerm)
		if err != nil {
			return errCredentialUnavailable
		}
		defer func() { _ = root.Remove(name) }()
		_, err = file.Write(data)
		if errors.Join(err, file.Sync(), file.Close()) != nil || root.Rename(name, target) != nil {
			return errCredentialUnavailable
		}
		return nil
	})
}

func withPrivateDir(path string, create bool, fn func(*os.Root, string) error) error {
	dir := filepath.Dir(path)
	if create {
		if os.MkdirAll(dir, privateDirPerm) != nil {
			return errCredentialUnavailable
		}
	} else if info, err := os.Lstat(dir); err != nil || !info.IsDir() || info.Mode().Perm() != privateDirPerm {
		return errCredentialUnavailable
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return errCredentialUnavailable
	}
	defer func() { _ = root.Close() }()
	return fn(root, filepath.Base(path))
}

func (m *Client) writeState(state authState, keep string) error {
	maps.DeleteFunc(state.Access, func(_ string, tok *oauth2.Token) bool {
		return time.Until(tok.Expiry) <= accessSafety
	})
	data, _ := json.Marshal(state)
	for len(data) > maxCredentialBytes {
		evictable := slices.DeleteFunc(slices.Collect(maps.Keys(state.Access)), func(aud string) bool { return aud == keep })
		if len(evictable) == 0 {
			return errCredentialUnavailable
		}
		delete(state.Access, slices.MinFunc(evictable, func(a, b string) int {
			return cmp.Or(state.Access[a].Expiry.Compare(state.Access[b].Expiry), cmp.Compare(a, b))
		}))
		data, _ = json.Marshal(state)
	}
	return writePrivateFile(m.statePath, false, data)
}

func (m *Client) deviceToken(ctx context.Context) (string, error) {
	config, _, err := m.discover(ctx, *m.info.OAuth)
	if err != nil {
		return "", err
	}
	if config.Endpoint.DeviceAuthURL == "" {
		return "", fmt.Errorf("OIDC discovery: %w: issuer does not advertise a device authorization endpoint", errOAuthFailed)
	}
	oauthCtx := m.oauthCtx(ctx)
	device, err := config.DeviceAuth(oauthCtx)
	if err != nil {
		return "", fmt.Errorf("device authorization: %w", oauthFailure(ctx, err))
	}
	if !httpsURL(device.VerificationURI) || !validPrintable(device.UserCode, 512) || !validToken(device.DeviceCode) ||
		device.Interval < 0 || device.Interval > maxPollIntervalSeconds {
		return "", errMalformedResponse
	}
	if _, err := fmt.Fprintf(m.output, "Open %s\nCode: %s\n", device.VerificationURI, device.UserCode); err != nil {
		return "", err
	}
	tokens, err := config.DeviceAccessToken(oauthCtx, device)
	if err != nil {
		return "", fmt.Errorf("device token polling: %w", oauthFailure(ctx, err))
	}
	if !validToken(tokens.RefreshToken) {
		return "", errors.New("authorization did not return a refresh token")
	}
	return tokens.RefreshToken, nil
}

func (m *Client) bearerToken(ctx context.Context, audience string) (string, error) {
	if m.info.OAuth == nil {
		return "", nil
	}
	token, err := m.resourceToken(ctx, cmp.Or(audience, m.info.OAuth.AdminAudience))
	if err != nil {
		return "", err
	}
	return token.AccessToken, nil
}

func (m *Client) resourceToken(ctx context.Context, audience string) (*oauth2.Token, error) {
	if m.machine != nil {
		return m.machineToken(ctx, audience)
	}
	var result *oauth2.Token
	token := func() error {
		return m.withLock(ctx, func() (err error) { result, err = m.token(ctx, audience); return err })
	}
	err := token()
	if signedOut(err) && m.interactive {
		if err := m.loginInteractive(ctx); err != nil {
			return nil, err
		}
		err = token()
	}
	if signedOut(err) {
		return nil, fmt.Errorf("%w; run holon login %s", err, m.baseURL)
	}
	return result, err
}

func (m *Client) machineToken(ctx context.Context, audience string) (*oauth2.Token, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cached, config, err := m.cachedOrDiscover(ctx, audience)
	if err != nil || cached != nil {
		return cached, err
	}
	credentials := *m.machine
	credentials.TokenURL, credentials.EndpointParams = config.Endpoint.TokenURL, url.Values{"resource": {audience}}
	var assertion string
	if m.assertion != nil {
		if assertion, err = m.assertion(ctx); err != nil {
			return nil, err
		}
		credentials.EndpointParams.Set("client_assertion_type", "urn:ietf:params:oauth:client-assertion-type:jwt-bearer")
		credentials.EndpointParams.Set("client_assertion", assertion)
	}
	token, err := credentials.Token(m.oauthCtx(ctx))
	if failure, ok := errors.AsType[*oauth2.RetrieveError](err); ok && failure.ErrorCode == "invalid_client" && m.assertion != nil {
		var claims struct{ Iss, Sub string }
		_ = runtimecontract.DecodeContextClaims(assertion, &claims)
		host, next := strings.TrimPrefix(m.baseURL, protocol.HTTPSPrefix), "the installation's administrator must trust it"
		if trust := m.info.OAuth.TrustURL; httpsURL(trust) {
			link, _ := url.Parse(trust)
			q := link.Query()
			q.Set("connect", host)
			q.Set("issuer", claims.Iss)
			q.Set("subject", claims.Sub)
			link.RawQuery = q.Encode()
			next = "connect it at " + link.String()
		}
		return nil, fmt.Errorf("%s does not trust subject %s from %s; %s", host, claims.Sub, claims.Iss, next)
	}
	if err != nil {
		return nil, cmp.Or(ctx.Err(), errOAuthFailed)
	}
	if !validOAuthToken(token) {
		return nil, errMalformedResponse
	}
	m.state.Access[audience] = token
	return token, nil
}

func (m *Client) githubAssertion(ctx context.Context, requestURL, runner string) (string, error) {
	var status int
	var body []byte
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, requestURL+"&audience="+url.QueryEscape(m.info.OAuth.Issuer), nil)
	if err == nil {
		request.Header.Set(protocol.HeaderAuthorization, "Bearer "+runner)
		status, body, err = m.identityRequest(request)
	}
	var issued struct{ Value string }
	if err != nil || status != http.StatusOK || json.Unmarshal(body, &issued) != nil || issued.Value == "" {
		return "", fmt.Errorf("GitHub Actions issued no identity token: %w", cmp.Or(ctx.Err(), err, fmt.Errorf("HTTP %d", status)))
	}
	return issued.Value, nil
}

func (config ClientConfig) AppToken(ctx context.Context, resource string) (string, error) {
	manager, err := newLocalAuthManager(config)
	if err != nil {
		return "", err
	}
	endpoint, err := url.Parse(resource)
	if err != nil {
		return "", err
	}
	host, _, ours := protocol.ParseHost(manager.baseURL, endpoint.Host)
	if !ours || endpoint.Scheme != "https" {
		return "", nil
	}
	if host == protocol.SessionHost {
		host = protocol.BaseHost
	}
	if err := manager.connect(ctx, host); err != nil {
		return "", err
	}
	return manager.bearerToken(ctx, resource)
}

// AppContracts returns the lookup of the installation's apps and the function that closes its client, to call once every lookup has returned.
func (config ClientConfig) AppContracts(manifestFile string) (typegen.AppContract, func()) {
	var once sync.Once
	var manager *Client
	var initErr error
	lookup := func(ctx context.Context, app string) (*typegen.Document, error) {
		once.Do(func() {
			cfg := config
			cfg.file, cfg.noManifest = manifestFile, manifestFile == ""
			if manager, initErr = newLocalAuthManager(cfg); initErr == nil {
				initErr = manager.connect(ctx, protocol.AdminHost)
			}
		})
		if initErr != nil {
			return nil, fmt.Errorf("%w; make %s a path app in holon.yaml, name its source with -s, or give it a published version or url in server.json", initErr, app)
		}
		doc, err := manager.appDocument(ctx, protocol.ProductionName, app)
		switch {
		case HTTPStatus(err) == http.StatusNotFound:
			return nil, fmt.Errorf("%s is neither an app in this project nor on the installation (%s); declare it in holon.yaml, name its source with -s, or deploy it to the installation", app, manager.baseURL)
		case signedOut(err):
			return nil, fmt.Errorf("%w; or make %s a path app in holon.yaml, name its source with -s, or give it a published version or url in server.json", err, app)
		}
		return doc, err
	}
	return lookup, func() {
		if manager != nil {
			manager.Close()
		}
	}
}

func clientConfigDir(override string) (string, error) {
	if override != "" {
		return override, nil
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("locate Holon configuration: %w", err)
	}
	return filepath.Join(dir, "holon"), nil
}

func resolveOrigin(auth ClientConfig, dir string, manifestOrigin *string) (string, error) {
	origin := cmp.Or(auth.Origin, os.Getenv("HOLON_ORIGIN"))
	if origin == "" && !auth.noManifest {
		if manifestOrigin == nil {
			project, err := resolveManifestFile(auth.file, ".")
			if err != nil {
				return "", err
			}
			manifestOrigin = &project.Origin
		}
		if *manifestOrigin != "" && (os.Getenv("HOLON_CLIENT_SECRET") != "" || os.Getenv("HOLON_ID_TOKEN") != "") {
			return "", errors.New("HOLON_CLIENT_* and HOLON_ID_TOKEN go only to the installation HOLON_ORIGIN or --origin names, not to the origin in holon.yaml; set HOLON_ORIGIN")
		}
		origin = *manifestOrigin
	}
	if origin != "" {
		return manifest.CanonicalOrigin(origin)
	}
	noSelection := errors.New("no Holon installation selected; run holon login <team>.holon.tools")
	path := filepath.Join(dir, "config.json")
	data, err := clientutil.ReadRegularFile(path, "config.json", maxStateBytes)
	if errors.Is(err, fs.ErrNotExist) {
		return "", noSelection
	}
	var config struct {
		Origin string `json:"origin"`
	}
	if err == nil {
		err = protocol.DecodeJSONNonNull(data, &config)
	}
	if err != nil {
		return "", fmt.Errorf("read Holon configuration %s: %w", path, err)
	}
	if config.Origin == "" {
		return "", noSelection
	}
	return manifest.CanonicalOrigin(config.Origin)
}

func (m *Client) configDir() string { return filepath.Dir(filepath.Dir(m.statePath)) }

func (m *Client) saveOrigin() error {
	path := filepath.Join(m.configDir(), "config.json")
	data, _ := json.Marshal(map[string]string{"origin": m.baseURL})
	if err := writePrivateFile(path, true, data); err != nil {
		return fmt.Errorf("save Holon configuration %s: %w", path, err)
	}
	return nil
}

func httpFailure(req *http.Request, response *http.Response, data []byte, token string) *httpError {
	code, message := responseError(data, token, response.StatusCode)
	failure := &httpError{StatusCode: response.StatusCode, Code: code, Message: message}
	var printed struct{ Output string }
	if message != "" && json.Unmarshal(data, &printed) == nil && (token == "" || !strings.Contains(printed.Output, token)) {
		failure.Output = printed.Output
	}
	if location, err := response.Location(); err == nil && location.Host != req.URL.Host &&
		(response.StatusCode == http.StatusMovedPermanently || response.StatusCode == http.StatusPermanentRedirect) {
		failure.MovedTo, _ = protocol.CanonicalOrigin("https://" + location.Host)
	}
	return failure
}

// sendJSON posts body as JSON, or sends a GET without one.
func (m *Client) sendJSON(ctx context.Context, host protocol.Host, path, token string, body, result any) error {
	client, method, timeout := *m.httpClient, http.MethodGet, defaultHTTPTimeout
	var content io.Reader
	if body != nil {
		data, _ := json.Marshal(body)
		content, method, timeout, client.Timeout = bytes.NewReader(data), http.MethodPost, 5*time.Minute, 0
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	origin, _ := protocol.HostOrigin(m.baseURL, host, "")
	request, err := http.NewRequestWithContext(ctx, method, origin+path, content)
	if err != nil {
		return err
	}
	if body != nil {
		request.Header.Set(protocol.HeaderContentType, protocol.MIMEApplicationJSON)
	}
	if uid := m.info.Installation.UID; uid != "" {
		request.Header.Set(protocol.HeaderInstallationUID, uid)
	}
	response, err := client.Do(clientutil.Bearer(request, origin, token))
	if err != nil {
		return cmp.Or(ctx.Err(), err)
	}
	defer response.Body.Close()
	data, err := clientutil.ReadLimited(response.Body, maxHTTPBody)
	switch {
	case errors.Is(err, clientutil.ErrContentTooLarge):
		return err
	case err != nil:
		return errMalformedResponse
	case response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices:
		return httpFailure(request, response, data, token)
	case result != nil && json.Unmarshal(data, result) != nil:
		return errMalformedResponse
	}
	return nil
}

func (m *Client) Call(ctx context.Context, host protocol.Host, tool string, input, output any) error {
	token, err := m.bearerToken(ctx, "")
	if err != nil {
		return err
	}
	return m.callTool(ctx, token, host, tool, input, output)
}

func (m *Client) callTool(ctx context.Context, token string, host protocol.Host, tool string, input, output any) error {
	args, err := json.Marshal(input)
	if err != nil {
		return err
	}
	if len(args) > maxRequestBody {
		return clientutil.ErrContentTooLarge
	}
	timeout := defaultHTTPTimeout
	if slices.Contains([]string{protocol.ToolCreateSession, protocol.ToolUpdateSession, protocol.ToolDeleteSession}, tool) {
		timeout = 5 * time.Minute
	}
	if request, ok := input.(protocol.GetSessionRequest); ok && request.Revision != "" {
		timeout = max(timeout, sessionWait+15*time.Second)
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	params, _ := json.Marshal(mcp.CallToolParamsRaw{
		Meta: mcp.Meta{
			mcp.MetaKeyProtocolVersion:    bridgeproxy.CurrentVersion,
			mcp.MetaKeyClientInfo:         mcp.Implementation{Name: "holon", Version: "cli"},
			mcp.MetaKeyClientCapabilities: map[string]any{},
		},
		Name:      tool,
		Arguments: args,
	})
	id, _ := jsonrpc.MakeID(json.Number("1"))
	body, _ := jsonrpc.EncodeMessage(&jsonrpc.Request{ID: id, Method: bridgeproxy.MethodCallTool, Params: params})
	origin, _ := protocol.HostOrigin(m.baseURL, host, "")
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, origin+protocol.MCPPath, bytes.NewReader(body))
	if err != nil {
		return err
	}
	request.Header.Set(protocol.HeaderContentType, protocol.MIMEApplicationJSON)
	request.Header.Set("Accept", "application/json, text/event-stream")
	request.Header.Set(bridgeproxy.HeaderProtocolVersion, bridgeproxy.CurrentVersion)
	request.Header.Set(bridgeproxy.HeaderMethod, bridgeproxy.MethodCallTool)
	request.Header.Set(bridgeproxy.HeaderName, bridgeproxy.EncodeHeader(tool))
	request.Header.Set(protocol.HeaderInstallationUID, m.info.Installation.UID)
	client := *m.httpClient
	client.Timeout = 0
	response, err := client.Do(clientutil.Bearer(request, origin, token))
	if err != nil {
		return cmp.Or(ctx.Err(), err)
	}
	defer response.Body.Close()
	const maxControlResponse = 2*typegen.MaxContractBytes + maxHTTPBody
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		data, err := clientutil.ReadLimited(response.Body, maxControlResponse)
		if err != nil {
			return cmp.Or(ctx.Err(), err)
		}
		return httpFailure(request, response, data, token)
	}
	var rpcResp *jsonrpc.Response
	switch media, _, _ := mime.ParseMediaType(response.Header.Get(protocol.HeaderContentType)); media {
	case protocol.MIMEApplicationJSON:
		data, err := clientutil.ReadLimited(response.Body, maxControlResponse)
		if err != nil {
			return cmp.Or(ctx.Err(), err)
		}
		msg, err := jsonrpc.DecodeMessage(data)
		var ok bool
		if rpcResp, ok = msg.(*jsonrpc.Response); err != nil || !ok || rpcResp.ID != id {
			return errMalformedResponse
		}
	case "text/event-stream":
		if rpcResp, err = readSSEResponse(response.Body, maxControlResponse, id); err != nil {
			return cmp.Or(ctx.Err(), err)
		}
	default:
		return errMalformedResponse
	}
	if rpcResp.Error != nil {
		if wire, ok := errors.AsType[*jsonrpc.Error](rpcResp.Error); token != "" && (strings.Contains(rpcResp.Error.Error(), token) || ok && strings.Contains(string(wire.Data), token)) {
			return errMalformedResponse
		}
		return rpcResp.Error
	}
	var result struct {
		IsError           bool            `json:"isError"`
		StructuredContent json.RawMessage `json:"structuredContent"`
	}
	if json.Unmarshal(rpcResp.Result, &result) != nil {
		return errMalformedResponse
	}
	raw := bytes.TrimSpace(result.StructuredContent)
	if len(raw) == 0 || string(raw) == "null" {
		return errMalformedResponse
	}
	if result.IsError {
		code, message := responseError(raw, token, http.StatusBadRequest)
		if code == "" {
			return errors.New("control tool rejected the request")
		}
		return &protocol.Error{Code: code, Message: message}
	}
	if output != nil {
		if err := json.Unmarshal(raw, output); err != nil {
			return fmt.Errorf("%w: %w", errMalformedResponse, err)
		}
	}
	return nil
}

// Close releases any resources held by the client.
func (m *Client) Close() {}

func readSSEResponse(r io.Reader, limit int64, id jsonrpc.ID) (*jsonrpc.Response, error) {
	limited := &io.LimitedReader{R: r, N: limit + 1}
	lines := bufio.NewScanner(limited)
	lines.Buffer(nil, int(limit)+1)
	var data []byte
	event := ""
	for {
		more := lines.Scan()
		if limited.N == 0 {
			return nil, clientutil.ErrContentTooLarge
		}
		line := lines.Bytes()
		if !more || len(line) == 0 {
			if data = bytes.TrimSuffix(data, []byte("\n")); len(data) > 0 && (event == "" || event == "message") {
				if msg, err := jsonrpc.DecodeMessage(data); err == nil {
					if resp, ok := msg.(*jsonrpc.Response); ok && resp.ID == id {
						return resp, nil
					}
				}
			}
			if !more {
				return nil, cmp.Or(lines.Err(), errMalformedResponse)
			}
			data, event = nil, ""
			continue
		}
		field, value, _ := bytes.Cut(line, []byte(":"))
		value = bytes.TrimPrefix(value, []byte(" "))
		switch string(field) {
		case "event":
			event = string(value)
		case "data":
			data = append(append(data, value...), '\n')
		}
	}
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

func validateInfo(info protocol.Info) error {
	if !protocol.ValidImageRepositoryPrefix(info.ImageRepositoryPrefix) {
		return errMalformedResponse
	}
	if info.OAuth == nil {
		return nil
	}
	oauth := info.OAuth
	if !validPrintable(oauth.CLIClientID, 1024) || strings.TrimSpace(oauth.CLIClientID) == "" {
		return errMalformedResponse
	}
	issuer, _ := url.Parse(oauth.Issuer)
	if !httpsURL(oauth.Issuer) || strings.TrimSpace(oauth.Issuer) != oauth.Issuer || issuer.RawQuery != "" || issuer.RawPath != "" {
		return errors.New("invalid issuer")
	}
	return nil
}

func httpsURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "https" && u.Host != "" && u.User == nil && u.Fragment == ""
}
