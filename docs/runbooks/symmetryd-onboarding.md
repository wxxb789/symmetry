# symmetryd onboarding (Symmetry v2)

Status: **current operator runbook** for installing and enrolling the Go daemon
(`daemon/cmd/symmetryd`). The production control plane is deployed with
[`deployment.md`](deployment.md); the auth contract is
[`../design/architecture-and-auth.md`](../design/architecture-and-auth.md).

`symmetryd` is a machine-local supervisor. It enrolls one instance, keeps its outbox
and recovery state in a single-writer SQLite WAL database, and supervises installed
coding-agent CLIs. It never holds shared orchestration truth.

## 1. Download and verify

Release archives are attached to the GitHub Release for a `v*` tag:

- `symmetryd_<version>_linux_amd64.tar.gz`
- `symmetryd_<version>_darwin_arm64.tar.gz` (build only; native macOS acceptance is not
  yet verified)
- `symmetryd_<version>_windows_amd64.zip`

Download the archive for the host and `SHA256SUMS`, then verify before running:

```sh
sha256sum -c SHA256SUMS --ignore-missing
```

On Windows, compare `Get-FileHash .\symmetryd_<version>_windows_amd64.zip -Algorithm SHA256`
with the matching `SHA256SUMS` line before extracting.

## 2. Install

```sh
tar -xzf symmetryd_<version>_linux_amd64.tar.gz
sudo install -m 0755 symmetryd /usr/local/bin/symmetryd
symmetryd version
```

`symmetryd version` prints the injected release version and commit metadata. A source
build reports `0.3.0-dev`.

## 3. State and credentials

- State database: `$XDG_STATE_HOME/symmetry/v2/state.db`
  (`%LOCALAPPDATA%\symmetry\v2\state.db` on Windows), defaulting to
  `$HOME/.local/state/symmetry/v2/state.db` when `XDG_STATE_HOME` is unset. Resolution
  order, highest first: `--state PATH` on the command, `SYMMETRY_STATE_DB`,
  `XDG_STATE_HOME`, Windows `%LOCALAPPDATA%`, `$HOME`. A relative path — including a
  relative `--state` — resolves against the working directory, so pin absolute paths in
  units and automation.
- The daemon refuses a state directory that another local user could tamper with, and names
  the path and the fix. It creates a missing directory owner-only.
  - The directory must be yours, must not be a symlink or junction, and `state.db` must not be
    a symlink.
  - Linux and macOS: the directory must not be group- or other-writable. Read access for others
    is removed. `state.db`, its `-wal`, `-shm` and `-journal` files, `run`, `resident`,
    `writer-admission`, `relay-recovery` and `secrets` inside it must be yours and not symlinks.
    Every ancestor must be owned by you or root and must not be group- or
    other-writable unless it has the sticky bit. This also applies where the group is your own:
    a login umask of `0002` (the default on Debian, Ubuntu and Fedora) leaves directories such
    as `~/.local` at `0775`. Run `chmod go-w <dir>` on the directory the error names.
  - Windows: the directory's ACL must not grant write access to anyone but you, `SYSTEM` and
    `Administrators`; the error prints the `icacls` commands. The same entries as above must be
    yours, must not be junctions or symlinks, and must not grant anyone else write access.
    Ancestors are not checked.
  - `state.db` and its `-wal`, `-shm` and `-journal` files must each have exactly one hard link.
  - Before you repair a state directory that others could write, remove any file in it that you
    did not create.
- The 90-day `instance_token` lives in the OS credential store of the account that ran
  `enroll`: Windows Credential Manager, macOS Keychain (`security`), or Linux Secret
  Service (`secret-tool`). Only a lookup reference and SHA-256 digest go into SQLite.
- Headless or non-interactive hosts may opt into a `0600` file store with
  `SYMMETRY_ALLOW_PLAINTEXT_FILE_STORE=1`; it lives under the same state root
  (`…/symmetry/v2/secrets`). Do not use it on a shared machine.
- Control URLs must use HTTPS. Plain `http://` is accepted only for loopback
  (`localhost`, `127.0.0.1`, `::1`) development.

## 4. Enroll

```sh
symmetryd enroll --control https://<PHX_HOST>
```

Run `enroll` as the account that will run `serve`. The instance token is written to that
account's credential store, and `status`, `recover`, and `serve` must later resolve the
same state database and the same credential store.

