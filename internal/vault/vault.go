// Package vault gives safe filesystem access to a Markdown note vault (an
// Obsidian-compatible folder). It is a behaviour-identical port of the Python
// backend's vault.py.
//
// Every path that reaches this package may come from a browser, an external
// program or an AI agent, so all of them go through Vault.Resolve, which keeps
// access inside the vault (symlinks included) and away from hidden entries
// such as .git, .obsidian and the app's own .webapp folder.
//
// Paths exchanged with callers are vault-relative, slash-separated strings
// ("Knowledge/RL/PPO.md"); absolute OS paths only appear where noted.
package vault

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"unicode/utf8"

	"marginalia/internal/vault/pystr"
)

// noteSuffixes are the extensions of Markdown notes.
var noteSuffixes = map[string]bool{".md": true, ".markdown": true}

// textSuffixes are the extensions the API may read and write as text.
var textSuffixes = map[string]bool{
	".md": true, ".markdown": true, ".txt": true, ".csv": true, ".json": true, ".yaml": true,
	".yml": true, ".toml": true, ".py": true, ".sh": true, ".tex": true, ".bib": true,
}

// IsNote reports whether p names a Markdown note (.md or .markdown, any case).
func IsNote(p string) bool { return noteSuffixes[pystr.Lower(Suffix(p))] }

// IsText reports whether p names a file the API treats as editable text.
func IsText(p string) bool { return textSuffixes[pystr.Lower(Suffix(p))] }

// ETag returns the version tag of a file's content: the first 20 hex digits
// of its SHA-256.
func ETag(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])[:20]
}

// Name is PurePosixPath(p).name: the last non-empty, non-"." component.
func Name(p string) string {
	parts := strings.Split(p, "/")
	for i := len(parts) - 1; i >= 0; i-- {
		if parts[i] != "" && parts[i] != "." {
			return parts[i]
		}
	}
	return ""
}

// Suffix is PurePosixPath(p).suffix: the final ".ext" of the name, or "" for
// names without one, dot-files and names ending in a dot.
func Suffix(p string) string {
	name := Name(p)
	i := strings.LastIndexByte(name, '.')
	if 0 < i && i < len(name)-1 {
		return name[i:]
	}
	return ""
}

// Stem is PurePosixPath(p).stem: the name without its Suffix.
func Stem(p string) string {
	name := Name(p)
	i := strings.LastIndexByte(name, '.')
	if 0 < i && i < len(name)-1 {
		return name[:i]
	}
	return name
}

// Vault is a note folder on disk. It is safe for concurrent use; there must
// be only one Vault per folder in a process, because its lock is what keeps
// two writers from overwriting each other.
type Vault struct {
	root string // absolute, symlinks resolved

	// mu is held for the whole of every change (check, write, rename), and
	// by a git sync while it rewrites the work tree.
	mu     sync.RWMutex
	keeper func(paths []string) error // see SetKeeper
	drafts map[string]string          // absolute path -> ETag of this app's last write to it
}

// New opens the vault rooted at dir. The directory does not need to exist yet
// (Python's Path.resolve was non-strict too); symlinks in dir are resolved so
// that containment checks compare real paths.
func New(dir string) (*Vault, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, errors.New("vault: no notes directory configured")
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("vault: %w", err)
	}
	return &Vault{root: realpath(abs), drafts: map[string]string{}}, nil
}

// SetKeeper makes fn responsible for keeping what a change is about to
// replace: it is called with the vault-relative paths of files (or a folder)
// that will be overwritten, moved or deleted, while the vault is locked, and
// stores their current content (in git, see gitrepo.Repo.Preserve). When fn
// fails the change is not made. Set it before the vault is shared.
func (v *Vault) SetKeeper(fn func(paths []string) error) { v.keeper = fn }

// Locker is the lock every change of the vault holds. Whoever rewrites notes
// without going through Vault (git sync) must hold it.
func (v *Vault) Locker() sync.Locker { return &v.mu }

// keep hands files that are about to be replaced to the keeper.
func (v *Vault) keep(paths ...string) error {
	if v.keeper == nil || len(paths) == 0 {
		return nil
	}
	if err := v.keeper(paths); err != nil {
		return fmt.Errorf("没有修改：当前版本存入 git 历史时失败（%w）", err)
	}
	return nil
}

