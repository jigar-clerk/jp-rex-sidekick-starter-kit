package main

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/user"
	"runtime"
	"strings"
	"sync"
	"time"
)

// The Plain tab reads Plain through the Plain MCP server
// (https://mcp.plain.com/mcp), the same server Claude Code's `plain` MCP talks
// to. It speaks MCP's streamable HTTP transport itself and calls the server's
// tools, such as getThreads and getThreadDetails.
//
// The server wants an OAuth token. The sidekick signs in on its own, as its
// own OAuth client, instead of borrowing Claude Code's token: that one lasts
// about an hour and only Claude Code renews it, and refreshing it here could
// rotate Claude Code's refresh token out from under it. `rex-sidekick plain
// login` (or L on the tab) registers a client with Plain's sign-in server,
// opens the browser to sign in and pick the workspace, and keeps the tokens in
// the macOS Keychain. They're refreshed as they expire and never written to a
// file or printed.

const (
	defaultPlainMCPURL = "https://mcp.plain.com/mcp"
	mcpProtocolVersion = "2025-06-18"
	// plainKeychainService names the Keychain item holding the sidekick's
	// Plain sign-in. It's the sidekick's own, apart from Claude Code's.
	plainKeychainService = "rex-sidekick plain-mcp"
	plainOAuthScope      = "openid offline_access"
	plainLoginTimeout    = 5 * time.Minute
)

func plainMCPURL() string {
	return cmp.Or(plainSetting("REX_SIDEKICK_PLAIN_MCP_URL"), defaultPlainMCPURL)
}

// errPlainSignedOut means the sidekick has no Plain sign-in that works, so
// the tab says how to sign in instead of showing an error.
var errPlainSignedOut = errors.New("not signed in to Plain")

// plainAuth is the sidekick's Plain sign-in, as kept in the Keychain.
type plainAuth struct {
	MCPURL       string    `json:"mcp_url"`
	TokenURL     string    `json:"token_url"`
	ClientID     string    `json:"client_id"`
	AccessToken  string    `json:"access_token"`
	RefreshToken string    `json:"refresh_token"`
	ExpiresAt    time.Time `json:"expires_at"`
}

// plainAuthStore keeps the sign-in. A variable so tests never touch the
// Keychain.
var plainAuthStore interface {
	Load() (*plainAuth, error) // nil, nil when there's none
	Save(*plainAuth) error
	Delete() error
} = keychainStore{service: plainKeychainService}

// keychainStore keeps one JSON value in a macOS Keychain generic password.
// The secret goes to `security` on stdin, never on its command line, where
// other processes could read it.
type keychainStore struct{ service string }

const securityBin = "/usr/bin/security"

func keychainAccount() string {
	if u, err := user.Current(); err == nil && u.Username != "" {
		return u.Username
	}
	return "rex-sidekick"
}

func (k keychainStore) Load() (*plainAuth, error) {
	if runtime.GOOS != "darwin" {
		return nil, errors.New("signing in to Plain needs the macOS Keychain")
	}
	out, err := exec.Command(securityBin, "find-generic-password", "-s", k.service, "-a", keychainAccount(), "-w").Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && ee.ExitCode() == 44 { // not found
			return nil, nil
		}
		return nil, fmt.Errorf("reading the Keychain: %w", err)
	}
	var a plainAuth
	if err := json.Unmarshal(bytes.TrimSpace(out), &a); err != nil {
		return nil, errors.New("the Plain sign-in in the Keychain is unreadable; sign in again")
	}
	return &a, nil
}

func (k keychainStore) Save(a *plainAuth) error {
	if runtime.GOOS != "darwin" {
		return errors.New("signing in to Plain needs the macOS Keychain")
	}
	data, err := json.Marshal(a)
	if err != nil {
		return err
	}
	// security -i reads commands from stdin. The JSON has no single quotes
	// (tokens and URLs don't), so single-quoting it is enough.
	if bytes.ContainsAny(data, "'\n") {
		return errors.New("can't store the Plain sign-in: unexpected characters")
	}
	cmd := exec.Command(securityBin, "-i")
	cmd.Stdin = strings.NewReader(fmt.Sprintf("add-generic-password -U -s '%s' -a '%s' -l '%s' -w '%s'\n",
		k.service, keychainAccount(), k.service, data))
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("saving to the Keychain: %v: %s", err, truncate(strings.TrimSpace(string(out)), 200))
	}
	return nil
}

func (k keychainStore) Delete() error {
	err := exec.Command(securityBin, "delete-generic-password", "-s", k.service, "-a", keychainAccount()).Run()
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ExitCode() == 44 {
		return nil
	}
	return err
}

