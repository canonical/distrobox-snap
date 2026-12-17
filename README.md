# distrobox-snap toolboxd / toolbox-shell (P1a PoC)

Standalone Go implementation of the cross-snap terminal bridge protocol and
server-side PTY relay. It is a local code and test prototype: no snap
packaging, snapd interfaces, Podman or VM work is included here.

## Components

- `toolboxd` — per-user daemon listening on a Unix socket (mode `0600`).
  It verifies the peer UID with `SO_PEERCRED`, allocates a server-side PTY
  via `/dev/ptmx` in the daemon's `/dev/pts` view, runs the fixed backend
  command (`distrobox enter <container>` by default), and relays bytes,
  resizes and signals. Strict-snap private devpts behavior is a P1b VM check.
- `toolbox-shell` — static client. It checks the protocol version, sends
  terminal size and an allowlisted environment (`TERM`, `COLORTERM`, `LANG`,
  `LC_*`, capped at 32 entries), puts the local terminal in raw mode,
  translates `SIGWINCH` into resize messages, forwards `SIGINT`/`SIGQUIT`,
  drains trailing output, restores the terminal on all return paths
  (including fatal signals), and propagates the child exit status.
  `SIGTERM`/`SIGHUP` restore the terminal and exit immediately; `SIGTSTP`
  job-control suspension is not forwarded (caught and ignored).
- `internal/protocol` — framing, message codecs and validation.
- `internal/pty` — Linux PTY allocation, winsize ioctls and raw mode.
- `internal/server` — listener, peer validation, environment scrubbing,
  backend injection, session relay and shutdown.
- `internal/client` — terminal client implementation.
- `PROTOCOL.md` — wire protocol specification.

## Build

Requires Go (standard library only, no external modules) and Linux for the
PTY syscalls.

```
CGO_ENABLED=0 go build -o bin/toolboxd ./cmd/toolboxd
CGO_ENABLED=0 go build -o bin/toolbox-shell ./cmd/toolbox-shell
```

The resulting binaries are statically linked (`CGO_ENABLED=0`).

## Usage

Run the daemon as the desktop user:

```
toolboxd -socket "$XDG_RUNTIME_DIR/toolbox.sock" -container ubuntu
```

Flags:

- `-socket PATH` — socket path (default `$XDG_RUNTIME_DIR/toolbox.sock`
  for the daemon; see "Socket path discovery" for the client default).
  Its parent directory must be owned by the current user and not group or
  world writable, and the path must fit Unix socket limits (107 bytes).
- `-container NAME` — fixed default container for all sessions (default
  `ubuntu`, validated against `^[a-zA-Z0-9]+([._-][a-zA-Z0-9]+)*$`).
- `-backend distrobox|exec` — default `distrobox`.
- `-distrobox PATH` — distrobox executable (default `distrobox`).
- `-backend-cmd "CMD ARGS"` — server-side test backend used with
  `-backend=exec` (for example `/bin/sh -i`); arguments are split on
  whitespace without shell quoting. This flag is for tests only.
- `-max-sessions N` — concurrent session cap (default 16).
- `-socket-mode 0600` — only `0600` is accepted.

Run a terminal client against it:

```
toolbox-shell
```

Inside the slot snap the default resolves to the slot's daemon socket; from
outside a snap use `-socket PATH` (or `$XDG_RUNTIME_DIR/toolbox.sock`). See
"Socket path discovery" below. The client accepts no positional arguments.
For local tests without Podman:

```
toolboxd -socket "$SCRATCH/tb/toolbox.sock" -backend exec -backend-cmd "/bin/sh -i" &
toolbox-shell -socket "$SCRATCH/tb/toolbox.sock"
```

## Socket path discovery

`toolbox-shell` resolves its default socket path in this order:

1. An explicit `-socket PATH` flag always wins.
2. If the executable path (from `os.Executable()` or `argv[0]`) matches
   `/snap/<slot-instance>/<revision>/bin/toolbox-shell` or
   `/snap/<slot-instance>/current/bin/toolbox-shell`, the default is
   `/run/user/<uid>/snap.<slot-instance>/toolbox.sock`. `<revision>` is a
   numeric store revision or `xN` local revision; `<slot-instance>` may be a
   parallel-instance name such as `distrobox_foo`, which yields
   `/run/user/<uid>/snap.distrobox_foo/toolbox.sock`. Only `bin/toolbox-shell`
   under the slot root matches; paths containing `.` or `..` components are
   rejected.
3. Otherwise `$XDG_RUNTIME_DIR/toolbox.sock` is used when set.

