//go:build darwin || linux

package projectwatch

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/testwait"
)

// Where the system has a tree watcher, a file written under a watched folder
// reaches the room by name, with no timer in between.
func TestAWrittenFileReachesTheRoomByName(t *testing.T) {
	dir := t.TempDir()
	m := newManager(&fakeGit{})
	m.linger = time.Millisecond
	pub := m.pub.(*fakePub)
	if err := m.Watch("a", []string{dir}, false); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Stop("a") })

	file := filepath.Join(dir, "src", "app.ts")
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	// Written until heard: the watcher starts on its own goroutine.
	testwait.For(t, "fs.changed naming src/app.ts", func() bool {
		if err := os.WriteFile(file, []byte(time.Now().String()), 0o644); err != nil {
			t.Fatal(err)
		}
		for _, payload := range pub.filePushes() {
			var got FilesChanged
			if err := json.Unmarshal(payload, &got); err != nil {
				t.Fatal(err)
			}
			for _, c := range got.Changes {
				if got.Path == dir && c.File == "src/app.ts" {
					return true
				}
			}
		}
		return false
	})
}

// A push from a worktree moves only the repository's own refs. Both hold for a
// project that is a folder inside its repository.
func TestARefMoveReachesEveryCheckout(t *testing.T) {
	root := t.TempDir()
	tree, meta := filepath.Join(root, "tree"), filepath.Join(root, "main", ".git", "worktrees", "tree")
	remotes := filepath.Join(root, "main", ".git", "refs", "remotes", "origin")
	for _, dir := range []string{filepath.Join(tree, "app"), filepath.Join(root, "main", "app"), meta, remotes} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for file, text := range map[string]string{filepath.Join(tree, ".git"): "gitdir: " + meta, filepath.Join(meta, "commondir"): "../.."} {
		if err := os.WriteFile(file, []byte(text+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, project := range []string{tree, filepath.Join(tree, "app"), filepath.Join(root, "main", "app")} {
		heard := make(chan string, 64)
		stop, ok := watchTree(project, func(file string, _ bool) { heard <- file }, func() {})
		if !ok {
			t.Fatal("no tree watcher")
		}
		testwait.For(t, "the repository's refs, from "+project, func() bool {
			if err := os.WriteFile(filepath.Join(remotes, "main"), []byte(time.Now().String()), 0o644); err != nil {
				t.Fatal(err)
			}
			// The tree's own files, written just before, may be heard as well.
			for {
				select {
				case file := <-heard:
					if file == "" {
						return true
					}
				default:
					return false
				}
			}
		})
		stop()
	}
}
