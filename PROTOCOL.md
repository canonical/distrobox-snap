# toolboxd / toolbox-shell protocol

Version 1 over a Unix stream socket. The server (`toolboxd`) chooses the
container and backend command; the client (`toolbox-shell`) only supplies
terminal geometry, an allowlisted environment, stdin bytes, resizes and
signals.

## Transport and security

- Unix domain socket, `SOCK_STREAM`, created by `toolboxd` with mode `0600`
  from the start via a temporary umask (no chmod-by-path race) in a directory
  that must be owned by the daemon user and not group/world writable. The
  daemon defaults to `$XDG_RUNTIME_DIR/toolbox.sock`; `toolbox-shell`
  resolves explicit `-socket`, else `/run/user/<uid>/snap.<slot-instance>/toolbox.sock`
  when its executable/argv path is `/snap/<slot-instance>/{current,<revision>}/bin/toolbox-shell`,
  else `$XDG_RUNTIME_DIR/toolbox.sock` (see README for the full contract).
- On every accepted connection the server checks peer credentials with
  `SO_PEERCRED`. The peer UID must equal the daemon's configured allowed UID
  (the current user). Otherwise the server sends an `Error` frame with code
  `permission` and closes the connection.
- The socket path is removed at orderly daemon shutdown only if it still
  matches the daemon's socket identity. At startup an existing path is
  probed with a short `DialTimeout`: a live socket is refused (no unlink), a
  refused (stale) socket owned by the current user is re-checked by identity
  and replaced, and a non-socket, symlink, or other-user socket is never
  replaced.
- No client-controlled command, argv or container name exists in the
  protocol. The server's configured default container is the only scope.
- Environment variables are limited to an allowlist and 32 entries; `SNAP*`
  and `LD_*` variables are scrubbed from the daemon environment before
  spawning the child.
- All frame sizes and fields are bounded (see limits below). Server frame
  writes carry a write timeout (default 5s); a non-reading client is dropped
  and its session terminated rather than blocking the server.

## Framing

Every frame is:

```
uint32 payload_length (big endian)
uint8  message_type
byte   payload[payload_length]
```

- Maximum frame payload: 65,536 bytes. Larger lengths are rejected before
  allocating the payload.
- Unknown message types are rejected.
- After the handshake, malformed, oversized, unknown or truncated frames get
  an `Error(protocol)` frame when the stream's write side is still open, then
  the session is terminated. A clean EOF at a frame boundary is a client
  disconnect, not a protocol error.
- A single connection carries one handshake and one session.

## Message types

| ID | Name       | Direction | Payload |
|----|------------|-----------|---------|
| 1  | `Hello`    | C -> S    | `uint16 version` |
| 2  | `HelloAck` | S -> C    | `uint16 version` |
| 3  | `Start`    | C -> S    | `uint16 rows, cols, xpixel, ypixel; uint16 envCount; env entries` |
| 4  | `Started`  | S -> C    | `uint16 nameLen; byte name[nameLen]` (configured container) |
| 5  | `Data`     | both      | 0..32,768 raw bytes (PTY/stdin stream) |
| 6  | `Resize`   | C -> S    | `uint16 rows, cols, xpixel, ypixel` |
| 7  | `EOF`      | C -> S    | empty |
| 8  | `Signal`   | C -> S    | `uint8 signal` |
| 9  | `Exit`     | S -> C    | `int32 exitCode; int32 signal` |
| 10 | `Error`    | S -> C    | `uint16 code; UTF-8 text (0..512 bytes)` |
| 11 | `Close`    | C -> S    | empty |

All integers are big endian. `uint16`/`uint32`/`int32` fields are fixed
width.

### `Start` environment entries

`envCount` is at most 32. The client enforces the cap before sending (it
keeps all allowlisted non-`LC_*` variables first and includes sorted `LC_*`
variables up to the limit), and the server rejects larger counts. Each entry
is:

```
uint16 keyLen
uint16 valLen
byte   key[keyLen]
byte   value[valLen]
```

Rules, enforced by both sides:

- `key` must match `^(TERM|COLORTERM|VTE_VERSION|LANG|LC_[A-Za-z0-9_]+|DISPLAY|WAYLAND_DISPLAY|XAUTHORITY|XDG_SESSION_TYPE|XDG_CURRENT_DESKTOP|XDG_SESSION_DESKTOP|PULSE_SERVER|PIPEWIRE_RUNTIME_DIR)$`, length 1..64.
- `value` is valid UTF-8, contains no NUL, CR or LF, length 0..1024.
- Key-specific value rules:
  - `VTE_VERSION`: non-empty decimal digits only (`^[0-9]{1,10}$`); forwarded
    so VTE shell integration (OSC 7) can activate inside the container.
  - `DISPLAY`: non-empty, only `A-Za-z0-9._:/+@=-` (for example `:0` or
    `localhost:10.0`).
  - `WAYLAND_DISPLAY`, `XAUTHORITY`, `PIPEWIRE_RUNTIME_DIR`: a clean absolute
    path using only `A-Za-z0-9._-+/@%=,:`. The client normalizes a relative
    `WAYLAND_DISPLAY` such as `wayland-0` against its own `XDG_RUNTIME_DIR`
    before sending, so the container receives an absolute socket path even
    though the container's `XDG_RUNTIME_DIR` may stay `snap.distrobox`. A
    relative `WAYLAND_DISPLAY` is dropped if the client has no absolute
    `XDG_RUNTIME_DIR`.
  - `PULSE_SERVER`: an absolute path, optionally prefixed with `unix:` (for
    example `unix:/run/user/1000/pulse/native`).
  - `XDG_SESSION_TYPE`, `XDG_CURRENT_DESKTOP`, `XDG_SESSION_DESKTOP`:
    non-empty, only `A-Za-z0-9._:+-`.