For a dedicated automation runner (externally isolated profile, no personal vendor
credentials):

```sh
symmetryd enroll --automation --control https://<PHX_HOST> --hostname <runner-name>
```

Enrollment prints a verification URL and a user code. Complete it in a browser as an
authenticated team member; the daemon polls the Device Code Flow and redeems a delegated
v2 API access token carrying `Instance.Enroll`. The enrolling user becomes the
instance owner; `--automation` binds `instance_kind = 'automation'`. Finish the browser
step within the command's 15-minute deadline; `enroll` exits non-zero if it does not.

Useful flags:

- `--re-enroll` — explicit re-enrollment after Control revoked the identity; it reuses
  the persisted instance id, control URL, and `instance_kind` unless `--instance-id` or
  `--automation` is passed explicitly.
- `--instance-id <uuid>` — with `--re-enroll`, target a specific revoked instance id
  instead of the persisted one. Without `--re-enroll` it is ignored.
- `--control URL` — control base URL; omit on `--re-enroll` to reuse the persisted
  enrollment URL.
- `--state PATH` / `--hostname NAME` — override the local state path or reported hostname.

## 5. Run the supervisor

```sh
export SYMMETRY_CONTROL_URL=https://<PHX_HOST>
symmetryd serve --interval 30s
```

`serve` is the resident owner: it opens the single unified `state.db` (collector cursors,
outbox, and quarantine receipts included), runs the sync/heartbeat loop and any configured
collector loop, executes every Supervised Run, and serves runtime subcommands over one
owner-only local endpoint until SIGINT or SIGTERM:

- Linux/macOS: `0600` Unix domain socket at `<state-dir>/run/serve.sock` inside a `0700`
  runtime directory.
- Windows: named pipe `\\.\pipe\symmetryd-<hash>` created with
  `FILE_FLAG_FIRST_PIPE_INSTANCE | PIPE_REJECT_REMOTE_CLIENTS` and an explicit DACL that
  grants only the current user SID and local SYSTEM; the peer process SID is verified on
  both ends.

Runtime subcommands (`launch`, `worktree`, `claim`, `release`, `harness`, `workroom`,
`collect`, `gdd`, `mcp-proxy`, `heartbeat`) are thin clients of that endpoint. They fail
closed with `symmetryd serve is not running … start it with "symmetryd serve"` when the
resident daemon is absent, and they can never open a second writer of the state database.
`enroll`, `probe`, `recover`, `status`, and `version` stay offline. A command that passes a
different `--state` than the running `serve` is refused instead of opening a competing
database. Path arguments (`--path`, `--roots`, `--config`, `--bundle`) resolve inside the
resident process, so pass absolute paths from IDE integrations and scripts; the resident
daemon is normally started in the user's home directory.

`serve` resolves the control endpoint from `SYMMETRY_CONTROL_URL`, which defaults to the
loopback development value `http://127.0.0.1:4000`, and refuses to start when it differs
from the persisted enrollment URL. Export `SYMMETRY_CONTROL_URL=https://<PHX_HOST>` for
the unit on a non-loopback control plane. `status`, `probe`, `gdd checkpoint`, and
`gdd verify` need neither a control URL nor an enrollment.

One-shot subcommands run under a 15-minute deadline and exit `1` on the first error.
`serve` is not deadline-bounded; it runs until SIGINT/SIGTERM, then cancels in-flight
commands, waits for active Supervised Runs to stop and persist terminal receipts, removes
the local endpoint, and closes the database.

### 5.1 systemd user unit

Enroll as the login user that owns the worktrees and the coding-agent CLIs, then install
the unit for that same user. It sets no `User=` and no state directory, so `serve` opens
exactly the database and credential store that `enroll`, `status`, and `recover` use for
that account.

```ini
# ~/.config/systemd/user/symmetryd.service
[Unit]
Description=Symmetry daemon

[Service]
Environment=SYMMETRY_CONTROL_URL=https://<PHX_HOST>
ExecStart=/usr/local/bin/symmetryd serve --interval 30s
Restart=on-failure
RestartSec=5

[Install]
WantedBy=default.target
```

```sh
systemctl --user daemon-reload
systemctl --user enable --now symmetryd
systemctl --user status symmetryd
loginctl enable-linger "$USER"   # keep it running without an interactive login
```

