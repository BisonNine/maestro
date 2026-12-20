# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Project Overview

Maestro is a Go-based MCP (Model Context Protocol) server that provides general-purpose orchestration capabilities for LLMs. It implements a file-backed library system, project-scoped task management, and multi-LLM dispatch functionality for complex, multi-step analysis workflows.

## Status: released

Maestro is released and depended on, both as a stand-alone MCP server and as
a library embedded by hosts.

- **Ask first** before any breaking change or deprecation: tool names and
  arguments, result shapes, the on-disk project format, the host API in
  `pkg/maestro`, and config keys. Say what would break.
- **Ask first** before adding compatibility code (old names, aliases, old
  formats). Never add it on your own initiative.

## Architecture

Maestro runs as a **stdio MCP server** (`main.go`, `server/`, using `github.com/mark3labs/mcp-go`) and is also **embedded as a library** by hosts through `pkg/maestro`, which registers the same tools with the agent SDK (`go.bison9.com/agent`). The system is designed around these core components:

### Core Components
1. **File-backed Library**: Category-organized object store with configurable read-only and writable sections
2. **Project Management System**: Projects with metadata, logs, and hierarchical task lists (main + sublists)
3. **LLM Dispatch**: Multi-LLM configuration and delegation system for specialized work
4. **Lists**: Structured item collections with validated schemas across all domains (projects, playbooks, reference)

### Key Design Principles
- **Persistence & Resumability**: All state written to disk (JSON/text) for LLM session resumption
- **No Domain Assumptions**: General-purpose design suitable for evaluations, reviews, analyses
- **LLM-friendly APIs**: Stable request/response patterns with intuitive naming

## Project Structure

Packages (one directory each, flat):
```
main.go            CLI entry point and config handling
app/               application identity: name, version, copyright
config/            configuration loading and validation
global/            shared constants (tool names), types, and helpers
library/           file-backed object store operations
projects/          projects: metadata, logs, files
tasks/             task sets and tasks (works with projects)
lists/             structured lists across reference, playbooks, and projects
playbooks/         playbook directories and their files
reference/         embedded read-only reference documentation
runner/            automated task execution (worker, QA, retries, run records)
reporting/         reports and report templates
templates/         JSON schema validation of worker and QA responses
knowledge/         seam for a host's knowledge bases (embedded use only)
llm/               LLM dispatch clients
logging/           structured logging
server/            stdio MCP server
pkg/maestro/       tool definitions and handlers; the host API; docs/ai is the embedded reference
internal/runlock/  file locks behind run records
internal/testutil/ test helpers
```

## Configuration

The server reads JSON configuration from:
1. `--config` CLI flag
2. `MAESTRO_CONFIG` environment variable
3. `~/.maestro/config.json` (default)

Configuration defines:
- **Categories**: Named logical namespaces mapped to directories (reference, projects, docs)
- **Internal**: Directory for project metadata storage
- **LLMs**: Named endpoints with API credentials and usage descriptions

## Key Implementation Requirements

### MCP Tools

Tool names are constants in `global/constants.go`; their arguments are declared
in `pkg/maestro/tool_definitions.go` (`TestToolArgsMatchHandlers` checks them
against the handlers). The tool reference for users is `docs/human/technical.md`,
and for LLMs `pkg/maestro/docs/ai`.

### Critical Security Features
- Path traversal prevention for all file operations
- Read-only category enforcement
- UTF-8 text-only library (no binary file handling via API)
- API key environment variable resolution

### Concurrency & Reliability
- Per-path mutex for atomic file operations
- Per-project mutex for tasks.json updates
- Atomic writes via temp files + rename
- HTTP connection pooling with retries for LLM calls

## Development Commands

The Makefile is the interface (see `~/.claude/standards/makefile.md`):

```bash
make            # run the full test suite, then build ./maestro (only if tests pass)
make test       # the one gate: govulncheck, go vet, go test -race -count=1, and ./test.sh (MCP checks)
make build      # build ./maestro at the project root, no tests
make clean      # remove ./maestro, test artifacts and the Go test cache
make install    # install ./maestro: /usr/local/bin as root, otherwise ~/bin (must exist)
make fmt / vet / lint
make update     # update all dependencies to their latest versions (go get -u, go mod tidy)

# Run with custom config
./maestro --config ./example-config.json

# Show version / help
./maestro --version
./maestro --help
```

`make test` needs `probe` (MCPProbe), `jq` and `zip` on `PATH`; `make lint` needs
`golangci-lint` (rebuild it with `go install ...@<version>` after a Go upgrade).

## Testing Strategy

✅ **IMPLEMENTED**:
- Unit tests for config parsing, library operations, task management
- Integration tests with test config and mock LLM endpoints
- Path traversal prevention tests
- Concurrency safety tests for task updates
- Aim for ~80% coverage in core packages

## LLM Orchestration Pattern

The system is designed for LLMs to:
1. Read orchestration guidance from `reference/start.md`
2. Create project metadata and task plans
3. Process items with full coverage (no sampling)
4. Maintain audit trails via per-item outputs + task logs
5. Support resumption across interruptions

## Dependencies

- `github.com/mark3labs/mcp-go`: MCP server framework (stand-alone server)
- `go.bison9.com/agent`: agent SDK (tool specs for embedding hosts); a
  first-party library, kept at its latest release

## Changelog

Record every change an operator or integrator can see (tool names,
parameters and results, config keys and defaults, CLI flags, security
behaviour, dependency updates) in `CHANGELOG.md` in the same commit. Add it
under the topmost `## [x.y.z]` section, which matches the version in
`app/app.go`; there is no `[Unreleased]` section. Headings, in order, with
empty ones omitted: Security, Added, Changed, Deprecated, Removed, Fixed.

## Notes

- This project emphasizes defensive programming and atomic operations
- All logs must use format: `YYYY-MM-DD HH:MM:SS [PRIORITY] <message>`
- String constants should be defined in global package to avoid typos
- Error handling must map to appropriate MCP error codes
- Maestro is released: see "Status" above before changing anything an operator, integrator, or host depends on.
- Always compile maestro and use the test script: `make test` does both. The binary is built at the project root (`./maestro`), never in `bin/`; `test.sh` builds and uses that binary.
- DO NOT kill running Maestro instances - they are likely in use by a MCP client.
- Always run `make test` after code changes
- **NEVER delete test projects** until the user has had an opportunity to examine the files. Test projects contain valuable data for debugging and verification.

### STDIO MCP Server Architecture

Maestro is a **STDIO-based MCP server**. This means:
- The MCP client (Claude or others) starts the Maestro process when the session begins
- Communication happens via STDIN/STDOUT pipes
- The running process stays in memory for the entire session
- **Rebuilding the binary does NOT update the running server** - the old code is already loaded in memory
- To use a new version of Maestro, **Claude must restart** (i.e., start a new session) so it spawns a fresh Maestro process with the updated binary