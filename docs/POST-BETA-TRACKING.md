# Post-beta tracking

Status refreshed October 19, 2026. The current source release is
[0.6.5](RELEASE-NOTES-0.6.5.md); 0.6.4 was published unsigned on December 24.
The public 0.2.1-beta delivery gates B1-B4 are complete.
Prioritize adopter feedback and reproducible defects in the supported core, then
continue the architecture and qualification backlog. Preserve documented beta
syntax. Status follows the linked qualification evidence; no new release is
implied by this tracking update.

## Milestones

GitHub milestones mirror [repository acceptance gates](MILESTONES.md). R2, R3, and R5
technical acceptance is complete. For 0.1-alpha only, overall R6 is checked under the #251 deferral policy with documented limitations (deferred-media and deferred-older-msi). R0 and R1 remain in progress. R7 is accepted for the dev-machine pilot on 0.1-alpha ([evidence](R7-EVIDENCE.md)); R8 is in progress,
with source release 0.6.5 and signing deferred. R4 was accepted on October 14, 2026 with Microsoft Entra (cloud) accounts excluded from supported claims. The accepted pilot remains a separate qualification record from the current release.

## Earlier qualification notes

The following notes trace intermediate results. Their remaining-work statements
describe those earlier stages; the milestone summary above and
[MILESTONES.md](MILESTONES.md) give the current acceptance status.