The unit runs as the enrolled user, so the token stays readable in that user's credential
store. Without an interactive login the Linux Secret Service keyring is normally locked;
such a host needs the `0600` file store instead: add
`Environment=SYMMETRY_ALLOW_PLAINTEXT_FILE_STORE=1` to `[Service]` **and** export the
same variable for `enroll`, `recover`, and every other subcommand that opens the runtime.
Both sides must select the same store. The user manager inherits nothing from your shell:
if you exported `XDG_STATE_HOME`, `SYMMETRY_STATE_DB`, or
`SYMMETRY_ALLOW_PLAINTEXT_FILE_STORE` while enrolling, add the identical `Environment=`
line to `[Service]`; otherwise `serve` resolves another database or store and exits
`daemon is not enrolled`.

### 5.2 Dedicated service account

A system unit runs as another account with no Secret Service session, so it must pin one
state directory with `XDG_STATE_HOME` and use the file store on a host you do not share.
Repeat the same variable on every manual command — a unit that resolves a different
database makes `serve` exit `daemon is not enrolled` and restart-loop under
`Restart=on-failure`.

```sh
sudo install -d -o symmetry -m 0755 /var/lib/symmetry
sudo -u symmetry env XDG_STATE_HOME=/var/lib/symmetry \
  SYMMETRY_ALLOW_PLAINTEXT_FILE_STORE=1 \
  symmetryd enroll --control https://<PHX_HOST>
```

```ini
# /etc/systemd/system/symmetryd.service
[Unit]
Description=Symmetry daemon
After=network-online.target

[Service]
User=symmetry
StateDirectory=symmetry
Environment=XDG_STATE_HOME=/var/lib/symmetry
Environment=SYMMETRY_ALLOW_PLAINTEXT_FILE_STORE=1
Environment=SYMMETRY_CONTROL_URL=https://<PHX_HOST>
ExecStart=/usr/local/bin/symmetryd serve --interval 30s
Restart=on-failure
RestartSec=5

[Install]
WantedBy=multi-user.target
```

`XDG_STATE_HOME=/var/lib/symmetry` resolves the database to
`/var/lib/symmetry/symmetry/v2/state.db` and the file store to
`/var/lib/symmetry/symmetry/v2/secrets`. Check and recover with the same variable:

```sh
sudo -u symmetry env XDG_STATE_HOME=/var/lib/symmetry symmetryd status
sudo -u symmetry env XDG_STATE_HOME=/var/lib/symmetry \
  SYMMETRY_ALLOW_PLAINTEXT_FILE_STORE=1 SYMMETRY_CONTROL_URL=https://<PHX_HOST> \
  symmetryd recover
```

## 6. After a crash or restart

Stop the supervisor first — `systemctl --user stop symmetryd` for §5.1 or
`sudo systemctl stop symmetryd` for §5.2 — so SQLite keeps a single writer, then:

```sh
symmetryd recover
```

`recover` requires an existing enrollment and replays the durable outbox effects plus
worktree releases against the persisted Control URL. Each effect is acknowledged only
after Control returns a schema-validated receipt, and the command exits non-zero when an
effect, a worktree release, or a collector replay fails. It opens the enrolled runtime as
well, so a non-loopback control plane still needs the
`SYMMETRY_CONTROL_URL=https://<PHX_HOST>` export from §5; without it the runtime open
fails after the outbox replay. `--control` is only a consistency check — optional, and it
must match the persisted enrollment URL (a trailing `/` is ignored) — and it does not
replace the export.
With a different state path, `recover` resolves a database without an enrollment and
prints `daemon is not enrolled`, so §5.2 must repeat its `XDG_STATE_HOME` here. When the
collector is configured (`--config`/`--roots`/`--repo`, or `SYMMETRY_COLLECT_CONFIG`/
`SYMMETRY_COLLECT_ROOTS`), `recover` also replays the collector outbox from the unified state database; no separate collector database exists.

### 6.1 Stranded writer

`status` and `recover` print the line below, and `serve` logs it, when a writer launch has
no live owner and no Stop Proof. `recover` does not clear it: the Writer Lock stays held.

```text
stranded writer: worktree <id> run <id> claim <id> has no Stop Proof, so its Writer Lock stays held. ...
```

The only way out is a full reset of this instance. It ends every unfinished Run of the
instance as forfeited and holds their requests for a human, and it discards everything in the
local state directory, including unsent outbox receipts, collector cursors and harness state.

