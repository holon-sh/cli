package installation

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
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
	"unicode/utf8"

	"github.com/gofrs/flock"
	bridgeproxy "github.com/holon-sh/mcp-bridge/proxy"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/opencontainers/go-digest"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/clientcredentials"

	"github.com/holon-sh/cli/internal/clientutil"
	"github.com/holon-sh/cli/internal/commandenv"
	"github.com/holon-sh/cli/pkg/typegen"
	"github.com/holon-sh/protocol"
	"github.com/holon-sh/protocol/runtimecontract"
)

const (
	defaultHTTPTimeout     = 15 * time.Second
	discoveryTimeout       = 10 * time.Second
	accessSafety           = 30 * time.Second
	maxHTTPBody            = 512 << 10
	maxRequestBody         = 64 << 10
	maxDiscoveryBytes      = 64 << 10
	maxOAuthToken          = 16 << 10
	maxStateBytes          = 16 << 10
	maxCredentialBytes     = 4 * maxOAuthToken
	maxInfoField           = 4096
	maxPollIntervalSeconds = int64(time.Hour / time.Second)
	privateDirPerm         = 0o700
	privateFilePerm        = 0o600
)

var (
	errMalformedResponse        = errors.New("malformed response")
	errResponseTooLarge         = errors.New("response too large")
	errNoInstallation           = errors.New("no Holon installation selected; run holon login <team>.holon.tools")
	errOAuthFailed              = errors.New("OAuth request failed")
	errNotAuthenticated         = errors.New("not signed in")
	errCredentialUnavailable    = errors.New("credential store unavailable")
	errCredentialChanged        = errors.New("credentials changed by another process")
	errEndpointChanged          = errors.New("authentication endpoint changed")
	errDeviceExpired            = errors.New("device authorization expired")
	errRefreshFailed            = errors.New("token refresh failed")
	errReauthenticationRequired = errors.New("sign-in expired")

	oauthErrors = map[string]error{
		"access_denied": errors.New("device authorization denied"),
		"expired_token": errDeviceExpired,
		"invalid_grant": errReauthenticationRequired,
	}
	protocolHTTPStatus = map[string]int{
		"not_found": http.StatusNotFound, "forbidden": http.StatusForbidden, "invalid_request": http.StatusBadRequest,
		"conflict": http.StatusConflict, "baseline_unknown": http.StatusConflict,
		"precondition_failed": http.StatusPreconditionFailed, "precondition_required": http.StatusPreconditionRequired,
	}
)

func signedOut(err error) bool {
	return errors.Is(err, errReauthenticationRequired) || errors.Is(err, errNotAuthenticated) || errors.Is(err, errEndpointChanged)
}

type ClientConfig struct {
	Env            []string
	Origin         string
	ConfigDir      string
	Output         io.Writer
	Interactive    bool
	HTTPClient     *http.Client
	manifestOrigin *string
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
	baseURL     string
	http        *http.Client
	statePath   string

	mu    sync.Mutex
	state authState
	info  protocol.Info
}

func NewClient(ctx context.Context, config ClientConfig) (*Client, error) {
	m, err := newLocalAuthManager(config)
	if err != nil {
		return nil, err
	}
	return m, m.connect(ctx)
}

func (m *Client) connect(ctx context.Context) error {
	if _, err := fmt.Fprintf(m.output, "Running against %s\n", m.baseURL); err != nil {
		return err
	}
	var err error
	if m.info, err = m.fetchInfo(ctx); err != nil {
		return err
	}
	if m.machine != nil && m.assertion == nil && m.info.OAuth == nil {
		return errors.New("service-account authentication requires an identity-enabled installation")
	}
	return nil
}

