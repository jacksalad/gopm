# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Build & Run

```bash
go build -o gopm.exe ./cmd/gopm/
go run ./cmd/gopm/ -mode server -port 9000 -verbose
go run ./cmd/gopm/ -mode client -server 127.0.0.1:9000 -local 8080 -map 8080 -verbose
go run ./cmd/gopm/ -mode client -config client.json   # several mappings, see doc.md
```

No external dependencies — pure Go standard library only. No Makefile, no CI yet.

## Testing

```bash
go test -race ./...
```

- `internal/protocol`, `internal/server`, `internal/client`: unit tests. Timings are per instance (`ClientConfig.timings`, `server.Config.timings`; zero values use the defaults) so tests can shorten them without global state.
- `internal/client/e2e_test.go`: a real server and real clients in one process (bulk data, half-close, concurrent visitors, reconnect takeover, multi-mapping).
- `cmd/gopm/main_test.go`: the real binary as child processes, covering what in-process tests cannot — signals, `-timeout`, and cleanup that must finish before `main` returns. It builds the binary once per run with `go build`, so it needs the Go toolchain (skips otherwise). Signal tests are skipped on Windows.
- When changing timings or shutdown behavior, prefer a test that fails without the fix (revert the fix locally and check the test goes red).

## Architecture

**gopm** is a reverse TCP tunnel tool (intranet penetration). One binary acts as either server or client via `-mode` flag. The PRD.md is the authoritative protocol and design spec.

### Two Connection Model (critical to understand)

All client→server connections go to a **single control port** (e.g. `:9000`). The first JSON message determines the connection's role:

- **Control connection**: First message is `register`. Stays open for the client's lifetime. Carries `ping/pong` heartbeats and `new_conn` notifications. One control connection carries exactly one mapping.
- **Data connection**: First message is `join`. Short-lived. After `join_ok`, the TCP stream becomes raw bidirectional traffic (no more JSON).

### Traffic Flow

```
Visitor → server:map_port → server generates conn_id → notifies client via control conn
→ client opens new data conn to server:9000 → sends join(conn_id)
→ server bridges visitor_conn ↔ data_conn
→ client bridges data_conn ↔ local_service_conn
```

### Package Layout

- `cmd/gopm/main.go` — CLI flag parsing, signal handling (SIGINT/SIGTERM; the default handler is restored after the first signal so a second one terminates immediately), optional `-timeout` for auto shutdown, dispatches to server or client. A single `-local/-map` pair is turned into a one-entry `FileConfig`, so every client runs through `Multi`.
- `internal/protocol/` — Message structs (`RegisterReq`, `NewConnMsg`, `JoinReq`, etc.) and JSON-line codec (`ReadMessage`/`WriteMessage`/`DecodeMessage`). Messages are limited to 4 KiB (`MaxMessageSize = 4096`) to prevent memory exhaustion attacks. `RegisterReq.ClientID` is optional; a server that does not know it ignores the field.
- `internal/server/` — Server core (`Config` struct + `NewServer(cfg)`): `NewServer` binds the control port up front (a listen failure is reported before anything starts, and `Shutdown` can always reach the listener); `Run` serves. Timeouts live in `Server.timings` (defaults in `defaultTimings`). State: `mappings` map (map_port→Mapping), `pending` map (conn_id→PendingConn). Each mapping starts its own listener on `:map_port`. Pending connections have a 10-second timeout. Writer concurrency is protected by `Mapping.writeMu`. A `healthCheck` goroutine per mapping enforces the 45-second heartbeat timeout (`Mapping.lastSeen`, an `atomic.Int64`). The first message on a new connection must arrive within 10 seconds. Token comparison is constant-time (`crypto/subtle`); the server logs a warning when started without a token or with a token shorter than 16 chars.
- `internal/server/guard.go` — Brute-force protection: `Guard` (per-IP failed-auth tracking with bans that double each cycle, capped at 24h; failed auths get a 200ms reply delay) and `AllowList` (optional control-port IP/CIDR allowlist via `-allow`). Both checked in the accept loop; bans keyed by source IP string. Failed auths log `auth failed: bad token src=IP` lines suitable for fail2ban.
- `internal/server/ports.go` — `PortRanges` (optional set of map ports clients may register, via `-allow-ports`); checked in `handleRegister` after token and port validation.
- `internal/client/` — `client.go`: `Client` is one mapping: connect→register→read loop + heartbeat goroutine, retry with backoff when `-retry` is set (each failed attempt is logged with its error and the next delay). Data connections go through `joinOnce` (dial + join handshake); see "Join retry" below. `config.go`: `-config` file loading (`FileConfig`/`LoadConfig`) and `Multi`, which runs several `Client`s in one process.
- `internal/common/` — `Pipe`/`Endpoint`/`PipeStats` (bidirectional `io.Copy` bridge that propagates half-close and closes both connections when done), `NormalizeLocalAddr`, `GenerateConnID` (with `crypto/rand` fallback), `Sanitize`, thread-safe logging utilities (`atomic.Bool` for verbose flag), `Version`.

### Reconnect and takeover

A control connection can die without any error surfacing on the socket (network change, NAT timeout), so the client treats 45s without a `pong` as a lost connection and reconnects. The server only notices such a loss after its own 45s heartbeat timeout, so the client would otherwise be rejected with `map port already in use` by its own stale mapping. Instead each `Client` generates a random `clientID` at start; registering a port that is currently mapped by the **same** `clientID` (and the same token) replaces the stale mapping. Any other registration for that port is rejected as before. Legacy clients send no `clientID` and get the legacy behavior.

