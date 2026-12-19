# Trellis

[![CI](https://github.com/auzzybuilds/trellis/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/auzzybuilds/trellis/actions/workflows/ci.yml)
[![Go](https://img.shields.io/badge/go-1.22%2B-00ADD8?logo=go&logoColor=white)](go.mod)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)
[![Dependencies](https://img.shields.io/badge/dependencies-2%20direct-brightgreen)](go.mod)

**A personal coding and assistant agent that grows its own skills, remembers you, and reaches you where you chat.**

Trellis is one Go binary with a small dependency list. It talks to any
OpenAI-compatible chat completions endpoint, runs tools in a loop, drafts new
skills after tasks that took real work, reuses them on later runs, keeps notes
about you in Markdown and SQLite, and answers on Telegram, Discord or a signed
webhook.

![Recorded demo: a task runs, a skill is drafted and accepted, and the next run reuses it](docs/demo.gif)

*Recorded from the real binary with the built-in offline mock provider:
[`docs/demo.txt`](docs/demo.txt) is the raw transcript.*

## What is inside

| Area | What it does |
| --- | --- |
| **Agent loop and tools** | Provider-neutral tool-calling loop with streaming, a step limit, cancellation and mid-turn redirect. Tools: read file, write file, edit file, list directory, shell, web fetch, todo list, memory, skills, subagent and discovered MCP tools. Every tool call is stored with its input and output. |
| **Terminal interface** | `trellis chat` opens a raw-mode TUI: multiline editor, slash-command autocomplete, input history, streamed tool output, Ctrl+C to interrupt, Enter to redirect while a turn runs. Slash commands: `/new`, `/model`, `/skills`, `/usage`, `/compress`, `/retry`, `/undo`, `/insights`, `/help`, `/exit`. Piped input or `--line` uses a line-mode fallback. `trellis run "task"` is non-interactive for scripts and CI. |
| **Learning loop** | After a task with enough tool calls (or with `--learn`), the agent drafts a `SKILL.md` with a name, description, keywords and steps into `~/.trellis/skills/.drafts/`. You accept, edit or reject it. Saved skills are matched by keyword, injected into the system prompt, and improved when a run fails or you correct it (`/undo`, or a follow-up correction). Every change is versioned with a note. |
| **Memory** | Facts live in SQLite and are mirrored to `USER.md` and `MEMORY.md`. The `memory` tool can add, update and forget facts. A review nudge runs every N turns and when you leave chat. Session history is searchable with SQLite FTS5. `/insights` shows usage, tools, skills, drafts, outcomes and saved facts. |
| **Messaging gateway** | One process, `trellis gateway`, with an adapter interface and three adapters: Telegram (long polling or webhook with a secret token header), Discord (channel REST polling plus webhook or channel sends) and a generic signed webhook. Deny-by-default allowlist per platform, one shared conversation store, per-chat sessions if you want them, and a voice-memo transcription hook that shells out to a command you choose. |
| **Schedules** | Hand-written 5-field cron parser with ranges, steps, lists, names and `@hourly`/`@daily`/`@weekly`/`@monthly` shortcuts. Jobs persist in SQLite, survive restarts, deliver to `local`, Telegram, Discord or a webhook, and missed runs execute once on start when `cron.missed` is `run`. |
| **Subagents** | A `subagent` tool and `trellis run --parallel` spawn isolated child agents with their own context and step budget. Depth, child count and steps are capped; cancellation propagates. |
| **Terminal backends** | The shell tool can run on `local`, in Docker (`--network` from config, workspace mounted read-write, nothing else) or over SSH. Each backend passes only allowlisted environment variables. |
| **Skills standard and MCP** | Skills use the agentskills.io `SKILL.md` folder format (YAML front matter, Markdown body). `trellis mcp` adds stdio MCP servers; tools are discovered at runtime as `mcp__<server>__<tool>` and exposed to the loop. `cmd/mock-mcp` is a small example and test server. |
| **Security** | Ordered allow/ask/deny command policy checked per shell segment, workspace path sandbox with symlink resolution, secret redaction in logs, events and stored tool output, deny-all approver in the gateway, constant-time token checks, loopback-only status page. See [SECURITY.md](SECURITY.md). |
| **Status page** | `trellis serve` starts a loopback-only HTTP server with token auth and an embedded single-page UI (sessions, skills, memory, cron jobs and runs, usage, MCP tools). It is built for phone width. |
| **Evals** | `trellis eval` runs recorded mock-provider scenarios and reports pass rate, tool calls per task, drafted skills and skill reuse. |

## Quick start

You need Go 1.22 or newer. CGO is not needed. On macOS 26 (Tahoe) and newer,
use Go 1.24 or newer: Go 1.22 binaries lack an `LC_UUID` load command there and
macOS refuses to start them. `go.mod` stays at Go 1.22, and CI checks Go 1.22.

```sh
git clone https://github.com/auzzybuilds/trellis.git
cd trellis
go build -o trellis ./cmd/trellis

./trellis version
./trellis eval          # offline, uses the mock provider
./trellis chat          # works offline too; type /help, then /exit
```

### Use a real provider

Trellis is configured by `~/.trellis/config.json` (override the directory with
`TRELLIS_HOME`). Pick the provider with `provider`, `base_url`, `api_key` and
`model`; no code changes are needed.

```sh
mkdir -p ~/.trellis
cat > ~/.trellis/config.json <<'EOF'
{
  "provider": "openai",
  "base_url": "https://api.openai.com/v1",
  "api_key": "YOUR_KEY_HERE",
  "model": "gpt-4o-mini",
  "workspace": "/path/to/your/project",
  "approval": {
    "default": "ask",
    "rules": [
      { "pattern": "git status", "action": "allow" },
      { "pattern": "rm -rf *", "action": "deny" }
    ]
  },
  "learning": { "enabled": true, "min_steps": 4, "auto_accept": false },
  "memory": { "enabled": true, "nudge_every": 8 }
}
EOF
chmod 600 ~/.trellis/config.json

./trellis run "Find the failing test and fix it"
./trellis chat
```

`base_url` can point at any OpenAI-compatible `/v1/chat/completions` service,
including a local server. Environment variables override the file:
`TRELLIS_PROVIDER`, `TRELLIS_BASE_URL`, `TRELLIS_API_KEY` (or
`OPENAI_API_KEY` when no key is set and the provider is not mock),
`TRELLIS_MODEL`, `TRELLIS_WORKSPACE` and `TRELLIS_HOME`. Run `trellis config`
to see the effective settings with secrets masked.

To stay offline, keep `"provider": "mock"` and optionally point `mock_script`
at a JSON file of recorded scenarios.

### Everyday commands

```sh
./trellis run "task"                       # one task, streamed output
./trellis run --json --session ci "task"   # machine-readable result
./trellis run --yes "task"                 # approve commands that need approval
./trellis run --parallel "task 1" --parallel "task 2"
./trellis run --learn --no-memory "task"   # force a skill draft / skip memory review

./trellis skills list
./trellis skills drafts
./trellis skills show release-notes
./trellis skills edit release-notes        # uses $EDITOR / $VISUAL
./trellis skills accept release-notes
./trellis skills reject release-notes
./trellis skills versions release-notes
./trellis skills history release-notes 1   # print an old version
./trellis skills remove release-notes

./trellis memory list [user|work]
./trellis memory add user editor "Neovim"
./trellis memory update user editor "Helix"
./trellis memory forget user editor
./trellis memory search deploy
./trellis memory render                    # rewrite USER.md and MEMORY.md

./trellis search "flaky test"              # FTS5 over past sessions

./trellis cron add --id morning --schedule "0 9 * * 1-5" --prompt "Summarize open work" --deliver local
./trellis cron add --schedule "@daily" --skill release-notes --prompt "v1.3" --deliver telegram:12345
./trellis cron list
./trellis cron run morning
./trellis cron log
./trellis cron remove morning

./trellis mcp add mock --command ./mock-mcp
./trellis mcp add fs --command npx --arg -y --arg @modelcontextprotocol/server-filesystem --arg /tmp
./trellis mcp list
./trellis mcp tools [server]
./trellis mcp remove mock

./trellis serve                             # http://127.0.0.1:8787/?token=...
./trellis eval
./trellis eval --json
./trellis eval --scenario typo-fix
```

## How the learning loop works

1. A turn runs. Trellis counts tool calls and watches for a step-limit or
   provider failure.
2. When the task is complex enough (`toolCalls >= learning.min_steps`, or
   `--learn`), Trellis asks the model for a `SKILL.md` document and stores it as
   a **draft** under `~/.trellis/skills/.drafts/` unless `auto_accept` is on.
   A task the model calls too routine can be skipped by answering `NONE`.
3. You review the draft with `trellis skills accept|edit|reject <name>`.
   Accepted skills are saved as `~/.trellis/skills/<name>/SKILL.md` at version 1.
   The old text of every version is kept under `.versions/`.
4. On later turns, skills whose keywords appear in your message are matched
   (best two) and injected into the system prompt. The run records a `used`
   outcome and the terminal prints `[trellis] Using skill: <name>`.
5. If a turn that used a skill hits the step limit or the provider fails, the
   skill gets a versioned `Troubleshooting` note. If you correct the turn
   (`/undo <what went wrong>`, or a follow-up message that reads as a
   correction such as "no, use make preview instead"), the skill gets a
   versioned `Corrections` entry. A deterministic fallback keeps this working
   even when the model cannot be reached.

A skill file looks like this:

```markdown
---
name: release-notes
description: Write short release notes from a list of changes
keywords: release, notes, changelog
version: 1
---

# Steps
1. Ask for the version and the list of changes.
2. Write a Markdown file with one bullet per change.
3. Put the version in the title.
```

Names are lowercase letters, digits and hyphens. See
[`internal/skills/skills.go`](internal/skills/skills.go) for the full format and
validation rules.

## Memory

Memory has two layers that stay in sync:

- **SQLite** (`~/.trellis/trellis.db`): facts with a kind (`user` or `work`),
  a key and content; full-text search over messages, facts and session
  summaries; usage and tool call history.
- **Markdown** (`~/.trellis/USER.md`, `~/.trellis/MEMORY.md`): a human-readable
  mirror rewritten from SQLite whenever a fact changes. Treat these files as
  generated output: edit facts with the memory tool or
  `trellis memory add|update|forget`, because direct edits to the Markdown
  files are overwritten on the next change.

A memory nudge runs after every `memory.nudge_every` turns in a session, and
when you leave chat (`/exit`, Ctrl+D or the end of piped input), asking the
model to review the conversation and save what matters through the `memory`
tool. Set `memory.enabled` to `false` to turn this
off. `/compress` trims old messages and stores a summary using the
`memory.Summarizer` hook (the default is an extractive summarizer; the hook is
an interface, so a model-backed summarizer can be plugged in from Go).

## Messaging gateway

`trellis gateway` starts one HTTP server (default `127.0.0.1:8790`) and the
cron scheduler in the same process. Configure adapters under `gateway`:

```json
{
  "gateway": {
    "addr": "127.0.0.1:8790",
    "allow": { "telegram": ["123456789", "@yourname"], "webhook": ["ops"] },
    "per_chat": false,
    "transcribe_command": "whisper --model base --output-txt {input}",
    "telegram": {
      "enabled": true,
      "token": "BOT_TOKEN",
      "poll": true
    },
    "discord": {
      "enabled": true,
      "bot_token": "BOT_TOKEN",
      "channel_ids": ["1234567890"],
      "webhook_url": "https://discord.com/api/webhooks/..."
    },
    "webhooks": {
      "ops": { "secret": "LONG_RANDOM_SECRET", "outbound_url": "https://example.test/hook" }
    }
  }
}
```

- **Telegram**: polling by default. With `poll: false` and a `webhook_secret`,
  Telegram posts to `/webhook/telegram` and Trellis verifies
  `X-Telegram-Bot-Api-Secret-Token` in constant time. Replies go to the chat
  the message came from.
- **Discord**: reads configured channels by REST polling with the bot token and
  sends replies through the webhook URL or the channel REST endpoint. It does
  not hold a Discord gateway WebSocket.
- **Webhook**: `POST /webhook/<name>` with JSON `{ "chat_id", "user_id",
  "username", "text", "audio_base64", "message_id" }`. Requests must carry
  `X-Trellis-Signature: sha256=<hex HMAC of the body>` or `X-Trellis-Token`.
  The reply is returned as `{"reply": "..."}`. Delivery targets of the form
  `webhook:<name>` (for example from a cron job) POST `{"chat_id", "text"}`
  to `outbound_url`, signed with the same scheme when a secret is set.
- **Voice memos**: set `transcribe_command`. The audio is written to a temp
  file, `{file}` or `{input}` is replaced with its path (a command with neither
  placeholder gets the path appended), and the command's stdout is used as the
  message text. The transcriber is an interface; tests use a fake.
- **Allowlist**: deny by default. An empty or missing list denies everyone;
  `"*"` allows everyone on that platform. Entries match user ids or usernames
  (with or without `@`).
- **Remote approvals**: the gateway installs a deny-all approver, so commands
  that would `ask` are denied. Only explicit `allow` rules run.

Deliveries from cron use the same targets: `local` (appends to
`~/.trellis/cron.log`), `telegram:<chat id>`, `discord:<channel id>` or
`webhook:<name>`.

## Subagents and parallel runs

The main agent can call the `subagent` tool to hand an isolated task to a child
with its own message list and step budget (default 8). Children cannot spawn
further children past `max_depth`, at most `max_children` children run at the
same time across the whole tree, and cancelling the parent cancels every
child.

For batch work from the shell:

```sh
./trellis run --parallel "Add tests for parser" --parallel "Update the changelog"
./trellis run --json --parallel "task one" --parallel "task two"
```

Each task gets its own session id (`<session>-p<n>-<timestamp>`) and runs
concurrently. Output is printed in task order; the exit code is 1 if any task
failed.

## Backends

```json
{
  "backend": {
    "type": "docker",
    "env_allow": ["PATH", "HOME"],
    "timeout_seconds": 60,
    "docker": { "image": "golang:1.22-alpine", "network": "none", "cpus": "1", "memory": "512m" }
  }
}
```

- `local` runs commands in the workspace directory with a minimal environment
  allowlist (`HOME`, `PATH`, `USER`, temp and system variables) and a timeout.
- `docker` runs `docker run --rm` with the workspace mounted at `/workspace`,
  `--network` from config (default `none`), optional CPU/memory limits and the
  same environment allowlist.
- `ssh` runs `ssh -o BatchMode=yes` on the configured host, `user`, `port`,
  `key_file` and `remote_dir`, passing allowlisted variables through the remote
  shell.

## Architecture

```
                        +---------------------------------------------+
                        |              cmd/trellis                    |
                        | chat | run | gateway | cron | mcp | serve  |
                        | skills | memory | search | eval | config    |
                        +----------------------+----------------------+
                                               |
              +--------------------------------+--------------------------------+
              |                                |                                |
      +-------v--------+              +--------v--------+              +--------v--------+
      |   internal/tui |              |  internal/app   |              | internal/server |
      | raw TUI, line  |              | wiring, MCP,    |              | token auth,     |
      | mode, slash    |              | cron executor,  |              | embedded UI     |
      | commands       |              | insights        |              +-----------------+
      +-------+--------+              +--------+--------+
              |                                |
              +---------------+----------------+
                              |
                   +----------v-----------+
                   |    internal/agent    |   tool loop, streaming, redirect,
                   |  Runner + subagents  |   learning, corrections, memory nudge
                   +----+-----------+-----+
                        |           |
        +---------------+           +------------------+
        |                                              |
+-------v--------+  +----------------+  +--------------v-------+
| internal/tools |  | internal/llm   |  | internal/provider    |
| file, shell,   |  | messages,      |  | OpenAI-compatible    |
| fetch, todo,   |  | tools, stream  |  | HTTP client + mock   |
| memory, skill, |  +----------------+  +----------------------+
| subagent, MCP  |
+---+----+---+---+
    |    |   |
    |    |   +-----------------+
    |    +-------+               |
+---v----+ +----v-----+ +-------v--------+ +------------+ +-----------+
|backend | |security  | | internal/store | |skills,memo | |internal/   |
|local,  | |policy,   | | SQLite + FTS5  | |SKILL.md,   | |mcp         |
|docker, | |sandbox,  | | sessions, usage| |facts, MD,  | |stdio JSON- |
|ssh     | |redact    | | cron, tool log | |summaries   | |RPC client  |
+--------+ +----------+ +----------------+ +------------+ +-----------+

internal/cron       5-field parser + persistent scheduler
internal/gateway    adapters: Telegram, Discord, signed webhook; allowlist; transcriber hook
internal/evals      recorded mock-provider scenarios + report
```

Data directory (`~/.trellis` by default):

```
config.json         0600 config
trellis.db          SQLite: sessions, messages, FTS5 index, usage, facts, skill usage, cron, tool calls, kv
USER.md, MEMORY.md  Markdown mirrors of memory facts
skills/<name>/      SKILL.md, .versions/<n>.md
skills/.drafts/     drafts waiting for review
history             chat input history
cron.log            local cron delivery log
```

## Security notes

The full threat model is in [SECURITY.md](SECURITY.md). The short version:

- `approval.default` is `ask`. Commands that match no rule wait for a yes/no
  answer in the terminal, and are denied in the gateway and in `run` without
  `--yes`. Rules are ordered glob patterns with `allow`, `ask` or `deny`.
  Shell control operators (`;`, `&&`, `||`, `|`, `&`, newlines) and command
  substitution (backticks, `$()`, `<(…)`, `>(…)`, including inside double
  quotes) split a command into segments and every segment is checked, so an
  allowed prefix like `ls` cannot approve `ls; rm -rf ~`. Single quotes are
  literal and stay one segment. The default allowlist only covers `git status`,
  `ls` and `pwd`; commands that can launch a helper or write an arbitrary path
  (`go test -exec`, `go build -toolexec`, `go vet -vettool`, `git diff
  --output`) ask first.
- File tools resolve paths inside the workspace and `~/.trellis/sandbox` only,
  after resolving symlinks on the deepest existing ancestor.
  `sandbox.extra_paths` and `sandbox.allow_all` widen that; keep them off
  unless you need them.
- `web_fetch` refuses loopback, private and link-local addresses after DNS
  resolution unless `sandbox.allow_private_fetch` is true, re-checks redirects
  and dials the checked IP directly so a second DNS answer cannot rebind it.
  Proxy environment variables are ignored while the guard is on.
- Tool output, tool-call logs and printed events pass through
  `security.Redact`, which masks common key and token shapes. Tool-result
  messages are stored redacted, so search and the status page do not show
  secrets that appeared in command output. `trellis config` prints
  `[REDACTED]` for API keys, tokens and MCP environment values.
- The status page binds to loopback, refuses non-loopback addresses without
  `--allow-remote`, and requires the token on every API call, compared in
  constant time.
- The gateway allows nobody until you add user ids, and verifies Telegram
  secret tokens and webhook HMAC signatures.

Not protected against a hostile local user, a hostile model provider, or prompt
injection from content the model reads. Read SECURITY.md before exposing the
gateway or `serve` beyond your machine.

## Evals and benchmarks

`trellis eval` runs six recorded scenarios through the real agent loop, tools,
skills store, memory store and SQLite database, with the mock provider and the
filesystem tools so the scenarios run on Linux, macOS and Windows. Each
scenario has two parts: a first run that may draft a skill, and a second run
with a different prompt and its own result files that checks whether the skill
was matched and reused.

```
$ trellis eval
SCENARIO           RESULT  STEPS  TOOLS  SKILL  REUSE  NOTE
readme-writer      pass    4      3      readme-writer yes (2 tools)
typo-fix           pass    3      2      typo-fix yes (2 tools)
config-port        pass    4      3      config-port-change yes (3 tools)
find-info          pass    4      3      -      -      -
changelog-entry    pass    4      3      changelog-entry yes (3 tools)
summarize-file     pass    2      1      -      -      -

Tasks: 6  Passed: 6 (100.0%)  Avg tool calls/task: 2.50  Skills drafted: 4  Skill reuse: 4/4 (100.0%)
```

| Scenario | What it checks | Tool calls | Skill drafted | Reuse matched | Reuse tool calls |
| --- | --- | ---: | --- | --- | ---: |
| `readme-writer` | Read two files, edit one section, write a README | 3 | `readme-writer` | yes | 2 |
| `typo-fix` | Find and fix a typo with `edit_file`, verify with read | 2 | `typo-fix` | yes | 2 |
| `config-port` | Read JSON config, change one value, write and validate | 3 | `config-port-change` | yes | 3 |
| `find-info` | Search three files and answer with the right fact (no skill expected) | 3 | - | - | - |
| `changelog-entry` | Read a changelog and a notes file, insert one entry | 3 | `changelog-entry` | yes | 3 |
| `summarize-file` | Read a long file and summarize it (no skill expected) | 1 | - | - | - |
| **Total / average** | **6 of 6 pass** | **2.50 avg** | **4 drafted** | **4 of 4 matched (100%)** | |

These numbers describe the agent loop, its tools and the skill mechanism under
a **recorded mock provider**. They are deterministic and repeatable; they do not
measure how well a particular language model writes code or how often a real
model chooses to draft a useful skill.

Micro-benchmarks on a 2 vCPU AMD Ryzen 7 3800X Linux container, Go 1.23.5
(`go test -run='^$' -bench=. -benchmem -benchtime=500ms ./internal/cron ./internal/store`):

| Benchmark | Time | Memory | Allocations |
| --- | ---: | ---: | ---: |
| `cron.Parse` + `Next` (`*/5 9-17 * * 1-5`) | 1.29 µs/op | 320 B/op | 10 |
| `Schedule.Matches` | 55.6 ns/op | 0 B/op | 0 |
| `Store.SearchMessages` (FTS5, 300 messages) | 0.91 ms/op | 8.2 KB/op | 201 |
| `Store.AddMessage` (with FTS index update) | 0.96 ms/op | 2.1 KB/op | 62 |

Message inserts cost about a millisecond on the test machine. Run the commands
yourself; numbers depend on the disk and CPU.

## Tests

```sh
go test -race -count=1 ./...
go vet ./...
gofmt -l .
scripts/static-check.sh
scripts/run-evals.sh
```

362 tests and subtests pass under `-race`. Everything is deterministic and
offline: the mock provider and recorded scripts, `httptest` fake servers for
Telegram, Discord and OpenAI-compatible endpoints, a fake command runner for
Docker and SSH, a helper-process stdio MCP server, and real temporary
directories with a real SQLite database. Docker and SSH integration tests skip
themselves when those tools are not usable on the machine.

CI runs `go vet`, `go test -race`, builds for Linux, macOS and Windows, smoke
tests the built binary on each platform, and runs `gofmt`, `go mod tidy` and
`staticcheck`.

## Limitations

- **The learning loop depends on the model.** With a strong model the drafts
  are often useful; with a weak one they can be generic, and you have to review
  them. Nothing is auto-accepted unless you set `auto_accept`. Keyword matching
  is simple substring matching on lowercase words; it does not use embeddings.
- **Environment gating.** Skill drafting only runs when `learning.enabled` is
  true; `--learn` lowers the step threshold but does not override the master
  switch.
- **Summarizer.** `/compress` and session summaries use an extractive
  summarizer by default. The `memory.Summarizer` interface is pluggable, but no
  model-backed implementation is wired into the CLI yet.
- **Discord** is REST polling plus webhook/channel sends. There is no Discord
  gateway WebSocket, so interactions that only arrive over the gateway are not
  seen.
- **MCP** covers stdio servers and tools only. Resources, prompts, sampling and
  HTTP/SSE transports are not implemented. An MCP server inherits the agent's
  environment plus its configured variables. A server that fails to start is
  reported by `trellis mcp list` and does not block other commands. Tool calls
  time out after 60 seconds or when the turn is cancelled.
- **Raw TUI.** The editor, key parser, slash commands, history, printer and line
  mode are covered by tests, and the raw-mode screen was exercised by hand in a
  terminal, but there is no automated terminal emulator test for the raw
  renderer. Line mode (`--line` or piped input) is the tested path.
- **Platforms.** Tests run on Linux here. The code has build-tagged process
  handling and CI builds on macOS and Windows, but raw-terminal behavior and
  the Docker/SSH backends were only run against real tools on Linux.
- **Single process, single user.** SQLite and the scheduler assume one Trellis
  process per data directory. There is no locking across processes, no
  multi-user isolation and no hosted mode.
- **Status page** is plain HTTP on loopback. Use a tunnel or a TLS proxy for
  remote access; the UI is read-only.
- **Voice memos** require an external transcription command; none is bundled.
- **Persistent memory can carry injected text.** Facts saved by a memory review
  are shown to later sessions as reference notes, clearly marked as data and
  not instructions, but the model can still be influenced by them. Review what
  gets saved with `trellis memory list` and remove anything you do not want.
- **Cron jobs do not overlap.** A job that runs longer than its interval has
  its missed ticks skipped; the next run is computed from the finish time.
  Missed runs while Trellis was stopped follow `cron.missed`.
- **Signed webhooks have no timestamp.** A duplicate `message_id` is ignored,
  but a captured signed request replayed with a fresh `message_id` is accepted.
  Keep webhook secrets private and use TLS in front of the gateway.
- **Evals** are recorded scenarios. They prove the loop, tools and skill reuse
  work, not model quality.

## Contributing

Issues and pull requests are welcome. See [CONTRIBUTING.md](CONTRIBUTING.md)
and [CODE_OF_CONDUCT.md](CODE_OF_CONDUCT.md). For security problems use the
private link in [SECURITY.md](SECURITY.md).

## License

MIT. See [LICENSE](LICENSE). Changes are listed in [CHANGELOG.md](CHANGELOG.md).
