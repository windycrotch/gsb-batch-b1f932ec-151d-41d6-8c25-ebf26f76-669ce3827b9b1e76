# End-to-end acceptance checks

These scripts drive a **real** running `jwt-auth-proxy` process against a
**real** MongoDB and issue **concurrent** HTTP requests. They are not unit
tests; they exercise the same code paths a production client would.

## Prerequisites

* A running MongoDB reachable at `$E2E_MONGO_URI` (default `mongodb://127.0.0.1:27017`).
* The built binary at `../dist/jwt-auth-proxy.exe` (see `start_server.sh`).
* Python 3 with `requests`, `pymongo`, `bcrypt`.
* Go (only for the optional `loadgen` tool).

## Scripts

| Script | What it verifies |
| --- | --- |
| `e2e_main.py` | Single-use refresh under 20-way concurrency; rotation; P95/P99 under 200 concurrent / 20 tokens per user; logout/disable/delete invalidation; delete removes pending confirmation links (404); refresh racing a disable never yields a usable token. |
| `e2e_multi.py` | Two proxy instances sharing one database: single-use and disable/delete hold across instances (session-epoch fence is DB-level). |
| `e2e_shutdown.py` | Graceful drain: an in-flight request completes, the process exits within 15s of the termination signal, and new connections are refused afterwards. |
| `loadgen/` | Go load generator used to measure P95/P99 without being skewed by Python startup cost on a loaded host. |

## Running

```bash
# start the server (adjust MONGO_DB_URL if not using the default port)
bash start_server.sh

export E2E_MONGO_URI="mongodb://127.0.0.1:27017" E2E_DB="jwt_auth_proxy_e2e"
python -I e2e_main.py
python -I e2e_multi.py
python -I e2e_shutdown.py

# optional Go perf tool
cd loadgen && go build -o ../loadgen.exe . && cd ..
./loadgen.exe -mongo "$E2E_MONGO_URI" -db "$E2E_DB" -tokens 20 -concurrency 200 -rounds 3
```

`e2e_shutdown.py` launches its own server instance on ports 18180/18543 and
delivers `CTRL_BREAK` on Windows or `SIGTERM` elsewhere.
