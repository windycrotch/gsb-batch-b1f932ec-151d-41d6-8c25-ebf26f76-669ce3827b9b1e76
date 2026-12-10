#!/usr/bin/env bash
# End to end test: build the real Go engine, create real V1 and V2
# projects with it, and verify the Rust Doctor against them, including
# damage, wrong passphrase, truncation and the read only guarantee.
#
# Usage: tests/e2e.sh
# Exits nonzero on the first failed check.
set -u

DOCTOR_DIR="$(cd "$(dirname "$0")/.." && pwd)"
REPO_DIR="$(cd "$DOCTOR_DIR/../.." && pwd)"
export PATH="$HOME/workspace/tools/cargo/bin:$HOME/workspace/tools/go/bin:$PATH"
export CARGO_HOME="$HOME/workspace/tools/cargo"
export RUSTUP_HOME="$HOME/workspace/tools/rustup"
export GOCACHE="$HOME/workspace/tools/gocache"
export GOPATH="$HOME/workspace/tools/gopath"

WORK="$(mktemp -d /tmp/rizzbase-doctor-e2e.XXXXXX)"
trap 'rm -rf "$WORK"' EXIT
PASS="doctor-e2e-passphrase"
DOCTOR="$DOCTOR_DIR/target/release/rizzbase-doctor"
FAILURES=0

check() { # check <description> <expected> <actual>
    if [ "$2" = "$3" ]; then
        echo "PASS: $1"
    else
        echo "FAIL: $1 (expected [$2], got [$3])"
        FAILURES=$((FAILURES + 1))
    fi
}

contains() { # contains <description> <haystack> <needle>
    case "$2" in
        *"$3"*) echo "PASS: $1" ;;
        *) echo "FAIL: $1 (missing [$3] in output)"; FAILURES=$((FAILURES + 1)) ;;
    esac
}

echo "== building the Go engine =="
(cd "$REPO_DIR/engine" && go build -o "$WORK/rizzbase" ./cmd/rizzbase) || exit 1
echo "== building the doctor =="
(cd "$DOCTOR_DIR" && cargo build --release) || exit 1

engine() { # engine <json-request> -> response on stdout
    printf '%s' "$1" | "$WORK/rizzbase"
}

echo "== creating a real V1 project =="
V1="$WORK/real-v1.rizz"
engine "{\"operation\":\"create\",\"path\":\"$V1\",\"name\":\"Doctor E2E V1\",\"passphrase\":\"$PASS\"}" > "$WORK/v1-create.json"
LOBBY_ID="$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["lobby"]["id"] if False else "")' "$WORK/v1-create.json" 2>/dev/null)"
# lobby.create returns the lobby; capture its id.
engine "{\"operation\":\"lobby.create\",\"path\":\"$V1\",\"name\":\"general\",\"passphrase\":\"$PASS\"}" > "$WORK/v1-lobby.json"
LOBBY_ID="$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["lobby"]["id"])' "$WORK/v1-lobby.json")"
engine "{\"operation\":\"yap.create\",\"path\":\"$V1\",\"lobbyId\":\"$LOBBY_ID\",\"yapId\":\"first\",\"data\":{\"score\":5},\"passphrase\":\"$PASS\"}" > /dev/null
engine "{\"operation\":\"yap.create\",\"path\":\"$V1\",\"lobbyId\":\"$LOBBY_ID\",\"yapId\":\"second\",\"data\":{\"score\":9},\"passphrase\":\"$PASS\"}" > /dev/null
engine "{\"operation\":\"event.append\",\"path\":\"$V1\",\"kind\":\"note.added\",\"data\":{\"text\":\"hello\"},\"passphrase\":\"$PASS\"}" > /dev/null

