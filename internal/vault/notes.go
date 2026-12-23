package vault

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io/fs"
	"log/slog"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"

	"marginalia/internal/vault/pystr"
)

// Note is a text file as returned by ReadNote and GET /api/note.
type Note struct {
	Path    string  `json:"path"`    // vault-relative path (symlinks resolved)
	Content string  `json:"content"` // UTF-8 text; invalid bytes become U+FFFD, line endings untouched
	ETag    string  `json:"etag"`    // see ETag
	Mtime   float64 `json:"mtime"`   // seconds since the Unix epoch
}

// WriteResult describes a saved note ({path, etag, mtime}) or a created
// folder ({path} only).
type WriteResult struct {
	Path  string  `json:"path"`
	ETag  string  `json:"etag,omitempty"`
	Mtime float64 `json:"mtime,omitempty"`
}

// ReadBytes returns the absolute path and raw content of a vault file.
// Missing files and folders yield NotFound("file not found").
func (v *Vault) ReadBytes(rel string) (string, []byte, error) {
	p, err := v.Resolve(rel)
	if err != nil {
		return "", nil, err
	}
	if !v.isFile(p) {
		return "", nil, NotFound("file not found")
	}
	v.mu.RLock() // a git sync may be rewriting the file
	data, err := v.readFile(p)
	v.mu.RUnlock()
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil, NotFound("file not found")
	}
	if err != nil {
		return "", nil, err
	}
	return p, data, nil
}

// ReadNote reads a text file (see IsText); other files are refused with
// Invalid("not a text file").
func (v *Vault) ReadNote(rel string) (*Note, error) {
	p, data, err := v.ReadBytes(rel)
	if err != nil {
		return nil, err
	}
	if !IsText(filepath.Base(p)) {
		return nil, Invalid("not a text file")
	}
	info, err := v.stat(p)
	if err != nil {
		return nil, err
	}
	return &Note{Path: v.mustRel(p), Content: pystr.Decode(data), ETag: ETag(data), Mtime: mtimeOf(info)}, nil
}

// ReadText reads a vault file the way the Python backend's iteration code
// did (Path.read_text): invalid UTF-8 becomes U+FFFD and "\r\n"/"\r" become
// "\n". rel must be an exact path as returned by Files or Index (no
// normalisation is applied, so names with surrounding spaces work); it is
// still validated and confined to the vault. Use ReadNote for paths that come
// from clients.
func (v *Vault) ReadText(rel string) (string, error) {
	p, err := v.resolveExact(rel)
	if err != nil {
		return "", err
	}
	if !v.isFile(p) {
		return "", NotFound("file not found")
	}
	data, err := v.readFile(p)
	if err != nil {
		return "", err
	}
	return pystr.ReadText(data), nil
}

// WriteNote saves content to a text file atomically. What it replaces is
// kept in the history first (see SetKeeper).
//
// baseETag implements optimistic locking: nil overwrites unconditionally; a
// value must equal the file's current ETag, otherwise the write fails with
// Conflict("the note changed on disk since it was opened"). A non-empty
// baseETag for a file that no longer exists fails with Conflict("the note was
// deleted or moved since it was opened"); an empty one creates the file.
//
// Text that is not UTF-8 reaches clients with U+FFFD in place of the bytes
// they cannot see. Writing that back would destroy the original, so it is
// refused with Invalid.
func (v *Vault) WriteNote(rel, content string, baseETag *string) (*WriteResult, error) {
	return v.write(rel, content, baseETag, false)
}

// SaveDraft is WriteNote for an editor that saves every few seconds. A
// version this app wrote itself is replaced without keeping it, unless the
// write is unconditional; anything else (an edit made in Obsidian) is kept.
// The user's text matters most here: when keeping fails, it is saved anyway.
func (v *Vault) SaveDraft(rel, content string, baseETag *string) (*WriteResult, error) {
	return v.write(rel, content, baseETag, true)
}

func (v *Vault) write(rel, content string, baseETag *string, draft bool) (*WriteResult, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	for attempt := 1; ; attempt++ {
		result, err := v.writeOnce(rel, content, baseETag, draft)
		if !errors.Is(err, errChanged) {
			return result, err
		}
		if baseETag != nil || attempt == 3 {
			return nil, Conflict("the note changed on disk since it was opened")
		}
	}
}

func (v *Vault) writeOnce(rel, content string, baseETag *string, draft bool) (*WriteResult, error) {
	p, err := v.Resolve(rel)
	if err != nil {
		return nil, err
	}
	if !IsText(filepath.Base(p)) {
		return nil, Invalid("only text files can be edited")
	}
	data := []byte(content)
	var current []byte // nil while the file does not exist
	if v.exists(p) {
		if !v.isFile(p) {
			return nil, Invalid("not a file")
		}
		if current, err = v.readFile(p); err != nil {
			return nil, err
		}
		if current == nil {
			current = []byte{}
		}
		etag := ETag(current)
		if baseETag != nil && *baseETag != etag {
			return nil, Conflict("the note changed on disk since it was opened")
		}
		if !utf8.Valid(current) && strings.ContainsRune(content, utf8.RuneError) && utf8.ValidString(content) {
			return nil, Invalid("这个文件不是 UTF-8 编码，保存会损坏原文；请先用其他编辑器把它转成 UTF-8")
		}
		if !bytes.Equal(current, data) && !(draft && baseETag != nil && v.drafts[p] == etag) {
			if err := v.keep(v.mustRel(p)); err != nil {
				if !draft {
					return nil, err
				}
				slog.Error("saving over a version that could not be kept", "err", err)
			}
		}
	} else if baseETag != nil && *baseETag != "" {
		return nil, Conflict("the note was deleted or moved since it was opened")
	}
	if current == nil || !bytes.Equal(current, data) {
		if err := v.atomicWrite(p, data, current); err != nil {
			return nil, err
		}
	}
	info, err := v.stat(p)
	if err != nil {
		return nil, err
	}
	v.drafts[p] = ETag(data)
	return &WriteResult{Path: v.mustRel(p), ETag: ETag(data), Mtime: mtimeOf(info)}, nil
}

