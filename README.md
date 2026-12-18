# distrobox-snap (Distrobox v2 + rootless Podman snap)

Snap packaging for the Ubuntu Core Desktop mutable CLI environment:
rootless Podman with Distrobox v2, wrapped for strict snap confinement
using the C1 configuration (native overlayfs, pasta, `cgroupfs`, host
file-capped uidmap helpers, nested container AppArmor profile). The
`distrobox` CLI and the per-user `toolboxd` service use the
`rootless-container` snapd interface for container runtime policy.
`toolboxd` runs as a user-scope daemon, listens on the snap-private
`toolbox.sock`, auto-creates the fixed default `ubuntu` container from
the local offline image, and pairs with the static `toolbox-shell`
client through the `toolbox` snapd interface. `toolboxd` also filters
the globally enabled user-manager starts so only real extrausers
desktop accounts run it. The `ubuntu-toolbox-seed` content snap is
mounted read-only at `$SNAP/seed` through a content plug attached only
to the short-lived socket-activated `seed-import` user service. On
request from `toolboxd`, that service verifies `SHA256SUMS`, copies the
OCI layout to a private temporary directory, closes the seed, and imports
it offline into each user's writable native overlay storage before
auto-creating the default container.

## Repository layout

- `cmd/toolboxd`, `cmd/toolbox-shell` — cross-snap terminal bridge
  (static Go binaries; protocol in `PROTOCOL.md`). `toolboxd` is the
  `daemon-scope: user` service in the snap; `toolbox-shell` is the
  privilege-free static client.
- `cmd/seed-import` — short-lived socket-activated user service. It
  first applies the `userfilter` desktop-user check (non-desktop
  activations exit 0 cleanly before provisioning or opening the
  activation fd); then systemd passes the listening fd from the
  snapd-generated socket unit
  (`snap.distrobox.seed-import.seed-import-socket.socket`) and the process
  accepts one toolboxd connection, handles one fixed-scope request, and
  exits so the next activation gets a fresh mount namespace and seed view.
- `internal/userfilter` — desktop-user check against Ubuntu Core's
  extrausers passwd database (`/var/lib/extrausers/passwd`) plus
  `SNAP_REAL_HOME`, rejecting root, system users, GDM dynamic
  greeter/wizard users (systemd userdb only, `/run/gdm3/home/...`) and
  accounts without `/home/<name>`.
- `cmd/distrobox-wrapper` — scrubs `LD_*`/`SNAP_*`, writes config and
  helper script copies under `$SNAP_USER_COMMON` on revision change,
  intercepts `create` for the non-classic profiles `default`/`strict`
  (legacy `--profile isolated` is a compatibility alias for `strict`),
  reconciles existing schema v2 containers on `enter`, injects classic
  profile labels for `--profile classic`, and execs the upstream
  Distrobox v2 binary with stable paths for classic containers and all
  other commands.
- `internal/profile` — schema v2 toolbox profile JSON
  (`config/toolbox-profile.json`), defaults
  (`default_profile=default`; `default`/`strict`/`classic`), in-memory
  v1 migration (`isolated` -> `strict`), directory-share validation,
  canonicalization and deterministic ordering, and atomic per-container
  snapshots (`containers/<name>/profile.json`, v2 with legacy v1 load).
  Schema v2 rejects the share `legacy` key and non-path-preserving
  targets; legacy targets exist only in memory for v1 files, and loaded
  v2 snapshots normalize missing defaults (such as `shm_size`).
- `internal/isolated` — isolated feature resolver (sockets/devices,
  validated shares), direct `podman create` argv builder, shared creator
  with private-home mountpoint stubs, XDG user-directory seeding,
  `~/Shared` creation and empty-stub cleanup on share removal,
  missing-directory handling, config-hash reconciliation
  planning/recreate, direct `podman exec`
  session preparation (strict env allowlist, private xauth copy) and
  `podman start`/setup-log waiting. Create/reconcile hold the shared
  per-container operation lock around podman create and snapshot writes.
- `internal/dbusproxy` — per-container `xdg-dbus-proxy` manager for
  isolated containers: exact argv/flags, pipe readiness wait, stderr
  journal logging, restart on unexpected exit while the container runs,
  container-removal cleanup and stable per-container runtime directories.
  Scanner and monitor skip containers whose shared operation lock is
  held by create/reconcile.
- `internal/wrapper` — CLI parser/interception for `distrobox create`
  (`--profile default|strict|classic`, legacy `isolated` alias for
  `strict`, unsupported-flag rejection with classic guidance) and
  `enter` reconciliation for schema v2 containers.
- `cmd/podman-wrapper` — installed as `$SNAP/bin/podman`; gives the staged
  `podman`/helpers their staged library and configuration paths. Isolated
  container commands run through a minimal sanitized podman environment.
- `internal/snapenv` additions — profile config path, collision-safe
  container slugs, per-container home/runtime/profile paths and profile
  labels (`manager=distrobox`, `distrobox.version=2`,
  `distrobox.unshare_groups=0`, `distrobox.snap.profile` =
  effective `default`/`strict`/`classic`, `distrobox.snap.profile.schema`
  = `2`; legacy `isolated` labels are accepted for routing and never
  auto-recreated).
- `cmd/crun-wrapper` — installed as `$SNAP/bin/crun-wrapper` with per-app
  symlinks `crun-wrapper-<app>`; resolves
  `snap.<instance>.<app>//container` from its own invocation path and
  writes it into the OCI config before execing the staged `crun`.
- `internal/snapenv` — snap path resolution, config rendering, env
  scrubbing and revision-safe user provisioning.
- `internal/seedimport` — offline seed verification/import helper and
  socket RPC client/service: SHA256SUMS + OCI layout validation,
  container/image skip before seed access, per-user flock recheck,
  hash-verified copy to a private temp dir under `$SNAP_USER_COMMON`,
  fixed local OCI pull from that copy, failed/interrupted cleanup, and
  systemd fd-3 activation.
- `internal/crunwrap` — crun wrapper profile resolution and OCI config
  rewriting.
- `snap/snapcraft.yaml` — snapcraft recipe (`core26`, strict, amd64 +
  arm64): `distrobox` CLI and `toolboxd` user service (`daemon: simple`,
  `daemon-scope: user`, `restart-condition: on-failure`, app-level
  `toolbox` slot, plugs `home`, `network`, `network-bind`,
  `rootless-container`, `opengl`, `wayland`, `x11`, `audio-playback`),
  short-lived `seed-import` user service (`daemon: simple`,
  `daemon-scope: user`, `restart-condition: never`, socket
  `$XDG_RUNTIME_DIR/seed-import.sock` mode `0600`, plugs `network-bind`,
  `rootless-container`, `ubuntu-toolbox-seed`) and privilege-free
  `toolbox-shell` client; top-level `toolbox` slot declares the
  `toolbox` interface and top-level `ubuntu-toolbox-seed` content plug
  targets `$SNAP/seed` read-only. Only `seed-import` references the
  content plug; `distrobox`/`toolboxd` share the snap-level
  display/audio and container plugs, and `audio-record` stays
  undeclared/unconnected. `xdg-dbus-proxy` (Ubuntu 26.04 package 0.1.7)
  is staged at `$SNAP/usr/bin/xdg-dbus-proxy` for the isolated proxy
  manager; no seed image change is required.
  `grade: devel` remains until the VM/interface checks complete.
