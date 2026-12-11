#!/bin/sh
# Reproducible acceptance checks for admission quota attribution and
# shutdown draining (per-IP connection limit + internal forwarding protocol).
#
# Covered behavior:
#   - An authenticated internal forward migrates the connection's quota from
#     its provisional loopback slot to the validated real client IP; a
#     saturated real IP rejects the connection without an uncharged window.
#   - Unauthenticated local connections never rewrite source attribution;
#     direct and external-PROXY admission is unchanged.
#   - Shutdown cleans up handshaking, dialing, and relaying connections
#     within 2 seconds, releases every quota exactly once, ends with a zero
#     active count, and stops accepting new connections.
#   - With 200 concurrent connections and a per-IP limit of 8, admission and
#     quota migration stay within P95 <= 5ms and P99 <= 20ms.
#
# Usage: sh acceptance-test.sh [runs]   (default: 3 consecutive runs)
set -eu
cd "$(dirname "$0")"

runs="${1:-3}"
exec go test -count="$runs" -run 'TestAdmissionMigration|TestShutdownDrains|TestShutdownRejects|TestInternalProxy|TestDirectAndExternal|TestConnLimiter' ./pkg/gproxy/
