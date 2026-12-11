#!/usr/bin/env bash
# Runs a complete glbx-ci run locally with real glbx: rendezvous, frontend,
# setup, scheduler and N workers on this machine against a local OCI registry.
#
#   CONF=/path/to/glbf-staging-checkout GLBX=/path/to/glbx [WORKERS=3] hack/local-run.sh
#
# Environment:
#   CONF       glbx configuration directory (a glbf-staging checkout)
#   GLBX       glbx binary (exec_env_stub must be next to it)
#   REGISTRY   OCI repository for the shared store (default 127.0.0.1:5000/glbx-ci-local-<time>)
#   ARCHES     architectures (default amd64; must be buildable here)
#   WORKERS    workers per architecture (default 3)
#   WORK       scratch directory (default /tmp/glbx-ci-local)
#   SEED       1 = restore and publish the recorded inputs first (default 1)
#   KEEP       1 = keep rendezvous/UI running after the run (default 0)
set -euo pipefail
here=$(cd "$(dirname "$0")/.." && pwd)
: "${CONF:?set CONF to a glbx configuration directory}"
: "${GLBX:?set GLBX to the glbx binary}"
ARCHES=${ARCHES:-amd64}
WORKERS=${WORKERS:-3}
WORK=${WORK:-/tmp/glbx-ci-local}
SEED=${SEED:-1}
KEEP=${KEEP:-0}
REGISTRY=${REGISTRY:-127.0.0.1:5000/glbx-ci-local-$(date +%s)}
RDZV_PORT=${RDZV_PORT:-18080}
UI_PORT=${UI_PORT:-18081}
GLBX=$(readlink -f "$GLBX")
export PATH="$(dirname "$GLBX"):$here/bin:$PATH"
export GLBX_REGISTRY=$REGISTRY GLBX_REGISTRY_INSECURE=1 GLBX_SBOM_NAMESPACE=gardenlinux.io

mkdir -p "$WORK"
make -C "$here" build >/dev/null
echo "local-admin-$(date +%s%N)" > "$WORK/admin.tokens"
export GLBX_CI_ADMIN_TOKEN=$(cat "$WORK/admin.tokens")
pids=()
cleanup() { for p in "${pids[@]}"; do kill "$p" 2>/dev/null || true; done; }
trap cleanup EXIT

glbx-ci-rdzv --listen 127.0.0.1:$RDZV_PORT --admin-tokens-file "$WORK/admin.tokens" --oidc-issuer= \
  --worker-timeout 2m >"$WORK/rdzv.log" 2>&1 & pids+=($!)
glbx-ci-ui --listen 127.0.0.1:$UI_PORT --data-dir "$WORK/ui" --admin-tokens-file "$WORK/admin.tokens" --oidc-issuer= \
  --log-source "$REGISTRY" --registry-insecure "${REGISTRY%%/*}" >"$WORK/ui.log" 2>&1 & pids+=($!)
for p in $RDZV_PORT $UI_PORT; do
  for i in $(seq 50); do curl -fs "http://127.0.0.1:$p/healthz" >/dev/null && break; sleep 0.1; done
done

if [ "$SEED" = 1 ]; then
  echo "== seeding recorded inputs into $REGISTRY"
  for a in $ARCHES; do
    (cd "$CONF" && GLBX_CACHE="$WORK/seed-cache" "$GLBX" restore-cache --arch "$a" --conf-dir "$CONF" >"$WORK/seed-$a.log" 2>&1 &&
      GLBX_CACHE="$WORK/seed-cache" "$GLBX" publish --arch "$a" --conf-dir "$CONF" >>"$WORK/seed-$a.log" 2>&1)
  done
fi

# The CI configuration: one default runner type per arch.
runners=$(for a in $ARCHES; do printf '{"id":"%s","arch":"%s","runs_on":"local","max":%d},' "$a" "$a" "$WORKERS"; done)
arches=$(for a in $ARCHES; do printf '"%s",' "$a"; done)
echo "{\"arches\":[${arches%,}],\"labels\":[],\"runners\":[${runners%,}]}" > "$WORK/glbx-ci.json"

echo "== setup"
: > "$WORK/outputs"; : > "$WORK/summary"
(cd "$CONF" && GITHUB_OUTPUT="$WORK/outputs" GITHUB_STEP_SUMMARY="$WORK/summary" GITHUB_REPOSITORY=local/glbf-staging \
  GITHUB_EVENT_NAME=push GITHUB_REF_NAME=$(git -C "$CONF" rev-parse --abbrev-ref HEAD 2>/dev/null || echo local) \
  GITHUB_SHA=$(git -C "$CONF" rev-parse HEAD 2>/dev/null || echo 0000000) GITHUB_RUN_NUMBER=1 GITHUB_RUN_ATTEMPT=1 GITHUB_RUN_ID=1 \
  glbx-ci-gha setup --config "$WORK/glbx-ci.json" --plan "$WORK/plan.json" --glbx "$GLBX" --conf-dir "$CONF" \
    --rdzv http://127.0.0.1:$RDZV_PORT --ui http://127.0.0.1:$UI_PORT)
run=$(jq -r .run_id "$WORK/plan.json")

export GLBX_CI_RDZV_TOKEN=$GLBX_CI_ADMIN_TOKEN GLBX_CI_UI_TOKEN=$GLBX_CI_ADMIN_TOKEN
(cd "$CONF" && glbx-ci-scheduler --plan "$WORK/plan.json" --rdzv http://127.0.0.1:$RDZV_PORT --ui http://127.0.0.1:$UI_PORT \
  --glbx "$GLBX" --conf-dir "$CONF" --cache "$WORK/sched-cache" --worker-grace 10m \
  --result "$WORK/result.json" --compact-result "$WORK/compact.json") >"$WORK/scheduler.log" 2>&1 & sched=$!
wpids=()
for a in $ARCHES; do
  for i in $(seq "$WORKERS"); do
    (cd "$CONF" && glbx-ci-worker --rdzv http://127.0.0.1:$RDZV_PORT --run "$run" --arch "$a" --id "$a-$i" \
      --glbx "$GLBX" --conf-dir "$CONF" --cache "$WORK/worker-$a-$i/cache" --work-dir "$WORK/worker-$a-$i/work" \
      --job-url "https://example.invalid/local/$a-$i" --missing-session-ok) >"$WORK/worker-$a-$i.log" 2>&1 & wpids+=($!)
  done
done
rc=0
wait "$sched" || rc=$?
for p in "${wpids[@]}"; do wait "$p" || echo "a worker exited with $?"; done
echo "== scheduler exit $rc"
jq -c . "$WORK/compact.json" || true
glbx-ci-gha report --result "$WORK/result.json" --ui-link "http://127.0.0.1:$UI_PORT/#$run" || true
if [ "$KEEP" = 1 ]; then
  echo "services still running (Ctrl-C to stop): http://127.0.0.1:$UI_PORT/#$run"
  wait
fi
exit $rc