The slot path is derived from the executable/argv path, not from slot-only
environment variables such as `$SNAP` or `$SNAP_NAME`. This is required
because a strict client snap's `$XDG_RUNTIME_DIR` is its own private
`/run/user/<uid>/snap.<client>` directory, whereas the daemon (in the slot
snap) listens under `/run/user/<uid>/snap.<slot-instance>/toolbox.sock`. The
daemon itself defaults to its own `$XDG_RUNTIME_DIR/toolbox.sock`, which is the
slot snap's private runtime directory when started as a snap user service.

## Security properties

- Socket created with mode `0600` from bind time using a temporary umask
  (no chmod-by-path); parent directory ownership/mode is validated. A live
  socket is probed and refused, never unlinked; only an owned stale socket
  is replaced after an identity re-check. Removal at shutdown checks socket
  identity.
- `SO_PEERCRED` check requires the connecting UID to match the daemon user;
  mismatches receive `Error(permission)` before any handshake or spawn.
- Fixed scope: no client-supplied command, argv or container name is
  accepted; sessions always use the configured default container. With the
  `distrobox` backend, whether/how `distrobox enter <configured-container>`
  creates that default container is delegated to distrobox (not implemented
  or tested in this PoC).
- Environment allowlist (`TERM`, `COLORTERM`, `LANG`, `LC_*`) validated on
  both sides and capped at 32 entries client-side; `SNAP*` and `LD_*`
  scrubbed from the daemon environment before spawning the child.
- Bounds on frame size, data chunks, environment entries, terminal size,
  error text, container names, session count and per-frame client write
  timeout (default 5s); a non-reading client is dropped and its session
  terminated. The client clamps both initial `Start` geometry and later
  `Resize` geometry to the same row/column limits; the server rejects
  out-of-range geometry in either message.
- Malformed, truncated, oversized, unknown or unexpected messages get
  `Error(protocol)` when the stream write side is open and terminate only that
  session; clean EOF is treated as disconnect. The daemon stays available.
- On client disconnect/termination while the direct child is alive, the
  server escalates `SIGHUP` -> `SIGTERM` -> `SIGKILL` on the child process
  group and reaps the direct child. Escalation stops once the direct child is
  reaped; background processes left in that group are not signaled afterward
  (PID-reuse safety) and may survive, though a session ends after the drain
  timeout if one holds the PTY slave open.
- Client restores the local terminal termios on normal exit, error, fatal
  signal, or connection loss, and ignores `SIGPIPE` so a closed stdout cannot
  kill it while the terminal is raw. Fatal signals restore the terminal and
  exit immediately even if stdout is stalled; the stdin pump is cancelable
  (using `ppoll` on the raw descriptor, so high-numbered stdin fds work
  without the `select(2)` `FD_SETSIZE` limit) and waited for before `Run`
  returns. External `SIGTSTP` is ignored (no SIGTSTP/SIGCONT forwarding);
  Ctrl-Z bytes still reach the PTY line discipline.

## Tests

Tests are local only and need `/dev/ptmx` and `/dev/pts` (no Podman, no
snapd, no VM). Integration tests build both binaries with
`CGO_ENABLED=0` into a temporary directory.

```
export GOCACHE="$SCRATCH/gocache"     # keep bulk build output out of $HOME
export TMPDIR="$SCRATCH/tb"           # keep sockets/test files in RAM scratch
mkdir -p "$TMPDIR"
go test ./...
```

Coverage includes protocol codecs and malformed/truncated frames, handshake
and version rejection, spawn/exit status, environment allowlist, 32-entry
cap and `SNAP*`/`LD_*` scrubbing, initial winsize clamping and resize/SIGWINCH
delivery, snap slot socket-path derivation (revisions, `current`, parallel
instances, argv fallback, explicit `-socket` override), EOF/half-close
(partial-line two-VEOF, VEOF disabled) and non-canonical handling, signal
forwarding, TSTP no-wedge behavior, concurrent sessions, session limit, peer
UID rejection (real `SO_PEERCRED` and injectable hook), socket mode, parent
directory validation, live/stale/non-socket path handling, daemon
shutdown/reconnect, shutdown CPU spin regression, drain-timeout master
cleanup with a background PTY-holder, background-process escalation stop,
non-reading client write timeout, post-Started protocol errors vs clean EOF,
client raw-mode restoration on exit/error/disconnect/signal, stalled-stdout
SIGTERM, cancelable stdin pump including fds above `FD_SETSIZE`, local
`SIGWINCH` translation, and trailing output/exit-code propagation.

## Not covered (P1b / snap integration)

- Strict snap confinement behavior for `/dev/pts` (private devpts per
  snap), `userns`/`toolbox` interface rules and socket path exposure across
  snaps.
- Running real `distrobox`/Podman and container auto-creation.
- Terminal integration (Ptyxis, OSC 777) and snap packaging/systemd unit.
