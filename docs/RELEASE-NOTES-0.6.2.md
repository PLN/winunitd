# winunitd 0.6.2

This patch fixes a Windows restart or shutdown that the service held up for
three minutes. For Windows 11 Enterprise and Enterprise LTSC x64; no Go or
.NET runtime is needed on the destination.

The MSI is not code-signed yet, so Windows SmartScreen may warn when you open
it. Check the download against this release's `SHA256SUMS` and build provenance:

```powershell
Get-FileHash .\winunitd-0.6.2-x64.msi -Algorithm SHA256
gh attestation verify .\winunitd-0.6.2-x64.msi --repo PLN/winunitd `
  --signer-workflow PLN/winunitd/.github/workflows/release.yml `
  --source-ref refs/tags/v0.6.2
```

## Install or upgrade

From an elevated terminal:

```powershell
msiexec /i .\winunitd-0.6.2-x64.msi /qb
```

Over 0.6.1, 0.6.0, 0.5.1, 0.5.0, 0.4.0 or 0.3.0 this upgrades in place: the
service stops, the new version starts, and units, enablement, logs and linger
grants carry over. From 0.6.0 or earlier, drain units that need `ExecStop=`
first as the
[installation guide](https://github.com/PLN/winunitd/blob/v0.6.2/docs/INSTALLATION.md#upgrading-from-060-or-earlier)
describes. From 0.6.1 no drain is needed.

## Fixes since 0.6.1

- **Windows restarts no longer wait for a stuck stop command.** With several
  `User=` units of one account, a Windows restart could leave the service
  stopping until its own 180-second limit. It then reported an error (Service
  Control Manager events 7024 and 7031) and was started again in the middle of
  the shutdown. The `ExecStop` command of such a unit opened a logon of its
  own, which Windows may never complete while it shuts down. That unit's stop
  command did not run and the unit was terminated instead.
- **`ExecStop` uses the logon its unit already has.** It joins the running
  invocation's account session, so it needs no domain controller. A completed
  `RemainAfterExit=yes` oneshot has no session left and still logs on again.
- **A stop that fails says why.** `daemon.stop-failed` in the daemon log and
  the new Application event 1005 name each failed unit, or the phase that did
  not finish, with the error.
- **No recovery restart during a Windows shutdown.** The service reports a
  normal exit then, also after a failed stop. A failed ordinary stop still
  counts as a failure and triggers the configured recovery.

The binaries are built with Go 1.27.5, which fixes security issues in
`net/http` and `encoding/json`.

## Limits

- A unit that is still starting when Windows shuts down can wait in the same
  Windows call until the limit. Event 1005 then names the phase
  ([#53](https://github.com/PLN/winunitd/issues/53)).
- The upgrade itself is stopped by the installed version. The fix applies from
  the first Windows restart after it.
- Otherwise support and limitations remain as documented for
  [0.6.1](https://github.com/PLN/winunitd/blob/v0.6.2/docs/RELEASE-NOTES-0.6.1.md#limits)
  and [0.6.0](https://github.com/PLN/winunitd/blob/v0.6.2/docs/RELEASE-NOTES-0.6.0.md#limits).
  Signing remains deferred.

## Qualification

The wait was reproduced with 0.6.1 on real Windows restarts in a lab machine
with six units of one account. Goroutine stacks taken during the restart show
where it stopped. The fixed build passed four such restarts. In a further one
with the shared logon switched off the launch hung again, and the service
ended five seconds later and named the unit. The native account and session
tests passed as LocalSystem.
