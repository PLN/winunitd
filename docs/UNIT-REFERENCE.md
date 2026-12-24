# Unit reference

This documents the implemented format. It takes precedence over proposed syntax
in Design v2. Existing core directives and argument parsing are compatibility
commitments for unversioned files. `[Unit] FormatVersion=2` explicitly selects
the path and Windows CPU policies below. Omitted `FormatVersion` and explicit
`FormatVersion=1` retain the legacy policies. Unknown versions and duplicate
version markers are errors, including repeated identical markers.

## Format selection and migration

| Policy | Unversioned / format 1 | Format 2 |
| --- | --- | --- |
| Repeated `PathExists` | All paths must exist (AND) | Any path may exist (OR) |
| Explicit all-path predicate | `PathExists` | `PathExistsAll` |
| CPU weight | `CPUWeight=1..10000`, mapped to native 1..9 | `WindowsCPUWeight=1..9`, exact native weight |
| CPU quota | `CPUQuota=1%..100%` | `WindowsCPUQuota=1%..100%`, exact native hard cap |
| Literal executable with repeated `ExecStartArg` / `ExecStopArg` | Spaced path must exist during verification | No filesystem-based argument disambiguation |

Do not mix `PathExists` and `PathExistsAll` in one file. Format 2 rejects the
legacy CPU names even when empty; format 1 rejects the new CPU names and
`PathExistsAll`. Weight and quota remain mutually exclusive. Neither format
changes the oneshot completion policy described below.

Preview a conversion before replacing an installed file:

```powershell
winctl migrate --file .\app.service
winctl migrate --file .\app.service --output .\converted\app.service
winctl verify --file .\converted\app.service
```

The first command prints the converted file to stdout and changes to stderr.
`--output` creates a new file exclusively and refuses an existing destination.
The source stays unchanged; migration does not connect to a manager or reload
units. Review and install the converted file, then reload explicitly. Active
invocations and armed path watches keep their captured policy until stopped;
the next activation uses the accepted replacement.

Conversion preserves the effective legacy CPU mapping and renames `PathExists`
to `PathExistsAll` to retain AND behavior. It removes overridden or ineffective
CPU assignments, preserves comments and unrelated directives in order, and
validates the result within the 64 KiB file limit. Changed continued assignments
are flattened; converted legacy files use UTF-8/LF. An already valid format-2
file is returned unchanged. Invalid input produces no output file. A write
failure leaves the newly created destination for inspection and reports failure.

## File grammar

Use UTF-8, optionally with a BOM, and `.service`, `.target`, `.timer`, `.path`,
`.registry`, or `.eventlog` filenames. Unit names/references are normalized to
lower case. Section and directive names are case-sensitive.

Blank lines and whole-line `#` or `;` comments are ignored. Inline comments are
literal value text. Values are trimmed around `=`. A trailing backslash preceded
by whitespace joins the next line; a Windows path ending in backslash does not.
Repeated sections are processed in file order. Scalars use the last assignment;
the list exceptions are specified below. Unknown sections/directives and sections
in the wrong file kind are errors. `[Unit]` and `[Install]` apply to every kind;
the kind-specific section applies only to its corresponding file suffix.

Booleans accept yes/no, true/false, on/off, 1/0, y/n, and t/f, case-insensitively.
Durations accept nonnegative seconds without a suffix, `5s`, `250ms`, `1h 30min`,
and `infinity`. Use explicit finite timeout values for applications.

There is no implicit shell, executable search, environment expansion, template
specifier expansion, or systemd drop-in syntax. Invoke PowerShell or cmd.exe
explicitly if the application needs a shell.

## Core service example

Save as `app.service`, adjust paths, verify, then reload and start it:

```ini
[Unit]
Description=Example application
StartLimitIntervalSec=10s
StartLimitBurst=5

[Service]
Type=simple
ExecStart=["C:\\Apps\\Example\\app.exe", "--config", "C:\\Apps\\Example\\app.json"]
WorkingDirectory=C:\Apps\Example
Environment=LOG_LEVEL=info "APP_LABEL=Example application"
Restart=on-failure
RestartSec=2s
TimeoutStopSec=10s

[Install]
WantedBy=default.target
```

