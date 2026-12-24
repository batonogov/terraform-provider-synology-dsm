package client

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/terraform-plugin-log/tflog"
)

const (
	defaultHTTPTimeout = 30 * time.Second
	// defaultSlowTimeout covers lifecycle calls that block while DSM works:
	// SYNO.Docker.Project.update and the project build/start/stop/delete actions
	// only once Container Manager has settled, which on a NAS busy pulling
	// images outlasts a read timeout several times over. A late response was
	// being treated as a failure while DSM had in fact completed the write
	// (issue #70), and a build cut off at the read timeout failed while DSM
	// went on pulling images and starting containers (issue #153).
	defaultSlowTimeout = 5 * time.Minute
	maxRetries         = 3
	retryBaseDelay     = 500 * time.Millisecond
)

type APIResponse struct {
	Success bool            `json:"success"`
	Data    json.RawMessage `json:"data,omitempty"`
	Error   *APIError       `json:"error,omitempty"`
}

type Client struct {
	httpClient *http.Client
	// slowClient carries the same transport with a longer timeout, for calls
	// whose duration is bounded by DSM's own work rather than by the network.
	slowClient *http.Client
	baseURL    string
	username   string
	password   string
	// deviceName and deviceID identify a device DSM already trusts, which is what
	// lets an account with two-factor authentication sign in without a one-time
	// code. Set once by SetTrustedDevice before the first Login, read-only after.
	deviceName string
	deviceID   string
	// sessionID and synoToken are read on every API call (buildParams) and
	// written on Login/re-login. sessMu (RWMutex) guards their access: readers
	// take RLock (concurrent), writers take Lock. This prevents the data race
	// where a concurrent re-login updates the session while another goroutine
	// is reading it for a request.
	sessionID string
	synoToken string
	sessMu    sync.RWMutex
	// loginMu serializes concurrent re-login attempts: if several goroutines hit
	// a 119 at once, only one Login is in flight at a time. Waiters still perform
	// their own Login after acquiring the lock (each new SID is valid), so a 119
	// storm results in up to N logins rather than 1; this trades a little extra
	// auth traffic for simplicity. Distinct from sessMu so that holding loginMu
	// during Login's network I/O does not block request param building.
	loginMu sync.Mutex
	// mu serializes read-modify-write sequences for APIs that DSM exposes as a
	// whole-list "set" (share permissions, user quotas). Without it, Terraform's
	// default parallelism (-parallelism=10) causes lost updates: each resource
	// reads the full list, mutates one entry, and writes it back, so concurrent
	// writers clobber each other. See SetSharePermission / SetUserQuota.
	mu sync.Mutex
	// packageMu serializes Package Center install and uninstall operations.
	// DSM exposes a single global package queue and rejects overlapping changes
	// as "Package Center is busy". Keep this separate from mu because package
	// operations may take minutes while share permission updates are unrelated.
	packageMu sync.Mutex
	// containerProjectMu serializes Container Manager project mutations. A
	// project update is a multi-step stop/update/build/start sequence, and DSM's
	// compose engine cannot safely run overlapping lifecycle operations.
	containerProjectMu sync.Mutex
	// shareMu serializes shared folder create/update/delete. DSM handles share
	// mutations one at a time no matter what the caller asks for: overlapping
	// SYNO.Core.Share calls are rejected with 3328, and a call issued while an
	// earlier mutation is still settling gets 3300. Terraform's default
	// parallelism makes both routine, so the client queues them itself.
	// Reads (get/list) stay outside this lock: they are safe to run concurrently,
	// and covering them would only lengthen the critical section. CreateShare and
	// UpdateShare read the share back after mutateShare has already released the
	// lock — but GetShare must still never acquire shareMu, or the first mutation
	// that reads before releasing would deadlock.
	shareMu sync.Mutex
	// reverseProxyMu serializes SYNO.Core.AppPortal.ReverseProxy mutations.
	//
	// Unlike share permissions, this API is not a whole-list "set": create,
	// update, and delete each address a single entry. The lock is still required,
	// for two reasons. First, DSM keeps all entries in one datastore
	// (ReverseProxy.json) which it rewrites and re-renders into nginx on every
	// mutation, so overlapping writes can drop an entry. Second, and unavoidably
	// on the client side, create is not atomic here: DSM's create answers
	// {"success":true} without a usable UUID, so the client must list before (to
	// reject duplicates) and after (to learn the UUID). Terraform's default
	// parallelism makes those windows overlap routinely.
	//
	// Reads stay outside the lock, and the internal helpers used inside a
	// critical section (getReverseProxy, findReverseProxyByDescription) must
	// never take it, or every mutation would deadlock on its own read-back.
	reverseProxyMu sync.Mutex
	// firewallRuleOrder remembers the priority this provider was asked to give
	// each firewall rule it has written, keyed profile → adapter → rule name.
	//
	// A firewall rule's priority is its index in the profile's list, and DSM has
	// no per-rule API: every write rewrites the whole list. Terraform creates
	// independent resources concurrently and in arbitrary order, so a write that
	// only knows about its own rule can do no better than clamp it to the end of
	// whatever list happens to exist at that moment — which leaves the final
	// order dependent on scheduling. Remembering the priorities lets every write
	// lay the whole list out deterministically, so the last write of an apply
	// always lands on the configured order no matter what order the writes came
	// in. Guarded by mu, which every firewall write already holds.
	firewallRuleOrder map[string]map[string]map[string]int
	// localIP is the source address of the TCP connection this client uses to
	// reach DSM, captured by the transport's dialer. The firewall resource needs
	// it to answer "would this rule set cut off the session I am talking over?".
	// Guarded by localMu because dials happen on arbitrary goroutines.
	localIP net.IP
	localMu sync.RWMutex
}

