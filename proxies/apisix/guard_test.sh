#!/usr/bin/env bash
# Unit tests for proxies/apisix/guard.sh (#18).
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
GUARD="${SCRIPT_DIR}/guard.sh"

TMPDIR=$(mktemp -d)
trap 'rm -rf "$TMPDIR"' EXIT

TARGET="${TMPDIR}/apisix.yaml"
STAGED="${TMPDIR}/staged.yaml"
# What the tests write and look for more than once.
GOOD_CONFIG="initial-good-config"
QWEN3_ROUTE='model-qwen3'
REPORT_FILES='\.json$'
echo "$GOOD_CONFIG" > "$TARGET"

# No APISIX here: the checks of the file itself come first. The Control API part is tested at
# the end, against a fake one.
export GUARD_CONTROL_URL=http://127.0.0.1:1 GUARD_VERIFY_TIMEOUT=1

echo "== guard.sh: valid configuration"
cat << 'EOF' > "$STAGED"
routes:
  - id: client
    uri: /v1/chat/completions
  - id: "no-backend"
    uri: /v1/chat/completions
#END
EOF
"$GUARD" "$STAGED" "$TARGET"
if ! grep -q 'id: client' "$TARGET"; then
  echo "FAIL: valid file was not promoted" >&2
  exit 1
fi
# The staged file is consul-template's destination, which it compares a new render with: it
# stays where it is, or every render would count as a change (#163).
cmp -s "$STAGED" "$TARGET" || { echo "FAIL: the staged file was not left in place as it was promoted" >&2; exit 1; }
[[ ! -e "$STAGED.guard" ]] || { echo "FAIL: the snapshot was left behind" >&2; exit 1; }
echo "== guard.sh: a render that is the file APISIX already runs is not promoted again"
touch -d @1700000000 "$TARGET"
out=$("$GUARD" "$STAGED" "$TARGET" 2>&1) || { echo "FAIL: an unchanged render failed: $out" >&2; exit 1; }
[[ "$(stat -c %Y "$TARGET")" == 1700000000 ]] || { echo "FAIL: an unchanged render was promoted again" >&2; exit 1; }
grep -q 'nothing to promote' <<< "$out" || { echo "FAIL: no word that nothing was promoted: $out" >&2; exit 1; }
[[ ! -e "$STAGED.guard" ]] || { echo "FAIL: the snapshot was left behind" >&2; exit 1; }

echo "== guard.sh: incomplete file (missing #END)"
echo "$GOOD_CONFIG" > "$TARGET"
cat << 'EOF' > "$STAGED"
routes:
  - id: client
  - id: no-backend
EOF
if "$GUARD" "$STAGED" "$TARGET" 2>/dev/null; then
  echo "FAIL: incomplete file should be rejected" >&2
  exit 1
fi
if [[ "$(cat "$TARGET")" != "$GOOD_CONFIG" ]]; then
  echo "FAIL: target was modified on failure" >&2
  exit 1
fi

echo "== guard.sh: missing client route"
cat << 'EOF' > "$STAGED"
routes:
  - id: other-route
  - id: no-backend
#END
EOF
if "$GUARD" "$STAGED" "$TARGET" 2>/dev/null; then
  echo "FAIL: missing client route should be rejected" >&2
  exit 1
fi

echo "== guard.sh: duplicate route IDs"
cat << 'EOF' > "$STAGED"
routes:
  - id: client
  - id: client
  - id: no-backend
#END
EOF
if "$GUARD" "$STAGED" "$TARGET" 2>/dev/null; then
  echo "FAIL: duplicate route IDs should be rejected" >&2
  exit 1
fi

echo "== guard.sh: empty file"
: > "$STAGED"
if "$GUARD" "$STAGED" "$TARGET" 2>/dev/null; then
  echo "FAIL: empty file should be rejected" >&2
  exit 1
fi

echo "== guard.sh: another guard holds the lock"
echo "$GOOD_CONFIG" > "$TARGET"
cat << 'EOF' > "$STAGED"
routes:
  - id: client
  - id: no-backend
#END
EOF
sleep 300 &
HOLDER=$!
mkdir "$TARGET.lock" && echo "$HOLDER" > "$TARGET.lock/pid"
touch -d '-10 minutes' "$TARGET.lock" # old, but its owner is alive: not taken over
if out=$(GUARD_LOCK_WAIT=2 "$GUARD" "$STAGED" "$TARGET" 2>&1); then
  echo "FAIL: the guard ran while another held the lock" >&2
  exit 1