The packaging spike is already delivered.
R5.1 timer persistence and R5.2 delivery policy are technically complete;
[timer evidence](R5-EVIDENCE.md#timer-delivery-acceptance) records the final
90-case native matrix, mixed-clock and half-hour DST fixes, and resume-model
limits. R5.3 journaling is also technically complete: [acceptance evidence](R5-EVIDENCE.md#journaling-acceptance)
combines prior pressure measurements with historical disk retention and v4
stream/severity qualification. R5.5 [combined operational stress](R5-EVIDENCE.md#combined-operational-stress-acceptance)
is technically complete, including real volume exhaustion and bounded recovery
under both native identities. R5.4 diagnostics and rendered Application events
are accepted in [diagnostics evidence](R5-EVIDENCE.md#diagnostics-and-event-resources)
at `a48e6e9` (#236) and `59ec4d8`
(#238); qualification id
`a3b5bb2-a5-msi` (raw evidence is private). Overall R5 is complete. Product MSI
source is authored. For 0.1-alpha, overall R6 is checked with documented limitations deferred-media and deferred-older-msi. A3 and R4.4 stay open.
R4.3 SCM readiness and combined maintenance are technically complete; the
[Windows qualification ledger](R4-EVIDENCE.md) records the accepted native runs
and the remaining broader identity/session/security matrix.
[Concurrent headless user qualification](R4-EVIDENCE.md#concurrent-local-headless-users)
adds existing/first-created profiles, actual cross-user denial and independent
crash/revocation evidence without closing the interactive session/security gate.
Notification
[endpoints now follow invocation identity](R4-EVIDENCE.md#notification-isolation-across-managers-and-restarts);
equal unit names under two standard users and SYSTEM, plus user-manager
replacement and stale endpoint removal, passed native qualification.
[User control during pending boot](R4-EVIDENCE.md#user-control-during-pending-boot)
also passed native status/stop qualification under both standard users.
[Repeated real interactive transitions](R4-EVIDENCE.md#repeated-real-interactive-transitions)
add three logoff/logon cycles, admission revoke/re-enable and SCM stop during
pending readiness. [Multiple real sessions and concurrent interactive users](R4-EVIDENCE.md#multiple-real-sessions-and-concurrent-interactive-users)
also passed one-manager-per-SID, disconnect/logoff, owner-session recovery and
both-user SCM recovery checks. Admission changes preserved the other user's
work. [Selected profile failures and redirection](R4-EVIDENCE.md#interactive-profile-failures-and-redirection)
now verify visible session failures, hive recovery, local known-folder overrides
and delegated UNC/reparse rejection without disturbing a peer. Native-launch
races and the remaining security/linger matrix keep R4 open.
The [constrained Windows test qualification](TEST-HARDENING.md#constrained-windows-acceptance)
completes #112; R0.4's clean-input provisioning/session harness remains open.
Planned milestones may have no implementation issues yet; their work packages
remain in MILESTONES.md. There are no promised due dates.

## Milestone links

| Gate | GitHub tracking |
| --- | --- |
| R0 | [Reproducible baseline and qualification harness](https://github.com/PLN/winunitd/milestone/1) |
| R1 | [Ownership, output, and failure containment](https://github.com/PLN/winunitd/milestone/2) |
| R2 | [Authoritative lifecycle coordinator](https://github.com/PLN/winunitd/milestone/3) |
| R3 | [Unit semantics, compatibility, and health](https://github.com/PLN/winunitd/milestone/4) |
| R4 | [Windows identities and manager qualification](https://github.com/PLN/winunitd/milestone/5) |
| R5 | [Durable timers and operational diagnostics](https://github.com/PLN/winunitd/milestone/6) |
| R6 | [Fully qualified serviceable MSI](https://github.com/PLN/winunitd/milestone/7) |
| R7 | [Pilot replacement and soak](https://github.com/PLN/winunitd/milestone/8) |
| R8 | [Verified signed installation release](https://github.com/PLN/winunitd/milestone/9) |

## Focused follow-up

The repeat-install service-state correction is tracked in
[#25](https://github.com/PLN/winunitd/issues/25) and documented in the
[installation guide](INSTALLATION.md#servicing-a-running-manager).
[#22](https://github.com/PLN/winunitd/issues/22) records an intermittent nested-job
cleanup assertion; its cause is not established. Further feature work requires
a concrete consumer need. Signing and the broader qualification backlog retain
their separate gates.

## Earlier implementation tracking

The list and narrative below preserve the earlier implementation sequence;
completed work is recorded in the milestone evidence above.

Test hardening #40 belongs to R0.
The [test audit](TEST-HARDENING.md) records coverage and evidence boundaries.
Its completion does not qualify experimental timers/resource controls for beta.
The following issues make the next work visible without replacing the full gates.

| Gate | Work |
| --- | --- |
| R0 | [R0.4: Complete repeatable Windows qualification harness](https://github.com/PLN/winunitd/issues/1) |
| R1 | R1.1-R1.3: Finish ownership and cleanup qualification evidence |
| R1 | R1.4: Qualify journal fairness under aggregate overload |
| R2 | R2.1-R2.2: Migrate lifecycle decisions to one coordinator |
| R2 | R2.3: Bound admission and reserve lifecycle completion capacity |
| R2 | R2.4: Give accepted operations internal deadlines and cancellation ownership |
| R5 | R5.1: Make persistent timer state atomic and failures observable |

The R2.4 operation-lifetime slice is implemented; see [behavior and limits](OPERATIONS.md).
Repeatable oneshots are merged (below). As of September 13, tracked ExecStop,
user-session reconciliation/recovery, SCM readiness and global maintenance are
also implemented. Native SYSTEM/interactive and headless-user results have
expanded; see [R2 evidence](R2-EVIDENCE.md), [stop evidence](R3-EVIDENCE.md) and
the [maintenance contract](OPERATIONS.md#global-maintenance). The complete
[coordinator audit and qualification](R2-EVIDENCE.md#consolidated-coordinator-acceptance)
now finish the technical scope of #96/#97 and the R2 dependency of the delivered
R3 conformance work. Broader session/security, operational stress, MSI servicing
and signing retained their separate gates at that stage. The pilot subsequently
completed its handoff, exercise and soak in October ([R7 evidence](R7-EVIDENCE.md)).

September 13: Fable issues #162-#165 are closed by PR #166-#169: unrelated
dependency allocation, journal retention, staticcheck enforcement and snapshot
encoding are fixed. PR #170 adds qualified native proxy disappearance handling;
PR #171-#172 retain output/bootstrap cleanup and join listener/job workers.
The exact-source SYSTEM/headless-user results are recorded in
[ownership evidence](R1-EVIDENCE.md#september-13-native-close-and-bootstrap-qualification)
and [proxy evidence](R3-EVIDENCE.md#native-proxy-inactivity-observation).
These merges advance R1/R3/R5 without closing the remaining acceptance gates.

September 13 follow-up: format-2 reference/migration is delivered in PR #175;
startup/recovery policy and selected MSI paths in PR #177; snapshot failure
diagnostics in PR #178; consolidated R1 ownership/cleanup qualification in
PR #179. [R1 acceptance evidence](R1-EVIDENCE.md#consolidated-ownership-and-cleanup-acceptance)
completes the technical scope of #94. [Installer evidence](R6-EVIDENCE.md) moves
R6 into progress. Remaining milestone exit gates and the pilot soak stay open.

## Priority: repeatable oneshots

September 12, 2026: prioritize the oneshot portion of R3.3 as the next feature
slice, independently of ExecStop. Default to `RemainAfterExit=no` so successful
oneshots finish inactive and a subsequent start executes a fresh invocation;
`RemainAfterExit=yes` retains the completed active state. No new `Type=task` is
needed. The concrete use case is a maintenance unit outside its workload target
that stops/updates/restarts those workloads while its own manager stays running.

Acceptance: repeated starts after completion execute again; compatible starts during an
existing invocation do not overlap or silently queue another run; failure,
timeout, cancellation, output capture and process cleanup remain truthful;
dependent ordered work proceeds after successful completion despite the oneshot
becoming inactive; explicit retained-active behavior still works. Cover these
through public lifecycle paths, including reload and stop/restart interleavings.
The accepted default changes directly: omitted `RemainAfterExit` means `no`.
No installed-base compatibility layer, format switch or converter is required
for this change. `RemainAfterExit=yes` explicitly requests retained-active behavior.

Repeatable oneshots and unit-hosted maintenance merged in
PR #116 after
exact-head Windows/Linux CI
passed at `c1a87e3`. This does not close R2/R3 or qualify SCM pilot migration.
External updater ownership, durable request/result
handling and removal of legacy task dependencies are covered by the separate maintenance
integration work. A runner hosted by the daemon cannot update that daemon while
it is stopped.

Local Windows validation (September 12): `go test -race -parallel 1 ./...
-count=1 -timeout 180s` and `go vet ./...` passed; full command 54.1 seconds,
manager package 44.5 seconds. Focused oneshot/parser/native-repeat checks passed
20 race-enabled repetitions; the final recovery-cleanup regression and related
oneshot/cleanup tests passed ten repetitions before the final full suite.
[Parser tests](../internal/unit/oneshot_test.go) and
[lifecycle tests](../internal/manager/oneshot_test.go) cover defaults, retained
state, repeat execution, shared prerequisites, failure, cancellation, timeout,
restart, reload and cleanup failure. Existing native output/process-tree and
timer tests also pass. Hosted CI, merge and deployment remain separate.

The unit-hosted Hermes maintenance helper is implemented separately in
[tools/maintenance](../tools/maintenance/README.md). It keeps the user manager
running, uses a disabled target as a persistent boot hold, removes the routine
need for elevated task manipulation, and retains durable request/results and
pre-/post-mutation recovery rules. It does not implement the R4.3 global barrier
or migrate interactive startup to SCM. Local native read-only rehearsal and an
injected pre-mutation failure/recovery succeeded; actual application-version
updates and reboot recovery still need separate qualification.

## Dependency and CI follow-up

September 9, 2026: [go-winio PR #369](https://github.com/microsoft/go-winio/pull/369)
is still open and unmerged. Retain the documented local v0.6.2 patch and its
100-repeat Windows regression. Recheck by October 9, 2026, or sooner on an
upstream merge/release notification; replacement requires equivalent close-race
coverage and dependency/source-hash review. A clean vulnerability scan alone does
not audit a local module replacement.

December 24, 2026: done. go-winio v0.6.4 has the fix, and the local copy is gone;
see the [pipe-listener decision](PIPE-LISTENER-DECISION.md).

October 12, 2026: hosted CI runs on every pull request and push to `main`.
Standard hosted runners are free for this public repository, so the earlier
dispatch-only cost limit no longer applies. Merge code only after the workflow
passes on a head that contains current `main`.
