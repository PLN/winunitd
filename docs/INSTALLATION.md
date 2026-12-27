# Installation

This is the product MSI for WinUnit Manager. It is separate from the unsigned
beta package in `packaging/beta`. The product UpgradeCode is
`A512B91F-1883-40FD-8EDB-5B8C5708DEEA`. Installer version `0.7.0` uses
ProductCode `6D235D8F-A75C-4BC7-B920-0F770DA41349` and the release `0.7.0`.
It upgrades the public releases `0.6.5` (ProductCode
`EF15AFE1-7616-45DF-984D-B6BAE47419B0`), `0.6.4` (ProductCode
`6B75F611-40EC-4923-B68C-145BAE627296`), `0.6.3` (ProductCode
`5350D3B8-CE46-4956-BC25-6D000C6E4322`), `0.6.2` (ProductCode
`6FC8D802-30F2-4E47-A7D2-E175BAAAE9E8`), `0.6.1` (ProductCode
`939F44EA-084E-46D9-8DF9-11F6E3B25A9A`), `0.6.0` (ProductCode
`09120BB5-3A58-4A2B-B6E9-09173A441709`), `0.5.1` (ProductCode
`B63628E2-7996-4FB1-801D-F2F2BB5985AB`), `0.5.0` (ProductCode
`CECB8AEC-2F03-4697-8924-3E6BB832A7C1`), `0.4.0` (ProductCode
`2EF31E5B-5159-4629-8D9D-5C9A9298FE0A`) and `0.3.0` (ProductCode
`7ECF027D-4F7D-4876-B050-A31A18CEFA8E`), and the unpublished pilot
installers `0.1.1` (ProductCode `536EFA93-783D-436E-92BF-598D1938BF2C`) and
`0.1.0` (ProductCode `78C43374-5AB7-4E81-B9CF-09E8ACD01133`). Publisher
metadata is PLN.

The package is machine-wide and x64. The destination machine does not need
Go, WiX, .NET, or Python.

## Layout

| Path | Contents |
| --- | --- |
| `%ProgramFiles%\winunitd\bin` | `winunitd.exe`, `winunitd-helper.exe`, `winctl.exe`, `winunit-notify.exe` |
| `%ProgramFiles%\winunitd\doc` | License, notices, this document, the unit reference, and examples |
| `%ProgramData%\winunitd` | `units`, `enabled`, `journal`, `runtime`, `linger`, `daemon`, `users`, `levels` |

Examples are documentation only. The package does not enable them and does
not copy them into `units`. The service creates `users` and `levels` itself: the
units of users' `background` and `session-admin` managers, and the state of each
user's [levels](USER-LEVELS.md). User managers in a session create their directory
under `%LOCALAPPDATA%` themselves. The MSI does not write user profiles.

Program Files grants modify access to SYSTEM and Administrators, and
read/execute to Users. Machine data grants control to SYSTEM and
Administrators only. There are two exceptions below it: a user who is no
administrator controls the own `users\<SID>\background`, and can read the own
state file in `levels`.

## Install, repair, and remove

Download `winunitd-<version>-x64.msi` from the release, or build it with
`packaging/wix/build.ps1` on a packaging host. On the destination:

```text
msiexec /i winunitd-<version>-x64.msi /qn /norestart /L*v install.log
msiexec /fa winunitd-<version>-x64.msi /qn /norestart /L*v repair.log
msiexec /x winunitd-<version>-x64.msi /qn /norestart /L*v uninstall.log
```

The package does not add a custom setup wizard. Quiet install is `/qn`.
Basic Windows Installer UI is `/qb`. Do not force a reboot.

| Exit | Meaning |
| --- | --- |
| 0 | Success |
| 3010 | Success; a reboot is required. The package does not start one |
| 1602 | The operator canceled |
| 1603 | Fatal error, including a downgrade, the beta-package launch condition, or a preflight conflict such as the compatibility floor; the MSI log names the cause |
| 1618 | Another installation is already running; retry later |
| 1638 | Another version of this product is already installed; repair or upgrade it instead of installing beside it |

