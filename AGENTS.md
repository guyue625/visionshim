# AGENTS.md

Go 1.26+ reverse proxy that gives text-only models (DeepSeek, GLM) the ability to
answer questions about images. It intercepts OpenAI/Claude-format requests, sends
any images to a vision-capable model, replaces the image parts with the resulting
text, and forwards a pure-text request upstream.

## Repository
- GitHub: https://github.com/guyue625/visionshim

## Design documents
Read these before making changes:
- `docs/superpowers/specs/2026-08-27-visionshim-design.md` — approved design, including
  the rationale behind every decision. Do not silently deviate from it.

## Commands
```bash
gofmt -w .                              # Format (required after Go changes)
go build -o visionshim .                # Build
go run . --config config.yaml           # Run dev server
go test ./...                           # Run all tests
go test -v -run TestName ./internal/pkg # Run single test
go vet ./...                            # Vet (required before committing)
```

## Config
- Default config path: `config.yaml` (template: `config.yaml.example`)
- `config.yaml` is gitignored; it holds local endpoints and credentials
- `${VAR}` values are expanded from the environment; never commit credentials

## Architecture
Dependency direction is one-way: `proxy` → `shim` → `adapter` / `vision` / `cache`,
all depending on `config`. Keep it that way.

- `internal/config/` — config loading, validation, text-only model matching
- `internal/adapter/` — per-format media location and in-place replacement.
  Knows JSON shapes; must not make network calls.
- `internal/vision/` — turns media bytes into text. Must not know JSON shapes.
- `internal/cache/` — description cache keyed by content hash + model + prompt
- `internal/shim/` — orchestration only; must not touch HTTP
- `internal/proxy/` — HTTP serving, auth, upstream forwarding; must not parse media

`adapter` and `vision` must stay mutually unaware. `shim` is the only place that
knows about both.

## Invariants
These are the load-bearing guarantees. Breaking one is a bug even if tests pass.

- **Lossless forwarding.** Anything other than image parts must reach upstream
  unchanged. When no rewrite is needed, forward the ORIGINAL bytes — never a
  re-serialized body. A request without images must pass through byte-identical.
- **Never be the cause of failure.** Any internal error degrades to transparent
  forwarding or a placeholder, never a 5xx. The only request this service is
  allowed to reject outright is one that fails client authentication.
- **No timeout on upstream forwarding.** Responses may stream for minutes. Set
  only `ReadHeaderTimeout` on the server; never `WriteTimeout`. Vision calls are
  the sole exception and carry their own bounded timeout.
- **Auth covers every route**, including pass-through paths.
- **Failed descriptions are never cached.**

## Code conventions
- Keep changes small and simple (KISS)
- Comments in English only
- Follow `gofmt`; goimports-style import grouping
- Wrap errors with context: `fmt.Errorf("describe image: %w", err)`
- Do not use `log.Fatal`/`log.Fatalf` outside `main.go`; return errors instead
- Shadowed variables use a method suffix: `errStart := server.Start()`
- Wrap defer errors: `defer func() { if err := f.Close(); err != nil { ... } }()`
- Never log credentials, full base64 image payloads, or request bodies at info level
- Tests must not require real network access; use `httptest` and fake `Describer`s
