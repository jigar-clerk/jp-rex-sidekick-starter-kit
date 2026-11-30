package main

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// The Plain tabs list support threads in Plain that are waiting in Todo, read
// their timelines, and hand one to a Claude session in the
// support-investigations folder. The Plain tab lists the threads with nobody
// assigned, and the My Plain tab the ones assigned to you.
//
// It reads them through the Plain MCP server, signed in as you, in the
// workspace you picked when signing in (see plain_mcp.go). The tokens stay in
// the Keychain and the threads in memory.
//
// Rex starts the sidekick's pane without the user's shell, so it doesn't see
// what their shell profile exports. Each setting can also go in
// ~/.config/rex-sidekick/plain.env, as NAME=value lines. The environment
// wins over the file.

const (
	// plainPollEvery is how often each Plain tab looks for its threads.
	plainPollEvery = 2 * time.Minute
	// plainMaxThreads caps how many threads the tab lists.
	plainMaxThreads = 200
	// plainMaxEntries caps how much of a thread's timeline is read.
	plainMaxEntries = 500
	// plainPageSize is how many threads or timeline entries one call asks
	// for. The MCP server suggests 50 at most.
	plainPageSize = 50
)

// plainWorkspace is the Plain workspace the sidekick is signed in to.
type plainWorkspace struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// plainList is which threads a Plain tab lists.
type plainList int

const (
	plainUnassigned plainList = iota // in Todo, nobody assigned
	plainMine                        // in Todo, assigned to you
	numPlainLists
)

// plainLists maps each list to its tab.
var plainLists = [numPlainLists]int{plainUnassigned: tabPlain, plainMine: tabPlainMine}

// plainListOf returns the list tab shows, if it's a Plain tab.
func plainListOf(tab int) (plainList, bool) {
	for l, t := range plainLists {
		if t == tab {
			return plainList(l), true
		}
	}
	return 0, false
}

// what describes the list's threads: "unassigned", "assigned to you".
func (l plainList) what() string {
	if l == plainMine {
		return "assigned to you"
	}
	return "unassigned"
}

// title heads the list's box.
func (l plainList) title() string {
	if l == plainMine {
		return "Assigned to you in Todo"
	}
	return "Unassigned in Todo"
}

// plainThread is one thread, as the list shows it.
type plainThread struct {
	ID, Ref, Title string
	Preview        string // the start of the customer's first message
	Customer       string
	Email          string
	Company        string
	Tier           string
	Labels         []string
	Priority       int // 0 urgent, 1 high, 2 normal, 3 low
	CreatedAt      time.Time
}

// plainMessage is one entry of a thread's timeline that has text to read.
type plainMessage struct {
	At       time.Time
	Who      string // who wrote it
	Customer bool   // the customer wrote it
	Kind     string // "email", "chat", "slack", "note", ...
	Subject  string
	Text     string
}

// plainConfigPath is the file the Plain tab's settings can go in.
func plainConfigPath() string {
	dir := os.Getenv("XDG_CONFIG_HOME")
	if dir == "" {
		home, _ := os.UserHomeDir()
		dir = filepath.Join(home, ".config")
	}
	return filepath.Join(dir, "rex-sidekick", "plain.env")
}

// plainSetting returns the named setting from the environment, or else from
// plainConfigPath. The file holds NAME=value lines, with # comments, and
// optional quotes around the value. It's read as plain text, never run.
func plainSetting(name string) string {
	if v := strings.TrimSpace(os.Getenv(name)); v != "" {
		return v
	}
	data, err := os.ReadFile(plainConfigPath())
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "export "))
		k, v, ok := strings.Cut(line, "=")
		if !ok || strings.HasPrefix(line, "#") || strings.TrimSpace(k) != name {
			continue
		}
		v = strings.TrimSpace(v)
		if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
			v = v[1 : len(v)-1]
		}
		return v
	}
	return ""
}

// plainThreadURL links to the thread in Plain's web app.
func plainThreadURL(workspace, id string) string {
	if workspace == "" {
		return ""
	}
	return fmt.Sprintf("https://app.plain.com/workspace/%s/thread/%s/", workspace, id)
}

// fetchPlainWorkspace returns the workspace the sign-in is for.
func fetchPlainWorkspace() (plainWorkspace, error) {
	var r struct {
		MyWorkspace *plainWorkspace `json:"myWorkspace"`
	}
	if err := callPlainTool("getMyWorkspace", map[string]any{}, &r); err != nil {
		return plainWorkspace{}, err
	}
	if r.MyWorkspace == nil {
		return plainWorkspace{}, errors.New("plain: no workspace")
	}
	return *r.MyWorkspace, nil
}

