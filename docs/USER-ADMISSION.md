# Interactive user admission policy

This policy allows the [level](USER-LEVELS.md) `session`: a manager in the user's
session, with the rights of that session. The levels `background` (linger) and
`session-admin` (`user-levels.json`) are allowed separately, and nothing here grants
them. "Manager" below means the `session` manager unless it says otherwise.

Status: admission, reconciliation and bounded recovery are implemented, with selected genuine SYSTEM/interactive and headless-user qualification. The [R4 evidence ledger](R4-EVIDENCE.md) records delivered behavior and the remaining session/security matrix. Dedicated admission administration commands and installer controls remain pending. Interactive user managers default to administrator-enabled admission.

Interactive admission is machine-configurable. The default is conservative: an administrator explicitly enables individual users. An optional machine-wide rule delegates interactive admission to the presence of user unit files. Installing winunitd does not enable that delegation automatically.

| Mode | Admission without an explicit per-user override |
| --- | --- |
| `explicit` (default) | No admission; an administrator must enable the user. |
| `unit-files` (optional) | Admit an interactive user when their own unit directory contains a qualifying unit file. |

An administrator controls the mode and per-SID overrides in protected machine configuration. Each SID may be enabled, disabled, or inherit the mode. Explicit disable takes precedence over file-based admission; explicit enable admits a user even when their unit directory is empty. Missing configuration defaults to `explicit` with no enabled users. Invalid policy must be diagnosed and must never widen admission.

## Configuration

The system daemon reads `<base-dir>\user-admission.json` (normally `C:\ProgramData\winunitd\user-admission.json`). Example using a documentation-only SID:

```json
{
  "mode": "explicit",
  "users": {
    "S-1-5-21-1-2-3-1001": "enabled"
  }
}
```

Use actual target account SIDs when administering a machine. Set `mode` to `unit-files` for delegation; omit an override or use `inherit` to apply the mode. Set a user's override to `disabled` to block delegated admission. Neither setting enables workload units.

On Windows the policy must be owned by SYSTEM or Administrators, with no write, delete, ownership, or DACL-change grant to another principal. Read-only access for ordinary users is permitted. Unsafe or unsupported permissions are rejected. Edit or atomically replace the file from an administrator-controlled workflow; dedicated administration commands and installer controls remain pending.

Reads are limited to 64 KiB. Unknown fields/modes/overrides, duplicate keys, invalid SIDs, and trailing JSON are rejected. Startup errors leave the default empty policy. A malformed or inaccessible replacement is diagnosed and retains the last accepted policy; removing the policy file restores the empty default. The daemon checks policy and existing sessions every ten seconds, with reconciliation serialized to prevent overlapping polling loops. Revocation publishes the new policy before bounded cleanup, and cleanup failure is retried on later reconciliation.

## File-based delegation

- Check the target user's actual unit directory for this level, resolved through their profile and known-folder facilities: `%LOCALAPPDATA%\winunitd\units`, or `%LOCALAPPDATA%\winunitd-session\units` for a user who [lingered at the upgrade to 0.7.0](USER-LEVELS.md#the-upgrade-to-070). Do not derive it from the broker's environment or search other users' directories.
- A qualifying entry is a regular file with a recognized unit filename in that directory. Empty directories, unrelated files, built-in targets, and enablement links alone do not qualify. Do not follow untrusted reparse points to grant admission outside the intended directory.
- Presence admits the user manager; it does not enable or start every discovered unit. Existing unit enablement, dependency, and configuration-validation rules still govern workloads.
- A recognized file with invalid contents may admit the manager so it can report diagnostics. The privileged broker does not parse or execute user commands to decide admission; configuration validation runs in the user manager.
- Probe the directory under the target user's access rights with bounded I/O and admission workers. Access or probe failures do not grant admission and must be visible in diagnostics.
- Reconcile at logon, service startup, policy reload, and through ten-second checks for users already logged on. Adding the first unit file does not require another logon. Slow native calls may delay a reconciliation pass.
- Removing the last file prevents new file-based admission and recovery. It does not abruptly discard or kill an existing invocation: configuration removal follows the normal retained-runtime and explicit-stop rules. An administrator's explicit disable remains the way to revoke admission and request cleanup immediately.

This rule intentionally allows an otherwise unlisted user to opt in by creating their own unit file. That delegation exists only after an administrator selects `unit-files` mode.

## Lifecycle and linger

Persist identity by SID, not account name or session ID. Keep one `session` manager per admitted SID across multiple sessions. Recheck policy and operation generation after asynchronous probes/token lookup and before launch or recovery, including late successful launches.

Once the daemon accepts the changed policy, explicitly disabling admission prevents further interactive launches/recovery and stops the user's `session` manager. File edits take effect on the next successful policy check. Failed cleanup remains visible and retryable; revocation never discards ownership. A mode change must reconcile existing users through the same lifecycle machinery.

Headless linger remains a separate explicit administrator-controlled grant. Neither a user unit file nor interactive enablement grants boot-time S4U logon. Changing interactive policy does not touch an existing linger grant or its `background` manager; `winctl levels` shows each level with its state.

