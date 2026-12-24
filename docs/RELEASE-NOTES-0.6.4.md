# winunitd 0.6.4

This patch makes logs complete, keeps the history of each unit, and removes the
remaining long waits when Windows shuts down. For Windows 11 Enterprise and
Enterprise LTSC x64; no Go or .NET runtime is needed on the destination.

The MSI is not code-signed yet, so Windows SmartScreen may warn when you open
it. Check the download against this release's `SHA256SUMS` and build provenance:

```powershell
Get-FileHash .\winunitd-0.6.4-x64.msi -Algorithm SHA256
gh attestation verify .\winunitd-0.6.4-x64.msi --repo PLN/winunitd `
  --signer-workflow PLN/winunitd/.github/workflows/release.yml `
  --source-ref refs/tags/v0.6.4
```

## Install or upgrade

From an elevated terminal:

```powershell
msiexec /i .\winunitd-0.6.4-x64.msi /qb
```

Over 0.6.3, 0.6.2, 0.6.1, 0.6.0, 0.5.1, 0.5.0, 0.4.0 or 0.3.0 this upgrades in
place: the service stops, the new version starts, and units, enablement, logs
and linger grants carry over. From 0.6.0 or earlier, drain units that need
`ExecStop=` first as the
[installation guide](https://github.com/PLN/winunitd/blob/v0.6.4/docs/INSTALLATION.md#upgrading-from-060-or-earlier)
describes. From 0.6.1 or later no drain is needed.

## New since 0.6.3

- **A unit's log tells what happened to it.** Each start, exit, restart, failed
  start and stop gets a line of its own, with the exit code and the reason.
- **Status shows the last exit.** `winctl status UNIT` also shows when the unit
  started, how often it was restarted, and lost log lines. `winctl status` shows
  the time and reason of each event, and users whose manager could not start.
- **A crash of winunitd itself leaves a trace** in `daemon\crash.txt`. The next
  start keeps it as `daemon\crash.prev.txt` and reports it in the daemon log and
  the Application log.
- **Less memory for `User=` units.** Their two helper processes are now the small
  `winunitd-helper.exe`: about 12 MB of private memory each instead of 45 MB.

## Fixes since 0.6.3

- **The last output of a unit is kept.** A stop could cut off the last lines
  without counting them as lost.
- **`winctl logs` misses no lines** while a log is rotated, and `--follow` with
  `--since` goes on after a silence. Lines no longer repeat when they were
  written slightly out of order.
- **A start stuck inside Windows no longer holds a shutdown** for the whole 175
  seconds, but for five at most
  ([#53](https://github.com/PLN/winunitd/issues/53)).
- **A refused restart is made up for.** If an `ExecStop` helper outlives its
  limit, the unit restarts as soon as the helper is gone
  ([#46](https://github.com/PLN/winunitd/issues/46)).
- **`winctl stop` and `restart` report dependents** that failed to stop. Before,
  they reported success.
- **Reasons are complete.** The daemon log keeps the whole text of an error, up to
  1024 bytes; it left out long ones.
- **`winctl --user=NAME`** also works for another administrator than the user.

## What you may notice

- `winctl stop` and `winctl restart` exit 1 if only a dependent failed to stop.
- A stop takes up to two seconds longer if a process outside the unit still holds
  its output.
- `winctl logs` shows lines of the stream `daemon` between the unit's own output,
  and targets have a log too.
- After a kill or a power loss, event 1005 reports that the previous run did not
  close.
- After a power loss, `winctl logs --follow` can repeat up to a minute of lines.
- A unit ended by a resource limit shows its exit code too:
  `resource-limit; exit status 1`. The code can be the one winunitd ended it with.
- While another program blocks the rotation of a full `daemon.log`, new records
  are refused and counted. Before, the file kept growing.

The [operations guide](https://github.com/PLN/winunitd/blob/v0.6.4/docs/OPERATIONS.md#durable-daemon-log)
and the [runtime reference](https://github.com/PLN/winunitd/blob/v0.6.4/docs/RUNTIME-REFERENCE.md#journal-and-logs)
describe the details.

## Limits

- A `Type=scm` or `Type=scheduled-task` unit that hangs while it starts can still
  hold a shutdown until the limit, because Windows runs its process.
- So can a `BindsTo=` stop that was already waiting for a stuck start
  ([#64](https://github.com/PLN/winunitd/issues/64)).
- A service or task started at the very moment of a shutdown can outlive it
  ([#65](https://github.com/PLN/winunitd/issues/65)).
- The upgrade itself is stopped by the installed version.
- Otherwise support and limitations remain as documented for
  [0.6.3](https://github.com/PLN/winunitd/blob/v0.6.4/docs/RELEASE-NOTES-0.6.3.md#limits).
  Signing remains deferred.

## Qualification

On a Windows 11 lab machine, eight active units came through the upgrade from
0.6.3, a repeat install, a restart with bad unit files and a cold boot, and each
`ExecStop=` ran once every time. An upgrade that failed at its very end put 0.6.3
back with all units running, and 0.6.0 as well. Five stops kept all of the 5000
lines written last. After a kill, winunitd was back with all units in about a
second.
