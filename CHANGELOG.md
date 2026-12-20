# Changelog

All notable changes to Maestro are recorded here, in the
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/) format. The changelog
starts with 0.5.16; earlier versions are not recorded here.

## [0.5.16]

### Added

- `taskset_create` and `taskset_update` now declare their `max_worker` and
  `max_qa` parameters (the most worker and QA LLM calls per task, 1 to 5,
  default 2). Both tools already accepted them, but they were missing from
  the tool schemas, so clients and models could not discover them.
- Each project has a `runs/` directory with a record of every run
  (`task_run`) and dispatch (`task_dispatch`) in progress: `<run-id>.json`
  (what was asked, which task sets it reports on, and which tasks have a
  model call out and at which stage) and `<run-id>.lock`, which the process
  running it keeps locked. Both are removed when the run ends, however it
  ends. A record left by a process that was killed stays on disk and does
  not block new runs. The directory also holds an empty `start.lock`. It is
  managed by Maestro and is safe to leave alone. Embedding hosts:
  `RunRequest` and `DispatchRequest` gain a `Target` field (opaque data
  stored in the record), not used yet.

### Changed

- `task_run` now also answers `a run is already in progress for project:
  <name>` when another Maestro process sharing the same base directory is
  running that project (two client sessions, or a host and a stand-alone
  server). Before, each process checked only its own runs, so both could run
  the same tasks at once. `task_dispatch` is not affected.
- Updated the agent SDK (`go.bison9.com/agent`) to v0.2.9 and
  `github.com/mark3labs/mcp-go` to v1.10.0.

### Fixed

- `taskset_update` given only one of `max_worker` or `max_qa` no longer
  resets the other one, or the task set's infrastructure retry limit, to its
  default. Limits that are not given keep their stored values.
- A task whose worker had finished in an earlier process (a restart, or a
  re-run from a new session) and whose QA or revision ran later lost the
  worker's prompt and response from the `history` of its result file
  (`results/<uuid>.json`): the QA and revision steps replaced the history
  with only their own entries. The history on file is now kept and added to.