func NewClient(host, username, password string, insecureTLS bool) *Client {
	return NewClientWithTimeout(host, username, password, insecureTLS, defaultHTTPTimeout)
}

// NewClientWithTimeout builds a client whose ordinary requests use the given
// timeout. Zero means the default.
//
// Lifecycle calls do not use it: creating a Container Manager project or writing
// a compose file blocks while DSM settles, which on a busy NAS routinely outlasts
// any timeout appropriate for a read. Those go through slowClient instead.
func NewClientWithTimeout(host, username, password string, insecureTLS bool, timeout time.Duration) *Client {
	c := &Client{
		baseURL:  strings.TrimRight(host, "/"),
		username: username,
		password: password,
	}

	transport := &http.Transport{}
	if insecureTLS {
		transport.TLSClientConfig = &tls.Config{
			InsecureSkipVerify: true,
		}
	}

	// Record the local address of every connection to DSM. This is the only
	// reliable way to learn which source IP our own management session uses, and
	// the firewall lockout guard is built on it. It costs one type assertion per
	// dial, and dials are rare because the transport pools connections.
	dialer := &net.Dialer{Timeout: defaultHTTPTimeout, KeepAlive: 30 * time.Second}
	transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := dialer.DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		if tcpAddr, ok := conn.LocalAddr().(*net.TCPAddr); ok {
			c.setLocalIP(tcpAddr.IP)
		}
		return conn, nil
	}

	if timeout <= 0 {
		timeout = defaultHTTPTimeout
	}
	slowTimeout := timeout
	if slowTimeout < defaultSlowTimeout {
		slowTimeout = defaultSlowTimeout
	}

	c.httpClient = &http.Client{Timeout: timeout, Transport: transport}
	c.slowClient = &http.Client{Timeout: slowTimeout, Transport: transport}
	return c
}

func (c *Client) setLocalIP(ip net.IP) {
	c.localMu.Lock()
	defer c.localMu.Unlock()
	c.localIP = ip
}

// LocalIP returns the source address this client's connections to DSM originate
// from, or nil if no connection has been established yet.
//
// Caveat worth stating at the call site: this is the address as seen from *this*
// host. If anything NATs the traffic between here and the NAS, DSM sees a
// different source and a lockout check based on this value can be wrong in both
// directions.
func (c *Client) LocalIP() net.IP {
	c.localMu.RLock()
	defer c.localMu.RUnlock()
	return c.localIP
}

// ManagementPort returns the TCP port this client reaches DSM on, deriving the
// scheme default when the URL carries no explicit port (5001 for https, 5000 for
// http — DSM's defaults, not the web defaults of 443/80).
func (c *Client) ManagementPort() int {
	u, err := url.Parse(c.baseURL)
	if err != nil {
		return 0
	}
	if p := u.Port(); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil {
			return 0
		}
		return n
	}
	if u.Scheme == "https" {
		return 5001
	}
	return 5000
}