func newLocalAuthManager(config ClientConfig) (*Client, error) {
	env := commandenv.Environ(config.Env)
	m := &Client{
		state: authState{Access: map[string]*oauth2.Token{}}, output: cmp.Or(config.Output, io.Discard),
		interactive: config.Interactive, hookSent: map[string]time.Time{},
	}
	rejectManifest := false
	if slices.ContainsFunc(env, func(e string) bool { k, _, _ := strings.Cut(e, "="); return k == "HOLON_CLIENT_ID" || k == "HOLON_CLIENT_SECRET" }) {
		id, secret := commandenv.Value(env, "HOLON_CLIENT_ID"), commandenv.Value(env, "HOLON_CLIENT_SECRET")
		if !validToken(id) || !validToken(secret) {
			return nil, errors.New("service-account authentication requires HOLON_CLIENT_ID and HOLON_CLIENT_SECRET together")
		}
		m.machine, rejectManifest = &clientcredentials.Config{ClientID: id, ClientSecret: secret, AuthStyle: oauth2.AuthStyleInHeader}, true
	} else if token := commandenv.Value(env, "HOLON_ID_TOKEN"); token != "" {
		m.assertion, rejectManifest = func(context.Context) (string, error) { return token, nil }, true
	} else if req := commandenv.Value(env, "ACTIONS_ID_TOKEN_REQUEST_URL"); req != "" {
		runner := commandenv.Value(env, "ACTIONS_ID_TOKEN_REQUEST_TOKEN")
		m.assertion = func(ctx context.Context) (string, error) { return m.githubAssertion(ctx, req, runner) }
	}
	if m.assertion != nil {
		m.machine = &clientcredentials.Config{AuthStyle: oauth2.AuthStyleInParams}
	}
	dir := config.ConfigDir
	if dir == "" {
		base, err := os.UserConfigDir()
		if err != nil {
			return nil, fmt.Errorf("locate Holon configuration: %w", err)
		}
		dir = filepath.Join(base, "holon")
	}
	origin, err := resolveOrigin(config, dir, env, rejectManifest)
	if err != nil {
		return nil, err
	}
	client := *cmp.Or(config.HTTPClient, http.DefaultClient)
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	m.baseURL, m.http = origin, &client
	m.statePath = filepath.Join(dir, "remotes", digest.FromString(origin).Encoded()+".tokens.json")
	return m, nil
}

func canonicalOrigin(raw string) (string, error) {
	origin := strings.TrimSuffix(raw, "/")
	if !strings.Contains(origin, "://") {
		origin = protocol.HTTPSPrefix + origin
	}
	canonical, err := protocol.CanonicalOrigin(origin)
	if err != nil {
		return "", fmt.Errorf("origin %q is invalid: expected HOST[:PORT] or https://HOST[:PORT]", raw)
	}
	return canonical, nil
}

func resolveOrigin(auth ClientConfig, dir string, env []string, rejectManifest bool) (string, error) {
	origin := cmp.Or(auth.Origin, commandenv.Value(env, "HOLON_ORIGIN"))
	if origin == "" {
		if auth.manifestOrigin != nil {
			origin = *auth.manifestOrigin
		} else {
			manifest, err := resolveManifestFile("")
			if err != nil {
				return "", err
			}
			origin = manifest.Origin
		}
		if origin != "" && rejectManifest {
			return "", errors.New("HOLON_CLIENT_* and HOLON_ID_TOKEN go only to the installation HOLON_ORIGIN or --origin names, not to the origin in holon.yaml; set HOLON_ORIGIN")
		}
	}
	if origin != "" {
		return canonicalOrigin(origin)
	}
	path := filepath.Join(dir, "config.json")
	data, err := readPrivateFile(path)
	if errors.Is(err, errNotAuthenticated) {
		return "", errNoInstallation
	}
	var cfg struct {
		Origin string `json:"origin"`
	}
	if err == nil {
		err = protocol.DecodeJSONNonNull(data, &cfg)
	}
	if err != nil {
		return "", fmt.Errorf("read Holon configuration %s: %w", path, err)
	}
	if cfg.Origin == "" {
		return "", errNoInstallation
	}
	return canonicalOrigin(cfg.Origin)
}

