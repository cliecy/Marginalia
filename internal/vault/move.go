package vault

import (
	"bytes"
	"errors"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"marginalia/internal/vault/pystr"
)

// MoveResult reports a move: the new path and the other notes whose links
// were rewritten to follow it (notes inside a moved folder under their new
// path).
type MoveResult struct {
	Path           string   `json:"path"`
	UpdatedLinksIn []string `json:"updated_links_in"`
}

// Move renames a file or folder. Missing sources yield NotFound("file not
// found") and existing destinations Conflict("destination already exists");
// changing only the case of a name is allowed.
//
// With updateLinks every link of the vault keeps pointing at the note it
// pointed at before: wikilinks, embeds and local Markdown links to what moved,
// relative links inside it, and links to a namesake that would now find the
// moved note first. Wikilinks get the shortest unambiguous form ("[[Bee]]",
// or the full path without ".md" when the name is not unique) and keep
// headings, block references and aliases. Links that still work stay as they
// are, and so does everything in code. Notes are rewritten byte for byte apart
// from the links.
//
// What the move changes is kept in the history first (see SetKeeper). When a
// note cannot be rewritten the whole move is undone.
func (v *Vault) Move(src, dst string, updateLinks bool) (*MoveResult, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	source, err := v.Resolve(src)
	if err != nil {
		return nil, err
	}
	destination, err := v.Resolve(dst)
	if err != nil {
		return nil, err
	}
	info, err := v.stat(source)
	if err != nil {
		return nil, NotFound("file not found")
	}
	oldRel, err := v.Rel(source)
	if err != nil {
		return nil, err
	}
	newRel, err := v.Clean(dst)
	if err != nil {
		return nil, err
	}
	if there, err := v.stat(destination); err == nil {
		recased := oldRel != newRel && strings.EqualFold(oldRel, newRel) && os.SameFile(info, there)
		if !recased {
			return nil, Conflict("destination already exists")
		}
	}
	if source == v.root {
		return nil, Invalid("cannot move the vault root")
	}
	if strings.HasPrefix(destination, source+string(filepath.Separator)) {
		return nil, Invalid("cannot move a folder into itself")
	}

	var links *relinker
	var affected []string // current paths of the notes with links to rewrite
	if updateLinks {
		links = newRelinker(v.Index(), oldRel, newRel)
		for _, note := range links.before.Notes() {
			data, err := v.readFile(v.abs(note))
			if err == nil && links.rewrite(note, string(data)) != string(data) {
				affected = append(affected, note)
			}
		}
	}
	if err := v.keep(append([]string{oldRel}, affected...)...); err != nil {
		return nil, err
	}
	if err := v.mkdirAll(filepath.Dir(destination), 0o777); err != nil {
		return nil, err
	}
	if err := v.rename(source, destination); err != nil {
		if errors.Is(err, errChanged) {
			err = Conflict("destination already exists")
		}
		return nil, err
	}

	result := &MoveResult{Path: newRel, UpdatedLinksIn: []string{}}
	type rewritten struct {
		target        string
		before, after []byte
	}
	var done []rewritten
	for _, note := range affected {
		target, before, after, err := v.relink(links, note)
		if err != nil {
			for _, d := range done {
				_ = v.atomicWrite(d.target, d.before, d.after)
			}
			_ = v.rename(destination, source)
			return nil, err
		}
		if after == nil {
			continue
		}
		done = append(done, rewritten{target, before, after})
		if note != oldRel {
			result.UpdatedLinksIn = append(result.UpdatedLinksIn, links.moved(note))
		}
	}
	for p := range v.drafts {
		if p == source || strings.HasPrefix(p, source+string(filepath.Separator)) {
			delete(v.drafts, p)
		}
	}
	return result, nil
}

// abs is the OS path of a path listed by Files.
func (v *Vault) abs(rel string) string { return filepath.Join(v.root, filepath.FromSlash(rel)) }