Server register rejections (`errRegisterRejected`: unauthorized, invalid/disallowed port, port taken by someone else, listen failed) are permanent and abort instead of retrying.

### Join retry

A new client→server connection can fail while the control connection is healthy (lossy link, a NAT or transparent proxy giving up on the dial). `handleNewConn` therefore retries the join on a new connection, up to `joinAttempts` (3), while the visitor is still pending on the server (10s). Only a connection that broke before the server answered is retried (`joinRetryable`: EOF, reset, refused dial). A `join_error` is final (a new connection would get the same answer), and so is a reply timeout: by then the server's pending window is over too, and the first join may still be on its way, so a second one could only collide with it. The retry is client-side only and works against older servers.

### Half-close

`common.Pipe` forwards EOF as a half-close (`CloseWrite`) on the other end and keeps the reverse direction open until that finishes too. This has to happen on both hops (server bridge and client bridge): when either side runs a pre-1.3 binary, that side still closes both connections at the first EOF and the response of a half-closing protocol is cut off, exactly as before. So the fix only takes effect once server and client are both on 1.3.

### Shutdown ordering

`Shutdown` usually runs in another goroutine (signal handler, `-timeout` timer) while `main` returns as soon as `Run` does. `Run` therefore waits on `shutdownDone` before returning; without that, the process could exit between closing the listener and sending the `shutdown` notices / releasing the map ports.

### Key Timeouts

| Parameter | Value |
|---|---|
| TCP dial timeout | 5s |
| First message deadline | 10s (unauthenticated connections are dropped) |
| Pending join wait | 10s |
| Register/join reply wait (client) | 10s |
| Join attempts per visitor (client) | 3, only after the connection broke before `join_ok` |
| Ping interval | 15s |
| Heartbeat timeout | 45s (server removes mapping if no message received; client reconnects if no pong received) |
| Client ping write deadline | 10s |
| Retry backoff | 1s → 2s → 5s → 10s (cap), reset after a session that lasted ≥30s |
| Message size limit | 4096 bytes (enforced while reading) |
| Auth failure ban | 5 fails → 10m base ban, doubling per cycle, 24h cap (`-max-fails`, `-ban-duration`) |
| Auth failure reply delay | 200ms |
| Accept retry delay (temporary errors) | 500ms |

### Concurrency Safety

- **`Mapping.writeMu`** — A `sync.Mutex` on each `Mapping` protects `Writer` from concurrent writes. All `WriteMessage` calls on the control connection writer (pong, new_conn, shutdown notice) are serialized through this mutex.
- **`Mapping.lastSeen`** — An `atomic.Int64` (unix nano) written by the control read loop and read by `healthCheck`.
- **`Server.mu`** — A `sync.RWMutex` protecting the `mappings` and `pending` maps. `removeMappingLocked` takes the `*Mapping` itself and only acts if that exact mapping is still the one registered for its port: a delayed cleanup (e.g. the read loop of a control connection that was already closed, or of one that was replaced by a takeover) must not tear down a newer registration.
- **`Server.shutdownOnce` / `shutdownDone`** — `sync.Once` makes `Shutdown()` idempotent; `shutdownDone` is closed when its cleanup has finished and is what `Run` waits for.
- **Client `session`** — Each control connection is owned by a `session` value (conn, bufio reader/writer, `lastPong`) used only by that session's goroutines, so a reconnect never races with the cleanup of the session it replaces. `Client.mu` guards the one shared field, `controlConn`, which `Stop` closes; it is published and checked under the same lock as `done`, so a connection can never be left behind unclosed.
- **`Client.stopOnce` / `Multi.stopOnce`** — `sync.Once` protecting `Stop()` from double-close panic on `done`.
- **`common.verbose`** — An `atomic.Bool` for thread-safe read/write of the verbose logging flag.

### Graceful Shutdown

Both server and client listen for `SIGINT`/`SIGTERM` via `os/signal`:

- **Server**: `Shutdown()` (idempotent via `sync.Once`) signals `done` (accept loops and health checks stop), closes the listener, then for each mapping sends a `shutdown` notice (bounded by a 1s write deadline) and removes it: listener, control connection and pending connections. `Run` returns only after all of that.
- **Client**: `Stop()` closes the `done` channel (unblocking retry waits) and the current control connection (unblocking handshake reads and the read loop). `Run` returns nil when stopped, even if the read loop ended with an error.

### Protocol

JSON line protocol (`\n`-delimited). All messages have a `"type"` field. After a successful `join`/`join_ok` exchange, the data connection switches to raw TCP passthrough — no more JSON framing. Messages exceeding 4096 bytes are rejected with an error. New fields are optional (`client_id`), so old and new binaries interoperate in both directions; only reconnect takeover and half-close need both ends on 1.3.

### Error Responses

Error messages use the proper protocol structs (`RegisterError`, `JoinError`) instead of generic maps, ensuring consistent serialization and correct field presence (e.g., `JoinError.ConnID`).

### Logging

Peer-supplied text (client name, local address) goes through `common.Sanitize` before it is logged, so it cannot break out into its own line or carry terminal escape sequences. What remains is still on the same `[INFO]` line, which is why the fail2ban filter documented in doc.md is anchored to `[WARN]` at the line start.