// Create makes a new note (with content) or, with folder, a new folder
// (including missing parents). Existing paths fail with Conflict("a file or
// folder with that name already exists"); notes must have a text extension
// (Invalid("new notes must end in .md")).
func (v *Vault) Create(rel, content string, folder bool) (*WriteResult, error) {
	p, err := v.Resolve(rel)
	if err != nil {
		return nil, err
	}
	if v.exists(p) {
		return nil, Conflict("a file or folder with that name already exists")
	}
	if folder {
		if err := v.mkdirAll(p, 0o777); err != nil {
			return nil, err
		}
		return &WriteResult{Path: v.mustRel(p)}, nil
	}
	if !IsText(filepath.Base(p)) {
		return nil, Invalid("new notes must end in .md")
	}
	mustBeNew := ""
	result, err := v.WriteNote(rel, content, &mustBeNew)
	if errors.Is(err, ErrConflict) {
		return nil, Conflict("a file or folder with that name already exists")
	}
	return result, err
}

// finderJunk lists metadata files macOS Finder drops into folders. They are
// hidden from the tree, so a folder holding only these counts as empty.
var finderJunk = map[string]bool{".DS_Store": true}

// Delete removes a file or an empty folder. Folders that still contain
// anything are refused with Invalid("only empty folders can be deleted");
// missing paths yield NotFound("file not found") and the root itself
// Invalid("cannot delete the vault root"). The file's current content is kept
// in the history first (see SetKeeper).
//
// Deliberate difference from the Python backend: a folder whose only content
// is Finder's .DS_Store counts as empty, because the app never shows it.
func (v *Vault) Delete(rel string) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	p, err := v.Resolve(rel)
	if err != nil {
		return err
	}
	if p == v.root {
		return Invalid("cannot delete the vault root")
	}
	info, err := v.stat(p)
	switch {
	case err == nil && info.IsDir():
		entries, err := v.readDir(p)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if !finderJunk[entry.Name()] {
				return Invalid("only empty folders can be deleted")
			}
		}
		for _, entry := range entries {
			if err := v.remove(filepath.Join(p, entry.Name())); err != nil {
				return err
			}
		}
		return v.remove(p)
	case err == nil && info.Mode().IsRegular():
		if err := v.keep(v.mustRel(p)); err != nil {
			return err
		}
		delete(v.drafts, p)
		return v.remove(p)
	default:
		return NotFound("file not found")
	}
}

var (
	uploadStemUnsafe   = regexp.MustCompile(`[\x00-\x1f/\\:*?"<>|]`)
	uploadSuffixUnsafe = regexp.MustCompile(`[^A-Za-z0-9.]`)
)

// Upload stores data under folder (created if needed) using a sanitised form
// of the client's filename, appending "-<6 hex>" to the stem until the name is
// free. It returns the new file's vault-relative path.
func (v *Vault) Upload(folder, filename string, data []byte) (string, error) {
	base := Name(strings.ReplaceAll(filename, `\`, "/"))
	stem, suffix := splitExt(base)
	stem = uploadStemUnsafe.ReplaceAllString(stem, "_")
	stem = strings.Trim(stem, " .")
	if stem == "" {
		stem = "file"
	}
	suffix = uploadSuffixUnsafe.ReplaceAllString(suffix, "")
	if len(suffix) > 12 {
		suffix = suffix[:12] // ASCII only after the replacement above
	}
	suffix = strings.ToLower(suffix)
	v.mu.Lock()
	defer v.mu.Unlock()
	dir, err := v.Resolve(folder)
	if err != nil {
		return "", err
	}
	if err := v.mkdirAll(dir, 0o777); err != nil {
		return "", err
	}
	candidate := filepath.Join(dir, stem+suffix)
	for {
		if !v.exists(candidate) {
			err := v.atomicWrite(candidate, data, nil)
			if err == nil {
				return v.mustRel(candidate), nil
			}
			if !errors.Is(err, errChanged) {
				return "", err
			}
		}
		token := make([]byte, 3)
		if _, err := rand.Read(token); err != nil {
			return "", err
		}
		candidate = filepath.Join(dir, stem+"-"+hex.EncodeToString(token)+suffix)
	}
}

// splitExt is posixpath.splitext for a bare file name: the extension starts
// at the last dot unless every character before it is a dot.
func splitExt(name string) (string, string) {
	dot := strings.LastIndexByte(name, '.')
	if dot <= 0 {
		return name, ""
	}
	if strings.Trim(name[:dot], ".") == "" {
		return name, ""
	}
	return name[:dot], name[dot:]
}
