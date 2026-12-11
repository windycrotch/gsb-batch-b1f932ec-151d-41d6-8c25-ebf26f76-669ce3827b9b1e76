# Room Membership Lifecycle — Fix & Acceptance

This directory contains the repair for the real-time game service's room
membership ownership problems described in the task:

1. A player reconnecting must keep **exactly one valid connection**; events
   from the superseded old connection must not change room state.
2. On disconnect the player's membership and online count must be removed
   promptly.
3. Room close must follow **stop accepting new events → drain already-queued
   events → release resources**; events arriving after close must get an
   explicit rejection instead of the caller waiting forever.
4. Performance/stability budgets: 200 members, query/delivery P95 ≤ 20 ms and
   P99 ≤ 50 ms; 500 connect/disconnect/reconnect cycles leave member count
   equal to live connection count and resident goroutine growth ≤ 10.

All acceptance paths use **real socket.io connections** (TCP + WebSocket +
Socket.IO/Engine.IO framing + acknowledgements) against the real
`go-socket.io` server and the **actor event entry** (`actors.Manager`
mailbox). There are no mocks of the connection chain.

## Architecture

```
socket.io client (real WS)
        │  RoomJoin / RoomMessage / RoomQuery / RoomClose (JSON-string args + ack)
        ▼
controllers.RoomGateway            controllers/room_gateway.go
  • ConnectionRegistry: connID ↔ binding{playerID, generation}
  • Bind() on reconnect bumps generation and supersedes the old conn
  • Authorize() fence on every event; stale conn gets an error ack
  • OnDisconnect: only the CURRENT binding removes room membership;
    a superseded old connection's late disconnect is a no-op
        │  Room.Join/Leave/Message/Query/Close (actor events)
        ▼
actors.Room / RoomManager           actors/room.go
  • one root actor per room, one serial FIFO mailbox (actors/actor.go)
  • authoritative map[playerID]*Member with ConnID + Generation fencing
  • lifecycle gate: open → closing → closed (atomic phase + gate mutex)
  • Close(): flip gate (reject new) → enqueue Close marker behind all
    accepted events → wait marker reply (drain complete) → deregister actor
    (close mailbox, pump drains and exits) → OnClosed hook releases the
    socket.io room routing entry
        ▼
actors.Actor pump                  actors/actor.go
  • lifecycle-safe sendEvent(): no send on a closed channel, explicit
    ErrActorClosing / ErrMailboxFull instead of panic/block
  • buffered (cap 1) reply channels + deadlines: requests never wait forever
  • pump-level recover so one bad event cannot kill the serial loop
```

### Why the old code could hang or lose state

- `actors/event.dispatch` answered a full mailbox from the caller's
  goroutine with an **unbuffered** response channel that nobody was
  receiving yet → synchronous `Request` could deadlock on "server busy".
- `Actor.unregistered` closed the root channel while concurrent
  `Request`s could still send on it → **panic: send on closed channel**.
- `Manager.Request` panicked on a missing actor and waited on the reply
  channel with no deadline.
- The socket layer had no player-identity/connection-generation concept:
  room presence was only the socket.io room map, so a reconnecting player
  left stale connection ownership and late disconnects could remove the new
  membership.
- Room shutdown had no ordered drain/rejection protocol.

## Packages and entry points

| Path | Role |
| --- | --- |
| `actors/errors.go` | Explicit lifecycle/delivery errors |
| `actors/actor.go` | Lifecycle-safe serial mailbox, drain-on-close, pump recover, bounded request wait |
| `actors/event.go` | Non-blocking reply delivery |
| `actors/manager.go` | Safe `Request/RequestResult/RequestResultTimeout`, stoppable update loop, `Close()` |
| `actors/room.go` | `RoomManager`, `Room`, `Member`, snapshots, fenced join/leave/message, ordered `Close` |
| `controllers/room_gateway.go` | `ConnectionRegistry` + `RoomGateway` wiring real socket.io events/disconnect to actor rooms |
| `controllers/manager.go` | `SocketServer()`, `StartServeLoop()`, `Close()` for test/server lifecycle |
| `internal/socketioclient/` | Minimal **real** Socket.IO v2/Engine.IO v3 WebSocket client used by tests and the Go CLI |
| `cmd/roomserver/` | Runnable sample game-room server |
| `cmd/roomclient/` | Go real-link scenario/load/cycle client |
| `testclient/` | Independent official `socket.io-client@2` Node client and scenarios |
| `scripts/acceptance.sh` | Repeatable runner for every contract probe and the full suite |
| `actors/room_lifecycle_test.go` | `TestRoomMembership`, `TestReconnectRace`, `TestRoomLatency`, `BenchmarkRoomEvent`, `TestRoomShutdownDrain` |
| `controllers/room_socket_test.go` | Real socket.io `TestRoomMembership`, `TestRoomSocketCloseRejection`, `TestRoomSocketLatency200` |

## Run the acceptance repeatedly

```bash
# Exact contract probes (the commands from the task toolchain probes):
go test ./actors/... ./controllers/... -run TestRoomMembership -count=5
go test ./actors/... -run TestReconnectRace -race -count=5
go test ./actors/... -run TestRoomLatency -count=3 -bench=BenchRoomEvent
go test ./actors/... -run TestRoomShutdownDrain -count=5

# Everything (probes + real-link 200-client test + race sweep + full repo):
bash scripts/acceptance.sh
```

The script is idempotent and safe to re-run; each probe is repeated as
specified. On this Windows host the module mirror is configured via
`go env -w GOPROXY=https://goproxy.cn,direct` (the default proxy is
unreachable from this environment).

## Manual end-to-end observation with real clients

Terminal 1 — start the server:

```bash
go run ./cmd/roomserver -addr :8080
```

Terminal 2 — Go client scenarios (self-built real protocol client):

```bash
go run ./cmd/roomclient -scenario reconnect
go run ./cmd/roomclient -scenario load -clients 200
go run ./cmd/roomclient -scenario cycles -cycles 500
```

Or the independent official Node client (needs `npm install` in
`testclient/` once):

```bash
cd testclient
npm install --no-audit --no-fund
npm run reconnect
npm run load
npm run cycles
```

The reconnect scenario opens two real socket.io connections for the same
player without closing the old one first: the old connection's message is
answered with `status:"error", error:"stale connection ..."` and the room
snapshot keeps exactly one member bound to the new session.

## Expected observed budgets (this machine, localhost)

The actor-level latency test logs P50/P95/P99 for member queries and event
delivery under 200 members plus concurrent join/leave churn; the real-link
test logs the same percentiles including WebSocket/socket.io/ack round
trips across 200 genuine connections. Both assert the contract thresholds
(P95 ≤ 20 ms, P99 ≤ 50 ms). The 500-cycle test logs
`goroutines baseline=... after500cycles=... growth=...` and fails if the
growth exceeds 10.
