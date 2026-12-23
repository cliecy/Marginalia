package vault

// Tests that no change of the vault can lose text: concurrent writers, other
// programs saving at the same moment, encodings, and what is kept in the
// history before it is replaced.

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

func safetyVault(t *testing.T, files map[string]string) (*Vault, string) {
	t.Helper()
	root := t.TempDir()
	for rel, content := range files {
		put(t, root, rel, content)
	}
	v, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	return v, v.Root()
}

func put(t *testing.T, root, rel, content string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func get(t *testing.T, root, rel string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
	if err != nil {
		return "<missing>"
	}
	return string(data)
}

// keeper records what was on disk when the vault asked to keep it.
type keeper struct {
	root string
	kept []string
	err  error
}

func (k *keeper) keep(paths []string) error {
	for _, p := range paths {
		data, _ := os.ReadFile(filepath.Join(k.root, filepath.FromSlash(p)))
		k.kept = append(k.kept, p+"="+string(data))
	}
	return k.err
}

func (k *keeper) take() []string {
	kept := k.kept
	k.kept = nil
	return kept
}

// Of many writers that all read the same version, exactly one may win.
func TestConcurrentWritersCannotOverwriteEachOther(t *testing.T) {
	v, root := safetyVault(t, map[string]string{"n.md": "start"})
	for round := range 20 {
		note, err := v.ReadNote("n.md")
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		var mu sync.Mutex
		var winners []string
		for i := range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				text := fmt.Sprintf("round %d writer %d", round, i)
				_, err := v.WriteNote("n.md", text, &note.ETag)
				if err == nil {
					mu.Lock()
					winners = append(winners, text)
					mu.Unlock()
				} else if !errors.Is(err, ErrConflict) {
					t.Error(err)
				}
			}()
		}
		wg.Wait()
		if len(winners) != 1 || get(t, root, "n.md") != winners[0] {
			t.Fatalf("winners %q, file %q", winners, get(t, root, "n.md"))
		}
	}
}

func TestConcurrentCreatesKeepOneNote(t *testing.T) {
	v, root := safetyVault(t, nil)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var created []string
	for i := range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			text := fmt.Sprint("writer ", i)
			if _, err := v.Create("new.md", text, false); err == nil {
				mu.Lock()
				created = append(created, text)
				mu.Unlock()
			} else if !errors.Is(err, ErrConflict) {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if len(created) != 1 || get(t, root, "new.md") != created[0] {
		t.Fatalf("created %q, file %q", created, get(t, root, "new.md"))
	}
}

// Obsidian does not know the vault's lock: it can save between the check and
// the rename. The keeper runs in exactly that window.
func TestAnotherProgramSavesDuringAWrite(t *testing.T) {
	v, root := safetyVault(t, map[string]string{"n.md": "old", "links.md": "[[n]]", "gone.md": "x"})
	saves := 0
	v.SetKeeper(func(paths []string) error {
		saves++
		if saves == 1 {
			put(t, root, paths[0], "saved by Obsidian")
		}
		return nil
	})
	etag := ETag([]byte("old"))
	if _, err := v.WriteNote("n.md", "mine", &etag); !errors.Is(err, ErrConflict) {
		t.Errorf("write = %v, want a conflict", err)
	}
	if got := get(t, root, "n.md"); got != "saved by Obsidian" {
		t.Errorf("n.md = %q", got)
	}

	// An unconditional write starts over and keeps the newer version first.
	k := &keeper{root: root}
	first := true
	v.SetKeeper(func(paths []string) error {
		err := k.keep(paths)
		if first {
			first = false
			put(t, root, "n.md", "saved again")
		}
		return err
	})
	if _, err := v.WriteNote("n.md", "mine", nil); err != nil {
		t.Fatal(err)
	}
	if want := []string{"n.md=saved by Obsidian", "n.md=saved again"}; !slices.Equal(k.kept, want) || get(t, root, "n.md") != "mine" {
		t.Errorf("kept %q, file %q", k.kept, get(t, root, "n.md"))
	}

	// A move rewrites the version that is there when it gets to it.
	v.SetKeeper(func([]string) error { put(t, root, "links.md", "more text, [[n]]"); return nil })
	if _, err := v.Move("n.md", "m.md", true); err != nil {
		t.Fatal(err)
	}
	if got := get(t, root, "links.md"); got != "more text, [[m]]" {
		t.Errorf("links.md = %q", got)
	}

	// A file that appears at the destination is not replaced.
	v.SetKeeper(func([]string) error { put(t, root, "taken.md", "someone else's"); return nil })
	if _, err := v.Move("m.md", "taken.md", true); !errors.Is(err, ErrConflict) {
		t.Errorf("move = %v, want a conflict", err)
	}
	if get(t, root, "taken.md") != "someone else's" || get(t, root, "m.md") != "mine" {
		t.Errorf("taken.md %q, m.md %q", get(t, root, "taken.md"), get(t, root, "m.md"))
	}
	entries, _ := os.ReadDir(root)
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Errorf("left behind: %s", e.Name())
		}
	}
}

