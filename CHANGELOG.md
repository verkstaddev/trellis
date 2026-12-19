# Changelog

All notable changes to Trellis are listed here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/) and the project uses
[Semantic Versioning](https://semver.org/).

## [1.0.0] - 2026-12-19

First public release. One binary, offline-first tests, CGO disabled.

### Added

- **Agent loop**: provider-neutral tool-calling loop with streaming, step
  limit, cancellation, mid-turn redirect, tool-call logging and a mock provider.
- **Tools**: read, write, edit, list, shell (with approval policy), web fetch
  (private network guard), todo list, memory, skills, subagent, MCP tools.
- **Terminal UI**: raw-mode `trellis chat` with multiline editor, slash-command
  autocomplete, history, streamed output, interrupt and redirect; line-mode
  fallback; `/new`, `/model`, `/skills`, `/usage`, `/compress`, `/retry`,
  `/undo`, `/insights`, `/help`, `/exit`. Non-interactive `trellis run` with
  `--json`, `--quiet`, `--session`, `--yes`, `--learn`, `--no-learn`,
  `--no-memory`, `--max-steps`, `--parallel`.
- **Learning loop**: skill drafting after complex tasks, accept/edit/reject,
  keyword matching, reuse reporting, version history, failure and correction
  feedback, `trellis skills` commands.
- **Memory**: SQLite facts mirrored to `USER.md` and `MEMORY.md`, periodic and
  end-of-session review nudges, FTS5 session search, `/insights`, summarizer
  hook.
- **Gateway**: Telegram (long polling and webhook with secret token), Discord
  (REST polling, webhook and channel sends), generic webhook with HMAC-SHA256 or
  token auth, allowlist, shared conversation store, per-chat sessions, voice
  memo transcription hook.
- **Cron**: hand-written 5-field parser and shortcuts, persistent jobs, missed
  run policy, delivery to local/Telegram/Discord/webhook, `trellis cron`
  commands.
- **Subagents**: isolated child agents with depth, count and step budgets;
  cancellation; `trellis run --parallel`.
- **Backends**: local, Docker and SSH with env allowlists and workspace path
  checks.
- **MCP**: stdio JSON-RPC client, runtime tool discovery as
  `mcp__<server>__<tool>`, `trellis mcp` commands and `cmd/mock-mcp`.
- **Security**: allow/ask/deny command policy, path sandbox with symlink
  resolution, secret redaction, 0600 config, masked `trellis config`,
  [SECURITY.md](SECURITY.md) threat model.
- **Status page**: `trellis serve` on loopback with token auth and an embedded
  phone-width single-page UI.
- **Evals and benchmarks**: six recorded scenarios with pass rate, tool calls
  per task and skill reuse; Go benchmarks for cron and the store.
- **Docs and community**: README with recorded demo GIF and raw transcript,
  `docs/PLAN.md`, CONTRIBUTING, CODE_OF_CONDUCT, SECURITY, issue and pull
  request templates, CI for vet, race tests, Linux/macOS/Windows builds and
  static checks.

### Hardening

Fixes from the pre-release audit rounds:

- Command approval evaluates every shell segment, so `;`, `&&`, `||`, `|`,
  newlines, backticks and `$()` cannot smuggle a denied or unapproved command
  behind an allowed prefix. `cat *` was removed from the default allowlist.
- Tool-result messages are stored redacted; search and the status page no
  longer show secrets that appeared in tool output.
- `trellis config` masks MCP server environment values as well as API keys and
  tokens.
- `trellis skills edit` restores the original file when the edited draft or
  skill fails validation, instead of leaving broken text on disk.
- The end-of-session memory review now runs when a chat session exits.
- The voice transcriber accepts `{file}` and `{input}` placeholders.
- MCP tool calls take the turn context and a 60-second timeout and kill a
  stalled server; a server that fails to start is reported by
  `trellis mcp list` instead of blocking every command.
- Discord polling processes the first message in a channel that started
  empty.
- `web_fetch` dials the checked IP directly and ignores proxy environment
  variables while the private-network guard is on.
- SKILL.md parsing accepts names up to 64 characters, descriptions up to 1024
  characters, `|` and `>` block scalars, and nested metadata blocks;
  `trellis skills list` warns about folders it had to skip.
- The default allowlist no longer covers `go test`, `go build`, `go vet`,
  `git diff` or `git log`: flags such as `-exec`, `-toolexec`, `-vettool` and
  `--output` can run a helper or write an arbitrary path. Only `git status`,
  `ls` and `pwd` run without approval by default.
- Gateway shutdown waits for in-flight turns (polling and webhook) before
  `Run` returns, so the database is not closed under a running turn. The raw
  TUI cancels and joins its turn on exit or signal.
- Memory facts whose key or content matches the redactor are dropped, so
  credentials mentioned in a conversation are not saved or mirrored.
- Discord sends to the message's channel when a bot token and channel id are
  both available; the webhook is the fallback when no channel can be addressed.
- `trellis cron log` rejects a missing, non-numeric or non-positive limit.
- README and CONTRIBUTING note that macOS 26 needs Go 1.24+ to build, because
  Go 1.22 binaries lack `LC_UUID` there; the CI build job uses Go 1.24+ while
  the vet, test and static jobs stay on Go 1.22. The Windows build uses the
  `.exe` suffix.

### Known limitations

See the Limitations section of the README. In short: the learning loop depends
on the model, no Discord gateway WebSocket, MCP tools only over stdio, raw TUI
is hand-tested, single-user single-process, plain HTTP status page on loopback.

[1.0.0]: https://github.com/auzzybuilds/trellis/releases/tag/v1.0.0
