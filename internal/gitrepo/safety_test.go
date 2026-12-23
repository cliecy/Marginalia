package gitrepo

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// subjects lists the commit subjects of a repository, newest first.
func subjects(t *testing.T, root string) []string {
	t.Helper()
	return strings.Split(strings.TrimSpace(sh(t, root, "git", "log", "--format=%s")), "\n")
}

// pair returns two clones of one remote that share a commit with n.md and
// other.md, and a Repo for the first.
func pair(t *testing.T, opts Options) (repo *Repo, local, elsewhere string) {
	t.Helper()
	tmp := t.TempDir()
	remote := filepath.Join(tmp, "remote.git")
	local, elsewhere = filepath.Join(tmp, "local"), filepath.Join(tmp, "elsewhere")
	sh(t, tmp, "git", "init", "-q", "--bare", "-b", "master", remote)
	sh(t, tmp, "git", "clone", "-q", remote, local)
	sh(t, local, "git", "checkout", "-q", "-b", "master")
	write(t, filepath.Join(local, "n.md"), "one\ntwo\nthree\nfour\nfive\n")
	write(t, filepath.Join(local, "other.md"), "other\n")
	sh(t, local, "git", "add", ".")
	sh(t, local, "git", "commit", "-qm", "init")
	sh(t, local, "git", "push", "-q", "origin", "master")
	sh(t, tmp, "git", "clone", "-q", remote, elsewhere)
	opts.Root, opts.AuthorName, opts.AuthorEmail = local, "t", "t@x"
	opts.Enabled, opts.Delay = true, time.Hour
	repo = New(opts)
	t.Cleanup(repo.Close)
	return repo, local, elsewhere
}

func pushChange(t *testing.T, dir, name, content string) {
	t.Helper()
	write(t, filepath.Join(dir, name), content)
	sh(t, dir, "git", "add", ".")
	sh(t, dir, "git", "commit", "-qm", "elsewhere")
	sh(t, dir, "git", "push", "-q", "origin", "master")
}

func TestPreserve(t *testing.T) {
	isolateGit(t)
	repo, root := newRepo(t)
	write(t, filepath.Join(root, ".gitignore"), "ignored.md\n")
	write(t, filepath.Join(root, "ignored.md"), "x")
	write(t, filepath.Join(root, "new.md"), "typed in Obsidian\n")
	write(t, filepath.Join(root, "dir/a.md"), "a\n")
	write(t, filepath.Join(root, "dir/b.md"), "b\n")
	for _, paths := range [][]string{{"new.md"}, {"new.md"}, {"ignored.md"}, {"missing.md"}, {"dir"}, nil} {
		if err := repo.Preserve(paths); err != nil {
			t.Fatalf("Preserve(%q) = %v", paths, err)
		}
	}
	if got := subjects(t, root); !slices.Equal(got, []string{"web: keep 2 files", "web: keep new.md"}) {
		t.Errorf("log = %q", got)
	}
	// An edit that is already queued keeps its own message.
	write(t, filepath.Join(root, "new.md"), "edited here\n")
	repo.Record([]string{"new.md"}, "web: edit new.md", false)
	if err := repo.Preserve([]string{"new.md"}); err != nil {
		t.Fatal(err)
	}
	if got := subjects(t, root)[0]; got != "web: edit new.md" {
		t.Errorf("subject = %q", got)
	}
	// A failure is reported, so the caller can refuse the change.
	write(t, filepath.Join(root, "new.md"), "again\n")
	write(t, filepath.Join(root, ".git/index.lock"), "")
	if err := repo.Preserve([]string{"new.md"}); err == nil {
		t.Error("Preserve succeeded although git could not commit")
	}
	os.Remove(filepath.Join(root, ".git/index.lock"))

	disabled := New(Options{Root: root})
	if err := disabled.Preserve([]string{"new.md"}); err != nil {
		t.Errorf("disabled Preserve = %v", err)
	}
}

// Names with pattern characters or a leading colon are names, not pathspecs.
func TestCommitTakesPathsLiterally(t *testing.T) {
	isolateGit(t)
	repo, root := newRepo(t)
	write(t, filepath.Join(root, "a[1].md"), "x")
	write(t, filepath.Join(root, "a1.md"), "not mine")
	repo.Record([]string{"a[1].md"}, "web: a", true)
	if got := strings.Fields(sh(t, root, "git", "ls-files")); !slices.Equal(got, []string{"a[1].md"}) {
		t.Errorf("committed %q", got)
	}
	if len(repo.History("a[1].md", 5)) != 1 {
		t.Error("no history for a[1].md")
	}
	if filepath.Separator == '/' { // a colon is not legal on Windows
		write(t, filepath.Join(root, ":x.md"), "colon\n")
		write(t, filepath.Join(root, "b.md"), "plain text\n")
		repo.Record([]string{":x.md", "b.md"}, "web: b", true)
		if repo.Pending() != 0 || len(repo.History(":x.md", 5)) != 1 || len(repo.History("b.md", 5)) != 1 {
			t.Error("a name starting with a colon blocked the commit")
		}
	}
}

