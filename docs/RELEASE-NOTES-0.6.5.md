# winunitd 0.6.5

This patch makes timers and scheduled tasks dependable, and stops the managers of
users in an orderly way. For Windows 11 Enterprise and Enterprise LTSC x64; no Go
or .NET runtime is needed on the destination.

The MSI is not code-signed yet, so Windows SmartScreen may warn when you open
it. Check the download against this release's `SHA256SUMS` and build provenance:

```powershell
Get-FileHash .\winunitd-0.6.5-x64.msi -Algorithm SHA256
gh attestation verify .\winunitd-0.6.5-x64.msi --repo PLN/winunitd `
  --signer-workflow PLN/winunitd/.github/workflows/release.yml `
  --source-ref refs/tags/v0.6.5
```

## Install or upgrade

From an elevated terminal:

```powershell
msiexec /i .\winunitd-0.6.5-x64.msi /qb
```

Over 0.6.4, 0.6.3, 0.6.2, 0.6.1, 0.6.0, 0.5.1, 0.5.0, 0.4.0 or 0.3.0 this
upgrades in place: the service stops, the new version starts, and units,
enablement, logs and linger grants carry over. From 0.6.0 or earlier, drain units
that need `ExecStop=` first as the
[installation guide](https://github.com/PLN/winunitd/blob/v0.6.5/docs/INSTALLATION.md#upgrading-from-060-or-earlier)
describes. From 0.6.1 or later no drain is needed.

## Users' own units

- **`ExecStop=` of user units runs** when the service stops, for `winctl maintenance`
  and for `disable-linger`, and for lingering users also at a Windows shutdown. A user
  manager is now asked to stop and gets 30 seconds for it. Before, it was ended at
  once, and the last log lines could be missing.
- **A manager that is starting is left alone.** A repeated sign-in event, the check
  every ten seconds or a policy change for another user could end it.
- **Lingering users start side by side.** One logon that hangs, for example without a
  domain controller, no longer holds up the others.
- **A manager that has ended shows as `waiting`** in `winctl status`, with its error.
- **A user logon that Windows never finishes** no longer holds a shutdown for the
  whole 175 seconds, but for five at most
  ([#66](https://github.com/PLN/winunitd/issues/66)).

## Timers

- **`OnBootSec=` runs once per Windows boot.** Restarting winunitd or the timer ran it
  again.
- **`OnUnitActiveSec=` also counts from a start before the timer was started.** Such a
  timer had no next time.
- **A new `Persistent=yes` timer catches up its first time** if the machine was off.
- **Setting the clock back** by up to a day does not run a calendar time twice.
- **A failed activation is visible** in `winctl status`, `winctl list-timers` and the
  log of the timer, with its time and reason.
- **`winctl verify` reports a timer whose unit does not exist.**

## Scheduled tasks

- **A short task runs once.** If it ended before winunitd saw it running, its start
  failed after 30 seconds and `Restart=` could run it again. Now the start succeeds,
  and the result is in the unit's log.
- **A task whose program is missing fails at once**, with the text of Windows, and is
  not repeated.
- **One waiting task no longer holds up the others**, or the status of all of them.

## Shutdown

- A `BindsTo=` stop that waits for a stuck start gives up together with that start
  ([#64](https://github.com/PLN/winunitd/issues/64)).
- A service or task is no longer started at the very moment of a shutdown, after which
  it could outlive winunitd ([#65](https://github.com/PLN/winunitd/issues/65)).

## What you may notice

- A stop of the service, maintenance and `winctl disable-linger` can take up to 40
  seconds if a user's unit takes that long to stop. They used to end it by force.
- `daemon.stop-failed` and event 1005 also name a user manager that had to be
  terminated. The stop itself still counts as successful.
- A timer that runs its unit once after a restart of winunitd, by way of
  `OnBootSec=`, does so only after a restart of Windows. `OnStartupSec=` counts from the
  start of winunitd.
- A start of a scheduled task succeeds when the task has run, whatever its result was.

The [operations guide](https://github.com/PLN/winunitd/blob/v0.6.5/docs/OPERATIONS.md#how-a-user-manager-stops)
and the [runtime reference](https://github.com/PLN/winunitd/blob/v0.6.5/docs/RUNTIME-REFERENCE.md#proxy-unit-types)
describe the details. No unit file has to change.

## Limits

- The upgrade itself is stopped by the installed version. Coming from 0.6.4 or
  earlier, user managers are still ended by force that one time.
- At a sign-out Windows ends the programs of the session itself, before their
  `ExecStop=` can run. That includes the sign-out at a Windows shutdown. Units of a
  lingering user that run without a session are not affected.
- After a failed run, a timer with only `OnUnitActiveSec=` has no next time until its
  unit has started again.
- A `Type=scm` or `Type=scheduled-task` unit that hangs while it starts can still
  hold a shutdown until the limit, because Windows runs its process.
- Otherwise support and limitations remain as documented for
  [0.6.4](https://github.com/PLN/winunitd/blob/v0.6.5/docs/RELEASE-NOTES-0.6.4.md#limits).
  Signing remains deferred.

## Qualification

On a Windows 11 lab machine, eight active units and the unit of a lingering user
came through the upgrade from 0.6.4, a repeat install, a restart with bad unit
files and a cold boot, and each `ExecStop=` ran once every time. An upgrade that
failed at its very end put 0.6.4 back with all units running, and 0.6.0 as well.
With real sign-ins, users' managers stopped in order for a service stop,
maintenance and `disable-linger`, a sign-out left no process behind, and a boot
timer ran once per Windows boot.