func (m *Client) saveOrigin() error {
	path := filepath.Join(filepath.Dir(filepath.Dir(m.statePath)), "config.json")
	data, _ := json.Marshal(struct {
		Origin string `json:"origin"`
	}{m.baseURL})
	if err := writeAtomicFile(path, data, true); err != nil {
		return fmt.Errorf("save Holon configuration %s: %w", path, err)
	}
	return nil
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
		if err := m.writeState(state); err != nil {
			return err
		}
		m.state = state
		return nil
	})
}

// A response may omit expires_in per [RFC 6749 §5.1]. Its zero Expiry fails this check, so the token is renewed.
//
// [RFC 6749 §5.1]: https://www.rfc-editor.org/rfc/rfc6749.html#section-5.1
func (m *Client) cachedToken(audience string) *oauth2.Token {
	if cached := m.state.Access[audience]; cached != nil && time.Until(cached.Expiry) > accessSafety {
		return cached
	}
	return nil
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
	if cached := m.cachedToken(audience); cached != nil {
		return cached, nil
	}
	config, _, err := m.discover(ctx, *m.info.OAuth)
	if err != nil {
		return nil, err
	}
	tok, err := m.renewToken(ctx, config, m.state.Refresh, audience)
	if err != nil {
		return nil, err
	}
	m.state.Refresh, tok.RefreshToken, m.state.Access = tok.RefreshToken, "", map[string]*oauth2.Token{audience: tok}
	return tok, m.writeState(m.state)
}

func (m *Client) readState() (authState, error) {
	data, err := readCredentialFile(m.statePath)
	if err != nil {
		return authState{}, err
	}
	var state authState
	if err := protocol.DecodeJSONFields(data, &state, "oauth"); err != nil || validateOAuth(&state.OAuth) != nil {
		return authState{}, errReauthenticationRequired
	}
	if state.Version == "" || len(state.Version) > maxInfoField {
		return authState{}, errCredentialUnavailable
	}
	return state, nil
}

func (m *Client) renewToken(ctx context.Context, config *oauth2.Config, refreshToken, audience string) (*oauth2.Token, error) {
	ctx = m.oauthContext(ctx)
	// TokenSource cannot name the resource of [RFC 8707 §2.2], so this overrides the grant of a client credentials
	// request, which the library allows. It still retains an omitted refresh token per [RFC 6749 §6].
	//
	// [RFC 8707 §2.2]: https://www.rfc-editor.org/rfc/rfc8707.html#section-2.2
	// [RFC 6749 §6]: https://www.rfc-editor.org/rfc/rfc6749.html#section-6
	refresh := clientcredentials.Config{
		ClientID: config.ClientID, TokenURL: config.Endpoint.TokenURL, AuthStyle: config.Endpoint.AuthStyle,
		EndpointParams: url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refreshToken}, "resource": {audience}},
	}
	resp, err := refresh.Token(ctx)
	if err != nil || !validOAuthToken(resp) {
		if failure := oauthFailure(ctx, err); ctx.Err() != nil || errors.Is(failure, errReauthenticationRequired) {
			return nil, failure
		}
		return nil, errRefreshFailed
	}
	return resp, nil
}