// Edits made outside the app (not committed) that clash with the remote must
// not end up as conflict markers in the note.
func TestSyncConflictWithUncommittedEdit(t *testing.T) {
	isolateGit(t)
	repo, local, elsewhere := pair(t, Options{})
	pushChange(t, elsewhere, "n.md", "ONE\ntwo\nthree\nfour\nfive\n")
	note, other := filepath.Join(local, "n.md"), filepath.Join(local, "other.md")
	mine := "mine\ntwo\nthree\nfour\nfive\n"
	write(t, note, mine)
	write(t, other, "also edited\n")

	_, err := repo.Sync()
	if err == nil || !strings.HasPrefix(err.Error(), "远程与本地修改冲突") {
		t.Fatalf("sync = %v", err)
	}
	if got := read(t, note); got != mine {
		t.Errorf("n.md = %q", got)
	}
	if got := read(t, other); got != "also edited\n" {
		t.Errorf("other.md = %q", got)
	}
	if got := sh(t, local, "git", "stash", "list"); got != "" {
		t.Errorf("left in the stash: %q", got)
	}
	if got, _ := repo.Show(strings.TrimSpace(sh(t, local, "git", "rev-parse", "HEAD")), "n.md"); got != mine {
		t.Errorf("the local edit is not in the history: %q", got)
	}
}

func TestSyncMergesUncommittedEdits(t *testing.T) {
	isolateGit(t)
	repo, local, elsewhere := pair(t, Options{})
	pushChange(t, elsewhere, "n.md", "ONE\ntwo\nthree\nfour\nfive\n")
	write(t, filepath.Join(local, "n.md"), "one\ntwo\nthree\nfour\nFIVE\n")
	write(t, filepath.Join(local, "other.md"), "also edited\n")
	res, err := repo.Sync()
	if err != nil || res.Pulled != 1 || res.Pushed != 1 {
		t.Fatalf("sync = %+v, %v", res, err)
	}
	if got := read(t, filepath.Join(local, "n.md")); got != "ONE\ntwo\nthree\nfour\nFIVE\n" {
		t.Errorf("n.md = %q", got)
	}
	// A file the remote did not touch stays an uncommitted edit.
	if got := sh(t, local, "git", "status", "--porcelain"); got != " M other.md\n" {
		t.Errorf("status = %q", got)
	}
}

