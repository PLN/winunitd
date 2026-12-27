# Runtime and advanced features

This reference includes experimental features. Start with the [README](../README.md)
for the supported beta scope and installation. See the [unit reference](UNIT-REFERENCE.md)
for syntax and [qualification](BETA-QUALIFICATION.md) for tested behavior.

Manual service registration below is for development installations. Do not use
those commands against an MSI installation. The unsigned beta procedure is
[packaging/beta/INSTALL.md](../packaging/beta/INSTALL.md). The product package
is [INSTALLATION.md](INSTALLATION.md).

## Windows Service

```text
winunitd install [--base-dir DIR]
winunitd uninstall
```

Install creates `C:\ProgramData\winunitd` (`units\`, `enabled\`, `journal\`, `runtime\`, `linger\`) if missing, sets SCM recovery to restart on failure, and accepts preshutdown for ordered stop. It does not add PATH or register an Event Log provider. The product MSI owns both of those registrations; a manual install does not.

On start (SCM or console) the daemon starts `builtin` `default.target`, which Wants=`timers.target`. Built-in targets: `default.target`, `timers.target`, `shutdown.target` (`network-online.target` is not shipped). A user manager also loads `graphical-session.target`.

A manual install keeps Windows' default access list for the service. A standard user's
program without a session then cannot ask for the service's status, and gets
`ErrAvailabilityUnknown` instead of the reason why a [level](USER-LEVELS.md) is not
there.

SCM reports `Running` after the system manager and control listener are initialized.
This means control is available; workload readiness is reported separately by unit
status. Boot activation runs with control available, so a waiting notify unit does
not hide status or stop. A bad unit file does not keep the other units from
starting: see [configuration problems](OPERATIONS.md#configuration-problems). A
units directory that cannot be read, or more than 1024 units, starts nothing and
leaves the service and control endpoint available for `status`, `verify`,
`daemon-reload`, and explicit starts after repair. Failure to initialize the
manager or listener still fails startup.

The daemon creates a Job Object with `KILL_ON_JOB_CLOSE`: if `winunitd.exe` is killed, assigned children die with it. Each started unit gets its own nested Job Object (no breakaway). A unit with `User=` also has two `winunitd-helper.exe` processes, and a headless user manager has one: they hold the profile (of a `User=` unit) and the private desktop, and end with the unit or manager. On `sc stop`, preshutdown, or console SIGINT, units stop in reverse After=/Before= order (`shutdown.target` as the stop root), then the daemon Job Object closes.

`winctl daemon-reload` reparses units and rebuilds the graph without dropping live jobs.
Invalid files or an ordering cycle reject the entire candidate; the previous
accepted definitions and graph remain usable. A valid removal retains a live unit as `LoadState=unavailable`
for status/log/stop access and suppresses future activation until its definition
returns. Reload errors and cycle diagnostics are returned by `daemon-reload`.
Machine and unit status report `ConfigRevision`; service status also reports
`InvocationConfigRevision` for its last captured service invocation. Reload and
enablement graph acceptance produce a new opaque ID, including unchanged-content
reloads. Running services and automatic recovery keep their captured ID; a new
explicit start adopts the accepted one. A removed unit has no loaded revision,
but its last invocation revision remains available. IDs are scoped across daemon
instances and do not expose configuration content.
Timer and native-watch status report `ArmedConfigRevision` until disarm/cleanup.
Reload keeps that captured ID; a fresh arm adopts the accepted revision.
`list-timers` reports the armed companion when a timer remains armed across reload.

## Control API

For `Type=oneshot`, successful completion now returns the unit to inactive by
default (`RemainAfterExit=no`), after owned process cleanup. Start again to run
another invocation. `RemainAfterExit=yes` retains active state until stop/restart.
Inspect the operation result to distinguish successful completion from a unit
that has not run. See [oneshot semantics](UNIT-REFERENCE.md) for concurrency,
reload and restart-policy details. This source behavior is newer than the
published 0.2.1-beta default.

Versioned JSON-RPC on `\\.\pipe\winunitd\control` (LocalSystem and Administrators). Production `Peer` comes from the named-pipe client token. Pipes use `PIPE_REJECT_REMOTE_CLIENTS` and first-instance-only; `winctl` verifies the server process owner after connect and refuses a squat.

`winctl --user …` and `winctl <command> --user` both use `\\.\pipe\winunitd\user\<SID>\control`. With `--level=<level>` they use `\\.\pipe\winunitd\user\<SID>\<level>\control`, the manager of that [level](USER-LEVELS.md). Bare `winctl` stays on the system pipe. `levels` and the linger verbs do not use `--user`.

Go programs can use the `github.com/PLN/winunitd/client` package instead of
`winctl`. Its `Dial`, `DialUser`, `DialCurrentUser`, `DialUserLevel` and
`DialCurrentUserLevel` apply the same
server-identity check before sending a request, and its types are the
protocol's. A SYSTEM or administrator caller can dial any user's manager.
`Capabilities` followed by `Supports` tells whether a manager serves a method.
The package follows the product version and may change between minor releases
until 1.0.

### `winctl` commands

`start`, `stop`, `restart`, `status`, `operation`, `cancel`, `snapshot`, `migrate`, `enable`, `disable`, `list-units`, `list-timers`, `logs`, `daemon-reload`, `enable-linger`, `disable-linger`, `levels`, `verify`, `capabilities`, `unit-of-process`.

### Which unit a process belongs to

`winctl unit-of-process PID` (protocol method `unit-of-process`, parameter
`pid`) asks the answering manager which of its units holds a process. A
process belongs to a unit while it is in that unit's Job Object: the main
process and every descendant that inherited the job, or a process in the
unit's ExecStop helper job. The reply names the unit, its invocation ID,
whether the process is the main process (`main`) or in the stop helper's job
(`stopHelper`), the process creation time from `GetProcessTimes`
(`processCreatedAt`, UTC RFC 3339 with 100-nanosecond precision), and the
answering manager (`scope` `system` or `user`, and the user's `sid`).

The manager holds one process handle for the whole query, so the membership
and the creation time describe the same process. A caller that opened its own
handle first, for example to a named-pipe client from
`GetNamedPipeClientProcessId`, can compare `processCreatedAt` with
`GetProcessTimes` on that handle to rule out PID reuse.

Each manager answers only for its own units. For a process in a user's unit,
ask that user's pipe; the system manager does not look into user managers. Native proxy
units (`Type=scm`, `Type=scheduled-task`) have no unit job and never match.
A process outside every unit returns `not-found` (exit 4); a process that does
not exist also returns `not-found`; a process the manager may not query returns
`permission-denied`. Any authorized peer of the pipe may ask, as for `status`.

Unit status and list-units responses add optional `subState` and
`terminationUncertain` fields. `winctl status` shows the manager phase and
`Termination: unconfirmed; retry stop` while owned cleanup is pending or failed,
even when there is no error string yet. A successful stop clears uncertainty.
The phase belongs to manager lifecycle; a native proxy's ActiveState is a separate
external observation, except while the proxy starts or waits for its next try:
it is `activating` then. Missing fields from an older daemon remain supported.
These fields do not claim immutable aggregate snapshots or new health semantics.
A system unit with `User=` also reports `user`, the account of the definition
that owns its invocation, and `userSid`, the SID that invocation resolved;
`winctl status` shows them as `User:`. While the invocation has a process it
also reports `userLogon`, `s4u` or `session`, and for `session` the session
whose token it used in `userSession`; `winctl status` shows `Logon: s4u` or
`Logon: session 2` ([session logon](UNIT-REFERENCE.md#session-logon)).
Machine status reports `unitDirectory`.

`winctl status UNIT` exit codes are systemctl-shaped: **0** active, **3** loaded but inactive/failed, **4** not loaded. Transport/protocol errors keep their existing non-zero exit. Machine status (no unit) exits 0 on success.

`winctl stop` and `winctl restart` exit **1** and name every unit that did not
stop, also when only a dependent of the named unit failed to. A restart then
still starts the units again first.

`winctl status UNIT` shows what happened to the unit, as far as this manager has
seen it:

| Line | Meaning |
| --- | --- |
| `Started` | When the main process of the current or last invocation was created; without a process, when the start succeeded. |
| `Restarts` | Automatic restarts since the last start that was not automatic. |
| `Last exit` | Time, exit code and reason of the last exit, also after a later start. |
| `Journal`, `Journal error` | Lost log lines and storage errors of the unit since this manager started. |

The protocol has them as `startedAt`, `restarts`, `lastExitAt`, `lastExitCode` and
`lastExitReason`. They start empty with each manager; the [unit's
log](#history-of-a-unit) keeps the history. Machine status also names sessions
whose user manager could not be started, and why `user-admission.json` or
`user-levels.json` could not be loaded.

Start/stop/restart replies and admitted failures include `OperationID`; unit
status exposes `LastOperationID`. Use `winctl operation ID` to query that
transaction's outcome independently of current unit state. The manager retains
pending operations and its latest 256 completed records; history resets when
the manager exits. See [operation history](OPERATIONS.md) for admission
budgets, query exit codes, compatibility, and current limits.

### Build identity and capabilities

`winctl capabilities` asks the running manager on the selected pipe which
build it is and which contracts that build enforces. `winctl --version` and
`winunitd --version` only print the release string of the local executable.
The query does not start, stop or query units. The JSON result has these
fields:

| Field | Meaning |
| --- | --- |
| `product`, `version` | `winunitd` and the release string |
| `commit`, `modified` | Source revision embedded at build time, and whether the tree had local changes; both are omitted for a binary built without version-control data |
| `go`, `platform` | Compiler and `GOOS/GOARCH` |
| `scope` | `system` or `user`: the endpoint that answered |
| `level` | The [level](USER-LEVELS.md) of a user manager; absent on the system endpoint |
| `protocol` | Control protocol name, version and the methods this endpoint implements |
| `formatVersions` | Accepted `[Unit] FormatVersion=` values |
| `features` | Contract names that this endpoint enforces |
| `jobLimits` | Directives applied to the Job Object of a managed process service. `IoPriority` is a process setting on the main process and is not listed |
| `userManagerModes` | User-manager token modes that the system endpoint launches: `interactive` for the level `session`, `interactive-admin` for `session-admin`, and `headless-s4u` or, on a borrowed sign-in, `headless-session` for `background`. Status shows them as `mode` in `userInstances`, which has no `session-admin` managers. Empty on user endpoints |
| `experimentalUserManagerModes` | Implemented user-manager modes outside supported release claims, currently `headless-store-uri` (the optional credential-store fallback); empty on user endpoints |
| `directives` | Recognized directive names per section |

| Feature | Contract |
| --- | --- |
| `exec-stop` | `ExecStop=` runs one cooperative stop helper ([unit reference](UNIT-REFERENCE.md#core-directives)) |
| `restart-backoff` | Format-2 `RestartBackoff=exponential` with `RestartMaxDelaySec=` ([recovery delay and backoff](UNIT-REFERENCE.md#recovery-delay-and-backoff)) |
| `job-limits` | The `jobLimits` directives are applied to the Job Object of each managed process service; native SCM and task proxies do not reach this path |
| `linger-s4u` | System endpoint only: lingering users get a headless user manager through an S4U logon |
| `unit-user-s4u` | System endpoint only: `User=` in a system unit runs its processes as that account through an S4U logon ([accounts](UNIT-REFERENCE.md#accounts)) |
| `unit-user-session` | System endpoint only: `UserLogon=session-or-s4u` starts a `User=` unit with a copy of its account's signed-in session token when there is one, S4U otherwise, and ends the invocation when that session signs out ([session logon](UNIT-REFERENCE.md#session-logon)) |
| `user-levels` | The service and the user managers it starts know the [levels](USER-LEVELS.md) `background`, `session` and `session-admin` |

A name is listed only when the answering endpoint enforces that contract. On
Windows the system endpoint lists all seven and user endpoints omit
`linger-s4u`, `unit-user-s4u` and `unit-user-session`. A user manager started by hand
without `--level` omits `user-levels` too. Builds for other systems are test stand-ins with stub launchers
and list only `restart-backoff`, with empty `jobLimits` and mode lists. A name
is never reused for different behavior; a new contract gets a new name. The
result describes the build, not qualification: the limits recorded in
[milestones](MILESTONES.md) and the evidence documents still apply, and
experimental entries are not release support. Build fields (`product`,
`version`, `commit`, `modified`, `go`, `platform`, `formatVersions` and
`directives`) are the same on both endpoints of one binary. Methods, features
and modes describe the answering endpoint and do not depend on the caller's
permission to use them. A user endpoint's answer does not attest the system
manager's build; query the system endpoint for that. A recognized directive
can still be rejected by format, kind or type rules, so use `verify` for a
concrete file.

`--require NAME` (repeatable or comma-separated) exits 1 unless every name is
listed; the JSON is still printed. A manager built before this query,
including `0.2.1-beta`, answers `method-not-found`. winctl then reports that
the manager is below any capability floor and exits 1. A missing, malformed or
foreign reply also exits 1.

An external installer or supervisor that must bind to an exact clean build
should require, on the system endpoint: the expected `version`; a present
`commit` equal to the package's build-manifest commit; and an explicit
`modified: false`. A missing commit or modified state cannot satisfy that
floor, and a development build from a changed tree keeps its commit but reports
`modified: true`. It should also require the features its units depend on, and
refuse to hand over ownership otherwise. Source identity is not artifact
identity: hash the installed files against the package's build manifest to bind
the exact bytes. Repeat these checks after every install, repair, upgrade or
rollback ([servicing](INSTALLATION.md#servicing-a-running-manager)). Release
binaries carry the revision because `tools/build` builds with version-control
data and rejects a binary whose embedded revision differs from the manifest
commit ([building](BUILDING.md)). Each manager start also records its version
and commit on the `daemon.open` record of the
[daemon log](OPERATIONS.md#durable-daemon-log).

### Enable links

`winctl enable` writes files under `<base-dir>\enabled\<target>\<unit>` (not NTFS symlinks). A fresh daemon start pulls in enabled Wants=/Requires= only.

## Unit files

### Verify

`winctl verify` parses a systemd-like INI unit and checks MVP rules. It does not need a running daemon when given a file path:

```text
winctl verify C:\path\foo.service
winctl verify C:\path\foo.timer
winctl verify C:\path\foo.registry
winctl verify C:\path\foo.eventlog
winctl verify C:\path\foo.path
```

Unknown directives are errors. `ExecStart=` must be an absolute Windows path (`SearchPath=no`). An omitted `WorkingDirectory=` is a warning (System32 is not the default). `Environment=` values are literals (`${}` is not expanded).

Unknown sections are errors too, and neither is ever a warning: path verify
exits 1, `daemon-reload` rejects the whole candidate and keeps the accepted
revision, and verify of a loaded unit whose file gained one reports
`ok: false`. `0.2.1-beta` applies the same rule but does not recognize the
directives added since: `ExecStop`, `ExecStopArg`, `FormatVersion`,
`PathExistsAll`, `ReadinessEndpoint`, `ReadinessExpectedStatus`,
`ReadinessIntervalSec`, `ReadinessMode`, `ReadinessTimeoutSec`,
`RemainAfterExit`, `RestartBackoff`, `RestartMaxDelaySec`, `User`, `UserLogon`,
`WatchdogFailureThreshold`, `WatchdogGraceSec`, `WatchdogTimeoutSec`,
`WindowsCPUQuota` and `WindowsCPUWeight`. A unit that uses one fails there:
reload rejects the candidate, so verify by name reports a new unit as not loaded.
Up to 0.6.2, one such file also kept every other unit from loading when the
manager started. An already accepted unit whose file
gained such a directive stays loaded and verifies with `ok: false`.

Path verify uses the parser of the `winctl` that runs it, so use the `winctl`
installed with the manager. Behavior that changed without a new directive,
such as the oneshot completion default, is visible neither to `verify` nor in
the capability result: recognizing a directive does not promise its default,
and no feature names that default. Set such directives explicitly (for example
`RemainAfterExit=no`); a release that lacks them then rejects the unit.
Warnings, such as
`MemoryMax=` with `Type=scm` or an omitted `WorkingDirectory=`, report
settings that are ignored or defaulted and do not fail verification. Treat
them as failures when every written setting must take effect.

Path vs unit name: a name with no `/`, `\`, or drive prefix is always a unit name, even if a same-named file exists in the cwd. Use `./foo.service`, `.\foo.service`, `C:\path\foo.service`, or `winctl verify --file foo.service` (`-f`). Mixing unit names and paths in one invocation is a usage error. `winctl verify foo.service` (unit name) talks to the daemon.

### Restart and start limits

`Restart=` supports `no` / `always` / `on-failure` / `on-watchdog`.

`[Unit]` `StartLimitIntervalSec=` / `StartLimitBurst=` default to 10s / 5. `StartLimitBurst=0` is unlimited. Burst starts inside the interval fail with reason `start-limit`, and the error text adds why the last attempt failed: `start-limit: exit status 3`. Timer/watch activations and automatic recovery share this budget; a redundant activation of an already-running process does not consume another start. Explicit `winctl start` resets the limit.

A start in progress shows `activating/start`. A start that fails is retried
under the same policy as a failed exit; while the unit waits it shows
`activating/auto-restart` with the reason of the last failure. The error of an
exit starts with the exit code, followed by any problem with `ExecStop` or the
cleanup: `exit status 42; ExecStop: ...`. A unit ended by a resource limit shows
that first: `resource-limit; exit status 1`, where the code can be the one
winunitd ended the job with. See
[failed starts](UNIT-REFERENCE.md#failed-starts).

Format 2 adds capped exponential recovery with `RestartBackoff=` and
`RestartMaxDelaySec=`; see [recovery delay and backoff](UNIT-REFERENCE.md#recovery-delay-and-backoff).

The daemon admits up to 32 simultaneous start transactions, with up to 16
concurrent adapter calls per transaction. Excess operator starts report capacity
exhaustion and may be retried. Explicit stops use a separate 32-transaction
budget; shutdown bypasses both budgets. Native watch activations
wait for capacity; timer activations retry without consuming a second deadline.
These pending retries are not yet durable across a daemon crash.

### Invocation IDs

Each unit start (including `Restart=` relaunch) gets a new UUID. `winctl status` prints `InvocationID=`. Journal lines for that run carry the same ID. The process env includes `WINUNIT_INVOCATION_ID`. An `ExecStop` helper receives that ID with `-stop` appended; see the [unit reference](UNIT-REFERENCE.md#core-directives) for the helper contract.

### Notify and watchdog

`Type=notify` stays activating until the unit writes `READY=1` on `WINUNIT_NOTIFY_PIPE` (`\\.\pipe\winunitd\notify\<invocation-id>`), or `TimeoutStartSec` fires. Each invocation gets a distinct endpoint, including identical unit names in different managers and restarts of the same unit. Clients must use the injected address rather than derive or cache one from a unit name. `NotifyAccess=main` only. Scripts send `READY` / `WATCHDOG` / `STATUS` with `winunit-notify.exe`.

The current notify transport sends a `WINUNITD-NOTIFY/1` line from the server before the client writes its payload. Clients must read this acceptance banner before sending and closing, preventing a short-lived Windows pipe connection from being discarded before acceptance. The banner is not a readiness acknowledgement. Upgrade `winunit-notify.exe` and the daemon together: older daemons do not send it, so the current helper will time out against them. Custom clients should adopt the handshake; legacy write-only clients retain the early-disconnect risk.

| Mode | Behavior |
| --- | --- |
| `WatchdogMode=notify` (default with `WatchdogSec=`) | Injects `WINUNIT_WATCHDOG_USEC`; missed heartbeat fails the unit |
| `WatchdogMode=tcp` | Connect-only on `WatchdogEndpoint=` (`127.0.0.1:port` or `[::1]:port`) |
| `WatchdogMode=http` | GET `WatchdogEndpoint=` (`http://127.0.0.1:...`); expects `WatchdogExpectedStatus=` (default 200) |

TCP/HTTP endpoints must be loopback; non-loopback is a parse error and is never dialed. A missed or failed probe fails the unit (`failed` / `watchdog`), then `Restart=` (including `on-watchdog`).

### Resource limits (Job Object)

Limits apply on the existing per-unit job. Hitting `MemoryMax=` or `ProcessLimit=` fails the unit with reason `resource-limit` on `winctl status`; `Restart=` still applies.

| Directive | Semantics |
| --- | --- |
| `MemoryMax=` | Job-wide commit cap (`K` / `M` / `G`) |
| `ProcessLimit=` | Active processes |
| `PriorityClass=` | `idle` / `below-normal` / `normal` / `above-normal` / `high` (not `realtime`) |
| `CPUWeight=` | 1–10000 → Windows job weight 1–9 as `clamp(1, 9, (CPUWeight + 1110) / 1111)` |
| `CPUQuota=` | `N%` with N in **1–100** = percentage of **available CPU** (relative to a CPU-controlled parent job when nested) → `CpuRate = N * 100` (Windows max 10000; not systemd per-CPU) |
| `IoPriority=` | `idle` / `low` / `normal` / `high` via `NtSetInformationProcess` after job assignment |

These CPU names apply to format 1. Format 2 uses exact native
`WindowsCPUWeight=1..9` or `WindowsCPUQuota=1%..100%`; see the
[format and migration table](UNIT-REFERENCE.md#format-selection-and-migration).
Weight and quota cannot both be set. Job Objects have no I/O-priority class; a failed `IoPriority=` set fails activation with reason `configuration`. These are Windows Job Object semantics, not cgroup `cpu.weight` / `cpu.max` / `io.weight`.

`winctl verify` rejects bad sizes, `ProcessLimit=0` or negative, unknown `PriorityClass=` (including `realtime`), `CPUWeight=` outside 1–10000, `CPUQuota=` without `%` or N outside 1–100, both CPU keys together, unknown `IoPriority=`, and those keys on `.timer` / `.target`.

### Proxy unit types

**`Type=scm`** — system-manager proxy for an existing SCM service (`ServiceName=` required, e.g. `MSSQLSERVER`). Maps StartService / StopService / QueryServiceStatusEx to ActiveState. Already running/stopped is success. No CreateProcess, Job Object, ExecStart, notify pipe, `WINUNIT_*` env, or WatchdogMode. Timeouts wait for SCM state. `Restart=` applies to start failure only; bounded background observations detect confirmed inactivity and stop bound dependents. Query failures remain diagnostics; they do not prove inactivity. Invalid in a user unit. Does not register or edit SCM configuration (not `import-service`).

**`Type=scheduled-task`** — system-manager proxy for an existing Task Scheduler task (`TaskName=` required, e.g. `\Backups\LegacyBackup`). Native `.timer` is preferred for new schedules; this type is legacy interop. Maps IRegisteredTask.Run / Stop / State to ActiveState. Same constraints as `Type=scm` (no process ownership, no watchdog; `Restart=` on start failure only). Invalid in a user unit. Does not create or edit the task definition (not `import-task`).

A start of a task succeeds once Windows shows the task running, or shows that it has
run and ended. How it ended does not matter for the start: the result goes to the log
of the unit, and the unit is then inactive. So a short task runs once.

- Results of the forms `0x8004xxxx` and `0x8007xxxx` count as errors of Windows. A
  program that does not exist fails the start at once, with the text of Windows:
  `The system cannot find the file specified. (0x80070002)`.
- A run that Windows accepts but does not start, such as a task of an account that is
  not signed in, fails after `TimeoutStartSec=` with `accepted the run but was not seen
  running`.
- `Restart=` applies only when Windows refused the run or the start never got its
  turn. Once Windows has accepted a run, nothing repeats it.

After=/Requires=/Wants= work so a native unit can wait until the proxy reports running.

### Companion units

Path, registry and event-log companions start `foo.service` by basename and do not accept `Unit=`. Timers accept an explicit `Unit=` target, as described below.

| Type | Trigger | Notes |
| --- | --- | --- |
| `.registry` | `[Registry]` `RegistryChanged=HKLM\…` or `HKCU\…` | Key+subtree via `RegNotifyChangeKeyValue`. Missing key → reason `configuration`. System-scope verify rejects `HKCU`; `winctl --user verify` accepts `HKCU` and `HKLM`. |
| `.eventlog` | `[EventLog]` `EventLogTrigger=<Channel>:EventID=<uint16>` | Via `EvtSubscribe`. Subscribe failure or unknown channel → reason `configuration`. `winctl --user verify` rejects `System` and `Security`. |
| `.path` | `[Path]` `PathChanged=` (absolute, repeatable OR) and/or an existence predicate | Format 1 repeated `PathExists=` is AND. Format 2 repeated `PathExists=` is OR; `PathExistsAll=` is explicit AND. Do not mix existence operators. Changes use nonrecursive directory notifications; missing existence paths wait for creation. |

### Timers

Internal scheduler (not Task Scheduler). `OnBootSec` is since machine boot and runs once per boot; `OnStartupSec` is since this winunitd instance; `OnUnitActiveSec` is since the last successful start of the target. A `foo.timer` activates `foo.service` when `Unit=` is omitted. See [clock domains](OPERATIONS.md#timer-delivery-and-clock-domains) for what repeats a run and what does not.

`winctl list-timers` / `status` show next/last elapse when a timer is active, and why its last activation failed. Calendar `Next` is recomputed after a wall-clock jump (`Engine.ClockChanged`, driven by SCM `SERVICE_CONTROL_TIMECHANGE` and `SERVICE_CONTROL_POWEREVENT` / `PBT_APMRESUMEAUTOMATIC`). Console mode has no `WM_TIMECHANGE` window; a 30s poll is the fallback. Timer last-run state lives under `<base-dir>\runtime\timers\`.

## Journal and logs

stdout/stderr are stored under `<base-dir>\journal\<encoded-unit>.log` (system: `C:\ProgramData\winunitd\journal\`; user: `journal\` beside the units of the [level](USER-LEVELS.md#where-the-units-are)). Current file capped at 10 MiB with 3 rotated generations (`.log.1` … `.log.3`). Filenames percent-encode Windows-forbidden characters. The writer timer-flushes; `Sync` runs on unit exit, daemon shutdown, and rotate — not per line.

A stop waits for the last output of the unit: at most 2 seconds, and at most half
of what is left of the stop's limit. The end of the output normally comes at once;
only a process outside the unit that still holds the output makes a stop take that
time.

Records are JSON lines with `v=4` (`continuation`, `partial`, `severity`, `session`, `userSid`, plus timestamp/unit/pid/stream/message/invocationId). Captured stdout/stderr messages are split at UTF-8 boundaries into fragments of at most 64 KiB; JSON escaping can expand the stored record. `continuation=true` joins the preceding fragment for the same invocation and stream; `partial=true` means the fragment has no terminating newline, including an unterminated final line. These fields are also exposed by the logs API.

Raw stdout/stderr capture stores an empty severity: the stream and message text do not establish an application log level. Explicit supervisor diagnostics retain their supplied severity and `daemon` stream. Readers accept mixed `v=1`/`v=2`/`v=3`/`v=4` and preserve recorded values without rewriting old lines. Earlier v2/v3 captures may therefore retain their historical stdout→`info` or stderr→`err` labels. Consumers must treat an empty severity as unknown and keep stream identity separate. The field layout remains readable by previous journal readers; older readers may display fragments as separate lines.

Capture uses a bounded writer queue: at most 4 MiB of pending message data per invocation, 16 MiB per store, 12,288 pending fragments per invocation, and 16,384 queued fragments overall. The per-invocation record cap prevents one stream of short lines from consuming the entire shared queue. These limits exclude stream read buffers, per-unit flush buffers, record metadata, JSON expansion, and other manager memory. The single writer preserves enqueue order; blocked storage can affect every unit's journal, but capture keeps draining and rejects new fragments when a limit is reached.

Unit status exposes cumulative `logDroppedRecords`, `logDroppedBytes` (normalized message bytes, excluding line endings), `logStorageErrors`, and `logLastStorageError`. Counters reset with the manager. Drop counters cover rejected fragments and pending records abandoned by a failed close. Sync failures or external file damage can lose additional data. Do not treat continuation metadata as proof of a complete line after loss.

Journal waits honor their context during capture and sync; close waits up to five seconds, returns an error on timeout, and retains file ownership for cleanup if storage recovers. After an interrupted append, reopening the journal adds a missing newline before new records and reports the repair; existing bytes are preserved. During a live write failure, each file retains the exact unwritten suffix of its current batch (at most 4 KiB or one larger serialized record) and retries with a 1 to 30 second backoff. New records for that file are rejected and counted while recovery is pending. A recovered write resumes without reopening or duplicating the retained record. Actual volume exhaustion and automatic recovery passed on a disposable Server Core baseline copy; see [R1 evidence](R1-EVIDENCE.md). Fairness under aggregate overload remains pending.

### History of a unit

The log of a unit also tells what happened to it, in lines of the stream `daemon`:
`started`, `exited`, `ended` (by a limit, a watchdog or a sign-out), `restart in`,
`start failed`, `stopped by request` and `stop failed`, with the exit code and the
reason. Such a line has the time of the event itself, so it can stand after a line
with a later time. A target has these lines too.

A unit in a restart loop gets its own lines for five restarts in a row, and then one
summary every ten minutes, such as `restarted 214 times since 2026-12-24 10:12:03;
last exit: exit status 3`. The loop ends when the unit runs for a minute, is stopped
or started by hand, or is not restarted any more. The last end always gets its line.

### Reading logs

```text
winctl logs UNIT [--follow] [--since <when>]
```

`--since` is a lower bound (RFC3339, `YYYY-MM-DD`, Go duration such as `1h`, or `1 hour ago`); a bad value is an error. `--follow` polls new lines with a cursor over the existing `logs` RPC (no streaming). `--since` chooses where the first page starts; from then on the cursor decides, however old its line has become. `--boot` is not implemented.

Log responses are paginated below the 1 MiB RPC limit. `winctl logs` reads every page, including without `--follow`. API clients should request the returned `cursor` while `more` is true, and stop when it does not change; `winctl logs` then reports that not all lines are shown and exits 1. A single entry too large for a response returns an explicit error. Each query has a five-second deadline, and at most four queries per store may occupy storage workers. A timed-out native read or flush retains its slot until it returns; further queries receive a capacity error when all four slots are occupied. Cancellation preserves the supplied cursor. These limits bound requests and workers; they cannot interrupt an underlying Windows filesystem call.

A query opens the current file and its three rotated generations together, so a
rotation meanwhile neither fails nor hides lines. The line of the cursor is looked
for in all of them. If it is gone, because rotation removed it or a power loss
took it, the query resumes one minute before the time of the cursor; lines may
then repeat.

## User managers and linger

A user can have a manager at each of three levels: `background`, `session` and
`session-admin`. [Levels of a user's units](USER-LEVELS.md) tells what they are, how an
administrator allows them, and where their units are. This section describes how the
managers run.

The level `session` requires admission. The default admits only administrator-enabled users in `<base-dir>\user-admission.json`; a missing file admits none. Administrators may instead select `unit-files` mode to delegate admission to user unit-file presence. Explicit per-SID disable overrides delegation. See [configuration and qualification limits](USER-ADMISSION.md).

For an admitted interactive user the system manager launches `winunitd --user-manager <SID>` (same binary, not an extra SCM service) using `WTSQueryUserToken`. The level `session-admin` starts in the same way, with the full token of the same sign-in. There is one manager per user and level. System `list-units` does not show user units. Policy and existing sessions are reconciled every ten seconds; explicit changes also invalidate pending admission results.

Units load from the unit directory of the level, `%LOCALAPPDATA%\winunitd\units\` for `session`. User processes get a deterministic environment (`USERPROFILE`, `LOCALAPPDATA`, `APPDATA`, `TEMP`, `TMP`, `USERNAME`, `USERDOMAIN`).

The system manager's native user launch obtains its default environment from the
target token, excluding the broker process environment. AppData paths use Windows
known-folder resolution. It does not inherit broker handles; Windows supplies
default standard streams. R4 qualified interactive and headless managers,
including profile lifetime, for local and domain accounts
([evidence](R4-EVIDENCE.md#headless-linger-and-credential-limits)).

The user control listener opens before default and graphical-session target
activation. Pending notify readiness leaves `status` and `stop` available,
including control calls from the starting workload. Failure to open that
listener prevents boot activation; a later listener failure cancels pending
boot work.

Each user manager watches WTS for its SID and starts builtin `graphical-session.target` while that SID has a suitable interactive session (Inactive when none, including linger-without-session). `RequiresInteractiveSession=yes` skips that unit when no suitable interactive session exists (SessionMode is not implemented).

Administrators can `winctl enable-linger <user>` on the system pipe (not `--user`). Linger state is a tiny record at `<base-dir>\linger\<SID>` (not an NTFS symlink). At boot, lingering user managers start with no session. They have the level `background`. A sign-out does not stop one that runs on its own S4U logon; `disable-linger` stops it. Non-admin enable-linger fails closed.

A user manager is [asked to stop](OPERATIONS.md#how-a-user-manager-stops) before it is terminated, so `ExecStop=` of user units runs, except at a sign-out: there Windows ends the session's processes first.

Linger grants `background` and nothing else. Enabling it while the user's `session`
manager runs starts a second manager beside it, with units of its own; before 0.7.0
the one replaced the other at the sign-out. Later sign-ins and sign-outs do not
replace a `background` manager that runs on S4U.

A headless manager runs with an S4U token. Its units have no Windows
credentials for other machines, so a share needs credentials the unit supplies
itself, and DPAPI, Credential Manager and EFS are not available to them
([credential limits](R4-EVIDENCE.md#headless-linger-and-credential-limits)).
A domain account's manager starts once a domain controller answers; the broker
retries. If the user is signed in while none answers, the manager
[runs on that sign-in](USER-LEVELS.md#what-differs-between-the-levels) until the
sign-out. While linger holds a roaming profile, that profile stops roaming on
this machine.

S4U uses a trusted LSA connection (`LsaRegisterLogonProcess`; LocalSystem has `SeTcbPrivilege`). An optional named CredMan/LSA URI on the linger record is used only if present and S4U is insufficient for outbound network creds. That fallback calls `LogonUserW` with `LOGON32_LOGON_BATCH` (never a password in a unit file, env, or path). The daemon logs which path produced the token (`s4u` vs `store-uri`).

### Running a user's units from SYSTEM

LocalSystem or an administrator can run units as an ordinary user without that
user signing in, through the user's own manager. The [Go client](#control-api)
offers the same calls as `winctl`.

1. `winctl enable-linger EXAMPLE\alice` on the system pipe. The reply names
   the user's SID. The system manager starts a `background` manager for that user
   now and at every boot. Linger is a separate grant; it does not need an entry
   in `user-admission.json`.
2. Wait for that manager: retry
   `winctl --user=EXAMPLE\alice --level=background status` (or
   `client.DialUserLevel` with the SID) until it answers, with a deadline. While it
   does not, `winctl levels EXAMPLE\alice` shows the reason and the next attempt.
3. `UnitDirectory` in that status is where the manager reads its unit files. Do
   not compose the path: it is under `C:\ProgramData` for this level. Write the
   unit file in that directory completely before reloading: write it under a name
   the manager ignores, such as `worker.service.tmp`, then rename it. A file that is
   created there gets the right permissions; one that is moved in from elsewhere
   does not.
4. `winctl --user=EXAMPLE\alice --level=background daemon-reload`, then `enable`
   and `start`.
   Reload accepts all of the user's unit files or keeps the previous set, so
   check its errors. Only enabled units, wanted by `default.target`, start at
   boot. Units with `RequiresInteractiveSession=yes` skip starting while the
   user has no suitable interactive session.

`winctl --user=EXAMPLE\alice --level=background unit-of-process PID` attributes a
process to one of the units of that manager. The whole procedure, a cold boot
without a sign-in and the removal were checked natively before there were levels
([evidence](R4-EVIDENCE.md#units-placed-by-system-in-a-lingering-users-manager)).

To remove a unit: `stop`, `disable`, delete the file, `daemon-reload`. Deleting
the file alone leaves a running unit running. `disable-linger` revokes the
grant for the whole level, so revoke it only when nothing else needs that
user's `background` manager.

## Unverified

Unit tests and GitHub Actions `go test ./...` on `windows-latest` are not a live production Windows proof. These paths are implemented; they have not been signed off on a real machine in the conditions below. Silence is not verification.

- **Job CPU/I/O** — `CPUWeight=` / `CPUQuota=` and `IoPriority=` are unit-tested (set + query back). Live throttling and I/O-class effect under load are unverified.
- **EvtSubscribe** — `.eventlog` subscribe + Application `ReportEvent` tests exist. Production channel rights, Security, and custom logs on a real host are unverified.
- **ReadDirectoryChangesW** — `.path` watches fire in unit tests on temp directories. Long-lived, network, reparse-point, and volume-unmount behavior is unverified.
- **Lingering-child journal** — journal wait is bounded by `TimeoutStopSec` (#83). That linger-and-abandon path on a live Windows host is unverified.
- **Admin vs non-admin pipe Peer / elevated `winctl --user`** — token Peer and DACL tests exist. UAC-filtered vs elevated token on the user pipe is unverified. CI runners are typically already Administrators.
- **Live SYSTEM S4U** — `TestSYSTEMLingerTokenDuplicatePrimaryAndCreateProcessAsUser` skips unless LocalSystem (`psexec -s`). GitHub Actions `windows-latest` is not SYSTEM.
- **SCM TIMECHANGE / POWEREVENT** — the service accepts those controls. Live delivery to a running service (calendar `Next` recompute) is unverified. Console mode falls back to a 30s poll.

Development builds support `winctl cancel ID`; see [explicit cancellation](OPERATIONS.md#explicit-cancellation) for completed-member preservation, pending cleanup and exit codes.
