/******************************************************************************
 * Copyright (c) 2025-2026 Tenebris Technologies Inc.                         *
 * Please see the LICENSE file for details                                    *
 ******************************************************************************/

package llm

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.bison9.com/maestro/config"
	"go.bison9.com/maestro/global"
	"go.bison9.com/maestro/logging"
)

// TestDispatch_CallerCancel: cancelling the caller's context kills a command
// model's process at once and returns the cancellation, not an exit code
// (task_stop with force relies on it).
func TestDispatch_CallerCancel(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	data := []byte(`{
		"version": 1,
		"base_dir": "` + dir + `",
		"default_llm": "slow",
		"llms": [{"id": "slow", "type": "command", "command": "/bin/sleep", "args": ["30"], "stdin": true, "description": "Sleeps", "enabled": true, "timeout": 120}]
	}`)
	if err := os.WriteFile(cfgPath, data, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.New(config.WithConfigPath(cfgPath))
	if err := cfg.Load(); err != nil {
		t.Fatalf("load config: %v", err)
	}
	logger, err := logging.New(filepath.Join(dir, "test.log"), global.DefaultDirMode, global.DefaultFileMode)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = logger.Close() }()
	svc := NewService(cfg, logger, nil)

	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(200*time.Millisecond, cancel)
	start := time.Now()
	res, err := svc.Dispatch(ctx, &DispatchRequest{LLMID: "slow", Prompt: "hello"})
	if !errors.Is(err, context.Canceled) || res != nil {
		t.Fatalf("Dispatch = %+v, %v; want context.Canceled", res, err)
	}
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Errorf("Dispatch returned after %v, want at once", elapsed)
	}
}
