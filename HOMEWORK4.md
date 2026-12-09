# Fwdays Always-on Agents — Homework 4 (`AX`, `AX Studio`, `alwayson` Pod & AX Task, MAX Scheduler)

Complete local implementation and live verification of **Homework 4** (`Лабораторна робота №4`) on the `abox` KinD cluster upgraded in-place to `feat/ax-studio` (`releases-ax-studio:1.0.8`), with strict host isolation, zero remote GitHub pushes, and zero `study.fwdays.com` submissions.

---

## 1. Architecture Overview

```mermaid
flowchart TB
    subgraph Host["Host (macOS arm64 — Repo-Isolated .local/)"]
        CLI["ax / ax-abox CLI\n(.local/ax/bin)"]
        Studio["AX Studio UI\n(127.0.0.1:18082 --no-open)"]
        KC[".local/kubeconfig-abox\n(host ~/.kube/config untouched)"]
        CLI --> KC
        Studio --> CLI
    end

    subgraph Cluster["abox KinD Cluster (Kubernetes v1.37.0, linux/arm64)"]
        subgraph Flux["flux-system (GitLessOps OCI)"]
            RSIP["ResourceSetInputProvider\nreleases-ax-studio:1.0.8"]
            HR["HelmRelease/alwayson\n(suspended for local Helm)"]
        end

        subgraph GW["agentgateway-system"]
            AGW["agentgateway-external\nHTTP :80 & HTTPS :443\n(agentgateway-https TLS)"]
        end

        subgraph XRayNS["xray"]
            XRay["xray 2.12.0 (2/2)\n/mcp/admin, /mcp/t/alwayson,\n/mcp/t/alwayson-ate"]
            MC["MemoryCell CRDs\n(map-trial-triage-services,\nmem.alwayson, mem.alwayson-ate)"]
            XRay <--> MC
        end

        subgraph AXNS["ax-system"]
            AXS["ax-server (v0.4.0-rc.2)\n4 Controllers: Task, Workspace,\nProfile, ActorHTTP"]
            AXDB["ax-postgres (PG 17)"]
            AXSec["Secrets (ax.io/credential=true)\nalwayson-gemini, alwayson-github,\nalwayson-ate-xray"]
            NP["NetworkPolicy/ax-server\n(denies worker-pool & atenet-egress)"]
            AXS <--> AXDB
            NP -.blocks actors.-> AXS
        end

        subgraph Substrate["ate-system (Agent Substrate 1.0.1)"]
            ATEAPI["ate-api-server & ate-controller"]
            ATELET["atelet DaemonSet\n(/var/lib/ate/image-cache)"]
            Egress["atenet-egress (agentgateway)\nMITM TLS + Header Injection"]
            Router["atenet-router (atunnel)"]
            RustFS["RustFS S3\n(gVisor Checkpoints)"]
            Cred["k8s-credential-provider"]
            Egress --> Cred
            Cred --> AXSec
        end

        subgraph Pool["default (WorkerPool/ax-pool — 2/2 gVisor arm64)"]
            TaskAO["AX Task: alwayson\n(gVisor, debug=true, zero secrets)\nMCPs: xray (HTTPS), k8s (tlsPassthrough), gh"]
            TaskHW4["AX Task: hw4-sandbox\n(Workspace + Gateway + gVisor)"]
        end

        subgraph AlwaysonNS["alwayson (Local Helm Release)"]
            PodAO["Deployment/alwayson\n(ARM64 + CA bundle + /etc/alwayson 0755)\nMCPs: xray, k8s, gh\nMAX: internal/actors + internal/scheduler\nHTTP: /mcp, /api/chat, /api/actors, /api/schedules"]
        end

        CLI --> AXS
        AXS --> ATEAPI
        ATEAPI --> ATELET
        ATELET --> Pool
        ATELET <--> RustFS
        PodAO -->|HTTP /mcp/t/alwayson| XRay
        PodAO -->|internal/actors| AXS
        PodAO -->|internal/scheduler\ncluster-report:<id>| XRay
        TaskAO -->|atunnel -> atenet-egress| Egress
        TaskHW4 -->|atunnel -> atenet-egress| Egress
        Egress -->|Bearer xat_...REDACTED| AGW
        AGW --> XRay
        Egress -->|x-goog-api-key / GitHub Bearer| Ext["generativelanguage.googleapis.com\napi.github.com"]
        TaskAO -.tlsPassthrough :443.-> K8sAPI["kubernetes.default.svc:443"]
    end
```