- `snap/patches/distrobox-v2-snap.patch` — minimal upstream patch for
  refresh-stable executable paths, offline icon generation, unreadable
  optional config files, scrubbing snap paths/env vars from container
  environments, guarding optional `host-spawn` calls in the generated
  login profile, skipping host-only integration and the Distrobox PS1
  override in `distrobox-init` when `/run/.distrobox.isolated` or
  `/run/host` is absent, seeding absent `/etc/skel` files into isolated
  private homes, strict isolated env filtering / container-home workdir in
  upstream podman enter for
  containers labeled `default`, `strict` or legacy `isolated`, and an
  isolated guard in `distrobox-export` (no host desktop/autostart
  writes). Classic containers keep the upstream create/enter behavior.
- `snap/patches/resolve-subid-symlinks.patch` — shadow `commonio` patch
  (same as core-base-desktop) allowing `/etc/subuid` and `/etc/subgid`
  symlinks; applied to the archive shadow source by the
  `patched-libsubid` part to build the snap's `libsubid.so.5.0.0`.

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
- The generated bash/zsh/fish login profile calls `host-spawn` only when
  it is actually present. Distrobox v2's profile invokes `host-spawn` four
  times to import `XAUTHORITY`, `XAUTHLOCALHOSTNAME`, `WAYLAND_DISPLAY`
  and `DISPLAY` when unset; `host-spawn` is the external
  `1player/host-spawn` v1.6.0 binary that `distrobox-host-exec`
  opportunistically downloads during container init. The minimal offline
  seed has no `curl`/`wget`/network, so the download fails and the
  unguarded profile printed `host-spawn: command not found` on every login
  shell. Guarding the calls removes the warning while leaving
  `distrobox-host-exec` and profile variable import behavior unchanged
  whenever `host-spawn` is installed; the external helper itself is not
  bundled because it relies on the host's
  `org.freedesktop.Flatpak.Development.HostCommand` D-Bus service.

## Podman stack and confinement configuration

`snap/snapcraft.yaml` stages `podman`, `conmon`, `crun`, `passt`,
`catatonit`, `netavark`, `aardvark-dns`,
`golang-github-containers-common`, `ca-certificates` and
`xdg-dbus-proxy` from the core26 archive. `uidmap` binaries are explicitly excluded; the wrapper links
`/var/lib/snapd/hostfs/usr/bin/newuidmap` and `newgidmap` (file-capped
host helpers) into `$SNAP_USER_COMMON/bin`. No `fuse-overlayfs`,
`libfuse3` or setuid FUSE helpers are staged: storage uses the native
kernel overlayfs driver with per-user writable storage; the offline
`ubuntu-toolbox-seed` payload is imported into that per-user store by
`internal/seedimport`.
Docs, manuals, completions, systemd units, `podman-testing`, `quadlet`,
netavark's connection tester and the apt-pulled CNI plugins are pruned.

The archive `libsubid5` opens `/etc/subuid` and `/etc/subgid` with
`O_NOFOLLOW` and rejects Ubuntu Core's symlinks to the writable
extrausers files (V2b saw Podman log "cannot read subids" and fall back
to a single uid mapping). The `patched-libsubid` part therefore builds
shadow from the core26 archive source with
`snap/patches/resolve-subid-symlinks.patch` and installs only
`usr/lib/<triplet>/libsubid.so.5.0.0` plus the `libsubid.so.5` soname
symlink; the unpatched archive copy in `podman-stack` is removed, and
`uidmap` binaries are never staged. Both `podman-wrapper` and
`crun-wrapper` put `$SNAP/usr/lib/<triplet>` first in `LD_LIBRARY_PATH`
(shared `snapenv.SnapshotLibraryPath`), so Podman, its re-exec/child
processes, crun and helper binaries load the patched library from the
snap rather than the base or archive copy.

On revision change (stamp file under `$SNAP_USER_COMMON`) the distrobox
wrapper writes:

- `$SNAP_USER_COMMON/.config/containers/storage.conf` — native kernel
  `overlay` driver using only the per-user writable `runroot`/`graphroot`
  under `$SNAP_USER_COMMON` (so containers survive refreshes; the
  snap-confined path is kept, not real `~/.local/share/containers`),
  with `skip_mount_home = "true"`. No `mount_program`, `force_mask` or
  `additionalimagestores` are emitted; the shared RO store/fuse design
  was superseded in favor of per-user native overlay import from the
  `ubuntu-toolbox-seed` content snap.
- `$SNAP_USER_COMMON/.config/containers/apps/<app>/containers.conf` —
  `keyring = false`, `runtime = "crun"` mapped to
  `$SNAP/bin/crun-wrapper-<app>`, `default_rootless_network_cmd`/
  `rootless_networking = "pasta"`, `lock_type = "file"`,
  `cgroup_manager = "cgroupfs"`, staged helper/seccomp/policy paths.
- Stable copies of `distrobox-init`, `distrobox-export` and
  `distrobox-host-exec` under `$SNAP_USER_COMMON/distrobox-scripts`
  (so container bind mounts stay valid across refreshes and helper
  updates are picked up).

The `distrobox` app and the `toolboxd` app both plug `home`, `network`,
`network-bind`, `rootless-container` (the super-privileged C1 container
policy, replacing plain `userns`), `opengl`, `wayland`, `x11` and
`audio-playback` (the gadget's snap-level connections
`distrobox:opengl`, `distrobox:wayland`, `distrobox:x11`,
`distrobox:audio-playback` resolve once these app plugs are declared;
`audio-record` stays intentionally disconnected); `toolboxd`
additionally carries the app-level `toolbox` slot (the interface
supplies bind/listen/accept seccomp). The top-level
`ubuntu-toolbox-seed` content plug (`content: ubuntu-toolbox-seed`,
read-only target `$SNAP/seed`, gadget connection
`distrobox:ubuntu-toolbox-seed`) is referenced only by the short-lived
`seed-import` app, which also plugs `network-bind` (required for its
declared socket) and `rootless-container`. The `toolbox-shell` app
deliberately has no container privileges and no plugs.
Do not enable Podman's systemd cgroup manager or grant session D-Bus
`StartTransientUnit`: C1 showed that is a sandbox escape. `toolboxd`
now runs the isolated per-container filtered D-Bus proxy against the
host session bus (never a host D-Bus connection inside containers and
never systemd manager calls); the seed-import service uses only the
same-snap Unix socket under the snap-private user runtime directory.
The `rootless-container` AppArmor snippet already permits transitions to
`snap.<instance>.*//container`; `crun-wrapper-<app>` is installed for
`seed-import` as well as `distrobox`/`toolboxd`, so no new cross-app
policy was needed.

Podman 5.7's containers/image policy lookup uses
`$HOME/.config/containers/policy.json` or `/etc/containers/policy.json`
and ignores `XDG_CONFIG_HOME`. The `podman` wrapper therefore runs
Podman with `HOME=$SNAP_USER_COMMON`, where provisioning creates
`.config/containers/policy.json` as a symlink to the packaged
`$SNAP/etc/containers/policy.json`; no hidden file is created in the
real user home. `distrobox` and `toolboxd` themselves keep the real
HOME for container bind/home semantics.

## toolboxd user service and offline auto-create