// SetTrustedDevice makes every Login present a device DSM already trusts, so an
// account with two-factor authentication signs in without a one-time code. DSM
// issues the id to a login sent with enable_device_token=yes and a valid code,
// and ties it to the device name used then, so both are needed.
//
// A one-time code is deliberately not an option here. It works once, while one
// `terraform apply` signs in at least twice (the plan and the apply each
// configure the provider) and again whenever a session expires mid-run.
//
// Call it before the first Login; it is not safe to call concurrently with one.
func (c *Client) SetTrustedDevice(name, id string) {
	c.deviceName = name
	c.deviceID = id
}

// Login opens a DSM session. The request is a POST because it carries the
// account password and possibly a device id: a query string ends up in the
// access logs of DSM and of any proxy in front of it, a form body does not.
func (c *Client) Login(ctx context.Context) error {
	params := url.Values{}
	params.Set("api", "SYNO.API.Auth")
	params.Set("version", "7")
	params.Set("method", "login")
	params.Set("account", c.username)
	params.Set("passwd", c.password)
	params.Set("format", "sid")
	params.Set("enable_syno_token", "yes")

	if c.deviceID != "" {
		params.Set("device_name", c.deviceName)
		params.Set("device_id", c.deviceID)
	}

	resp, err := c.executeRequest(ctx, params, http.MethodPost)
	if err != nil {
		return fmt.Errorf("login failed: %w", err)
	}

	var result struct {
		SID       string `json:"sid"`
		SynoToken string `json:"synotoken"`
	}
	if err := json.Unmarshal(resp.Data, &result); err != nil {
		return fmt.Errorf("parse login response: %w", err)
	}

	c.setSession(result.SID, result.SynoToken)
	return nil
}

// setSession updates the stored session credentials under sessMu (write lock).
func (c *Client) setSession(sid, token string) {
	c.sessMu.Lock()
	defer c.sessMu.Unlock()
	c.sessionID = sid
	c.synoToken = token
}

// session returns a snapshot of the current session credentials under sessMu
// (read lock). Callers must not hold the returned values across a re-login if
// they need a consistent pair with a single request — use them immediately.
func (c *Client) session() (sid, token string) {
	c.sessMu.RLock()
	defer c.sessMu.RUnlock()
	return c.sessionID, c.synoToken
}

func (c *Client) Logout(ctx context.Context) error {
	params := url.Values{}
	params.Set("api", "SYNO.API.Auth")
	params.Set("version", "7")
	params.Set("method", "logout")

	_, err := c.doGetRequest(ctx, params)
	c.setSession("", "")
	return err
}

func (c *Client) DoAPI(ctx context.Context, api, version, method string, extraParams url.Values) (json.RawMessage, error) {
	params := c.buildParams(api, version, method, extraParams)

	resp, err := c.doRequestWithRetry(ctx, params, http.MethodGet)
	if err != nil {
		return nil, err
	}
	return resp.Data, nil
}

func (c *Client) DoAPIPost(ctx context.Context, api, version, method string, extraParams url.Values) (json.RawMessage, error) {
	params := c.buildParams(api, version, method, extraParams)

	resp, err := c.doRequestWithRetry(ctx, params, http.MethodPost)
	if err != nil {
		return nil, err
	}
	return resp.Data, nil
}

func (c *Client) buildParams(api, version, method string, extraParams url.Values) url.Values {
	params := url.Values{}
	params.Set("api", api)
	params.Set("version", version)
	params.Set("method", method)

	sid, token := c.session()
	if sid != "" {
		params.Set("_sid", sid)
	}
	if token != "" {
		params.Set("SynoToken", token)
	}

	for k, vs := range extraParams {
		for _, v := range vs {
			params.Set(k, v)
		}
	}

	return params
}

// slowCallKey marks a context as belonging to a lifecycle call, so the request
// layer picks the long-timeout client. It travels in the context rather than in
// a parameter because every call goes through the same DoAPI/DoAPIPost surface,
// and threading a flag through all of them would touch every caller to serve a
// handful.
type slowCallKey struct{}

// WithSlowCall marks ctx as a call whose duration is bounded by DSM's own work
// rather than by the network.
func WithSlowCall(ctx context.Context) context.Context {
	return context.WithValue(ctx, slowCallKey{}, true)
}

func (c *Client) clientFor(ctx context.Context) *http.Client {
	if slow, _ := ctx.Value(slowCallKey{}).(bool); slow && c.slowClient != nil {
		return c.slowClient
	}
	return c.httpClient
}

// IsTimeoutError reports whether err is a request that never got an answer in
// time — as opposed to an answer that said no. DSM may well have completed the
// work, so callers can re-check rather than assume failure.
func IsTimeoutError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return netErr.Timeout()
	}
	return false
}

