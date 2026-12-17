package pluginconfig

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

func TestInitConcurrentWriters(t *testing.T) {
	path := filepath.Join(t.TempDir(), "new", "config.yaml")
	type result struct {
		content string
		err     error
	}
	const writers = 8
	results := make(chan result, writers)
	start := make(chan struct{})
	for i := range writers {
		go func() {
			content := fmt.Sprintf("# writer %d\n", i)
			<-start
			_, err := Init(path, []byte(content))
			results <- result{content, err}
		}()
	}
	close(start)
	var winner string
	for range writers {
		r := <-results
		if r.err == nil {
			if winner != "" {
				t.Error("multiple writers created the same file")
			}
			winner = r.content
		} else if !errors.Is(r.err, fs.ErrExist) {
			t.Errorf("unexpected create error: %v", r.err)
		}
	}
	got, err := os.ReadFile(path)
	if err != nil || winner == "" || string(got) != winner {
		t.Fatalf("got %q, want winning content %q: %v", got, winner, err)
	}
}

func TestInitPreservesDanglingSymlink(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	target := filepath.Join(dir, "original.yaml")
	if err := os.Symlink(target, path); err != nil {
		t.Skipf("test filesystem cannot create a symlink: %v", err)
	}
	if _, err := Init(path, []byte("views: {}")); err == nil {
		t.Fatal("created a config at an existing symlink")
	}
	if got, err := os.Readlink(path); err != nil || got != target {
		t.Fatalf("symlink target = %q, want %q: %v", got, target, err)
	}
	if _, err := os.Stat(target); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("unexpected target: %v", err)
	}
}