---

## 2. Host & Secret Safety Verification

- **Zero host side effects:** No `sudo`, no edits to `~/.kube/config`, `~/.bashrc`, `~/.zshrc`, or `~/.ax/`.
- **Host kubeconfig SHA-256 (verified before & after):**
  - Before: `b9230826190f37c03718756a9251a39cb156690a046737eed1c5dbe9b9d1920a` (`current-context: kafka-sre`)
  - After: identical (`kafka-sre-*` clusters untouched).
- **Cluster isolation:** All tooling and state live under `.local/` (gitignored): `.local/kubeconfig-abox`, `.local/bin/{kind,kubectl-ate,tofu}`, `.local/ax/bin/{ax,ax-studio,ax-abox}`, `.local/secrets/`, `.local/logs/`, `.local/pids/`.
- **Secret hygiene:** `GEMINI_API_KEY` was sourced quietly from `/Users/roman/devops/fwdays-alwayson/.env`, `GITHUB_PERSONAL_ACCESS_TOKEN` from `gh auth token`, and `XRAY_ADMIN_TOKEN` from `.local/secrets/xray-admin.token` (`xat_...<REDACTED>`). Zero raw tokens are logged, printed, or committed.

---

## 3. In-Place `abox` Upgrade (`releases-kagent-1.0` → `releases-ax-studio:1.0.8`)

1. Reset worktree to `origin/feat/ax-studio` (`e5ee396`), updated `.gitignore` (`.local/`, `.env`) and `bootstrap/cluster.tf` (`kubeconfig_path = abspath("${path.module}/../.local/kubeconfig-abox")`).
2. Seeded cluster secrets via `bash scripts/seed.sh` (creating `ax-system/ax-postgres`, `agentgateway-system/agentgateway-https`, `ate-system/egress-ca-bundle`, `alwayson/alwayson-{gemini,github,xray}`, and `ax-system/alwayson-{gemini,github,ate-xray}` labeled `ax.io/credential=true`).
3. Patched both `ResourceSetInputProvider/releases-image` and `ResourceSet/releases` in `flux-system` to reconcile `oci://ghcr.io/den-vasyliev/abox/releases-ax-studio` (`1.0.8@sha256:00fa6b035bd...`).
4. Confirmed `agentgateway-external`, `xray` (`2/2`), `substrate` (`v2` with `egress-ca-bundle`), `kagent`, `ax-system/ax-postgres` (`1/1`), `ax-system/ax-server` (`1/1`), and `WorkerPool/ax-pool` (`2/2`, `gvisor-default`, `RESOLVED=True`) all became Ready.
5. Suspended `HelmRelease/alwayson` (`spec.suspend=true`) so Flux never overwrites local Helm deployments from `./alwayson/chart`.

---

## 4. Task 1 — Self-Contained `alwayson/src` & MCP Root-Cause Fixes (Pod + AX Task)

Copied the clean Go source from `hw2-alwayson` into `alwayson/src/`, updated `Makefile` (`ALWAYSON_SRC ?= ./alwayson/src`, `VERSION ?= 0.1.1-hw4`), and resolved every root-cause defect blocking `xray`, `gh`, and `k8s` MCPs across both `Deployment/alwayson` and the `alwayson` AX Task.

### Root-Cause Bugs & Exact Fixes