`toolboxd` is generated as a global user-scope unit
(`snap.distrobox.toolboxd.service`), so systemd starts it in every user
manager (root, the GDM greeter, the first-boot wizard and real desktop
users). Before provisioning config, listening on the socket or creating
a container, it checks that the current UID is a regular account in
`/var/lib/extrausers/passwd` with home `/home/<name>`, a non-disabled
shell and matching `SNAP_REAL_HOME`. GDM's dynamic greeter/wizard
accounts are systemd-userdb-only with `/run/gdm3/home/...`; root and
system users are not in extrausers. Ineligible managers log a message
and exit 0 (so `restart-condition: on-failure` does not loop), leaving
no socket or container behind. The same check is repeated by the
backend before each session/auto-create as a defense in depth for an
already-running daemon.

On an eligible user's first session, the distrobox backend runs through
the snap wrapper environment (`$SNAP/bin/distrobox-wrapper` and
`$SNAP/bin/podman`; `toolboxd` resolves the snap layout, sets
`DISTROBOX_SNAP_APP=toolboxd`, restores the real home and XDG/containers
paths, and strips `DBX_*`/`CONTAINERS_*` overrides inherited from the
user manager). Under an in-process mutex plus an `flock` on
`$SNAP_USER_COMMON/toolboxd-create.lock`, it checks
`podman container exists ubuntu`. If the container is missing, it calls
the `seed-import` service over the same-snap Unix socket
`$XDG_RUNTIME_DIR/seed-import.sock` (snap-private
`/run/user/<uid>/snap.distrobox/seed-import.sock`) while holding that
lock, before the image/create steps:

- The `seed-import` app declares a snapd socket entry named
  `seed-import-socket`: `listen-stream:
  $XDG_RUNTIME_DIR/seed-import.sock`, `socket-mode: 0600`, daemon
  `simple`, `daemon-scope: user`, `restart-condition: never`. Snapd
  renders the user socket as `%t/snap.<instance>/seed-import.sock`
  (unit `snap.distrobox.seed-import.seed-import-socket.socket`) and
  starts `snap.distrobox.seed-import.service` on connection. Before
  provisioning user configuration, using the activation fd or touching
  Podman, the service applies the same `userfilter.Check` as `toolboxd`
  against `/var/lib/extrausers/passwd` and `SNAP_REAL_HOME`. Root, system
  users, GDM greeter/wizard/dynamic users, accounts absent from
  extrausers, disabled shells and home mismatches log a message and exit
  0 cleanly, so a global user-manager activation cannot import or create
  files/containers. An eligible desktop user proceeds: the service
  receives the listening fd via systemd socket activation (`LISTEN_FDS=1`,
  `LISTEN_PID`, fd 3), accepts one connection, checks `SO_PEERCRED` UID,
  handles exactly one bounded JSON request (`version`, fixed `image`
  `localhost/ubuntu-toolbox:26.04`, fixed `container` `ubuntu`), writes
  one response and exits. The socket unit keeps listening, so the next
  request activates a brand-new process with a fresh mount namespace and
  a fresh view of the current seed revision. No systemd D-Bus is used.
  Snapd globally enables user socket units and its socket schema has only
  `listen-stream`/`socket-mode` (no per-user condition), so non-desktop
  managers may still have an idle socket file such as
  `/run/user/0/snap.distrobox/seed-import.sock`; root owns its runtime
  and any activation exits cleanly 0 as above (documented residual
  limitation).
- In the service, `podman container exists ubuntu` and (unless an
  incomplete-import marker exists) `podman image exists
  localhost/ubuntu-toolbox:26.04` run first. If the container or image
  already exists, it returns `skipped` immediately without reading the
  seed or acquiring the lock (a removed/disconnected or refreshed seed is
  safe, and existing containers are unaffected).
- Otherwise it takes the per-user flock
  `$SNAP_USER_COMMON/seed-import.lock`, rechecks container/marker/image,
  and recovers a previous interrupted import by removing only the
  possibly partial tag recorded by the transient `.incomplete` marker and
  clearing the marker before retrying.
- It verifies every file listed in `$SNAP/seed/SHA256SUMS` plus the OCI
  layout (`oci/index.json`, `oci/oci-layout`, and all files under
  `oci/`) before touching Podman storage; any checksum, missing file,
  symlink or unlisted layout file fails clearly with no pull/rmi.
- It removes stale `.seed-import-*` temporary directories, creates a
  private `0700` temporary directory under `$SNAP_USER_COMMON`, copies
  only the verified `oci/` payload into it while re-hashing every copied
  file, and closes every seed file descriptor before starting Podman.
- It writes the transient `.incomplete` marker and imports offline from
  the private copy with the fixed command
  `podman pull oci:<temp>/oci:localhost/ubuntu-toolbox:26.04` (local OCI
  transport only, no registry/network pull). Podman never sees an open
  path into the content mount, so no long-lived Podman/pause process can
  pin the old seed mount namespace.
- There is no success marker file: local image presence is the source of
  truth. The temporary copy is removed on success and failure paths; a
  failed pull removes only a tag that was confirmed absent before the
  attempt, never a previous good image; the marker stays only if cleanup
  failed so a later run retries recovery.

After the service returns `imported` or `skipped`, the backend verifies
`podman image exists localhost/ubuntu-toolbox:26.04` and creates the
container according to the configured `default_profile` (`default` by
default; schema v1 `default_profile: isolated` migrates to `strict`): the
`default`/`strict` path uses the shared direct `podman create` creator
and saves `containers/<name>/profile.json` (schema v2 with config hash);
classic uses the upstream `distrobox create --name ubuntu --image
localhost/ubuntu-toolbox:26.04 --yes` path (the wrapper adds classic
profile labels). Existing containers route by their
`distrobox.snap.profile` label (`default`/`strict`/`classic`, legacy
`isolated` treated as direct sandbox strict); legacy unlabeled
containers (such as an older `ubuntu`) are treated as classic and never
auto-recreated.
A missing offline seed/image still fails without any network pull
attempt. Existing containers depend only on the user's imported storage,
so seed refresh/removal never affects them; a refreshed seed is copied
and imported on the next fresh import without restarting `toolboxd`.
After ensuring the container exists, it runs the fixed
`distrobox enter ubuntu` on the server PTY with `cmd.Dir` set to the
validated desktop user's home (`env.RealHome`, from `SNAP_REAL_HOME` and
verified by `userfilter.Check` against the extrausers home). Snapd's
user unit runs `toolboxd` with `WorkingDirectory=/var/snap/distrobox/<rev>`;
Distrobox passes its inherited cwd to `podman --workdir`, so without this
the container shell started in `/run/host/var/snap/distrobox/<rev>`.
Running `distrobox enter` from `/home/<user>` makes Distrobox's
`GetWorkDir` recognize the path is under the container home and start the
login shell in `/home/<user>`. The daemon emits no OSC 777 sequences
(container tracking belongs to the container shell environment, not the
daemon). Environment variables that conmon scrubs are not relied on: the
crun wrapper resolves its snap root/AppArmor profile from argv[0] and
builds its own library paths.

`toolbox-shell` has a separate 2-minute `StartTimeout` for waiting for
`Started` (default `HandshakeTimeout` remains 5s for Hello), so a slow
first offline container creation does not break the handshake.

## Graphical/audio session environment forwarding