// Root returns the absolute, symlink-free path of the vault folder.
func (v *Vault) Root() string { return v.root }

// Clean normalises a client-supplied relative path, rejecting anything unsafe:
// backslashes become slashes, surrounding whitespace and slashes are trimmed,
// and empty, ".", ".." or dot-prefixed components, NUL bytes and paths longer
// than 1024 characters are refused with Invalid("invalid path").
func (v *Vault) Clean(rel string) (string, error) {
	rel = strings.ReplaceAll(rel, `\`, "/")
	rel = strings.Trim(pystr.Strip(rel), "/")
	if rel == "" || strings.ContainsRune(rel, 0) || utf8.RuneCountInString(rel) > 1024 {
		return "", Invalid("invalid path")
	}
	for _, part := range strings.Split(rel, "/") {
		if !validComponent(part) {
			return "", Invalid("invalid path")
		}
	}
	return rel, nil
}

// validComponent rejects path components that are unsafe on the host OS.
// Windows aliases components ending in a space or dot, so a component such
// as ".. " can become a parent traversal even though it is not literally
// "..". Colons introduce alternate data streams and drive-relative paths.
func validComponent(part string) bool {
	if part == "" || part == "." || part == ".." || strings.HasPrefix(part, ".") {
		return false
	}
	return runtime.GOOS != "windows" || !unsafeWindowsComponent(part)
}

func unsafeWindowsComponent(part string) bool {
	if strings.ContainsRune(part, ':') || strings.HasSuffix(part, " ") || strings.HasSuffix(part, ".") {
		return true
	}
	base := part
	if i := strings.IndexByte(base, '.'); i >= 0 {
		base = base[:i]
	}
	base = strings.ToUpper(strings.TrimRight(base, " "))
	switch base {
	case "CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$":
		return true
	}
	if len([]rune(base)) == 4 && (strings.HasPrefix(base, "COM") || strings.HasPrefix(base, "LPT")) {
		switch []rune(base)[3] {
		case '1', '2', '3', '4', '5', '6', '7', '8', '9', '¹', '²', '³':
			return true
		}
	}
	return false
}

// Resolve cleans rel and returns the absolute path it designates, following
// symlinks. Paths that end up outside the vault are refused with
// Invalid("path escapes the vault"), and paths that a symlink leads into a
// hidden entry (Inbox/g -> ../.git) with Invalid("invalid path"), exactly as
// if the hidden path had been named directly. The target does not need to
// exist.
func (v *Vault) Resolve(rel string) (string, error) {
	cleaned, err := v.Clean(rel)
	if err != nil {
		return "", err
	}
	return v.confine(realpath(filepath.Join(v.root, filepath.FromSlash(cleaned))))
}

// resolveExact resolves a path exactly as Files lists it: unlike Resolve it
// does not trim whitespace or rewrite backslashes (both are legal in file
// names), but it still refuses absolute paths, ".", "..", empty and hidden
// components, NUL bytes and anything that resolves outside the vault.
func (v *Vault) resolveExact(rel string) (string, error) {
	if rel == "" || strings.ContainsRune(rel, 0) {
		return "", Invalid("invalid path")
	}
	for _, part := range strings.Split(rel, "/") {
		if !validComponent(part) {
			return "", Invalid("invalid path")
		}
	}
	return v.confine(realpath(filepath.Join(v.root, filepath.FromSlash(rel))))
}

// confine checks a symlink-resolved target: it must lie inside the vault and
// must not be, or be inside, a hidden entry. Checking the client's path text
// alone is not enough, because a symlink planted in the vault (for example
// one pulled in through git sync) can lead into .git, whose config and hooks
// git executes.
func (v *Vault) confine(target string) (string, error) {
	if !v.contains(target) {
		return "", Invalid("path escapes the vault")
	}
	if v.hiddenBelow(target) {
		return "", Invalid("invalid path")
	}
	return target, nil
}

// hiddenBelow reports whether abs, a path inside the vault, has a
// dot-prefixed component relative to the vault root.
func (v *Vault) hiddenBelow(abs string) bool {
	rel, err := filepath.Rel(v.root, abs)
	if err != nil || rel == "." {
		return false
	}
	for _, part := range strings.Split(filepath.ToSlash(rel), "/") {
		if hidden(part) {
			return true
		}
	}
	return false
}

// contains reports whether abs is the vault root or inside it.
func (v *Vault) contains(abs string) bool {
	if abs == v.root {
		return true
	}
	prefix := v.root
	if !strings.HasSuffix(prefix, string(filepath.Separator)) {
		prefix += string(filepath.Separator)
	}
	return strings.HasPrefix(abs, prefix)
}

// Rel converts an absolute path inside the vault back to its vault-relative,
// slash-separated form (symlinks resolved). The root itself is ".".
func (v *Vault) Rel(abs string) (string, error) {
	resolved := realpath(abs)
	if !v.contains(resolved) {
		return "", Invalid("path escapes the vault")
	}
	rel, err := filepath.Rel(v.root, resolved)
	if err != nil {
		return "", err
	}
	return filepath.ToSlash(rel), nil
}

// mustRel is Rel for paths already known to be inside the vault.
func (v *Vault) mustRel(abs string) string {
	rel, err := v.Rel(abs)
	if err != nil {
		return filepath.ToSlash(strings.TrimPrefix(abs, v.root+string(filepath.Separator)))
	}
	return rel
}

// realpath is Python's os.path.realpath(path, strict=False) for an absolute
// path: symlinks are resolved component by component, missing components are
// appended unchanged, and a symlink loop stops resolution at the loop.
func realpath(p string) string {
	resolved, _ := joinRealpath(string(filepath.Separator), p, map[string]*string{})
	return resolved
}

func joinRealpath(base, rest string, seen map[string]*string) (string, bool) {
	sep := string(filepath.Separator)
	if filepath.IsAbs(rest) {
		base = sep
		rest = strings.TrimLeft(rest, sep)
	}
	for rest != "" {
		var name string
		name, rest, _ = strings.Cut(rest, sep)
		switch name {
		case "", ".":
			continue
		case "..":
			if base != sep {
				base = filepath.Dir(base)
			}
			continue
		}
		next := filepath.Join(base, name)
		info, err := os.Lstat(next)
		if err != nil || info.Mode()&os.ModeSymlink == 0 {
			base = next
			continue
		}
		if done, ok := seen[next]; ok {
			if done != nil {
				base = *done
				continue
			}
			// A symlink loop: return what was resolved plus the rest verbatim.
			return filepath.Join(next, rest), false
		}
		seen[next] = nil
		target, err := os.Readlink(next)
		if err != nil {
			base = next
			continue
		}
		var ok bool
		base, ok = joinRealpath(base, target, seen)
		if !ok {
			return filepath.Join(base, rest), false
		}
		resolved := base
		seen[next] = &resolved
	}
	return base, true
}

// Open opens a vault file through an os.Root, so the final open cannot escape
// the vault through a symlink or a platform-specific path alias.
func (v *Vault) Open(rel string) (*os.File, error) {
	target, err := v.Resolve(rel)
	if err != nil {
		return nil, err
	}
	root, name, err := v.openTarget(target)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return root.Open(name)
}

// openTarget opens the vault root and returns target's root-relative name.
// The caller must close root. All filesystem operations on untrusted paths
// use this handle rather than reopening an absolute path after validation.
func (v *Vault) openTarget(target string) (*os.Root, string, error) {
	rel, err := filepath.Rel(v.root, target)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil, "", Invalid("path escapes the vault")
	}
	root, err := os.OpenRoot(v.root)
	if err != nil {
		return nil, "", err
	}
	return root, filepath.ToSlash(rel), nil
}

func (v *Vault) readFile(target string) ([]byte, error) {
	root, name, err := v.openTarget(target)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return root.ReadFile(name)
}

func (v *Vault) readDir(target string) ([]os.DirEntry, error) {
	root, name, err := v.openTarget(target)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return fs.ReadDir(root.FS(), name)
}

func (v *Vault) stat(target string) (os.FileInfo, error) {
	root, name, err := v.openTarget(target)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return root.Stat(name)
}

func (v *Vault) mkdirAll(target string, mode os.FileMode) error {
	if err := os.MkdirAll(v.root, 0o777); err != nil {
		return err
	}
	root, name, err := v.openTarget(target)
	if err != nil {
		return err
	}
	defer root.Close()
	return root.MkdirAll(name, mode)
}

func (v *Vault) remove(target string) error {
	root, name, err := v.openTarget(target)
	if err != nil {
		return err
	}
	defer root.Close()
	return root.Remove(name)
}

func (v *Vault) rename(source, destination string) error {
	root, src, err := v.openTarget(source)
	if err != nil {
		return err
	}
	defer root.Close()
	dst, err := filepath.Rel(v.root, destination)
	if err != nil || dst == ".." || strings.HasPrefix(dst, ".."+string(filepath.Separator)) {
		return Invalid("path escapes the vault")
	}
	dst = filepath.ToSlash(dst)
	from, err := root.Stat(src)
	if err != nil {
		return err
	}
	if to, err := root.Stat(dst); err == nil && os.SameFile(from, to) {
		return root.Rename(src, dst) // only the case of the name changes
	}
	if from.IsDir() {
		return root.Rename(src, dst) // never replaces a folder that holds anything
	}
	return renameNew(root, src, dst)
}

// errChanged is returned by atomicWrite when another program changed the
// file while it was being written.
var errChanged = errors.New("the file changed while it was being written")

// atomicWrite replaces path with data without ever exposing a partial file:
// the bytes go to a hidden temporary file in the same directory, are fsynced,
// get the previous file's permissions (0644 for new files) and are renamed
// into place. Missing parent directories are created.
//
// prev is the content the caller decided to replace, nil for a file that must
// not exist yet. It is compared again right before the rename, because the
// lock does not stop other programs (Obsidian) from saving in the meantime:
// a mismatch leaves the file alone and returns errChanged.
func (v *Vault) atomicWrite(target string, data, prev []byte) error {
	if err := os.MkdirAll(v.root, 0o777); err != nil {
		return err
	}
	root, name, err := v.openTarget(target)
	if err != nil {
		return err
	}
	defer root.Close()
	dir := filepath.ToSlash(filepath.Dir(name))
	if err := root.MkdirAll(dir, 0o777); err != nil {
		return err
	}
	mode := os.FileMode(0o644)
	if info, err := root.Stat(name); err == nil {
		mode = info.Mode().Perm()
	}
	tmp, tmpName, err := createTempInRoot(root, dir)
	if err != nil {
		return err
	}
	placed := false
	defer func() {
		if !placed {
			_ = tmp.Close() // fails harmlessly when already closed
			_ = root.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := root.Chmod(tmpName, mode); err != nil {
		return err
	}
	if prev == nil {
		err = renameNew(root, tmpName, name)
	} else {
		current, readErr := root.ReadFile(name)
		if readErr != nil || !bytes.Equal(current, prev) {
			return errChanged
		}
		err = root.Rename(tmpName, name)
	}
	placed = err == nil
	return err
}

// renameNew renames the file from to to, which must not exist (errChanged
// otherwise). A plain rename would silently replace a file created since the
// caller looked, so the name is first claimed with an empty file.
func renameNew(root *os.Root, from, to string) error {
	claim, err := root.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return errChanged
	}
	if err != nil {
		return err
	}
	_ = claim.Close()
	if err := root.Rename(from, to); err != nil {
		_ = root.Remove(to)
		return err
	}
	return nil
}

func createTempInRoot(root *os.Root, dir string) (*os.File, string, error) {
	for range 100 {
		var token [16]byte
		if _, err := rand.Read(token[:]); err != nil {
			return nil, "", err
		}
		name := dir + "/." + hex.EncodeToString(token[:]) + ".tmp"
		f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		return f, name, err
	}
	return nil, "", errors.New("vault: cannot allocate a temporary file")
}

// isFile reports whether p exists and is a regular file (following symlinks).
func (v *Vault) isFile(p string) bool {
	info, err := v.stat(p)
	return err == nil && info.Mode().IsRegular()
}

// exists reports whether p exists (following symlinks).
func (v *Vault) exists(p string) bool {
	_, err := v.stat(p)
	return err == nil
}
