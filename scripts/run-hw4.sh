#!/usr/bin/env bash
# Homework 4 runner for abox + AX Studio + alwayson (Pod & AX Task) + MAX scheduler.
# Strictly isolated to $REPO_ROOT/.local/; never modifies ~/.kube/config, ~/.ax, or shell profiles.
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
export KUBECONFIG="${KUBECONFIG:-$REPO_ROOT/.local/kubeconfig-abox}"
export PATH="$REPO_ROOT/.local/bin:$REPO_ROOT/.local/ax/bin:$PATH"

CLUSTER="${CLUSTER:-abox}"
IMAGE_TAG="${IMAGE_TAG:-0.1.1-hw4}"
IMAGE_REPO="${IMAGE_REPO:-ghcr.io/triageagent-dev/alwayson}"
IMAGE_LOCAL="${IMAGE_REPO}:${IMAGE_TAG}"
AX_STUDIO_PORT="${AX_STUDIO_PORT:-18082}"
ALWAYSON_LOCAL_PORT="${ALWAYSON_LOCAL_PORT:-18090}"
ENV_FILE="${ALWAYSON_ENV_FILE:-/Users/roman/devops/fwdays-alwayson/.env}"

PID_DIR="$REPO_ROOT/.local/pids"
LOG_DIR="$REPO_ROOT/.local/logs"
mkdir -p "$PID_DIR" "$LOG_DIR"

log() { echo "[$(date '+%H:%M:%S')] run-hw4: $*"; }

load_secrets_quietly() {
  if [ -z "${GEMINI_API_KEY:-}" ]; then
    if [ -r "$REPO_ROOT/.env" ]; then
      set -a
      # shellcheck disable=SC1091
      source "$REPO_ROOT/.env"
      set +a
    elif [ -r "$ENV_FILE" ]; then
      set -a
      # shellcheck disable=SC1091
      source "$ENV_FILE"
      set +a
    fi
  fi
  if [ -z "${GITHUB_PERSONAL_ACCESS_TOKEN:-}" ] && command -v gh >/dev/null 2>&1; then
    GITHUB_PERSONAL_ACCESS_TOKEN="$(gh auth token 2>/dev/null || true)"
    export GITHUB_PERSONAL_ACCESS_TOKEN
  fi
  if [ -z "${XRAY_ADMIN_TOKEN:-}" ] && [ -r "$REPO_ROOT/.local/secrets/xray-admin.token" ]; then
    XRAY_ADMIN_TOKEN="$(tr -d '\r\n' < "$REPO_ROOT/.local/secrets/xray-admin.token")"
    export XRAY_ADMIN_TOKEN
  fi
}

stop_pidfile() {
  local pf="$1" label="$2"
  if [ -f "$pf" ]; then
    local pid
    pid="$(cat "$pf" 2>/dev/null || true)"
    if [ -n "$pid" ] && kill -0 "$pid" 2>/dev/null; then
      kill "$pid" 2>/dev/null || true
      sleep 0.5
      kill -9 "$pid" 2>/dev/null || true
      log "stopped $label (pid $pid)"
    fi
    rm -f "$pf"
  fi
}

cmd_up() {
  log "checking cluster connectivity ($KUBECONFIG)"
  kubectl get nodes >/dev/null

  load_secrets_quietly

  log "seeding Secrets into abox"
  bash "$REPO_ROOT/scripts/seed.sh"

  log "ensuring Flux tracks releases-ax-studio"
  kubectl -n flux-system patch resourcesetinputprovider releases-image --type=merge \
    -p '{"spec":{"url":"oci://ghcr.io/den-vasyliev/abox/releases-ax-studio","filter":{"includeTag":"^\\d+\\.\\d+\\.\\d+$","limit":1}}}' >/dev/null || true
  kubectl -n alwayson patch helmrelease alwayson --type=merge -p '{"spec":{"suspend":true}}' >/dev/null 2>&1 || true

  log "installing isolated AX CLI & Studio into .local/ax/bin"
  AX_INSTALL_ONLY=1 bash "$REPO_ROOT/scripts/ax.sh"

  log "minting x-ray tenant keys for alwayson & alwayson-ate"
  bash "$REPO_ROOT/scripts/alwayson-xray.sh"

  log "building native linux/arm64 alwayson image ($IMAGE_LOCAL)"
  docker build --platform linux/arm64 \
    --build-context "alwayson=$REPO_ROOT/alwayson/src" \
    -t "$IMAGE_LOCAL" \
    "$REPO_ROOT/alwayson/image"

  log "loading image into KinD ($CLUSTER) and atelet image-cache"
  kind load docker-image "$IMAGE_LOCAL" --name "$CLUSTER"
  local pinned_ref
  pinned_ref="$(python3 "$REPO_ROOT/scripts/ate-load-image.py" "$IMAGE_LOCAL" "$CLUSTER")"
  echo "$pinned_ref" > "$REPO_ROOT/.local/alwayson-task-image.ref"
  log "atelet cached digest ref: $pinned_ref"

  log "deploying alwayson Helm chart (Pod + AX Task)"
  helm upgrade --install alwayson "$REPO_ROOT/alwayson/chart" \
    -n alwayson --create-namespace --force-conflicts \
    --set "image.repository=$IMAGE_REPO" \
    --set "image.tag=$IMAGE_TAG" \
    --set "task.image=$pinned_ref" \
    --wait --timeout 5m

  kubectl -n alwayson rollout restart deploy/alwayson
  kubectl -n alwayson rollout status deploy/alwayson --timeout=3m

  log "applying Task 3 sample sandbox (hw4/sample-sandbox.yaml)"
  ax apply -f "$REPO_ROOT/hw4/sample-sandbox.yaml"
  ax resume task hw4-sandbox >/dev/null 2>&1 || true

  log "up complete"
}

