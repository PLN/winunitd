# Levels of a user's units

From 0.7.0 a user can have up to three managers, one per level. A level says with
which rights and where the units run. Each level has its own units, enablement, logs
and timer state. The levels run beside each other and know nothing of each other's
units.

| Level | Rights | Where | Runs while |
| --- | --- | --- | --- |
| `background` | All the account has, for an administrator the full rights | Session 0, without a desktop | Always, also with nobody signed in |
| `session` | Those of the user's own programs; limited for an administrator under UAC | The user's session | The user is signed in |
| `session-admin` | Full administrator rights, without a UAC prompt | The user's session, with its desktop | The user is signed in |

A level that is not allowed or not there is refused with the reason. winunitd never
uses another level instead.

`session` has limited rights only where Windows limits the session. With UAC off, and
for the built-in Administrator, the session itself has full rights, and so has the
level. `session-admin` exists only for administrators.

## Allow a level

Only an administrator can allow a level, each in its own place:

| Level | Allowed by |
| --- | --- |
| `background` | `winctl enable-linger <user>` |
| `session` | `user-admission.json` ([user admission](USER-ADMISSION.md)) |
| `session-admin` | `user-levels.json` |

Enabling linger starts `background` at once and at every boot, beside a `session`
manager that already runs. `winctl disable-linger <user>` stops only `background`.

`C:\ProgramData\winunitd\user-levels.json` names each account by its SID. This allows
`session-admin` for one account:

```json
{
  "users": {
    "S-1-5-21-1-2-3-1001": ["session-admin"]
  }
}
```

This prints the SID of the local account `alice`:

```powershell
([Security.Principal.NTAccount]'alice').Translate([Security.Principal.SecurityIdentifier]).Value
```

- Write the file from an elevated terminal. SYSTEM or Administrators must own it, and
  nobody else may be able to change it.
- Save it as UTF-8 without a byte order mark. `Set-Content -Encoding UTF8` in Windows
  PowerShell 5.1 adds one; `-Encoding Ascii` is fine for this content.
- winunitd reads it again every ten seconds. Removing an account stops its
  `session-admin` manager in order, as does removing the file.
- An unusable file allows nothing new: a running service keeps the last good content,
  and a service that starts allows `session-admin` to nobody. `winctl status` shows the
  reason as `UserLevelsError`.

Allow `session-admin` with care. Its units run with full rights, without a prompt, on
the same desktop as the user's other programs.

## Use a level

```powershell
winctl levels                      # your own levels
winctl levels EXAMPLE\alice        # those of another user, from an elevated terminal
winctl --user --level=session status
winctl --user=EXAMPLE\alice --level=background start worker.service
```

`winctl levels` shows the state of all three, and for a level that does not run the
reason and the next try:

```text
LEVEL          STATE          DETAIL
background     running        pid 5092; s4u logon; full rights; instance 5f0c...
session        not-signed-in  no-session: the account is not signed in
session-admin  not-allowed    no-grant: this account may not have this level
```

The states are `running`, `starting`, `stopping`, `waiting`, `not-signed-in`,
`not-allowed` and `unavailable`. The last means that this account cannot have the level
on this machine; winunitd looks again at the next sign-in and when `user-levels.json`
changes.

Who may control a manager depends on its rights:

| Manager | Who may control it |
| --- | --- |
| `session` | The user, administrators and SYSTEM |
| `background` of a user who is no administrator | The same |
| `background` of an administrator, and every `session-admin` | SYSTEM and programs that run as administrator |

So an administrator needs an elevated terminal for the own `background` manager.

### Where the units are