// plainUser is the Plain user the sidekick is signed in as.
type plainUser struct {
	ID       string `json:"id"`
	FullName string `json:"fullName"`
}

// fetchPlainUser returns the user the sign-in is for.
func fetchPlainUser() (plainUser, error) {
	var r struct {
		MyUser *plainUser `json:"myUser"`
	}
	if err := callPlainTool("getMyUser", map[string]any{}, &r); err != nil {
		return plainUser{}, err
	}
	// Without an ID the filter would be empty, and getThreads would list
	// everyone's threads.
	if r.MyUser == nil || r.MyUser.ID == "" {
		return plainUser{}, errors.New("plain: no signed-in user")
	}
	return *r.MyUser, nil
}

// plainThreadNode is a thread as the MCP's getThreads returns it.
type plainThreadNode struct {
	ID          string  `json:"id"`
	Ref         string  `json:"ref"`
	Title       string  `json:"title"`
	Description *string `json:"description"`
	PreviewText *string `json:"previewText"`
	Priority    int     `json:"priority"`
	CreatedAt   struct {
		ISO string `json:"iso8601"`
	} `json:"createdAt"`
	Customer *struct {
		FullName string `json:"fullName"`
		Email    *struct {
			Email string `json:"email"`
		} `json:"email"`
	} `json:"customer"`
	Account *struct {
		Name string `json:"name"`
	} `json:"account"`
	Tier *struct {
		Name string `json:"name"`
	} `json:"tier"`
	Labels []struct {
		LabelType struct {
			Name string `json:"name"`
		} `json:"labelType"`
	} `json:"labels"`
}

func (n plainThreadNode) thread() plainThread {
	t := plainThread{ID: n.ID, Ref: n.Ref, Title: n.Title, Priority: n.Priority}
	// The description is how the customer opened the thread. The preview is
	// the latest message, often an auto-reply.
	for _, p := range []*string{n.Description, n.PreviewText} {
		if p != nil && strings.TrimSpace(*p) != "" {
			t.Preview = *p
			break
		}
	}
	if n.Customer != nil {
		t.Customer = n.Customer.FullName
		if n.Customer.Email != nil {
			t.Email = n.Customer.Email.Email
		}
	}
	if n.Account != nil {
		t.Company = n.Account.Name
	}
	if n.Tier != nil {
		t.Tier = n.Tier.Name
	}
	for _, l := range n.Labels {
		if l.LabelType.Name != "" {
			t.Labels = append(t.Labels, l.LabelType.Name)
		}
	}
	t.CreatedAt, _ = time.Parse(time.RFC3339, n.CreatedAt.ISO)
	return t
}

type plainPageInfo struct {
	HasNextPage bool   `json:"hasNextPage"`
	EndCursor   string `json:"endCursor"`
}

// fetchPlainThreads returns the list's threads in Todo, newest first, with
// the workspace they're in and how many there are in all. A variable so tests
// never reach Plain.
var fetchPlainThreads = func(list plainList) (ws plainWorkspace, threads []plainThread, total int, err error) {
	if ws, err = fetchPlainWorkspace(); err != nil {
		return ws, nil, 0, err
	}
	filter := map[string]any{"isAssigned": false}
	if list == plainMine {
		me, err := fetchPlainUser()
		if err != nil {
			return ws, nil, 0, err
		}
		filter = map[string]any{"assignedToUser": []string{me.ID}}
	}
	var cursor any
	for len(threads) < plainMaxThreads {
		var r struct {
			Threads struct {
				TotalCount int           `json:"totalCount"`
				PageInfo   plainPageInfo `json:"pageInfo"`
				Edges      []struct {
					Node plainThreadNode `json:"node"`
				} `json:"edges"`
			} `json:"threads"`
		}
		args := map[string]any{"statuses": []string{"TODO"}, "first": plainPageSize, "cursor": cursor}
		maps.Copy(args, filter)
		if err := callPlainTool("getThreads", args, &r); err != nil {
			return ws, nil, 0, err
		}
		total = r.Threads.TotalCount
		for _, e := range r.Threads.Edges {
			threads = append(threads, e.Node.thread())
		}
		pi := r.Threads.PageInfo
		if !pi.HasNextPage || pi.EndCursor == "" || len(r.Threads.Edges) == 0 {
			break
		}
		cursor = pi.EndCursor
	}
	return ws, threads, total, nil
}