func (m *Client) logout(ctx context.Context) error {
	if m.machine != nil {
		return errors.New("service-account credentials are supplied by the environment; unset HOLON_CLIENT_ID and HOLON_CLIENT_SECRET")
	}
	return m.withLock(ctx, func() error {
		revokeErr := m.revokeRefreshTokens(ctx)
		root, name, err := openPrivateRoot(m.statePath, false)
		if err == nil {
			defer root.Close()
			if err = root.Remove(name); errors.Is(err, fs.ErrNotExist) {
				err = nil
			} else if err != nil {
				err = errCredentialUnavailable
			}
		}
		if err != nil {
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
	if err != nil {
		return err
	}
	_, endpoint, err := m.discover(ctx, state.OAuth)
	if err != nil {
		return err
	}
	if endpoint == "" {
		return fmt.Errorf("%w: issuer does not advertise a revocation endpoint", errOAuthFailed)
	}
	form := url.Values{"token": {state.Refresh}, "token_type_hint": {"refresh_token"}, "client_id": {state.OAuth.CLIClientID}}
	// The response body is ignored per [RFC 7009 §2.2], and could echo the token.
	//
	// [RFC 7009 §2.2]: https://www.rfc-editor.org/rfc/rfc7009.html#section-2.2
	status, _, err := m.fetchIdentity(ctx, http.MethodPost, endpoint, "Content-Type", "application/x-www-form-urlencoded", strings.NewReader(form.Encode()))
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
	status, body, err := m.fetchIdentity(ctx, http.MethodGet, strings.TrimSuffix(oauth.Issuer, "/")+"/.well-known/openid-configuration", "", "", nil)
	var md struct {
		Issuer     string `json:"issuer"`
		Token      string `json:"token_endpoint"`
		Device     string `json:"device_authorization_endpoint"`
		Revocation string `json:"revocation_endpoint"`
	}
	if err != nil || status != http.StatusOK || json.Unmarshal(body, &md) != nil || md.Issuer != oauth.Issuer {
		return nil, "", cmp.Or(ctx.Err(), fmt.Errorf("OIDC discovery: %w", errOAuthFailed))
	}
	if !httpsURL(md.Token) || md.Device != "" && !httpsURL(md.Device) || md.Revocation != "" && !httpsURL(md.Revocation) {
		return nil, "", errMalformedResponse
	}
	return &oauth2.Config{
		ClientID: oauth.CLIClientID, Scopes: []string{"openid", "offline_access"},
		Endpoint: oauth2.Endpoint{TokenURL: md.Token, DeviceAuthURL: md.Device, AuthStyle: oauth2.AuthStyleInParams},
	}, md.Revocation, nil
}

func (m *Client) fetchIdentity(ctx context.Context, method, rawURL, hdrKey, hdrVal string, body io.Reader) (int, []byte, error) {
	ctx, cancel := context.WithTimeout(ctx, discoveryTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, rawURL, body)
	if err != nil {
		return 0, nil, err
	}
	if hdrKey != "" {
		req.Header.Set(hdrKey, hdrVal)
	}
	resp, err := m.http.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	data, err := clientutil.ReadLimited(resp.Body, maxDiscoveryBytes)
	return resp.StatusCode, data, err
}

func (m *Client) oauthContext(ctx context.Context) context.Context {
	c := *m.http
	c.Timeout = defaultHTTPTimeout
	return context.WithValue(ctx, oauth2.HTTPClient, &c)
}

// validOAuthToken checks the parameters of a successful response per [RFC 6749 §5.1]: access_token and a
// case-insensitive token_type are required, refresh_token is optional, and expires_in is only recommended.
//
// [RFC 6749 §5.1]: https://www.rfc-editor.org/rfc/rfc6749.html#section-5.1
func validOAuthToken(token *oauth2.Token) bool {
	return validToken(token.AccessToken) && strings.EqualFold(token.TokenType, "Bearer") && (token.RefreshToken == "" || validToken(token.RefreshToken))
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
		if mapped := oauthErrors[failure.ErrorCode]; mapped != nil {
			return mapped
		}
		if failure.Response.StatusCode == http.StatusUnauthorized {
			return errReauthenticationRequired
		}
		return fmt.Errorf("%w: HTTP %d", errOAuthFailed, failure.Response.StatusCode)
	}
	return errOAuthFailed
}

func validText(value string, maxLen int, minRune rune) bool {
	return value != "" && len(value) <= maxLen && utf8.ValidString(value) && !strings.ContainsFunc(value, func(r rune) bool { return r < minRune || r == 0x7f })
}

func validToken(value string) bool { return validText(value, maxOAuthToken, 0x21) }

func (m *Client) withLock(ctx context.Context, fn func() error) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(m.statePath), privateDirPerm); err != nil {
		return errCredentialUnavailable
	}
	lock := flock.New(m.statePath+".lock", flock.SetPermissions(privateFilePerm))
	if locked, _ := lock.TryLockContext(ctx, 25*time.Millisecond); !locked {
		return cmp.Or(ctx.Err(), errCredentialUnavailable)
	}
	defer func() { _ = lock.Unlock() }()
	return fn()
}