`toolboxd`'s user unit starts before the desktop session environment is
imported, so its own environment lacks `DISPLAY`, `WAYLAND_DISPLAY`,
`XAUTHORITY`, `PULSE_SERVER` and related session variables; `toolbox-shell`
runs with the correct session environment. The protocol allowlist therefore
forwards `DISPLAY`, `WAYLAND_DISPLAY`, `XAUTHORITY`, `XDG_SESSION_TYPE`,
`XDG_CURRENT_DESKTOP`, `XDG_SESSION_DESKTOP`, `PULSE_SERVER` and
`PIPEWIRE_RUNTIME_DIR` from `toolbox-shell` to the `distrobox enter` child.

The client normalizes a relative `WAYLAND_DISPLAY` (`wayland-0`) to an
absolute path under its own `XDG_RUNTIME_DIR` (for example
`/run/user/1000/snap.ubuntu-desktop-session/wayland-0`) before sending.
`XAUTHORITY`, `PULSE_SERVER` (`unix:/run/user/...` or absolute path) and
`PIPEWIRE_RUNTIME_DIR` must already be absolute. Values are bounded and
restricted to safe path/charset characters, with no NUL/CR/LF; arbitrary
variables, `XDG_RUNTIME_DIR` and `DBUS_SESSION_BUS_ADDRESS` are not part of
the client-forwarded allowlist. The snap wrappers
(`snapenv.BuildDistroboxEnv`, `BuildToolboxdEnv`, `BuildPodmanEnv`) preserve
these variables, and upstream Distrobox's
`containermanager.FilterEnvVars` does not exclude them, so `distrobox enter`
forwards them via `podman exec --env=KEY=VALUE` into the container. Because
Distrobox mounts the host `/run/user/<uid>` into the container and `/run/host`
for the host root, the absolute paths resolve inside the container despite
the container's `XDG_RUNTIME_DIR` possibly remaining `snap.distrobox`.
Live verification with `xeyes` and `wev` inside the container remains a V4
check; `xeyes` works once these variables are present.

## Toolbox profiles: default, strict, and classic opt-in

The snap defaults to the schema v2 **default** profile: isolated
dotfiles in a private home plus only host `~/Shared` mounted read-write
at `/home/<user>/Shared`. Host `~/Shared` is created on first default
container create when absent (an existing symlink or non-directory is
rejected). **strict** keeps isolated dotfiles with zero automatic host
folder shares (explicit validated directory shares are still allowed)
and does not create `~/Shared`. **classic** remains the upstream
Distrobox opt-in path with full host sharing and explicitly records
`"isolation": "reduced"` in the profile metadata.

New private container homes seed `~/Shared` only when it is a configured
share. They also seed `.config/user-dirs.conf` with `enabled=False` and
`.config/user-dirs.dirs` with the unused XDG directories set to `$HOME`
and `XDG_DOWNLOAD_DIR` set to `$HOME/Shared` when `Shared` is shared
(otherwise `$HOME`), and never create `Desktop`, `Documents`,
`Downloads`, `Music`, `Pictures`, `Public`, `Templates`, or `Videos`.

The versioned user configuration lives at
`$SNAP_USER_COMMON/config/toolbox-profile.json` (atomic 0600 save;
provisioning creates the default v2 file without overwriting an existing
one). Per-container effective settings and resolved runtime feature state
are snapshotted at `$SNAP_USER_COMMON/containers/<name>/profile.json`
(schema v2; legacy v1 snapshots with `profile: isolated` and an
`isolated` block are read and treated as strict/direct-sandbox without
ever being auto-recreated; loaded v2 snapshots fill missing defaults
such as `shm_size` during validation). Private homes and runtime
directories use `$SNAP_USER_COMMON/homes/<slug>` and `runtime/<slug>`,
where `<slug>` is a lowercase, hash-suffixed collision-safe path
component derived from the container name.

```json
{
  "version": 2,
  "default_profile": "default",
  "classic": {"preset": "classic", "isolation": "reduced"},
  "default": {
    "network": "pasta",
    "shm_size": "512m",
    "home": {
      "mode": "isolated",
      "shares": [
        {"source": "Shared", "mode": "rw"}
      ]
    },
    "display": {"wayland": true, "x11": false},
    "audio": {"pipewire": true, "pulse": true},
    "devices": {
      "gpu": true,
      "controllers": false,
      "hidraw": false,
      "input": false,
      "usb": false,
      "alsa": false
    },
    "dbus": {
      "mode": "proxy",
      "allow": [
        "org.freedesktop.Notifications",
        "org.gtk.Notifications",
        "org.freedesktop.ScreenSaver",
        "org.gnome.ScreenSaver",
        "org.kde.StatusNotifierWatcher",
        "org.mpris.MediaPlayer2.*"
      ],
      "own": []
    },
    "ssh_agent": {"enabled": false},
    "privileged": false
  },
  "strict": {
    "network": "pasta",
    "shm_size": "512m",
    "home": {"mode": "isolated", "shares": []},
    "display": {"wayland": true, "x11": false},
    "audio": {"pipewire": true, "pulse": true},
    "devices": {
      "gpu": true,
      "controllers": false,
      "hidraw": false,
      "input": false,
      "usb": false,
      "alsa": false
    },
    "dbus": {
      "mode": "proxy",
      "allow": [
        "org.freedesktop.Notifications",
        "org.gtk.Notifications",
        "org.freedesktop.ScreenSaver",
        "org.gnome.ScreenSaver",
        "org.kde.StatusNotifierWatcher",
        "org.mpris.MediaPlayer2.*"
      ],
      "own": []
    },
    "ssh_agent": {"enabled": false},
    "privileged": false
  }
}
```

Defaults, shares and validation:

- `version` is `2`; `default_profile` is `default`, `strict` or
  `classic`. Missing/fresh configs get schema v2 defaults with
  `default_profile: "default"`. Schema v1 configs (`version: 1`, an
  `isolated` section, `default_profile: "isolated"`) are accepted and
  migrated in memory: old `isolated` maps to `strict`, old
  `default_profile: isolated` maps to `strict`, validated v1 explicit
  home/extra shares are preserved in memory (including validated v1
  targets as explicit legacy mounts, which must still pass the v1
  safe-target reserved-path/traversal checks), and unsupported v1
  constructs (for example `home.mode: "host"` in non-classic) are
  rejected clearly rather than silently exposing host paths. v1 config
  files are not rewritten automatically. Schema v2 JSON rejects the
  share `"legacy"` key and any non-path-preserving target; v1-migrated
  legacy targets are never serialized or honored in schema v2
  configs/snapshots (and cannot create new schema v2 containers), while
  existing v1 snapshots still load in memory for their containers.
- `default` starts with only `Shared` (`mode: "rw"`); `strict` starts
  with `home.shares: []` (zero automatic host folders). Edit a folder's
  `mode` to `"ro"`/`"rw"`, remove its entry to hide it, or add another
  directory share entry. Set `"shares": []` explicitly to remove all
  default entries. Removing an entry hides the mountpoint; on
  recreate/reconcile the removed empty mountpoint stub is deleted from
  the private home with non-recursive `rmdir` only, while non-empty
  directories and host paths are left untouched.