func TestWhatIsReplacedIsKept(t *testing.T) {
	v, root := safetyVault(t, map[string]string{"n.md": "from Obsidian", "links.md": "[[n]]"})
	k := &keeper{root: root}
	v.SetKeeper(k.keep)
	check := func(what string, want ...string) {
		t.Helper()
		if got := k.take(); !slices.Equal(got, want) {
			t.Errorf("%s kept %q, want %q", what, got, want)
		}
	}
	save := func(text string, base string) string {
		t.Helper()
		res, err := v.SaveDraft("n.md", text, &base)
		if err != nil {
			t.Fatal(err)
		}
		return res.ETag
	}
	// The editor: the version it found is kept, its own drafts are not.
	etag := save("draft 1", ETag([]byte("from Obsidian")))
	check("first draft", "n.md=from Obsidian")
	etag = save("draft 2", etag)
	check("second draft")
	// 「保留我的版本」 replaces a version nobody else has.
	put(t, root, "n.md", "Obsidian again")
	if _, err := v.SaveDraft("n.md", "draft 3", nil); err != nil {
		t.Fatal(err)
	}
	check("forced draft", "n.md=Obsidian again")
	// Other writers replace drafts too, and those are not in git yet.
	etag = ETag([]byte("draft 3"))
	if _, err := v.WriteNote("n.md", "by an agent", &etag); err != nil {
		t.Fatal(err)
	}
	check("WriteNote", "n.md=draft 3")
	if _, err := v.WriteNote("n.md", "by an agent", nil); err != nil {
		t.Fatal(err)
	}
	check("writing the same text")
	if _, err := v.Move("n.md", "m.md", true); err != nil {
		t.Fatal(err)
	}
	check("Move", "n.md=by an agent", "links.md=[[n]]")

	// When keeping fails nothing is replaced, except by the user's own typing.
	k.err = errors.New("disk full")
	if err := v.Delete("m.md"); err == nil || !strings.Contains(err.Error(), "disk full") {
		t.Errorf("delete = %v", err)
	}
	if _, err := v.WriteNote("m.md", "x", nil); err == nil {
		t.Error("WriteNote replaced a version that could not be kept")
	}
	if _, err := v.Move("m.md", "z.md", true); err == nil {
		t.Error("Move went ahead")
	}
	if get(t, root, "m.md") != "by an agent" || get(t, root, "links.md") != "[[m]]" {
		t.Errorf("m.md %q, links.md %q", get(t, root, "m.md"), get(t, root, "links.md"))
	}
	if _, err := v.SaveDraft("m.md", "typed", nil); err != nil || get(t, root, "m.md") != "typed" {
		t.Errorf("draft = %v, %q", err, get(t, root, "m.md"))
	}
	k.err = nil
	k.take()
	if err := v.Delete("m.md"); err != nil {
		t.Fatal(err)
	}
	check("Delete", "m.md=typed")
}

// A GBK note reaches the editor with U+FFFD for the bytes it cannot show.
func TestOtherEncodingsAreNotDestroyed(t *testing.T) {
	gbk := "\xb1\xca\xbc\xc7 [[B]]\n"
	v, root := safetyVault(t, map[string]string{"gbk.md": gbk, "B.md": "b"})
	note, err := v.ReadNote("gbk.md")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := v.SaveDraft("gbk.md", note.Content+"more", &note.ETag); !errors.Is(err, ErrInvalid) {
		t.Errorf("save = %v, want a refusal", err)
	}
	if get(t, root, "gbk.md") != gbk {
		t.Error("the note was damaged")
	}
	if _, err := v.Move("B.md", "C.md", true); err != nil {
		t.Fatal(err)
	}
	if got := get(t, root, "gbk.md"); got != "\xb1\xca\xbc\xc7 [[C]]\n" {
		t.Errorf("after the move: %q", got)
	}
	// Replacing it on purpose with proper text is fine.
	if _, err := v.WriteNote("gbk.md", "笔记\n", nil); err != nil {
		t.Error(err)
	}
}

