package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
)

// memAuthStore stands in for the Keychain.
type memAuthStore struct {
	mu sync.Mutex
	a  *plainAuth
}

func (s *memAuthStore) Load() (*plainAuth, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.a == nil {
		return nil, nil
	}
	c := *s.a
	return &c, nil
}

func (s *memAuthStore) Save(a *plainAuth) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := *a
	s.a = &c
	return nil
}

func (s *memAuthStore) Delete() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.a = nil
	return nil
}

// signedIn gives the test a fresh client signed in to the MCP server at
// mcpURL with token, and returns the store holding the sign-in.
func signedIn(t *testing.T, mcpURL, tokenURL, token string, expires time.Time) *memAuthStore {
	t.Helper()
	store := &memAuthStore{a: &plainAuth{MCPURL: mcpURL, TokenURL: tokenURL, ClientID: "client_1",
		AccessToken: token, RefreshToken: "refresh-1", ExpiresAt: expires}}
	oldStore, oldClient := plainAuthStore, plainClient
	plainAuthStore, plainClient = store, &plainMCP{}
	t.Cleanup(func() { plainAuthStore, plainClient = oldStore, oldClient })
	t.Setenv("REX_SIDEKICK_PLAIN_MCP_URL", mcpURL)
	return store
}

// fakeMCP is a Plain MCP server: it answers initialize and tools/call with
// what tool returns, as JSON or, with sse set, as an event stream.
type fakeMCP struct {
	t        *testing.T
	token    string // the access token it accepts
	sse      bool
	tool     func(name string, args map[string]any) (text string, isError bool)
	sessions int // initialize calls
	calls    []string
	forget   bool // answer the next call with 404, as if the session expired
}

