# winunitd 0.7.0

This release lets a user's units run at one of three levels, and closes a weakness
with lingering administrators. For Windows 11 Enterprise and Enterprise LTSC x64; no
Go or .NET runtime is needed on the destination.

**Upgrade if an administrator lingers on a machine.** Up to 0.6.5 a program without
administrator rights could get that account's full rights. See
[below](#security-lingering-administrators).

The MSI is not code-signed yet, so Windows SmartScreen may warn when you open
it. Check the download against this release's `SHA256SUMS` and build provenance:

```powershell
Get-FileHash .\winunitd-0.7.0-x64.msi -Algorithm SHA256
gh attestation verify .\winunitd-0.7.0-x64.msi --repo PLN/winunitd `
  --signer-workflow PLN/winunitd/.github/workflows/release.yml `
  --source-ref refs/tags/v0.7.0
```

## Install or upgrade

From an elevated terminal:

```powershell
msiexec /i .\winunitd-0.7.0-x64.msi /qb
```

Over 0.6.5, 0.6.4, 0.6.3, 0.6.2, 0.6.1, 0.6.0, 0.5.1, 0.5.0, 0.4.0 or 0.3.0 this
upgrades in place: the service stops, the new version starts, and units,
enablement, logs and linger grants carry over. The units of lingering users are
[copied once](#what-the-upgrade-does-with-users-units). From 0.6.0 or earlier, drain
units that need `ExecStop=` first as the
[installation guide](https://github.com/PLN/winunitd/blob/v0.7.0/docs/INSTALLATION.md#upgrading-from-060-or-earlier)
describes. From 0.6.1 or later no drain is needed.

## Security: lingering administrators

The manager of a lingering administrator (`winctl enable-linger`) runs with the full
rights of the account. Up to 0.6.5 it accepted every program of that account, and read
its units from the profile. So a program without administrator rights could write a
unit, start it, and have it run with full rights without a UAC prompt. Programs of
other accounts could not. A lingering standard user is not affected; for accounts with
other extra rights see the [limits](#limits).

0.7.0 closes this. That manager accepts only SYSTEM and programs that run as
administrator, and its units are in a directory that only those can change.

What to do:

1. Upgrade.
2. Look at the units of each lingering administrator once, in
   `C:\ProgramData\winunitd\users\<SID>\background\units`. The upgrade copies whatever is
   in the profile's unit directory at that moment, also a unit that some program put
   there. Remove what you do not know, and check the scripts and programs that the
   others start.

## Three levels

| Level | Rights | Runs | Allowed by |
| --- | --- | --- | --- |
| `background` | All the account has | Outside any session, also with nobody signed in | `winctl enable-linger` |
| `session` | Those of the session | In the user's session | `user-admission.json` |
| `session-admin` | Full administrator rights | In the user's session, with its desktop | `user-levels.json`, new |

- **Each level is a manager of its own**, with its own units, enablement, logs and
  timers. They run beside each other.
- **`winctl levels`** shows the state of a user's three levels and why one does not run.
  `winctl --user --level=session status` talks to one of them.
- **`session-admin` is new.** It runs units with full rights on the user's desktop,
  without a prompt. Nobody has it until an administrator allows it.
- **A domain account without its domain controller** can have its `background` units
  while it is signed in: the manager then runs on that sign-in. At the sign-out it is
  stopped in the normal way and the other logon is tried again.
- **The Go client** has `DialUserLevel`, `DialCurrentUserLevel` and `UserLevels`, with a
  distinct error for each reason why a level is not there.

[Levels of a user's units](https://github.com/PLN/winunitd/blob/v0.7.0/docs/USER-LEVELS.md)
describes them, with an example of `user-levels.json`.

## What the upgrade does with users' units

- **Users who are admitted and do not linger** keep their manager, now the level
  `session`, and its directory. Nothing changes for them.
- **Users who linger** get their units, enablement and timer state copied once from
  `%LOCALAPPDATA%\winunitd` to `C:\ProgramData\winunitd\users\<SID>\background`. The
  originals stay in the profile but are not used any more. Their older logs stay there
  too, in `%LOCALAPPDATA%\winunitd\journal`.
- **Users who do both** have their present units in `background`. Their `session` level
  starts empty, in `%LOCALAPPDATA%\winunitd-session`.
- If the upgrade fails and rolls back, the previous version goes on with the units in
  the profile.

## What you may notice

- `winctl --user` in a normal terminal is refused for a lingering administrator. Use an
  elevated one.
- A program that writes units for a lingering user must use the `UnitDirectory` from the
  manager's status, not a path in the profile.
- Linger and a sign-in no longer replace each other's manager. Enabling linger for a
  signed-in user starts a second manager beside the first, without the units of the
  first, and `disable-linger` stops only that one.
- `winctl --user` without `--level` reaches `background` for a lingering user and `session`
  for others. Let scripts name the level before a user gets a second one.
- The installer sets the access list of the winunitd service: Windows' default, plus the
  right for every account to ask whether the service runs.

No unit file has to change.

## Limits

- winunitd protects its own files and pipes, not what a unit starts. A unit with full
  rights that runs a script from the profile can still be steered by the user's other
  programs. Keep such scripts where only administrators can write.
- The `background` manager of an account with extra rights that is no administrator, such
  as a Backup Operator, is not protected from the account's other programs. That is as
  in 0.6.5.
- With UAC off, and for the built-in Administrator, the level `session` has full rights,
  because the session has them.
- `session` and `session-admin` end with the sign-out, before `ExecStop=` can run.
- The installer refuses to go back to 0.6.5. By hand it is possible, see
  [going back](https://github.com/PLN/winunitd/blob/v0.7.0/docs/USER-LEVELS.md#going-back-to-065);
  the weakness above is then open again.
- Otherwise support and limitations remain as documented for
  [0.6.5](https://github.com/PLN/winunitd/blob/v0.7.0/docs/RELEASE-NOTES-0.6.5.md#limits).
  Signing remains deferred.

## Qualification

On Windows 11 lab machines, with builds of this version made before the release:

- **Upgrade.** Lingering administrators and standard users, a signed-in user and a user
  who is both came through the upgrade from 0.6.5 with their units and timers, and through
  a restart of Windows. No boot timer ran twice, and no file in a profile was changed.
- **Security.** On 0.6.5 a program without administrator rights started a unit with full
  rights. On 0.7.0 the same program is refused at the pipes and at the unit directory.
- **Levels.** All three levels of one account ran side by side. Lock, disconnect and
  reconnect touched none of them; a sign-out ended `session` and `session-admin` only. A
  `session-admin` unit opened a window on the desktop.
- **Domain account.** Without a domain controller `background` started within two seconds
  of a cached sign-in, stopped with its `ExecStop=` at the sign-out, and went back to its own
  logon once the controller answered and the user had signed out.
- **Installer.** Repair, repeat install, an upgrade that failed at its very end, and the
  way back to 0.6.5 and up again all kept the units.

Not tested: two sessions of one account at the same time on Windows Server.