- Each `home.shares` entry is `{"source": "...", "mode": "ro"|"rw"}`
  (an optional `target` is accepted only when it exactly matches the
  derived path-preserving target; the v1 migration marker `"legacy"` is
  unknown and rejected in schema v2 with no bypass). `source` may be a clean relative path
  under the real home (`"Documents"`, `"Photos/Trips"`) or an existing
  clean absolute host path under the canonical real home
  (`"/home/alice/Documents"`); existing sources are canonicalized.
  Targets are derived as `/home/<user>/<relpath>` and are
  path-preserving. Validation rejects non-directories/single files,
  `..` traversal, absolute paths outside the real home, non-clean paths,
  symlink escapes outside the real home (including symlinks resolving to
  sensitive paths), hidden/dotfile paths (any dot-prefixed component,
  including top-level dotfiles such as `.ssh`/`.config`), top-level both
  `~/snap` and `~/bin`, and duplicate sources/targets. Podman storage
  (`$SNAP_USER_COMMON`, under `~/snap/...`) is therefore never exposed
  inside the container home.
- Missing host directories are valid: validation and start do not fail.
  The missing mount is skipped with a logged warning while its empty
  mountpoint stub is still pre-created inside the private home. All share
  mountpoint stubs are created component-safely inside
  `$SNAP_USER_COMMON/homes/<slug>` without following symlinks and without
  writing to the host `$HOME`. Nested/overlapping shares (for example
  `Photos` and `Photos/Trips`) are ordered deterministically
  parent-before-child by target depth then path so the more specific
  mount wins.
- `home.mode` must be `isolated` (private home); `host` is rejected for
  `default`/`strict` and is only available through `classic`'s upstream
  full-host-sharing path. `default`/`strict` never mount the full host
  home.
- `network`: `pasta` (default) or explicit `host` opt-in.
- `shm_size`: validated positive size with unit (default `"512m"`,
  for example `"1g"`), passed to `podman create --shm-size`. Invalid or
  unitless values are rejected.
- `ssh_agent`: `{"enabled": false}` stub for a future mediated proxy.
  `enabled: true` is rejected with a clear "not implemented" error; no
  SSH agent socket is ever mounted.
- `classic` caveat: classic containers intentionally share the full host
  home (including host dotfiles and `~/snap`) via the upstream bind mount
  and child container profile, so host files are readable/writable from
  the container even though the parent snap profile is confined. This is
  why classic metadata records `"isolation": "reduced"` and why classic
  is strictly opt-in (`--profile classic` or `default_profile: classic`).
  Non-classic profiles always use the private home.
- `display`: Wayland is on by default and binds only the resolved
  Wayland socket from the session (`wayland-0` symlinks are resolved and
  must stay under `/run/user/<uid>`). X11 is opt-in; only the matching
  `/tmp/.X11-unix/X<N>` path socket is bound and a private copy of the
  session xauth file is written into the container runtime directory as
  `/run/user/<uid>/Xauthority` (host `.Xauthority` is never bind-mounted).
  Sandbox containers keep a private IPC namespace (no `--ipc=host`);
  X11 MIT-SHM shared-memory transport is therefore unavailable across
  the boundary and clients fall back to the X11 socket transport.
- `audio`: PipeWire (`pipewire-0`) and PulseAudio (`pulse/native`) bind
  only those exact sockets; `pipewire-0-manager`, gcr, dconf, at-spi,
  SSH agent, systemd and snapd sockets and the raw host bus are never
  bound.
- `devices`: GPU is on by default and exposes only validated
  `/dev/dri/renderD*` nodes (never `/dev/dri/card*` or all of `/dev`).
  Controllers opt-in exposes only validated `/dev/input/js*` joystick
  nodes (never `/dev/input/event*`, mice or the `/dev/input` directory);
  hardware input via `devices.input=true` is rejected. Hidraw opt-in
  exposes only validated `/dev/hidraw*` nodes; USB/ALSA opt-in expose
  only `/dev/bus/usb` or `/dev/snd` when present. All device entries are
  checked as non-symlink nodes.
- `dbus`: `mode` is `proxy` (default) or `none`; `host`/direct/system
  modes are rejected. `allow` is the proxy `--talk` allowlist, defaulting
  to `org.freedesktop.Notifications`, `org.gtk.Notifications`,
  `org.freedesktop.ScreenSaver`, `org.gnome.ScreenSaver`,
  `org.kde.StatusNotifierWatcher` and `org.mpris.MediaPlayer2.*` (a
  `talk` JSON key is accepted as an alias). `own` is an opt-in `--own`
  allowlist (default empty, so no `--own` and no `--see` is emitted by
  default); the nested `dbus.proxy.own` JSON form is also accepted as
  an alias. Policy names are validated (including `.*` suffix support)
  and deny systemd1, the bus daemon/UpdateActivationEnvironment,
  secrets/keyring, Flatpak, portals, dconf, a11y/at-spi, gnome
  Shell/SessionManager, com.canonical/io.snapcraft and common system-bus
  services. Enabling own lets the container take ownership of a bus
  name (needed for GApplication single-instance names such as
  `org.xfce.mousepad`), but introduces a session-bus name collision /
  single-instance tradeoff: the first owner wins and the named service
  is visible/ownable by the container; only opt in for trusted names, or
  launch apps with `--disable-server` (for example
  `mousepad --disable-server`) when not using own.
  In `proxy` mode `toolboxd` runs a per-container `xdg-dbus-proxy` at
  `/run/user/<uid>/snap.distrobox/dbus-proxy/<container>/bus` (0700
  directory, real host runtime base derived from `uid`), with exact flags
  `--fd=3 unix:path=/run/user/<uid>/bus <socket> --filter --talk=...`
  followed by opt-in `--own=...` entries (optional `--log` only when
  debug is enabled). A sync pipe carries the readiness byte before
  container start/exec; closing it stops the proxy. The proxy directory
  is bind-mounted read-only as a directory at
  `/run/user/<uid>/toolbox-dbus` (verified socket connect works on a
  read-only bind, and directory binding keeps a recreated socket visible
  after restart), and containers receive
  `DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/<uid>/toolbox-dbus/bus`.
  The host `/run/user/<uid>/bus` is never bound or passed through; the
  generated login profile skips the classic host D-Bus default.
  `toolboxd` reconciles all sandbox container snapshots every 2s
  (default): existing default/strict (and legacy isolated) containers
  with `mode=proxy` get a managed proxy even when created through the
  CLI, `mode=none` has any proxy state removed, and snapshots plus proxy
  directories for removed containers are deleted promptly without
  removing a proxy for a running container. Create/reconcile and the
  scanner/monitor coordinate through a shared per-container flock at
  `$SNAP_USER_COMMON/locks/<container>.lock` (a stable path outside
  `containers/<name>` so snapshot directory cleanup never unlinks the
  locked inode): create/reconcile and `podman rm -f` + recreate hold it
  exclusively across the temporary container absence, while the scanner
  and monitor try-lock non-blockingly and skip locked containers. Locks
  are kernel flocks released automatically when a holder exits or
  crashes; once free, the scanner still cleans snapshots and proxy
  directories for truly removed containers. `toolboxd` also restarts a
  proxy on unexpected exit while the container runs and stops proxies on
  toolboxd exit while preserving per-container directory inodes. CLI
  `distrobox enter` waits up to 5s for the per-container proxy socket to
  accept connections before launching upstream enter when the snapshot
  uses `mode=proxy` (classic and `mode=none` skip the wait). In `none`
  mode no proxy, socket, mount or `DBUS_SESSION_BUS_ADDRESS` is provided.
  Sandbox containers also set `GSETTINGS_BACKEND=keyfile` (create and
  exec env) to avoid any host dconf/D-Bus Settings backend, and set
  `DEBIAN_FRONTEND=noninteractive` plus
  `APT_LISTCHANGES_FRONTEND=none` in both container create config and
  exec env so `apt-get install` never tries the Dialog debconf
  frontend. The distrobox-init snap patch adds matching sudoers
  `Defaults env_keep` entries (and doas `setenv`) for both classic and
  sandbox containers, because sudo strips environment variables by
  default. Classic podman create also gains the same noninteractive apt
  env for parity. Known Ubuntu limitation inside containers:
  `chromium-browser` is a snap-transitional stub in 26.04 and cannot
  launch the host snap from inside a toolbox container; do not attempt
  to work around it with `--no-sandbox` or by mounting host `/snap`.
