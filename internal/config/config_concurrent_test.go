//go:build unix

package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// TestSaveConcurrentWritesLeaveOneWholeFile: simultaneous saves must each
// publish one complete file through a rename, so a reader never sees a mix of
// two configs.
//
// POSIX only: on Windows the OS refuses to rename over a target another
// goroutine is reading, a limit atomicio documents and does not retry. That
// limit predates this change, so the concurrency guarantee is not claimed
// there.
func TestSaveConcurrentWritesLeaveOneWholeFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	t.Setenv(PathEnv, path)

	const writers = 8
	start := make(chan struct{})
	errs := make(chan error, writers)
	var wg sync.WaitGroup
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			if err := Save(Config{Agent: fmt.Sprintf("agent-%d", i)}); err != nil {
				errs <- err
				return
			}
			errs <- nil
		}(i)
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("Save: %v", err)
		}
	}

	got, err := LoadFile()
	if err != nil {
		t.Fatalf("LoadFile after concurrent saves: %v", err)
	}
	if !strings.HasPrefix(got.Agent, "agent-") {
		t.Fatalf("config agent = %q, want one of the saved agents", got.Agent)
	}

	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".config.json.tmp.") {
			t.Errorf("left temp file %q behind", e.Name())
		}
	}
}