Do not silently preserve all-user alpha behavior by populating an allowlist or selecting delegation during migration. The operator must explicitly choose the intended accounts or opt into the file-based rule before updating a deployment that needs interactive user managers. Existing deployments are not changed merely by updating this repository.

## Admission capacity

The broker retains managers for at most 128 users, at whatever levels, including
failed launches and uncertain cleanup. New users are rejected as busy at capacity; successful
cleanup releases the slot. Existing users can still be stopped and reconciled.
Interactive mappings, pending requests and retained session observations are
each capped at 4096. Failed token/profile lookups consume observation capacity
even when no SID can be admitted; logoff or an authoritative enumeration that
removes the session releases it.
The native WTS enumerator also rejects snapshots above 4096 entries. Oversized
snapshots are errors and preserve previous ownership; they are never truncated
and interpreted as logoffs.

Four native admission workers are shared by logon and linger requests. Session
reconciliation, policy refresh and linger scanning each have one reserved owned
slot. The reconciliation and linger slots are held only while they look; the starts
that follow use the four workers, one beside the other, and a start that hangs
holds up neither the other users nor the next pass. Cleanup has four workers of its
own and one queue entry per manager. A stop that takes too long stays owned, once per
manager: at most 384, three levels for each of 128 users. These fixed
limits are implementation bounds; configurable quotas remain future work.

## User-manager recovery