echo "== creating a real V2 paged project (large enough for several pages) =="
V2="$WORK/real-v2.rizz"
engine "{\"operation\":\"create.paged\",\"path\":\"$V2\",\"name\":\"Doctor E2E V2\",\"passphrase\":\"$PASS\"}" > /dev/null
engine "{\"operation\":\"lobby.create\",\"path\":\"$V2\",\"name\":\"archive\",\"passphrase\":\"$PASS\"}" > "$WORK/v2-lobby.json"
LOBBY2_ID="$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["lobby"]["id"])' "$WORK/v2-lobby.json")"
python3 - "$WORK" "$LOBBY2_ID" "$PASS" <<'PYEOF'
import json, subprocess, sys
work, lobby, pw = sys.argv[1], sys.argv[2], sys.argv[3]
path = work + "/real-v2.rizz"
# The engine CLI caps one request at 64 KiB, so bulk comes from many
# medium yaps: 40 yaps of ~5 KiB each give ~200 KiB of plaintext, which
# forces several 64 KiB pages.
def create(yap_id, data):
    req = {"operation": "yap.create", "path": path, "lobbyId": lobby,
           "yapId": yap_id, "data": data, "passphrase": pw}
    out = subprocess.run([work + "/rizzbase"], input=json.dumps(req),
                         capture_output=True, text=True)
    assert json.loads(out.stdout)["ok"], out.stdout + out.stderr
for i in range(40):
    create(f"bulk-{i:02d}", {"blob": "a" * 5_000})
create("small", {"n": 1})
PYEOF

PAGE_COUNT="$(ls "$V2/pages" | grep -c '\.page$')"
echo "V2 page files on disk: $PAGE_COUNT"

snapshot() { (cd "$1" && find . -type f | sort | xargs sha256sum | sha256sum | cut -d' ' -f1); }
V1_HASH_BEFORE="$(sha256sum "$V1" | cut -d' ' -f1)"
V2_HASH_BEFORE="$(snapshot "$V2")"

echo "== doctor on the real projects =="
OUT="$(RIZZBASE_DOCTOR_PASSPHRASE="$PASS" "$DOCTOR" "$V1")"; CODE=$?
check "V1 sound exit code" "0" "$CODE"
contains "V1 sound verdict" "$OUT" "SOUND"
contains "V1 lobby count" "$OUT" "Lobbies: 1"
contains "V1 yap count" "$OUT" "Yaps: 2"
contains "V1 event count" "$OUT" "Events: 1"

OUT="$(RIZZBASE_DOCTOR_PASSPHRASE="$PASS" "$DOCTOR" "$V2")"; CODE=$?
check "V2 sound exit code" "0" "$CODE"
contains "V2 sound verdict" "$OUT" "SOUND"
contains "V2 pages verified" "$OUT" "Pages: $PAGE_COUNT total, $PAGE_COUNT verified"
contains "V2 lobby count" "$OUT" "Lobbies: 1"
contains "V2 yap count" "$OUT" "Yaps: 41"

echo "== read only guarantee =="
check "V1 file unchanged by the doctor" "$V1_HASH_BEFORE" "$(sha256sum "$V1" | cut -d' ' -f1)"
check "V2 project unchanged by the doctor" "$V2_HASH_BEFORE" "$(snapshot "$V2")"

echo "== Go engine doctor agrees =="
engine "{\"operation\":\"doctor\",\"path\":\"$V1\",\"passphrase\":\"$PASS\"}" > "$WORK/v1-godoctor.json"
engine "{\"operation\":\"doctor\",\"path\":\"$V2\",\"passphrase\":\"$PASS\"}" > "$WORK/v2-godoctor.json"
check "Go doctor V1 projectValid" "True" "$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["doctor"]["projectValid"])' "$WORK/v1-godoctor.json")"
check "Go doctor V2 projectValid" "True" "$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["doctor"]["projectValid"])' "$WORK/v2-godoctor.json")"

echo "== damage tests =="
# V1: flip one ciphertext bit (decode, flip, re-encode with python).
cp "$V1" "$WORK/damaged-v1.rizz"
python3 - "$WORK/damaged-v1.rizz" <<'PYEOF'
import sys
words = ["rizz","skibidi","gyatt","sigma","ohio","aura","delulu","bussin",
         "yeet","sus","based","slay","drip","mewing","goated","bet"]
path = sys.argv[1]
tokens = open(path).read().split()
data = bytearray()
for i in range(0, len(tokens), 2):
    data.append(words.index(tokens[i]) << 4 | words.index(tokens[i + 1]))
data[60] ^= 0x01  # inside the ciphertext, past the 36 byte header
out = []
for b in data:
    out.append(words[b >> 4]); out.append(words[b & 15])
