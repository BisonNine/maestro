/******************************************************************************
 * Copyright (c) 2025-2026 Tenebris Technologies Inc.                         *
 * Please see the LICENSE file for details                                    *
 ******************************************************************************/

package runlock

import (
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
)

// TestHeld_ProbesDoNotDisturbEachOther: checks of a free lock running at the
// same time all see it free, and a taken lock is seen as held.
func TestHeld_ProbesDoNotDisturbEachOther(t *testing.T) {
	path := filepath.Join(t.TempDir(), "run.lock")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var wrong atomic.Int64
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 2000; i++ {
				held, err := Held(path)
				if err != nil || held {
					wrong.Add(1)
				}
			}
		}()
	}
	wg.Wait()
	if n := wrong.Load(); n != 0 {
		t.Errorf("%d check(s) saw a free lock as held", n)
	}

	lock, err := Take(path, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Unlock() }()
	if held, err := Held(path); err != nil || !held {
		t.Errorf("Held on a taken lock = %t, %v; want true", held, err)
	}
}