// plainTimelineNode is one timeline entry as the MCP's getThreadDetails
// returns it. Actors carry no type name, so who wrote it shows in which of
// customer, user or machineUser is set.
type plainTimelineNode struct {
	Timestamp struct {
		ISO string `json:"iso8601"`
	} `json:"timestamp"`
	Actor struct {
		Customer *struct {
			FullName string `json:"fullName"`
		} `json:"customer"`
		User *struct {
			FullName string `json:"fullName"`
		} `json:"user"`
		MachineUser *struct {
			FullName string `json:"fullName"`
		} `json:"machineUser"`
		CustomerID *string `json:"customerId"`
		SystemID   *string `json:"systemId"`
	} `json:"actor"`
	Entry struct {
		Typename         string  `json:"__typename"`
		Subject          *string `json:"subject"`
		FullTextContent  *string `json:"fullTextContent"`
		TextContent      *string `json:"textContent"`
		Text             *string `json:"text"`
		ChatText         *string `json:"chatText"`
		NoteText         *string `json:"noteText"`
		Markdown         *string `json:"markdown"`
		SlackMessageText *string `json:"slackMessageText"`
		SlackReplyText   *string `json:"slackReplyText"`
		ResolvedText     *string `json:"resolvedText"`
		Title            *string `json:"title"`
		Components       []struct {
			Text      *string `json:"text"`
			PlainText *string `json:"plainText"`
		} `json:"components"`
	} `json:"entry"`
}

// message turns a timeline entry into a message to read, or reports false
// for entries with nothing to read, such as status changes.
func (n plainTimelineNode) message() (plainMessage, bool) {
	str := func(ps ...*string) string {
		for _, p := range ps {
			if p != nil && strings.TrimSpace(*p) != "" {
				return *p
			}
		}
		return ""
	}
	e := n.Entry
	msg := plainMessage{Kind: strings.ToLower(strings.TrimSuffix(e.Typename, "Entry"))}
	switch e.Typename {
	case "EmailEntry":
		msg.Subject = str(e.Subject)
		msg.Text = str(e.FullTextContent, e.TextContent)
	case "ChatEntry":
		msg.Text = str(e.ChatText, e.Text)
	case "SlackMessageEntry", "SlackReplyEntry":
		msg.Kind, msg.Text = "slack", str(e.SlackMessageText, e.SlackReplyText)
	case "NoteEntry":
		msg.Text = str(e.NoteText, e.Markdown, e.Text)
	case "ThreadDiscussionMessageEntry":
		msg.Kind, msg.Text = "discussion", str(e.ResolvedText, e.Text)
	case "CustomEntry", "ThreadEventEntry":
		// Forms, API-created threads and events carry their text in
		// components, under a title.
		var parts []string
		for _, c := range e.Components {
			if t := str(c.Text, c.PlainText); t != "" {
				parts = append(parts, t)
			}
		}
		msg.Text = strings.Join(parts, "\n\n")
		if msg.Text != "" {
			msg.Subject = str(e.Title)
		} else if e.Typename == "CustomEntry" {
			msg.Text = str(e.Title)
		}
		if e.Typename == "ThreadEventEntry" {
			msg.Kind = "event"
		}
	}
	msg.Text = strings.TrimSpace(strings.ReplaceAll(msg.Text, "\r\n", "\n"))
	if msg.Text == "" {
		return plainMessage{}, false
	}
	a := n.Actor
	switch {
	case a.Customer != nil:
		msg.Who, msg.Customer = a.Customer.FullName, true
	case a.User != nil:
		msg.Who = a.User.FullName
	case a.MachineUser != nil:
		msg.Who = a.MachineUser.FullName
	case a.CustomerID != nil:
		msg.Who, msg.Customer = "Deleted customer", true
	default:
		msg.Who = "System"
	}
	msg.At, _ = time.Parse(time.RFC3339, n.Timestamp.ISO)
	return msg, true
}

