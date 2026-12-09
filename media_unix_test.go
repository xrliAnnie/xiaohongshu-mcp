//go:build !windows

package main

// T11：交接目录里的本地媒体。

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func stageOne(t *testing.T, store mediaStager, path string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	staged, err := store.stage(ctx, newRequestID(), []string{path}, false)
	if err != nil {
		return "", err
	}
	t.Cleanup(staged.remove)
	data, err := os.ReadFile(staged.paths[0])
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	if len(staged.files) != 1 || staged.files[0].SHA256 != hex.EncodeToString(sum[:]) || staged.files[0].Bytes != int64(len(data)) {
		t.Errorf("staged files = %+v", staged.files)
	}
	return string(data), nil
}

func TestMediaStoreOnlyTakesRegularFilesDirectlyInTheInbox(t *testing.T) {
	root := t.TempDir()
	inbox := filepath.Join(root, "inbox")
	elsewhere := filepath.Join(root, "elsewhere")
	for _, dir := range []string{inbox, elsewhere, filepath.Join(inbox, "sub"), filepath.Join(inbox, "dir")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write := func(path, content string) {
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(inbox, "ok.jpg"), "inbox-bytes")
	write(filepath.Join(inbox, "sub", "deep.jpg"), "deep")
	write(filepath.Join(elsewhere, "secret"), "service-secret")
	if err := os.Symlink(filepath.Join(elsewhere, "secret"), filepath.Join(inbox, "link.jpg")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, filepath.Join(inbox, "linkdir")); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(inbox, "fifo"), 0o644); err != nil {
		t.Fatal(err)
	}
	store := newMediaStore(inbox, filepath.Join(root, "media"))

	if got, err := stageOne(t, store, filepath.Join(inbox, "ok.jpg")); err != nil || got != "inbox-bytes" {
		t.Fatalf("inbox file: %q %v", got, err)
	}
	for _, path := range []string{
		filepath.Join(elsewhere, "secret"), filepath.Join(inbox, "sub", "deep.jpg"), filepath.Join(inbox, "link.jpg"),
		filepath.Join(inbox, "linkdir"), filepath.Join(inbox, "dir"), filepath.Join(inbox, "fifo"),
		filepath.Join(inbox, "..", "elsewhere", "secret"), inbox, "ok.jpg", filepath.Join(inbox, "missing.jpg"), "",
	} {
		started := time.Now()
		if got, err := stageOne(t, store, path); err == nil {
			t.Errorf("%q accepted with content %q", path, got)
		}
		if time.Since(started) > 3*time.Second {
			t.Errorf("%q blocked", path)
		}
	}
	if entries, err := os.ReadDir(filepath.Join(root, "media")); err != nil || len(entries) != 1 {
		t.Errorf("failed stagings left copies: %v %v", entries, err)
	}

	// 启动后把 inbox 改名、换成指向别处的链接：读的仍是原来的目录。
	if err := os.Rename(inbox, inbox+"-moved"); err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(elsewhere, "ok.jpg"), "swapped")
	if err := os.Symlink(elsewhere, inbox); err != nil {
		t.Fatal(err)
	}
	if got, err := stageOne(t, store, filepath.Join(inbox, "ok.jpg")); err != nil || got != "inbox-bytes" {
		t.Errorf("after swapping the inbox: %q %v", got, err)
	}
}

func TestMediaStoreWithoutInboxPassesLocalPathsThrough(t *testing.T) {
	store := newMediaStore("", filepath.Join(t.TempDir(), "media"))
	staged, err := store.stage(context.Background(), "0123abcd", []string{"/somewhere/a.jpg", "https://example.invalid/b.jpg"}, false)
	if err != nil || strings.Join(staged.paths, ",") != "/somewhere/a.jpg,https://example.invalid/b.jpg" || len(staged.files) != 0 {
		t.Errorf("passthrough = %+v %v", staged, err)
	}
	if _, err := store.stage(context.Background(), "0123abcd", []string{"/somewhere/a.jpg"}, true); err == nil {
		t.Error("inbox-only staging accepted a local path without an inbox")
	}
}

func TestMediaStoreStopsWhenTheRequestIsCancelled(t *testing.T) {
	root := t.TempDir()
	inbox := filepath.Join(root, "inbox")
	if err := os.Mkdir(inbox, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(inbox, "a.mp4"), bytes.Repeat([]byte("v"), 3<<20), 0o644); err != nil {
		t.Fatal(err)
	}
	store := newMediaStore(inbox, filepath.Join(root, "media"))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := store.stage(ctx, "0123abcd", []string{filepath.Join(inbox, "a.mp4")}, false); err == nil {
		t.Fatal("staged under a cancelled request")
	}
	if entries, err := os.ReadDir(filepath.Join(root, "media")); err != nil || len(entries) != 0 {
		t.Errorf("copies left: %v %v", entries, err)
	}
}

// 启动时只清自己留下的请求目录。
func TestMediaStoreClearsLeftoverCopies(t *testing.T) {
	root := filepath.Join(t.TempDir(), "media")
	for _, name := range []string{"deadbeef", "0123abcd", "keep-me"} {
		if err := os.MkdirAll(filepath.Join(root, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	newMediaStore("", root).removeLeftovers()
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != 1 || entries[0].Name() != "keep-me" {
		t.Errorf("entries = %v %v", entries, err)
	}
}
