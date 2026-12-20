/******************************************************************************
 * Copyright (c) 2025-2026 Tenebris Technologies Inc.                         *
 * Please see the LICENSE file for details                                    *
 ******************************************************************************/

package server

import (
	"encoding/json"
	"io"
	"reflect"
	"testing"

	"go.bison9.com/agent/toolspec"
	"go.bison9.com/maestro/config"
	"go.bison9.com/maestro/logging"
	"go.bison9.com/maestro/pkg/maestro"
)

// TestPublishedSchemas: for every tool, the stand-alone server publishes the
// tool definition's own schema, as an embedding host does, enums and array
// items included.
func TestPublishedSchemas(t *testing.T) {
	cfg := config.New(config.WithBaseDir(t.TempDir()), config.WithEmbeddedFS(maestro.EmbeddedReference))
	if err := cfg.Prepare(); err != nil {
		t.Fatal(err)
	}
	logger := logging.NewWithWriter(io.Discard)
	srv, err := New(cfg, logger)
	if err != nil {
		t.Fatal(err)
	}
	defs := (&maestro.Provider{}).RegisterTools(toolspec.Deps{Cfg: cfg, Host: maestro.HostDeps{Logger: logger}})
	published := srv.mcpServer.ListTools()
	if len(published) != len(defs) {
		t.Errorf("published %d tools, defined %d", len(published), len(defs))
	}
	sawEnum, sawItems := false, false
	for _, def := range defs {
		st, ok := published[def.Name]
		if !ok {
			t.Errorf("%s is not published", def.Name)
			continue
		}
		data, err := json.Marshal(st.Tool)
		if err != nil {
			t.Fatalf("%s: %v", def.Name, err)
		}
		var tool struct {
			InputSchema map[string]any `json:"inputSchema"`
		}
		if err := json.Unmarshal(data, &tool); err != nil {
			t.Fatal(err)
		}
		want := roundTrip(t, def.Schema())
		if !reflect.DeepEqual(tool.InputSchema, want) {
			t.Errorf("%s: published schema\n%v\nwant\n%v", def.Name, tool.InputSchema, want)
		}
		for _, prm := range def.Parameters {
			sawEnum = sawEnum || len(prm.Enum) > 0
			sawItems = sawItems || prm.Items != ""
		}
	}
	if !sawEnum || !sawItems {
		t.Errorf("no tool has an enum (%v) or array items (%v): the test proves nothing", sawEnum, sawItems)
	}
}

// roundTrip returns v as it reads back from JSON.
func roundTrip(t *testing.T, v any) map[string]any {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	return out
}
