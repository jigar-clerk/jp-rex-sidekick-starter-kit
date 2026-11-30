package main

import (
	"os"
	"testing"
)

// TestMain keeps tests away from the real Rex panes they might be run in.
// The sidekick resizes its own pane and splits panes beside it, so it reads
// REX_BLOCK. It also hides the claude CLI's model catalog, so the review
// model picker lists the fallback aliases unless a test points it elsewhere.
// It keeps the Plain tab away from the user's Plain sign-in in the Keychain,
// so no test reaches Plain. And it shows every tab, so the tests of the tabs
// the sidekick hides for now keep covering them.
func TestMain(m *testing.M) {
	os.Unsetenv("REX_BLOCK")
	for _, k := range []string{"REX_SIDEKICK_PLAIN_MCP_URL", "REX_SIDEKICK_INVESTIGATIONS_DIR"} {
		os.Unsetenv(k)
	}
	dir, err := os.MkdirTemp("", "claude-config")
	if err != nil {
		panic(err)
	}
	os.Setenv("CLAUDE_CONFIG_DIR", dir)
	os.Setenv("XDG_CONFIG_HOME", dir)
	plainAuthStore = &memAuthStore{}
	openBrowser = func(string) {}
	visibleTabs = []int{tabInbox, tabTodo, tabPRs, tabWorkers, tabPlain, tabPlainMine}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}