// A move that cannot rewrite every link is undone.
func TestMoveIsUndoneWhenALinkCannotBeRewritten(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root ignores permissions")
	}
	v, root := safetyVault(t, map[string]string{"n.md": "n", "a.md": "[[n]]", "locked/z.md": "[[n]]"})
	locked := filepath.Join(root, "locked")
	if err := os.Chmod(locked, 0o555); err != nil {
		t.Skip(err)
	}
	defer os.Chmod(locked, 0o755)
	if f, err := os.Create(filepath.Join(locked, "probe")); err == nil {
		f.Close()
		t.Skip("folder permissions are not enforced here")
	}
	if _, err := v.Move("n.md", "m.md", true); err == nil {
		t.Fatal("the move succeeded")
	}
	if get(t, root, "n.md") != "n" || get(t, root, "a.md") != "[[n]]" || get(t, root, "m.md") != "<missing>" {
		t.Errorf("n %q, a %q, m %q", get(t, root, "n.md"), get(t, root, "a.md"), get(t, root, "m.md"))
	}
}

func TestMoveLinks(t *testing.T) {
	for _, c := range []struct {
		name     string
		files    map[string]string
		src, dst string
		want     map[string]string
		updated  []string
	}{
		{"rename keeps headings, aliases, blocks and embeds",
			map[string]string{"dir/Old.md": "x", "a.md": "[[Old]] [[Old#H|see]] [[Old#^b1]] ![[Old]] [[dir/Old|p]] [[old]] [[Older]]"},
			"dir/Old.md", "dir/New.md",
			map[string]string{"a.md": "[[New]] [[New#H|see]] [[New#^b1]] ![[New]] [[New|p]] [[New]] [[Older]]"}, []string{"a.md"}},
		{"alias in a table",
			map[string]string{"Old.md": "x", "a.md": "| [[Old\\|see]] | [[Old#H\\|h]] |\n"}, "Old.md", "New.md",
			map[string]string{"a.md": "| [[New\\|see]] | [[New#H\\|h]] |\n"}, []string{"a.md"}},
		{"moving to a folder leaves [[name]] alone but fixes paths",
			map[string]string{"in/N.md": "x", "a.md": "[[N]]", "b.md": "[[in/N]] [[in/N.md#h]]"}, "in/N.md", "out/N.md",
			map[string]string{"a.md": "[[N]]", "b.md": "[[N]] [[N#h]]"}, []string{"b.md"}},
		{"a name that is taken needs the path",
			map[string]string{"Old.md": "x", "deep/er/Same.md": "s", "a.md": "[[Old]]"}, "Old.md", "dir/Same.md",
			map[string]string{"a.md": "[[dir/Same]]"}, []string{"a.md"}},
		{"links to a namesake keep their meaning",
			map[string]string{"x/y/Same.md": "s", "Old.md": "o", "a.md": "[[Same]] [[Old]]"}, "Old.md", "Same.md",
			map[string]string{"a.md": "[[x/y/Same]] [[Same]]"}, []string{"a.md"}},
		{"namesakes: only links to the moved one change",
			map[string]string{"x/Same.md": "1", "y/Same.md": "2", "a.md": "[[x/Same]] [[y/Same]]", "y/b.md": "[[Same]]"}, "x/Same.md", "x/Unique.md",
			map[string]string{"a.md": "[[Unique]] [[y/Same]]", "y/b.md": "[[Same]]"}, []string{"a.md"}},
		{"links of the note to itself, and its relative links",
			map[string]string{"in/N.md": "[[N#h]] [[in/N]] [b](B.md) [b](./B.md#x) ![p](../pic%201.png) [self](N.md)", "in/B.md": "b", "pic 1.png": "p"},
			"in/N.md", "out/deep/M.md",
			map[string]string{"out/deep/M.md": "[[M#h]] [[M]] [b](../../in/B.md) [b](../../in/B.md#x) ![p](../../pic%201.png) [self](M.md)"}, []string{}},
		{"markdown links",
			map[string]string{"in/N.md": "n", "a.md": `[n](in/N.md "t") [n](in/N.md#h) [w](https://x.org/in/N.md)`, "s/b.md": "[n](../in/N.md) [r](in/N.md)"},
			"in/N.md", "in/新 名(1).md",
			map[string]string{"a.md": `[n](in/新%20名%281%29.md "t") [n](in/新%20名%281%29.md#h) [w](https://x.org/in/N.md)`,
				"s/b.md": "[n](../in/新%20名%281%29.md) [r](in/新%20名%281%29.md)"}, []string{"a.md", "s/b.md"}},
		{"code is not a link",
			map[string]string{"Old.md": "x", "a.md": "`[[Old]]` [[Old]] ``a ` [[Old]]``\n```sh\n[[Old]]\n```\n- ~~~\n  [[Old]]\n  ~~~\n[[Old]] ` alone\n\n[[Old]] `\n"},
			"Old.md", "New.md",
			map[string]string{"a.md": "`[[Old]]` [[New]] ``a ` [[Old]]``\n```sh\n[[Old]]\n```\n- ~~~\n  [[Old]]\n  ~~~\n[[New]] ` alone\n\n[[New]] `\n"}, []string{"a.md"}},
		{"frontmatter links and CRLF",
			map[string]string{"Old.md": "x", "a.md": "---\r\nup: \"[[Old]]\"\r\n---\r\ntext\r\n"}, "Old.md", "New.md",
			map[string]string{"a.md": "---\r\nup: \"[[New]]\"\r\n---\r\ntext\r\n"}, []string{"a.md"}},
		{"a folder",
			map[string]string{"P/N.md": "[[P/M]] [[M]] [m](M.md) [o](../o.md)", "P/M.md": "m", "P/pic.png": "p", "o.md": "[[P/N]] ![[P/pic.png]] [n](P/N.md) [[N]]"},
			"P", "Q/R",
			map[string]string{"Q/R/N.md": "[[M]] [[M]] [m](M.md) [o](../../o.md)", "o.md": "[[N]] ![[pic.png]] [n](Q/R/N.md) [[N]]"},
			[]string{"Q/R/N.md", "o.md"}},
		{"attachments", map[string]string{"_assets/a.png": "p", "n.md": "![[a.png|200]] ![x](_assets/a.png)"}, "_assets/a.png", "_assets/b c.png",
			map[string]string{"n.md": "![[b c.png|200]] ![x](_assets/b%20c.png)"}, []string{"n.md"}},
		{"the .markdown extension",
			map[string]string{"Old.markdown": "x", "z/New.md": "z", "a.md": "[[Old]]"}, "Old.markdown", "y/New.markdown",
			map[string]string{"a.md": "[[y/New.markdown]]"}, []string{"a.md"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			v, root := safetyVault(t, c.files)
			before := map[string][]string{}
			ix := v.Index()
			for _, note := range ix.Notes() {
				before[note] = ix.LinksFrom(note, get(t, root, note))
			}
			res, err := v.Move(c.src, c.dst, true)
			if err != nil {
				t.Fatal(err)
			}
			for rel, want := range c.want {
				if got := get(t, root, rel); got != want {
					t.Errorf("%s =\n%q, want\n%q", rel, got, want)
				}
			}
			slices.Sort(res.UpdatedLinksIn)
			slices.Sort(c.updated)
			if !slices.Equal(res.UpdatedLinksIn, c.updated) {
				t.Errorf("updated %q, want %q", res.UpdatedLinksIn, c.updated)
			}
			if strings.Contains(c.name, "code") {
				return // LinksFrom also reads code
			}
			// Whatever the text looks like: every link leads where it led.
			r := newRelinker(ix, c.src, c.dst)
			after := v.Index()
			for note, links := range before {
				var want []string
				for _, l := range links {
					want = append(want, r.moved(l))
				}
				if got := after.LinksFrom(r.moved(note), get(t, root, r.moved(note))); !slices.Equal(got, want) {
					t.Errorf("%s links to %q, want %q", r.moved(note), got, want)
				}
			}
		})
	}
}

// "note" -> "Note": on a case-insensitive disk the destination "exists".
func TestMoveCanChangeCase(t *testing.T) {
	v, root := safetyVault(t, map[string]string{"note.md": "x", "a.md": "[[note]]", "dir/b.md": "b"})
	if _, err := v.Move("note.md", "Note.md", true); err != nil {
		t.Fatal(err)
	}
	if _, err := v.Move("dir", "Dir", true); err != nil {
		t.Fatal(err)
	}
	if got := v.Files(true); !slices.Equal(got, []string{"Note.md", "a.md", "Dir/b.md"}) {
		t.Errorf("files = %q", got)
	}
	if got := get(t, root, "Note.md"); got != "x" {
		t.Errorf("Note.md = %q", got)
	}
}
