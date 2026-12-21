/******************************************************************************
 * Copyright (c) 2025-2026 Tenebris Technologies Inc.                         *
 * Please see the LICENSE file for details                                    *
 ******************************************************************************/

package global

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestAtomicWrite_ConcurrentWriters: writers of the same file at the same
// time all succeed, and the file holds one whole write.
func TestAtomicWrite_ConcurrentWriters(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "result.json")
	var wg sync.WaitGroup
	var mu sync.Mutex
	var errs []error
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			content := []byte(strings.Repeat(fmt.Sprint(w), 64*1024))
			for i := 0; i < 50; i++ {
				if err := AtomicWrite(path, content, 0o755, 0o600); err != nil {
					mu.Lock()
					errs = append(errs, err)
					mu.Unlock()
				}
			}
		}(w)
	}
	wg.Wait()
	if len(errs) > 0 {
		t.Fatalf("%d write(s) failed, first: %v", len(errs), errs[0])
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) != 64*1024 || strings.Count(string(data), string(data[:1])) != len(data) {
		t.Error("file does not hold one whole write")
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Errorf("files left beside it: %d entries", len(entries))
	}
}

// TestAtomicWrite_RemovesStaleTemp: a temporary file left by a crash is
// removed by the next write of the same file once it is old; a fresh one
// (another writer's) is left alone.
func TestAtomicWrite_RemovesStaleTemp(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "result.json")
	stale := path + ".123.tmp"
	fresh := path + ".456.tmp"
	legacy := path + ".tmp"
	for _, p := range []string{stale, fresh, legacy} {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-time.Hour)
	_ = os.Chtimes(stale, old, old)
	_ = os.Chtimes(legacy, old, old)
	if err := AtomicWrite(path, []byte("ok"), 0o755, 0o600); err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]bool{stale: false, legacy: false, fresh: true} {
		if _, err := os.Stat(p); (err == nil) != want {
			t.Errorf("%s present = %t, want %t", filepath.Base(p), err == nil, want)
		}
	}
}
