# distrobox-snap toolboxd / toolbox-shell (P1a PoC)

Standalone Go implementation of the cross-snap terminal bridge protocol and
server-side PTY relay. It is a local code and test prototype: no snap
packaging, snapd interfaces, Podman or VM work is included here.

## Components

- `toolboxd` — per-user daemon listening on a Unix socket (mode `0600`).
  It verifies the peer UID with `SO_PEERCRED`, allocates a PTY in its own
  mount namespace/devpts instance, runs the fixed backend command
  (`distrobox enter <container>` by default), and relays bytes, resizes and
  signals.
- `toolbox-shell` — static client. It checks the protocol version, sends
  terminal size and an allowlisted environment (`TERM`, `COLORTERM`, `LANG`,
  `LC_*`), puts the local terminal in raw mode, translates `SIGWINCH` into
  resize messages, forwards signals, drains trailing output, restores the
  terminal on all return paths, and propagates the child exit status.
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

- `-socket PATH` — socket path (default `$XDG_RUNTIME_DIR/toolbox.sock`).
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
toolbox-shell -socket "$XDG_RUNTIME_DIR/toolbox.sock"
```

The client accepts no positional arguments. For local tests without Podman:

```
toolboxd -socket "$SCRATCH/tb/toolbox.sock" -backend exec -backend-cmd "/bin/sh -i" &
toolbox-shell -socket "$SCRATCH/tb/toolbox.sock"
```

## Security properties

- Socket created with mode `0600` (temporary umask plus explicit chmod).
- `SO_PEERCRED` check requires the connecting UID to match the daemon user;
  mismatches receive `Error(permission)` before any handshake or spawn.
- Fixed scope: no client-supplied command, argv or container name; the only
  auto-created container target is the configured default container.
- Environment allowlist (`TERM`, `COLORTERM`, `LANG`, `LC_*`) validated on
  both sides; `SNAP*` and `LD_*` scrubbed from the daemon environment before
  spawning the child.
- Bounds on frame size, data chunks, environment entries, terminal size,
  error text, container names and session count.
- Malformed, truncated, oversized or unexpected messages are rejected and
  terminate only that session; the daemon stays available.
- On client disconnect/termination the server stops the child with
  `SIGHUP` -> `SIGTERM` -> `SIGKILL` and reaps it; no orphaned child.
- Client restores the local terminal termios on normal exit, error,
  forwarded fatal signal, or connection loss, and ignores `SIGPIPE` so a
  closed stdout cannot kill it while the terminal is raw.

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
and version rejection, spawn/exit status, environment allowlist and
scrubbing, initial winsize and resize/SIGWINCH delivery, EOF/half-close and
VEOF translation, signal forwarding, concurrent sessions, session limit,
peer UID rejection (real `SO_PEERCRED` and injectable hook), socket mode and
stale/non-socket path handling, daemon shutdown/reconnect, client raw-mode
restoration on exit/error/disconnect/signal, local `SIGWINCH` translation,
and trailing output/exit-code propagation.

## Not covered (P1b / snap integration)

- Strict snap confinement behavior for `/dev/pts` (private devpts per
  snap), `userns`/`toolbox` interface rules and socket path exposure across
  snaps.
- Running real `distrobox`/Podman and container auto-creation.
- Terminal integration (Ptyxis, OSC 777) and snap packaging/systemd unit.
