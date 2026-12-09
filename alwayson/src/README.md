# alwayson

## Fwdays Always-on Agents — Lab 2 Submission

This repository contains the completed Fwdays Academy Certificate Lab 2 solution (see [HOMEWORK2.md](HOMEWORK2.md) for the full runbook and verification checklist):

- **Task 1 — Local Always-On Stack (`alwayson` + `x-ray` + isolated `kind`):**
  - Isolated `kind` cluster `fwdays-hw2` (dedicated kubeconfig `.local/kubeconfig-fwdays-hw2`, leaving existing clusters and `~/.kube/config` untouched) running the `ate-system/ate-controller` failure scenario ([hw2/ate-controller.yaml](hw2/ate-controller.yaml)) with broken tag `ghcr.io/agent-substrate/substrate/atecontroller:v0.4.1`.
  - Local `x-ray` MCP server serving the seeded `trial-triage-services` service catalog ([hw2/trial-triage-services.json](hw2/trial-triage-services.json): `ate-controller` blast radius `0.75`, `ate-api-server` blast radius `0.85`) and `session` memory map, backed by zero-dependency local embeddings ([scripts/local-embedder.mjs](scripts/local-embedder.mjs)).
  - One-command lifecycle and verification runner: `./scripts/run-hw2.sh up` (or `start`), `./scripts/run-hw2.sh verify`, `./scripts/run-hw2.sh stop`, `./scripts/run-hw2.sh clean`.
- **Task 2 — Read-Only `k8s` & `github` MCP + Verified `atecontroller` Triage:**
  - Read-only `k8s` MCP (`kubernetes-mcp-server` with [mcp/k8s.toml](mcp/k8s.toml) pinned to `.local/kubeconfig-fwdays-hw2`) and read-only `github` MCP (`github-mcp-server stdio --read-only`, dynamically sourcing `GITHUB_PERSONAL_ACCESS_TOKEN` from `gh auth token`).
  - Added the configurable `--github-allow-owners` flag ([cmd/alwayson/main.go](cmd/alwayson/main.go), [internal/config/config.go](internal/config/config.go), [internal/mcp/server/gateway.go](internal/mcp/server/gateway.go), [docs/flags.md](docs/flags.md)) defaulting to unrestricted read-only access instead of hardcoding `triageagent-dev`, fixing the lecture's `triageagent-dev`-only `404` / 8-turn exhaustion when triaging `agent-substrate/substrate`.
  - **Verified live Gemini (`gemini-3-flash-preview`) `/api/chat` trajectory:**
    1. `k8s_pods_list_in_namespace` (`namespace: "ate-system"`)
    2. `k8s_events_list` (`namespace: "ate-system"`)
    3. `github_get_latest_release` (`owner: "agent-substrate", repo: "substrate"`)
    4. `github_get_release_by_tag` (`owner: "agent-substrate", repo: "substrate", tag: "v0.4.1"`)
    5. `github_list_tags` (`owner: "agent-substrate", repo: "substrate", perPage: 30`)
    - Confirmed `ate-controller` fails with `ErrImagePull`/`ImagePullBackOff` because `v0.4.1` does not exist in `agent-substrate/substrate` (releases skip `v0.4.0` -> `v0.5.0`, returning HTTP 404 on GHCR), and identified **`ghcr.io/agent-substrate/substrate/atecontroller:v1.0.1`** as the valid latest stable image tag (with `v1.1.0-rc.1` as latest RC).

---