| # | Area | Root Cause Observed Live | Exact Fix Applied |
|---|---|---|---|
| **1a** | **ARM64 Image Architecture** | Upstream `ghcr.io/triageagent-dev/alwayson@sha256:d351a9f837...` is `linux/amd64`-only. Inside Apple Silicon gVisor, `ax-server` logged: `fork/exec /entrypoint.sh: exec format error`. | Built native `linux/arm64` image (`ghcr.io/triageagent-dev/alwayson:0.1.1-hw4`) via `docker build --platform linux/arm64 --build-context alwayson=./alwayson/src alwayson/image`, loaded into KinD via `kind load docker-image`, and pre-warmed `atelet`'s `/var/lib/ate/image-cache` on both worker nodes using `scripts/ate-load-image.py` (`ghcr.io/triageagent-dev/alwayson@sha256:076f73d3211e0e5ed851e17190c6cd33acc8744b369e299e87d6bdba8d72a328`) so Substrate's digest-pinning requirement is satisfied with zero remote registry pushes. |
| **1b** | **Missing CA Certs in `busybox:1.37-musl`** | `Deployment/alwayson` failed all HTTPS calls to `generativelanguage.googleapis.com` and `api.github.com` with `tls: failed to verify certificate: x509: certificate signed by unknown authority` (unlike the AX Task which mounts `/run/ate/egress-trust-bundle/trust-bundle.pem`). | Added `COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt` in `alwayson/image/Dockerfile`. |
| **1c** | **`/etc/alwayson` Directory Mode (`0644`)** | BuildKit `COPY --chmod=0644 k8s-mcp.toml /etc/alwayson/k8s-mcp.toml` created `/etc/alwayson` as `drw-r--r--` (missing execute/traverse bit). Non-root UID `65532` failed both `kubernetes-mcp-server` startup (`stat /etc/alwayson/conf.d: permission denied` → `EOF`) and `--chat-prompt-seed`. | Added `RUN mkdir -p /etc/alwayson && chmod 0755 /etc/alwayson` before copying config files in `alwayson/image/Dockerfile`. |
| **2** | **`x-ray` Admin Schema & Memory Maps** | `scripts/alwayson-xray.py` sent `"tenants": [name]` (JSON array), but `xray 2.12.0` `/mcp/admin` `agent_create` schema requires `"tenants"` as a comma-separated string (`"tenants": name`). Also defaulted `KUBECONFIG` to `~/.kube/config`, lacked `.local/secrets/xray-admin.token` fallback, and chart omitted explicit `--xray-memory-map`. | Fixed `scripts/alwayson-xray.py` (`"tenants": name`, dynamic free port, readiness wait, `.local/kubeconfig-abox` & `.local/secrets/xray-admin.token` defaults) and `scripts/alwayson-xray.sh`. Passed `--xray-memory-map=mem.alwayson` (Deployment) and `--xray-memory-map=mem.alwayson-ate` (AX Task) in `alwayson/chart/`. |
| **3** | **GitHub (`gh`) MCP Scope** | Upstream hardcoded `AllowOwners: []string{"triageagent-dev"}`, blocking inspection of `google/ax` or `agent-substrate/substrate`. | Preserved configurable `--github-allow-owners` (empty default = unrestricted read-only) in `alwayson/src` and wired `githubAllowOwners: ""` in `alwayson/chart/values.yaml`. |
| **4** | **`k8s` MCP `PinKubeContext` + RBAC** | `PinKubeContext` in `alwayson/src/internal/mcp/server/gateway.go` unconditionally injected `args["context"]` even when `kubernetes-mcp-server:v0.1.3` tool schemas omit `"context"` (single-context kubeconfig in AX Task or in-cluster Pod), causing schema validation failures. `alwayson-cluster-read` ClusterRole also lacked `ate.dev`, Flux, Gateway API, and `xray.triageagent.dev` read permissions. | Added `SchemaHasProperty` and `PinKubeContextForSchema` in `gateway.go` so `"context"` is only injected when the upstream tool's `InputSchema` defines a `context` property (covered by `TestPinKubeContextForSchema`). Expanded `alwayson-cluster-read` in `alwayson/chart/templates/rbac.yaml` with read-only `get/list/watch` on `ate.dev`, `gateway.networking.k8s.io`, `helm.toolkit.fluxcd.io`, `source.toolkit.fluxcd.io`, `kustomize.toolkit.fluxcd.io`, and `xray.triageagent.dev`. Added `task.debug: true` to `alwayson/chart/values.yaml` & `task.yaml`. |

### Live Proof — `Deployment/alwayson` (All 3 MCPs Connected & Verified)

Startup logs from `deploy/alwayson` (`pod/alwayson-8fdcf4ff7-8kndg`):
```json
{"level":"info","component":"mcp-client","server":"xray","serverName":"recall-mcp","serverVersion":"0.1.0","tools":["forget","get_graph_impact","get_graph_node","get_graph_risk","get_graph_stats","get_skill","list_skills","recall","remember","search_graph","search_graph_docs","update_code_graph"],"message":"mcp server connected"}
{"level":"info","component":"mcp-client","server":"k8s","serverName":"kubernetes-mcp-server","tools":["api_resources_list","configuration_view","events_list","namespaces_list","nodes_log","nodes_stats_summary","nodes_top","pods_get","pods_list","pods_list_in_namespace","pods_log","pods_top","projects_list","resources_get","resources_list"],"message":"mcp server connected"}
{"level":"info","component":"mcp-client","server":"gh","serverName":"github-mcp-server","serverVersion":"v2.3.0","tools":["get_commit","get_file_contents","get_label","get_latest_release","get_me",...],"message":"mcp server connected"}
{"level":"info","pipeline":true,"xrayConfigured":true,"xrayConnected":true,"xrayMap":"trial-triage-services","xrayMemoryMap":"mem.alwayson","workspace":"abox","message":"event pipeline"}
{"level":"info","component":"ui","prompt_key":"chat-system-prompt","file":"/etc/alwayson/chat-system-prompt.md","memory_map":"mem.alwayson","message":"synced chat system prompt into x-ray memory"}
```

