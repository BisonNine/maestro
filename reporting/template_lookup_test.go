/******************************************************************************
 * Copyright (c) 2025-2026 Tenebris Technologies Inc.                         *
 * Please see the LICENSE file for details                                    *
 ******************************************************************************/

package reporting

import (
	"os"
	"strings"
	"testing"
)

// mapLoader serves templates from a map; a missing path is not found.
func mapLoader(files map[string]string) ContentLoader {
	return ContentLoaderFunc(func(path string) (string, error) {
		if content, ok := files[path]; ok {
			return content, nil
		}
		return "", os.ErrNotExist
	})
}

// TestTemplateLookupOrder: a report template is looked up in the playbook
// (for a playbook-name/file path), then the project, then the reference;
// the first one found wins, so an operator's template always wins over a
// shipped default. A template that exists but does not parse is not
// replaced by a later one.
func TestTemplateLookupOrder(t *testing.T) {
	const path = "templates/report.md"
	const work = `{"v":"x"}`
	const qa = `{"verdict":"pass"}`
	tests := []struct {
		name      string
		playbook  string
		project   string
		reference string
		want      string
	}{
		{"playbook only", "playbook {{.v}}", "", "", "playbook x"},
		{"project only", "", "project {{.v}}", "", "project x"},
		{"reference only", "", "", "reference {{.v}}", "reference x"},
		{"playbook wins over project and reference", "playbook {{.v}}", "project {{.v}}", "reference {{.v}}", "playbook x"},
		{"project wins over reference", "", "project {{.v}}", "reference {{.v}}", "project x"},
		{"none found", "", "", "", ""},
		{"broken project template is not replaced by the reference", "", "project {{.v", "reference {{.v}}", ""},
	}
	files := func(content string) map[string]string {
		if content == "" {
			return map[string]string{}
		}
		return map[string]string{path: content}
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := New(nil,
				WithPlaybookLoader(mapLoader(files(tc.playbook))),
				WithProjectLoader(mapLoader(files(tc.project))),
				WithReferenceLoader(mapLoader(files(tc.reference))),
			)
			task := TaskReport{ID: 1, WorkResult: work, QAResult: qa}
			want := tc.want
			if want == "" {
				want = work
			}
			if got := r.RenderWithTemplate(task, path); got != want {
				t.Errorf("worker: got %q, want %q", got, want)
			}
			// The QA template is looked up the same way.
			r = New(nil,
				WithPlaybookLoader(mapLoader(files(swapField(tc.playbook)))),
				WithProjectLoader(mapLoader(files(swapField(tc.project)))),
				WithReferenceLoader(mapLoader(files(swapField(tc.reference)))),
			)
			wantQA := swapWant(tc.want)
			if wantQA == "" {
				wantQA = qa
			}
			if got := r.RenderQAWithTemplate(task, path); got != wantQA {
				t.Errorf("qa: got %q, want %q", got, wantQA)
			}
		})
	}
}

// swapField turns a worker test template into one for the QA response.
func swapField(s string) string { return strings.ReplaceAll(s, "{{.v}}", "{{.verdict}}") }

// swapWant turns a worker test result into the QA one.
func swapWant(s string) string {
	if s == "" {
		return ""
	}
	return strings.TrimSuffix(s, " x") + " pass"
}

// TestTemplateManifestLookup: a template manifest is looked up in the same
// order, and its entries resolve from the reference when the operator has
// none.
func TestTemplateManifestLookup(t *testing.T) {
	const manifest = `[{"suffix":"Report","file":"a.md"}]`
	tests := []struct {
		name      string
		project   map[string]string
		reference map[string]string
		wantFile  string
	}{
		{"reference only", nil, map[string]string{"templates/m.json": manifest}, "templates/a.md"},
		{"project wins", map[string]string{"templates/m.json": `[{"suffix":"Internal","file":"b.md"}]`}, map[string]string{"templates/m.json": manifest}, "templates/b.md"},
		{"none", nil, nil, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := New(nil,
				WithPlaybookLoader(mapLoader(nil)),
				WithProjectLoader(mapLoader(tc.project)),
				WithReferenceLoader(mapLoader(tc.reference)),
			)
			configs := r.LoadTemplateConfigs("templates/m.json")
			if tc.wantFile == "" {
				// Unknown manifest: treated as a single template, as before.
				if len(configs) != 1 || configs[0].File != "templates/m.json" {
					t.Errorf("configs = %+v", configs)
				}
				return
			}
			if len(configs) != 1 || configs[0].File != tc.wantFile {
				t.Errorf("configs = %+v, want one entry for %s", configs, tc.wantFile)
			}
		})
	}
}