func (c *Client) doGetRequest(ctx context.Context, params url.Values) (*APIResponse, error) {
	return c.executeRequest(ctx, params, http.MethodGet)
}

func (c *Client) executeRequest(ctx context.Context, params url.Values, httpMethod string) (*APIResponse, error) {
	var req *http.Request
	var err error

	endpoint := c.baseURL + "/webapi/entry.cgi"

	switch httpMethod {
	case http.MethodPost:
		queryParams := url.Values{}
		if params.Get("_sid") != "" {
			queryParams.Set("_sid", params.Get("_sid"))
		}
		if params.Get("SynoToken") != "" {
			queryParams.Set("SynoToken", params.Get("SynoToken"))
		}
		params.Del("_sid")
		params.Del("SynoToken")

		reqURL := endpoint
		if len(queryParams) > 0 {
			reqURL += "?" + queryParams.Encode()
		}
		req, err = http.NewRequestWithContext(ctx, http.MethodPost, reqURL, strings.NewReader(params.Encode()))
		if err != nil {
			return nil, fmt.Errorf("create request: %w", err)
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	default:
		req, err = http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"?"+params.Encode(), nil)
		if err != nil {
			return nil, fmt.Errorf("create request: %w", err)
		}
	}

	tflog.Debug(ctx, "DSM request", map[string]interface{}{
		"http_method": httpMethod,
		"api":         params.Get("api"),
		"api_method":  params.Get("method"),
		"version":     params.Get("version"),
		"url":         endpoint,
		"params":      redactParams(params),
	})

	started := time.Now()
	resp, err := c.clientFor(ctx).Do(req)
	if err != nil {
		// A transport failure quotes the full request URL, query included;
		// redact it before it reaches the log or the returned error (issue #154).
		err = redactURLError(err)
		tflog.Debug(ctx, "DSM request failed before a response", map[string]interface{}{
			"api":        params.Get("api"),
			"api_method": params.Get("method"),
			"elapsed_ms": time.Since(started).Milliseconds(),
			"error":      err.Error(),
		})
		return nil, fmt.Errorf("http request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	// Read the body whole rather than streaming it into the decoder: the same
	// bytes have to serve both the decoder and the log, and a body that failed to
	// parse is precisely the one worth seeing. DSM's envelopes are small; the two
	// calls that are not (a file upload and a download) never come through here.
	body, readErr := io.ReadAll(resp.Body)
	if readErr != nil {
		return nil, fmt.Errorf("read response body: %w", readErr)
	}

	loggedBody := truncate(string(body))
	if isLogin(params) {
		// The answer to a login is nothing but credentials: the session id, the
		// SynoToken and the device id, which stands in for the second factor.
		loggedBody = redactedValue
	}
	tflog.Debug(ctx, "DSM response", map[string]interface{}{
		"api":          params.Get("api"),
		"api_method":   params.Get("method"),
		"status":       resp.StatusCode,
		"elapsed_ms":   time.Since(started).Milliseconds(),
		"body":         loggedBody,
		"body_bytes":   len(body),
		"content_type": resp.Header.Get("Content-Type"),
	})

	if resp.StatusCode != http.StatusOK {
		// A web page here rather than an envelope means the request handler died:
		// DSM's own web server answers 502 (and on some builds 404) with its error
		// page when synoscgi crashes. Confirmed against virtual DSM 7.2.2, where a
		// firewall profile carrying any non-empty rule array does exactly this
		// (see .pi/recon-firewall-vdsm-2026-08-24.md). Reporting it as a bare
		// status plus a wall of HTML buries the one fact that matters.
		if looksLikeHTML(body) {
			return nil, fmt.Errorf(
				"%s %s: DSM answered HTTP %d with a web page instead of a JSON envelope. That is what its web server "+
					"returns when the request handler crashes rather than replying, so the payload most likely reached a "+
					"part of DSM that could not parse it. The session is fine and nothing was necessarily written; "+
					"run with TF_LOG=DEBUG to see the exact request body",
				params.Get("api"), params.Get("method"), resp.StatusCode)
		}
		return nil, fmt.Errorf("unexpected status %d: %s", resp.StatusCode, string(body))
	}

	var apiResp APIResponse
	if err := json.Unmarshal(body, &apiResp); err != nil {
		// A DSM that answers HTML here is not a parse problem to shrug at: it is
		// how synoscgi reports having crashed, which is a real failure mode of the
		// firewall APIs (see .pi/recon-firewall-vdsm-2026-08-24.md). Saying so
		// beats "invalid character '<'".
		if looksLikeHTML(body) {
			return nil, fmt.Errorf(
				"%s %s: DSM answered an HTML page instead of a JSON envelope, which is what its web server returns when "+
					"the request handler crashes rather than replying; run with TF_LOG=DEBUG to see the exact request: %w",
				params.Get("api"), params.Get("method"), err)
		}
		return nil, fmt.Errorf("decode response: %w", err)
	}

	if !apiResp.Success {
		if apiResp.Error != nil {
			// The API name is not on the wire; it comes from the request we just
			// sent and is what makes a code above 3000 interpretable.
			apiResp.Error.API = params.Get("api")
			return nil, apiResp.Error
		}
		return nil, fmt.Errorf("api returned success=false with no error details")
	}

	return &apiResp, nil
}

func (c *Client) doRequestWithRetry(ctx context.Context, params url.Values, httpMethod string) (*APIResponse, error) {
	var lastErr error
	reloggedIn := false

	for attempt := range maxRetries {
		if attempt > 0 {
			delay := time.Duration(math.Pow(2, float64(attempt-1))) * retryBaseDelay
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(delay):
			}
		}

		resp, err := c.executeRequest(ctx, params, httpMethod)
		if err != nil {
			lastErr = err
			// Error 119 = "SID not found or invalid" (session expired). DSM
			// sessions are short-lived; a long apply can outlive the SID.
			// Re-login once and retry with a fresh session.
			//
			// Only once, though: some APIs (SYNO.Core.User.Home in particular)
			// also answer 119 when the session is perfectly valid but the account
			// is not the built-in admin. Retrying that would burn every attempt on
			// pointless logins and surface as "max retries exceeded", hiding the
			// real cause — so a 119 that survives a fresh session is returned as is.
			if isSessionExpiredError(err) && !reloggedIn {
				if relErr := c.relogin(ctx); relErr != nil {
					return nil, fmt.Errorf("re-login after expired session: %w (original: %v)", relErr, err)
				}
				reloggedIn = true
				params = c.refreshSessionParams(params)
				continue
			}
			if isSessionExpiredError(err) {
				return nil, err
			}
			if isTransientError(err) {
				continue
			}
			return nil, err
		}
		return resp, nil
	}

	return nil, fmt.Errorf("max retries exceeded: %w", lastErr)
}

// relogin serializes concurrent re-login attempts via loginMu (so only one
// goroutine performs the network Login) and re-authenticates. It does NOT hold
// loginMu across request param building: sessMu independently guards the
// session fields, so other goroutines keep building requests with a consistent
// (possibly stale) session snapshot during the re-login.
func (c *Client) relogin(ctx context.Context) error {
	c.loginMu.Lock()
	defer c.loginMu.Unlock()
	return c.Login(ctx)
}

// refreshSessionParams rebuilds the auth params (_sid, SynoToken) after a
// re-login, preserving all other query parameters.
func (c *Client) refreshSessionParams(params url.Values) url.Values {
	sid, token := c.session()
	if sid != "" {
		params.Set("_sid", sid)
	} else {
		params.Del("_sid")
	}
	if token != "" {
		params.Set("SynoToken", token)
	} else {
		params.Del("SynoToken")
	}
	return params
}

// isTransientError detects transport-level failures worth retrying. It matches
// on the message because net/http returns most of these as opaque errors.
//
// A DSM API error is never transient by this rule: those carry a code, and the
// codes worth retrying are decided explicitly per API. Checking that first also
// keeps the heuristic from tripping over the human-readable code descriptions —
// "the session timed out" (106) must not be mistaken for a network timeout.
func isTransientError(err error) bool {
	if err == nil {
		return false
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "connection refused") ||
		strings.Contains(msg, "timeout") ||
		strings.Contains(msg, "temporary") ||
		strings.Contains(msg, "EOF")
}

// isSessionExpiredError detects DSM API error 119 ("SID not found or invalid"),
// which signals that the session has expired and a re-login is required.
func isSessionExpiredError(err error) bool {
	return IsAPIError(err, 119)
}

func boolParam(v bool) string {
	return strconv.FormatBool(v)
}

// UsesTLS reports whether DSM is reached over HTTPS. Callers use it to warn
// about operations that put credentials on the wire, such as the password
// confirmation required for root-owned scheduled tasks.
func (c *Client) UsesTLS() bool {
	return strings.HasPrefix(strings.ToLower(c.baseURL), "https://")
}