| Level | Unit directory | Who can write there |
| --- | --- | --- |
| `session` | `%LOCALAPPDATA%\winunitd\units`, or `%LOCALAPPDATA%\winunitd-session\units` for a user who lingered [at the upgrade](#the-upgrade-to-070) | The user |
| `background` | `C:\ProgramData\winunitd\users\<SID>\background\units` | SYSTEM and administrators; also the user, when that is no administrator |
| `session-admin` | `C:\ProgramData\winunitd\users\<SID>\session-admin\units` | SYSTEM and administrators |

`winctl --user --level=<level> status` shows it as `UnitDirectory`. Use that rather than
composing the path. winunitd creates the directories in `C:\ProgramData` with the
right permissions at the first start of the level.

To add a unit, write the file inside that directory under another name, such as
`worker.service.tmp`, rename it and run `daemon-reload`. Do not move a file in from
elsewhere: it keeps the permissions of the place it came from.

Units do not move with a level. Linger enabled after the upgrade starts with an empty
`background` directory, whatever the user has in the profile.

### Without `--level`

`winctl --user` without `--level`, and `DialUser` in the Go client, use the pipe name
from before 0.7.0. It reaches `background` when the user lingers and `session`
otherwise, and never `session-admin`. A running manager keeps that name: when linger is
enabled for a signed-in user, the name goes on reaching `session` until that manager
ends. Let scripts and programs name the level before you allow a user a second one.

## What differs between the levels

| | `background` | `session` | `session-admin` |
| --- | --- | --- | --- |
| Windows sign-in | One of its own, without a password (S4U) | That of the session | That of the session, with full rights |
| DPAPI, Credential Manager, network shares by UNC path | Do not depend on them | Yes | Yes |
| The user's mapped drive letters | No | Yes | No; use UNC paths |
| Lock, disconnect, reconnect | No effect | No effect | No effect |
| Sign-out | No effect, except as described below | Windows ends the programs; `ExecStop=` does not run | As `session` |

**A domain account without its domain.** An S4U logon of a domain account needs a
domain controller. When none answers and the user is signed in, `background` uses a copy
of that sign-in, with full rights, and still runs in session 0. `winctl levels` then
shows `logon of session <N>`. When the user signs out, that manager is stopped in the
[normal way](OPERATIONS.md#how-a-user-manager-stops), with `ExecStop=`, and S4U is tried
again. With nobody signed in, the level waits for a domain controller.

After a cold start without a domain controller, Windows may not know the names of domain
accounts until they have signed in. Give `winctl` the SID instead; it works either way.

## Go programs

The [`client`](../client/doc.go) package dials a level by name:

```go
c, err := client.DialUserLevel(ctx, sid, client.LevelBackground)
var state *client.LevelError
switch {
case err == nil:
	defer c.Close()
case errors.Is(err, client.ErrLevelNotRunning) && errors.As(err, &state):
	log.Printf("%s: %s, next try %s", state.Code, state.Reason, state.RetryAt)
default:
	return err
}
```

`DialCurrentUserLevel` does the same for the calling user, and `UserLevels` returns the
state of all three levels. The pipe is
`\\.\pipe\winunitd\user\<SID>\<level>\control`. Before it sends a request the client
checks that the account itself serves that pipe, with full rights where the level has
them.

| Error | Meaning |
| --- | --- |
| `ErrCallerNotAllowed` | The caller may not use this manager, or not read this account's state |
| `ErrLevelsUnsupported` | The installed winunitd is older than 0.7.0 |
| `ErrLevelNotAllowed` | Nothing allows the account this level |
| `ErrNotSignedIn` | The level is there only while the user is signed in |
| `ErrNoSuchLevel` | The account cannot have this level on this machine |
| `ErrLevelNotRunning` | The manager is starting, stopping or waiting; `Code`, `Reason` and `RetryAt` say more |
| `ErrAvailabilityUnknown` | It cannot be told, for example because the service does not run; try again |

An invalid SID or level matches `os.ErrInvalid`.

`Code` is stable and is one of `no-grant`, `no-session`, `no-unit-files`,
`no-full-rights`, `logon-failed`, `launch-failed`, `store-refused`, `capacity`,
`crashed`, `cleanup-pending` and `service-starting`. The last also covers a service that
is stopping. `Reason` is for people and can change.

A program that starts a job and follows it later should keep:

1. The level it asked for, and name it in every later call.
2. The `instanceId` from the manager's status. Only compare it with another one; its
   form can change. The job has ended when its unit says so, or when the level shows
   another instance or none. An unanswered pipe, a refusal or `ErrAvailabilityUnknown`
   does not mean that.
3. The unit directory from the status, read again when the instance changes.

The service and each user manager it starts list the feature `user-levels` in their
[capabilities](RUNTIME-REFERENCE.md#build-identity-and-capabilities). The status of such
a user manager adds `level`, `instanceId`, `managerLogon`, `managerLogonSession` and
`fullRights`.

### State files

The service writes what it knows to `C:\ProgramData\winunitd\levels`. `winctl levels` and
the client read it there:

- `<SID>.json`: the state of the three levels of one account. The account and
  administrators can read it.
- `service.json`: the version, process ID and start time of the service that wrote the
  files, and `sessionAdmission`, the [mode](USER-ADMISSION.md) `explicit` or `unit-files`.
  Every account on the machine can read it, signed in or not.

The files count only while the service with that process ID runs. The client asks Windows
for that, and the installer therefore lets every account on the machine query the
status of the winunitd service. Use the client or `winctl levels` rather than reading the
files yourself, and do not change them.

After it starts, the service needs about ten seconds to look at every session. Until then
the levels it does not know yet are `waiting` with the code `service-starting`. In the
mode `unit-files` it writes `service.json` only after that, so callers get
`ErrAvailabilityUnknown` first.

The service starts a user manager only when it can write the state file of that account.
If it cannot, `winctl status` shows the reason.

System status has the same content in `userLevels`. `userInstances` and `userRecovery`
still have at most one entry per account, for the manager that the pipe name without a
level reaches.

## The upgrade to 0.7.0

**Users who are admitted and do not linger** notice nothing. Their manager is the
`session` level, with the same directory.

**Users who linger** get their present units as the `background` level:

- At the first start of 0.7.0 the unit files, their enablement and the state of timers
  are copied from `%LOCALAPPDATA%\winunitd` to
  `C:\ProgramData\winunitd\users\<SID>\background`. This happens once.
- The originals stay in the profile. winunitd does not read them again, so a change
  there has no effect any more. Remove them when you no longer want to go back.
- Older logs also stay there, in `%LOCALAPPDATA%\winunitd\journal`.
- If the user is admitted as well, the `session` level starts empty, in
  `%LOCALAPPDATA%\winunitd-session`. So no unit runs twice.
- `background` waits, with the reason in `winctl levels`, when the units cannot be copied.

`C:\ProgramData\winunitd\levels-upgrade.json` names the users who lingered at that moment
and when their units were copied. Leave it as it is. While the service cannot make or read
it, `background` managers do not start, and `enable-linger` and `disable-linger` are
refused with the reason. A damaged list also keeps `session` managers from starting.

**Check the copied units of administrators once.** Until 0.6.5 every program of the user
could change the unit files in the profile, and the copy takes them as they are. Read
the files in `users\<SID>\background\units`, the enabled ones first, and remove what you
do not know. [SECURITY.md](../SECURITY.md#fixed-in-070) says why.

**Change what still uses the old way.** A program or script without administrator rights
can no longer control the manager of a lingering administrator; `winctl --user` in a
normal terminal is refused. One that writes units to the profile must use the
`UnitDirectory` of the level.

If the upgrade fails and 0.6.5 comes back, it goes on with the units in the profile. The
copy is renamed to `users.rolled-back-<id>`, and the next upgrade copies again.

## Going back to 0.6.5

The installer refuses an older version, so this is an uninstall and an install. The
data stays. Admitted users go on as before. For a lingering user 0.6.5 uses the units in
the profile, as they were at the upgrade. `session-admin` units do not run, nor those in
`winunitd-session`. The [weakness](../SECURITY.md#fixed-in-070) that 0.7.0 closed is open
again.

1. Uninstall 0.7.0.
2. If units of a lingering user have changed since the upgrade, copy the directories
   `units`, `enabled` and `runtime\timers` from
   `C:\ProgramData\winunitd\users\<SID>\background` over those in the user's
   `%LOCALAPPDATA%\winunitd`. Copy, do not move, and delete there what you removed since.
3. Install 0.6.5.

Before you upgrade again, rename or delete `C:\ProgramData\winunitd\levels-upgrade.json`
and each `users\<SID>\background`, after the uninstall of 0.6.5 or while the service is
stopped. Otherwise 0.7.0 uses the old copy and not what changed under 0.6.5.

## Limits

- Keep only unit files in the directories under `C:\ProgramData\winunitd\users`. The
  directories above a standard user's store are closed to that user, so a program that
  runs from inside it can fail: Node.js scripts do, and PowerShell starts in `C:\`
  instead of the store.
- winunitd protects its pipes and its directories in `C:\ProgramData`. It does not protect
  what a unit starts. If a unit with full rights runs a script from the profile, or a
  program that reads its settings there, a program without those rights can steer it.
  Keep such files where only administrators can write.
- A program of the user can take the pipe name of a level while no manager runs. The level
  then cannot start and says so. Clients refuse the false manager, so nothing is gained
  but the outage.
- The `background` manager of an account with extra rights that is no administrator, such
  as a Backup Operator, is not protected from that account's other programs.
- When a user becomes an administrator, the existing `background` units stay and run with
  the new rights. From the next start of that manager only administrators can change them.
- Every account can ask Windows whether the winunitd service runs, and its process ID.
- An idle manager takes about 50 to 60 MB of memory. Only allowed levels run.