func openPrivateRoot(path string, create bool) (*os.Root, string, error) {
	dir := filepath.Dir(path)
	if create {
		if err := os.MkdirAll(dir, privateDirPerm); err != nil {
			return nil, "", errCredentialUnavailable
		}
	} else if info, err := os.Lstat(dir); err != nil || !info.IsDir() || info.Mode().Perm() != privateDirPerm {
		return nil, "", errCredentialUnavailable
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, "", errCredentialUnavailable
	}
	return root, filepath.Base(path), nil
}

func readCredentialFile(path string) ([]byte, error) {
	root, name, err := openPrivateRoot(path, false)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	info, err := root.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, errNotAuthenticated
	}
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != privateFilePerm {
		return nil, errCredentialUnavailable
	}
	file, err := root.Open(name)
	if err != nil {
		return nil, errCredentialUnavailable
	}
	defer file.Close()
	if opened, err := file.Stat(); err != nil || !os.SameFile(info, opened) || opened.Mode().Perm() != privateFilePerm {
		return nil, errCredentialUnavailable
	}
	data, err := clientutil.ReadLimited(file, maxCredentialBytes)
	if err != nil {
		return nil, errCredentialUnavailable
	}
	return data, nil
}

func writeAtomicFile(path string, data []byte, createDir bool) error {
	root, target, err := openPrivateRoot(path, createDir)
	if err != nil {
		return err
	}
	defer root.Close()
	name := ".auth-" + rand.Text()
	file, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, privateFilePerm)
	if err != nil {
		return errCredentialUnavailable
	}
	defer func() { _ = root.Remove(name) }()
	defer file.Close()
	if _, err := file.Write(data); err != nil || errors.Join(file.Sync(), file.Close()) != nil || root.Rename(name, target) != nil {
		return errCredentialUnavailable
	}
	return nil
}

func (m *Client) writeState(state authState) error {
	data, _ := json.Marshal(state)
	if len(data) > maxCredentialBytes {
		return errCredentialUnavailable
	}
	return writeAtomicFile(m.statePath, data, false)
}

func readPrivateFile(path string) ([]byte, error) {
	data, err := readRegularFile(path, "file", maxStateBytes)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, errNotAuthenticated
	}
	if err != nil {
		return nil, errCredentialUnavailable
	}
	return data, nil
}

func (m *Client) deviceToken(ctx context.Context) (string, error) {
	config, _, err := m.discover(ctx, *m.info.OAuth)
	if err != nil {
		return "", err
	}
	if config.Endpoint.DeviceAuthURL == "" {
		return "", fmt.Errorf("OIDC discovery: %w: issuer does not advertise a device authorization endpoint", errOAuthFailed)
	}
	device, err := config.DeviceAuth(m.oauthContext(ctx))
	if err != nil {
		return "", fmt.Errorf("device authorization: %w", oauthFailure(ctx, err))
	}
	if !httpsURL(device.VerificationURI) || !validText(device.UserCode, 512, 0x20) || !validToken(device.DeviceCode) ||
		device.Interval < 0 || device.Interval > maxPollIntervalSeconds {
		return "", errMalformedResponse
	}
	if _, err := fmt.Fprintf(m.output, "Open %s\nCode: %s\n", device.VerificationURI, device.UserCode); err != nil {
		return "", err
	}
	tokens, err := config.DeviceAccessToken(m.oauthContext(ctx), device)
	if err != nil {
		return "", fmt.Errorf("device token polling: %w", oauthFailure(ctx, err))
	}
	if !validToken(tokens.RefreshToken) {
		return "", errors.New("authorization did not return a refresh token")
	}
	return tokens.RefreshToken, nil
}

