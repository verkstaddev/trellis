# Trellis build plan

Trellis is a personal coding and assistant agent written in Go. It grows its
own skills, remembers the user, and reaches the user through chat platforms.
One binary, a small set of dependencies, and a local-first data directory in
`~/.trellis`.

## Shape

```
cmd/trellis           CLI entry point (chat, run, skills, cron, mcp, gateway, serve, eval, ...)
cmd/mock-mcp          small stdio MCP server used by tests and as an example
internal/config       JSON config, env overrides, defaults, 0600 file mode
internal/llm          provider-neutral message and tool types
internal/provider     OpenAI-compatible HTTP provider, mock provider
internal/security     path sandbox, command approval policy, secret redaction
internal/store        SQLite store (modernc.org/sqlite, FTS5), sessions, usage, cron
internal/tools        file, shell, fetch, todo, memory, skills, subagent, MCP tools
internal/backend      shell backends: local, Docker, SSH
internal/agent        tool-calling loop, streaming, redirect, subagents, learning hooks
internal/skills       SKILL.md store, drafts, versions, keyword matching, feedback
internal/memory       SQLite facts mirrored to MEMORY.md and USER.md, session search
internal/cron         hand-written 5-field cron parser and persistent scheduler
internal/mcp          stdio JSON-RPC MCP client, runtime tool bridge
internal/gateway      adapter interface, Telegram, Discord, generic webhook, allowlist
internal/tui          raw-mode terminal UI, multiline editor, slash commands
internal/server       loopback status page with token auth, embedded UI
internal/evals        recorded fake-provider scenarios and benchmark report
scripts/              demo recorder, eval runner, static checks
docs/                 plan, demo recording, architecture notes
```

## Slices

1. **Core loop**: config, security, store, provider (OpenAI-compatible + mock),
   tools (file, shell, fetch, todo), agent loop with streaming, step limit,
   cancellation, redirect, tool-call logging. CLI `trellis run`.
2. **Growth**: skills (SKILL.md, drafts, versions, matching, feedback), memory
   (facts, files, FTS5 session search, nudge, insights), learning hook after
   complex runs, `trellis skills` commands.
3. **Interface**: raw-mode TUI with multiline input, slash autocomplete,
   history, streaming tool output, interrupt, redirect, slash commands;
   non-interactive `trellis run` flags including `--parallel`.
4. **Reach**: gateway process with Telegram, Discord and generic webhook
   adapters, secret checks, allowlist, shared conversation, voice transcription
   hook; cron parser, scheduler and `trellis cron` commands; subagents with
   depth, count and step budgets.
5. **Extend**: terminal backends (local, Docker, SSH), MCP stdio client,
   `trellis mcp` commands, mock MCP server.
6. **Surface**: `trellis serve` status page with token, embedded single page
   UI, phone-width layout; evals and benchmark; demo recording; docs, CI,
   community files.
7. **Audit**: 20 harsh review rounds, fix every real issue, final QC.

## Rules

- No live network in tests. Fake providers, fake HTTP servers, fake command
  runners, a mock MCP server and real temp directories.
- Tests run under `-race`.
- Nothing borrowed from other agent projects: names, code, text and assets are
  original.
- Slices stay runnable and are pushed to GitHub as they pass.