- Duplicate keys are rejected.
- Trailing bytes in the payload are rejected.
- Keys outside the allowlist (for example `LD_PRELOAD`, `SNAP_NAME`, `PATH`,
  `HOME`, `XDG_RUNTIME_DIR`, `DBUS_SESSION_BUS_ADDRESS`) are rejected with
  `Error` code `bad_request`.

The client's `XDG_RUNTIME_DIR` is used only to normalize relative
`WAYLAND_DISPLAY` and is not forwarded; arbitrary variables are never
forwarded. The server builds the child environment from its own environment
with every key starting with `SNAP` or `LD_` removed, then overlays the
client's allowlisted variables (client values win for the same key). The
snap wrappers preserve these variables, and upstream Distrobox's
`containermanager.FilterEnvVars` forwards them to `podman exec --env=KEY=VALUE`
so the container shell and graphical/audio clients receive them.

### Terminal geometry

- `rows` and `cols` are at most 4096; pixel dimensions are `uint16` and may
  be 0.
- `Start` carries the initial size, applied to the PTY slave before the
  child is started.
- `Resize` updates the PTY master with `TIOCSWINSZ`, so the kernel delivers
  `SIGWINCH` to the child's foreground process group.
- The client clamps `rows`/`cols` to these bounds before sending both `Start`
  and `Resize` (preserving pixel dimensions). The server rejects out-of-range
  geometry in either message (`bad_request` for `Start`, `protocol` for
  `Resize`).

### Signals

`Signal` carries one byte and accepts only:

| Number | Signal |
|--------|--------|
| 1      | SIGHUP |
| 2      | SIGINT |
| 3      | SIGQUIT |
| 15     | SIGTERM |

The server sends the signal to the child's process group (`kill(-pid, sig)`).
No other signals are accepted. `SIGTSTP`/`SIGCONT` job-control signalling is
intentionally unsupported (there is no resume path); `SIGTSTP` is rejected as
a protocol error. The client catches and ignores an external `SIGTSTP` rather
than forwarding it or suspending with the terminal raw. Typed Ctrl-Z bytes
still travel as `Data` into the server PTY line discipline, where an
interactive shell can manage its own jobs.

### Exit status

`Exit` is sent once by the server after the child has exited and the PTY
output has been drained:

- Normal exit: `exitCode` in 0..255, `signal` = 0.
- Signal termination: `exitCode` = 0, `signal` = terminating signal number
  (1..64). Clients propagate `128 + signal`.

After writing `Exit`, the server closes the connection. `Exit` is always the
last session frame from the server; output data is sent before it.

### Errors

`Error` codes:

| Code | Name          | Meaning |
|------|---------------|---------|
| 1    | `protocol`    | malformed frame, unexpected message, invalid payload |
| 2    | `version`     | unsupported protocol version |
| 3    | `bad_request` | invalid Start request, environment or container |
| 4    | `permission`  | peer UID rejected or credentials unavailable |
| 5    | `backend`     | backend command could not be started |
| 6    | `busy`        | session limit reached |
| 7    | `internal`    | internal server failure |
| 8    | `shutdown`    | daemon is shutting down |

Error text is sanitized to valid UTF-8 and truncated to 512 bytes.

## State machine

```
client                                  server
  |-- Hello(version=1) ----------------->|
  |<------------------- HelloAck(1) -----|   (version mismatch: Error(version) + close)
  |-- Start(winsize, env) -------------->|
  |                                       |   validate, spawn backend on server PTY
  |<------------------- Started(container)|  (failure: Error + close)
  |<------------------- Data ------------|   (stdout+stderr from PTY)
  |-- Data ----------------------------->|   (stdin to PTY)
  |-- Resize --------------------------->|   (TIOCSWINSZ -> SIGWINCH)
  |-- EOF ------------------------------>|   (half-close stdin; output continues)
  |-- Signal --------------------------->|   (forward allowed signal to child pgrp)
  |-- Close ---------------------------->|   (request orderly session termination)
  |<------------------- Data/Error -----|
  |<------------------- Exit ------------|
  |<------------------- EOF/close -------|
```