Failures before identity admission appear in the system snapshot's
`userHost.sessionFailures`, independently of per-SID manager recovery. They
identify token/profile lookup, invalid identity or delegated admission probing
without granting ownership. [Snapshot limits and clearing rules](OPERATIONS.md#immutable-decision-snapshots)
describe the bounded details and how recovery removes obsolete errors.

Launch failures and rapid manager exits use exponential delays per user and level of 1, 2,
4, 8, 16, 32 and at most 60 seconds. A minute of confirmed runtime resets the
delay: the time from launch to the start of the last user-host liveness check,
including session and linger reconciliation, that saw the same manager process
running. Time after an exit, including the wait for recovery, does not count,
so a manager that exits at once stays at the 60-second cap. Status queries do
not count as liveness checks and cannot reset the delay.
Reconciliation checks due recovery on its ten-second cadence; the delay
is an earliest retry time, not a promise of an exact launch time. Known waiting
sessions avoid another token acquisition before that time. Linger token failures
also retain a delayed record, and periodic reconciliation retries enabled linger
records after processing interactive sessions.

Recovery records share the limit of 128 users. Logoff and explicit revocation for the
levels in the session, disable-linger for `background`, and shutdown cancel their
applicable recovery. Failed or pending native cleanup must still complete before
replacement. Each admitted retry obtains a fresh token. Status exposes bounded
per-SID `userRecovery` entries with starting/waiting/cleanup state, the last error
and the earliest retry time when waiting; `userLevels` has the same for every level.
No separate per-user timer goroutine is
created. Selected native headless profile/crash qualification is recorded in the
[R4 ledger](R4-EVIDENCE.md#current-implementation-and-remaining-identity-matrix);
the broader identity/session matrix remains open.

## Implementation evidence and limits

The interactive user-manager launcher uses `CreateProcessAsUser` with handle
inheritance disabled and no parent standard-handle list. Windows supplies the
child's default streams for the windowless launch. Suspended creation and job
assignment still precede execution; failed cleanup retains ownership.
Cross-session children explicitly leave the SYSTEM broker's root job and join
their dedicated kill-on-close job atomically during creation. Windows jobs cannot
contain processes from multiple sessions. The broker owns the dedicated job's
noninherited handle; its death closes that ownership even during launch. Ordinary
unit and user-manager jobs do not permit breakaway. Same-session launches retain
the outer-job assignment. Native isolated tests cover placement, broker-crash
cleanup and rejection of workload breakaway; actual session qualification remains
separate. This uses the Windows 10 / Server 2016
[job-list creation attribute](https://learn.microsoft.com/en-us/windows/win32/api/processthreadsapi/nf-processthreadsapi-updateprocthreadattribute).
The default environment comes from `CreateEnvironmentBlock` for the target token
with broker inheritance disabled. AppData paths are resolved through the target
token's known-folder APIs, including when the child applies its user environment.
Native regressions check Win32/Go stream writes, absence of broker-only environment
variables, default startup handles, known-folder values, and fail-closed lookup.
The default path verifies token identity and requires a nonempty user-profile
environment before creation; it does not fall back to the broker's environment.
The API constraints are documented by Microsoft for
[CreateProcessAsUser](https://learn.microsoft.com/en-us/windows/win32/api/processthreadsapi/nf-processthreadsapi-createprocessasuserw)
and [CreateEnvironmentBlock](https://learn.microsoft.com/en-us/windows/win32/api/userenv/nf-userenv-createenvironmentblock).

For interactive sessions, Windows owns the logon's profile lifetime. The broker
requires the user's hive to exist and retains an ordinary registry handle until
process-tree cleanup; Windows also closes this handle on broker death. It does
not add a `LoadUserProfile` reference: disposable guest testing found that such a
reference survived broker death and prevented profile release after logoff,
although ordinary shutdown released it correctly. Missing or not-yet-loaded
interactive profiles fail closed and can be retried by session reconciliation.
The `8a61393` replacement passed the same disposable SYSTEM/user launch and crash
sequence, with profile release and no manager resurrection at final logoff.

The headless local-account S4U path now uses
`CreateProcessWithTokenW(LOGON_WITH_PROFILE)` with the target profile environment
and an exclusive private desktop helper. Windows owns the profile through child
lifetime, including abrupt broker death; the manual `LoadUserProfile` reference
has been removed. Suspended creation inherits the verified broker job and joins
the dedicated child job before resume. Helper and failed-launch cleanup remain
owned until released. See the [headless profile implementation](R2-EVIDENCE.md#september-12-windows-owned-headless-profiles).

The [concurrent local-user qualification](R4-EVIDENCE.md#concurrent-local-headless-users)
also covers an existing and a first-created profile, actual cross-user/system
pipe denial, target environment/HKCU and independent manager crash/revocation
without disrupting the peer. All temporary filesystem grants were restored.

Production [broker-crash recovery and final profile release](R3-EVIDENCE.md#managed-bound-dependent-cleanup)
and [repeated S4U user-manager recovery](R2-EVIDENCE.md#system-user-host-snapshot-qualification)
have passed. R4.5 was closed for local accounts by the
[headless linger and credential limits](R4-EVIDENCE.md#headless-linger-and-credential-limits)
run. Domain accounts and roaming profiles
passed the [domain run](R4-EVIDENCE.md#domain-accounts-and-roaming-profiles);
Microsoft Entra (cloud) accounts and folder redirection were not tested and are
outside these qualification claims.

Event-log triggers also depend on Windows channel read permission; accepting an
Application-channel unit does not grant access to that channel. The
[constrained qualification](TEST-HARDENING.md#constrained-windows-acceptance)
records explicit headless-account access. Its fixtures also publish probe events
and therefore need a separate write grant; ordinary subscriptions need read access.

Admission snapshots are copied and revisioned. Delayed file probes and token lookups recheck their session request and policy revision. A start that was accepted goes on as long as its level is still allowed and the sign-in it uses, if any, lasts: a repeated event, the periodic pass or a policy change for somebody else does not end it. The end of that sign-in does, also when the user has another session; the next check then starts the manager there. So does a removed or changed grant, or a denying policy, also when the same grant comes back meanwhile. Each level has its own grant: revoking one neither stops nor keeps the manager of another.

Session reconciliation applies successful enumerations as authoritative snapshots:
missing sessions invalidate pending token requests and release interactive ownership.
Remaining sessions are queried before idle-manager cleanup, preserving a manager
when another session for the same SID replaces the old one. Failed enumeration
preserves current ownership. Snapshots overlapping newer logon/logoff, policy,
shutdown or reconciliation decisions are discarded; later passes retry.
Exited interactive managers obtain fresh tokens before recovery, and failed idle
cleanup remains tracked for retry. Linger grants are not affected, nor are `background`
managers, except one that [borrowed the sign-in](USER-LEVELS.md#what-differs-between-the-levels)
of a session that ended.
Recovery uses the bounded workers and backoff described above. Selected native
crash/logoff observations are recorded in the R4 ledger; the complete concurrent
user/session transition matrix remains open.

The Windows probe duplicates the supplied token, impersonates it on a dedicated OS thread, resolves LocalAppData through the Windows known-folder API, and pins directory ancestors against replacement while rejecting reparse points. Four probe workers and a five-second caller deadline bound stalled probes; each pending worker retains its token, handles, and slot until cleanup succeeds. Enumeration is capped at 4,096 entries. Delegation currently rejects UNC and reparse-point paths; redirected-profile support still needs R4 qualification. No user file contents are parsed by the broker.

Portable tests cover default/explicit admission, override precedence, immutable snapshots, stale probes, revocation, file-removal ownership, and separate linger grants. Windows tests cover policy ACLs, missing/empty/unrelated directories, invalid unit contents, junction rejection, impersonation identity, and timed-out workers retaining duplicated tokens and capacity. Junction tests run without a symbolic-link-privilege skip. These tests do not substitute for a real SYSTEM-to-standard-user session run or complete profile/environment qualification.

## Qualification

Prove the default admits no unlisted users; explicitly enabled `alice` starts; unlisted `bob` does not; and explicit disable wins over file presence. In delegated mode, test first-file creation during a session, empty/unrelated directories, invalid unit contents, file removal while a workload lives, inaccessible directories, reparse points, and probe timeout.

Under both modes, cover enabling an already logged-on user, disable or policy change during launch, stale probes, SID/session reuse, multiple sessions, manager crash recovery, logoff, cross-user control rejection, and separate headless linger grants. Skipped SYSTEM/session tests do not count as qualification.
