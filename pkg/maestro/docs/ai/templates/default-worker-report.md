### {{.item_id}}{{if .requirement}} {{.requirement}}{{end}}

**Task**: {{._task_id}} {{._task_title}} ({{._task_status}})
**Status**: {{.status}}
**QA**: {{if not ._qa_enabled}}Not enabled{{else if eq ._qa_verdict "pass"}}✅ Passed{{else if eq ._qa_verdict "fail"}}❌ Failed{{else if eq ._qa_verdict "escalate"}}⚠️ Escalated{{else}}Not reviewed yet{{end}}
{{if .test}}
**Test**
{{.test}}
{{end}}{{if .evidence}}
**Evidence**
{{range .evidence}}
{{.num}}. {{.document}}{{if .section}}, {{.section}}{{end}}
{{end}}{{end}}{{if .observations}}
**Observations**
{{.observations}}
{{end}}{{if .requests}}
**Requests**
{{.requests}}
{{end}}
**Summary**
{{.summary}}

**Rationale**
{{.rationale}}
{{if .evidence}}
**Evidence Paths** (for QA verification)
{{range .evidence}}
{{.num}}. {{if .path}}{{.path}}{{else}}(no path){{end}}{{if .section}}, {{.section}}{{end}}
{{end}}{{end}}
<!--
TEMPLATE NOTES:
This is the default worker report template, for worker responses that follow
default-worker-response.json. Fields of the worker's JSON response are used by
name (item_id, status, summary, ...). Maestro adds:
  _task_id, _task_title, _task_type, _task_status   the task
  _qa_enabled    true when the task has QA enabled
  _qa_verdict    pass, fail, or escalate; empty until QA has given a verdict
  _qa_result     the QA response, parsed from JSON
For a playbook, copy this file and change the field names to match the
playbook's worker response schema.
-->