func (m *Client) controlToken(ctx context.Context) (string, error) {
	if m.info.OAuth == nil {
		return "", nil
	}
	token, err := m.resourceToken(ctx, m.info.OAuth.AdminAudience)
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
	fetch := func() error { return m.withLock(ctx, func() (err error) { result, err = m.token(ctx, audience); return err }) }
	err := fetch()
	if signedOut(err) && m.interactive {
		if err = m.loginInteractive(ctx); err != nil {
			return nil, err
		}
		err = fetch()
	}
	if signedOut(err) {
		return nil, fmt.Errorf("%w; run holon login %s", err, m.baseURL)
	}
	return result, err
}

func (m *Client) machineToken(ctx context.Context, audience string) (*oauth2.Token, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if cached := m.cachedToken(audience); cached != nil {
		return cached, nil
	}
	config, _, err := m.discover(ctx, *m.info.OAuth)
	if err != nil {
		return nil, err
	}
	creds := *m.machine
	creds.TokenURL, creds.EndpointParams = config.Endpoint.TokenURL, url.Values{"resource": {audience}}
	var assertion string
	if m.assertion != nil {
		if assertion, err = m.assertion(ctx); err != nil {
			return nil, err
		}
		creds.EndpointParams.Set("client_assertion_type", "urn:ietf:params:oauth:client-assertion-type:jwt-bearer")
		creds.EndpointParams.Set("client_assertion", assertion)
	}
	token, err := creds.Token(m.oauthContext(ctx))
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
	status, body, err := m.fetchIdentity(ctx, http.MethodGet, requestURL+"&audience="+url.QueryEscape(m.info.OAuth.Issuer), protocol.HeaderAuthorization, "Bearer "+runner, nil)
	var issued struct{ Value string }
	if err != nil || status != http.StatusOK || json.Unmarshal(body, &issued) != nil || issued.Value == "" {
		return "", fmt.Errorf("GitHub Actions issued no identity token: %w", cmp.Or(ctx.Err(), err, fmt.Errorf("HTTP %d", status)))
	}
	return issued.Value, nil
}

func (config ClientConfig) AppToken(ctx context.Context, resource string) (string, error) {
	m, err := newLocalAuthManager(config)
	if err != nil {
		return "", err
	}
	ep, err := url.Parse(resource)
	if err != nil {
		return "", err
	}
	if _, _, ok := protocol.ParseSessionAudience(m.baseURL, ep.Scheme+"://"+ep.Host); !ok {
		return "", nil
	}
	if err := m.connect(ctx); err != nil || m.info.OAuth == nil {
		return "", err
	}
	token, err := m.resourceToken(ctx, resource)
	if err != nil {
		return "", err
	}
	return token.AccessToken, nil
}

type httpError struct {
	StatusCode                  int
	Code, Message, Output, Move string
}

func (e *httpError) Error() string {
	base := fmt.Sprintf("control API request returned status %d", e.StatusCode)
	if e.Code == "" {
		return base
	}
	return strings.TrimSuffix(fmt.Sprintf("%s (%s): %s", base, e.Code, e.Message), ": ")
}

func HTTPStatus(err error) int {
	if f, ok := errors.AsType[*protocol.Error](err); ok {
		return cmp.Or(protocolHTTPStatus[f.Code], http.StatusServiceUnavailable)
	}
	if f, ok := errors.AsType[*httpError](err); ok {
		return f.StatusCode
	}
	return 0
}