```powershell
winctl verify --file .\app.service
# Copy to C:\ProgramData\winunitd\units\app.service as administrator.
winctl daemon-reload
winctl enable app.service
winctl start app.service
winctl status app.service
winctl logs app.service
```

System units run as LocalSystem unless `User=` names another account. Do not
place user-writable executables or scripts in a privileged system unit.

### Accounts

`User=` in a `FormatVersion=2` system unit of `Type=simple`, `oneshot` or
`notify` runs the main process, its descendants and `ExecStop` as that account:
`DOMAIN\name`, a local name, or a SID. No password is involved. Before each
start the system manager logs the account on with an S4U logon, loads its
normal profile (creating it on first use) and starts the process on a private
desktop. With `UserLogon=session-or-s4u` it uses the account's signed-in
session instead when there is one ([session logon](#session-logon)). The process gets the account's own environment, with `USERPROFILE`,
`APPDATA`, `LOCALAPPDATA`, `TEMP`, `TMP`, `USERNAME` and `USERDOMAIN` set from
its profile, then the unit's `Environment=`, then the manager's variables.
`HOMEDRIVE` and `HOMEPATH` are removed, as for user managers.

```ini
[Unit]
FormatVersion=2
Description=Worker running as alice
[Service]
ExecStart=["C:\\Apps\\worker.exe", "--serve"]
WorkingDirectory=C:\Apps
User=EXAMPLE\alice
Restart=on-failure
RestartSec=5s
[Install]
WantedBy=default.target
```

- An S4U logon has no Windows credentials for other machines: shares need
  credentials the unit supplies itself, and DPAPI, Credential Manager and EFS
  are not available. An administrator account runs with its full,
  elevated token.
- The logon is a network logon: the process belongs to `NETWORK`, not to
  `INTERACTIVE`, `SERVICE` or `BATCH`, so access granted only to those groups,
  such as writing to `C:\Users\Public`, is denied. `taskkill.exe` refuses to
  run under such a logon; a stop command can end the main process with
  PowerShell's `Stop-Process -Id $env:MAINPID` instead.
- The account is resolved and logged on at every start. A start that cannot do
  so (an unknown account, an unreachable domain controller) fails, and
  `Restart=` applies. An S4U logon of a domain account needs a domain
  controller; `UserLogon=session-or-s4u` lets a unit start without one while
  its account is signed in. `ExecStop` runs as the account the running
  invocation started with, even if a reload changed `User=` meanwhile, on that
  invocation's own logon, profile keeper and private desktop, and so without a
  domain controller. Two cases log on again: a completed
  `RemainAfterExit=yes` oneshot, which holds no logon, as a start does; and an
  S4U invocation whose profile keeper has ended, by S4U.
- `SYSTEM`, `LocalSystem`, `NT AUTHORITY\SYSTEM` and `S-1-5-18` mean the default
  LocalSystem launch. `LocalService` and `NetworkService` are rejected, as are
  `User=` in format 1 files, in user units (a user manager already runs as its
  user) and on `Type=scm` and `Type=scheduled-task`. `Group=` is not supported.
- Status shows the account and the SID the invocation resolved, and while it
  runs the logon its process got: `Logon: s4u` or `Logon: session 2` in
  `winctl status`, `userLogon` and `userSession` in the JSON. The journal
  records the logon of each start. Journal entries of system units carry no
  user SID.

The account's profile stays loaded while any of its processes run and is
released when the last one ends; a profile also held by the account's own user
manager or a sign-in stays loaded for them. Only administrators can write the
system unit directory of an installed manager, so `User=` lets no one run
anything they could not already run as LocalSystem.

#### Session logon

`[Service] UserLogon=` chooses where each start of a `User=` unit gets its
logon. `s4u`, the default, is the S4U logon above. With `session-or-s4u` the
manager first looks for a session the account is signed in to, active or
disconnected, and starts the process with a copy of that session's token;
only when there is no such session, or that session's token cannot be used,
does it log on by S4U, in the same start. It is accepted only beside a `User=`
that names an account other than SYSTEM; `verify` and reload reject it
anywhere else. Capabilities list `unit-user-session` on the system endpoint
when the build enforces it.

```ini
[Service]
ExecStart=C:\Apps\worker.exe
User=S-1-5-21-1-2-3-1001
UserLogon=session-or-s4u
Restart=always
RestartSec=2s
```

- Sessions are matched by the SID in their token, never by name, and another
  user's session is never used. With several, the lowest-numbered active
  session wins, then the lowest-numbered disconnected one.
- The process still runs in session 0, on the private desktop, in its unit
  job, with no window and nothing visible in the user's session. Its
  environment, profile, notify pipe and job limits are those of an S4U start.
- An administrator under UAC gets the full token linked to the session's
  filtered one, the same rights an S4U start has. If the full token cannot be
  obtained the start goes to S4U; the filtered token is never used.
- A session logon has what S4U lacks: Windows credentials for other machines,
  DPAPI, Credential Manager and EFS, and the `INTERACTIVE` group in place of
  `NETWORK` or `BATCH`. A unit gets one or the other depending on the moment it
  starts, and must not depend on the difference.
- An invocation keeps the logon it started with. A unit started by S4U is not
  replaced when its account signs in; its next start uses the session.
- When the session whose logon an invocation uses signs out, the manager stops
  that invocation (with `ExecStop`) and records
  `session <N>, whose logon this invocation used, signed out`. It counts as a
  failed exit, so `Restart=on-failure` and `always` start it again, by S4U or
  another session. Windows does not end these processes at sign-out. Lock,
  unlock, disconnect, reconnect and other users' sign-ins and sign-outs do
  nothing to the unit. A session that signs out while a start is under way
  fails that start, and `Restart=` applies; for `Type=oneshot` that holds until
  the start completes, also when its process exited 0. A completed
  `RemainAfterExit=yes` oneshot has no process left, and stays active when the
  session signs out later.
- When neither logon works, the start fails with both reasons, for example
  `User=<SID>: no signed-in session of the account; S4U logon for <SID>: ...`,
  or `session 2: linked token: ...` in place of the first half when a session
  was found and its path failed.
- `ExecStop` of an invocation on a session logon uses that logon too; it
  selects no session, so it also runs after the sign-out and off the domain
  network. That of a completed `RemainAfterExit=yes` oneshot selects one as a
  start does, the session first and S4U otherwise.
- A `User=` written as `DOMAIN\name` is still resolved to a SID before every
  start, which may ask a domain controller; write the SID to avoid that.

## Arguments and environment

`ExecStart=` accepts a JSON string array (recommended for exact arguments), or a
command line split on unquoted whitespace. In the command-line form, double
quotes group text and are removed; backslashes are literal, single quotes do not
group text, and shell operators are ordinary arguments. JSON uses normal JSON
escaping, including doubled Windows backslashes. Every array element must be a
string; an empty argument is allowed, an empty executable is not.

Repeated `ExecStartArg=` appends one literal trimmed argument per line, including
an empty argument for an empty value. Quotes on those lines are literal. When
used with a non-JSON `ExecStart`, that value is the entire unquoted executable
path, with no inline arguments. In format 1, a path containing spaces must exist
when verified in this form; format 2 treats it literally without an existence
check. JSON avoids that format-1 filesystem-dependent ambiguity. JSON argv
may also be followed by `ExecStartArg` entries. Repeating `ExecStart` replaces its
base value but does not clear the accumulated extra arguments.

`ExecStart` must name an absolute Windows executable. `WorkingDirectory` must be
absolute if provided; set it explicitly. An omitted directory produces a warning
and must not be used to assume a particular inherited directory.

Repeated `Environment=` appends assignments; an empty value clears the accumulated
list. Each line contains whitespace-separated `NAME=value` assignments, with
single or double quotes available for grouping. Values are literal: `${NAME}`
and `%NAME%` are not substituted.

## Core directives

| Section / directive | Behavior and default |
| --- | --- |
| Unit: `Description` | Display text; empty by default |
| Unit: `FormatVersion` | 1 (default) or 2; selects the explicit policies above |
| Unit: `Requires`, `Wants` | Pull dependencies into the start plan; Requires propagates start failure, Wants permits failure |
| Unit: `After`, `Before` | Ordering only; does not pull in the named unit; stops run in reverse. A cycle is an error ([configuration problems](OPERATIONS.md#configuration-problems)) |
| Unit: `PartOf` | Reverse stop/restart participation uses the running invocation's captured membership and ordering; restart restores active/activating members with new configuration, leaving otherwise unselected idle members inactive |
| Unit: `StartLimitIntervalSec`, `StartLimitBurst` | Defaults 10s / 5; burst 0 disables the limit; explicit start resets the budget |
| Service: `Type` | Default simple; simple launches a process; notify waits for readiness; oneshot waits for exit; proxies described below |
| Service: `RemainAfterExit` | oneshot only; no (default) finishes inactive after success; yes retains active state |
| Service: `ExecStart`, `ExecStartArg`, `WorkingDirectory`, `Environment` | Arguments/environment rules above |
| Service: `ExecStop`, `ExecStopArg` | Optional single cooperative stop command; same executable/argument grammar as ExecStart |
| Service: `User` | Format 2 system units of Type simple, oneshot and notify: the account the processes run as ([accounts](#accounts)); default LocalSystem |
| Service: `UserLogon` | Beside `User=`: s4u (default) or session-or-s4u, the account's signed-in session first ([session logon](#session-logon)) |
| Service: `Restart` | no (default), on-failure, always, on-watchdog; also covers a start that fails ([failed starts](#failed-starts)) |
| Service: `RestartSec` | Recovery delay; default 100ms; setting 2s is a practical application default |
| Service: `RestartBackoff` | Format 2: fixed (default) or exponential |
| Service: `RestartMaxDelaySec` | Format 2: required positive finite cap for exponential backoff; at least RestartSec |
| Service: `TimeoutStartSec` | Startup/oneshot/readiness timeout; set explicitly when startup can wait |
| Service: `TimeoutStopSec` | Shared cooperative and forced cleanup budget; default 5s; must be positive with ExecStop |
| Install: `WantedBy` | Enable links for named targets; enable does not itself start a service |

Dependency lists and `WantedBy` split on whitespace, append on repetition, and
clear on an empty assignment. Each `WantedBy` entry must be a single name:
path separators, drive or stream colons, control characters and Windows-invalid
filename characters are rejected. Use `.target` files with `[Unit]`/`[Install]` to
group services. `Requires` and ordering are independent: specify `After` when a
dependent must wait for required startup. A failed transaction does not roll back
every member that already started.

Without `ExecStop`, stop terminates the owned process job immediately. A configured
stop command runs once after successful startup, including explicit stop,
restart, shutdown and natural exit. Failed startup does not run it. The helper
uses the invocation's captured environment, directory and job limits under the
same manager identity. No shell, argument substitution or automatic signal is
implied. Use a script that synchronously requests and waits for termination.

The helper environment is a stable interface:

- `WINUNIT_INVOCATION_ID` is the stopped invocation's ID followed by exactly
  one `-stop`. Removing that final suffix once gives the invocation the helper
  must stop, which status reports as `InvocationID`. The helper's journal lines
  carry the same suffixed ID.
- `MAINPID` is the main process ID only when that process was known alive as
  the helper started. It is absent after a natural exit, and it is an
  observation at launch, not a liveness guarantee: identify the target by its
  invocation, not by the PID alone.
- Values of either name from `Environment=` or the manager's own environment
  are replaced or removed, whatever their case.

The helper runs at most once per invocation, including after a natural exit,
so it must succeed harmlessly when the main process is already gone or its
invocation is no longer the unit's current one. For example:

```ini
[Service]
ExecStart=C:\Apps\worker.exe
WorkingDirectory=C:\Apps
ExecStop=C:\Windows\System32\WindowsPowerShell\v1.0\powershell.exe
ExecStopArg=-NoProfile
ExecStopArg=-File
ExecStopArg=C:\Apps\stop-worker.ps1
TimeoutStopSec=30s
```

```powershell
# stop-worker.ps1: ask the worker of this invocation to stop, then wait.
$invocation = $env:WINUNIT_INVOCATION_ID -replace '-stop$', ''
if (-not $env:MAINPID) { exit 0 }   # the main process has already exited
# ... send a stop request that names $invocation and wait for the exit ...
```

The helper owns a separate job and writes to the unit journal. At most 32
helper attempts may remain owned. The cooperative phase gets the remaining stop
budget minus a forced-cleanup reserve of `min(total/2, max(1s, total/5))`,
where `total` is the remaining budget: 10 seconds reserve 2 seconds, 5
seconds and 2 seconds reserve 1 second, and 500 milliseconds reserve 250
milliseconds. Expiry or helper
failure proceeds to forced workload cleanup and reports failure. Late helper
creation and unfinished helper output remain owned; replacement is refused until
cleanup is confirmed. A stop retry joins cleanup without rerunning the command.
Proxy services reject `ExecStop`; multiple stop commands are unsupported.

A successful oneshot finishes inactive by default, after output
drain and owned process cleanup. Its start operation succeeds even though the
unit is inactive, so ordered dependents can proceed. A subsequent start runs it
again; concurrent compatible explicit starts share one operation rather than
queueing another run. `RemainAfterExit=yes` keeps the completed unit active;
start is then a no-op, and stop followed by start (or restart) runs it again.
Reload does not change the completion policy of an existing invocation.
For `RemainAfterExit=no`, its stop helper runs during successful completion;
with `yes`, it runs when the retained active unit is stopped.

This changes the pre-feature beta default directly: omitted `RemainAfterExit`
now means `no`. Use `yes` when completed work should remain active. There is no
format-version switch for this completion policy or automatic unit rewrite. Other service types reject this
directive. Existing `Restart=always` behavior for oneshots remains supported;
use `Restart=no` for on-demand maintenance that must not retry automatically.

## Additional accepted directives and experimental capabilities

The syntax below is accepted and retained. Its broader runtime qualification is
outside the core beta guarantee; passing `verify` is not a qualification claim.

| Section / directives | Current behavior / limitation |
| --- | --- |
| Unit: `BindsTo` | Managed peer exit/failure and confirmed SCM/task inactivity stop bound dependents using captured invocation policy; with `After`, activation requires an active peer. Native query failures remain unknown, with visible diagnostics; they do not prove inactivity |
| Unit: `RequiresInteractiveSession` | Default no; skip starting while the user has no suitable interactive session, also in a headless linger manager. `SessionMode=` and `SessionPolicy=` are not implemented |
| Service: `NotifyAccess` | main only; default main |
| Service: `WatchdogSec`, `WatchdogMode` | Positive duration enables watchdog; mode notify (default), tcp, or http |
| Service: `WatchdogEndpoint`, `WatchdogExpectedStatus` | TCP/HTTP loopback endpoint only; HTTP expected status defaults to 200 |
| Service: `MemoryMax`, `ProcessLimit` | Job-wide memory commit cap (K/M/G sizes) and positive process count |
| Service: `PriorityClass` | idle, below-normal, normal, above-normal, high; realtime rejected |
| Service: `CPUWeight`, `CPUQuota` | Format 1 only: weight 1-10000 maps to Windows 1-9; quota 1%-100%; mutually exclusive |
| Service: `WindowsCPUWeight`, `WindowsCPUQuota` | Format 2 only: native weight 1-9 or integer quota 1%-100%; mutually exclusive; rejected for external proxies |
| Service: `IoPriority` | idle, low, normal, high; failure applying it fails activation |
| Service: `ServiceName` | Required by Type=scm; proxy for an existing system service, not its installation |
| Service: `TaskName` | Required by Type=scheduled-task; proxy for an existing task, not its definition |
| Timer: `OnBootSec`, `OnStartupSec`, `OnUnitActiveSec` | Duration triggers; omitted triggers disabled. `OnBootSec` runs once per Windows boot |
| Timer: `OnCalendar` | Repeatable calendar expressions, e.g. daily, Mon..Fri 03:00, or *-*-* 12:30:00 |
| Timer: `Persistent` | Default no; persisted scheduling is experimental and not crash-safe delivery |
| Timer: `Unit` | Activated unit; defaults to same basename .service |
| Path: `PathChanged`, `PathExists`, `PathExistsAll` | Repeatable absolute paths; Changed is OR; Exists is AND in format 1 and OR in format 2; ExistsAll is format-2 AND; Changed and existence predicates can each activate |
| Registry: `RegistryChanged` | Repeatable registry key/subtree triggers; HKLM for system scope, HKCU also available to user scope |
| EventLog: `EventLogTrigger` | Repeatable Channel:EventID=number; user scope rejects System/Security |

Status, list and snapshot include `nativeProxy` for SCM/task services. It reports
the captured `kind`, `target` and Windows `owner` (`windows-scm` or
`windows-task-scheduler`), plus `query-state`, `request-start`, `request-stop`
and `request-restart` capabilities. These describe the adapter contract, not
current access rights or a promise that Windows will accept a request. Native
proxies are supported only by the system manager. Restart composes stop/start;
native process supervision and native recovery policy remain with Windows.

`ownsProcessTree`, `capturesOutput`, `supportsExecStop`, `supportsJobLimits` and
`managesDefinition` are explicitly false. winunitd does not install the native
service/task definition or place its processes in a managed workload job.
Configured native targets remain attached to their captured invocation after
reload, removal or failed cleanup; a fresh invocation adopts the new definition.
Snapshots copy this metadata without querying native liveness. Normal status
may separately overlay a current native state/PID or query error.

Timers require at least one trigger. Path/registry/eventlog units always activate
the neighboring same-basename `.service`; they do not accept `Unit=`. Empty
trigger assignments are not list-reset syntax. Paths are non-recursive watches.
Directory watches can still report metadata changes to an immediate child
entry, including a child directory changed by activity below it. Use a file path
when activation must be restricted to that filename. These are the native
[ReadDirectoryChangesW notification semantics](https://learn.microsoft.com/en-us/windows/win32/api/winbase/nf-winbase-readdirectorychangesw).
Do not rely on persistent timers for lossless or exactly-once job delivery.

Existence predicates activate at initial arm when satisfied and on an observed
false-to-true transition. Further notifications do not restart an active
companion. Separate file changes may be coalesced by Windows; this is a current
predicate, not a durable event queue.

Native CPU weight is a relative scheduling weight, not a reservation. Windows
uses weight 5 by default. A quota sets `CpuRate` to the percentage multiplied by
100 with the hard-cap flag. In a nested job with a CPU-controlled parent, the
quota is relative to that parent's allocation; otherwise it is relative to the
machine's CPU capacity. See Microsoft's
[Job Object CPU rate control reference](https://learn.microsoft.com/en-us/windows/win32/api/winnt/ns-winnt-jobobject_cpu_rate_control_information).
Status reports format-2 settings as `windowsCPUWeight` and `windowsCPUQuota`
(integer percent), using the live invocation's captured settings when present.

Proxies are system-manager only, do not own native process trees, and do not
continuously observe the native service/task after startup. Some process-only
directives on proxies produce ignored-setting warnings; read verifier warnings.
See [runtime details](RUNTIME-REFERENCE.md#proxy-unit-types) for those restrictions.

Notify clients must consume the `WINUNITD-NOTIFY/1` acceptance banner before
sending and use the current invocation's injected `WINUNIT_NOTIFY_PIPE` address.
Equal unit names in different managers and replacement invocations have distinct
endpoints. Upgrade the daemon and notify helper together. Readiness and heartbeat
details are in [the notify documentation](RUNTIME-REFERENCE.md#notify-and-watchdog).

## Recovery delay and backoff

Unversioned/format-1 files retain fixed `RestartSec` recovery delay and reject
both new backoff directives. Format 2 also defaults to fixed delay. To enable
capped exponential recovery explicitly:

```ini
[Unit]
FormatVersion=2
StartLimitIntervalSec=60s
StartLimitBurst=5
[Service]
ExecStart=C:\Apps\worker.exe
Restart=on-failure
RestartSec=1s
RestartBackoff=exponential
RestartMaxDelaySec=10s
```

Accepted automatic recoveries wait 1, 2, 4, 8, then 10 seconds, remaining capped
there. `RestartSec` must be positive for exponential mode; its omitted default
is 100ms. The cap must be finite and at least that base. A cap without explicit
exponential mode is rejected. Fixed mode continues to allow zero delay.

Backoff does not change which failures qualify for `Restart`, waive start-rate
limits or allow replacement while cleanup remains uncertain. Reload retains
the existing invocation's captured recovery policy. A real explicit start or
restart resets the backoff step and adopts the accepted definition; a redundant
start of a live invocation does neither. Timer/watch-triggered activations do
not reset recovery history or bypass their existing start limits. Successful
activation or elapsed uptime alone does not reset the step. History is local to
the manager runtime record and is not persisted across manager restart.

Status and snapshot expose `restartAttempt`, the accepted recovery step since
that explicit launch (saturating at 64), and `restartDelaySec` while waiting for
automatic recovery. The delay is the accepted total, not a live countdown.
The snapshot copies both with the same invocation/configuration identity.
Stop, removal and shutdown cancel accepted recovery; duplicate or stale results
cannot replace its wait, increment the step or affect a replacement invocation.
An explicit start during the wait replaces it and starts the unit at once.

### Failed starts

A start that fails counts as a failed exit: `Restart=on-failure` and `always`
try again after `RestartSec`. That holds for the first start and for every
automatic one, and covers a program or working directory that is missing or in
use, an account that cannot be resolved or logged on, a notification pipe or
output stream that is not available, readiness that does not arrive in time and
a oneshot that exits with an error. `winctl start` still returns the error of
its own attempt; the unit then shows `activating/auto-restart` with that reason.
If nothing could be launched, the pause is at least 100 ms, also with
`RestartSec=0`.

Each attempt counts against `StartLimitBurst`. With `StartLimitBurst=0` a unit
whose program path is wrong tries again every `RestartSec` without end. Stop the
unit, or correct the file, reload and start it.

A new process starts only once the output of the previous one is in the journal.
An attempt waits for that no longer than `TimeoutStopSec`, then fails with
`journal finalization did not complete`, and the next one waits again. A start
that waits for the output of a process you just stopped is not retried.

Not retried are a start that a stop, removal or shutdown overtakes, a setting
that Windows refuses (reason `configuration`), a unit whose previous process
could not be confirmed gone, a timer or watch that cannot be armed, and a unit
that did not start because something it `Requires` failed.

One refusal is taken up again. When an `ExecStop` helper outlives its limit, the
automatic restart is refused while the helper is still there. The restart runs
once, as soon as the helper is gone, unless a stop, a start, the removal of the
unit or a shutdown came first.

## Startup readiness probes

Format-2 `Type=simple` services can gate activation and ordered dependents on a
loopback TCP or HTTP endpoint. Without a readiness probe, simple activation still
means successful process creation. `Type=notify` keeps its authenticated READY=1
contract; it rejects endpoint readiness directives, as do oneshots and proxies.

| Directive | Default and accepted values |
| --- | --- |
| `ReadinessMode` | Omitted disables probes; explicit tcp or http |
| `ReadinessEndpoint` | Required loopback host:port for TCP or http(s) URL for HTTP |
| `ReadinessExpectedStatus` | HTTP only; default 200, integer 100..599 |
| `ReadinessIntervalSec` | 100ms; positive finite interval between failed attempts |
| `ReadinessTimeoutSec` | 1s; positive finite per-probe timeout |
| `TimeoutStartSec` | 90s when omitted with endpoint readiness; positive finite aggregate creation/readiness budget |

The first probe runs after output capture attaches to the created process.
Probes run serially; a failed attempt waits ReadinessIntervalSec before retry.
The aggregate budget also limits the per-probe request. The unit remains
activating with unknown health, and After-ordered dependents wait for accepted
readiness. Success publishes active/ready for the same invocation; any configured
watchdog starts afterward. HTTP uses the same bounded body/status and loopback
validation as watchdog probes. TCP establishes a connection only. Neither probe
proves listener ownership, authenticated application operation or version; those
remain separate application checks.

Stop, operation cancellation and shutdown cancel the active readiness request.
Timeout or main-process exit fails activation and retains normal process/job/
output cleanup ownership. A retry cannot replace unresolved resources. Configured
Restart and start limits still govern recovery. Reload does not retarget an
in-flight readiness request; the next explicit activation adopts new settings.

## Probe health policy

TCP and HTTP watchdogs observe liveness after activation. Format 2 adds:

| Directive | Default and accepted values |
| --- | --- |
| `WatchdogGraceSec` | 0; finite nonnegative delay before probing |
| `WatchdogTimeoutSec` | WatchdogSec; positive finite per-probe deadline |
| `WatchdogFailureThreshold` | 1; integer 1..1000 consecutive failures |

These directives require a managed process with `WatchdogMode=tcp` or `http`;
format 1, notify-only watchdogs and external proxies reject them. Existing files
retain the one-failure policy and interval-derived timeout. The first probe runs
after the greater of WatchdogSec and WatchdogGraceSec; later probes run one
WatchdogSec after the previous probe completes. Probes never overlap for an
invocation. Stop cancels both the wait and the active network request.

Status and snapshot expose `health` and `probeFailures` for the same accepted
invocation as their lifecycle fields. Initial health is unknown. A successful
probe reports ready and resets the consecutive failure count; a failure below
the threshold reports degraded while the process stays active. At the threshold,
health becomes unhealthy and the existing watchdog stop/recovery policy applies.
HTTP success requires the configured status and completion of the bounded body
read within the deadline. TCP success establishes only a loopback connection;
it does not prove application readiness or authenticated operation.

Reload retains the running invocation's probe settings. Fresh activation resets
health and its failure count and adopts the accepted replacement policy. Explicit
successful stop clears the health observation; a watchdog failure retains its
unhealthy result until stop or replacement. Late canceled/stale probes cannot
alter a replacement. Authenticated notify readiness reports ready separately.

These liveness settings do not gate dependent startup. Use the separate startup
readiness directives above or Type=notify when dependent activation must wait.

## Unsupported syntax and updates

`Group`, `EnvironmentFile`, `SessionMode`, `SessionPolicy`, and unknown
directives are rejected; `User` and `UserLogon` are accepted only as described under
[accounts](#accounts). Do not copy a Linux systemd unit without checking this reference.

Use `winctl verify` before deployment and `daemon-reload` after changing files.
Warnings about ignored or defaulted settings do not fail verification; read
them when every written setting must take effect. `winctl capabilities`
reports the format versions, directives and features of the installed
manager; see
[build identity and capabilities](RUNTIME-REFERENCE.md#build-identity-and-capabilities).
Reload accepts the whole configuration/graph or retains the previous revision.
It does not restart live processes; restart explicitly to apply changed launch
settings. Removed live units remain available for status/log/stop. Operation IDs
and their retention limits are documented in [operation history](OPERATIONS.md).
