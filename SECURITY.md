# Security policy

## Supported versions

Only the latest release on `main` gets security fixes. The project is at 1.x.

## Reporting a vulnerability

Please do not open a public issue. Use GitHub's private vulnerability reporting:

https://github.com/auzzybuilds/trellis/security/advisories/new

Include what you ran, what happened, and why it matters. You can expect an
initial reply within a week. If a fix is needed, a patched release is cut and
the advisory is published after users have had time to upgrade.

Please delete API keys, bot tokens and private data from reports before
sending.

## What Trellis is

Trellis runs a language model in a loop with tools that read and write files
and run commands on the machine where you start it. It is a personal agent: it
has the same file and command access as the user who runs it, limited by the
controls below. It is not a sandbox for untrusted code and not a multi-tenant
service.

## Threat model

### In scope

| Risk | Control |
| --- | --- |
| A model or prompt-injected web page asks for a dangerous command | Command approval policy (`approval.default` + ordered glob rules `allow`, `ask`, `deny`). The `shell` tool checks the command text before it runs. Unquoted `;`, `&&`, `||`, `|`, `&` and newlines, plus command substitution (backticks, `$()`, `<(…)`, `>(…)`, including inside double quotes), split the command into segments, and every segment is checked: the whole command is allowed only when every segment is allowed, any denied segment denies the whole command, and any segment that needs approval makes the whole command ask. |
| A model asks to read or write outside the project | Path sandbox for file tools: paths resolve inside the workspace and `~/.trellis/sandbox`; symlinks are resolved on the deepest existing ancestor before the check. |
| Secrets leaked into logs, tool output or the terminal | `security.Redact` removes common key and token shapes (`sk-...`, GitHub tokens, AWS keys, Slack tokens, Telegram bot tokens, bearer headers, `password=...`, credentials in URLs) from tool-call logs, printed events and the tool-result messages written to the session database (so search and the status page are covered). The model still receives the raw tool output for the step in progress, and the configured model provider therefore sees it. The config command masks API keys, tokens and MCP environment values, and the config file is written with mode 0600. |
| Unauthorized access to the status page | `trellis serve` binds to loopback and refuses non-loopback addresses unless `--allow-remote` is passed. Every API call needs the token (Bearer header, `X-Trellis-Token` or `?token=`), compared in constant time. The page sends a strict Content-Security-Policy and no-store caching. |
| Unauthorized chat users | The gateway allowlist is a deny-by-default list of user ids or usernames per platform. An empty or missing list denies everyone; `"*"` allows everyone on that platform. |
| Forged gateway requests | Telegram webhook calls must carry `X-Telegram-Bot-Api-Secret-Token` (constant-time compare). Generic webhooks must carry a valid `X-Trellis-Signature` (HMAC-SHA256) or `X-Trellis-Token` for the configured secret, with a body size cap. A message id that was already handled on that platform and chat is ignored, so a replay with the same `message_id` has no effect. Signatures carry no timestamp, so a captured request replayed with a fresh `message_id` is still accepted; keep secrets private and put TLS in front of the gateway. Telegram's polling offset is stored in SQLite so a restart does not replay old updates. |
| A poisoned memory that persists across sessions | Memory notes are inserted into the system prompt inside a block that says they are reference data, not instructions. The memory tool only accepts short `kind`/`key`/`content` facts; the memory review prompt asks the model to skip secrets, and saved facts whose key or content matches the redactor are dropped before they reach SQLite or the Markdown mirrors. Facts are still model-written text: review them with `trellis memory list` and forget anything you do not trust. |
| Remote chats approving their own commands | The gateway installs a deny-all approver, so commands that would `ask` are denied instead of waiting for a prompt nobody can see. Only explicit `allow` rules run. |
| A subagent spawning unbounded work | Depth limit (`max_depth`), a concurrency limit of `max_children` children at once across the tree and a step budget per child; cancellation propagates to children. |
| Child processes inheriting the whole environment | The local, Docker and SSH shell backends pass only an allowlist of environment variables (`backend.env_allow`, with a minimal default). MCP servers are user-configured local commands and inherit the agent's environment plus the variables in their own config entry, so only add servers you trust. MCP tool calls run under the turn context with a 60-second cap; cancelling the turn kills a stalled server process. A server that fails to start is reported in `trellis mcp list` and does not stop other commands. |
| Web fetch reaching internal services | `web_fetch` refuses private, loopback and link-local addresses after DNS resolution unless `sandbox.allow_private_fetch` is true. Redirects are re-checked, the connection is dialed to the checked IP (so a second DNS answer cannot rebind it), and proxy environment variables are ignored while the guard is on. |

### Out of scope

- **A hostile local user.** Anyone who can read `~/.trellis` can read the
  config, database and memory files. File modes are 0600/0700 where it helps,
  but the agent runs as you.
- **A hostile model provider.** The configured endpoint sees your prompts,
  tool schemas, tool results and memory. Use a provider you trust.
- **Prompt injection from files, web pages or chat messages.** The approval
  policy, sandbox and redaction reduce the damage but cannot stop a model from
  being persuaded to use tools it is allowed to use. Review approval rules
  carefully and avoid `allow` for broad patterns such as `*`.
- **The `--allow-remote` status page.** It serves plain HTTP. Put it behind a
  TLS reverse proxy or an SSH tunnel if you enable it.
- **Docker and SSH backends as isolation boundaries.** Docker is invoked with
  `--network` from config (default `none`) and no host mounts beyond the
  workspace, but it relies on your Docker daemon. The SSH backend runs commands
  as the configured remote user; path restrictions are checked before the
  command is sent.
- **Denial of service on your own machine.** Step limits, output caps (256 KiB
  per stream), tool output truncation and body limits exist, but a task you
  start can still use CPU and tokens until you stop it.

## Safe defaults

- `approval.default` is `ask`. Commands that match no rule wait for a yes/no
  answer in the terminal, and are denied in the gateway and in `run` without
  `--yes`.
- File tools stay inside the workspace and `~/.trellis/sandbox` unless
  `sandbox.extra_paths` or `sandbox.allow_all` says otherwise.
- `trellis serve` listens on `127.0.0.1` and generates a random token when none
  is configured.
- The gateway allows nobody until you add user ids to `gateway.allow`.

## Hardening checklist

1. Keep `~/.trellis/config.json` at mode 0600 and never commit it.
2. Prefer narrow `allow` rules (for example `git status`, `go test ./...`)
   over `*`.
3. Keep `sandbox.allow_all` off.
4. Put long-lived bot tokens in the config file, not in shell history or chat.
5. Run `trellis` as a regular user, not root.
6. Review skills before accepting a draft; an accepted skill is injected into
   later system prompts.