func (f *fakeMCP) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer "+f.token {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	var req struct {
		ID     *int            `json:"id"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	body, _ := io.ReadAll(r.Body)
	if err := json.Unmarshal(body, &req); err != nil {
		f.t.Errorf("bad request %q", body)
	}
	if req.Method != "initialize" && r.Header.Get("Mcp-Session-Id") != fmt.Sprintf("s%d", f.sessions) {
		f.t.Errorf("%s sent session %q, want s%d", req.Method, r.Header.Get("Mcp-Session-Id"), f.sessions)
	}
	if req.Method == "tools/call" && f.forget {
		f.forget = false
		w.WriteHeader(http.StatusNotFound)
		return
	}
	var result any
	switch req.Method {
	case "initialize":
		f.sessions++
		w.Header().Set("Mcp-Session-Id", fmt.Sprintf("s%d", f.sessions))
		result = map[string]any{"protocolVersion": mcpProtocolVersion, "capabilities": map[string]any{}}
	case "notifications/initialized":
		w.WriteHeader(http.StatusAccepted)
		return
	case "tools/call":
		var p struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		_ = json.Unmarshal(req.Params, &p)
		f.calls = append(f.calls, p.Name)
		text, isErr := f.tool(p.Name, p.Arguments)
		result = map[string]any{"content": []any{map[string]any{"type": "text", "text": text}}, "isError": isErr}
	default:
		f.t.Errorf("unexpected method %s", req.Method)
	}
	resp, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	if f.sse {
		w.Header().Set("Content-Type", "text/event-stream")
		// A notification first, which the client skips.
		fmt.Fprintf(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/message\"}\n\n")
		fmt.Fprintf(w, "event: message\ndata: %s\n\n", resp)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(resp)
}

// The timeline comes as Plain's MCP sends it: oldest first, with events that
// have nothing to read and actors told apart by which field is set.
func TestPlainMessages(t *testing.T) {
	raw := `[
	  {"timestamp":{"iso8601":"2026-08-12T11:50:00Z"},
	   "actor":{"customerId":"c_1","customer":{"id":"c_1","fullName":"Ada"}},
	   "entry":{"__typename":"CustomEntry","title":"Apple 403","type":"x",
	     "components":[{"__typename":"ComponentText","text":"Hi Clerk team,\n\nApple fails."},{"__typename":"ComponentDivider"},{"plainText":"Instance: ins_1"}]}},
	  {"timestamp":{"iso8601":"2026-08-12T11:50:35Z"},
	   "actor":{"customerId":"c_1","customer":{"id":"c_1","fullName":"Ada"}},
	   "entry":{"__typename":"EmailEntry","subject":"Apple 403","fullTextContent":"Hi,\nSign in fails.","textContent":"short"}},
	  {"timestamp":{"iso8601":"2026-08-12T11:50:44Z"},
	   "actor":{"userId":"u_1","user":{"id":"u_1","fullName":"Grace"}},
	   "entry":{"__typename":"NoteEntry","noteText":"Looks like a key mismatch.\n\nChecking.","markdown":"*Looks*"}},
	  {"timestamp":{"iso8601":"2026-08-12T11:51:00Z"},
	   "actor":{"systemId":"sys_1"},
	   "entry":{"__typename":"ThreadStatusTransitionedEntry","previousStatus":"TODO","nextStatus":"DONE"}},
	  {"timestamp":{"iso8601":"2026-08-12T11:51:10Z"},
	   "actor":{"customerId":"c_1","customer":{"id":"c_1","fullName":"Ada"}},
	   "entry":{"__typename":"SlackReplyEntry","slackReplyText":"Any news?"}},
	  {"timestamp":{"iso8601":"2026-08-12T11:51:20Z"},
	   "actor":{},
	   "entry":{"__typename":"ThreadEventEntry","title":"Auto Response","components":[{"text":"We got your message."}]}},
	  {"timestamp":{"iso8601":"2026-08-12T11:51:30Z"},
	   "actor":{"systemId":"sys_1"},
	   "entry":{"__typename":"ThreadEventEntry","title":"Label Management","components":[]}}
	]`
	var nodes []plainTimelineNode
	if err := json.Unmarshal([]byte(raw), &nodes); err != nil {
		t.Fatal(err)
	}
	msgs := plainMessages(nodes)
	if len(msgs) != 5 {
		t.Fatalf("want 5 messages (the status change and the empty event have no text), got %d: %+v", len(msgs), msgs)
	}
	form, email, note, slack, event := msgs[0], msgs[1], msgs[2], msgs[3], msgs[4]
	if form.Subject != "Apple 403" || form.Text != "Hi Clerk team,\n\nApple fails.\n\nInstance: ins_1" || !form.Customer {
		t.Errorf("a custom entry should show its text components under its title: %+v", form)
	}
	if email.Who != "Ada" || !email.Customer || email.Kind != "email" || email.Subject != "Apple 403" || email.Text != "Hi,\nSign in fails." {
		t.Errorf("an email should keep its full text and line breaks: %+v", email)
	}
	if note.Who != "Grace" || note.Customer || note.Kind != "note" || !strings.Contains(note.Text, "\n\nChecking.") {
		t.Errorf("a note should keep its own text: %+v", note)
	}
	if slack.Kind != "slack" || slack.Text != "Any news?" {
		t.Errorf("a Slack reply should read as Slack: %+v", slack)
	}
	if event.Who != "System" || event.Kind != "event" || event.Subject != "Auto Response" || event.Text != "We got your message." {
		t.Errorf("an event with text should show it: %+v", event)
	}
}

// fetchPlainThreads asks the MCP for unassigned Todo threads, follows pages,
// and reads the workspace, over both kinds of reply.
func TestFetchPlainThreads(t *testing.T) {
	for _, sse := range []bool{false, true} {
		t.Run(fmt.Sprintf("sse=%v", sse), func(t *testing.T) {
			node := func(id, ref string) string {
				return `{"node":{"id":"` + id + `","ref":"` + ref + `","title":"T ` + ref + `","description":"hello","previewText":"auto-reply","priority":1,
				  "createdAt":{"iso8601":"2026-11-30T10:00:00Z"},
				  "customer":{"id":"c_1","fullName":"Ada","email":{"email":"ada@example.com"}},
				  "account":{"id":"a_1","name":"Acme"},
				  "tier":{"id":"t_1","name":"Pro"},"labels":[{"id":"l_1","labelType":{"id":"lt_1","name":"bug"}}]}}`
			}
			f := &fakeMCP{t: t, token: "tok-1", sse: sse}
			f.tool = func(name string, args map[string]any) (string, bool) {
				switch name {
				case "getMyWorkspace":
					return `{"data":{"myWorkspace":{"id":"w_1","name":"Acme Support"}}}`, false
				case "getThreads":
					if s, _ := args["statuses"].([]any); len(s) != 1 || s[0] != "TODO" || args["isAssigned"] != false {
						t.Errorf("getThreads should ask for unassigned Todo threads: %v", args)
					}
					if args["cursor"] == nil {
						return `{"data":{"threads":{"totalCount":2,"pageInfo":{"hasNextPage":true,"endCursor":"c1"},"edges":[` + node("th_1", "T-1") + `]}}}`, false
					}
					if args["cursor"] != "c1" {
						t.Errorf("second page should start after c1, got %v", args["cursor"])
					}
					return `{"data":{"threads":{"totalCount":2,"pageInfo":{"hasNextPage":false,"endCursor":null},"edges":[` + node("th_2", "T-2") + `]}}}`, false
				}
				t.Errorf("unexpected tool %s", name)
				return "", true
			}
			srv := httptest.NewServer(f)
			defer srv.Close()
			signedIn(t, srv.URL, "", "tok-1", time.Now().Add(time.Hour))

			ws, threads, total, err := fetchPlainThreads()
			if err != nil {
				t.Fatal(err)
			}
			if ws != (plainWorkspace{ID: "w_1", Name: "Acme Support"}) || total != 2 || len(threads) != 2 || f.sessions != 1 {
				t.Fatalf("ws=%+v total=%d sessions=%d threads=%+v", ws, total, f.sessions, threads)
			}
			got := threads[0]
			if got.ID != "th_1" || got.Ref != "T-1" || got.Company != "Acme" || got.Tier != "Pro" ||
				got.Email != "ada@example.com" || got.Preview != "hello" || len(got.Labels) != 1 || got.CreatedAt.IsZero() {
				t.Errorf("thread not decoded: %+v", got)
			}
		})
	}
}

// The timeline pages through getThreadDetails.
func TestFetchPlainTimeline(t *testing.T) {
	f := &fakeMCP{t: t, token: "tok-1"}
	f.tool = func(name string, args map[string]any) (string, bool) {
		if name != "getThreadDetails" || args["threadId"] != "th_1" {
			t.Errorf("unexpected call %s %v", name, args)
		}
		entry := func(at, text string) string {
			return `{"node":{"timestamp":{"iso8601":"` + at + `"},"actor":{"user":{"fullName":"Grace"}},"entry":{"__typename":"NoteEntry","noteText":"` + text + `"}}}`
		}
		if args["timelineCursor"] == nil {
			return `{"data":{"thread":{"id":"th_1","timelineEntries":{"pageInfo":{"hasNextPage":true,"endCursor":"e1"},"edges":[` + entry("2026-11-30T10:00:00Z", "first") + `]}}}}`, false
		}
		return `{"data":{"thread":{"id":"th_1","timelineEntries":{"pageInfo":{"hasNextPage":false},"edges":[` + entry("2026-11-30T11:00:00Z", "second") + `]}}}}`, false
	}
	srv := httptest.NewServer(f)
	defer srv.Close()
	signedIn(t, srv.URL, "", "tok-1", time.Now().Add(time.Hour))
	msgs, err := fetchPlainTimeline("th_1")
	if err != nil || len(msgs) != 2 || msgs[0].Text != "first" || msgs[1].Text != "second" {
		t.Fatalf("msgs=%+v err=%v", msgs, err)
	}
}

// Errors from the tool or from GraphQL come back as errors, without the
// token anywhere in them.
func TestPlainToolErrors(t *testing.T) {
	f := &fakeMCP{t: t, token: "secret-token"}
	f.tool = func(name string, args map[string]any) (string, bool) {
		if name == "getMyWorkspace" {
			return "Thread not found", true
		}
		return `{"errors":[{"message":"Forbidden"}]}`, false
	}
	srv := httptest.NewServer(f)
	defer srv.Close()
	signedIn(t, srv.URL, "", "secret-token", time.Now().Add(time.Hour))
	if _, err := fetchPlainWorkspace(); err == nil || !strings.Contains(err.Error(), "Thread not found") {
		t.Errorf("want the tool's error, got %v", err)
	}
	if _, err := fetchPlainTimeline("th_1"); err == nil || !strings.Contains(err.Error(), "Forbidden") || strings.Contains(err.Error(), "secret") {
		t.Errorf("want GraphQL's error, got %v", err)
	}
}

// An expired token is refreshed before the call, a token the server turns
// down is refreshed once, and a forgotten session is started again.
func TestPlainTokenRefreshAndSession(t *testing.T) {
	f := &fakeMCP{t: t, token: "tok-2"}
	f.tool = func(string, map[string]any) (string, bool) {
		return `{"data":{"myWorkspace":{"id":"w_1","name":"Acme"}}}`, false
	}
	refreshes := 0
	mux := http.NewServeMux()
	mux.Handle("/mcp", f)
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		if r.Form.Get("grant_type") != "refresh_token" || r.Form.Get("client_id") != "client_1" {
			t.Errorf("refresh sent %v", r.Form)
		}
		refreshes++
		switch r.Form.Get("refresh_token") {
		case "refresh-1":
			io.WriteString(w, `{"access_token":"tok-2","refresh_token":"refresh-2","expires_in":3600}`)
		default:
			w.WriteHeader(http.StatusBadRequest)
			io.WriteString(w, `{"error":"invalid_grant","access_token_was":"never-shown"}`)
		}
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	// Expired: refreshed before the first call, and the new tokens saved.
	store := signedIn(t, srv.URL+"/mcp", srv.URL+"/token", "tok-1", time.Now().Add(-time.Minute))
	if ws, err := fetchPlainWorkspace(); err != nil || ws.ID != "w_1" {
		t.Fatalf("ws=%+v err=%v", ws, err)
	}
	if a, _ := store.Load(); refreshes != 1 || a.AccessToken != "tok-2" || a.RefreshToken != "refresh-2" || time.Until(a.ExpiresAt) < 50*time.Minute {
		t.Errorf("refreshes=%d saved=%+v", refreshes, a)
	}

	// The session expires: one new session, no refresh.
	f.forget = true
	if _, err := fetchPlainWorkspace(); err != nil {
		t.Fatal(err)
	}
	if f.sessions != 2 || refreshes != 1 {
		t.Errorf("sessions=%d refreshes=%d", f.sessions, refreshes)
	}

	// The server turns the token down and the refresh token is spent:
	// signed out, with no token in the error.
	f.token = "tok-3"
	_, err := fetchPlainWorkspace()
	if !errors.Is(err, errPlainSignedOut) || strings.Contains(err.Error(), "never-shown") {
		t.Errorf("want errPlainSignedOut, got %v", err)
	}
}

// Without a sign-in, nothing reaches Plain.
func TestPlainSignedOutByDefault(t *testing.T) {
	old := plainAuthStore
	plainAuthStore = &memAuthStore{}
	t.Cleanup(func() { plainAuthStore = old })
	if _, _, _, err := fetchPlainThreads(); !errors.Is(err, errPlainSignedOut) {
		t.Errorf("want errPlainSignedOut, got %v", err)
	}
}

// plain login finds the sign-in server, registers a client, sends the user
// to sign in with PKCE, and keeps the tokens.
func TestPlainLogin(t *testing.T) {
	var srv *httptest.Server
	var challenge, redirect string
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/oauth-protected-resource/mcp", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"resource":"%s/mcp","authorization_servers":["%s/auth"]}`, srv.URL, srv.URL)
	})
	mux.HandleFunc("/auth/.well-known/oauth-authorization-server", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"authorization_endpoint":"%[1]s/auth/authorize","token_endpoint":"%[1]s/auth/token","registration_endpoint":"%[1]s/auth/register"}`, srv.URL)
	})
	mux.HandleFunc("/auth/register", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			RedirectURIs []string `json:"redirect_uris"`
			GrantTypes   []string `json:"grant_types"`
			AuthMethod   string   `json:"token_endpoint_auth_method"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		if len(req.RedirectURIs) != 1 || !strings.HasPrefix(req.RedirectURIs[0], "http://127.0.0.1:") || req.AuthMethod != "none" {
			t.Errorf("register got %+v", req)
		}
		io.WriteString(w, `{"client_id":"client_9"}`)
	})
	mux.HandleFunc("/auth/token", func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		sum := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
		if r.Form.Get("code") != "code-1" || r.Form.Get("client_id") != "client_9" || r.Form.Get("redirect_uri") != redirect ||
			base64.RawURLEncoding.EncodeToString(sum[:]) != challenge || r.Form.Get("resource") != srv.URL+"/mcp" {
			t.Errorf("token request %v", r.Form)
		}
		io.WriteString(w, `{"access_token":"tok-1","refresh_token":"refresh-1","expires_in":3600}`)
	})
	srv = httptest.NewServer(mux)
	defer srv.Close()
	store := signedIn(t, srv.URL+"/mcp", "", "", time.Time{})
	store.Delete()

	// The "browser" signs in and comes back to the sidekick.
	open := func(u string) {
		pu, _ := url.Parse(u)
		q := pu.Query()
		if pu.Path != "/auth/authorize" || q.Get("client_id") != "client_9" || q.Get("code_challenge_method") != "S256" ||
			!strings.Contains(q.Get("scope"), "offline_access") {
			t.Errorf("authorize URL %s", u)
		}
		challenge, redirect = q.Get("code_challenge"), q.Get("redirect_uri")
		go func() {
			resp, err := http.Get(redirect + "?code=code-1&state=" + url.QueryEscape(q.Get("state")))
			if err == nil {
				resp.Body.Close()
			}
		}()
	}
	if err := plainLogin(context.Background(), open); err != nil {
		t.Fatal(err)
	}
	a, _ := store.Load()
	if a == nil || a.AccessToken != "tok-1" || a.RefreshToken != "refresh-1" || a.ClientID != "client_9" ||
		a.TokenURL != srv.URL+"/auth/token" || a.MCPURL != srv.URL+"/mcp" {
		t.Errorf("saved %+v", a)
	}
}