Live `/api/chat` (`gemini-3-flash-preview`) against `deploy/alwayson`:
- `k8s_resources_list(apiVersion="ate.dev/v1", kind="WorkerPool")` → `ax-pool` (`2/2` ready), `kagent-default` (`1/1` ready).
- `gh_get_latest_release(owner="google", repo="ax")` → `v0.4.0` (published `2026-12-07`).
- `gh_get_file_contents(owner="agent-substrate", repo="substrate")` → 33 root entries (`AGENTS.md`, `manifests/`, etc.).
- `get_services` (`xray`) → `ate-api-server` (tier 1, blast `0.85`), `ate-controller` (tier 1, blast `0.75`), `hw3-demo-api` (tier 1, blast `0.65`).

### Live Proof — `alwayson` AX Task (gVisor Sandbox, Zero Secrets in Container Env)

Verified via `ax ssh alwayson`:
- **Kernel & arch:** `Linux actor 4.19.0-gvisor #1 SMP ... aarch64 GNU/Linux`
- **Container env (zero raw secrets):**
  ```text
  GEMINI_API_KEY=replaced-by-egress
  GITHUB_PERSONAL_ACCESS_TOKEN=replaced-by-egress
  MCP_XRAY_TOKEN=replaced-by-egress
  SSL_CERT_FILE=/run/ate/egress-trust-bundle/trust-bundle.pem
  ```
- **Live `/api/chat` inside the `alwayson` AX Task (`http://127.0.0.1:8090/api/chat`):**
  - `k8s_pods_list_in_namespace(namespace="ax-system")` → `ax-postgres-0`, `ax-server-89d994bf9-gphhs` (`Running`) via `tlsPassthrough` to `kubernetes.default.svc.cluster.local:443` + schema-guarded `PinKubeContext`.
  - `k8s_resources_list(apiVersion="ate.dev/v1", kind="WorkerPool")` → `ax-pool` (`2/2`), `kagent-default` (`1/1`).
  - `gh_get_latest_release(google/ax)` → `v0.4.0` (`atenet-egress` injected `ax-system/alwayson-github`).
  - `gh_get_file_contents(agent-substrate/substrate)` → `.agents/`, `AGENTS.md`, `api/`, `pkg/`, `cmd/`, `internal/`, `README.md`.
  - `xray_remember` + `xray_recall` → saved and recalled `mem.alwayson-ate//memory/20261209T104357.665Z-hw4-verification.md` over HTTPS via `agentgateway-external` with `atenet-egress` injecting `ax-system/alwayson-ate-xray` (`xat_...<REDACTED>`).
- **Graceful `NetworkPolicy/ax-server` handling inside AX Task:**
  `GET http://127.0.0.1:8090/api/actors` returns HTTP `200` with:
  ```json
  {"actors":[],"atespace":"default","available":false,"note":"ax-server unreachable at http://ax-server.ax-system.svc.cluster.local:8080 (blocked by NetworkPolicy/ax-server when running inside an AX worker sandbox, or ax CLI unavailable): ...","total":0}
  ```

---

## 5. Task 2 — Isolated `AX` CLI & `AX Studio`

Updated `scripts/ax.sh` to install `ax v0.4.0-rc.2`, `ax-studio v0.4.0-rc.2`, and the `ax-abox` wrapper strictly into `.local/ax/bin/` (with SHA-256 checksum verification, zero writes to `~/.ax` or `~/.bashrc`), using `--no-open` and isolated port `18082` (`AX_STUDIO_PORT=18082`).

### Live Verification Outputs

- **`GET http://127.0.0.1:18082/healthz`:**
  `HTTP/1.1 200 OK` — `{"status":"ok"}`