func parseErrorResponse(data []byte, token string, status int) (code, message, output string) {
	var body struct {
		protocol.ErrorResponse
		Output string `json:"output"`
	}
	if json.Unmarshal(data, &body) != nil || body.Error.Code == "" || len(body.Error.Code) > 128 ||
		strings.Trim(body.Error.Code, "abcdefghijklmnopqrstuvwxyz0123456789_-") != "" {
		return "", "", ""
	}
	if status >= 400 && status < 500 && !strings.ContainsFunc(body.Error.Message, unicode.IsControl) && (token == "" || !strings.Contains(body.Error.Message, token)) {
		message = body.Error.Message
		if message != "" && (token == "" || !strings.Contains(body.Output, token)) {
			output = body.Output
		}
	}
	return body.Error.Code, message, output
}

func checkHTTPStatus(req *http.Request, resp *http.Response, data []byte, token string) error {
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	code, msg, out := parseErrorResponse(data, token, resp.StatusCode)
	failure := &httpError{StatusCode: resp.StatusCode, Code: code, Message: msg, Output: out}
	if loc, err := resp.Location(); err == nil && loc.Host != req.URL.Host &&
		(resp.StatusCode == http.StatusMovedPermanently || resp.StatusCode == http.StatusPermanentRedirect) {
		failure.Move, _ = protocol.CanonicalOrigin("https://" + loc.Host)
	}
	return failure
}

func readBounded(body io.Reader, limit int64) ([]byte, error) {
	data, err := clientutil.ReadLimited(body, limit)
	if errors.Is(err, clientutil.ErrContentTooLarge) {
		return nil, errResponseTooLarge
	}
	return data, err
}

