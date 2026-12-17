# distrobox-snap (Distrobox v2 + rootless Podman snap)

Snap packaging skeleton for the Ubuntu Core Desktop mutable CLI
environment: rootless Podman with Distrobox v2, wrapped for strict snap
confinement using the C1 configuration (native overlayfs, pasta,
`cgroupfs`, host file-capped uidmap helpers, nested container AppArmor
profile). It also carries the P1a `toolboxd`/`toolbox-shell` protocol
implementation; the user daemon and the `toolbox` snapd interface are
follow-up work. The `distrobox` app uses the `rootless-container` snapd
interface for container runtime policy.

## Repository layout

- `cmd/toolboxd`, `cmd/toolbox-shell` — P1a cross-snap terminal bridge
  (static Go binaries; protocol in `PROTOCOL.md`).
- `cmd/distrobox-wrapper` — scrubs `LD_*`/`SNAP_*`, writes config and
  helper script copies under `$SNAP_USER_COMMON` on revision change, and
  execs the upstream Distrobox v2 binary with stable paths.
- `cmd/podman-wrapper` — installed as `$SNAP/bin/podman`; gives the staged
  `podman`/helpers their staged library and configuration paths.
- `cmd/crun-wrapper` — installed as `$SNAP/bin/crun-wrapper` with per-app
  symlinks `crun-wrapper-<app>`; resolves
  `snap.<instance>.<app>//container` from its own invocation path and
  writes it into the OCI config before execing the staged `crun`.
- `internal/snapenv` — snap path resolution, config rendering, env
  scrubbing and revision-safe user provisioning.
- `internal/crunwrap` — crun wrapper profile resolution and OCI config
  rewriting.
- `snap/snapcraft.yaml` — snapcraft recipe (`core26`, strict, amd64 +
  arm64, `grade: devel` while the daemon and toolbox interface are still
  missing).
- `snap/patches/distrobox-v2-snap.patch` — minimal upstream patch for
  refresh-stable executable paths, offline icon generation, unreadable
  optional config files, and scrubbing snap paths/env vars from container
  environments.

## Upstream Distrobox pin

Pinned to tag **`2.0.0-rc.5`**, commit
`564aaf9af6ad042bb06e96360a67de6930fa200d` of
`https://github.com/89luca89/distrobox.git`. Snapcraft fetches it via
`source-tag`/`source-commit`; the patch lives in
`snap/patches/distrobox-v2-snap.patch`.

The patch makes these upstream v2 behaviors snap-safe:

- `DISTROBOX_PATH` (set by the wrapper to `/snap/bin/<instance>`) is used
  for generated desktop entries and the container-visible executable
  path instead of revisioned `os.Executable()` paths.
- `DBX_LOCAL_ICON_DIR` copies the shipped distro icons into the user icon
  cache without network access; offline entry generation never tries to
  download a logo.
- Unreadable optional config files (`~/.distroboxrc`, denied by the
  strict home interface) are treated as absent.
- Snap-private `/snap/...` PATH entries and snap/LD/containers env vars
  are not forwarded into containers.

## Podman stack and confinement configuration

`snap/snapcraft.yaml` stages `podman`, `conmon`, `crun`, `passt`,
`catatonit`, `netavark`, `aardvark-dns`, `golang-github-containers-common`
and `ca-certificates` from the core26 archive. `fuse-overlayfs` is not
staged (native overlayfs works) and `uidmap` binaries are explicitly
excluded; the wrapper links `/var/lib/snapd/hostfs/usr/bin/newuidmap`
and `newgidmap` (file-capped host helpers) into `$SNAP_USER_COMMON/bin`.
Docs, manuals, completions, systemd units, `podman-testing`, `quadlet`,
netavark's connection tester and the apt-pulled CNI plugins are pruned.

On revision change (stamp file under `$SNAP_USER_COMMON`) the distrobox
wrapper writes:

- `$SNAP_USER_COMMON/.config/containers/storage.conf` — overlay driver,
  `skip_mount_home = "true"`, `runroot`/`graphroot` under
  `$SNAP_USER_COMMON` so containers survive refreshes.
- `$SNAP_USER_COMMON/.config/containers/apps/<app>/containers.conf` —
  `keyring = false`, `runtime = "crun"` mapped to
  `$SNAP/bin/crun-wrapper-<app>`, `default_rootless_network_cmd`/
  `rootless_networking = "pasta"`, `lock_type = "file"`,
  `cgroup_manager = "cgroupfs"`, staged helper/seccomp/policy paths.
- Stable copies of `distrobox-init`, `distrobox-export` and
  `distrobox-host-exec` under `$SNAP_USER_COMMON/distrobox-scripts`
  (so container bind mounts stay valid across refreshes and helper
  updates are picked up).

The `distrobox` app plugs `home`, `network`, `network-bind` and
`rootless-container` (the super-privileged C1 container policy,
replacing plain `userns`). The `toolbox-shell` app deliberately has no
container privileges. The future `toolboxd` app will also need its own
`rootless-container` plug.
Do not enable Podman's systemd cgroup manager: C1 showed D-Bus
`StartTransientUnit` is a sandbox escape.

## Build and tests

Host tests (unit + protocol/PTY integration; no snapd or VM needed):

```
export GOCACHE="$SCRATCH/gocache"
export TMPDIR="$SCRATCH/tb"
mkdir -p "$TMPDIR"
go test ./...
```

`go test ./...` covers the wrapper config generation, env scrubbing,
revision-change path stability, crun AppArmor profile resolution and OCI
config injection, alongside the existing P1a tests.

Build the snap from this repo (LXD build; clean up afterward):

```
env -u no_proxy -u NO_PROXY snapcraft pack
```

The built snap lands in the repo root; inspect it with `unsquashfs -l`
or `unsquashfs`. Runtime VM checks (rootless container creation under
strict confinement with the `rootless-container` interface) are deferred
to R4/V3.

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

## Build (binaries)

Requires Go (standard library only for toolboxd/toolbox-shell and the
wrappers, no external modules) and Linux for the PTY syscalls.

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
  (no chmod-by-path); parent directory ownership/mode are validated. A live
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

Wrapper coverage additionally includes containers/storage config
generation, revision-change regeneration, per-app config isolation,
`SNAP_*`/`LD_*` env scrubbing, stable `DISTROBOX_PATH` and helper-script
paths, crun wrapper path/profile resolution (including parallel instances
and future `toolboxd`), OCI config profile injection, and staged library
path setup.

## Not covered (R4 / V3)

- Strict VM runtime checks of Distrobox v2 containers with the
  `rootless-container` snapd interface (C2 policy and seccomp delta).
- `toolboxd` user service, auto-creation of the default container and
  terminal integration (Ptyxis, OSC 777).
- Host desktop entry/icon visibility: the wrapper keeps XDG config/data
  under `$SNAP_USER_COMMON` because the strict home interface denies
  top-level hidden home directories; exporting entries/icons to the host
  desktop needs future interface work.
- Preseeded read-only image store and VM verification of the hostfs
  uidmap symlinks under the `rootless-container` policy.
- `arm64` package availability and VM verification (recipe declares arm64
  with the same stage-packages).
