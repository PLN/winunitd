# MSI installer plan

Status: product installer contract for source release 0.7.0; signing remains deferred. Status refreshed October 19, 2026. The [beta delivery gates](BETA-RELEASE.md) and [beta qualification](BETA-QUALIFICATION.md) record what is already delivered; this document retains the additional R6 requirements. Beta installation does not establish production servicing or pilot migration qualification.

The product package source is [packaging/wix](../packaging/wix). It is a different product from the unsigned beta in [packaging/beta](../packaging/beta): separate UpgradeCode, binaries under `winunitd\bin`, an owned PATH component, and MSI event-source registration. The product detects the beta UpgradeCode and refuses to install beside it. It does not call `winunitd install` or `uninstall`. Operator steps are in [INSTALLATION.md](INSTALLATION.md). Quiet install, repair, and uninstall passed as SYSTEM on one guest (`9961798-r64-accept`). For 0.1-alpha, R6.1 is checked: those rows are recorded, and `gui-install` passed on an interactive Eval desktop under `7d21de2-r64-finish`. Claimed Windows 11 Enterprise and Windows 11 Enterprise LTSC GUI stays deferred-media. The authored service recovery reset is 49710 days because the WiX utility extension cannot express the infinite reset used by manual registration. The product package now authors the R6.2 quiesce and 180-second stop before file replacement, and restores captured service configuration on rollback. Native SYSTEM evidence for that transaction is recorded as `b915fbd-r62-servicing` (raw logs private). R6.3 keeps mutable machine and user data outside file components and rejects conflicting registrations, custom base directories, and unsafe directories before service start. Native SYSTEM `preflight-reparse` and `preflight-unmanaged-service` on one guest are recorded as `9961798-r64-accept`. The repeatable acceptance harness is `tests/installer`. For 0.1-alpha, R6.1 and R6.4 are checked from the runnable set in [R6 evidence](R6-EVIDENCE.md#7d21de2-r64-finish). deferred-media and deferred-older-msi were not run. The R6.5 command and VM fixture are in `tools/migrate`. Native fixture evidence `4223ac9-r65-migrate` is verified on tip `f4e6c477ada211cf5df736a16ea7685a612412a4`, so R6.5 is checked. `-execute-msi` stays unqualified. For 0.1-alpha only, overall R6 is checked under the #251 deferral policy. The documented limitations are deferred-media and deferred-older-msi. R4 was accepted on October 14, 2026 with Microsoft Entra (cloud) accounts excluded from supported claims. This alpha check does not itself authorize the R7 handoff. R7, the live Hermes handoff and soak, is recorded in [R7 evidence](R7-EVIDENCE.md). Later product packages include 0.1.1, 0.3.0, 0.4.0, 0.5.0, 0.5.1, 0.6.0, 0.6.1, 0.6.2 and 0.6.3; the current source package is 0.6.4. The earlier release notes record their installed checks; those runs do not silently close every deferred R6 matrix row. Use the previous public product MSI for an N-1 upgrade check with this UpgradeCode.

Aligned September 5, 2026 with [ROADMAP.md](../ROADMAP.md), [Design v2](../DESIGN.md), and [R0–R8 milestones](MILESTONES.md). This document owns packaging details; the roadmap owns sequencing and release gates. The former M0–M5 sequence is mapped below for historical references.

## Delivery decision

Build a **machine-wide, x64 MSI** that installs the four binaries and one LocalSystem Windows service. The system service launches managers in users' own security contexts. Task Scheduler is a migration source, not a dependency of the installed product.

Use the maintained WiX Toolset with a pinned SDK/tool version and extensions. First milestone selects and records the exact supported release and its build dependencies. WiX documents an Open Source Maintenance Fee for revenue-generating use of its releases; record the applicable terms before adopting the build tooling. No tool subscription or signing service is purchased as part of this plan. See [WiX lifecycle and terms](https://docs.firegiant.com/wix/).

Initial qualification targets: Windows 11 Enterprise and Enterprise LTSC x64, and Windows Server 2022/2025 x64, including Server Core. The maintainer selected Enterprise/LTSC for the first desktop release; Pro is outside this initial qualification matrix. These are proposed test targets, not a claim of existing qualification. Add ARM64 only with its own native package and test coverage. No x86 or dual per-user/per-machine MSI in the first release. Installed binaries must run without Go, WiX, .NET, Python, or a package download on the destination machine.

## Installation contract

| Item | First-release behavior |
| --- | --- |
| Product | WinUnit Manager; project publisher metadata to be finalized before release; MIT license and dependency notices |
| Binaries | `ProgramFiles64Folder\winunitd\bin\`: `winunitd.exe`, `winunitd-helper.exe`, `winctl.exe`, `winunit-notify.exe` |
| Documentation | Installed license, quick start, example units in a documentation directory; examples are not enabled |
| Machine data | `CommonAppDataFolder\winunitd\`: `units`, `enabled`, `journal`, `runtime`, `linger`, plus daemon diagnostics; `users` and `levels`, created by the service |
| User data | `%LOCALAPPDATA%\winunitd\` for the level `session`, created by the user manager in the owning user's context; the other levels are under `users` in the machine data |
| Service | `winunitd`, display name `WinUnit Manager`, own process, LocalSystem, ordinary Automatic startup with one-second recovery; shared manual/MSI policy |
| Recovery | Restart after 1 second for first, second, and subsequent failures; include non-crash failures; retain the current infinite failure-reset policy |
| Shutdown | 180-second preshutdown setting; a tested bounded stop before installer file changes |
| PATH | Optional machine PATH entry for the binary directory, enabled by default; track ownership and preserve unrelated/pre-existing entries |
| Discovery | Apps & Features / Programs and Features entry with version, publisher, support URL, repair and uninstall |
| Network | No firewall exceptions; control remains local named pipes |
| User sessions | Reconcile already logged-on users at service startup; launch on later logon; recover eligible user-manager crashes |

Use fixed default binary/data locations for v1 to keep upgrades and ACL validation predictable. A manual installation with a custom base directory requires an explicit migration workflow; the MSI does not silently adopt or relocate it.

Install, repair, and uninstall must work through both normal Windows Installer UI and unattended `msiexec`, including deployment as SYSTEM. Proposed automation:

```powershell
msiexec /i winunitd-<release>-x64.msi /qn /norestart /L*v install.log
msiexec /fa winunitd-<release>-x64.msi /qn /norestart /L*v repair.log
msiexec /x winunitd-<release>-x64.msi /qn /norestart /L*v uninstall.log
```

Document success, reboot-required, concurrent-installation, and failure exit codes. Do not force a reboot. Do not launch an elevated shell or application from the finish page. Clearly disclose that upgrades and uninstall interrupt supervised workloads.

## Runtime work required before release

The runtime has advanced beyond the original packaging review. Remaining qualification and installer integration must use these implemented contracts:

1. **User-manager crash recovery.** Bounded recovery, fresh-token acquisition, stale-result rejection and cancellation are implemented. Genuine SYSTEM/interactive and headless-user recovery evidence is recorded in [R2 evidence](R2-EVIDENCE.md); the full multi-user/session/security matrix remains open under R4. Installer maintenance must retain authority over recovery throughout file replacement and rollback. This is the service path that replaces the pilot task's recovery role.
2. **Truthful startup readiness.** SCM now remains `StartPending` until listener/coordinator readiness. Control stays available when initial workload configuration is rejected. Runtime readiness is separate from workload health. R6 still requires a bounded installer health check that verifies server identity and expected binary/protocol version, plus startup and rollback failure qualification.
3. **Daemon diagnostics.** Startup errors currently go to stderr, and SCM-launched user managers receive NUL output handles. Add bounded, ACL-protected daemon logs and a Windows Application event source for lifecycle/startup failures. Package a real message resource if required by the chosen event-source design; verify rendered event text. Keep unit stdout/stderr in the existing journal. Do not log credentials or environment values.
4. **Bounded maintenance shutdown.** The [global maintenance barrier](OPERATIONS.md#global-maintenance), tracked ExecStop helpers, aggregate deadlines and retained cleanup failures are implemented. [Native cooperative/forced-stop evidence](R3-EVIDENCE.md#tracked-cooperative-stop) covers SYSTEM and headless users. R6 must integrate quiescence, confirmed SCM process exit, replacement and rollback into one installer transaction; the beta's stopped-service preflight is not that transaction. Unspecialized workloads may still require forced termination; console/GUI signals remain deferred.
5. **Reliable version/build identity.** Build-injected release metadata and source/artifact manifests are implemented. PE `VERSIONINFO` resources for every executable remain required from the same release identity. Keep the control-protocol version separate. Complete service-path quoting and non-ASCII account/profile qualification.
6. **Test isolation.** Dedicated test endpoints and guards are implemented under [R0.2](MILESTONES.md). Preserve those guards and run installer acceptance in disposable VMs with no developer pilot.

The log-pagination, disable-error handling, and Windows helper deadlock fixes from the pilot are the starting baseline. The interactive-user pilot is not evidence that LocalSystem/WTS/S4U paths already work in production.

## MSI ownership, security, and custom actions

Author binaries, directories, registry identity, PATH, event source, and service registration as MSI components with stable identities and explicit key paths. Use `ServiceInstall` / `ServiceControl` for service ownership. Do **not** call the existing all-in-one `winunitd install` / `uninstall` commands from MSI: they update/create/start services outside the package's ownership and rollback model.

Use declarative WiX facilities where they meet the contract. Prototype advanced service settings early: WiX's core `ServiceConfig` documentation warns about its underlying MSI functionality, and the utility extension does not express every existing setting. Prefer a small, signed, narrowly scoped helper using `ChangeServiceConfig2` for settings that cannot be authored reliably. Query all settings back in tests; element names are not verification. See [WiX ServiceConfig caveat](https://docs.firegiant.com/wix/schema/wxs/serviceconfig/) and [utility recovery configuration](https://docs.firegiant.com/wix/schema/util/serviceconfig/).

The [packaging spike](PACKAGING-SPIKE.md) proves a fixture rollback-aware long-stop action. Microsoft's ServiceControl documentation describes a 30-second wait, while the checkpoint-reporting fixture completed a 45-second native stop on the tested guest. Neither establishes a portable guarantee for winunitd's intended 180-second budget. The product package embeds that helper: quiesce, then confirm SCM stop and process exit for 180 seconds, before `StopServices` and file replacement. `RemoveExistingProducts` is scheduled after `InstallExecute`. An early removal cannot have script actions between `InstallInitialize` and itself (ICE63, MSI error 2613). `ServiceControl` remains and runs against an already stopped service. `StopServices` and `DeleteServices` are skipped when a newer package is removing this product, so that removal does not stop the service the new package just started. A timeout or a payload file that is still open aborts the transaction rather than replacing a live executable. See [Microsoft ServiceControl table](https://learn.microsoft.com/en-us/windows/win32/msi/servicecontrol-table) and [installation servicing](INSTALLATION.md#servicing-a-running-manager). Native SYSTEM qualification of the product transaction is still required.

Custom actions must use fixed operations and validated inputs, run deferred/elevated only when needed, and have rollback partners scheduled before mutation. Embed the helper in the package so old-product removal cannot delete the helper needed for rollback. Store transaction state in an administrator-owned location. Capture prior running state and advanced service settings; restore them on failure. Never execute arbitrary commands, unit files, or a helper from a user-writable directory as SYSTEM. No PowerShell or VBScript dependency for installed operation.

ACL requirements:

- Program Files payload: SYSTEM/Administrators can modify; ordinary users can read/execute.
- Machine unit definitions, enable records, runtime, linger state, and logs: SYSTEM/Administrators control access; no general-user write/create/delete permission. System unit files can lead to LocalSystem execution.
- User unit/data trees remain owned by the respective user. An elevated MSI must not write to whichever `%LOCALAPPDATA%` happens to be in its environment or walk all profiles to change their files.
- Inspect existing privileged directories and reject unsafe ownership, unexpected reparse points, or conflicting installations before starting the service. Do not recursively follow links to "repair" ACLs. Existing safe customer ACLs require a deliberate preservation policy.
- Named-pipe DACLs stay runtime-created and fail closed. MSI does not create a permanent pipe or widen the API's existing authorization rules.

## Versioning, repair, upgrades, and uninstall

Keep one stable x64 UpgradeCode, a new ProductCode for each major-upgrade release, a fresh PackageCode for each distinct MSI, and stable component GUIDs for unchanged installed resources. Record identifiers in source, not random build-time regeneration.

MSI compares only the first three numeric ProductVersion fields; prerelease suffixes and a fourth-field-only bump cannot order preview releases safely. Use an explicitly recorded monotonic installer version alongside the human release version, for example `0.1.0-alpha.1 -> 0.1.1`, `0.1.0-alpha.2 -> 0.1.2`, with the eventual stable installer also receiving a higher numeric version. Generate CLI strings, PE versions, package metadata, and release filenames from one manifest. Never publish different payloads with the same numeric installer version. Enforce MSI field bounds. See [Microsoft ProductVersion](https://learn.microsoft.com/en-us/windows/win32/msi/productversion).

Installer ordering and the [compatibility floor](INSTALLATION.md#compatibility-floor) are separate. MajorUpgrade refuses a lower installer version; the floor, set by an administrator for the workloads it admits, refuses install, repair, and upgrade to a build below it, and a manager below it holds admission at start-up. The floor states compatibility (minimum release, features, clean build); it neither orders nor identifies builds. Two clean builds of different revisions with the same release and features meet the same floor. Exact identity is the installed file hashes and the running daemon's revision checked against the package manifest. Every published payload therefore gets a distinct, monotonic three-field ProductVersion, each major-upgrade release a new ProductCode, and every distinct MSI a fresh PackageCode. Replacing an installed build with an unpublished build of the same installer version (`REINSTALL=ALL REINSTALLMODE=vamus`) is a separate, unqualified development path; see [servicing](INSTALLATION.md#servicing-without-a-hosted-controller).

The package helper evaluates the floor with its own build identity on the payload's behalf. Packaging builds the helper with the payload's release value from the same clean tree and runs `tools/package-identity`, which refuses the package unless the build manifest lists exactly the payload files the installer packages (the daemon, CLI, notify helper and notices), each once under its own name and matching its hash, and the helper and the three payload executables, read from the produced files, share one revision, unmodified state, release, toolchain and target, with the daemon, CLI and helper linking that release. The check runs on the payload directory before WiX packages it, not on the built MSI; installed-file hashes remain the post-install identity check. A build with `-AllowDirty` is recorded as not admissible and is for development only.

Use major upgrades initially, block downgrades, and schedule removal of the old product after `InstallExecute` so it participates in rollback and the servicing helper can stop the service before any file replacement. Do not place actions between `InstallInitialize` and `RemoveExistingProducts`; that sequence is ICE63 and fails at runtime with MSI error 2613. Keep same-version replacement disabled; reinstalling the same published MSI is a maintenance/repair operation. Do not start old and new managers concurrently. See [WiX major-upgrade scheduling](https://docs.firegiant.com/wix/schema/wxs/majorupgrade/).

For upgrade/repair: detect and validate ownership; preserve the existing data path, feature choices, and relevant service state; enter maintenance; stop all owned processes; replace package-owned files; restore configuration; start and verify as appropriate. Rollback must restore the previous binaries/configuration and resume a previously running manager. Restarting a manager after upgrade boots enabled units; restoration of manually started, non-enabled workloads is not promised in v1 and must be documented.

Keep mutable files outside file components. Repair must not overwrite units, reset enable links, or recreate user configuration. Uninstall removes service registration, package-owned binaries/metadata/event registration, and the PATH token added by this package. It **preserves machine and user units, journals, timer state, and linger records**, including during a major upgrade. No purge option in the first MSI. Document the retained data and the effect of reinstalling over existing enabled units. Data format changes must remain backward-readable for rollback or be separately transactional; packaging rollback alone does not reverse application data migrations.

## Migrating the Hermes pilot and manual installs

The MSI is generic; it must not contain the pilot user's SID, profile path, Hermes credentials, Python runtime, or local automation runtime.

R6.5 is the migration command in [tools/migrate](../tools/migrate/README.md) and the disposable VM pilot fixture in `tools/migrate/fixture`. The command discovers, backs up, dry-runs, fail-closes on conflicts, hands off ownership, checks health, and rolls back. It is not an MSI custom action and it does not call `winunitd install` or `winunitd uninstall`. The caller supplies the MSI path. The fixture uses alice, bob, and carol only. It mimics a Task Scheduler interactive pilot and a unit/enable tree. It does not install Hermes. Native fixture evidence `4223ac9-r65-migrate` records that script on tip `f4e6c477ada211cf5df736a16ea7685a612412a4`. `-execute-msi` stays unqualified. R7 is the live Hermes handoff and soak, recorded in [R7 evidence](R7-EVIDENCE.md).

The fixture exercises export, disable, stop, copy, journal archive, conflict fail-closed, health, and inverse restore. It does not retain a Hermes home, preserve WebUI behavior, or check live component health. Those checks stay in R7. For the live dev machine, R7 will:

1. Export task definitions and snapshot the unit/enable configuration and source locations.
2. Verify target units under the user identity, retain Hermes's existing home, and preserve the WebUI guardian behavior.
3. Disable the pilot manager task and old Hermes triggers, then stop their owned processes so no fixed user-pipe collision or duplicate launcher remains.
4. Copy the pilot unit and enable records into the standard user data tree with conflict detection and an inverse operation. Keep logs in place or archive them without overwriting another journal.
5. Install/start the MSI-owned system service; verify that it launches the user's manager with the correct profile, environment, and network credentials, then check all three Hermes components.
6. Only mark migration successful after control ownership and application health checks pass. On failure, stop the new ownership path and restore the former tasks/configuration; retain backups.

An unrelated pre-existing SCM service named `winunitd`, unmanaged binary path, or incompatible pilot is a preflight conflict, not permission to overwrite it. The pilot conflict covers an explicit `winunitd.exe` reference in a registered task definition (UTF-8 or UTF-16) or a 64-bit machine `Run`/`RunOnce` value. Script or wrapper indirection and per-user launchers are not resolved by the MSI; the migration step discovers, disables, and verifies them. The R6.5 command reports machine-wide MSI preflight rejects separately from per-user moves and refuses the handoff while a conflict remains. It does not adopt a custom `--base-dir`. Linger remains explicit opt-in and needs LocalSystem qualification; the command does not collect account secrets.

## Implementation sequence

| Roadmap ownership | Concrete deliverable | Exit gate |
| --- | --- | --- |
| R0.5 (former M0) | Pin WiX/SDK; record terms; prototype advanced service settings, long-stop, and rollback | Fixture service settings and injected rollback verified in a VM |
| R1–R5 (former M1 runtime work) | Ownership, lifecycle coordinator, compatibility, Windows identities, maintenance, diagnostics, isolated tests | All runtime milestone gates pass; no retry during stop/upgrade |
| R6.1 / R6.4 (former M2) | Package project, version metadata, files, ACLs, PATH, service/event source, quiet install, repair, uninstall | For 0.1-alpha, the runnable set passed under `9961798-r64-accept` and `7d21de2-r64-finish`. deferred-media (claimed SKUs) and deferred-older-msi were not run. The harness is `tests/installer` |
| R6.2–R6.5 (former M3) | Major upgrades, rollback, conflicts, and the explicit migration command plus VM pilot fixture | R6.2 servicing evidence is recorded. The R6.5 command and fixture are in `tools/migrate`. Native fixture id `4223ac9-r65-migrate` is verified on tip `f4e6c477ada211cf5df736a16ea7685a612412a4`. deferred-older-msi N-1 was not run |
| R7 (former M5) | Migrate the dev machine from Task Scheduler to MSI/SCM ownership | Reboot, logon/logoff, crash, repair, upgrade, rollback, and recorded soak |
| R8 (former M4) | Public readiness; SignPath or fallback; signed payload/MSI, attestations, checksums, immutable release | Provider integrated; downloaded signatures/provenance verified; all release gates pass |

Suggested repository layout: `packaging/wix/`, `packaging/resources/`, `scripts/build-release.ps1`, `tests/installer/`, `docs/INSTALLATION.md`, and a separate `.github/workflows/release.yml`. Keep host-specific pilot artifacts out of the repository. Create implementation issues from these milestones when work begins; this document itself does not claim they are implemented.

## Public release and signing roadmap

Keep the repository private while the runtime and installation basics are being proved. Before making it public, review repository history and release inputs for credentials and machine-specific artifacts, and finish the installation/recovery documentation. Changing visibility is a separate future action; this plan does not change it.

**Investigate SignPath Foundation first once the project is public.** Its free OSS signing program is the preferred option to evaluate, not an assumed entitlement or an enrollment already completed. The published conditions include an actively maintained, documented, already-released OSS project and verifiable reputation. Confirm how a clearly labeled unsigned preview can satisfy the existing-release requirement before making signed public installation releases a dependency. See the [application](https://signpath.org/apply) and [program conditions](https://signpath.org/terms).

For the SignPath evaluation, record licensing/dependency eligibility, verifiable CI artifact origin, enforced executable metadata, MFA, signing roles, and manual release approval. Prepare the required public code-signing/privacy policy. The Foundation certificate identifies **SignPath Foundation** as publisher; verify the resulting Windows publisher display and explain its relationship to winunitd and the package's project publisher metadata. Admission remains discretionary. These are future enrollment tasks, not claims of current compliance. See [SignPath conditions](https://signpath.org/terms).

Keep the release scripts independent of the chosen signing provider. If SignPath is unavailable or its conditions do not fit, evaluate Microsoft Artifact Signing for an eligible identity or another trusted CA's managed signing service. Authenticode does not require a Microsoft developer registration. As reviewed September 4, 2026, Microsoft's public-trust service supports EU organizations but individual applicants only in the US and Canada; recheck eligibility and pricing before selecting a provider. No purchase is planned yet. See [Microsoft signing options](https://learn.microsoft.com/en-us/windows/apps/package-and-deploy/code-signing-options).

R8 combines Authenticode with GitHub build-provenance attestations and immutable releases. A GitHub “Verified” commit badge does not sign the downloaded installer. Attestations establish build provenance; Authenticode establishes publisher identity and file integrity. Generate attestations and checksums for the **final signed bytes**, then publish the completed draft as an immutable release. Native GitHub artifact attestations are available for public repositories on Free/Pro/Team; private repositories require Enterprise Cloud. See [GitHub attestations](https://docs.github.com/en/actions/how-tos/secure-your-work/use-artifact-attestations/use-artifact-attestations) and [immutable releases](https://docs.github.com/en/code-security/concepts/supply-chain-security/immutable-releases).

Internal unsigned MSI testing can proceed before signing enrollment. Public installation releases still require the signing gates below. A valid signature does not guarantee that a new download avoids SmartScreen warnings; document that distinction in release guidance. See [Microsoft signing and reputation guidance](https://learn.microsoft.com/en-us/windows/apps/package-and-deploy/code-signing-options).

## Release and acceptance gates

Build release Go binaries with CGO disabled; race-test separately with CGO enabled. Record tool versions, source commit, dependencies, and release/installer version mapping. Build unsigned candidate MSIs on PRs and validate their tables/components with ICE validation; suppress only individually explained diagnostics. Installer tests use disposable elevated Windows VMs, with LocalSystem and genuine interactive sessions for the relevant paths.

Sign and timestamp executable/helper payloads **before** packaging, then sign and timestamp the MSI, and verify both embedded payloads and the package. Select a signing identity/provider during R8 and protect its credentials in a release-only environment. An unsigned artifact is an internal test candidate, not the public installation release. Document an offline-verification policy separately from online revocation/timestamp checks. See [Microsoft Authenticode timestamping](https://learn.microsoft.com/en-us/windows/win32/seccrypto/time-stamping-authenticode-signatures).

Publish the MSI, SHA-256 checksums, dependency/license notices, build manifest, and installation/recovery notes from an immutable release tag. Signing changes bytes, so record both unsigned build inputs and final signed-artifact hashes rather than claiming byte-identical signed builds. No automatic update agent in v1.

Required acceptance cases:

- Fresh GUI and quiet installs, SYSTEM deployment, offline installation, non-admin rejection/UAC, supported x64 desktop and server targets.
- Service identity, exact advanced SCM settings, quoted binary path, protected ACLs, correct PATH ownership, and no target-machine build/runtime prerequisites.
- Already logged-on users, multiple sessions/users, standard-user `winctl --user`, admin system control, server-owner verification, and denied cross-user access.
- SYSTEM/WTS startup, user-manager crash recovery, system-manager crash recovery, logout cancellation, and explicit linger qualification before advertising it.
- N-1 to N upgrade; repair of missing binaries; downgrade rejection; reinstall of the same package; preserved units/logs/timer state; no automatic activation of shipped examples.
- Injected failures after quiesce, old-product removal, file copy, configuration, and new-service startup; correct rollback and diagnostic logs for each.
- Stop exceeding 30 seconds but within the supported deadline; true deadline overrun; locked binaries; no process left using removed payload; no forced reboot.
- Uninstall while busy, preservation of both users' and machine data, removal of only owned PATH/registry/service resources, and a working reinstall over retained data.
- Conflicting manual/pilot installs, hostile/reparse-point data directories, and the R6.5 fixture migration/rollback. Live Hermes authentication and component health checks stay in R7.

Packaging prototypes may be built during R0–R5. The installable internal MSI candidate requires R6 and its runtime prerequisites. Replacing the dev machine's working pilot is R7; a public installation release requires R8 after pilot qualification. See [milestone gates and legacy mapping](MILESTONES.md).
