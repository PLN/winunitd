# Security policy

## Reporting a vulnerability

Report vulnerabilities privately through GitHub's
[private vulnerability reporting](https://github.com/PLN/winunitd/security/advisories/new)
(the Security tab, "Report a vulnerability"). Do not open a public issue for
them.

Include the version (`winctl --version`), the Windows edition and build, the
steps to reproduce, and what an attacker gains. Leave out machine names, user
names and other private details unless they matter for the report.

This is a small project without a bounty. The maintainer aims to acknowledge a
report within a week. Fixes ship in the next release, and the advisory is
published with it.

## Supported versions

Only the newest release receives fixes. The unsigned 0.2.x beta in
`packaging/beta` is a separate, superseded package; move to the product MSI.

## Security model

winunitd runs as a LocalSystem service. These boundaries matter for reports:

- Administrators are trusted. They control the system units, the machine data
  under `%ProgramData%\winunitd` and the admission policy. System units run
  with SYSTEM privileges, by design.
- A standard user controls only their own user units, through user managers
  that run with that user's token. An administrator allows each
  [level](docs/USER-LEVELS.md) explicitly unless the machine opts into
  [file-based delegation](docs/USER-ADMISSION.md#file-based-delegation).
- The control pipes check the caller's identity: one user cannot control
  another user's manager or the system manager.
- An administrator's programs without administrator rights cannot use a manager
  that has them. Such a manager, the level `background` or `session-admin` of an
  administrator, accepts only SYSTEM and programs that run as administrator, and
  its units are in a directory that only those can change. What a unit starts or
  reads elsewhere is up to its author ([limits](docs/USER-LEVELS.md#limits)).

The shared Windows Application event log contains manager lifecycle and
start-limit metadata, including unit names and restart timing. Users who can
read that channel may see this metadata for other managers. These events do
not include workload output, command lines or environment variables; the
metadata is an exception to log isolation.

A way for a standard user to cross one of these boundaries, run code as SYSTEM
or another user, or read another user's units, logs or data is in scope. So is a
way for a program without administrator rights to get them through winunitd.
Behaviour that needs administrator rights to begin with is not. The
[R4 evidence](docs/R4-EVIDENCE.md) records how the boundaries were tested.

## Fixed in 0.7.0

**A lingering administrator's programs could get that account's full rights.** This
affects 0.6.5 and every earlier version with linger, on machines where
`winctl enable-linger` was used for a member of Administrators.

The manager of such a user runs with the full rights of the account, also with
nobody signed in. Up to 0.6.5 it accepted every program of that account, and its
unit files are in the profile. So a program without administrator rights could write
a unit, start it and have it run with full rights, without a UAC prompt. Other
accounts could not. A lingering standard user is not affected. An account with other
extra rights, such as a Backup Operator, is, and 0.7.0 does not change that
([limits](docs/USER-LEVELS.md#limits)).

0.7.0 closes this: that manager accepts only SYSTEM and programs that run as
administrator, and its units are in a directory under `C:\ProgramData\winunitd` that
only those can change.

What to do:

1. Upgrade to 0.7.0.
2. Look at the units of each lingering administrator once. The upgrade copies what is
   in the profile's unit directory at that moment, also a unit that some program put
   there. The copies are in `C:\ProgramData\winunitd\users\<SID>\background\units`.
   Remove what you do not know, and check the scripts and programs that the others
   start.

If you cannot upgrade yet, run `winctl disable-linger <user>` for the administrators
who linger. Their units then run only while they are signed in and
[admitted](docs/USER-ADMISSION.md), with the rights of that session.