1. Confirm that no process of the named Run is still writing to the worktree.
2. Stop `serve`. Run `symmetryd status` and record the instance id, the instance kind and the
   state directory named in the stranded line. Then run `symmetryd recover` to deliver the
   receipts that can still be sent; after the next step they cannot.
3. Forfeit the instance by revoking it. The portal has no control for this, so call the API
   as the instance owner. Copy the session cookie (`__Host-sym_sess`) from a signed-in
   browser, read `csrf_token` from `GET /portal/api/session`, and use `protocol_version`
   from `contracts/generated/protocol-manifest.json` of the deployed release. The cookie and the
   CSRF token are credentials; do not store them.

   ```sh
   curl -sS https://<PHX_HOST>/portal/api/session \
     -H "Cookie: __Host-sym_sess=$SESSION" \
     -H "X-Symmetry-Protocol-Version: $PROTOCOL_VERSION"

   curl -sS -i -X POST https://<PHX_HOST>/api/v2/instances/<instance-id>/revoke \
     -H "Cookie: __Host-sym_sess=$SESSION" \
     -H "X-Symmetry-CSRF: $CSRF_TOKEN" \
     -H "Origin: https://<PHX_HOST>" \
     -H "X-Symmetry-Protocol-Version: $PROTOCOL_VERSION"
   ```

   `Origin` must equal Control's `SYMMETRY_PUBLIC_ORIGIN` exactly. Success is `204`;
   repeating the call is safe.
4. Delete the state directory. If `--state` or `SYMMETRY_STATE_DB` points into a directory
   that holds other files, delete only `state.db`, `state.db-wal` and `state.db-shm`.
5. Enroll the same identity again, with the state and credential-store settings of §5. A plain
   `enroll` is refused because the instance is revoked, and the deleted state no longer
   remembers the id, URL or kind:

   ```sh
   symmetryd enroll --re-enroll --instance-id <instance-id> --control https://<PHX_HOST>
   ```

   Add `--automation` for an automation instance, and the same `--hostname` if the first
   enrollment set one (the machine identity is derived from it). Revocation and
   re-enrollment clear an automation instance's isolated VCS custody attestation, so an
   operator must attest it again (`POST /api/v2/instances/<instance-id>/vcs-custody-attestation`)
   before the runner can publish.

Re-enrolling without deleting the state directory keeps the stranded record and its lock.

## 7. Replace the binary and troubleshoot

- Stop `serve`, replace the binary, then run `status` before restarting `serve`. Until 1.0 a
  new release may not recognize the existing state database; the daemon then fails closed.
  Delete the state directory and enroll again
  ([ADR-0006](../adr/0006-pre-1-0-no-compatibility.md)).
- `symmetryd status` prints `not enrolled` and still exits `0`; read its output, not its
  exit code, when checking enrollment.
- `daemon is not enrolled` from `serve` or `recover` means the command resolved a
  different state database or the account has no enrollment. Compare its
  `$XDG_STATE_HOME`/`SYMMETRY_STATE_DB`/`--state` with §3 and re-run `status` as the
  service account.
- `control URL … does not match enrolled control URL …` means `SYMMETRY_CONTROL_URL`
  differs from the URL stored at enrollment; fix the export, not the database.
- A unit stuck in `Restart=on-failure` normally repeats one of those errors. Read
  `journalctl --user -u symmetryd` (§5.1) or `journalctl -u symmetryd` (§5.2) before
  editing the unit.
- `symmetryd serve is not running for state …` means the command is a thin client and the
  resident owner is absent, stopped, or using another state path. Check `symmetryd status`
  for the `resident:` line and compare `--state`/environment with §3.
- `symmetryd serve is already running for state database …` means a second owner was
  refused by the resident lock; stop the first unit instead of starting another.
- `symmetryd version` mismatch after replacing the binary means the service is still running the
  old binary; restart the unit.
- Enrollment fails on a non-loopback HTTP control URL: use HTTPS.
- A stop that reports `process tree is still running` inside a container usually means PID 1
  does not reap orphans. Use `docker run --init` or tini (the published daemon image does).
- Lease diagnostics report clock skew; synchronize the host with NTP.
- `symmetryd probe --timeout 5s` prints the observed coding-agent capability matrix as
  JSON without starting supervision. `5s` is the maximum; larger values are rejected.