fi
grep -q "another guard ($HOLDER)" <<< "$out" || { echo "FAIL: no error naming the lock's owner: $out" >&2; exit 1; }
[[ "$(cat "$TARGET")" == "$GOOD_CONFIG" ]] || { echo "FAIL: the target changed under a lock" >&2; exit 1; }
[[ "$(cat "$TARGET.lock/pid")" == "$HOLDER" ]] || { echo "FAIL: the lock of a live guard was touched" >&2; exit 1; }
echo "== guard.sh: the lock of a guard that is gone is taken over"
kill "$HOLDER"; wait "$HOLDER" 2>/dev/null || true
out=$(GUARD_LOCK_WAIT=2 "$GUARD" "$STAGED" "$TARGET" 2>&1) || { echo "FAIL: the lock of a dead guard stopped the guard: $out" >&2; exit 1; }
grep -q "taking over the lock.*$HOLDER, which is gone" <<< "$out" || { echo "FAIL: no warning about the takeover: $out" >&2; exit 1; }
grep -q 'id: client' "$TARGET" || { echo "FAIL: the file was not promoted after the takeover" >&2; exit 1; }
[[ ! -d "$TARGET.lock" ]] || { echo "FAIL: the lock was not released" >&2; exit 1; }
echo "== guard.sh: a lock without an owner is taken over after 120 s, not before"
echo "$GOOD_CONFIG" > "$TARGET"
cat << 'EOF' > "$STAGED"
routes:
  - id: client
  - id: no-backend
#END
EOF
mkdir "$TARGET.lock"
if GUARD_LOCK_WAIT=1 "$GUARD" "$STAGED" "$TARGET" >/dev/null 2>&1; then
  echo "FAIL: a fresh lock without an owner was taken over" >&2
  exit 1
fi
touch -d '-10 minutes' "$TARGET.lock"
GUARD_LOCK_WAIT=1 "$GUARD" "$STAGED" "$TARGET" >/dev/null 2>&1 || { echo "FAIL: an old lock without an owner was not taken over" >&2; exit 1; }
[[ ! -d "$TARGET.lock" ]] || { echo "FAIL: the lock was not released" >&2; exit 1; }

echo "== guard.sh: first render, before APISIX runs"
rm -f "$TARGET"
cat << 'EOF' > "$STAGED"
routes:
  - id: client
  - id: no-backend
#END
EOF
"$GUARD" "$STAGED" "$TARGET" >/dev/null
grep -q 'id: client' "$TARGET" || { echo "FAIL: the first render was not promoted" >&2; exit 1; }

# A file without model routes replaces one that has them only after GUARD_EMPTY_GRACE seconds.
# In the pod a loop runs the guard again every 30 s during a hold, with GUARD_RECHECK set; here
# the test does.
with_models() {
  local file=$1
  cat << 'EOF' > "$file"
routes:
  - id: client
  - id: "model-qwen3"
  - id: no-backend
#END
EOF
}
without_models() {
  local file=$1
  cat << 'EOF' > "$file"
routes:
  - id: client
  - id: no-backend
#END
EOF
}

echo "== guard.sh: a file without model routes waits for the grace period"
export GUARD_EMPTY_GRACE=3
with_models "$TARGET"
without_models "$STAGED"
out=$("$GUARD" "$STAGED" "$TARGET" 2>&1) || { echo "FAIL: a hold is not a failure: $out" >&2; exit 1; }
grep -q "$QWEN3_ROUTE" "$TARGET" || { echo "FAIL: the current file was replaced within the grace period" >&2; exit 1; }
[[ -f "$STAGED" ]] || { echo "FAIL: the held file is gone" >&2; exit 1; }
[[ -s "$TARGET.empty-since" ]] || { echo "FAIL: no mark of when the model routes went" >&2; exit 1; }
grep -q 'stays for another' <<< "$out" || { echo "FAIL: no warning about the hold: $out" >&2; exit 1; }
since=$(cat "$TARGET.empty-since")
sleep 1
echo "== guard.sh: a second render and a recheck during the hold are held too, on the same clock"
without_models "$STAGED"
"$GUARD" "$STAGED" "$TARGET" >/dev/null 2>&1 || { echo "FAIL: the second held render failed" >&2; exit 1; }
grep -q "$QWEN3_ROUTE" "$TARGET" || { echo "FAIL: the second render ended the hold early" >&2; exit 1; }
[[ "$(cat "$TARGET.empty-since")" == "$since" ]] || { echo "FAIL: the second render reset the clock" >&2; exit 1; }
out=$(GUARD_RECHECK=1 "$GUARD" "$STAGED" "$TARGET" 2>&1) || { echo "FAIL: a recheck during the hold failed: $out" >&2; exit 1; }
grep -q "$QWEN3_ROUTE" "$TARGET" || { echo "FAIL: a recheck ended the hold early" >&2; exit 1; }
[[ -z "$out" ]] || { echo "FAIL: a recheck that finds the hold still on is not quiet: $out" >&2; exit 1; }
echo "== guard.sh: a recheck after the grace period promotes the file"
sleep 2
GUARD_RECHECK=1 "$GUARD" "$STAGED" "$TARGET" >/dev/null 2>&1 || { echo "FAIL: the recheck after the grace period failed" >&2; exit 1; }
if grep -q "$QWEN3_ROUTE" "$TARGET"; then
  echo "FAIL: the file without model routes was not promoted when the grace period ended" >&2
  exit 1