open(path, "w").write(" ".join(out) + "\n")
PYEOF
OUT="$(RIZZBASE_DOCTOR_PASSPHRASE="$PASS" "$DOCTOR" "$WORK/damaged-v1.rizz")"; CODE=$?
check "damaged V1 exit code" "1" "$CODE"
contains "damaged V1 reports authentication failure" "$OUT" "authentication failed"

# V2: flip one byte inside one page of a copy; the doctor must name it.
cp -r "$V2" "$WORK/damaged-v2.rizz"
VICTIM="$(ls "$WORK/damaged-v2.rizz/pages" | grep '\.page$' | head -1)"
VICTIM_ID="${VICTIM%.page}"
python3 - "$WORK/damaged-v2.rizz/pages/$VICTIM" <<'PYEOF'
import sys
path = sys.argv[1]
data = bytearray(open(path, "rb").read())
data[20] ^= 0x01  # inside the ciphertext, past the 12 byte nonce
open(path, "wb").write(data)
PYEOF
OUT="$(RIZZBASE_DOCTOR_PASSPHRASE="$PASS" "$DOCTOR" "$WORK/damaged-v2.rizz")"; CODE=$?
check "damaged V2 exit code" "1" "$CODE"
contains "damaged V2 names the damaged page" "$OUT" "Damaged page"
contains "damaged V2 identifies the page by ID" "$OUT" "$VICTIM_ID"

echo "== wrong passphrase tests =="
OUT="$(RIZZBASE_DOCTOR_PASSPHRASE="wrong-passphrase" "$DOCTOR" "$V1")"; CODE=$?
check "wrong passphrase V1 exit code" "1" "$CODE"
contains "wrong passphrase V1 message" "$OUT" "authentication failed"
OUT="$(RIZZBASE_DOCTOR_PASSPHRASE="wrong-passphrase" "$DOCTOR" "$V2")"; CODE=$?
check "wrong passphrase V2 exit code" "1" "$CODE"
contains "wrong passphrase V2 message" "$OUT" "authentication failed"

echo "== truncation tests =="
for LEN in 0 1 50 500 2000; do
    head -c "$LEN" "$V1" > "$WORK/trunc-v1.rizz"
    RIZZBASE_DOCTOR_PASSPHRASE="$PASS" "$DOCTOR" "$WORK/trunc-v1.rizz" > /dev/null 2> "$WORK/trunc-err.txt"
    CODE=$?
    check "truncated V1 at $LEN bytes exits 1" "1" "$CODE"
    if grep -qi panic "$WORK/trunc-err.txt"; then
        echo "FAIL: truncated V1 at $LEN panicked"; FAILURES=$((FAILURES + 1))
    fi
done
cp -r "$V2" "$WORK/trunc-v2.rizz"
FIRST_PAGE="$(ls "$WORK/trunc-v2.rizz/pages" | grep '\.page$' | head -1)"
head -c 100 "$WORK/trunc-v2.rizz/pages/$FIRST_PAGE" > "$WORK/page.tmp"
mv "$WORK/page.tmp" "$WORK/trunc-v2.rizz/pages/$FIRST_PAGE"
OUT="$(RIZZBASE_DOCTOR_PASSPHRASE="$PASS" "$DOCTOR" "$WORK/trunc-v2.rizz")"; CODE=$?
check "V2 with truncated page exits 1" "1" "$CODE"
contains "V2 truncated page is reported damaged" "$OUT" "Damaged page"
head -c 300 "$V2/manifest.rizz" > "$WORK/manifest.tmp"
cp -r "$V2" "$WORK/trunc-v2-manifest.rizz"
cp "$WORK/manifest.tmp" "$WORK/trunc-v2-manifest.rizz/manifest.rizz"
RIZZBASE_DOCTOR_PASSPHRASE="$PASS" "$DOCTOR" "$WORK/trunc-v2-manifest.rizz" > /dev/null 2>&1
check "V2 with truncated manifest exits 1" "1" "$?"

echo
if [ "$FAILURES" -eq 0 ]; then
    echo "E2E RESULT: all checks passed"
else
    echo "E2E RESULT: $FAILURES check(s) failed"
    exit 1
fi