A newer product package produces the message "A newer package is installed."
The unsigned beta uses a different UpgradeCode. If that beta is present, this
product refuses to install beside it. Remove the beta first. Repair and
uninstall of this product are still allowed.

The PATH feature is installed by default and appends the `bin` directory.
Ownership is the `PathEntry` value under `HKLM\Software\PLN\winunitd`.
Opt out on first install:

```text
msiexec /i winunitd-<version>-x64.msi REMOVE=AddToPath /qn /norestart
```

Uninstall removes that owned PATH entry and leaves unrelated PATH entries.

## Service and events

The package registers the `winunitd` service (display name WinUnit Manager)
as LocalSystem, automatic start, with arguments pointing at
`%ProgramData%\winunitd`. It also registers the Application event source
`winunitd` against the message table in `winunitd.exe`.

The access list of the service is Windows' default for a service, plus the right
to query its status for every account on the machine (`(A;;LC;;;AU)`). A program
needs that to know whether the recorded state of a [level](USER-LEVELS.md#state-files)
still holds. An install, an upgrade and a repair set this list, so changes of your own
to it do not last.

Do not run `winunitd install` or `winunitd uninstall` on a machine that uses
this package. Those verbs are for a manual development service and do not
own PATH or the event source.

MSI recovery restarts the service one second after every failure, including
failures that are not crashes, without a limit: Windows repeats the last of the
three configured actions. The failure count resets after 49710 days.
That is the largest day count the WiX utility extension can store. Manual
`winunitd install` still uses an infinite failure-count reset. The package
sets a 180-second preshutdown value.

A stop that fails ends the service with an error, so the recovery action
applies to it. While Windows shuts down it does not: the manager then reports a
normal exit, because a restart would only delay the shutdown and the next boot
starts the service anyway. The failure is recorded as `daemon.stop-failed`
([daemon log](OPERATIONS.md#durable-daemon-log)).

## Servicing a running manager

Repair, upgrade, and uninstall run an embedded helper before Windows
Installer replaces or removes package files. Removal of an older product
is after `InstallExecute`, so the helper is not placed between
`InstallInitialize` and `RemoveExistingProducts`. The helper is stored
in the package. It is not an installed file, so removing the previous
product cannot delete the copy rollback still needs.

When the service is running, the helper asks the maintenance endpoint to
quiesce and allows 180 seconds. Any result other than `quiesced`, including
a missing endpoint, aborts the transaction before files are replaced. It
then stops the service and waits up to another 180 seconds for SCM to
report stopped and for that process to exit. Microsoft documents about a
30-second wait for `ServiceControl`. This package still authors
`ServiceControl` with `Wait="yes"`, and that action runs only after the
helper has already stopped the service. The 180-second budget is the
contract; the stock wait is a backstop.

After the stop, the helper opens `winunitd.exe`, `winunitd-helper.exe`,
`winctl.exe`, and `winunit-notify.exe` without sharing. If one of those files is still open,
or the service process is still alive, replacement aborts. The MSI log
contains `abort replacement`.

Before that stop, the helper records start type, delayed start, recovery
actions, reset period, non-crash recovery, preshutdown timeout, recovery
command, reboot message, and whether the service was running. The record
is an administrator-only file directly under Program Files, outside the
product directory, and its name includes a transaction id created for that
install. Success deletes the record. On failure, after Windows Installer
restores files and service registration, the helper restores the recorded
configuration and the previous running or stopped state.

Repeating `/i <package.msi>` with the exact installed package is maintenance,
even without `REINSTALL=ALL`. If the service was running before that operation,
the package starts it again before the transaction commits, including when no
component was reinstalled. A service that was stopped stays stopped on that
plain repeat install. Explicit repair (`/f` or `REINSTALL=ALL`) retains MSI's
normal service-start behavior. A failed restart fails the transaction and runs
the existing rollback; success does not restore the old service configuration.

Restarting the manager after a successful upgrade starts enabled units.
Units that were started manually and are not enabled are not restored.
Known limit: operation history does not survive servicing. The restarted
manager has new invocations and an empty operation history, so an operation ID
from before servicing reports not found, never another record. Identities
survive only in the durable records: journal lines and daemon-log records keep
the invocation and operation IDs they were written with.

Every product package of one release has the same installer version and the
same file versions, so Windows Installer cannot order two builds of that
release. `MajorUpgrade` refuses only a lower installer version. Repair and
reinstall follow `REINSTALLMODE`, which defaults to `omus`: `o` replaces a file
only when it is missing or older, so equal-version executables of another build
can stay in place. The qualified reinstall is `REINSTALL=ALL
REINSTALLMODE=amus` with the installed package (`a` replaces every file).
Moving to a different build of the same release by reinstalling another
package, which also needs `v` to re-cache that package, is not yet qualified.
A failed upgrade rolls back to the previous files.

After install, repair, upgrade or rollback, run `winctl capabilities` on the
system endpoint. Require the release `version`, a present `commit` equal to the
build manifest of the package you meant to install, and `modified: false`; hash
the installed files against that manifest to confirm the exact artifact. Add
`--require` for the features that the installed units depend on. A manager
that answers `method-not-found` predates the query and is below any capability
floor. See
[build identity and capabilities](RUNTIME-REFERENCE.md#build-identity-and-capabilities).

On a disposable machine, `WINUNITD_TEST_FAIL=1` fails the transaction after
the replacement service has started. That property is a qualification hook.
It is not part of ordinary install, repair, or removal. `msiexec /f` ignores
command-line properties; set the same name in the environment of the msiexec
process that launches repair, including a silent repair. The client sequence
copies it into the secure property. The elevated sequence leaves that value
in place when it is already set, and otherwise reads it from the launching
msiexec process. Repair can also use `/i` with `REINSTALL=ALL`
and `REINSTALLMODE`, as in the packaging spike. The package disables Restart
Manager so a live payload handle aborts in `service-prepare` instead of being
closed at `InstallValidate`. The verbose MSI log includes that helper's
standard error, including `abort replacement` and the locked file name.

### Upgrading to 0.7.0

The first start of 0.7.0 copies the units of lingering users from their profiles
to `%ProgramData%\winunitd\users`; the originals stay. Read
[the upgrade to 0.7.0](USER-LEVELS.md#the-upgrade-to-070) before you upgrade a machine
where an administrator lingers: their units need one look afterwards, and their
programs without administrator rights can no longer control that manager. The same
document describes [going back to 0.6.5](USER-LEVELS.md#going-back-to-065).

When this upgrade fails and rolls back, 0.6.5 goes on with the units in the
profiles. The helper renames what 0.7.0 had copied to `users.rolled-back-<id>` and
`levels-upgrade.json.rolled-back-<id>`; the next upgrade copies again. You can delete
those.

### Upgrading from 0.6.0 or earlier

The installed manager performs the maintenance shutdown. Through 0.6.0,
it could terminate a running system service without executing its
`ExecStop=` command, report `manager is closing`, and cause an MSI rollback
that restarted the previous manager. Version 0.6.1 runs those helpers during
its own shutdown.

The MSI checks for this condition before requesting maintenance on a
running older product. A `preflight conflict` naming system units leaves
the manager and workloads running. The message identifies units to drain
or definitions to check. The probe uses the current unit files. An edit
on disk without a reload can hide the stop command captured by a running
invocation. Include any such invocation in your drain, and keep supervisors
paused until the upgrade finishes. The probe covers the system manager.
If its ordinary control pipe cannot provide a snapshot, the installer
checks the system unit directory. It can still use the reserved maintenance
pipe when the files show no possible stop helpers. If it reports a conflict,
restore ordinary control so it can confirm which units are active.

For a direct upgrade from an affected manager, drain it first during a
planned outage:

1. Make sure units can stop and start again. A `User=` unit of a domain
   account needs its domain controller for an S4U logon, for the start after
   the upgrade and, up to 0.6.1, for `ExecStop`.
2. Pause external automation that can start or restart these services. Stop
   any timer, path, registry or event-log unit that can trigger them with
   `winctl stop <trigger-unit>`.
   Record which triggers to resume after servicing. Disabling an enabled
   service changes its next boot and does not prevent an explicit start.
3. Stop the active units that have `ExecStop=` with `winctl stop <unit>`,
   dependents before the units they depend on. The manager still runs
   `ExecStop` for an ordinary stop. Include active oneshots that have
   completed their main process. For a per-user workload that relies on its
   stop command, use `winctl --user=<user> stop <unit>` before servicing.
   Confirm that each stop succeeds and that status shows the unit inactive
   with no pending cleanup.
4. Keep the `winunitd` service running. Stopping it would run the affected
   shutdown, and the MSI quiesces the running manager itself.
5. Run the upgrade with a log, for example
   `msiexec /i winunitd-0.7.0-x64.msi /qn /norestart /L*v upgrade.log`.
   Check `winctl capabilities` as above. The new manager starts enabled
   units. Resume the triggers you paused, start any previously running
   manual units, and verify the workloads are healthy.

The drain interrupts workloads. Running `winctl maintenance` also begins
teardown immediately.

## Data kept across repair, upgrade, and remove

Machine units, enable records, journals, timer state, linger records, and
`daemon.log` live under `%ProgramData%\winunitd`, and so do the units of users'
`background` and `session-admin` managers, under `users`. Managers of the level
`session` keep their own trees under `%LOCALAPPDATA%`. None of those files are MSI
file components. Repair and upgrade replace package binaries and metadata
only. They do not overwrite unit files, reset enable records, or recreate
user configuration. The mutable directories are permanent, so uninstall
does not remove them either. There is no purge option.

Uninstall does remove the service registration, the package binaries, the
documentation, the Application event source `winunitd`, and the PATH entry
this package added. Unrelated PATH entries stay.

Reinstalling over the retained tree starts whatever units are already
enabled. Units that were started manually and are not enabled are not
restored. That is the same rule as a successful upgrade.

The package does not rewrite unit files or on-disk state when a format
changes. Readers stay able to load the previous format. An explicit
migration is a separate transaction. Rolling the MSI back does not undo
that migration.

A manual install that uses a base directory other than
`%ProgramData%\winunitd` is not adopted or moved. The migration
command is [tools/migrate](../tools/migrate/README.md). It fail-closes
on that custom `--base-dir` instead of adopting it. R6.5 is that
command plus the disposable VM pilot fixture. R7 is the live Hermes
handoff and soak. This package only detects the conflict and stops.

## Conflicts and unsafe directories

Before the service is stopped, replaced, or started, the elevated helper
rejects the transaction when any of the following is true:

| Condition | Result |
| --- | --- |
| A `winunitd` service already exists and this product is not installed | Conflict. The package does not take ownership of a manual registration, even when the paths match |
| The service image is not `%ProgramFiles%\winunitd\bin\winunitd.exe` | Conflict. An unmanaged binary path is left unchanged |
| The service account is not LocalSystem | Conflict. An unrelated service of the same name is left unchanged |
| `--base-dir` is not `%ProgramData%\winunitd` | Conflict. A custom base directory is not adopted or relocated |
| A registered scheduled-task definition, or a 64-bit machine `Run` or `RunOnce` value, names `winunitd.exe` | Conflict on install, repair, and upgrade. Uninstall still removes this package. Wrapper, script, and per-user launchers are left to the explicit migration step |
| `%ProgramData%\winunitd` or `units`, `enabled`, `journal`, `runtime`, `linger`, `daemon`, `users`, or `levels` is a reparse point, is not owned by SYSTEM or Administrators, or grants write access to another principal | Conflict. The helper does not follow the link and does not try to repair the target ACL |
| A [compatibility floor](#compatibility-floor) is set and this package's build is below it, or the floor record cannot be trusted | Conflict on install, repair, and upgrade, with `preflight conflict: compatibility floor:` and the reason. Uninstall still proceeds |

The launcher check looks for an explicit `winunitd.exe` reference. It
reads the text of every registered task definition, whatever its
principal, trigger, or enabled state. The definition can be UTF-8 or
UTF-16; Task Scheduler writes UTF-16LE with a byte order mark. It also
reads the 64-bit machine `Run` and `RunOnce` values. It does not open
scripts or follow wrappers, so a task that runs `wscript.exe`,
`powershell.exe`, or `cmd.exe` with a script is not reported unless its
task definition itself contains an explicit `winunitd.exe` reference. The check
is not per-user launcher discovery. Before an MSI handoff, the explicit
migration step must inventory per-user and indirect launchers, stop or
disable them, and confirm that their manager processes have exited. A
task definition that cannot be read or decoded stops the transaction
with `could not inspect machine launchers`.

The MSI log contains `preflight conflict:` and the reason. Fix the
condition, or use the explicit migration path, and run the install again.
Repair does not reapply ACLs on the mutable directories, so a safe
existing ACL is left as it is. New directories inherit the data-root ACL,
which grants control to SYSTEM and Administrators only.

The package checks these directories before it changes anything, so one
created by another account after that check and before the package
secures the data root would keep its own owner and ACL. The system manager
therefore checks `units`, `enabled`, `journal`, `runtime`, `linger`, `daemon`,
`users` and `levels` again each time it starts, with the same rules, on an open handle
that does not follow a link. An unsafe directory holds admission with
`unsafe data directory:` and the reason, like an unusable
[compatibility floor](#compatibility-floor), and the manager does not
repair it. If `journal` or `runtime` is a file rather than a directory,
the manager does not start at all.

## Compatibility floor

A compatibility floor is the minimum build that may admit hosted work on the
machine. A consumer sets it when it admits workloads that need a release or
a feature, so that repair, upgrade, rollback, or recovery cannot bring back a
build those workloads cannot use. It is not raised automatically by an
upgrade; rolling back to an earlier package that still meets the floor stays
possible.

The floor is the file `%ProgramData%\winunitd\daemon\compat-floor.json`. It
survives repair, upgrade, and uninstall with the rest of the data tree. Set
and inspect it with the installed daemon binary, as an administrator:

```text
winunitd floor set --min-version 0.2.0 --require-clean
winunitd floor show
winunitd floor check
winunitd floor clear
```

| Field | Requirement |
| --- | --- |
| `minVersion` | The release is not lower, by semantic-version precedence (`0.1.0-alpha` is lower than `0.1.0`) |
| `requireFeatures` | The build's system endpoint lists every named capability feature |
| `requireCleanBuild` | The build has a known source revision from an unmodified tree; unknown state does not count as clean |

The record is one JSON object with `schema` 1 and these fields. Each key
appears at most once, spelled exactly; no key may be null (omit an optional
field instead); nothing may follow the object. A record that breaks any of
this, names an unknown field, or sets no requirement is unusable, never a
weaker floor.

The floor states compatibility; it does not identify a build. Two clean
builds of different source revisions with the same release and features meet
the same floor, and the floor does not order them. Exact artifact identity is
a separate check: the installed files' hashes and the running daemon's
reported revision against the package manifest.

### Protection

Before it reads, writes, or removes the record, and before it treats a
missing record as "no floor", WinUnit opens and checks each directory on the
path on its open handle and keeps them open for the operation:

| Level | Requirement |
| --- | --- |
| `%ProgramData%` | Not a reparse point; owned by SYSTEM, Administrators, or TrustedInstaller; no other principal may delete, rename, or re-permission its entries. Creating new entries, which ProgramData allows its users, is accepted |
| `%ProgramData%\winunitd` and `daemon` | When present: not reparse points; owned by SYSTEM, Administrators, or TrustedInstaller; no other principal may write, delete, or re-permission them or anything in them, including through inherit-only grants |
| `compat-floor.json` | A regular file, not a reparse point, with the same owner and write rule |
| `compat-floor.lock` | The lock that serializes floor changes, with the same rules as the record. It is created with the first change and never removed |

These are the rules as the system manager and the package helper apply
them; both run as SYSTEM. A check run by another account, such as
`winunitd floor show` or `floor check` from an administrator's console,
also trusts that account itself as an owner or writer, so it can accept a
directory or record that the system manager rejects. After changing the
floor or these permissions, the running manager's `AdmissionHold` in
`winctl status` is authoritative, not a check run from a console.

A missing `winunitd` or `daemon` directory under a safe `%ProgramData%` is a
first install: there is no floor, and `floor set` refuses until the product
is installed. Anything else that fails these checks makes the record
unusable: the manager holds admission and the package refuses to install,
repair, or upgrade. The manager does not repair the permissions first. The
directories above `%ProgramData%` are not checked here.

### Enforcement

`set` refuses a floor that this binary does not meet. `check` exits 0 when
the binary meets the floor or none is set, and 1 when it is below the floor
or the record is unusable. Usage errors exit 2.

The floor is enforced in two places. Before it stops the running manager,
the package helper refuses to install, repair, or upgrade to a build below
the floor (exit 1603, `preflight conflict: compatibility floor:`), so the
installed manager and its workloads are left as they were. When the system
manager starts, including after a failed upgrade rolls back, after a reboot,
and after SCM restarts it, it compares its own build with the floor before it
starts anything. A build below the floor, or an unusable floor record, holds
admission for the life of that process: the control and maintenance
endpoints stay available, but no unit starts (boot, explicit, timer, watch,
or recovery) and the broker launches no user manager, lingering or
interactive, so none of their units start. `winctl status` shows
`AdmissionHold` (`admissionHold` in status and snapshot JSON) and the daemon
log records `daemon.admission-held`. The Windows Application log has no event
for the hold yet. Only a manager restart after restoring a compatible build,
or after changing the floor, reopens admission.

The floor governs the SCM-managed system manager and the user managers it
brokers. A user manager started directly with `winunitd --user-manager` is
outside its scope, as is any other process that runs WinUnit binaries.

A running manager keeps the admission decision it made at start-up, so a
floor change does not reach it. Raising the floor therefore needs the system
manager stopped. To raise it before admitting a workload that depends on it:

1. Run `winctl maintenance --timeout 180s` to quiesce system and user work.
2. Stop the `winunitd` service and wait until its process has exited.
3. Run `winunitd floor set ...`. A floor that raises any requirement is
   written only when the service is stopped with no process, nothing serves
   the system control or maintenance endpoint, and no other `winunitd.exe`
   process runs. That includes a user manager started directly with
   `winunitd --user-manager`: the floor does not govern it, but while it
   runs a raise is refused. Stop it yourself; `floor set` stops nothing. The
   check is repeated after the write; if a manager started meanwhile, the
   command exits 1 and that manager must be restarted.
4. Start the service. `winunitd floor check` must exit 0 and `winctl status`
   must show no `AdmissionHold`: the manager that loaded is compatible. The
   status is authoritative; `floor check` evaluates the binary it runs from
   with the trust of the account that runs it.
5. Admit the workload.

Lowering the floor (a floor that requires nothing the current one did not)
and `clear` do not need the manager stopped. They apply at the next manager
start; a held manager stays held until it restarts.

`set` and `clear` are serialized across processes. Each holds the floor's
lock from reading the current record, through deciding whether the new floor
raises it and the stop checks of a raise, until it has written or removed the
record. Another `set` or `clear` waits up to 30 seconds and then exits 1
without changing anything. `show`, `check`, the package helper and a starting
manager read the record without waiting; it is replaced in one step, so they
see either the old or the new record.

A build's features are those its system endpoint reports to `winctl
capabilities`. `floor set` refuses a name this build does not list. A
build older than the first release with the floor cannot enforce it. The
package already refuses to install a lower version while the product is
installed; uninstalling and then installing such a build, or replacing files
by hand, is outside supported servicing.
This behavior has not yet been qualified on Windows.

## Servicing without a hosted controller

Servicing needs only local administrator rights and assets kept on the
machine or a protected share: the current and previous product MSIs with
their package manifests, outside the product directories. A hosted
controller is not involved.

1. Record `winctl status`, `winctl snapshot` (JSON), and
   `winunitd floor show`.
2. Run the repair, upgrade, or rollback package with `/qn /norestart
   /L*v <log>`. The package quiesces and stops the manager before it changes
   files and never forces a reboot.
3. Check the exit code. 3010 means success with a reboot still required;
   schedule it. For 1603, find the cause in the log. A failed upgrade rolls
   back to the previous package, service configuration, and running state.
4. Confirm that the service runs, that `winctl status` shows no
   `AdmissionHold`, that `winunitd floor check` exits 0, and that the
   installed files' hashes match the package manifest.
5. Confirm the units you depend on.

| Operation | Command |
| --- | --- |
| Repair the installed package | `msiexec /fa <package.msi> /qn /norestart /L*v <log>`, or `msiexec /i <package.msi> REINSTALL=ALL REINSTALLMODE=amus /qn /norestart /L*v <log>` to rewrite every file regardless of version |
| Upgrade to a published release | `msiexec /i <newer package.msi> /qn /norestart /L*v <log>` |
| Replace with an unpublished build of the same release | `msiexec /i <other package.msi> REINSTALL=ALL REINSTALLMODE=vamus /qn /norestart /L*v <log>`: recaches that package and rewrites every file. Not qualified; development and test only |

Every published package has its own higher three-field installer version,
so Windows Installer orders published releases. Two builds that share an
installer version cannot be ordered by it: the default reinstall mode can
keep files of the same version. Use `REINSTALLMODE=vamus` to recache the
package and force the replacement (its `a` rewrites every file regardless of
version), and only a check of the installed hashes and the running daemon's
revision afterward shows that it did. Packages built from a modified tree are marked
`admissible: false` in their package manifest and are for development only.

Global maintenance stops all system and user work and closes admission until
the manager restarts. The restarted manager starts enabled units. The
managers of lingering users and of users who are logged on start again with
their enabled user units; other users' managers start at their next logon.
Units that were started manually and are not enabled are not restored; start
them again if they are still needed. Journal and daemon-log records keep the
invocation and operation IDs they were written with, but the operation
history of the previous manager process is gone: `winctl operation` reports
its operation IDs as not found. A held manager starts nothing until admission
reopens.

## Moving from the unsigned beta

The product MSI refuses to install while the unsigned 0.2.x beta is
installed. To move a machine from the beta:

1. Back up `%ProgramData%\winunitd`.
2. Stop the service and wait for it to reach Stopped.
3. Uninstall the beta. It leaves its configuration and logs in place.
4. Install the product MSI, then check `winctl status`.

On October 14, 2026 this was tested from 0.2.1-beta on a disposable guest.
The beta's unit files, enablement and journal stayed in place; the product
loaded them, started the enabled example worker, and `winctl logs` showed the
beta's lines followed by the new ones. The product's commands are under
`%ProgramFiles%\winunitd\bin`, not directly under `%ProgramFiles%\winunitd`
as in the beta.

## Not in this package

The migration command for a pilot that runs winunitd from a scheduled task
is [tools/migrate](../tools/migrate/README.md). R6.5 is that command plus
the disposable VM pilot fixture. R7, the live pilot handoff and soak, is
recorded in [R7 evidence](R7-EVIDENCE.md). For 0.1-alpha, R6.1
and R6.4 are checked. The SYSTEM subset is `9961798-r64-accept` in
[R6 evidence](R6-EVIDENCE.md#acceptance), including `preflight-reparse`
and `preflight-unmanaged-service`. `gui-install`, `offline-install`,
`non-admin`, and `beta-conflict` passed under `7d21de2-r64-finish` on
an unclaimed Eval guest. deferred-media (Windows 11 Enterprise,
Windows 11 Enterprise LTSC non-Eval, Server 2022/2025, and Server
Core) and deferred-older-msi (`downgrade`, `n1-upgrade`, and
`rollback-upgrade`) were not run. Native R6.5 fixture evidence
`4223ac9-r65-migrate` is verified on tip
`f4e6c477ada211cf5df736a16ea7685a612412a4`. `-execute-msi` stays
unqualified. For 0.1-alpha only, overall R6 is checked under the
#251 deferral policy. The documented
limitations are deferred-media and deferred-older-msi. R4 was accepted on
October 14, 2026 with Microsoft Entra (cloud) accounts excluded from supported
claims. This alpha check does not itself authorize the R7 handoff.
Servicing evidence for the quiesce and rollback transaction is in
[R6 evidence](R6-EVIDENCE.md#maintenance-and-rollback).