fi
[[ ! -e "$TARGET.empty-since" ]] || { echo "FAIL: the mark of the hold was left behind" >&2; exit 1; }
echo "== guard.sh: a recheck leaves a newer render to consul-template's own command"
export GUARD_EMPTY_GRACE=1
with_models "$TARGET"
without_models "$STAGED"
"$GUARD" "$STAGED" "$TARGET" >/dev/null 2>&1 || { echo "FAIL: the hold did not start" >&2; exit 1; }
grep -q "^[0-9]* [0-9a-f]\{64\}$" "$TARGET.empty-since" || { echo "FAIL: the mark of the hold does not name the held render: $(cat "$TARGET.empty-since")" >&2; exit 1; }
sleep 2
# consul-template renders a new file with model routes before the recheck runs: the recheck
# is not the one to check it, and leaves everything as it is.
with_models "$STAGED"
echo "# newer" >> "$STAGED"
out=$(GUARD_RECHECK=1 GUARD_VERIFY_TIMEOUT=1 "$GUARD" "$STAGED" "$TARGET" 2>&1) || { echo "FAIL: the recheck failed: $out" >&2; exit 1; }
[[ -z "$out" ]] || { echo "FAIL: a recheck that finds a newer render is not quiet: $out" >&2; exit 1; }
grep -q '# newer' "$STAGED" || { echo "FAIL: the newer render was consumed by the recheck" >&2; exit 1; }
[[ -f "$TARGET.empty-since" ]] || { echo "FAIL: the recheck ended the hold" >&2; exit 1; }
[[ ! -e "$STAGED.guard" ]] || { echo "FAIL: the snapshot was left behind" >&2; exit 1; }
# consul-template's own command then checks the newer render, which ends the hold.
"$GUARD" "$STAGED" "$TARGET" >/dev/null 2>&1 || { echo "FAIL: the newer render failed" >&2; exit 1; }
grep -q '# newer' "$TARGET" || { echo "FAIL: the newer render was not promoted" >&2; exit 1; }
[[ ! -e "$TARGET.empty-since" ]] || { echo "FAIL: the hold did not end with the newer render" >&2; exit 1; }
echo "== guard.sh: a second held render during a hold is the one a recheck checks"
# 3 s, not 1: guard.sh counts whole seconds, so with 1 s a second boundary between the two
# renders below would end the hold before the second one.
export GUARD_EMPTY_GRACE=3
with_models "$TARGET"
without_models "$STAGED"
"$GUARD" "$STAGED" "$TARGET" >/dev/null 2>&1 || { echo "FAIL: the hold did not start" >&2; exit 1; }
since=$(cut -d' ' -f1 "$TARGET.empty-since")
without_models "$STAGED"
echo "# still empty, rendered again" >> "$STAGED"
"$GUARD" "$STAGED" "$TARGET" >/dev/null 2>&1 || { echo "FAIL: the second held render failed" >&2; exit 1; }
[[ "$(cut -d' ' -f1 "$TARGET.empty-since")" == "$since" ]] || { echo "FAIL: the second held render reset the clock" >&2; exit 1; }
sleep 3
GUARD_RECHECK=1 GUARD_VERIFY_TIMEOUT=1 "$GUARD" "$STAGED" "$TARGET" >/dev/null 2>&1 || { echo "FAIL: the recheck of the second held render failed" >&2; exit 1; }
grep -q '# still empty, rendered again' "$TARGET" || { echo "FAIL: the recheck did not promote the second held render" >&2; exit 1; }
[[ ! -e "$TARGET.empty-since" ]] || { echo "FAIL: the hold did not end" >&2; exit 1; }
unset GUARD_EMPTY_GRACE