- **`GET /api/bootstrap` (issues session cookie + CSRF token):**
  ```json
  {
    "axBinary": "/Users/roman/orca/workspaces/fwdays-abox/hw4-ax-studio/.local/ax/bin/ax-abox",
    "axNamespace": "ax-system",
    "kubeconfig": "/Users/roman/orca/workspaces/fwdays-abox/hw4-ax-studio/.local/kubeconfig-abox",
    "os": "darwin",
    "studioVersion": "v0.4.0-rc.2",
    "version": "v1alpha1"
  }
  ```
- **`GET /api/env/status`:**
  ```json
  {
    "local": {
      "name": "abox",
      "state": "Running",
      "kubeContext": "kind-abox",
      "substrateStatus": "ate-api-server (2/2 available)",
      "axStatus": "ax-server (1/1 available in ax-system)",
      "access": "ok"
    },
    "currentContext": "kind-abox"
  }
  ```
- **`GET /api/tasks`:** Lists both active AX Tasks (`alwayson` and `hw4-sandbox`) with `Ready=True (TaskRunning)` and `WorkspaceReady=True`.
- **`GET /api/tasks/logs?name=hw4-sandbox&atespace=default`:** Streams live gVisor sandbox logs (note: `ax v0.4.0-rc.2` CLI has no `ax logs` subcommand; logs are accessed via AX Studio `/api/tasks/logs` or `kubectl ate logs actor <name>`).

---

## 6. Task 3 — Sample Sandbox (`hw4/sample-sandbox.yaml`) & AX Controllers Deep Dive

Created `hw4/sample-sandbox.yaml` defining:
- `Workspace/hw4-sandbox-ws` (`atespace: default`)
- `Gateway/hw4-sandbox-gw` allowing HTTPS only to `api.github.com` with `replaceHeaders` (`Authorization: Bearer <ate-secret://k8s.io/default/ax-system/alwayson-github/GITHUB_PERSONAL_ACCESS_TOKEN>`)
- `Task/hw4-sandbox` (`spec.debug: true`, digest-pinned `docker.io/curlimages/curl@sha256:94e9e444bcba979c2ea12e27ae39bee4cd10bc7041a472c4727a558e213744e6`)

### Live Sandbox Lifecycle Proof

1. **Apply & Resume:**
   ```text
   workspace.ax.io/hw4-sandbox-ws created
   gateway.ax.io/hw4-sandbox-gw created
   task.ax.io/hw4-sandbox created
   task.ax.io/hw4-sandbox resumed
   ```
2. **Inspect (`ax get` / `ax describe`):**
   - `hw4-sandbox-ws`: `PHASE=Ready`
   - `hw4-sandbox-gw`: `EGRESS-RULES=1` (`https: api.github.com`)
   - `hw4-sandbox`: `STATE=Running`, `ACTOR=hw4-sandbox`, `Template=default/ax-6f789a2e96174ee8`, `Workspace=hw4-sandbox-ws path=/workspace`
3. **Zero-Secret Credential Injection & Egress Enforcement (`ax ssh hw4-sandbox`):**
   - Container env holds only `GITHUB_PERSONAL_ACCESS_TOKEN=replaced-by-egress` and `SSL_CERT_FILE=/run/ate/egress-trust-bundle/trust-bundle.pem`.
   - **Allowed host (unauthenticated):** `curl -fsS https://api.github.com/repos/google/ax` → `200 OK`; `/rate_limit` without `Authorization` header returns `core.limit: 60`.
   - **Out-of-sandbox credential injection:** `curl -fsS -H "Authorization: Bearer replaced-by-egress" https://api.github.com/rate_limit` → `atenet-egress` intercepts TLS via `egress-mitm-ca-pool`, replaces the placeholder header with `ax-system/alwayson-github`, and GitHub returns **`core.limit: 5000` (`remaining: 4979`)**!
   - **Disallowed host blocked:** `curl https://example.com` → `curl: (6) Could not resolve host: example.com` (enforced by `atunnel` `--dns-egress-policy=enforce-in-atunnel` + `atenet-egress` default-deny).
