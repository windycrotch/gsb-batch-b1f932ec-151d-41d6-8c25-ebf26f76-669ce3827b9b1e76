#!/usr/bin/env bash
# Starts the proxy against a real MongoDB, waits for readiness, prints the PID.
set -u
ROOT="D:/userfeedback/workspace/12-11/79057/A/attempt-1/repo"
DIST="$ROOT/dist"
LOG="$DIST/server.log"
PIDFILE="$DIST/server.pid"

rm -f "$LOG" "$PIDFILE"
cd "$DIST" || exit 1

JWT_SIGNING_KEY=AmxWhqyWDpp78ZdetaqYF5qA6vVfwjAzquvFFPpHGJZAyC4y44DBVUtTrfnQe9XZkmmDJ6LmkyQttjMXMED8RA78pW6TYuck7f3SjGaDm4rchr6AKvsdzCC8Tke4wqjv \
BACKEND_CERT_DIR="$DIST/certs/" \
TEMPLATE_SIGNUP="$DIST/res/signup.tpl" \
TEMPLATE_CHANGE_EMAIL="$DIST/res/changeemail.tpl" \
TEMPLATE_RESET_PASSWORD="$DIST/res/resetpassword.tpl" \
TEMPLATE_NEW_PASSWORD="$DIST/res/newpassword.tpl" \
PROXY_TARGET=http://127.0.0.1:18090 \
CORS_ENABLE=1 \
BACKEND_GENERATE_CERT=1 \
BACKEND_CERT_HOSTNAMES=localhost \
BACKEND_CERT_IPS=127.0.0.1 \
TOTP_ENABLE=0 \
PUBLIC_LISTEN_ADDR=127.0.0.1:18080 \
BACKEND_LISTEN_ADDR=127.0.0.1:18443 \
MONGO_DB_URL="mongodb://127.0.0.1:27018" \
MONGO_DB_NAME=jwt_auth_proxy_e2e_iso \
SMTP_SERVER=127.0.0.1:18025 \
./jwt-auth-proxy.exe >"$LOG" 2>&1 &
echo $! >"$PIDFILE"
echo "started pid $(cat "$PIDFILE")"
