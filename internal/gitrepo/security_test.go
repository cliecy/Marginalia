package gitrepo

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRepositoryHooksDisabled(t *testing.T) {
	isolateGit(t)
	root := t.TempDir()
	sh(t, root, "git", "init", "-q", "-b", "master")
	hooks := filepath.Join(root, ".hooks")
	if err := os.MkdirAll(hooks, 0o755); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(t.TempDir(), "executed")
	hook := "#!/bin/sh\nprintf executed > \"" + filepath.ToSlash(marker) + "\"\n"
	if err := os.WriteFile(filepath.Join(hooks, "prepare-commit-msg"), []byte(hook), 0o755); err != nil {
		t.Fatal(err)
	}
	sh(t, root, "git", "config", "core.hooksPath", ".hooks")

	repo := New(Options{Root: root, AuthorName: "t", AuthorEmail: "t@x", Enabled: true, Delay: time.Hour})
	t.Cleanup(repo.Close)
	write(t, filepath.Join(root, "note.md"), "content")
	repo.Record([]string{"note.md"}, "web: create note.md", true)
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("repository hook ran: stat error = %v", err)
	}
	if got := len(repo.History("note.md", DefaultHistoryLimit)); got != 1 {
		t.Fatalf("commit history length = %d, want 1", got)
	}
	if got := strings.TrimSpace(sh(t, root, "git", "config", "--get", "core.hooksPath")); got != ".hooks" {
		t.Fatalf("repository config was modified: core.hooksPath = %q", got)
	}
}

func TestRepositoryFiltersDisabled(t *testing.T) {
	isolateGit(t)
	root := t.TempDir()
	sh(t, root, "git", "init", "-q", "-b", "master")
	marker := filepath.Join(t.TempDir(), "executed")
	command := "touch '" + filepath.ToSlash(marker) + "'"
	sh(t, root, "git", "config", "filter.evil.clean", command)
	sh(t, root, "git", "config", "filter.evil.process", command)
	sh(t, root, "git", "config", "filter.evil.smudge", command)
	sh(t, root, "git", "config", "filter.evil.required", "true")
	write(t, filepath.Join(root, ".gitattributes"), "*.md filter=evil\n")

	repo := New(Options{Root: root, AuthorName: "t", AuthorEmail: "t@x", Enabled: true, Delay: time.Hour})
	t.Cleanup(repo.Close)
	write(t, filepath.Join(root, "note.md"), "content")
	repo.Record([]string{"note.md"}, "web: create note.md", true)
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("repository filter ran: stat error = %v", err)
	}
	if got := len(repo.History("note.md", DefaultHistoryLimit)); got != 1 {
		t.Fatalf("commit history length = %d, want 1", got)
	}
	if err := os.Remove(filepath.Join(root, "note.md")); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.run(true, defaultTimeout, "checkout", "--", "note.md"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("repository smudge filter ran: stat error = %v", err)
	}
}

func TestStatusRedactsRemoteCredentials(t *testing.T) {
	isolateGit(t)
	repo, root := newRepo(t)
	sh(t, root, "git", "remote", "add", "origin", "https://audit-user:audit-password@example.test/private.git")
	st, err := repo.Status()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(st.Remote, "audit-user") || strings.Contains(st.Remote, "audit-password") {
		t.Fatalf("status leaked credentials: %q", st.Remote)
	}
	if st.Remote != "https://example.test/private.git" {
		t.Fatalf("status remote = %q", st.Remote)
	}
}

func TestRedactURLCredentials(t *testing.T) {
	for in, want := range map[string]string{
		"https://user:password@example.test/repo.git":         "https://example.test/repo.git",
		"https://user:p%40ss@example.test/repo.git":           "https://example.test/repo.git",
		"fatal: cannot reach https://user:password@host/repo": "fatal: cannot reach https://host/repo",
		"git@example.test:owner/repo.git":                     "git@example.test:owner/repo.git",
		"/tmp/local-repo":                                     "/tmp/local-repo",
	} {
		if got := redactURLCredentials(in); got != want {
			t.Errorf("redactURLCredentials(%q) = %q, want %q", in, got, want)
		}
	}
}