func (m *Client) send(ctx context.Context, host protocol.Host, path, token string, body io.Reader, contentType string, stream io.Writer, result any) error {
	client, reqCtx, method, timeout := *m.http, ctx, http.MethodGet, defaultHTTPTimeout
	if body != nil {
		method, timeout = http.MethodPost, 5*time.Minute
	}
	if body != nil || stream != nil {
		client.Timeout = 0
	}
	if stream == nil {
		var cancel context.CancelFunc
		reqCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	origin, _ := protocol.HostOrigin(m.baseURL, host, "")
	req, err := http.NewRequestWithContext(reqCtx, method, origin+path, body)
	if err != nil {
		return err
	}
	if contentType != "" {
		req.Header.Set(protocol.HeaderContentType, contentType)
	}
	if uid := m.info.Installation.UID; uid != "" {
		req.Header.Set(protocol.HeaderInstallationUID, uid)
	}
	resp, err := client.Do(clientutil.Bearer(req, origin, token))
	if err != nil {
		return cmp.Or(reqCtx.Err(), err)
	}
	defer resp.Body.Close()
	if stream != nil && resp.StatusCode == http.StatusOK {
		if mt, _, err := mime.ParseMediaType(resp.Header.Get(protocol.HeaderContentType)); err != nil || mt != "text/plain" {
			return errMalformedResponse
		}
		_, err = io.Copy(stream, resp.Body)
		return err
	}
	data, err := readBounded(resp.Body, maxHTTPBody)
	if err != nil {
		if errors.Is(err, errResponseTooLarge) {
			return err
		}
		return errMalformedResponse
	}
	if err := checkHTTPStatus(req, resp, data, token); err != nil {
		return err
	}
	if result != nil && json.Unmarshal(data, result) != nil {
		return errMalformedResponse
	}
	return nil
}

func (m *Client) Call(ctx context.Context, host protocol.Host, tool string, input, output any) error {
	token, err := m.controlToken(ctx)
	if err != nil {
		return err
	}
	origin, _ := protocol.HostOrigin(m.baseURL, host, "")
	data, err := json.Marshal(input)
	if err != nil {
		return err
	}
	if len(data) > maxRequestBody {
		return clientutil.ErrContentTooLarge
	}
	timeout := defaultHTTPTimeout
	switch tool {
	case protocol.ToolCreateSession, protocol.ToolUpdateSession, protocol.ToolDeleteSession:
		timeout = 5 * time.Minute
	}
	if req, ok := input.(protocol.GetSessionRequest); ok && req.Revision != "" {
		timeout = max(timeout, sessionWait+15*time.Second)
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	client := *m.http
	client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		req = clientutil.Bearer(req, origin, token)
		req.Header.Set(protocol.HeaderInstallationUID, m.info.Installation.UID)
		resp, err := cmp.Or(m.http.Transport, http.DefaultTransport).RoundTrip(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		body, err := readBounded(resp.Body, 2*typegen.MaxContractBytes+maxHTTPBody)
		if err != nil {
			return nil, err
		}
		if err := checkHTTPStatus(req, resp, body, token); err != nil {
			return nil, err
		}
		resp.Body = io.NopCloser(bytes.NewReader(body))
		return resp, nil
	})
	session, err := mcp.NewClient(&mcp.Implementation{Name: "holon", Version: "cli"}, nil).Connect(ctx,
		&mcp.StreamableClientTransport{Endpoint: origin + protocol.MCPPath, HTTPClient: &client, DisableStandaloneSSE: true},
		&mcp.ClientSessionOptions{ProtocolVersion: bridgeproxy.CurrentVersion})
	if err != nil {
		return err
	}
	defer session.Close()
	result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: json.RawMessage(data)})
	if err != nil {
		return err
	}
	encoded, err := json.Marshal(result.StructuredContent)
	if err != nil || string(encoded) == "null" {
		return errMalformedResponse
	}
	if result.IsError {
		if code, msg, _ := parseErrorResponse(encoded, token, http.StatusBadRequest); code != "" {
			return &protocol.Error{Code: code, Message: msg}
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

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func (m *Client) serves(ctx context.Context, location, origin, token string) bool {
	ctx, cancel := context.WithTimeout(ctx, defaultHTTPTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, location, nil)
	if err != nil {
		return false
	}
	resp, err := m.http.Do(clientutil.Bearer(req, origin, token))
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode < http.StatusBadRequest
}

func (m *Client) fetchInfo(ctx context.Context) (protocol.Info, error) {
	var info protocol.Info
	if err := m.send(ctx, protocol.BaseHost, protocol.APIPathInfo, "", nil, "", nil, &info); err != nil {
		if f, ok := errors.AsType[*httpError](err); ok && f.Move != "" {
			return protocol.Info{}, fmt.Errorf("this installation moved to %s; run holon login %s", f.Move, f.Move)
		}
		return protocol.Info{}, err
	}
	if len(info.Version) > maxInfoField || !protocol.ValidImageRepositoryPrefix(info.ImageRepositoryPrefix) {
		return protocol.Info{}, errMalformedResponse
	}
	if err := validateOAuth(info.OAuth); err != nil {
		return protocol.Info{}, err
	}
	expectedAdmin, _ := protocol.HostOrigin(m.baseURL, protocol.AdminHost, "")
	if info.Installation.Origin != m.baseURL || info.Installation.Validate() != nil || info.OAuth != nil && info.OAuth.AdminAudience != expectedAdmin {
		return protocol.Info{}, errMalformedResponse
	}
	return info, nil
}

func validateOAuth(oauth *protocol.OAuthInfo) error {
	if oauth == nil {
		return nil
	}
	if aud, err := url.Parse(oauth.AdminAudience); !validText(strings.TrimSpace(oauth.CLIClientID), 1024, 0x20) || len(oauth.CLIClientID) > 1024 ||
		len(oauth.AdminAudience) > maxInfoField || err != nil || !aud.IsAbs() || strings.Contains(oauth.AdminAudience, "#") {
		return errMalformedResponse
	}
	if issuer, err := url.Parse(oauth.Issuer); err != nil || !httpsURL(oauth.Issuer) ||
		strings.TrimSpace(oauth.Issuer) != oauth.Issuer || issuer.RawQuery != "" || issuer.RawPath != "" {
		return errors.New("invalid issuer")
	}
	return nil
}

func httpsURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "https" && u.Host != "" && u.User == nil && u.Fragment == ""
}