alwayson is a Kubernetes Events controller that turns cluster Warnings into issues, remembers them in [x-ray](https://github.com/triageagent-dev/x-ray), and keeps a live view of the workspace.

It watches `events.k8s.io/v1` Events, matches them to services in an x-ray service map, opens issues, and asks Gemini (`gemini-decision-1` via the Decisions API) to confirm or adjust severity. A reflection loop reviews the workspace on a schedule and whenever issue status changes. The same process serves an MCP server and a read-only web UI: service graph, events, issues, usage, chat (Gemini 3 Flash), and voice (Gemini 3.8 Live). Per-model usage caps are enforced and persisted in x-ray memory.

Configuration is flags-only. Logs go through [zerolog](https://github.com/rs/zerolog).

## Requirements

- Go 1.27 or later
- A kubeconfig context that can reach the target cluster, or an in-cluster ServiceAccount
- For decisions, reflection, chat and voice: Gemini auth (`GEMINI_API_KEY` or application-default credentials)
- For ingest, memory and the service graph: a running [x-ray](https://github.com/triageagent-dev/x-ray) MCP server

## Build

```bash
make tidy
make build          # writes a trimmed, stripped bin/alwayson
make test
make vet
```

`make build` uses `-trimpath -ldflags="-s -w"` so the binary is about a third smaller, with no change in behaviour. To keep symbols: `make build LDFLAGS='-X github.com/triageagent-dev/alwayson/internal/version.Version=dev'`.

Run `./bin/alwayson`, not `cmd/alwayson/alwayson` (that path is a stale local binary and is not built by `make`).

## Quick start

Watch Events with Gemini decisions, x-ray memory, reflection, MCP and the UI:

```bash
./bin/alwayson \
  --gemini \
  --mcp-listen :8091 \
  --mcp-server=xray=http://127.0.0.1:8084 \
  --xray-map=trial-triage-services \
  --log-level debug
```

- UI: `http://localhost:8091/`
- MCP: `http://localhost:8091/mcp`
- Optional caps: `--model-limit 'gemini-3.8-flash=rpm:10,rpd:500'`

`--kubeconfig` defaults to `$KUBECONFIG` or `~/.kube/config`. `--context` defaults to the current context. SIGINT and SIGTERM stop the informer cleanly.

The reflection system prompt lives in the x-ray `session` map (`memory_key=prompt:reflection-system-prompt`). Seed it once with `--reflection-prompt-seed=docs/reflection-system-prompt.md` if it is missing. Chat and voice use `prompt:chat-system-prompt` the same way (`--chat-prompt-seed=docs/chat-system-prompt.md`).

Do not point this agent at a production cluster unless you explicitly mean to.

## Docs and skills

- [docs/always-on.html](docs/always-on.html) — how this agent was built, as a slide-style chat replay (open in a browser)
- [docs/flags.md](docs/flags.md) — complete flag reference
- [docs/ui-conventions.md](docs/ui-conventions.md) — plain ES-module UI rules
- [docs/reflection-system-prompt.md](docs/reflection-system-prompt.md) and [docs/chat-system-prompt.md](docs/chat-system-prompt.md) — seed prompts
- [skills/](skills/) — how this agent was built, step by step, from the original prompts

## Layout

```
cmd/alwayson/          entrypoint, flags, signal handling
internal/controller/   SharedInformerFactory + Event handlers, dedup
internal/analyzer/     ingest, decision loop, announcer, rule gate
internal/issue/        in-memory issue store and severity clamp
internal/reflection/   reflection loop, schedule, issue-change hook
internal/rules/        temporary event rules created by reflection
internal/xray/         x-ray MCP client (search, remember, recall)
internal/gemini/       Gemini client (Decisions API + GenerateContent)
internal/llm/          per-call timeouts and retries for reflection/chat
internal/mcp/          upstream MCP client and alwayson MCP server
internal/observe/      event buffer and service cache
internal/usage/        per-model usage caps, persisted to x-ray
internal/ui/           embedded web UI, chat, and voice proxy
internal/config/       flag definitions
docs/                  flags, prompts, UI conventions
skills/                step-by-step build guide
```

## Docker

```bash
make docker
docker run --rm -v "$HOME/.kube/config":/kube/config:ro alwayson \
  --kubeconfig=/kube/config --context=your-context
```