echo "== guard.sh: a recheck with nothing staged is quiet"
rm -f "$STAGED"
out=$(GUARD_RECHECK=1 "$GUARD" "$STAGED" "$TARGET" 2>&1) || { echo "FAIL: a recheck with nothing staged failed: $out" >&2; exit 1; }
[[ -z "$out" ]] || { echo "FAIL: a recheck with nothing staged is not quiet: $out" >&2; exit 1; }

echo "== guard.sh: a recheck whose staged file goes while it waits for the lock is quiet"
with_models "$TARGET"
without_models "$STAGED"
sleep 300 &
HOLDER=$!
mkdir "$TARGET.lock" && echo "$HOLDER" > "$TARGET.lock/pid"
GUARD_RECHECK=1 GUARD_LOCK_WAIT=10 "$GUARD" "$STAGED" "$TARGET" > "$TMPDIR/recheck.out" 2>&1 &
RECHECK=$!
sleep 1
# The guard that holds the lock rejects the render and takes the staged file away.
rm -f "$STAGED"
kill "$HOLDER"; wait "$HOLDER" 2>/dev/null || true
wait "$RECHECK" || { echo "FAIL: the recheck failed when its staged file went: $(cat "$TMPDIR/recheck.out")" >&2; exit 1; }
if grep -v 'taking over the lock' "$TMPDIR/recheck.out" | grep -q .; then
  echo "FAIL: the recheck whose staged file went is not quiet: $(cat "$TMPDIR/recheck.out")" >&2
  exit 1
fi
[[ ! -d "$TARGET.lock" ]] || { echo "FAIL: the lock was not released" >&2; exit 1; }

echo "== guard.sh: model routes come back during a hold"
export GUARD_EMPTY_GRACE=60
with_models "$TARGET"
without_models "$STAGED"
"$GUARD" "$STAGED" "$TARGET" >/dev/null 2>&1
[[ -f "$TARGET.empty-since" ]] || { echo "FAIL: the hold did not start" >&2; exit 1; }
with_models "$STAGED"
"$GUARD" "$STAGED" "$TARGET" >/dev/null 2>&1 || { echo "FAIL: a file with model routes was not promoted during a hold" >&2; exit 1; }
[[ ! -e "$TARGET.empty-since" ]] || { echo "FAIL: the hold was not ended by the file with model routes" >&2; exit 1; }

echo "== guard.sh: a file without model routes replaces one without them at once"
without_models "$TARGET"
echo "# changed" >> "$TARGET"
without_models "$STAGED"
"$GUARD" "$STAGED" "$TARGET" >/dev/null 2>&1 || { echo "FAIL: a render without model routes failed where there were none" >&2; exit 1; }
grep -q '# changed' "$TARGET" && { echo "FAIL: a file without model routes was held where there were none to keep" >&2; exit 1; }
[[ ! -e "$TARGET.empty-since" ]] || { echo "FAIL: a hold started where there were no model routes to keep" >&2; exit 1; }
unset GUARD_EMPTY_GRACE