// plainHTTP is the client for Plain's MCP and sign-in servers.
var plainHTTP = &http.Client{Timeout: 30 * time.Second}

// plainTokenMu keeps two fetches from refreshing the token at once.
var plainTokenMu sync.Mutex

// plainAccessToken returns a token for the MCP server. With stale set, the
// server just turned the current one down, so it refreshes regardless.
func plainAccessToken(stale string) (string, error) {
	plainTokenMu.Lock()
	defer plainTokenMu.Unlock()
	// Read the Keychain every time: another sidekick may have refreshed.
	a, err := plainAuthStore.Load()
	if err != nil {
		return "", err
	}
	if a == nil || a.AccessToken == "" || a.MCPURL != plainMCPURL() {
		return "", errPlainSignedOut
	}
	if a.AccessToken != stale && time.Until(a.ExpiresAt) > time.Minute {
		return a.AccessToken, nil
	}
	if a.RefreshToken == "" || a.TokenURL == "" {
		return "", errPlainSignedOut
	}
	tok, err := plainTokenRequest(a.TokenURL, url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {a.RefreshToken},
		"client_id":     {a.ClientID},
		"resource":      {a.MCPURL},
	})
	if errors.Is(err, errPlainSignedOut) {
		// Plain refused the refresh token, maybe because another sidekick
		// used it first. If that one saved a new sign-in, use it.
		if b, _ := plainAuthStore.Load(); b != nil && b.RefreshToken != a.RefreshToken && time.Until(b.ExpiresAt) > time.Minute {
			return b.AccessToken, nil
		}
		return "", errPlainSignedOut
	}
	if err != nil {
		return "", err
	}
	a.AccessToken = tok.AccessToken
	if tok.RefreshToken != "" {
		a.RefreshToken = tok.RefreshToken
	}
	a.ExpiresAt = tok.expiresAt()
	if err := plainAuthStore.Save(a); err != nil {
		return "", err
	}
	return a.AccessToken, nil
}

type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int    `json:"expires_in"`
}

func (t tokenResponse) expiresAt() time.Time {
	return time.Now().Add(time.Duration(cmp.Or(t.ExpiresIn, 3600)) * time.Second)
}