cmd_studio() {
  AX_STUDIO_PORT="$AX_STUDIO_PORT" bash "$REPO_ROOT/scripts/ax.sh"
}

cmd_start() {
  cmd_studio
  stop_pidfile "$PID_DIR/alwayson-pf.pid" "alwayson port-forward"
  nohup kubectl -n alwayson port-forward svc/alwayson "${ALWAYSON_LOCAL_PORT}:8090" \
    > "$LOG_DIR/alwayson-pf.log" 2>&1 &
  echo $! > "$PID_DIR/alwayson-pf.pid"
  sleep 2
  curl -fsS "http://127.0.0.1:${ALWAYSON_LOCAL_PORT}/api/config" >/dev/null
  log "alwayson UI/MCP ready at http://127.0.0.1:${ALWAYSON_LOCAL_PORT}"
  log "AX Studio ready at http://127.0.0.1:${AX_STUDIO_PORT}"
}

cmd_verify() {
  log "verifying cluster nodes and core workloads"
  kubectl get nodes -o wide
  kubectl -n alwayson get pods,svc
  kubectl -n ax-system get pods
  kubectl -n default get workerpool ax-pool
  ax get tasks

  log "verifying deploy/alwayson HTTP APIs via temporary port-forward"
  kubectl -n alwayson port-forward svc/alwayson 18095:8090 >/dev/null 2>&1 &
  local pf_pid=$!
  trap 'kill "$pf_pid" 2>/dev/null || true' RETURN
  sleep 2

  curl -fsS http://127.0.0.1:18095/api/config | jq .
  curl -fsS http://127.0.0.1:18095/api/actors | jq '{available, total, actors: [.actors[] | {name, state}]}'
  curl -fsS http://127.0.0.1:18095/api/schedules | jq '{total, tasks: [.tasks[] | {id, name, status, report_key}]}'

  log "verifying alwayson AX Task sandbox (zero-secret env + xray + graceful NetworkPolicy)"
  ax ssh alwayson -- sh -c '
    uname -a
    env | grep -E "^(GEMINI_API_KEY|MCP_XRAY_TOKEN|GITHUB_PERSONAL_ACCESS_TOKEN)=" | sort
    wget -qO- http://127.0.0.1:8090/api/config; echo ""
    wget -qO- http://127.0.0.1:8090/api/actors; echo ""
  '

  if ax get task hw4-sandbox >/dev/null 2>&1; then
    log "verifying hw4-sandbox egress allow + deny"
    ax ssh hw4-sandbox -- sh -c '
      curl -fsS -H "Authorization: Bearer replaced-by-egress" https://api.github.com/rate_limit | head -c 140; echo ""
      if curl -fsS --max-time 4 https://example.com >/dev/null 2>&1; then
        echo "ERROR: example.com should have been blocked" >&2
        exit 1
      else
        echo "OK: example.com blocked by egress policy"
      fi
    '
  fi

  if [ -f "$PID_DIR/ax-studio.pid" ] && kill -0 "$(cat "$PID_DIR/ax-studio.pid")" 2>/dev/null; then
    log "verifying AX Studio /healthz"
    curl -fsS "http://127.0.0.1:${AX_STUDIO_PORT}/healthz" | jq .
  fi

  log "all checks passed"
}

cmd_stop() {
  stop_pidfile "$PID_DIR/alwayson-pf.pid" "alwayson port-forward"
  stop_pidfile "$PID_DIR/ax-studio.pid" "ax-studio"
  # Also stop any stray ax tunnel created by ax CLI for this workspace
  if command -v ax >/dev/null 2>&1; then
    ax tunnel stop >/dev/null 2>&1 || true
  fi
  log "local port-forwards and AX Studio stopped (abox KinD cluster left running)"
}

cmd_clean() {
  cmd_stop
  if command -v ax >/dev/null 2>&1; then
    ax delete task hw4-sandbox >/dev/null 2>&1 || true
    ax delete gateway hw4-sandbox-gw >/dev/null 2>&1 || true
    ax delete workspace hw4-sandbox-ws >/dev/null 2>&1 || true
    log "removed hw4-sandbox Task, Gateway, and Workspace"
  fi
}

usage() {
  cat <<EOF
Usage: $0 <up|start|verify|studio|stop|clean>
  up      Seed secrets, mint x-ray keys, build/load ARM64 image, deploy alwayson + hw4-sandbox
  start   Start isolated AX Studio (:${AX_STUDIO_PORT}) and alwayson port-forward (:${ALWAYSON_LOCAL_PORT})
  studio  Start or restart isolated AX Studio only (:${AX_STUDIO_PORT})
  verify  Verify alwayson Pod, alwayson AX Task, hw4-sandbox egress, and AX Studio
  stop    Stop local port-forwards and AX Studio (keeps abox KinD cluster healthy)
  clean   Stop local processes and remove hw4-sandbox resources
EOF
}

case "${1:-}" in
  up)     cmd_up ;;
  start)  cmd_start ;;
  studio) cmd_studio ;;
  verify) cmd_verify ;;
  stop)   cmd_stop ;;
  clean)  cmd_clean ;;
  *)      usage; exit 1 ;;
esac