4. **Suspend (gVisor Checkpoint to RustFS) → Resume (`/workspace` State Persistence):**
   - Wrote `hw4-checkpoint-token-2026` to `/workspace/hw4-state.txt`.
   - `ax suspend task hw4-sandbox` → `STATE=Suspended` (`Ready=False, Reason=Suspended, Actor is suspended`).
   - `ax resume task hw4-sandbox` → restored in **46 ms** (`10:45:46.560Z` → `10:45:46.606Z Actor restored`, logged as `workspace already initialized; skipping maiden run setup` in `kubectl ate logs actor hw4-sandbox`).
   - Verified `/workspace/hw4-state.txt` still contained `hw4-checkpoint-token-2026` and `/workspace/boot.log` preserved both boot entries (`10:45:38Z` and `10:45:46Z`).
5. **Underlying Kubernetes & Substrate Inspection (`kubectl` + `kubectl ate`):**
   - Kubernetes `ate.dev/v1` CRDs: `WorkerPool` (`default/ax-pool` `2/2`, `kagent/kagent-default` `1/1`), `SandboxConfig` (`gvisor-default`), `CSIDriverConfig`.
   - Substrate `ateapi` objects (`kubectl ate get worker`, `actor`, `actor-template`, `egress-policy`):
     - `alwayson`: `ACTOR_STATE_RUNNING`, worker `default/ax-pool-6686f859f-65574` (`10.244.2.16`), golden snapshot tag `bafc3bf4-8eed-467a-82dd-cd706e195e70`.
     - `hw4-sandbox`: `ACTOR_STATE_RUNNING`, golden snapshot tag `02bdd223-2c5c-4491-b5c2-136568440058`, egress policy `1` rule.

### AX's 4 Controllers & Agent Substrate Architecture

AX (`ax-server`) decouples high-frequency agent lifecycle state from Kubernetes `etcd` (storing AX resources in `ax-postgres`) and reconciles them onto Agent Substrate (`ateapi`) through four core controllers:

1. **`Task` Controller:** Reconciles declarative `ax.io/v1alpha1` `Task` specs into Substrate `Actor` lifecycle transitions (`Created` → `Running` ↔ `Suspended` → `Deleted`), binds the task's `Workspace` and `Gateway` egress policy, triggers `ax-runner` command execution over `ActorHTTP`, and updates `Ready` / `WorkspaceReady` conditions.
2. **`Workspace` Controller:** Reconciles `Workspace` resources (`durable_dir` mounted at `/workspace`), orchestrates one-time maiden setup (Git repository clones, MCP server definitions, setup commands), and marks `WorkspaceReady=True` so subsequent suspend/resume cycles skip setup (`workspace already initialized; skipping maiden run setup`).
3. **`Profile` Controller:** Translates `spec.profile` (digest-pinned container image, resource limits, injected `ax-runner-volume` image `/opt/ax/ax-runner`, trust bundles) into immutable, content-addressed Substrate `ActorTemplate` objects (`default/ax-<hash>`) with pre-warmed golden snapshots so actors boot and restore in tens of milliseconds.
4. **`ActorHTTP` Controller (Router / Runner Bridge):** Manages authenticated HTTP/tunnel communication through `atenet-router` (`atunnel` mTLS via `podidentity.podcert.ate.dev`) to each actor's in-sandbox `ax-runner` (`port 80` probe/guest server + `127.0.0.1:8099` metadata server), powering task command push, readiness probes, log streaming, and interactive `ax ssh` sessions when `spec.debug: true`.

---

## 7. MAX Bonus — AX Actor Management & Durable Task Scheduler

Extended `alwayson/src` cleanly with full unit test coverage (`cd alwayson/src && go test ./...` — **100% passing across all 19 tested packages**):

- **`internal/actors` (`--ax-server` / `AX_SERVER`):** Wraps `/usr/local/bin/ax` to expose internal MCP tools `list_actors`, `get_actor`, `create_actor`, and `control_actor` (`suspend` | `resume` | `delete`) plus `GET /api/actors`. Gracefully reports `available: false` with an informative `NetworkPolicy/ax-server` note inside worker sandboxes instead of crashing.
- **`internal/scheduler`:** Durable in-process scheduler backed by `x-ray` memory (`project=alwayson-scheduler`, reloading persisted jobs on restart). Exposes `schedule_task`, `list_scheduled_tasks`, and `cancel_scheduled_task` MCP tools plus `GET /api/schedules` and `POST /api/schedules`.
- **`cluster_report` Execution Pipeline:** Gathers live Kubernetes Nodes/Pods/Warnings, buffered `Events`, `Issues`, cached `Services`, and active `AX` actors via `ActorManager`; synthesizes a structured Markdown report using Gemini (`gemini-3-flash-preview`, with deterministic Markdown fallback on 429/errors); persists the report to `x-ray` memory (`MemoryCell` keyed `cluster-report:<id>`); and records `completed_at`, `synthesis_mode`, `report_key`, and `report_preview` in `/api/schedules`.
- **System Prompts:** Updated both `alwayson/src/docs/chat-system-prompt.md` (seeded into `mem.alwayson`) and `FallbackPrompt` in `internal/chat/chat.go`.