// fetchPlainTimeline reads a thread's whole timeline, oldest first, keeping
// the entries with something to read. A variable so tests never reach Plain.
var fetchPlainTimeline = func(threadID string) ([]plainMessage, error) {
	var nodes []plainTimelineNode
	var cursor any
	for len(nodes) < plainMaxEntries {
		var r struct {
			Thread *struct {
				TimelineEntries struct {
					PageInfo plainPageInfo `json:"pageInfo"`
					Edges    []struct {
						Node plainTimelineNode `json:"node"`
					} `json:"edges"`
				} `json:"timelineEntries"`
			} `json:"thread"`
		}
		args := map[string]any{"threadId": threadID, "timelineFirst": plainPageSize, "timelineCursor": cursor}
		if err := callPlainTool("getThreadDetails", args, &r); err != nil {
			return nil, err
		}
		if r.Thread == nil {
			return nil, fmt.Errorf("plain: thread %s not found", threadID)
		}
		for _, e := range r.Thread.TimelineEntries.Edges {
			nodes = append(nodes, e.Node)
		}
		pi := r.Thread.TimelineEntries.PageInfo
		if !pi.HasNextPage || pi.EndCursor == "" || len(r.Thread.TimelineEntries.Edges) == 0 {
			break
		}
		cursor = pi.EndCursor
	}
	return plainMessages(nodes), nil
}

// plainMessages keeps the entries with something to read, oldest first.
func plainMessages(nodes []plainTimelineNode) []plainMessage {
	var msgs []plainMessage
	for _, n := range nodes {
		if m, ok := n.message(); ok {
			msgs = append(msgs, m)
		}
	}
	slices.SortStableFunc(msgs, func(a, b plainMessage) int { return a.At.Compare(b.At) })
	return msgs
}

// investigationsDir is the support-investigations checkout that threads are
// sent to: REX_SIDEKICK_INVESTIGATIONS_DIR, or ~/clerk/support-investigations.
func investigationsDir() string {
	home, _ := os.UserHomeDir()
	if d := plainSetting("REX_SIDEKICK_INVESTIGATIONS_DIR"); d != "" {
		if rest, ok := strings.CutPrefix(d, "~/"); ok {
			return filepath.Join(home, rest)
		}
		return d
	}
	return filepath.Join(home, "clerk", "support-investigations")
}

// plainWorkerName names the Rex tab, Claude session and worker investigating
// a thread. It's the same every time, so sending a thread again finds the
// worker already on it.
func plainWorkerName(t plainThread) string {
	return "plain-" + cmp.Or(t.Ref, t.ID)
}

// investigationPrompt is what the support-investigations session starts with.
// It names the thread and leaves the customer's words for the session to pull
// through Atlas, as the folder's AGENTS.md asks.
func investigationPrompt(t plainThread, url string) string {
	ref := cmp.Or(t.Ref, t.ID)
	var b strings.Builder
	fmt.Fprintf(&b, "Investigate Plain thread %s (%s): %q.\n", t.ID, ref, oneLine(t.Title))
	if url != "" {
		fmt.Fprintf(&b, "Thread: %s\n", url)
	}
	b.WriteString("\nFollow AGENTS.md: pull the full thread through the atlas-mcp skill first, " +
		"check for a prior investigation, then analyze and troubleshoot the issue. ")
	fmt.Fprintf(&b, "When you're done, send me a summary through the sidekick: "+
		"`rex-sidekick tell --no-open --detail \"<root cause, evidence, suggested customer reply, open questions>\" \"%s: <one-line finding>\"`. "+
		"If you need something from me along the way, ask with `rex-sidekick ask --no-open`.", ref)
	return b.String()
}

// launchInvestigation opens a Rex tab in dir with Claude investigating, and
// returns its tab and pane. A variable so tests can stand in for Rex.
var launchInvestigation = func(session, dir, name, prompt string) (window, block string, err error) {
	out, err := exec.Command("rex", "window", "new", "-s", session, name,
		"--cwd", dir, "--focus=false", "--json",
		"--", "claude", "-n", name, prompt).Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return "", "", fmt.Errorf("rex window new: %s", strings.TrimSpace(string(ee.Stderr)))
		}
		return "", "", fmt.Errorf("rex window new: %w", err)
	}
	var r struct {
		WindowID string   `json:"window_id"`
		BlockIDs []string `json:"block_ids"`
	}
	if err := json.Unmarshal(out, &r); err != nil || len(r.BlockIDs) == 0 {
		return "", "", fmt.Errorf("rex window new: unexpected output %q", truncate(strings.TrimSpace(string(out)), 200))
	}
	return r.WindowID, r.BlockIDs[0], nil
}