- `privileged` is always false; `true` is rejected by validation.

Sandbox (`default`/`strict`) containers are created directly with snap
`podman create`: private PID/IPC/network namespaces, `--userns
keep-id:size=65536`, `--user root:root`, `--pids-limit 4096`,
`--shm-size <shm_size>`, `--cap-add SYS_ADMIN` (the documented
rootless-user-namespace exception needed by distrobox-init for private
devpts and `mount --make-rshared /`; never `--privileged`), `--runtime
crun` (the snap crun wrapper injects the nested AppArmor child profile),
`/usr/bin/entrypoint` from `distrobox-init` read-only,
`/dev/null:/run/.distrobox.rootless:ro`,
`/dev/null:/run/.distrobox.isolated:ro`, the private home and runtime
directory, the filtered D-Bus proxy directory (proxy mode), active
directory-share mounts with exact read-only/read-write flags in
deterministic parent-before-child order, feature socket binds and
validated device nodes. Missing host share directories are skipped
(empty stub kept); all share stubs are pre-created inside the private
home component-safely without following symlinks. They have no
`/run/host`, no host `/home/<user>`, no host `/run/user/<uid>` tree bind,
no host `/tmp`, `/dev` or `/sys` tree bind, no
`label=disable`/`apparmor=unconfined`/`unmask=all`, no
`distrobox-host-exec`/`distrobox-export` mounts, no host SSH agent, and
no host bus/snapd socket. Labels keep `manager=distrobox`,
`distrobox.version=2`, `distrobox.unshare_groups=0` for upstream
`distrobox list/rm`, plus `distrobox.snap.profile=<default|strict>` and
`distrobox.snap.profile.schema=2`. Legacy containers with
`distrobox.snap.profile=isolated` remain routed as direct sandbox
strict and are never auto-recreated.

Applying share/config changes on restart/enter (reconciliation):
Podman cannot change container mounts or `--shm-size` on an existing
container. Each schema v2 snapshot stores a deterministic `config_hash`
of the effective create-relevant sandbox config and resolved share state
(including whether each configured host directory currently exists).
Before a `toolboxd` start/enter or CLI `distrobox enter`, `toolboxd` or
the wrapper compares the snapshot hash with the current profile section
(the same `default` or `strict` section the container was created with).
If unchanged, nothing happens. If changed (per-folder `ro`/`rw`, removed
share, added extra directory, nested share, `shm_size` or other create
config change, or a missing host directory appearing/disappearing), the
backend first verifies the recorded image is present locally, runs
`podman rm -f <container>`, and recreates it with the same name/image and
new args, preserving the private home directory
(`$SNAP_USER_COMMON/homes/<slug>`) and its files and removing empty
private stubs for shares that are no longer configured (never touching
host paths or non-empty directories). Reconciliation holds
the shared per-container lock across the image check, `rm -f`, recreate
and snapshot update so the D-Bus proxy scanner/monitor cannot delete the
proxy directory or snapshot while the container is briefly absent; a
successful recreate writes an updated snapshot and `config_hash`, and a
failure releases the lock with the old snapshot intact where possible
so the next attempt or create can recover. The tradeoff is that the
container rootfs and any packages/files installed inside the container
are reset to the image (only the private home is preserved); the image
is never pulled as part of reconciliation. Existing default/strict
containers keep the profile kind recorded in their snapshot and label
when `default_profile` changes between `default` and `strict` (the
matching profile section is used for hash comparison); switching an
existing container's kind requires manual recreation. Legacy v1
snapshots, snapshots without a config hash, legacy `isolated`-labeled
containers, unlabeled/classic containers and unchanged configurations
are never auto-recreated. Experimental `crun mounts add/remove` is not
used; it is only noted as a possible future live-update mechanism if it
becomes stable and supported by Podman.

`toolboxd` sessions for a sandbox container start/restart it via direct
`podman start`, wait for `container_setup_done` (or surface an `Error:`
line) from the init logs, then run direct `podman exec` with a strict
container environment allowlist: `TERM`/`COLORTERM`/`LANG`/`LC_*`,
session desktop variables, and feature variables rewritten to the
container paths (`XDG_RUNTIME_DIR=/run/user/<uid>`, Wayland socket path,
private `XAUTHORITY`, `PULSE_SERVER`, `PIPEWIRE_RUNTIME_DIR`, `DISPLAY`
only when the bound X11 display matches, and in proxy mode
`DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/<uid>/toolbox-dbus/bus`,
and `GSETTINGS_BACKEND=keyfile`). Host `DBUS_SESSION_BUS_ADDRESS`,
`SSH_AUTH_SOCK`, systemd manager variables, arbitrary host environment
and host secrets are never passed; the podman process itself runs with a
minimal sanitized environment (preserving `SNAP_REAL_HOME`/
`SNAP_USER_COMMON` so the podman wrapper resolves the real snap user
paths instead of nesting `HOME`) and the proxy process runs with only
`PATH`, `LANG` and the staged library path. The direct exec preserves the
exact container exit status (unlike upstream Distrobox v2's classic
flattening to exit 1), and the existing PTY/toolbox-shell protocol is
unchanged. Classic containers keep the existing `distrobox enter` path.

CLI behavior:

- `distrobox create` uses `default_profile` (`default` unless configured
  otherwise). Sandbox create supports `--name/-n`, `--image/-i`,
  `--profile default|strict|classic` (legacy `--profile isolated` is
  accepted as an alias for `strict`), `--yes/-Y`, `--pull/-p` and
  `--no-entry`; unsupported upstream flags are rejected with a pointer to
  `--profile classic`. `distrobox create --help` / `-h` under the
  default/strict profiles prints the supported create/profile usage and
  exits 0 without expanding the accepted flag set (classic help is
  passed through to upstream).
- `distrobox create --profile classic` (or
  `default_profile: classic`) removes the profile flag, injects classic
  profile labels through `--additional-flags`, and runs the upstream
  `distrobox create` path unchanged. `distrobox enter` for classic and
  all other subcommands are unchanged; upstream `enter` has a minimal
  patch to filter the environment and use the container home as workdir
  for containers labeled `default`, `strict` or legacy `isolated`.
- `distrobox list/rm` work via the standard labels. Legacy unlabeled
  containers are treated as classic and are never auto-recreated.
