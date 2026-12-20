/******************************************************************************
 * Copyright (c) 2025-2026 Tenebris Technologies Inc.                         *
 * Please see the LICENSE file for details                                    *
 ******************************************************************************/

package reporting

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.bison9.com/maestro/global"
)

// shippedTemplatesDir holds the report templates shipped with the reference
// documentation.
var shippedTemplatesDir = filepath.Join("..", "pkg", "maestro", "docs", "ai", "templates")

// shippedTemplateLoader loads templates from shippedTemplatesDir.
var shippedTemplateLoader = ContentLoaderFunc(func(path string) (string, error) {
	data, err := os.ReadFile(filepath.Join(shippedTemplatesDir, path))
	return string(data), err
})

// TestDefaultWorkerReport_QAStatus: the shipped worker report template shows
// each task's real QA state, and fills every field from the data the
// reporter provides (no "<no value>").
func TestDefaultWorkerReport_QAStatus(t *testing.T) {
	const work = `{"item_id":"5.1","requirement":"Leadership","status":"complete","summary":"Alice's summary","rationale":"Bob's rationale"}`
	tests := []struct {
		name      string
		qaEnabled bool
		verdict   string
		want      string
	}{
		{"QA not enabled", false, "", "**QA**: Not enabled"},
		{"QA enabled, no verdict yet", true, "", "**QA**: Not reviewed yet"},
		{"QA passed", true, global.QAVerdictPass, "**QA**: ✅ Passed"},
		{"QA failed", true, global.QAVerdictFail, "**QA**: ❌ Failed"},
		{"QA escalated", true, global.QAVerdictEscalate, "**QA**: ⚠️ Escalated"},
	}
	r := New(nil, WithProjectLoader(shippedTemplateLoader))
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			task := TaskReport{
				ID:         7,
				Title:      "Check 5.1",
				Type:       "analysis",
				WorkStatus: global.ExecutionStatusDone,
				WorkResult: work,
				QAEnabled:  tc.qaEnabled,
				QAVerdict:  tc.verdict,
			}
			out := r.RenderWithTemplate(task, "default-worker-report.md")
			if out == work {
				t.Fatal("template was not rendered")
			}
			if !strings.Contains(out, tc.want) {
				t.Errorf("want %q in:\n%s", tc.want, out)
			}
			for _, wrong := range []string{"<no value>", "Passed", "Failed", "Escalated", "Not enabled", "Not reviewed yet"} {
				if strings.Contains(tc.want, wrong) {
					continue
				}
				if strings.Contains(out, wrong) {
					t.Errorf("unexpected %q in:\n%s", wrong, out)
				}
			}
			for _, field := range []string{"Check 5.1", "5.1", "Leadership", "complete", "Alice's summary", "Bob's rationale"} {
				if !strings.Contains(out, field) {
					t.Errorf("want %q in:\n%s", field, out)
				}
			}
		})
	}
}

// TestDefaultQAReport_Renders: the shipped QA report template renders the
// default QA response without missing values.
func TestDefaultQAReport_Renders(t *testing.T) {
	const qa = `{"item_id":"5.1","verdict":"pass","document_verification":[{"evidence_num":1,"document":"plan.md","section":"5.1","exists":true,"supports_finding":true}],"comments":"Checked by Bob","issues":[]}`
	r := New(nil, WithProjectLoader(shippedTemplateLoader))
	task := TaskReport{ID: 7, Title: "Check 5.1", QAEnabled: true, QAVerdict: global.QAVerdictPass, QAResult: qa}
	out := r.RenderQAWithTemplate(task, "default-qa-report.md")
	if out == qa {
		t.Fatal("template was not rendered")
	}
	if strings.Contains(out, "<no value>") {
		t.Errorf("missing value in:\n%s", out)
	}
	for _, want := range []string{"pass", "plan.md", "Checked by Bob"} {
		if !strings.Contains(out, want) {
			t.Errorf("want %q in:\n%s", want, out)
		}
	}
}

// TestShippedTemplates_Tables: every shipped report template, rendered with
// realistic data, produces well-formed Markdown tables: after the header and
// separator, every row starts with "|" and has as many columns as the
// header.
func TestShippedTemplates_Tables(t *testing.T) {
	const work = `{"item_id":"5.1","requirement":"Leadership","status":"complete","test":"Read the plan","evidence":[{"num":1,"document":"plan.md","section":"5.1","path":"evidence/plan.md"},{"num":2,"document":"review.md","section":"2"}],"observations":"Signed by Alice","requests":"None","summary":"Alice's summary","rationale":"Bob's rationale"}`
	const qa = `{"item_id":"5.1","verdict":"fail","document_verification":[{"evidence_num":1,"document":"plan.md","section":"5.1","exists":true,"supports_finding":true},{"evidence_num":2,"document":"review.md","section":"2","exists":false,"supports_finding":false}],"comments":"Checked by Bob","issues":[{"type":"evidence_not_found","description":"review.md is missing","severity":"major"}],"auto_fail_reasons":["document_not_found"]}`
	task := TaskReport{ID: 7, Title: "Check 5.1", WorkStatus: global.ExecutionStatusDone, WorkResult: work, QAResult: qa, QAEnabled: true, QAVerdict: global.QAVerdictFail}

	entries, err := os.ReadDir(shippedTemplatesDir)
	if err != nil {
		t.Fatal(err)
	}
	r := New(nil, WithProjectLoader(shippedTemplateLoader))
	checked := 0
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, "-report.md") {
			continue
		}
		checked++
		t.Run(name, func(t *testing.T) {
			var out, raw string
			if strings.Contains(name, "-qa-") {
				out, raw = r.RenderQAWithTemplate(task, name), qa
			} else {
				out, raw = r.RenderWithTemplate(task, name), work
			}
			if out == raw {
				t.Fatal("template was not rendered")
			}
			checkMarkdownTables(t, out)
		})
	}
	if checked == 0 {
		t.Fatal("no shipped report templates found")
	}
}

// checkMarkdownTables fails t for a table whose body rows do not start with
// "|" or do not have the header's column count. A table starts at a line
// beginning with "|" followed by a separator line, and ends at a blank line.
func checkMarkdownTables(t *testing.T, out string) {
	t.Helper()
	lines := strings.Split(out, "\n")
	for i := 0; i+1 < len(lines); i++ {
		header := strings.TrimSpace(lines[i])
		if !strings.HasPrefix(header, "|") || !strings.HasPrefix(strings.TrimSpace(lines[i+1]), "|-") {
			continue
		}
		cols := strings.Count(header, "|")
		rows := 0
		j := i + 2
		for ; j < len(lines) && strings.TrimSpace(lines[j]) != ""; j++ {
			row := strings.TrimSpace(lines[j])
			if !strings.HasPrefix(row, "|") {
				t.Errorf("table row %q does not start with |", row)
				continue
			}
			if got := strings.Count(row, "|"); got != cols {
				t.Errorf("table row %q has %d separators, header has %d", row, got, cols)
			}
			rows++
		}
		if rows == 0 {
			t.Errorf("table %q has no rows in:\n%s", header, out)
		}
		i = j
	}
}
