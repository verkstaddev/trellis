# Contributing to Trellis

Thanks for taking a look. Trellis is a small, dependency-light Go project. Bug
fixes, tests, docs and focused features are all welcome.

## Before you start

- Open an issue for anything larger than a bug fix, so the design can be agreed
  on first.
- Security problems go through the private link in [SECURITY.md](SECURITY.md),
  not the public issue tracker.

## Development setup

You need Go 1.22 or newer. CGO is not needed: SQLite is pure Go. On macOS 26
(Tahoe) and newer, use Go 1.24 or newer to build or test: Go 1.22 binaries are
rejected there with `missing LC_UUID load command`.

```sh
git clone https://github.com/verkstaddev/trellis.git
cd trellis
go build ./...
go test -race ./...
go run ./cmd/trellis eval
```

The binary is `./cmd/trellis`. `./cmd/mock-mcp` is a small stdio MCP server used
in tests and examples.

## Ground rules

- **No live network in tests.** Use the mock provider, `httptest` servers, fake
  command runners, the mock MCP server and `t.TempDir()`.
- **Keep dependencies small.** Standard library first. A new dependency needs a
  clear reason in the pull request.
- **Tests run under `-race`.** Anything that touches shared state needs a test
  that passes the race detector.
- **Platforms.** Linux, macOS and Windows are supported. Use `filepath`, avoid
  unix-only syscalls outside build-tagged files (`proc_unix.go`,
  `proc_windows.go`), and skip tests that need tools the host may not have.
- **No secrets in logs or output.** Run anything user- or model-visible through
  the redaction helpers where tool output is logged.

## Checks to run before opening a pull request

```sh
gofmt -l .
go vet ./...
go test -race -count=1 ./...
```

CI runs the same checks plus builds for Linux, macOS and Windows and a
`staticcheck` pass.

## Style

- Small packages, plain Go, short comments that explain why.
- Errors carry context: `fmt.Errorf("read config: %w", err)`.
- User-facing text is plain English, no hype.
- Commit messages: a short imperative summary line, then what changed and why.

## Areas that need help

- More messaging adapters (the `gateway.Adapter` interface is small).
- A Docker or SSH end-to-end run in CI where the tools are available.
- Scenario ideas for `trellis eval` that stay deterministic and portable.

By contributing you agree that your work is released under the MIT license in
[LICENSE](LICENSE).