- Sandbox profiles do not mount `distrobox-export`; the patched helper
  refuses application exports (no host desktop/autostart writes) and
  restricts binary exports to container/shared paths (never
  `/run/host`, `~/.local/share/applications` or `~/.config/autostart`).
  The guard activates for every non-classic container via the
  `/run/.distrobox.isolated` marker, including `default`/`strict`.

Open live-verification items for this profile: rootless `--device` for
`/dev/dri/renderD*` and joystick/hidraw nodes under the snap
`rootless-container` policy; `--cap-add SYS_ADMIN` distrobox-init
devpts/rshared mounts under strict snap confinement; nested private
runtime-dir socket binds; X11 opt-in with private xauth and MIT-SHM
fallback; GUI/audio session verification of an auto-created sandbox
container; default `~/Shared` bind mount read/write at
`/home/<user>/Shared` with XDG user-dir seeding and empty-stub cleanup,
strict zero auto-mounts and no `~/Shared` creation, missing-folder
stub/skip behavior, nested mount ordering, and recreate-on-share-change
reconciliation preserving the private home in a live rootless Podman VM.
For the filtered D-Bus proxy (V5): `toolboxd` can
execute staged `$SNAP/usr/bin/xdg-dbus-proxy` under its strict profile,
the proxy starts with the toolboxd slot host-bus policy, notifications
and screen saver work through the proxy, forbidden names are denied, no
host bus path is exposed in the container child, and the container can
connect only to `/run/user/<uid>/toolbox-dbus/bus`. Lean follow-up live
checks: first auto-create without the HOME workaround, PTY retest after
the snapd ptmx rule update, CLI proxy start and snapshot/proxy cleanup
after CLI rm, `mousepad` both with opt-in `dbus.proxy.own`
(`org.xfce.mousepad`) and without own using `--disable-server`, and
`sudo apt-get install` without debconf Dialog warnings in fresh classic
and sandbox containers (the current old VM needs a rebuilt image).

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
or `unsquashfs`. The `patched-libsubid` part enables `deb-src` in the
build instance and builds shadow from the resolute archive source (no
binaries are committed; if the archive updates and the patch no longer
applies, the build fails). Runtime VM checks (rootless container
creation under strict confinement, offline auto-create, interface
connection, live user-manager filtering, and strict-snap Podman showing
the full subuid mappings with the patched libsubid) remain V3 items.

## Components

- `toolboxd` — per-user daemon listening on a Unix socket (mode `0600`)
  at `$XDG_RUNTIME_DIR/toolbox.sock` (snap-private
  `/run/user/<uid>/snap.distrobox/toolbox.sock`). It verifies the peer
  UID with `SO_PEERCRED`, checks the account is a real desktop user,
  allocates a server-side PTY via `/dev/ptmx` in the daemon's `/dev/pts`
  view, ensures the fixed default container exists offline (locked,
  no pull), runs the fixed backend command (`distrobox enter ubuntu`
  through the snap wrapper/environment), and relays bytes, resizes and
  signals.
- `toolbox-shell` — static client. It checks the protocol version, sends
  terminal size and an allowlisted environment (`TERM`, `COLORTERM`,
  `VTE_VERSION`, `LANG`, `LC_*`, plus `DISPLAY`, `WAYLAND_DISPLAY`,
  `XAUTHORITY`, `XDG_SESSION_TYPE`,
  `XDG_CURRENT_DESKTOP`, `XDG_SESSION_DESKTOP`, `PULSE_SERVER` and
  `PIPEWIRE_RUNTIME_DIR`; capped at 32 entries). Relative `WAYLAND_DISPLAY` is
  normalized against the client's `XDG_RUNTIME_DIR`; `XDG_RUNTIME_DIR` and
  `DBUS_SESSION_BUS_ADDRESS` are not forwarded. It puts the local terminal in raw mode,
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

Requires Go (standard library only for toolboxd/toolbox-shell,
seed-import and the wrappers, no external modules) and Linux for the
PTY syscalls.