// relink rewrites the links of one note after the move. It starts over when
// another program saves the note at the same moment. after is nil when there
// was nothing to rewrite (any more).
func (v *Vault) relink(links *relinker, note string) (target string, before, after []byte, err error) {
	for attempt := 1; ; attempt++ {
		target, err = v.confine(realpath(v.abs(links.moved(note))))
		if err != nil {
			return "", nil, nil, nil // a symlink that now leads nowhere
		}
		before, err = v.readFile(target)
		if err != nil {
			return "", nil, nil, err
		}
		after = []byte(links.rewrite(note, string(before)))
		if bytes.Equal(before, after) {
			return target, before, nil, nil
		}
		err = v.atomicWrite(target, after, before)
		if err == nil || !errors.Is(err, errChanged) || attempt == 3 {
			return target, before, after, err
		}
	}
}

// relinker rewrites links so that they mean after a move what they meant
// before it.
type relinker struct {
	before, after  *Index
	oldRel, newRel string
}

func newRelinker(before *Index, oldRel, newRel string) *relinker {
	r := &relinker{before: before, oldRel: oldRel, newRel: newRel}
	paths := make([]string, len(before.sorted))
	for i, rel := range before.sorted {
		paths[i] = r.moved(rel)
	}
	r.after = newIndex(paths)
	return r
}

// moved is where the file rel is after the move.
func (r *relinker) moved(rel string) string {
	if rel == r.oldRel {
		return r.newRel
	}
	if rest, ok := strings.CutPrefix(rel, r.oldRel+"/"); ok {
		return r.newRel + "/" + rest
	}
	return rel
}

// destination decides about one link written as target in note: the file it
// must lead to after the move, or "" when it can stay as it is. markdown says
// that it is a Markdown link, not a wikilink.
func (r *relinker) destination(note, target string, markdown bool) string {
	was, wasByName := r.before.resolve(target, note)
	if was == "" {
		return ""
	}
	want := r.moved(was)
	got, byName := r.after.resolve(target, r.moved(note))
	works := got == want
	if works && byName && (want != was || !wasByName) {
		// Because of the move only the name still matches. That is fine for
		// [[name]] as long as it is unique, but Obsidian would not follow a
		// path that is now wrong.
		works = !strings.Contains(target, "/") && r.after.unique(want)
		if markdown && !wasByName {
			works = false // other Markdown programs only know real paths
		}
	}
	if works {
		return ""
	}
	return want
}

// unique reports whether rel's name (without ".md" for notes) names only rel.
func (ix *Index) unique(rel string) bool { return len(ix.byName[pystr.Lower(linkName(rel))]) == 1 }

// linkName is the short way to link to rel: a note's name without extension.
func linkName(rel string) string {
	if IsNote(rel) {
		return Stem(rel)
	}
	return Name(rel)
}

// wikiTarget is the shortest wikilink target that leads from source to rel.
func (ix *Index) wikiTarget(rel, source string) string {
	full := rel
	if IsNote(rel) {
		full = strings.TrimSuffix(rel, Suffix(rel))
	}
	for _, candidate := range []string{linkName(rel), full} {
		if got, byName := ix.resolve(candidate, source); got == rel && (!byName || ix.unique(rel)) {
			if candidate != full && !ix.unique(rel) {
				continue // it works from here, but only by proximity
			}
			return candidate
		}
	}
	return rel
}

// rewrite returns text, the content of note (its path before the move), with
// its links corrected. Bytes that are not UTF-8 pass through unchanged.
func (r *relinker) rewrite(note, text string) string {
	if !strings.Contains(text, "[[") && !strings.Contains(text, "](") {
		return text
	}
	type edit struct {
		start, end int
		text       string
	}
	var edits []edit
	source := r.moved(note)
	for _, m := range WikiLinkRE.FindAllStringSubmatchIndex(text, -1) {
		start, end := m[4], m[5]
		if end > start && text[end-1] == '\\' && m[8] >= 0 {
			end-- // [[note\|alias]] in a table: keep the escape
		}
		if want := r.destination(note, text[start:end], false); want != "" {
			edits = append(edits, edit{start, end, r.after.wikiTarget(want, source)})
		}
	}
	for _, link := range FindMDLinks(text) {
		target, _, _ := strings.Cut(link.Target, "#")
		if strings.Contains(target, "://") {
			continue
		}
		if want := r.destination(note, target, true); want != "" {
			start := link.Start + strings.Index(text[link.Start:link.End], "](") + 2
			edits = append(edits, edit{start, start + len(target), r.markdownTarget(target, want, note)})
		}
	}
	if len(edits) == 0 {
		return text
	}
	sort.Slice(edits, func(i, j int) bool { return edits[i].start < edits[j].start })
	code := codeRanges(text)
	var b strings.Builder
	last := 0
	for _, e := range edits {
		for len(code) > 0 && code[0][1] <= e.start {
			code = code[1:]
		}
		if e.start < last || len(code) > 0 && code[0][0] <= e.start {
			continue
		}
		b.WriteString(text[last:e.start])
		b.WriteString(e.text)
		last = e.end
	}
	b.WriteString(text[last:])
	return b.String()
}

