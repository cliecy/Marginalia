package vault

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestUnsafeWindowsComponents(t *testing.T) {
	for _, name := range []string{
		".. ", "..", "folder.", "folder ", "file.md:stream", "C:",
		"NUL", "nul.txt", "CON", "PRN", "AUX", "COM1", "com9.txt", "LPT1", "lpt³",
	} {
		if !unsafeWindowsComponent(name) {
			t.Errorf("unsafeWindowsComponent(%q) = false", name)
		}
	}
	for _, name := range []string{"notes", "note.md", "COM10", "LPT0", "a.b", " spaced .md"} {
		if unsafeWindowsComponent(name) {
			t.Errorf("unsafeWindowsComponent(%q) = true", name)
		}
	}
}

func TestResolveRejectsWindowsAliases(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows path aliases only apply on Windows")
	}
	root := t.TempDir()
	v, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(filepath.Dir(root), "outside.md")
	if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{".. /outside.md", "sub/.. /outside.md", "NUL", "note.md:stream"} {
		if _, err := v.Resolve(name); !errors.Is(err, ErrInvalid) {
			t.Errorf("Resolve(%q) error = %v, want invalid", name, err)
		}
	}
	if _, err := v.ReadNote(".. /outside.md"); !errors.Is(err, ErrInvalid) {
		t.Errorf("ReadNote escaped the vault: %v", err)
	}
}