```
CGO_ENABLED=0 go build -o bin/toolboxd ./cmd/toolboxd
CGO_ENABLED=0 go build -o bin/toolbox-shell ./cmd/toolbox-shell
CGO_ENABLED=0 go build -o bin/seed-import ./cmd/seed-import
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
- `-distrobox PATH` — distrobox wrapper/executable (inside the snap the
  default is the snap's `bin/distrobox-wrapper`, not the bare upstream
  binary).
- `-podman PATH` — podman wrapper/executable for the existence checks
  (inside the snap the default is `$SNAP/bin/podman`).
- `-image IMAGE` — offline image for auto-creating a missing container
  (default `localhost/ubuntu-toolbox:26.04`).
- `-account-file PATH` — extrausers passwd file for the desktop-user
  check. Inside a snap it defaults to `/var/lib/extrausers/passwd` and
  is always enforced; outside a snap an explicit path enables the same
  check for local tests/smoke runs.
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
  accepted; sessions always use the configured default container. The
  `distrobox` backend auto-creates a missing container only from the
  configured local offline image, under a lock, and refuses to pull.
- Per-user manager filtering: only real extrausers desktop accounts may
  start the daemon or spawn sessions; root, GDM greeter, initial-setup
  wizard/dynamic users and system users exit cleanly with no socket or
  container. The backend re-checks before auto-create/session spawn, and
  the socket-activated `seed-import` service applies the same filter
  before provisioning, activation or Podman access. Snapd still binds its
  user socket unit globally for non-desktop managers; those idle socket
  files remain a documented residual limitation, and activation exits
  cleanly 0 without side effects.
- The daemon never emits OSC 777; no systemd cgroup manager or session
  D-Bus is used.
- Environment allowlist (`TERM`, `COLORTERM`, `VTE_VERSION`, `LANG`, `LC_*` and session
  display/audio variables `DISPLAY`, `WAYLAND_DISPLAY`, `XAUTHORITY`,
  `XDG_SESSION_TYPE`, `XDG_CURRENT_DESKTOP`, `XDG_SESSION_DESKTOP`,
  `PULSE_SERVER`, `PIPEWIRE_RUNTIME_DIR`) validated on both sides, with
  key-specific path/charset checks and no NUL/CR/LF; `WAYLAND_DISPLAY` is
  normalized by the client, and `XDG_RUNTIME_DIR`/`DBUS_SESSION_BUS_ADDRESS`
  are not forwarded. Capped at 32 entries client-side; `SNAP*` and `LD_*`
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
  timeout if one holds the PTY slave open. For sandbox containers, each
  session shell is tagged with a server-generated `TOOLBOX_SESSION_ID`; when
  the session ends, `toolboxd` runs a short `podman exec` cleanup that sends
  SIGTERM then SIGKILL to all container processes carrying that token. This
  terminates the container shell when the local `podman exec` client exits
  (Podman leaves the container-side exec PTY alive otherwise) without
  disturbing other sessions.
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
and version rejection, spawn/exit status, environment allowlist (including
session display/audio keys, key-specific path/charset validation,
`WAYLAND_DISPLAY` normalization, forbidden `XDG_RUNTIME_DIR`/`DBUS_*`
rejection and wrapper/backend propagation), 32-entry cap and
`SNAP*`/`LD_*` scrubbing, initial winsize clamping and resize/SIGWINCH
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

Wrapper coverage additionally includes native overlay containers/storage
config generation (per-user graphroot/runroot, no fuse/shared-store
options), Podman HOME pointing at the snap-owned policy.json symlink
(without creating real-home config), revision-change regeneration,
per-app config isolation, seed import checksum/layout verification,
skip-without-seed, flock serialization, interrupted/cleanup-failure
recovery, no long-lived seed file handles, hash-verified copy to a
private temp dir under `$SNAP_USER_COMMON`, temporary/lock cleanup,
socket RPC validation/peer-UID checks, single-request service lifecycle,
fake and real fd-3 socket activation, seed-import desktop-user filtering
before provisioning/activation, fixed image/container scope, and
backend socket-client auto-create wiring under the existing lock; also
snap metadata checks for the missing display/audio plugs, socket entry,
service plugs and content-plug attachment; plus
`SNAP_*`/`LD_*`/`DBX_*`/`CONTAINERS_*` env scrubbing, stable
`DISTROBOX_PATH` and helper-script paths, crun wrapper path/profile
resolution (including parallel instances and `toolboxd`), OCI config
profile injection, and staged library path order (the multiarch
`usr/lib/<triplet>` directory, holding patched `libsubid.so.5`, comes
first in both wrapper environments). Backend tests cover
offline container auto-create, existing-container skip, missing-image
refusal without pull, locked concurrent auto-create, failed-create lock
release, account-check blocking before any command, and session working
directory selection from the validated WorkDir or HOME env (including
invalid workdir rejection). Userfilter tests cover real extrausers users
and rejection of root, system users, GDM greeter/wizard names/homes,
disabled shells and mismatched `SNAP_REAL_HOME`.

Sandbox/profile coverage additionally includes schema v2 defaults and
atomic save, v1 migration and legacy snapshot load, default/strict
share validation (single-file, `..`, `~/snap`, `~/bin`, top-level
dotfiles, symlink escape, duplicates), nested share ordering, missing
directories (validation/start/stubs/warning), component-safe private
home stubs, `shm_size` validation/`--shm-size`, `ssh_agent` stub
rejection, reconciliation planning (unchanged/mode/remove/add/nested/
missing-dir/shm/legacy/classic) and server/wrapper recreate preserving
the private home, container path/slug/label helpers,
feature resolver fake-host trees (Wayland symlink resolution and escape
rejection, exact audio sockets, render-only GPU nodes, controllers js
nodes, hidraw validation, X11 path socket and private xauth copy),
golden create argv with prohibited-flag checks, shared creator
home/runtime/snapshot behavior, direct exec strict environment allowlist
and feature rewrites, setup-log waiting and error surfacing, exact exit
status, backend routing by labels/legacy classic fallback and isolated
auto-create under seed-import lock, CLI profile parsing/classic labels,
a snap patch reconstruction/apply/static guard test, D-Bus profile
defaults/forbidden-name validation and opt-in `proxy.own`, proxy
argv/readiness/restart/cleanup lifecycle, proxy scanner ensure/cleanup
for CLI-created and removed containers, CLI enter target parsing and
proxy-socket readiness waits, real `xdg-dbus-proxy` readiness/connect
when available, isolated podman env resolution preserving real snap
paths, GSETTINGS keyfile env, apt noninteractive env/sudoers/doas patch
checks, and isolated create/exec proxy mount/env with no host bus
pass-through.

## Not covered (V3 remaining)

- Real offline auto-create of `ubuntu` from `localhost/ubuntu-toolbox:26.04`
  inside a booted image and rootless Podman/Distrobox runtime check with
  the `rootless-container` snapd interface (including seed import/uidmap
  hostfs under confinement).
- Real `toolbox` snapd interface connection from a terminal snap, socket
  path/mode, client execution and end-to-end PTY session through the
  connected interface.
- Live verification that systemd user-manager starts for root, GDM
  greeter, initial-setup wizard/dynamic users and system users exit
  cleanly without sockets/containers, and that a real logged-in extrausers
  desktop user starts the daemon.
- Refresh/revert behaviour of the user service (currently default
  `restart`; a mid-session refresh will stop `toolboxd` and terminate
  active PTY sessions; `endure` was not adopted without verifying old
  revision mounts/orphan behaviour).
- Strict VM runtime checks of Distrobox v2 containers with the
  `rootless-container` snapd interface (C2 policy and seccomp delta).
- V3 live verification that strict-snap Podman loads the patched
  `libsubid.so.5` and reports/uses the full subordinate-ID mappings
  (`0 1000 1` plus the `65536` range) for `podman info`, pause and
  container creation.
- V3 live checks: content interface mount visible read-only at
  `$SNAP/seed` with access only through the short-lived `seed-import`
  service (not `distrobox`/`toolboxd`/`toolbox-shell`), snapd user socket
  unit and fd-3 activation/lifecycle on a booted image, strict-snap
  offline first-run import by `toolboxd` and container create/enter, seed
  refresh/removal while `toolboxd` is running, and a fresh import seeing
  refreshed seed content without a daemon restart or pause-process
  restart.
- V3 live check of seed-import desktop-user filtering: activating the
  root/greeter/wizard socket (or running `seed-import` as a non-desktop
  user) must exit 0 without provisioning, creating temp/lock files or
  touching Podman; a real extrausers desktop user must still import. The
  idle non-desktop socket file itself remains a documented residual
  limitation of snapd's globally enabled user socket units.
- V4/R4e live check in a booted VM: a fresh/recreated container login
  shell must start in `/home/<user>` (no `/run/host/var/snap/...` cwd)
  and print no `host-spawn: command not found` warnings. Containers
  created before this snap refresh still carry the old container-side
  profile until recreated or re-initialized.
- V4/R4f live check: `xeyes` and `wev` inside the toolbox container must
  receive `DISPLAY`, `WAYLAND_DISPLAY` (absolute normalized path),
  `XAUTHORITY`, session/desktop variables and audio variables from
  `toolbox-shell` and connect without manual env injection; verify the
  container shell's `XDG_RUNTIME_DIR` remains separate from the absolute
  Wayland/socket paths. `wev` emits `wl_shm#5.create_pool invalid
  arguments` while staying alive even after env is supplied (`xeyes`
  works with env). This is a separate Wayland/shm-container issue, not an
  env-forwarding failure: distrobox already uses `--ipc host` with the
  host `/run/user/<uid>` bind and the snap/container seccomp policy allows
  `memfd_create`, so no unrelated shm or Wayland behavior was changed;
  live `WAYLAND_DEBUG=1`/shm diagnosis remains open.
- V3 checks that Podman pull/create use the snap-owned policy.json via
  the wrapper HOME override without touching the real hidden home
  config, and that the seed-import helper recovers cleanly from an
  interrupted import in the live snap.
- Known minor limitation: upstream Distrobox v2 flattens a non-zero
  container command exit status to exit status 1 (documented in V3; not
  trivially fixable in the snap patch).
- Terminal integration (Ptyxis, OSC 777 emitted by the container shell
  environment).
- Host desktop entry/icon visibility: the wrapper keeps XDG config/data
  under `$SNAP_USER_COMMON` because the strict home interface denies
  top-level hidden home directories; exporting entries/icons to the host
  desktop needs future interface work.
- `arm64` package availability and VM verification (recipe declares arm64
  with the same stage-packages).
