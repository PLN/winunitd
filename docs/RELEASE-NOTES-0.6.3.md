# winunitd 0.6.3

This patch fixes units that stayed down or lost their process after a failed
start, and lets a Windows restart with one bad unit file start all other units.
For Windows 11 Enterprise and Enterprise LTSC x64; no Go or .NET runtime is
needed on the destination.

The MSI is not code-signed yet, so Windows SmartScreen may warn when you open
it. Check the download against this release's `SHA256SUMS` and build provenance:

```powershell
Get-FileHash .\winunitd-0.6.3-x64.msi -Algorithm SHA256
gh attestation verify .\winunitd-0.6.3-x64.msi --repo PLN/winunitd `
  --signer-workflow PLN/winunitd/.github/workflows/release.yml `
  --source-ref refs/tags/v0.6.3
```

## Install or upgrade

From an elevated terminal:

```powershell
msiexec /i .\winunitd-0.6.3-x64.msi /qb
```

Over 0.6.2, 0.6.1, 0.6.0, 0.5.1, 0.5.0, 0.4.0 or 0.3.0 this upgrades in place:
the service stops, the new version starts, and units, enablement, logs and
linger grants carry over. From 0.6.0 or earlier, drain units that need
`ExecStop=` first as the
[installation guide](https://github.com/PLN/winunitd/blob/v0.6.3/docs/INSTALLATION.md#upgrading-from-060-or-earlier)
describes. From 0.6.1 or 0.6.2 no drain is needed.

## Fixes since 0.6.2

- **A failed start is retried.** With `Restart=always` or `on-failure`, an
  automatic restart that could not launch, for instance because the program file
  was being replaced, left the unit waiting for good. A failed start now counts
  as a failed exit, also the first one and also for a oneshot
  ([#42](https://github.com/PLN/winunitd/issues/42)). `winctl start` still
  returns the error of its own attempt.
- **A unit that was just started keeps its process.** When several failed units
  were started together, the start of one could end the new process of another,
  which then still showed `active`.
- **`winctl start` during a restart delay** starts the unit at once and leaves
  the right state. Before, the next stop then skipped `ExecStop`.
- **One bad unit file no longer keeps everything down.** After a Windows
  restart, files that do not parse and units ordered in a circle are left out and
  the rest starts. `winctl status` shows `State: degraded` and the reasons, which
  are also in the daemon log and in the Application log as event 1006.
- **A stop with contradicting orders runs `ExecStop`.** After a reload that
  reversed `After=` between two running units, a shutdown or
  `winctl maintenance` ran no `ExecStop` at all. Now only the waits that
  contradict each other are left out, with a warning.
- **The reason stays visible.** Status keeps it while a unit waits for its next
  try ([#45](https://github.com/PLN/winunitd/issues/45)) and at the start limit.
  The exit code comes before a problem with `ExecStop`.
- **Three rare races in the Windows layer.** One could kill a unit's processes
  when Windows was short of resources, one could hang the stop of a unit with
  `MemoryMax=` or `ProcessLimit=`, and one could miss a sign-in or sign-out.

## What you may notice

- With `StartLimitBurst=0`, a unit whose program path is wrong tries again every
  `RestartSec` without end. Before, it did not try again.
- A start in progress shows `activating/start`; before, it could show `failed` or
  `inactive`.
- An SCM or scheduled-task proxy that waits for its next try shows `activating`,
  not the state of its target.
- The error at the start limit is now `start-limit: <reason>`, for example
  `start-limit: exit status 3`.
- A rejected `winctl daemon-reload` says that the previous configuration is kept,
  and status shows why until a reload succeeds.

The [unit reference](https://github.com/PLN/winunitd/blob/v0.6.3/docs/UNIT-REFERENCE.md#failed-starts)
and the [operations guide](https://github.com/PLN/winunitd/blob/v0.6.3/docs/OPERATIONS.md#configuration-problems)
describe the details.

## Limits

- After you repair a unit file, reload and start the unit yourself; it does not
  start on its own.
- A unit that did not start because something it `Requires` failed is not
  retried.
- An automatic restart that is refused because the previous process could not be
  confirmed gone is not retried either
  ([#46](https://github.com/PLN/winunitd/issues/46)).
- A unit that is still starting when Windows shuts down can make the service wait
  until its limit ([#53](https://github.com/PLN/winunitd/issues/53)).
- The upgrade itself is stopped by the installed version.
- Otherwise support and limitations remain as documented for
  [0.6.2](https://github.com/PLN/winunitd/blob/v0.6.3/docs/RELEASE-NOTES-0.6.2.md#limits).
  Signing remains deferred.

## Qualification

With real processes, none of 72 units lost its process after failed starts;
0.6.2 lost 25 of 126. On a lab machine with real Windows sessions, at the console
and over Remote Desktop, every sign-in and sign-out was noticed within about two
seconds. Lock, unlock, disconnect and reconnect changed nothing, and a sign-out
touched no unit of another user.
