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

### Changed

- Updated the agent SDK (`go.bison9.com/agent`) to v0.2.9 and
  `github.com/mark3labs/mcp-go` to v1.10.0.

### Fixed

- `taskset_update` given only one of `max_worker` or `max_qa` no longer
  resets the other one, or the task set's infrastructure retry limit, to its
  default. Limits that are not given keep their stored values.