// markdownTarget is the target of a Markdown link in note (its path before
// the move) to want, in the style of the old target: from the vault's root
// when it was written like that, otherwise relative to the note.
func (r *relinker) markdownTarget(old, want, note string) string {
	source := r.moved(note)
	target := want
	if plain := unquote(old); !r.before.files[plain] && !r.before.files[plain+".md"] || path.Dir(note) == "." {
		if rel, err := filepath.Rel(filepath.FromSlash(path.Dir(source)), filepath.FromSlash(want)); err == nil {
			target = filepath.ToSlash(rel)
		}
	}
	ascii := strings.Contains(old, "%") && strings.IndexFunc(old, func(c rune) bool { return c >= 0x80 }) < 0
	if escaped := escapeTarget(target, ascii); r.after.ResolveLink(escaped, source) == want {
		return escaped
	}
	return escapeTarget(want, ascii)
}

// escapeTarget percent-encodes what cannot stand in a Markdown link target,
// and with ascii everything that is not ASCII.
func escapeTarget(target string, ascii bool) string {
	const hex = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(target); i++ {
		c := target[i]
		if c <= ' ' || c == 0x7f || strings.IndexByte(`%()<>"#?\`, c) >= 0 || ascii && c >= 0x80 {
			b.WriteByte('%')
			b.WriteByte(hex[c>>4])
			b.WriteByte(hex[c&15])
			continue
		}
		b.WriteByte(c)
	}
	return b.String()
}

var (
	fenceRE     = regexp.MustCompile("^[ \\t>]*(?:[-*+][ \\t]+|[0-9]+[.)][ \\t]+)*(`{3,}|~{3,})(.*)$")
	backticksRE = regexp.MustCompile("`+")
)

// codeRanges returns the byte ranges of fenced code blocks and code spans, in
// order. Obsidian shows what looks like a link in there as plain text.
func codeRanges(text string) [][2]int {
	var ranges [][2]int
	fence, fenceStart := "", 0
	paragraph := 0 // start of the current run of non-blank lines outside fences
	spans := func(end int) {
		ticks := backticksRE.FindAllStringIndex(text[paragraph:end], -1)
		for i := 0; i < len(ticks); i++ {
			for j := i + 1; j < len(ticks); j++ {
				if ticks[j][1]-ticks[j][0] == ticks[i][1]-ticks[i][0] {
					ranges = append(ranges, [2]int{paragraph + ticks[i][0], paragraph + ticks[j][1]})
					i = j
					break
				}
			}
		}
	}
	for pos := 0; pos < len(text); {
		end := len(text)
		if i := strings.IndexByte(text[pos:], '\n'); i >= 0 {
			end = pos + i + 1
		}
		line := strings.TrimRight(text[pos:end], "\r\n")
		m := fenceRE.FindStringSubmatch(line)
		switch {
		case fence != "":
			if m != nil && strings.HasPrefix(m[1], fence) && strings.TrimSpace(m[2]) == "" {
				ranges = append(ranges, [2]int{fenceStart, end})
				fence, paragraph = "", end
			}
		case m != nil && !(m[1][0] == '`' && strings.Contains(m[2], "`")):
			spans(pos)
			fence, fenceStart = m[1], pos
		case strings.TrimSpace(line) == "":
			spans(pos)
			paragraph = end
		}
		pos = end
	}
	if fence != "" {
		return append(ranges, [2]int{fenceStart, len(text)})
	}
	spans(len(text))
	return ranges
}