// plainTokenRequest posts to the token endpoint. Its errors carry the OAuth
// error code at most, never the body, which could hold a token.
func plainTokenRequest(tokenURL string, form url.Values) (tokenResponse, error) {
	resp, err := plainHTTP.PostForm(tokenURL, form)
	if err != nil {
		return tokenResponse{}, fmt.Errorf("plain sign-in: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var r struct {
		tokenResponse
		Error string `json:"error"`
	}
	_ = json.Unmarshal(raw, &r)
	if resp.StatusCode != http.StatusOK || r.AccessToken == "" {
		if r.Error == "invalid_grant" || r.Error == "invalid_client" {
			return tokenResponse{}, errPlainSignedOut
		}
		return tokenResponse{}, fmt.Errorf("plain sign-in: HTTP %d %s", resp.StatusCode, r.Error)
	}
	return r.tokenResponse, nil
}

// plainMCP is a session with the Plain MCP server. One is shared by the tab's
// fetches, which may run at once.
type plainMCP struct {
	mu      sync.Mutex
	url     string
	token   string
	session string // Mcp-Session-Id, once initialized
	nextID  int
}

var plainClient = &plainMCP{}

// errMCPSession means the server forgot the session, so it starts a new one.
var errMCPSession = errors.New("mcp session expired")

// callPlainTool calls one of the MCP server's tools and decodes the GraphQL
// data it returns into out. A variable so tests can stand in for Plain.
var callPlainTool = func(tool string, args map[string]any, out any) error {
	return plainClient.callTool(tool, args, out)
}

func (c *plainMCP) callTool(tool string, args map[string]any, out any) error {
	var res struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		IsError bool `json:"isError"`
	}
	if err := c.request("tools/call", map[string]any{"name": tool, "arguments": args}, &res); err != nil {
		return err
	}
	var text strings.Builder
	for _, ct := range res.Content {
		if ct.Type == "text" {
			text.WriteString(ct.Text)
		}
	}
	if res.IsError {
		return fmt.Errorf("plain %s: %s", tool, truncate(oneLine(text.String()), 300))
	}
	var r struct {
		Data   json.RawMessage `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal([]byte(text.String()), &r); err != nil {
		return fmt.Errorf("plain %s: unexpected reply %q", tool, truncate(oneLine(text.String()), 200))
	}
	if len(r.Errors) > 0 {
		var msgs []string
		for _, e := range r.Errors {
			msgs = append(msgs, e.Message)
		}
		return fmt.Errorf("plain %s: %s", tool, strings.Join(msgs, "; "))
	}
	if len(r.Data) == 0 || string(r.Data) == "null" {
		return fmt.Errorf("plain %s: no data", tool)
	}
	return json.Unmarshal(r.Data, out)
}

// request sends one JSON-RPC request, starting a session first when there is
// none. A turned-down token is refreshed, and a forgotten session restarted,
// once each.
func (c *plainMCP) request(method string, params any, out any) error {
	retriedAuth, retriedSession := false, false
	for {
		err := c.tryRequest(method, params, out)
		var unauth errUnauthorized
		switch {
		case errors.As(err, &unauth) && !retriedAuth:
			retriedAuth = true
			c.mu.Lock()
			stale := c.token
			c.token, c.session = "", ""
			c.mu.Unlock()
			if _, err := plainAccessToken(stale); err != nil {
				return err
			}
		case errors.Is(err, errMCPSession) && !retriedSession:
			retriedSession = true
			c.mu.Lock()
			c.session = ""
			c.mu.Unlock()
		case errors.As(err, &unauth):
			return errPlainSignedOut
		default:
			return err
		}
	}
}

type errUnauthorized struct{}

func (errUnauthorized) Error() string { return "plain: unauthorized" }

func (c *plainMCP) tryRequest(method string, params any, out any) error {
	c.mu.Lock()
	if u := plainMCPURL(); c.url != u {
		c.url, c.token, c.session = u, "", ""
	}
	c.mu.Unlock()
	session, token, err := c.ensureSession()
	if err != nil {
		return err
	}
	c.mu.Lock()
	c.nextID++
	id := c.nextID
	c.mu.Unlock()
	raw, _, err := c.post(token, session, map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}, id)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, out)
}

// ensureSession returns the session and token to use, initializing a session
// with the server when there is none.
func (c *plainMCP) ensureSession() (session, token string, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.token == "" {
		if c.token, err = plainAccessToken(""); err != nil {
			return "", "", err
		}
		c.session = ""
	}
	if c.session != "" {
		return c.session, c.token, nil
	}
	c.nextID++
	_, sid, err := c.post(c.token, "", map[string]any{"jsonrpc": "2.0", "id": c.nextID, "method": "initialize",
		"params": map[string]any{
			"protocolVersion": mcpProtocolVersion,
			"capabilities":    map[string]any{},
			"clientInfo":      map[string]any{"name": "rex-sidekick", "version": "1"},
		}}, c.nextID)
	if err != nil {
		return "", "", err
	}
	if _, _, err := c.post(c.token, sid, map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"}, 0); err != nil {
		return "", "", err
	}
	// A server without sessions sends no ID; "-" marks it initialized.
	c.session = cmp.Or(sid, "-")
	return c.session, c.token, nil
}

// post sends one JSON-RPC message and returns the result of the response with
// the given id, read from a JSON body or an event stream. id 0 is a
// notification, which has no response.
func (c *plainMCP) post(token, session string, msg map[string]any, id int) (json.RawMessage, string, error) {
	body, err := json.Marshal(msg)
	if err != nil {
		return nil, "", err
	}
	req, err := http.NewRequest("POST", c.url, bytes.NewReader(body))
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("MCP-Protocol-Version", mcpProtocolVersion)
	if session != "" && session != "-" {
		req.Header.Set("Mcp-Session-Id", session)
	}
	resp, err := plainHTTP.Do(req)
	if err != nil {
		return nil, "", fmt.Errorf("plain: %w", err)
	}
	defer resp.Body.Close()
	sid := resp.Header.Get("Mcp-Session-Id")
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return nil, "", errUnauthorized{}
	case resp.StatusCode == http.StatusNotFound && session != "" && session != "-":
		return nil, "", errMCPSession
	case resp.StatusCode >= 300:
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, "", fmt.Errorf("plain: HTTP %d: %s", resp.StatusCode, truncate(oneLine(string(raw)), 200))
	}
	if id == 0 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		return nil, sid, nil
	}
	var rpc struct {
		ID     *int            `json:"id"`
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	found := false
	body32 := io.LimitReader(resp.Body, 32<<20)
	if strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		// Each event's data lines make one JSON-RPC message. Skip the
		// server's own requests and notifications until the response.
		sc := bufio.NewScanner(body32)
		sc.Buffer(make([]byte, 64<<10), 32<<20)
		var data strings.Builder
		flush := func() bool {
			defer data.Reset()
			if data.Len() == 0 {
				return false
			}
			rpc.ID, rpc.Result, rpc.Error = nil, nil, nil
			return json.Unmarshal([]byte(data.String()), &rpc) == nil && rpc.ID != nil && *rpc.ID == id
		}
		for sc.Scan() {
			line := sc.Text()
			if line == "" {
				if found = flush(); found {
					break
				}
				continue
			}
			if d, ok := strings.CutPrefix(line, "data:"); ok {
				if data.Len() > 0 {
					data.WriteByte('\n')
				}
				data.WriteString(strings.TrimPrefix(d, " "))
			}
		}
		if !found {
			found = flush()
		}
		if err := sc.Err(); err != nil && !found {
			return nil, "", fmt.Errorf("plain: reading the reply: %w", err)
		}
	} else {
		raw, err := io.ReadAll(body32)
		if err != nil {
			return nil, "", fmt.Errorf("plain: reading the reply: %w", err)
		}
		found = json.Unmarshal(raw, &rpc) == nil && rpc.ID != nil && *rpc.ID == id
	}
	if !found {
		return nil, "", fmt.Errorf("plain: no reply to %v", msg["method"])
	}
	if rpc.Error != nil {
		if rpc.Error.Code == -32001 || strings.Contains(strings.ToLower(rpc.Error.Message), "session") {
			return nil, "", errMCPSession
		}
		return nil, "", fmt.Errorf("plain: %s", rpc.Error.Message)
	}
	return rpc.Result, sid, nil
}

// plainLogin signs the sidekick in to the Plain MCP server: it finds the
// server's sign-in server, registers a client there, and has the user sign in
// and pick a workspace in the browser. open is given the URL to visit.
func plainLogin(ctx context.Context, open func(url string)) error {
	mcpURL := plainMCPURL()
	authServer, err := plainAuthServer(mcpURL)
	if err != nil {
		return err
	}
	var meta struct {
		AuthorizationEndpoint string `json:"authorization_endpoint"`
		TokenEndpoint         string `json:"token_endpoint"`
		RegistrationEndpoint  string `json:"registration_endpoint"`
	}
	if err := getJSON(strings.TrimSuffix(authServer, "/")+"/.well-known/oauth-authorization-server", &meta); err != nil {
		return fmt.Errorf("plain sign-in server: %w", err)
	}
	if meta.AuthorizationEndpoint == "" || meta.TokenEndpoint == "" || meta.RegistrationEndpoint == "" {
		return errors.New("plain sign-in server doesn't support registering clients")
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer ln.Close()
	redirect := fmt.Sprintf("http://127.0.0.1:%d/callback", ln.Addr().(*net.TCPAddr).Port)

	clientID, err := registerPlainClient(meta.RegistrationEndpoint, redirect)
	if err != nil {
		return err
	}
	verifier, state := randomString(48), randomString(24)
	sum := sha256.Sum256([]byte(verifier))
	q := url.Values{
		"response_type":         {"code"},
		"client_id":             {clientID},
		"redirect_uri":          {redirect},
		"scope":                 {plainOAuthScope},
		"state":                 {state},
		"code_challenge":        {base64.RawURLEncoding.EncodeToString(sum[:])},
		"code_challenge_method": {"S256"},
		"resource":              {mcpURL},
		"prompt":                {"consent"},
	}
	authURL := meta.AuthorizationEndpoint + "?" + q.Encode()

	type result struct {
		code string
		err  error
	}
	done := make(chan result, 1)
	srv := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/callback" {
			http.NotFound(w, r)
			return
		}
		v := r.URL.Query()
		var res result
		switch {
		case v.Get("state") != state:
			res.err = errors.New("plain sign-in: the browser came back with the wrong state")
		case v.Get("error") != "":
			res.err = fmt.Errorf("plain sign-in: %s", cmp.Or(v.Get("error_description"), v.Get("error")))
		case v.Get("code") == "":
			res.err = errors.New("plain sign-in: no code")
		default:
			res.code = v.Get("code")
		}
		if res.err != nil {
			http.Error(w, res.err.Error(), http.StatusBadRequest)
		} else {
			fmt.Fprint(w, "<!doctype html><title>rex-sidekick</title><p>Signed in to Plain. You can close this tab and go back to the sidekick.</p>")
		}
		select {
		case done <- res:
		default:
		}
	})}
	go srv.Serve(ln)
	defer srv.Close()

	open(authURL)
	ctx, cancel := context.WithTimeout(ctx, plainLoginTimeout)
	defer cancel()
	var res result
	select {
	case res = <-done:
	case <-ctx.Done():
		return errors.New("plain sign-in: timed out waiting for the browser")
	}
	if res.err != nil {
		return res.err
	}
	tok, err := plainTokenRequest(meta.TokenEndpoint, url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {res.code},
		"redirect_uri":  {redirect},
		"client_id":     {clientID},
		"code_verifier": {verifier},
		"resource":      {mcpURL},
	})
	if err != nil {
		if errors.Is(err, errPlainSignedOut) {
			return errors.New("plain sign-in: Plain turned the sign-in down")
		}
		return err
	}
	plainTokenMu.Lock()
	err = plainAuthStore.Save(&plainAuth{MCPURL: mcpURL, TokenURL: meta.TokenEndpoint, ClientID: clientID,
		AccessToken: tok.AccessToken, RefreshToken: tok.RefreshToken, ExpiresAt: tok.expiresAt()})
	plainTokenMu.Unlock()
	// The client takes plainTokenMu under its own lock, so never the other
	// way around.
	plainClient.reset()
	return err
}

// reset drops the client's token and session, so the next call starts over.
func (c *plainMCP) reset() {
	c.mu.Lock()
	c.token, c.session = "", ""
	c.mu.Unlock()
}

// plainAuthServer reads the MCP server's protected resource metadata for the
// server that signs its tokens.
func plainAuthServer(mcpURL string) (string, error) {
	u, err := url.Parse(mcpURL)
	if err != nil {
		return "", err
	}
	metaURL := u.Scheme + "://" + u.Host + "/.well-known/oauth-protected-resource" + u.Path
	var meta struct {
		AuthorizationServers []string `json:"authorization_servers"`
	}
	if err := getJSON(metaURL, &meta); err != nil || len(meta.AuthorizationServers) == 0 {
		return "", fmt.Errorf("plain MCP: can't find its sign-in server: %v", cmp.Or[error](err, errors.New("none listed")))
	}
	return meta.AuthorizationServers[0], nil
}

func registerPlainClient(endpoint, redirect string) (string, error) {
	body, _ := json.Marshal(map[string]any{
		"client_name":                "rex-sidekick",
		"redirect_uris":              []string{redirect},
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": "none",
		"scope":                      plainOAuthScope,
	})
	resp, err := plainHTTP.Post(endpoint, "application/json", bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("plain sign-in: registering: %w", err)
	}
	defer resp.Body.Close()
	var r struct {
		ClientID string `json:"client_id"`
		Error    string `json:"error"`
	}
	_ = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&r)
	if r.ClientID == "" {
		return "", fmt.Errorf("plain sign-in: registering: HTTP %d %s", resp.StatusCode, r.Error)
	}
	return r.ClientID, nil
}

func getJSON(u string, out any) error {
	resp, err := plainHTTP.Get(u)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: HTTP %d", u, resp.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out)
}

func randomString(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// plainLogout forgets the sidekick's Plain sign-in.
func plainLogout() error {
	plainClient.reset()
	plainTokenMu.Lock()
	defer plainTokenMu.Unlock()
	return plainAuthStore.Delete()
}

// openBrowser opens u in the default browser. A variable so tests don't.
var openBrowser = func(u string) { _ = exec.Command("open", u).Start() }

// cmdPlain runs `rex-sidekick plain login|logout`.
func cmdPlain(args []string) error {
	sub := ""
	if len(args) > 0 {
		sub = args[0]
	}
	switch sub {
	case "login":
		fmt.Fprintln(os.Stderr, "Opening the browser to sign in to Plain. Pick the workspace the Plain tab should show.")
		err := plainLogin(context.Background(), func(u string) {
			fmt.Fprintf(os.Stderr, "If it doesn't open, visit:\n%s\n", u)
			openBrowser(u)
		})
		if err != nil {
			return err
		}
		var ws plainWorkspace
		if ws, err = fetchPlainWorkspace(); err != nil {
			return err
		}
		fmt.Printf("Signed in to Plain, workspace %s (%s).\n", cmp.Or(ws.Name, "?"), ws.ID)
		return nil
	case "logout":
		if err := plainLogout(); err != nil {
			return err
		}
		fmt.Println("Signed out of Plain.")
		return nil
	case "status":
		ws, err := fetchPlainWorkspace()
		if errors.Is(err, errPlainSignedOut) {
			fmt.Println("Not signed in to Plain. Run `rex-sidekick plain login`.")
			return nil
		}
		if err != nil {
			return err
		}
		fmt.Printf("Signed in to Plain, workspace %s (%s).\n", cmp.Or(ws.Name, "?"), ws.ID)
		return nil
	}
	return errors.New("usage: rex-sidekick plain login|logout|status")
}
