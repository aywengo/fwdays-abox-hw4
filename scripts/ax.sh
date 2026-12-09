#!/usr/bin/env bash
# Install the AX CLI and AX Studio into the repo-local .local/ax/bin directory
# and optionally start Studio against the abox cluster.
# Never modifies ~/.ax, ~/.bashrc, ~/.zshrc, or ~/.kube/config.
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
AX_VERSION="${AX_VERSION:-v0.4.0-rc.2}"   # keep in step with releases/ax.yaml
CLUSTER="${CLUSTER:-abox}"
PORT="${AX_STUDIO_PORT:-18082}"
AX_INSTALL_ONLY="${AX_INSTALL_ONLY:-0}"
export KUBECONFIG="${KUBECONFIG:-$REPO_ROOT/.local/kubeconfig-abox}"

dir="${AX_BIN_DIR:-$REPO_ROOT/.local/ax/bin}"
log_dir="$REPO_ROOT/.local/logs"
pid_dir="$REPO_ROOT/.local/pids"
log_file="$log_dir/ax-studio.log"
pid_file="$pid_dir/ax-studio.pid"
mkdir -p "$dir" "$log_dir" "$pid_dir"

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
log() { echo "[$(date '+%H:%M:%S')] ax: $*"; }

os="$(uname -s | tr '[:upper:]' '[:lower:]')"
arch="$(uname -m | sed 's/x86_64/amd64/; s/aarch64/arm64/')"

# Download one release binary and check it against the release's checksums.
fetch() { # REPO BINARY
  local repo="$1" bin="$2"
  if [ -x "$dir/$bin" ] && [ "${AX_FORCE_REINSTALL:-0}" != "1" ]; then
    log "$bin already installed in $dir/$bin"
    return 0
  fi
  local base="https://github.com/$repo/releases/download/${AX_VERSION}" asset="${bin}_${os}_${arch}.tar.gz" want got
  curl -fsSL -o "$tmp/$asset" "$base/$asset"
  curl -fsSL -o "$tmp/$bin.sums" "$base/checksums.txt"
  want="$(awk -v f="$asset" '$2 == f {print $1}' "$tmp/$bin.sums")"
  got="$(openssl dgst -sha256 "$tmp/$asset" | awk '{print $NF}')"
  [ -n "$want" ] && [ "$want" = "$got" ] || { echo "ax: $asset checksum mismatch" >&2; exit 1; }
  tar -xzf "$tmp/$asset" -C "$tmp" "$bin"
  install -m 0755 "$tmp/$bin" "$dir/$bin"
  log "installed $bin ${AX_VERSION} into $dir/$bin"
}

fetch google/ax ax
fetch agentexecutor/studio ax-studio

# Studio asks `ax local` about a cluster of its own (ax-local). Answer with
# this one using the isolated kubeconfig, and refuse to create or remove another.
cat > "$dir/ax-abox" <<EOF
#!/bin/sh
export KUBECONFIG="\${KUBECONFIG:-$REPO_ROOT/.local/kubeconfig-abox}"
export PATH="$REPO_ROOT/.local/bin:$dir:\$PATH"
case " \$* " in
  *" --help "*) ;;
  *" local status "*) exec "$dir/ax" "\$@" --name "$CLUSTER" ;;
  *" local start "*|*" local stop "*|*" local delete "*)
    echo "AX here is part of the $CLUSTER cluster: use make run / make down" >&2; exit 1 ;;
esac
exec "$dir/ax" "\$@"
EOF
chmod +x "$dir/ax-abox"

if [ "$AX_INSTALL_ONLY" = "1" ]; then
  log "install-only mode complete ($dir/{ax,ax-studio,ax-abox})"
  exit 0
fi

# Studio offers to set up a cluster until the server answers, so wait for it.
log "waiting for ax-server (Flux installs it)"
for _ in $(seq 1 90); do
  kubectl --context "kind-$CLUSTER" -n ax-system get deploy ax-server >/dev/null 2>&1 && break
  sleep 5
done
kubectl --context "kind-$CLUSTER" -n ax-system rollout status deploy/ax-server --timeout=10m \
  || { echo "ax: ax-server is not ready; run 'make studio' again later" >&2; exit 1; }

if [ -f "$pid_file" ]; then
  old_pid="$(cat "$pid_file" 2>/dev/null || true)"
  if [ -n "$old_pid" ] && kill -0 "$old_pid" 2>/dev/null; then
    kill "$old_pid" 2>/dev/null || true
    sleep 1
  fi
  rm -f "$pid_file"
fi

export PATH="$REPO_ROOT/.local/bin:$dir:$PATH"
nohup "$dir/ax-studio" --no-open --port "$PORT" --ax-bin "$dir/ax-abox" > "$log_file" 2>&1 &
studio_pid=$!
echo "$studio_pid" > "$pid_file"

ok=0
for _ in $(seq 1 20); do
  if curl -fsS "http://127.0.0.1:$PORT/healthz" >/dev/null 2>&1; then
    ok=1
    break
  fi
  sleep 0.5
done
if [ "$ok" != "1" ]; then
  cat "$log_file" >&2 || true
  exit 1
fi
log "AX Studio: http://127.0.0.1:${PORT} (pid $studio_pid, log $log_file)"
