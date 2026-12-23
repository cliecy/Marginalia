package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func logOf(t *testing.T, f *fixture) []string {
	t.Helper()
	return strings.Split(strings.TrimSpace(gitCmd(t, f.notes, "log", "--format=%s")), "\n")
}

// everCommitted reports whether some commit holds path with exactly content.
func everCommitted(t *testing.T, f *fixture, path, content string) bool {
	t.Helper()
	for _, rev := range strings.Fields(gitCmd(t, f.notes, "log", "--format=%H", "--diff-filter=d", "--", path)) {
		if gitCmd(t, f.notes, "show", rev+":"+path) == content {
			return true
		}
	}
	return false
}

// Text written by another program and never committed must survive every way
// of replacing it through the app.
func TestOutsideEditsSurviveInHistory(t *testing.T) {
	const outside = "typed in Obsidian, never committed\n"
	for _, c := range []struct {
		name string
		do   func(c *client)
	}{
		{"delete", func(c *client) { expect(c.t, c.do("DELETE", "/api/note?path=A.md", nil), 200) }},
		{"forced save", func(c *client) {
			expect(c.t, c.do("PUT", "/api/note", jsonMap{"path": "A.md", "content": "mine\n"}), 200)
		}},
		{"AI delete", func(c *client) {
			expect(c.t, c.do("POST", "/api/ai/apply", jsonMap{"operations": []any{jsonMap{"op": "delete", "path": "A.md"}}}), 200)
		}},
		{"AI create over it", func(c *client) {
			expect(c.t, c.do("POST", "/api/ai/apply", jsonMap{"operations": []any{jsonMap{"op": "create", "path": "A.md", "after": "ai\n"}}}), 200)
		}},
		{"MCP write", func(c *client) {
			res := c.do("POST", "/mcp", jsonMap{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
				"params": jsonMap{"name": "write_note", "arguments": jsonMap{"path": "A.md", "content": "agent\n"}}})
			expect(c.t, res, 200)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := gitFixture(t)
			writeFile(t, f.notes, "A.md", outside)
			c.do(f.bearer())
			if data, _ := os.ReadFile(filepath.Join(f.notes, "A.md")); string(data) == outside {
				t.Fatal("nothing was replaced")
			}
			if !everCommitted(t, f, "A.md", outside) {
				t.Errorf("lost; log = %q", logOf(t, f))
			}
		})
	}
}

func TestRestoreVersion(t *testing.T) {
	f := gitFixture(t)
	c := f.app()
	first, second := "one\r\n\r\nvery first\r\n", "two\n"
	save := func(text string) string {
		t.Helper()
		res := c.do("PUT", "/api/note", jsonMap{"path": "N.md", "content": text})
		expect(t, res, 200)
		return decode[jsonMap](t, res)["etag"].(string)
	}
	stale := save(first)
	f.core.Git().Flush()
	etag := save(second) // saved a moment ago, not committed yet

	history := func(query string) []any {
		t.Helper()
		res := c.do("GET", "/api/history?path=N.md"+query, nil)
		expect(t, res, 200)
		return decode[jsonMap](t, res)["history"].([]any)
	}
	rev := history("")[0].(jsonMap)["rev"].(string)
	expect(t, c.do("POST", "/api/history/restore", jsonMap{"path": "N.md", "rev": rev, "base_etag": stale}), 409)
	expect(t, c.do("POST", "/api/history/restore", jsonMap{"path": "N.md", "rev": rev, "base_etag": etag}), 200)

	if data, _ := os.ReadFile(filepath.Join(f.notes, "N.md")); string(data) != first {
		t.Errorf("restored %q", data)
	}
	if got := logOf(t, f); len(got) != 3 || got[0] != "web: restore N.md from "+rev[:7] || got[1] != "web: edit N.md" {
		t.Errorf("log = %q", got)
	}
	if !everCommitted(t, f, "N.md", second) {
		t.Error("the version before the restore is not in the history")
	}
	if len(history("")) != 3 || len(history("&limit=2")) != 2 {
		t.Error("history has the wrong length")
	}
	expect(t, c.do("GET", "/api/history?path=N.md&limit=0", nil), 422)
	expect(t, c.do("GET", "/api/history?path=N.md&limit=x", nil), 422)
	expect(t, c.do("POST", "/api/history/restore", jsonMap{"path": "N.md", "rev": "nope"}), 404)
	expect(t, c.do("POST", "/api/history/restore", jsonMap{"path": "N.md", "rev": "0123456789"}), 404)
	expect(t, c.do("POST", "/api/history/restore", jsonMap{"path": "../N.md", "rev": rev}), 400)
	expect(t, c.do("POST", "/api/history/restore", jsonMap{"path": "N.md"}), 422)
}

func TestHistoryWithoutARepository(t *testing.T) {
	f := newFixture(t)
	c := f.loggedIn()
	res := c.do("GET", "/api/history?path=A.md", nil)
	expect(t, res, 200)
	if got := decode[jsonMap](t, res)["history"].([]any); len(got) != 0 {
		t.Errorf("history = %v", got)
	}
	res = f.bearer().do("POST", "/api/history/restore", jsonMap{"path": "A.md", "rev": "0123456"})
	expect(t, res, 409)
	if !strings.Contains(res.Body.String(), "没有启用 git") {
		t.Errorf("detail = %s", res.Body)
	}
}

// A rename and every link it rewrites are one commit; edits that were
// waiting to be committed do not get mixed in.
func TestMoveIsOneCommit(t *testing.T) {
	f := gitFixture(t)
	c := f.bearer()
	gitCmd(t, f.notes, "add", ".")
	gitCmd(t, f.notes, "commit", "-qm", "init")
	expect(t, c.do("PUT", "/api/note", jsonMap{"path": "A.md", "content": "# A\nsee [[B]] and [[B#h|b]]\n"}), 200)
	writeFile(t, f.notes, "C.md", "from Obsidian: [[sub/B]]\n")
	res := c.do("POST", "/api/move", jsonMap{"path": "sub/B.md", "to": "topics/Bee.md"})
	expect(t, res, 200)
	if got := decode[jsonMap](t, res)["updated_links_in"].([]any); len(got) != 2 {
		t.Errorf("updated = %v", got)
	}
	if got := logOf(t, f)[0]; got != "web: move sub/B.md -> topics/Bee.md" {
		t.Errorf("subject = %q", got)
	}
	want := "M\tA.md\nM\tC.md\nR100\tsub/B.md\ttopics/Bee.md\n"
	if got := gitCmd(t, f.notes, "show", "-M", "--name-status", "--format="); got != want {
		t.Errorf("commit =\n%s", got)
	}
	if !everCommitted(t, f, "C.md", "from Obsidian: [[sub/B]]\n") {
		t.Error("C.md was not kept before its link was rewritten")
	}
	if got := gitCmd(t, f.notes, "status", "--porcelain"); got != "" {
		t.Errorf("uncommitted: %q", got)
	}
}
