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
build reports `2.0.0-dev`.

## 3. State and credentials

- State database: `$XDG_STATE_HOME/symmetry/v2/state.db`
  (`%LOCALAPPDATA%\symmetry\v2\state.db` on Windows). Override per command with
  `--state PATH`.
- The 90-day `instance_token` lives in the OS credential store: Windows Credential
  Manager, macOS Keychain (`security`), or Linux Secret Service (`secret-tool`). Only a
  lookup reference and SHA-256 digest go into SQLite.
- Headless CI hosts may opt into a `0600` file store with
  `SYMMETRY_ALLOW_PLAINTEXT_FILE_STORE=1`. Do not use it on a shared machine.
- Control URLs must use HTTPS. Plain `http://` is accepted only for loopback
  (`localhost`, `127.0.0.1`, `::1`) development.

## 4. Enroll

```sh
symmetryd enroll --control https://<PHX_HOST>
```

For a dedicated automation runner (externally isolated profile, no personal vendor
credentials):

```sh
symmetryd enroll --automation --control https://<PHX_HOST> --hostname <runner-name>
```

Enrollment prints a verification URL and a user code. Complete it in a browser as an
authenticated team member; the daemon polls the Device Code Flow and redeems a delegated
v2 API access token carrying `Instance.Enroll`. The enrolling user becomes the
instance owner; `--automation` binds `instance_kind = 'automation'`.

Useful flags:

- `--instance-id <uuid>` — target a specific revoked instance id.
- `--re-enroll` — explicit re-enrollment after Control revoked the identity.
- `--state PATH` / `--hostname NAME` — override the local state path or reported hostname.

## 5. Run the supervisor

```sh
export SYMMETRY_CONTROL_URL=https://<PHX_HOST>
symmetryd serve --interval 30s
```

`serve` is the long-lived process: it syncs, heartbeats, and performs worktree/gate
reconciliation until SIGTERM. It resolves the control endpoint from
`SYMMETRY_CONTROL_URL`, which defaults to the loopback development value
`http://127.0.0.1:4000`, and refuses to start when it differs from the persisted
enrollment URL. Every subcommand that opens the enrolled runtime (`serve`, `recover`,
`heartbeat`, `collect`, `mcp-proxy`, `worktree register`, `claim`, `launch`, `release`,
`harness`, `workroom`, `gdd`) performs the same check. Export
`SYMMETRY_CONTROL_URL=https://<PHX_HOST>` for all of them on a non-loopback control
plane. `symmetryd status` reads only local enrollment state and needs no control URL.

For a systemd host:

```ini
[Unit]
Description=Symmetry daemon
After=network-online.target

[Service]
User=symmetry
StateDirectory=symmetry
Environment=XDG_STATE_HOME=/var/lib/symmetry
Environment=SYMMETRY_CONTROL_URL=https://<PHX_HOST>
ExecStart=/usr/local/bin/symmetryd serve --interval 30s
Restart=on-failure
RestartSec=5

[Install]
WantedBy=multi-user.target
```

Run it as the same OS user that owns the worktrees and the installed coding-agent CLIs;
machine-local credentials are only usable in that user's context.

## 6. After a crash or restart

```sh
symmetryd recover
```

`recover` requires an existing enrollment and replays the durable outbox effects plus
worktree releases against the persisted Control URL. Each effect is acknowledged only
after Control returns a schema-validated receipt. It opens the enrolled runtime as well,
so a non-loopback control plane still needs the `SYMMETRY_CONTROL_URL=https://<PHX_HOST>`
export from §5. Passing `--control` is optional, but it must exactly match the persisted
enrollment URL.

## 7. Upgrade and troubleshoot

- Stop `serve`, back up the state database, replace the binary, then run `status` before
  restarting `serve`.
- `symmetryd version` mismatch after an upgrade means the service is still running the
  old binary; restart the unit.
- Enrollment fails on a non-loopback HTTP control URL: use HTTPS.
- Linux launch fails closed without `PIDFD_SIGNAL_PROCESS_GROUP` (Linux 6.9+ and a host
  policy that permits it); there is no numeric-PID fallback.
- Lease diagnostics report clock skew; synchronize the host with NTP.
- `symmetryd probe --timeout 5s` prints the observed coding-agent capability matrix as
  JSON without starting supervision.