// Talking to the remote may take minutes: notes must be saved and committed
// meanwhile, and only the local rebase may hold the work tree.
func TestCommitDuringSync(t *testing.T) {
	isolateGit(t)
	lock := &countingLock{}
	repo, local, elsewhere := pair(t, Options{WorkTree: lock})
	pushChange(t, elsewhere, "other.md", "from elsewhere\n")
	sh(t, local, "git", "config", "remote.origin.uploadpack", "sleep 1; git-upload-pack")
	done := make(chan error, 1)
	go func() {
		_, err := repo.Sync()
		done <- err
	}()
	time.Sleep(200 * time.Millisecond)
	if lock.held.Load() {
		t.Error("the work tree is locked during the fetch")
	}
	write(t, filepath.Join(local, "n.md"), "written during the sync\n")
	repo.Record([]string{"n.md"}, "web: during", true)
	if got := subjects(t, local)[0]; got != "web: during" {
		t.Errorf("not committed during the sync: %q", got)
	}
	select {
	case err := <-done:
		t.Fatalf("the sync ended too early: %v", err)
	default:
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if lock.locks.Load() != 1 || lock.held.Load() {
		t.Errorf("work tree lock taken %d times, held %v", lock.locks.Load(), lock.held.Load())
	}
	if got := read(t, filepath.Join(local, "n.md")) + read(t, filepath.Join(local, "other.md")); got != "written during the sync\nfrom elsewhere\n" {
		t.Errorf("files = %q", got)
	}
}

type countingLock struct {
	locks atomic.Int32
	held  atomic.Bool
}

func (l *countingLock) Lock()   { l.locks.Add(1); l.held.Store(true) }
func (l *countingLock) Unlock() { l.held.Store(false) }

func TestSyncRefusesUnfinishedState(t *testing.T) {
	isolateGit(t)
	repo, local, elsewhere := pair(t, Options{})
	sh(t, local, "git", "checkout", "-q", "--detach")
	if _, err := repo.Sync(); err == nil || !strings.Contains(err.Error(), "不在任何分支上") {
		t.Errorf("sync with a detached HEAD = %v", err)
	}
	if got := sh(t, elsewhere, "git", "ls-remote", "--heads", "origin"); strings.Count(got, "\n") != 1 {
		t.Errorf("remote branches = %q", got)
	}
	sh(t, local, "git", "checkout", "-q", "master")
	write(t, filepath.Join(local, ".git/MERGE_HEAD"), strings.TrimSpace(sh(t, local, "git", "rev-parse", "HEAD"))+"\n")
	if _, err := repo.Sync(); err == nil || !strings.Contains(err.Error(), "没做完的合并") {
		t.Errorf("sync during a merge = %v", err)
	}
	os.Remove(filepath.Join(local, ".git/MERGE_HEAD"))
}

func TestHistoryLeavesOutDeletionsAndShowBytesIsExact(t *testing.T) {
	isolateGit(t)
	repo, root := newRepo(t)
	note := filepath.Join(root, "n.md")
	first := "line\r\n\xb1\xca\xbc\xc7\r\n" // GBK, CRLF
	write(t, note, first)
	repo.Record([]string{"n.md"}, "web: create n.md", true)
	os.Remove(note)
	repo.Record([]string{"n.md"}, "web: delete n.md", true)
	write(t, note, "back\n")
	repo.Record([]string{"n.md"}, "web: create n.md again", true)

	history := repo.History("n.md", DefaultHistoryLimit)
	if len(history) != 2 || history[0].Subject != "web: create n.md again" || history[1].Subject != "web: create n.md" {
		t.Fatalf("history = %+v", history)
	}
	data, err := repo.ShowBytes(history[1].Rev, "n.md")
	if err != nil || string(data) != first {
		t.Errorf("ShowBytes = %q, %v", data, err)
	}
	if _, err := repo.ShowBytes("nope", "n.md"); !errors.Is(err, ErrInvalidRevision) {
		t.Errorf("ShowBytes(nope) = %v", err)
	}
	if got := repo.History("n.md", 1); len(got) != 1 {
		t.Errorf("limit ignored: %d", len(got))
	}
}

// A rename that only changes the case must reach the history, and so must
// later edits, on disks where note.md and Note.md are the same file.
func TestRenameThatOnlyChangesCase(t *testing.T) {
	isolateGit(t)
	repo, root := newRepo(t)
	write(t, filepath.Join(root, "dir/note.md"), "some text\n")
	repo.Record([]string{"dir/note.md"}, "web: create", true)
	if err := os.Rename(filepath.Join(root, "dir"), filepath.Join(root, "Dir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(root, "Dir/note.md"), filepath.Join(root, "Dir/Note.md")); err != nil {
		t.Fatal(err)
	}
	repo.Record([]string{"dir/note.md", "Dir/Note.md"}, "web: move", true)
	if got := strings.Fields(sh(t, root, "git", "ls-tree", "-r", "--name-only", "HEAD")); !slices.Equal(got, []string{"Dir/Note.md"}) {
		t.Errorf("tree = %q", got)
	}
	write(t, filepath.Join(root, "Dir/Note.md"), "some text\nmore\n")
	repo.Record([]string{"Dir/Note.md"}, "web: edit", true)
	if got := subjects(t, root); !slices.Equal(got, []string{"web: edit", "web: move", "web: create"}) {
		t.Errorf("log = %q", got)
	}
	if got := repo.History("Dir/Note.md", 10); len(got) != 3 {
		t.Errorf("history = %+v", got)
	}

	// Renamed in Finder: nobody told the app, but overwriting still keeps it.
	if err := os.Rename(filepath.Join(root, "Dir/Note.md"), filepath.Join(root, "Dir/NOTE.md")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(root, "Dir/NOTE.md"), "some text\nin Finder\n")
	if err := repo.Preserve([]string{"Dir/NOTE.md"}); err != nil {
		t.Fatal(err)
	}
	head := strings.TrimSpace(sh(t, root, "git", "rev-parse", "HEAD"))
	if got, err := repo.Show(head, "Dir/NOTE.md"); got != "some text\nin Finder\n" {
		t.Errorf("kept %q, %v", got, err)
	}
	if got := sh(t, root, "git", "status", "--porcelain"); got != "" && got != " D Dir/Note.md\n" {
		t.Errorf("status = %q", got)
	}
}