# A fake Control API that serves one file per route, as APISIX's does: a route it loaded, with
# the modification time of the file it came from as modifiedIndex.
CONTROL="${TMPDIR}/control"
mkdir -p "$CONTROL/v1/route"
echo '[]' > "$CONTROL/v1/routes"
PORT=$(python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1", 0)); print(s.getsockname()[1])')
python3 -m http.server "$PORT" --bind 127.0.0.1 --directory "$CONTROL" >/dev/null 2>&1 &
SERVER=$!
trap 'kill "$SERVER" 2>/dev/null || true; rm -rf "$TMPDIR"' EXIT
export GUARD_CONTROL_URL="http://127.0.0.1:$PORT"
for _ in $(seq 1 20); do curl -fs -o /dev/null "$GUARD_CONTROL_URL/v1/routes" && break; sleep 0.2; done

# loaded <version> <id>...: APISIX has loaded these routes from the file of that version.
loaded() {
  local version=$1
  shift
  rm -f "$CONTROL"/v1/route/*
  for id in "$@"; do
    echo "{\"modifiedIndex\":$version,\"key\":\"/routes/$id\",\"value\":{\"id\":\"$id\"}}" > "$CONTROL/v1/route/$id"
  done
}
# The content of the file that APISIX runs before the guard is called.
PREVIOUS=previous-config
stage() {
  cat << 'EOF' > "$STAGED"
global_rules:
  - id: metrics
routes:
  - id: client
  - id: "model-qwen3"
  - id: no-backend
#END
EOF
  touch -d @1700000100 "$STAGED"
}

echo "== guard.sh: APISIX loaded every route of the new file"
echo "$PREVIOUS" > "$TARGET"
touch -d @1700000000 "$TARGET"
stage
loaded 1700000100 client model-qwen3 no-backend
# The guard's deadline is in whole seconds, so GUARD_VERIFY_TIMEOUT=1 can leave it milliseconds
# to ask about every route. The guard returns as soon as all are loaded: a longer one costs nothing.
GUARD_VERIFY_TIMEOUT=5 "$GUARD" "$STAGED" "$TARGET" >/dev/null
grep -q "$QWEN3_ROUTE" "$TARGET" || { echo "FAIL: a file APISIX loaded was not kept" >&2; exit 1; }
[[ ! -e "$TARGET.last-good" ]] || { echo "FAIL: the copy of the previous file was left behind" >&2; exit 1; }

echo "== guard.sh: APISIX left a route out"
echo "$PREVIOUS" > "$TARGET"
touch -d @1700000000 "$TARGET"
stage
loaded 1700000100 client no-backend
if out=$("$GUARD" "$STAGED" "$TARGET" 2>&1); then
  echo "FAIL: a file with a route APISIX left out was accepted" >&2
  exit 1
fi
[[ "$(cat "$TARGET")" = "$PREVIOUS" ]] || { echo "FAIL: the previous file was not put back" >&2; exit 1; }
grep -q "$QWEN3_ROUTE" <<< "$out" || { echo "FAIL: the error does not name the route: $out" >&2; exit 1; }
# consul-template writes the rejected render again when its container restarts, and runs the
# guard on it, only if the staged file is gone.
[[ ! -e "$STAGED" ]] || { echo "FAIL: the staged file of a render APISIX rejected was left in place, so it is never retried" >&2; exit 1; }

echo "== guard.sh: APISIX still runs the previous file"
echo "$PREVIOUS" > "$TARGET"
touch -d @1700000000 "$TARGET"
stage
loaded 1600000000 client model-qwen3 no-backend
if "$GUARD" "$STAGED" "$TARGET" 2>/dev/null; then
  echo "FAIL: routes of an older file were taken for the new one's" >&2
  exit 1
fi
[[ "$(cat "$TARGET")" = "$PREVIOUS" ]] || { echo "FAIL: the previous file was not put back" >&2; exit 1; }

echo "== guard.sh: a new file with the same modification time as the current one"
stage
cp -p "$STAGED" "$TARGET"
echo "# current" >> "$TARGET"
touch -d @1700000100 "$TARGET"
"$GUARD" "$STAGED" "$TARGET" >/dev/null 2>&1 || true
[[ "$(stat -c %Y "$TARGET")" -gt 1700000100 ]] || { echo "FAIL: the new file is not newer than the current one" >&2; exit 1; }

echo "== guard.sh: a Control API that hangs does not keep the guard past its deadline"
kill $SERVER; wait $SERVER 2>/dev/null || true
# A port that accepts connections and never answers.
HPORT=$(python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1", 0)); print(s.getsockname()[1])')
python3 -c "import socket, time; s=socket.socket(); s.bind(('127.0.0.1', $HPORT)); s.listen(50); time.sleep(600)" &
HANG=$!
export GUARD_CONTROL_URL="http://127.0.0.1:$HPORT"
echo "$PREVIOUS" > "$TARGET"
touch -d @1700000000 "$TARGET"
stage
started=$(date +%s)
"$GUARD" "$STAGED" "$TARGET" >/dev/null 2>&1 || true
took=$(( $(date +%s) - started ))
kill $HANG 2>/dev/null; wait $HANG 2>/dev/null || true
[[ "$took" -le 8 ]] || { echo "FAIL: the guard took ${took}s with a hanging Control API, want a few seconds (GUARD_VERIFY_TIMEOUT=1)" >&2; exit 1; }
export GUARD_CONTROL_URL="http://127.0.0.1:$PORT"

echo "== guard.sh: the Control API does not answer"
echo "$PREVIOUS" > "$TARGET"
touch -d @1700000000 "$TARGET"
stage
if ! out=$("$GUARD" "$STAGED" "$TARGET" 2>&1); then
  echo "FAIL: a file that passed the checks was rejected without an answer from APISIX: $out" >&2
  exit 1
fi
grep -q "$QWEN3_ROUTE" "$TARGET" || { echo "FAIL: the new file was not kept" >&2; exit 1; }
grep -q 'not checked' <<< "$out" || { echo "FAIL: no warning that the routes are not checked: $out" >&2; exit 1; }

# Every render is reported to AISA_RENDER_URI when it is set (PROXY_CONTRACT.md, Reporting a
# render): a receiver that keeps the bodies it is sent.
REPORTS="${TMPDIR}/reports"
RPORT=$(python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1", 0)); print(s.getsockname()[1])')
python3 - "$RPORT" "$REPORTS" << 'EOF' &
import sys
from http.server import BaseHTTPRequestHandler, HTTPServer
port, out = int(sys.argv[1]), sys.argv[2]
class H(BaseHTTPRequestHandler):
    def do_POST(self):
        body = self.rfile.read(int(self.headers.get("Content-Length", 0)))
        with open(out, "ab") as f:
            f.write(self.path.encode() + b" " + body + b"\n")
        self.send_response(204)
        self.end_headers()
    def log_message(self, *args):
        pass
HTTPServer(("127.0.0.1", port), H).serve_forever()
EOF
RECEIVER=$!
trap 'kill "$RECEIVER" 2>/dev/null || true; rm -rf "$TMPDIR"' EXIT
export AISA_RENDER_URI="http://127.0.0.1:$RPORT/v1/render"
for _ in $(seq 1 20); do curl -s -o /dev/null -X POST "$AISA_RENDER_URI" && break; sleep 0.2; done
: > "$REPORTS"

echo "== guard.sh: a promoted render is reported"
echo "$PREVIOUS" > "$TARGET"
cat << 'EOF' > "$STAGED"
routes:
  - id: client
  - id: "model-qwen3"
    plugins:
      ai-proxy-multi:
        instances:
          - name: "ollama-1"
          - name: "ollama-2"
  - id: "model-llama"
    plugins:
      ai-proxy-multi:
        instances:
          - name: "ollama-1"
  - id: no-backend
#END
EOF
"$GUARD" "$STAGED" "$TARGET" >/dev/null 2>&1 || true # the Control API is gone: promoted with a warning
grep -q '"result":"promoted","reason":"","backends":2,"models":2}' "$REPORTS" || { echo "FAIL: the promoted render was not reported with its backends and models: $(cat "$REPORTS")" >&2; exit 1; }
grep -q '^/v1/render {"id":"[0-9]*-[0-9a-f]*","ts":"[0-9T:-]*Z",' "$REPORTS" || { echo "FAIL: the report has no time or went to the wrong path: $(cat "$REPORTS")" >&2; exit 1; }
echo "== guard.sh: the same render twice is promoted and reported once"
"$GUARD" "$STAGED" "$TARGET" >/dev/null 2>&1 || { echo "FAIL: the unchanged render failed" >&2; exit 1; }
[[ "$(grep -c . "$REPORTS")" == 1 ]] || { echo "FAIL: an unchanged render was reported again: $(cat "$REPORTS")" >&2; exit 1; }

echo "== guard.sh: a rejected render is reported with the reason"
: > "$REPORTS"
cat << 'EOF' > "$STAGED"
routes:
  - id: client
  - id: client
  - id: no-backend
#END
EOF
"$GUARD" "$STAGED" "$TARGET" >/dev/null 2>&1 && { echo "FAIL: duplicate route IDs were accepted" >&2; exit 1; }
grep -q '"result":"rejected","reason":"staged file .* contains duplicate route IDs: client ","backends":0,"models":0}' "$REPORTS" || { echo "FAIL: the rejected render was not reported with its reason: $(cat "$REPORTS")" >&2; exit 1; }

echo "== guard.sh: a long reason is cut to what aisa takes"
: > "$REPORTS"
{
  echo "routes:"
  echo "  - id: client"
  for i in $(seq 1 40); do printf '  - id: "model-%s-%02d"\n' "$(printf 'x%.0s' $(seq 1 50))" "$i"; done
  for i in $(seq 1 40); do printf '  - id: "model-%s-%02d"\n' "$(printf 'x%.0s' $(seq 1 50))" "$i"; done
  echo "  - id: no-backend"
  echo "#END"
} > "$STAGED"
"$GUARD" "$STAGED" "$TARGET" >/dev/null 2>&1 && { echo "FAIL: 40 duplicate route IDs were accepted" >&2; exit 1; }
# The reason as aisa reads it, after JSON unquoting: the quotes of the route IDs are escaped.
reason_len=$(sed 's/^[^ ]* //' "$REPORTS" | python3 -c 'import json, sys; print(len(json.loads(sys.stdin.readline())["reason"]))')
[[ "$reason_len" -gt 900 && "$reason_len" -le 1024 ]] || { echo "FAIL: the reason was not cut to 1024 bytes: $reason_len" >&2; exit 1; }
grep -q '"result":"rejected"' "$REPORTS" || { echo "FAIL: the rejected render with a long reason was not reported" >&2; exit 1; }

echo "== guard.sh: a held render is reported"
: > "$REPORTS"
export GUARD_EMPTY_GRACE=60
with_models "$TARGET"
without_models "$STAGED"
"$GUARD" "$STAGED" "$TARGET" >/dev/null 2>&1 || { echo "FAIL: the hold failed" >&2; exit 1; }
grep -q '"result":"held","reason":"the rendered file has no model route; .*","backends":0,"models":0}' "$REPORTS" || { echo "FAIL: the held render was not reported: $(cat "$REPORTS")" >&2; exit 1; }
unset GUARD_EMPTY_GRACE

echo "== guard.sh: reports that cannot be delivered do not fail the render, and wait in order"
export AISA_RENDER_URI="http://127.0.0.1:1/v1/render"
rm -rf "$TARGET.reports"
echo "$PREVIOUS" > "$TARGET"
stage
if ! out=$("$GUARD" "$STAGED" "$TARGET" 2>&1); then
  echo "FAIL: a render failed because its report could not be delivered: $out" >&2
  exit 1
fi
grep -q 'was not reported' <<< "$out" || { echo "FAIL: no warning about the undelivered report: $out" >&2; exit 1; }
# A second render, held, while aisa is still away: both reports wait, the held one after the promoted one.
export GUARD_EMPTY_GRACE=60
without_models "$STAGED"
"$GUARD" "$STAGED" "$TARGET" >/dev/null 2>&1 || { echo "FAIL: the held render failed" >&2; exit 1; }
unset GUARD_EMPTY_GRACE
queued=$(ls "$TARGET.reports" | grep -c "$REPORT_FILES")
[[ "$queued" == 2 ]] || { echo "FAIL: $queued reports wait, want 2" >&2; exit 1; }
echo "== guard.sh: --resend delivers the waiting reports in order, each with an id"
: > "$REPORTS"
export AISA_RENDER_URI="http://127.0.0.1:$RPORT/v1/render"
"$GUARD" --resend "$TARGET" || { echo "FAIL: --resend failed" >&2; exit 1; }
[[ "$(sed 's/^[^ ]* //' "$REPORTS" | python3 -c 'import json, sys; print(" ".join(json.loads(l)["result"] for l in sys.stdin))')" == "promoted held" ]] ||
  { echo "FAIL: the waiting reports were not delivered in order: $(cat "$REPORTS")" >&2; exit 1; }
ids=$(sed 's/^[^ ]* //' "$REPORTS" | python3 -c 'import json, sys; print("\n".join(json.loads(l)["id"] for l in sys.stdin))')
[[ "$(sort -u <<< "$ids" | grep -c .)" == 2 ]] || { echo "FAIL: the reports do not have ids of their own: $ids" >&2; exit 1; }
[[ -z "$(ls "$TARGET.reports" | grep "$REPORT_FILES")" ]] || { echo "FAIL: delivered reports were not removed" >&2; exit 1; }
"$GUARD" --resend "$TARGET" || { echo "FAIL: --resend with nothing waiting failed" >&2; exit 1; }
[[ "$(grep -c . "$REPORTS")" == 2 ]] || { echo "FAIL: --resend with nothing waiting sent something" >&2; exit 1; }
rm -f "$TARGET.empty-since"
echo "== guard.sh: a slow aisa gets 3 s of a render, and the rest of the queue waits for --resend"
SPORT=$(python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1", 0)); print(s.getsockname()[1])')
python3 - "$SPORT" "$REPORTS" << 'EOF' &
import sys, time
from http.server import BaseHTTPRequestHandler, HTTPServer
port, out = int(sys.argv[1]), sys.argv[2]
class H(BaseHTTPRequestHandler):
    def do_POST(self):
        body = self.rfile.read(int(self.headers.get("Content-Length", 0)))
        time.sleep(2)
        with open(out, "ab") as f:
            f.write(self.path.encode() + b" " + body + b"\n")
        self.send_response(204)
        self.end_headers()
    def log_message(self, *args):
        pass
HTTPServer(("127.0.0.1", port), H).serve_forever()
EOF
SLOW=$!
trap 'kill "$RECEIVER" "$SLOW" 2>/dev/null || true; rm -rf "$TMPDIR"' EXIT
for _ in $(seq 1 20); do curl -s -o /dev/null -X POST "http://127.0.0.1:$SPORT/" && break; sleep 0.2; done
export AISA_RENDER_URI="http://127.0.0.1:1/v1/render"
rm -rf "$TARGET.reports"
echo "$PREVIOUS" > "$TARGET"
for i in 1 2 3; do echo "$PREVIOUS" > "$TARGET"; stage; "$GUARD" "$STAGED" "$TARGET" >/dev/null 2>&1; done
[[ "$(ls "$TARGET.reports" | grep -c "$REPORT_FILES")" == 3 ]] || { echo "FAIL: 3 reports should wait" >&2; exit 1; }
export AISA_RENDER_URI="http://127.0.0.1:$SPORT/v1/render"
: > "$REPORTS"
echo "$PREVIOUS" > "$TARGET"
stage
started=$(date +%s)
"$GUARD" "$STAGED" "$TARGET" >/dev/null 2>&1 || { echo "FAIL: the render failed with a slow aisa" >&2; exit 1; }
took=$(( $(date +%s) - started ))
[[ "$took" -le 6 ]] || { echo "FAIL: a render waited ${took}s for a slow aisa, want 3 s or so" >&2; exit 1; }
[[ "$(ls "$TARGET.reports" | grep -c "$REPORT_FILES")" -ge 2 ]] || { echo "FAIL: a render sent more of the queue than its 3 s allow" >&2; exit 1; }
"$GUARD" --resend "$TARGET" >/dev/null 2>&1 || { echo "FAIL: --resend failed with a slow aisa" >&2; exit 1; }
[[ -z "$(ls "$TARGET.reports" | grep "$REPORT_FILES")" ]] || { echo "FAIL: --resend did not drain the queue within its time" >&2; exit 1; }
# A report whose answer came too late is sent again, and arrives twice: that is what the ids
# are for, and aisa counts it once. Every report arrived at least once.
unique=$(sed 's/^[^ ]* //' "$REPORTS" | python3 -c 'import json, sys; print(len({json.loads(l)["id"] for l in sys.stdin}))')
[[ "$unique" == 4 ]] || { echo "FAIL: $unique distinct reports arrived, want 4" >&2; exit 1; }
kill $SLOW 2>/dev/null; wait $SLOW 2>/dev/null || true
export AISA_RENDER_URI="http://127.0.0.1:$RPORT/v1/render"

echo "== guard.sh: a queue that cannot be written does not fail the render"
rm -rf "$TARGET.reports" && mkdir "$TARGET.reports" && chmod 500 "$TARGET.reports"
echo "$PREVIOUS" > "$TARGET"
stage
if ! out=$("$GUARD" "$STAGED" "$TARGET" 2>&1); then
  echo "FAIL: a render failed because its report could not be queued: $out" >&2
  exit 1
fi
grep -q 'could not be queued' <<< "$out" || { echo "FAIL: no warning about the queue: $out" >&2; exit 1; }
chmod 700 "$TARGET.reports" && rm -rf "$TARGET.reports"
echo "== guard.sh: --resend steps aside while another guard runs"
mkdir -p "$TARGET.reports" && echo '{"id":"x","result":"promoted"}' > "$TARGET.reports/0000000001.json"
sleep 300 &
HOLDER=$!
mkdir "$TARGET.lock" && echo "$HOLDER" > "$TARGET.lock/pid"
: > "$REPORTS"
GUARD_LOCK_WAIT=1 "$GUARD" --resend "$TARGET" 2>/dev/null || { echo "FAIL: --resend failed under another guard's lock" >&2; exit 1; }
[[ ! -s "$REPORTS" ]] || { echo "FAIL: --resend sent under another guard's lock" >&2; exit 1; }
kill "$HOLDER"; wait "$HOLDER" 2>/dev/null || true
rm -rf "$TARGET.lock" "$TARGET.reports"
unset AISA_RENDER_URI

echo "ok: all guard tests passed"