// A browser that comes back with the wrong state doesn't sign in.
func TestPlainLoginChecksState(t *testing.T) {
	var srv *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/oauth-protected-resource/mcp", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"authorization_servers":["%s"]}`, srv.URL)
	})
	mux.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"authorization_endpoint":"%[1]s/a","token_endpoint":"%[1]s/t","registration_endpoint":"%[1]s/r"}`, srv.URL)
	})
	mux.HandleFunc("/r", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, `{"client_id":"c"}`) })
	mux.HandleFunc("/t", func(w http.ResponseWriter, r *http.Request) { t.Error("shouldn't trade the code") })
	srv = httptest.NewServer(mux)
	defer srv.Close()
	store := signedIn(t, srv.URL+"/mcp", "", "", time.Time{})
	store.Delete()
	err := plainLogin(context.Background(), func(u string) {
		pu, _ := url.Parse(u)
		go http.Get(pu.Query().Get("redirect_uri") + "?code=x&state=forged")
	})
	if err == nil || !strings.Contains(err.Error(), "state") {
		t.Errorf("want a state error, got %v", err)
	}
	if a, _ := store.Load(); a != nil {
		t.Errorf("nothing should be saved: %+v", a)
	}
}

func TestInvestigationPrompt(t *testing.T) {
	th := plainThread{ID: "th_1", Ref: "T-9", Title: "Apple\n403"}
	p := investigationPrompt(th, "https://app.plain.com/workspace/w/thread/th_1/")
	for _, want := range []string{"th_1", "T-9", `"Apple 403"`, "atlas-mcp", "rex-sidekick tell", "https://app.plain.com/"} {
		if !strings.Contains(p, want) {
			t.Errorf("prompt is missing %q:\n%s", want, p)
		}
	}
	if plainWorkerName(th) != "plain-T-9" {
		t.Errorf("worker name = %q", plainWorkerName(th))
	}
}

// stubPlain stands in for Plain and Rex for the length of the test.
func stubPlain(t *testing.T, threads []plainThread, msgs []plainMessage) *[]string {
	t.Helper()
	oldThreads, oldTL, oldLaunch, oldRex := fetchPlainThreads, fetchPlainTimeline, launchInvestigation, rexCmd
	t.Cleanup(func() {
		fetchPlainThreads, fetchPlainTimeline, launchInvestigation, rexCmd = oldThreads, oldTL, oldLaunch, oldRex
	})
	fetchPlainThreads = func() (plainWorkspace, []plainThread, int, error) {
		return plainWorkspace{ID: "w_1", Name: "Acme Support"}, threads, len(threads), nil
	}
	fetchPlainTimeline = func(id string) ([]plainMessage, error) { return msgs, nil }
	var launched []string
	launchInvestigation = func(session, dir, name, prompt string) (string, string, error) {
		launched = append(launched, dir+"|"+name+"|"+prompt)
		return "window:1", "block:1", nil
	}
	rexCmd = func(args ...string) ([]byte, error) { return nil, nil }
	return &launched
}

// runPlainCmd runs cmd and feeds what it returns back to the model.
func runPlainCmd(m *model, cmd tea.Cmd) {
	if cmd == nil {
		return
	}
	msg := cmd()
	if b, ok := msg.(tea.BatchMsg); ok {
		for _, c := range b {
			runPlainCmd(m, c)
		}
		return
	}
	if msg != nil {
		_, next := m.Update(msg)
		_ = next // the follow-ups are ticks and pane reads
	}
}

func TestPlainTab(t *testing.T) {
	t.Setenv("REX_SIDEKICK_STATE_DIR", t.TempDir())
	dir := t.TempDir()
	t.Setenv("REX_SIDEKICK_INVESTIGATIONS_DIR", dir)
	st, err := OpenStore("session:test")
	if err != nil {
		t.Fatal(err)
	}
	threads := []plainThread{
		{ID: "th_1", Ref: "T-1", Title: "Apple sign in returns 403", Preview: "Native Sign in with Apple fails",
			Customer: "Ada", Company: "Acme", Priority: 0, CreatedAt: time.Now().Add(-time.Hour)},
		{ID: "th_2", Ref: "T-2", Title: "SSO landing URL", Priority: 2},
	}
	msgs := []plainMessage{{Who: "Ada", Customer: true, Kind: "email", Subject: "Apple 403",
		Text: "Hi team,\n\nSign in with Apple fails on production.", At: time.Now().Add(-time.Hour)}}
	launched := stubPlain(t, threads, msgs)

	m := newModel(st, time.Minute)
	m.width, m.height = 60, 40
	key := func(s string) tea.Cmd {
		_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(s)})
		return cmd
	}
	special := func(k tea.KeyType) tea.Cmd {
		_, cmd := m.Update(tea.KeyMsg{Type: k})
		return cmd
	}
	runPlainCmd(m, m.pollPlain(false))
	key("5")
	view := ansi.Strip(m.View())
	for _, want := range []string{"Plain (2)", "Acme Support · Unassigned in Todo (2)", "T-1", "urgent", "Apple sign in returns 403",
		"Ada · Acme", "Native Sign in with Apple fails", "SSO landing URL"} {
		if !strings.Contains(view, want) {
			t.Errorf("the Plain tab is missing %q:\n%s", want, view)
		}
	}

	// enter reads the thread.
	runPlainCmd(m, special(tea.KeyEnter))
	view = ansi.Strip(m.View())
	for _, want := range []string{"Apple sign in returns 403", "Ada email", "Subject: Apple 403", "Hi team,", "fails on production.", "esc back"} {
		if !strings.Contains(view, want) {
			t.Errorf("the thread is missing %q:\n%s", want, view)
		}
	}

	// s sends it to a new session in the investigations folder.
	runPlainCmd(m, key("s"))
	if len(*launched) != 1 {
		t.Fatalf("want one launch, got %v", *launched)
	}
	parts := strings.SplitN((*launched)[0], "|", 3)
	if parts[0] != dir || parts[1] != "plain-T-1" || !strings.Contains(parts[2], "th_1") {
		t.Errorf("launched %q", (*launched)[0])
	}
	ws, _ := st.Workers()
	if len(ws) != 1 || ws[0].Name != "plain-T-1" || ws[0].Block != "block:1" || !strings.Contains(ws[0].Task, "T-1") {
		t.Fatalf("the session should be on the Workers tab: %+v", ws)
	}

	// Sending it again focuses that session instead of starting another.
	runPlainCmd(m, key("s"))
	if len(*launched) != 1 {
		t.Errorf("a thread being investigated shouldn't start a second session: %v", *launched)
	}

	special(tea.KeyEsc)
	if m.plain.detail != nil {
		t.Fatal("esc should go back to the list")
	}
	if view := ansi.Strip(m.View()); !strings.Contains(view, "investigating") {
		t.Errorf("the list should show the thread is being investigated:\n%s", view)
	}
}

func TestPlainTabSignedOut(t *testing.T) {
	t.Setenv("REX_SIDEKICK_STATE_DIR", t.TempDir())
	st, err := OpenStore("session:test")
	if err != nil {
		t.Fatal(err)
	}
	stubPlain(t, nil, nil)
	calls := 0
	fetchPlainThreads = func() (plainWorkspace, []plainThread, int, error) {
		calls++
		return plainWorkspace{}, nil, 0, errPlainSignedOut
	}
	m := newModel(st, time.Minute)
	m.width, m.height = 60, 30
	runPlainCmd(m, m.pollPlain(false))
	if m.pollPlain(false) != nil {
		t.Error("signed out, the tab shouldn't keep polling")
	}
	m.tab = tabPlain
	view := ansi.Strip(m.View())
	for _, want := range []string{"Not signed in to Plain", "Press L", "L sign in"} {
		if !strings.Contains(view, want) {
			t.Errorf("the tab should say how to sign in (%q):\n%s", want, view)
		}
	}

	// L signs in through the browser, then loads the threads.
	oldLogin := plainLoginFn
	t.Cleanup(func() { plainLoginFn = oldLogin })
	plainLoginFn = func(context.Context, func(string)) error { return nil }
	fetchPlainThreads = func() (plainWorkspace, []plainThread, int, error) {
		calls++
		return plainWorkspace{ID: "w_1", Name: "Acme"}, []plainThread{{ID: "th_1", Ref: "T-1", Title: "x"}}, 1, nil
	}
	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("L")})
	if !m.plain.signingIn {
		t.Error("L should start signing in")
	}
	msg := cmd()
	_, cmd = m.Update(msg)
	runPlainCmd(m, cmd)
	if calls != 2 || m.plain.signedOut || len(m.plain.threads) != 1 {
		t.Errorf("after signing in the threads should load: calls=%d signedOut=%v threads=%v", calls, m.plain.signedOut, m.plain.threads)
	}
}

func TestPlainSendNeedsFolder(t *testing.T) {
	t.Setenv("REX_SIDEKICK_STATE_DIR", t.TempDir())
	t.Setenv("REX_SIDEKICK_INVESTIGATIONS_DIR", "/nonexistent/support-investigations")
	st, _ := OpenStore("session:test")
	launched := stubPlain(t, []plainThread{{ID: "th_1", Ref: "T-1", Title: "x"}}, nil)
	m := newModel(st, time.Minute)
	m.width, m.height = 60, 30
	runPlainCmd(m, m.pollPlain(false))
	m.tab = tabPlain
	runPlainCmd(m, func() tea.Cmd { _, c := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("s")}); return c }())
	if len(*launched) != 0 || !strings.Contains(m.errMsg, "REX_SIDEKICK_INVESTIGATIONS_DIR") {
		t.Errorf("want an error naming the setting, got launches %v, error %q", *launched, m.errMsg)
	}
}

// Rex starts the sidekick without the user's shell, so settings can come from
// a file too. The environment wins.
func TestPlainSettingsFile(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfg)
	t.Setenv("REX_SIDEKICK_PLAIN_MCP_URL", "")
	t.Setenv("REX_SIDEKICK_INVESTIGATIONS_DIR", "")
	if u := plainMCPURL(); u != defaultPlainMCPURL {
		t.Errorf("default MCP url = %q", u)
	}
	if err := os.MkdirAll(filepath.Join(cfg, "rex-sidekick"), 0o700); err != nil {
		t.Fatal(err)
	}
	file := "# Plain tab\nexport REX_SIDEKICK_INVESTIGATIONS_DIR=\"~/si\"\nREX_SIDEKICK_PLAIN_MCP_URL='https://example.test/mcp'\n"
	if err := os.WriteFile(plainConfigPath(), []byte(file), 0o600); err != nil {
		t.Fatal(err)
	}
	if u := plainMCPURL(); u != "https://example.test/mcp" {
		t.Errorf("url from file = %q", u)
	}
	home, _ := os.UserHomeDir()
	if d := investigationsDir(); d != filepath.Join(home, "si") {
		t.Errorf("dir from file = %q", d)
	}
	t.Setenv("REX_SIDEKICK_PLAIN_MCP_URL", "https://env.test/mcp")
	if u := plainMCPURL(); u != "https://env.test/mcp" {
		t.Errorf("the environment should win, got %q", u)
	}
}

// A failed fetch waits for the next round like a good one, so a bad key or a
// network outage doesn't send a request every second.
func TestPlainFailedFetchBacksOff(t *testing.T) {
	t.Setenv("REX_SIDEKICK_STATE_DIR", t.TempDir())
	st, _ := OpenStore("session:test")
	stubPlain(t, nil, nil)
	calls := 0
	fetchPlainThreads = func() (plainWorkspace, []plainThread, int, error) {
		calls++
		return plainWorkspace{}, nil, 0, errors.New("plain: HTTP 502")
	}
	m := newModel(st, time.Minute)
	m.width, m.height = 60, 30
	runPlainCmd(m, m.pollPlain(false))
	if calls != 1 {
		t.Fatalf("calls = %d", calls)
	}
	if m.pollPlain(false) != nil {
		t.Error("a failed fetch should wait before the next one")
	}
	m.tab = tabPlain
	if view := ansi.Strip(m.View()); !strings.Contains(view, "HTTP 502") {
		t.Errorf("the tab should show why Plain failed:\n%s", view)
	}
	if m.pollPlain(true) == nil {
		t.Error("r should still retry right away")
	}
}

// For now the sidekick shows only the Plain tab: it opens there even with
// questions waiting, the tab keys go nowhere and aren't hinted, and the PR
// timer stays out of the header.
func TestOnlyPlainTabShows(t *testing.T) {
	old := visibleTabs
	visibleTabs = []int{tabPlain}
	t.Cleanup(func() { visibleTabs = old })
	t.Setenv("REX_SIDEKICK_STATE_DIR", t.TempDir())
	st, err := OpenStore("session:test")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.AddQuestion(Question{ID: "q-1", Text: "Ship it?"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Add(Entry{URL: "https://github.com/o/r/pull/1"}); err != nil {
		t.Fatal(err)
	}
	stubPlain(t, []plainThread{{ID: "th_1", Ref: "T-1", Title: "Apple 403"}, {ID: "th_2", Ref: "T-2", Title: "SSO"}}, nil)
	m := newModel(st, time.Minute)
	m.width, m.height = 60, 30
	m.Init()
	if m.tab != tabPlain {
		t.Fatalf("the sidekick should open on Plain, got tab %d", m.tab)
	}
	// Init started a fetch it hands back as a command, not run here.
	m.plain.busy = false
	runPlainCmd(m, m.pollPlain(true))
	view := ansi.Strip(m.View())
	if !strings.Contains(view, "Plain (2)") {
		t.Errorf("the Plain tab should show:\n%s", view)
	}
	for _, hidden := range []string{"Inbox", "TODO (", "PRs (", "Workers (", "next "} {
		if strings.Contains(view, hidden) {
			t.Errorf("%q should be hidden:\n%s", hidden, view)
		}
	}
	for _, k := range []string{"l", "h", "1", "2", "4", "5"} {
		m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(k)})
		if m.tab != tabPlain {
			t.Fatalf("%s should stay on Plain, got tab %d", k, m.tab)
		}
	}
	m.Update(tea.KeyMsg{Type: tea.KeyTab})
	if m.tab != tabPlain {
		t.Fatalf("tab should stay on Plain, got tab %d", m.tab)
	}
	if m.switchesTabs("l") || m.switchesTabs("tab") {
		t.Error("with one tab no key switches tabs")
	}
	// j still moves down the list.
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("j")})
	if th, _ := m.selectedPlain(); th.ID != "th_2" {
		t.Errorf("j should select the next thread, got %+v", th)
	}
}