The server bounds receiving `Hello`/`HelloAck` and `Start` with its handshake
timeout (default 5 seconds). The client uses its own short handshake timeout
for dial/Hello, then a separate `StartTimeout` (default 2 minutes) while
waiting for `Started`, because the server may auto-create the default
container before spawning the PTY session.

Before auto-creating the fixed default container, the `toolboxd` distrobox
backend calls the short-lived socket-activated `seed-import` user service over
the same-snap Unix socket `$XDG_RUNTIME_DIR/seed-import.sock` (mode `0600`,
owned by snapd's `snap.distrobox.seed-import.seed-import-socket.socket` unit)
under its existing auto-create lock. Each connection is handled by a fresh
`seed-import` process that first applies the same extrausers desktop-user
filter as `toolboxd` (non-desktop users exit 0 cleanly without provisioning,
opening the activation fd or touching Podman), then accepts one request and
exits. Its private RPC
(version 1, one bounded newline-delimited JSON request/response of at most
4 KiB) carries only the fixed image `localhost/ubuntu-toolbox:26.04` and fixed
container `ubuntu`, validates the peer UID with `SO_PEERCRED`, and rejects
any other scope. The service checks container/image existence first (skipping
without reading the seed when already present), verifies `SHA256SUMS` and the
OCI layout under `$SNAP/seed`, serializes imports with a per-user flock,
copies the verified OCI payload to a private temporary directory under
`$SNAP_USER_COMMON` and closes all seed handles before running the fixed local
OCI transport pull command. After ensuring the container, the server runs the fixed
`distrobox enter ubuntu` with the child working directory set to the
validated desktop user's home (`/home/<user>`), so the container login shell
starts there instead of inheriting the snap user unit's
`WorkingDirectory=/var/snap/distrobox/<rev>`. The toolbox protocol messages
and client-supplied values are unchanged; the client never names an image,
seed path or command, and a first-run import is covered by the client's
`StartTimeout`.

### Filtered D-Bus proxy lifecycle (isolated containers)

The toolbox wire protocol is unchanged. For isolated containers whose
profile snapshot uses `dbus.mode=proxy`, `toolboxd` owns the per-container
`xdg-dbus-proxy` lifecycle, including scanning isolated snapshots to ensure a
proxy for CLI-created containers and cleaning per-container profile/proxy
state after container removal. Containers see only
`/run/user/<uid>/toolbox-dbus/bus` (never the host session bus or system
bus); the proxy policy is profile-controlled (`allow`/`--talk`, opt-in
`own`/`--own`) and never client-controlled. The CLI `distrobox enter`
wrapper waits briefly for the per-container proxy socket to accept
connections before launching upstream enter; this does not add or change
any protocol message or client-supplied command/socket scope.

### Half-close and EOF

- Client `EOF` means the client will send no more stdin data. The server
  ignores later `Data` frames on that connection and keeps relaying PTY
  output.
- If the PTY line discipline is in canonical mode and `VEOF` is enabled, the
  server writes two `VEOF` characters (normally two `^D` bytes). Two are
  needed when a partial line is pending: the first makes the partial line
  available to the reader, the second signals end-of-file. If `VEOF` is
  disabled (`Cc[VEOF] == 0`, `_POSIX_VDISABLE`), no bytes are injected and
  only relay input is closed. In non-canonical mode (for example a
  readline-enabled shell), only relay input is closed as well.
- The client sends `EOF` when its stdin returns EOF or another read error
  (closed pipe, hung-up tty), but keeps the socket open and continues reading
  until `Exit` and transport EOF, so trailing output and exit status are not
  lost.

### Termination and disconnect

- On client `Close`, transport disconnect, protocol violation, or daemon
  shutdown while the direct child is alive, the server sends `SIGHUP` to the
  child's process group, then `SIGTERM` after the terminate grace period, then
  `SIGKILL`, reaping the direct child and closing the PTY.
- Escalation stops once the direct child has been reaped. Later timers never
  signal the process group again (avoiding PID-reuse races and not killing
  background processes left in the group). A background process can therefore
  outlive the direct child; if it keeps the PTY slave open, output draining
  stops after the drain timeout, the server closes the PTY master (waking the
  reader goroutine) and the session still ends with `Exit`. Such background
  processes are not tracked or killed after the direct child exits.
- The daemon stays running after a session ends or a client disconnects and
  accepts new connections. Daemon shutdown closes the listener, terminates
  active sessions, removes the socket and exits.
- If a non-reading client blocks session output writes, the write timeout
  drops the connection and initiates the same termination path.

## Limits summary

- Frame payload: 65,536 bytes.
- `Data` payload: 32,768 bytes per direction.
- `Start` env: 32 variables, key <=64 bytes, value <=1024 bytes.
- Terminal: rows/cols <=4096, pixel fields `uint16`.
- Error text: 512 bytes.
- Container name: 1..64 bytes matching
  `^[a-zA-Z0-9]+([._-][a-zA-Z0-9]+)*$`.
- Concurrent sessions: server-configurable (default 16); excess connections
  receive `Error(busy)` and are closed.
- Server frame write timeout: default 5 seconds.
