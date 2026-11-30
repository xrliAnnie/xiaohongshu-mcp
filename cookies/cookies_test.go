package cookies

// T20：cookie 写临时文件、fsync、改名；中途失败时正式文件仍是上一份完整内容。

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestSaveCookiesIsAtomicAndPrivate(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cookies.json")
	if err := os.WriteFile(path, []byte("previous"), 0o644); err != nil {
		t.Fatal(err)
	}
	loader := NewLoadCookie(path)

	renameFile = func(string, string) error { return errors.New("interrupted before rename") }
	t.Cleanup(func() { renameFile = os.Rename })
	if err := loader.SaveCookies([]byte("half-written-new-session")); err == nil {
		t.Fatal("save reported success")
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "previous" {
		t.Fatalf("after the interrupted save: %q %v", data, err)
	}
	assertOnlyCookieFile(t, dir)

	renameFile = os.Rename
	if err := loader.SaveCookies([]byte("new-session")); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	info, statErr := os.Stat(path)
	if err != nil || statErr != nil || string(data) != "new-session" || info.Mode().Perm() != 0o600 {
		t.Fatalf("saved: %q %v %v %v", data, info.Mode().Perm(), err, statErr)
	}
	assertOnlyCookieFile(t, dir)
}

func assertOnlyCookieFile(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 || entries[0].Name() != "cookies.json" {
		t.Errorf("directory = %v %v", entries, err)
	}
}