### Live End-to-End MAX Proof

1. **Live Chat (`POST /api/chat`):** Prompt `"List current AX actors and schedule a cluster report in 5 min"`:
   - Tool calls emitted by `gemini-3-flash-preview`:
     - `list_actors()` → found `alwayson` (`Running`)
     - `schedule_task(delay="5m", kind="cluster_report", name="cluster-report-5m")` → created `sched-1796813017-1` (persisted as `MemoryCell/n-9a7e7f7446ec9e83d574d3ddb69cec`).
2. **Live Firing Scheduled Cluster Report (`sched-1796813020-2`, `delay="15s"`):**
   - Scheduled at `2026-12-09T10:43:40Z`, fired at `10:43:58Z`, completed at `10:44:12Z` (`synthesis_mode: "gemini:gemini-3-flash-preview"`, `report_key: "cluster-report:sched-1796813020-2"`).
   - Persisted to `x-ray` as Kubernetes `MemoryCell/n-e713972ec3d0a8b964cb986657b3c1` (`title: "Cluster Report: hw4-live-cluster-report (sched-1796813020-2)"`).
   - Verified via live `/api/chat` calling `xray_recall(query="cluster-report:sched-1796813020-2")` → returned QN `mem.alwayson//memory/20261209T104409.390Z-cluster-report-hw4-live-cluster-report-s.md` with exact live counts (`3/3 nodes ready`, `48/49 pods healthy`, `hw3-demo-api` `ImagePullBackOff`, `5 open critical issues`).

---

## 8. Optional Codelab Notes — *Agent Substrate in a Nutshell*

Key architectural takeaways from [`codelabs.developers.google.com/codelabs/agent-substrate-nutshell`](https://codelabs.developers.google.com/codelabs/agent-substrate-nutshell) mapped directly to what we ran in `abox`:

1. **Solving the Stateful Agent Dilemma:** Agents spend ~90–95% of wall-clock time waiting on LLM tokens, tool I/O, or humans. Running one dedicated sandboxed Pod per session wastes cluster RAM/CPU, while running untrusted agent code in standard containers risks the host kernel.
2. **Decoupling Actors from Pods:** Agent Substrate schedules lightweight **Actors** onto warm, multi-tenant **WorkerPool** Pods (`ateworker-gvisor`), using a dedicated PostgreSQL-backed control plane (`ate-api-server`) + node daemon (`atelet`) so rapid actor wake/sleep cycles never overload Kubernetes `etcd` or `kube-scheduler`.
3. **Sub-Second Freeze & Restore:** `gVisor` user-space kernel isolation + RAM/filesystem checkpoints in S3-compatible object storage (`RustFS` in `abox`) let idle agents hibernate to zero compute and restore in ~46 ms (verified in Task 3 above).
4. **Zero-Secret Egress Boundary:** Actors hold zero API keys or bearer tokens in their environment or filesystem. Every outbound connection traverses `atunnel` → `atenet-egress` (`agentgateway`), which enforces hostname allowlists and injects short-lived or secret-backed credentials outside the sandbox (`egress-mitm-ca-pool` + `k8s-credential-provider`).

---

## 9. Automation Runner (`scripts/run-hw4.sh`)

```bash
./scripts/run-hw4.sh up      # Seed secrets, mint x-ray keys, build/load ARM64 image, deploy alwayson + hw4-sandbox
./scripts/run-hw4.sh start   # Start isolated AX Studio (:18082) + alwayson UI/MCP port-forward (:18090)
./scripts/run-hw4.sh verify  # Verify deploy/alwayson, alwayson AX Task, hw4-sandbox egress, and AX Studio
./scripts/run-hw4.sh studio  # Launch or restart isolated AX Studio only (:18082)
./scripts/run-hw4.sh stop    # Stop local port-forwards & AX Studio while keeping abox cluster healthy
./scripts/run-hw4.sh clean   # Stop local processes and delete hw4-sandbox Task/Gateway/Workspace
```
