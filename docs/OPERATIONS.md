# Operation history

Start, explicit stop, and explicit restart transactions receive an opaque
`OperationID` after plan validation and admission. Successful CLI replies print
the ID; admitted failures include it in the RPC error and CLI diagnostic.
Participating units expose `LastOperationID` in status. Rejected requests do not
create an operation or change that field.

Concurrent explicit starts of the same unit share an admitted operation when
the runtime record, accepted configuration revision, and stop epoch still match.
A joined caller receives the same ID and its own reply copy. Cancelling that
caller's wait returns the ID for later queries and does not cancel the original
operation. A new revision or intervening stop prevents joining; trigger starts
and explicit restarts keep separate semantics. Joining does not consume another
start-transaction slot; each waiting RPC still occupies a control-handler slot.

```powershell
winctl restart app.target
winctl status app.target
winctl operation OPERATION_ID
```

The query reports the root unit, action, explicit/timer/watch origin, captured
configuration revision, running/succeeded/failed outcome, timestamps, and error.
Its exit codes are 0 for succeeded, 3 for running, 1 for failed or a transport
error, 2 for invalid CLI usage, and 4 for an unknown or evicted ID. The outcome is
the transaction result, not the unit's current lifecycle state or an inventory
of every dependency result. A later successful retry cannot turn an earlier
failed operation into a success.

History is private to each manager instance. Pending records are retained until
completion; the most recent 256 completed records are retained in completion
order. Errors in history are capped at 4,096 UTF-8 bytes with an explicit
truncation flag. A status ID can refer to an evicted record. Restarting the
manager, including for repair, upgrade or rollback, loses history and creates
a different ID namespace; an earlier ID then reports not found. There is no disk
archive, global history shared between user/system managers, or automatic
recovery-operation history yet.

Start/restart admission defaults to 32 transactions, including restart teardown.
Explicit stop has a separate default budget of 32 transactions. A full budget
rejects the request before adapter work; shutdown bypasses both budgets.
Embedders can override `Config.MaxStartTransactions` and
`Config.MaxStopTransactions`; the daemon currently uses the defaults. These
are transaction limits, not limits for all control connections or OS workers.

## Accepted work and cancellation

These operation-lifetime rules apply from 0.3.0; the 0.2.1 beta predates them.

After admission, start, stop and restart use manager-owned contexts. Cancelling
the first caller, a joined caller, or the serving connection ends only that
response wait. The caller receives an operation ID when the response channel is
still available; after disconnect, status supplies LastOperationID for a new
connection to query. A request already canceled before admission creates no
operation. In-process callers use the same rule; StopContext is the cancellable
wait form of Stop.

One internal budget spans the whole captured operation, including ordered members,
unit-gate waits and both restart phases. The daemon derives it from the serialized
sum of member allowances, with a five-minute minimum. Service starts contribute
the larger of 30 seconds or TimeoutStartSec. All start and stop members additionally
contribute two TimeoutStopSec allowances each. Unspecified stop allowances
are five seconds. A further five seconds covers manager overhead. This conservative
sum allows configured long phases without shortening them to the minimum.
Embedders may set a positive Config.OperationTimeout to override it; negative
values are rejected. No unit-file directive or installer setting is added.

The budget uses the manager's monotonic clock. Optional DeadlineAt is its wall-time
projection at admission; a later wall-clock change does not reset the budget.
Optional CancellationReason records internal cancellation. Both appear in
`winctl operation` output and JSON operation queries. Caller-wait cancellation
does not set CancellationReason because the operation continues.

Expiry returns failure to waiters but is not proof of process termination. History
can remain running with a cancellation reason while a native launch returns;
the admitted transaction retains its slot and runtime records. Late creations are
adopted and cleaned up under their exact invocation generation, with a fresh
TimeoutStopSec cleanup allowance. Already completed members keep their results
and running workloads, as with an ordinary partial start failure.

A final failed operation may still leave uncertain unit cleanup: timed-out native
stop attempts retain their resource ownership and retries join pending calls.
Inspect status and retry stop; neither a timeout nor a failed history entry grants
permission to replace live files. Transaction budgets do not bound every native
worker; that broader admission work remains R2.3. Control transport limits are
described below.

Unit status derives `terminationUncertain` from separate pending resource classes.
`pendingCleanup` identifies `workload` (process/job or native proxy),
`notification`, `watch`, `stop-helper`, and `journal`. Each exact-owner completion releases only its own
class. For example, confirmed process termination releases the process reference
even if notification close fails; that listener remains owned and blocks restart
until cleanup succeeds. Successful watch close cannot erase notification failure.
Explicit stop retries the remaining owned resources.

Output buffering admits at most 16 MiB of message bytes and 16,384 records across
the store, including its in-flight write. Each invocation is limited to 4 MiB and
12,288 records. At most 2048 invocation queues can wait behind the writer. The
writer takes one record per invocation in rotation, preserving each invocation's
order. At aggregate saturation a smaller queue may displace newest pending
records from a larger queue; the victim's dropped-byte/record counters include
that loss. At least one pending record per victim is preserved. If no eligible
victim exists, or an invocation/group limit is reached, new output is discarded
and counted. This provides progress after storage recovers, not lossless capture
or a bound on filesystem latency. Journal files and retention have separate limits.

For process-backed units, `mainPid` is captured at adoption and copied together
with lifecycle/invocation state. It clears when the process reference is released.
Status and list-units do not query process liveness; a PID retained during failed
cleanup identifies the owned invocation and does not establish that its main
process is still running. Pending `journal` cleanup means a capture or its flush
has not completed; it can coexist with `mainPid=0` after confirmed process exit.
An expired wait retains the same capture. A replacement process is not created
until prior output completes, and failed cleanup requires an explicit stop retry.
Manager close also joins main captures and reports failure while output remains
unresolved. Native proxy, timer and journal observations remain
separate from that manager decision snapshot.

Disk-backed unit verification and reload limit each file to 64 KiB. A reload reads
at most 1024 unit files and admits at most 1024 runtime records, including built-in
targets and removed definitions still needed for cleanup. Stop retained workloads
before retrying a replacement that would exceed this allowance. The unit directory
is limited to 4096 entries; enabled-link discovery has a separate 4096-entry budget
across its root and immediate target directories, including ignored entries.
Disable validates that entire bounded namespace before removing enable records;
it does not traverse or delete files in ignored nested directories. Enumeration
failure leaves files unchanged. A later deletion failure can still leave a
partially disabled unit and is reported to the caller.
Oversized candidates leave the accepted graph, revisions and ownership unchanged.
Reload reports at most 128 error messages totaling 128 KiB, plus an explicit
omission notice. Correct the reported errors and reload to see remaining errors.
These are input/record bounds, not a guarantee of bounded filesystem latency or
aggregate process/output memory.

Reload watch cleanup admits one pending worker per retained watch group. Repeated
reloads coalesce while that worker waits, including when the native close is
blocked. A completed failed wait releases worker admission for a later retry;
the watch and underlying close remain owned until cleanup is confirmed. Reloads
with no newly admitted stale watches create no cleanup worker.

Rejected lifecycle transitions are recorded in the affected unit's journal with
stream `daemon`, severity `err` and the captured invocation/manager identity.
They preserve accepted lifecycle state and use the existing bounded queue,
storage-error and loss counters. Diagnostic messages are limited to 4096 UTF-8
bytes, with `partial` identifying truncation. One shared diagnostic group uses
the normal invocation allowance; a blocked disk or console cannot hold the
coordinator while it records a rejection. Manager close joins accepted journal
records.

The same rejection is also queued to the durable daemon log when that log is
open. Both keep the whole text. The same accepted daemon-log record
is also reported to the Windows Application log when the product installer has
registered the `winunitd` source. That source uses the message table inside
`winunitd.exe`. More accounts can read that log, so a text of more than 160
bytes, or one with an environment assignment, a credential or store URI or a
quoted unit file, is withheld there; the event then says where to find it. The
unit journal stays the workload stream. `daemon.log` stays the durable file. The Application log
is the Windows-visible lifecycle and startup channel.

### Durable daemon log

The log file is `<base-dir>\daemon\daemon.log`, a direct child of the manager
data root. Open rejects a symlink or reparse point on that chain and refuses a
file whose resolved path leaves the root. On Windows only SYSTEM and Administrators
have access to the log of the system manager, and to that of a user manager that
[only they may control](USER-LEVELS.md#use-a-level). The log of any other user
manager also admits its user. On other systems the directory is mode 0700 and the
file is mode 0600.

Records are one JSON object per line, version 1, with a closed set of event
codes (`lifecycle.rejected`, `lifecycle.start-limit`, `daemon.open`,
`daemon.close`, `daemon.startup-failed`, `daemon.stop-failed`,
`daemon.admission-held`, `configuration.warning`). Persisted fields are only
these: code, timestamp, unit, invocation, operation, configuration revision,
load, active, and health state, a reason, restart attempt, and start-limit
burst/remaining.
Unknown keys are ignored. A reason is kept as one line of at most 1024 bytes and
ends with `…` when it was cut. Each encoded record is at most 4096 bytes.

The reason of `daemon.open` identifies the build, for example
`version 0.3.0 commit <revision>`, with ` modified` appended for a build
from a changed tree. Every manager start, including the first start after an
install, repair, upgrade or rollback, therefore records which build ran. The
existing reason field keeps the record readable by older and newer managers.
The Application event for `daemon.open` does not include it.

Enqueue holds no file I/O. The queue admits 32 records or 64 KiB, whichever
comes first, and further records increment `daemonLogDroppedRecords` and
`daemonLogDroppedBytes`; only the close record always gets a place. Write failures increment `daemonLogErrors` and retain
a short `daemonLogLastError`. Those counters, plus at most 16 recent accepted
events, are machine `status` observations. They are not copied into snapshot,
and reading them does not touch the file. Startup reads at most 64 KiB of an
existing tail so a restart can show recent lines; that read is not on the
status or snapshot path. `winctl status` shows each event with its local time and
reason. It leaves out events from before the previous run, configuration warnings
from before the last accepted reload, and a start limit of a unit that has started
since; the file keeps them.

The current file rotates before a write would pass 256 KiB, keeping one
previous generation beside it. Both names stay inside the daemon directory.
While another program keeps a full file from being rotated, new records are
refused and counted in `daemonLogErrors`, and the rotation is tried again. A last
line that was cut off by a crash is closed when the file is opened, so the next
record starts on its own line.
The writer syncs when the queue drains and again on close. A crash can drop
records accepted after the last successful sync.
Shutdown asks the writer to drain only after native cleanup has been joined,
then waits at most two seconds and no longer than the caller's close deadline.
A stalled sink returns from that wait without blocking lifecycle decisions or
native cleanup; the writer still releases the file after the sink returns.

`daemon.close` marks the start of the final cleanup, not its end. If the stop
then fails or runs out of time, `daemon.stop-failed` records follow it, one per
failure and at most eight, each naming the phase or unit in its reason. They
also appear in the Application log as event 1005. Recording takes three seconds
at most and can itself fail, so a missing record does not prove a clean stop.

`configuration.warning` names a unit with a [configuration
problem](#configuration-problems) or a [stop order
conflict](#stop-order-conflicts), and appears in the Application log as event
1006. `winctl status` always has the full text.

### When winunitd itself crashes

The trace of a crash goes to `<base-dir>\daemon\crash.txt`. The next start moves it
to `crash.prev.txt`, so that a later crash does not overwrite it at once, and
records `previous run crashed: <cause>` as `daemon.stop-failed` and event 1005. A
previous run of the system manager that left neither a close record nor a trace is
reported there too, as `previous run ended without closing`: it was killed, or the
machine lost power. A user manager does not report that, because the system manager
can [end it that way](#how-a-user-manager-stops).

Three things that Windows may never answer do not hold the stop of the manager:

- **A start that has no process yet.** The stop cancels it and waits five seconds,
  once for all such starts together. It then records `<unit>: launch did not
  return` and stops the other units. A process that still appears ends with the
  manager. A start that already has a process ends it and keeps its own limit. A
  `Type=scm` or `Type=scheduled-task` start is waited for within the whole stop
  limit, because Windows and not the manager owns what it starts. A `BindsTo=`
  stop that waits for a start without a process gives up together with it. The
  logon and the creation of a user manager count as such a start too: the record
  then names the session or the user.
- **An `ExecStop` launch.** Once units and user managers have stopped, the manager
  waits five seconds more for it, records `<unit>: ExecStop launch did not return`
  and ends.
- **Closing the control endpoints.** That takes at most five seconds for both.
  An endpoint that is still open then is recorded, but does not by itself make the
  service end with an error.

### Restart budget and timer storage

Unit status and snapshot both carry `restartBudget` from the accepted
definition and the in-memory start window: policy, interval, burst, starts
still inside the window, and remaining attempts when the limit is enabled.
Burst 0 or a non-positive interval is unlimited and omits remaining. Snapshot
copies that budget under the decision lock and still fails closed above 1024
units, 128 active operations, or 512 KiB.

Timer storage state, storage error, schedule state, and the last activation
are owned by unit `status` and `list-timers`. Those commands read the timer
engine after releasing the decision lock. Snapshot does not include them.

Journal v4 records leave raw stdout/stderr severity empty (unknown), while
retaining stream identity. Neither stderr nor text resembling an error sets a
severity. Explicit supervisor diagnostics keep their supplied level. Readers
preserve historical v1-v3 values without rewriting or reclassifying old records;
see the [journal format](RUNTIME-REFERENCE.md#journal-and-logs).

Journal capture waits flush, sync and retire successfully persisted file records;
later output reopens the same on-disk log with existing repair/rotation behavior.
At most 1024 file records, handles and buffers can remain owned at once. A failed
flush or retirement close retains its record for retry; new names at capacity
lose output with visible loss/storage counters rather than allocating more files.
Complete outstanding capture waits to release capacity. A concurrent later capture
must be covered by a new sync when the earlier shared sync predates its writes.

Per-name loss/error history is limited to 2048 names. Accepted configuration and
retained runtime ownership protect up to 1024 names from eviction; other names
use insertion-order history and may restart their per-name counters after eviction.
Machine `status` includes lifetime journal loss/error totals across all names,
including evicted history. Last storage-error text is limited to 4096 UTF-8 bytes.
Retention counters `logEvictedFiles` and `logEvictedBytes` report successful
historical-file deletion separately from rejected output. Unit status attributes
eviction to that history's unit; machine status and `winctl status` retain totals
for the manager lifetime, including removed configurations.

Each journal store admits at most 1 GiB in total, counting canonical journal
files and accepted buffered bytes, and 8192 current/archive filenames. Under pressure it deletes
the least recently written historical unit's current file and archives. A unit
is eligible only when it has no open or failed journal file owner; loaded-unit
counter protection does not pin on-disk history. A temporary name reservation
prevents a new writer racing deletion. Active/uncertain file ownership is never
evicted to make space. If no eligible history exists, new output is drained and
dropped with visible loss/storage errors until capacity becomes available.

The initial history index is lazy and reads at most 16,384 directory entries;
it retains at most 8192 canonical filenames. Excess historical files, nonregular
journal paths or enumeration errors reject writes visibly and leave control
available. Repair the directory and retry; failed indexing retries no more often
than once per second. Existing over-budget history is counted before admitting
new bytes. Unrelated filenames are untouched and outside the quota. External
writers or files exceeding the budget before startup may require operator
cleanup; this is a journal admission limit, not a filesystem quota.
Standalone journal callers must use a reversible unit filename; ambiguous `.`
and `..` names are rejected. Normal managed unit names are unaffected.

Deletion uses the opened journal directory as its boundary. Each successful
delete updates accounting once; a sharing/access failure preserves remaining
files for retry. Indexing/deletion use one retained caller slot, perform no I/O
under store/queue metadata locks, and do not block independent file sync workers.
The byte budget includes pending buffers and interrupted-tail repair, with
rotation accounting updated only after each successful native step. Retention
is not an atomic multi-file transaction across crash or power loss. It does not
make filesystem I/O latency bounded.

Per-unit rotation keeps the current file and three archives, rotating before a
record would exceed the 10 MiB current-file limit (one oversized record may exceed
that limit). Close, archive deletion/rename and replacement-open failures report
storage errors. Rotation stops at the failed step and retains that progress for
retry; it does not repeat completed shifts and silently evict more history.
Capture cleanup remains pending while rotation cannot finish. Output rejected
during that failure contributes to loss counters. Release blocking file handles
or repair storage, then retry cleanup; future output resumes after recovery.
Rotation progress is in-memory, not a transactional on-disk manifest. This does
not promise atomic multi-file rotation across daemon crash or power loss.

### Immutable decision snapshots

`winctl snapshot` (also `--user`) prints a JSON copy of one manager's accepted
unit states and active operations, captured together under its decision lock.
It includes manager identity, capture sequence/time, machine counts, configuration
and invocation identities, owned PIDs, cleanup classes and operation IDs. Each
unit also carries its accepted `error` and `reason`, matching unit status for
that invocation/revision. These diagnostics persist after an operation leaves
the active list. `pendingCleanup` remains separate: failure does not imply that
owned resources have been released. Sequence
orders captures within that manager lifetime; it is not a lifecycle revision.
Later completions and reloads cannot alter a published result, and editing the
returned data cannot mutate manager state.

System control also includes `userHost`: accepted instances, cleanup/recovery,
session mappings and pending admission requests, policy revisions, linger state
and native-work counts. Capture holds the manager lock and then the user-host
lock in a fixed order, so machine user counts and ownership come from the same
decision point. User-manager endpoints omit this system-owned section.
Each user-manager attempt has a host-scoped `instanceId` and captured admission/
linger revisions. Failed cleanup retains that identity and PID; a replacement
gets a new ID. The host nonce distinguishes process lifetimes. These optional
fields also appear in ordinary user-instance/recovery status.

`userHost.sessionFailures` also reports completed failures before identity
admission: `token-profile` lookup, invalid token `identity`, or an
`admission-probe` failure. Each entry identifies the Windows session and carries
the native SID only when a valid token supplied it. These records grant no
admission and do not count as user managers. Successful retry, logoff, removal
by authoritative session enumeration, changed admission policy and shutdown
clear obsolete errors; delayed results from an older request or policy cannot
restore them. The latest completed failure remains visible while a retry runs.
Up to 128 details are returned in session-ID order, each capped at 256 UTF-8
bytes. `omittedSessionFailures` reports any additional retained failures.

Snapshot performs no native queries or worker dispatch. It includes accepted
native-proxy inactivity and observation errors, plus the pending query count.
It excludes fresh journal, timer-engine and native-proxy observations; ordinary
status commands provide those independent views. Its armed revision covers the timer or
watch arm accepted in the manager record. Completed operation
history remains available through `operation ID`. A snapshot exceeding 1024 units,
128 active operations or 512 KiB fails explicitly; it never truncates the
ownership/operation view into apparent success. Use individual status/operation
queries above those bounds. User-host input additionally allows at most 128
users with a manager, 128 linger records, 4096 entries in each accepted-session, pending-request
and observed-session map, and eight native-work slots. All user-host text is
included in the same 512 KiB response allowance.
Snapshot captures do not retain additional history in the manager.

User-native work has four ordinary admission slots and one reserved slot each
for session reconciliation, admission-policy refresh, linger scanning and explicit
`disable-linger` revocation. Enable/logon work cannot consume the revocation slot;
a second concurrent revocation receives `busy`. Native admission overload keeps
the RPC `busy` code so callers can retry it. Accepted revocation lookup/persistence
remains tracked through shutdown even before its SID is known. Shared store I/O
is still serialized; a reserved slot cannot interrupt a blocked filesystem or
account lookup call. Existing per-instance cleanup ownership remains separate.

The cleanup of user managers that are no longer wanted has four workers and a queue
with one entry per manager, that is per user and level. Repeated sign-outs do not add
entries.

Accepted stop and restart invalidate pending activation and suppress recovery for
their complete captured stop scope before dispatching ordered teardown workers.
Plan validation and capacity rejection happen before this change in eligibility. Manager shutdown/close also cancels accepted starts and
restarts. Already accepted stops retain their own bounded cleanup lifetime, and
shutdown can join their pending native calls. Durable history, coordinator-wide cancellation coverage and the remaining
migration stay open.

The protocol keeps its current version. IDs and deadline/cancellation metadata are optional JSON additions, and
`operation` is a new method. Existing methods retain their response shape; transport overload adds the
`busy` error code. Older servers reject the new query with `method-not-found`; the CLI
reports that failure rather than pretending that history is available. Queries
use the same authenticated manager pipe and authorization as other unit verbs.

## Control transport capacity

Development builds bound each serving endpoint to 128 accepted connections,
64 ordinary handlers, eight stop/disable-linger/cancel-operation/maintenance handlers,
and eight diagnostic handlers (status, snapshot, operation, list-units,
list-timers, capabilities and unit-of-process). These budgets are per
endpoint, separate from manager transaction budgets. Embedders can use
`protocol.ServeWithLimits`; the daemon uses the defaults. The standalone
`ServeConn` helper assumes an already-admitted connection and adds no limits.

Authenticated requests beyond their handler class receive `busy` before the
manager handler runs, so rejection does not create an operation or change unit
state. Stop and diagnostic slots cannot be consumed by ordinary requests.
Accepted handlers finish without acquiring another transport slot, and manager
shutdown bypasses transport admission. Slots remain occupied until handlers
actually return, even after a client disconnects.

At the hard connection cap, new connections close without a protocol response.
Idle or incomplete requests have a 30-second read deadline; response writes have
a five-second deadline. Neither deadline limits handler execution. Persistent
clients must reconnect after idle expiry. Authentication/native calls that stall
still retain their connection slots; deadlines do not forcibly terminate them.
Raw connections can therefore exhaust the hard cap even when reserved handler
slots are free. These bounds limit resource growth and isolate handler classes;
they do not guarantee remote stop access under connection-flood overload.

Each unit notification listener separately admits at most 64 connections,
including idle readers and clients waiting for the acceptance banner. Extra
connections close before PID authorization and receive no banner; `notify.Send`
reports an acceptance error, and callers may retry within their deadline.
The connection keeps its slot until its reader and close finish. Releasing a
slot permits new notifications; cancellation closes and joins accepted readers.
The existing `NotifyAccess` checks still apply to every admitted connection.

Reload constructs candidate dependency graphs outside the lifecycle mutex and
rechecks ownership before accepting them. If concurrent lifecycle changes
invalidate three consecutive candidates, daemon-reload returns `busy`; retry the
command. This rejection leaves the accepted graph and configuration revision
unchanged. Enable/disable planning also allows lifecycle work to continue while
configuration changes remain serialized.

## Configuration problems

When a manager starts, one bad unit file does not keep the others from starting
(from 0.6.3; before, nothing started). The first load treats units as follows:

| Problem | Result |
| --- | --- |
| The file does not parse or has an invalid value | Left out; `LoadState=error` |
| `After`/`Before` form a cycle | Every unit in the cycle is left out; `LoadState=error` |
| `Requires` or `BindsTo` names a unit that is missing, left out or itself unable to start | Loaded, not started at boot |
| A timer or watch activates a service that is missing, left out or unable to start | Started and reported; each activation fails until the service can start |
| `Wants` or `After` names such a unit | Starts normally |
| A file that replaces a built-in target is bad | The built-in target is used |

If `default.target` itself requires a missing unit, nothing is started at boot.

`winctl status` then shows `State: degraded` and a `ConfigIssue` line with the
reason for each unit; at most 128 are listed. `list-units` shows the reason in
the description column, and `status UNIT` works for a unit that was left out and
exits 3. Other commands for such a unit fail with the same reason. Up to 16
units are also recorded in the daemon log and the Application log, followed by
one record with the number of the rest.

To repair, correct the file, run `winctl daemon-reload` and start the unit; it
does not start by itself.

A reload while the manager runs is different: it accepts the whole directory or
nothing. An invalid file or a cycle rejects it, `daemon-reload` exits 1 with
"Reload rejected. Previous configuration retained.", and `winctl status` shows
`degraded` with a `ConfigError` line until a reload is accepted. A unit that
requires a missing one does not reject a reload. It is loaded and listed as a
`ConfigIssue`, so files can be added one at a time.

A user manager follows the same rules for its own units.

## Explicit cancellation

`winctl cancel OPERATION_ID` (`cancel-operation` RPC), from 0.3.0, uses
the same authenticated system/user pipe as operation queries. It cancels
unfinished start/restart work. Successfully completed members remain running,
matching deadline expiry and partial-start failure; shared start callers all
receive the same cancellation outcome. No dependency rollback is performed.

For example, if db.service started successfully and web.service is still waiting
for readiness, cancel cleans up the unfinished web invocation and leaves db
running. Cancel during restart teardown prevents its subsequent start phase;
ongoing native cleanup stays owned and may still need an explicit stop retry.
Accepted explicit stop operations reject cancellation and keep their cleanup
budget. Completed operations return their unchanged outcome, and repeated
cancellation preserves the first cancellation reason.

The response is a copy of the current operation record. Running with a
CancellationReason means cancellation was requested and cleanup may remain;
it does not confirm termination. Late native creations remain tracked and cleaned
up. Use `operation` and unit status to inspect completion/uncertainty. Exit codes
match `operation`: 0 succeeded, 3 running, 1 failed or RPC error, 2 invalid usage,
and 4 unknown/evicted ID. During the short completion-publication boundary,
cancel can return busy; query or retry. Older servers return method-not-found.
Cancellation uses the reserved stop handler budget and allocates no worker.

## Bound dependency stops

An accepted managed-process exit, watchdog/readiness failure, or inactive/failed
start outcome stops active/activating `BindsTo` dependents. Recovery/start-limit
transitions and watch/timer re-arm failures use the same path. The stop scope also
includes their reverse Requires/BindsTo/PartOf members, with reverse ordering.
Requires or PartOf alone do not propagate an unexpected peer exit. Existing
invocations retain their dependency policy across reload/removal.

Explicit stop, restart teardown and shutdown also plan from retained invocation
membership and ordering. Reloading away `PartOf`, `Requires` or `BindsTo` cannot
remove a running invocation from its original stop scope. A restart's new launch
phase uses the accepted replacement configuration. Stopped, fully released
records use current definitions when planning a later operation.

The outcome of a stop names every unit that failed to stop, not only the one that
was asked for. A restart starts the units again even if a dependent failed to
stop, and then reports it. Cancelling a restart while a dependent is still
stopping leaves the units that did stop `inactive`.

### Stop order conflicts

Running invocations keep the ordering they started with, so after a reload that
reverses `After` between two units, the next stop can hold both orders. Such a
stop is not refused (up to 0.6.2 it was, and a shutdown then ran no `ExecStop` at
all). Every unit in its scope stops, and only the waits that contradict each
other are left out: explicit `After`/`Before` is kept before the default that
dependents stop before what they require. Each such stop records one
`configuration.warning` with the two units and the number of waits left out. The
conflict ends once both units run with the new definition.

A target with `After` a unit that is `PartOf` that target contradicts itself:
the member should stop after the target and before it. The target then stops
first, and every stop and restart records the warning. Remove the `After` to end
that, unless the target must wait for the member at start.

### Bound stop scope

The complete captured scope suppresses recovery before native teardown. One
owned worker and at most one pending intent per managed name reserve progress
independently of client stop slots. Each batch uses an accepted stop-operation
deadline and reports `origin=dependency`; record/generation/stop-epoch checks
discard superseded work. Close joins the worker. Failed cleanup remains visible
and retryable through stop. This does not interrupt a blocked native operation.

The peer's own restart policy remains effective unless a dependency cycle puts
it in the captured stop scope. Restarting a peer does not automatically restart
its stopped dependents. Combined `BindsTo` and `After` require the peer to be
active before launching: a successful repeatable oneshot that is already inactive
does not satisfy that condition.

Active native proxies are observed in the background with a one-second polling
interval, at most four outstanding queries, and rotating name order. A confirmed
SCM stopped state or ready/disabled task with no running instances publishes
inactivity and stops bound dependents using their captured policy. Native recovery
remains with SCM/Task Scheduler; this observation does not restart the proxy or its
dependents. Paused/pending SCM states, queued tasks and query failures do not prove
termination. Missing/inaccessible targets remain unknown and require diagnosis.

`nativeObservationError` retains up to 4096 bytes per unit and clears on successful
observation or a new invocation. Machine `nativeProbes` counts outstanding queries.
Queries run outside decision locks and command slots; a blocked query does not
block another while capacity remains. Four blocked native calls suspend further
observations without creating additional workers. The one-second interval is not
a deadline guarantee. Stop/reload invalidate late results; close retains and joins
unfinished queries, returning a deadline error when they cannot finish in time.

## Global maintenance

Development builds provide an administrator-only system-manager command:

```powershell
winctl maintenance --timeout 180s
winctl status
```

The default and maximum aggregate deadline is 180 seconds; the CLI accepts
durations from 1ms through 180s. The `maintenance` RPC accepts `timeoutMS`, with
zero selecting the default. It closes system/user admission together, cancels
activation/restart work, stops owned workloads, and drains tracked token,
configuration, native-control and journal cleanup. Status and other diagnostics
remain available. `--user` is rejected; owning a user pipe does not authorize
global maintenance. Older servers without the required endpoint or RPC fail;
missing support is never treated as successful quiescence.

The CLI uses the dedicated `\\.\pipe\winunitd\maintenance` endpoint with the
same protected administrator/SYSTEM DACL and server-identity verification as
system control. Its eight connection slots are independent of ordinary control;
it permits only maintenance, with four concurrent request slots and five-second
idle-read/write timeouts. Both listeners must open before SCM readiness. Failure
of either listener cancels both serving loops. Saturating ordinary connections
cannot consume maintenance capacity. Saturating the maintenance endpoint itself
can still cause transport failure or busy responses; its limits are not a denial
of service guarantee against an administrator. Status and unit commands continue
to use ordinary control. The CLI does not fall back to its saturated transport.

The accepted attempt owns its deadline independently of the requesting
connection. Disconnecting does not cancel it. Concurrent requests join the same
attempt without changing its deadline. Machine status exposes `maintenance`
with `quiescing`, `failed`, or `quiesced`, start/deadline timestamps, and the last
attempt's error. After failure, another maintenance request retries retained work
with a new deadline. Pending native calls remain owned and are joined, not
duplicated. The CLI exits 0 only after an explicit `quiesced` result, 1 for
incomplete work or transport/protocol failure, and 2 for invalid usage.

Admission stays closed after success or failure. Restart the manager process to
resume enabled workloads; there is no in-process resume command. Manually started,
non-enabled units are not promised restoration. Maintenance does not rewrite
enable records or roll back configuration mutations admitted before the barrier.

`quiesced` confirms workload/resource cleanup while the broker and control pipe
remain running. Before replacing broker binaries, servicing must also stop the
SCM service and confirm its process has exited. A failed or missing maintenance
confirmation must abort replacement. This command is the runtime primitive.
The product MSI calls it, then waits up to 180 seconds for service stop and
process exit, before replacing files. Native qualification of that transaction
remains a release gate.

Maintenance uses its own protected endpoint and bounded connection/handler
capacity. Ordinary control-pipe saturation cannot consume those slots; saturation
or failure of the maintenance endpoint itself can still reject a new request.

### Admission hold

A system manager whose build is below the
[compatibility floor](INSTALLATION.md#compatibility-floor), or that cannot
trust the floor record, starts with admission held for its whole lifetime.
Machine status and snapshot report the reason as `admissionHold`, and the
daemon log records `daemon.admission-held` with a short summary; the Windows
Application log has no event for it yet. Start, restart, boot, timer, watch,
and recovery activations fail with `admission is held:` and the reason. The
broker launches no user managers, and `enable-linger` is refused rather than
recorded for later. Status, stop, disable, `disable-linger`, reload, verify,
and maintenance stay available. Restart the manager after restoring a compatible
build or changing the floor. The hold covers the system manager and the user
managers it brokers; a user manager started directly with
`winunitd --user-manager` is outside the floor's scope. `winctl levels` cannot tell the
state of a level during a hold. A floor raise is
written only while the system manager is stopped; see
[enforcement](INSTALLATION.md#enforcement).

## How a user manager stops

The system manager asks a user manager to stop, and terminates it only when that
takes too long. This applies to a stop of the service, a Windows shutdown,
`winctl maintenance`, a sign-out, `disable-linger` and a withdrawn grant of a
[level](USER-LEVELS.md). The user's units then stop as they do under the system manager:
`ExecStop=` runs, and their logs are completed.

A user manager has 30 seconds, of which 25 are for its units. What is left after
that is terminated. A shutdown and `winctl maintenance` ask all user managers at
once, beside the stop of the system units, so together they take no longer than
one. Until a manager has ended, `winctl levels` shows its level as `stopping`.

- **A forced end is recorded** as `daemon.stop-failed` and event 1005: `user manager
  <SID> (<level>) did not stop within 30s; terminated`. It does not make a stop of the
  service or `winctl maintenance` fail. A process that cannot be confirmed to have
  ended does.
- **At a sign-out** Windows ends the processes of the session itself, those of the
  levels `session` and `session-admin`. In lab runs the
  user manager was gone before it could be asked, so do not count on `ExecStop=`
  there. The same goes for a signed-in user during a Windows shutdown, because Windows
  signs users out first; a stop of the service or `winctl maintenance` before the
  restart does run it. A `background` manager is not in the session. A sign-out stops
  it only when it [runs on that sign-in](#headless-user-managers), and then in the
  normal way, with `ExecStop=`.
- **A sign-in while the previous manager stops** gets its own manager within about
  ten seconds after that.
- **`winctl disable-linger`** answers once the manager has stopped, which can take
  up to 40 seconds.
- The request is an event that belongs to SYSTEM and that only SYSTEM can set. If
  another program has taken its name, the manager is terminated without being
  asked, and that is recorded. The same goes for a manager started by hand with
  `winunitd --user-manager`, which has no such event and ends with its console.

During an upgrade the installed version stops the user managers. Version 0.6.4 and
earlier terminate them.

## Headless user managers

This section is about the [level](USER-LEVELS.md) `background`: the manager of a
lingering user. It runs in session zero. The profile lifetime belongs
to Windows through CreateProcessWithTokenW(LOGON_WITH_PROFILE), so abrupt broker
death does not leave a manually loaded profile reference. The manager obtains its
environment from that profile and selects the profile working directory after
startup. S4U does not supply cached outbound credentials; optional credential-store
modes remain outside the qualified release contract.

What a lingering user's services can reach without anyone signed in was
measured for local accounts ([R4 evidence](R4-EVIDENCE.md#headless-linger-and-credential-limits)).
Loopback networking works. A network share needs credentials the service
supplies itself, such as a user and password given to `net use`; the user's
own logon credentials and Credential Manager entries are not used. DPAPI
`CurrentUser`, Credential Manager and EFS do not work. DPAPI and reading EFS
files may appear to work while the user is signed in, because Windows caches
the user's keys, so a service must not depend on them. After a lingering
service has attempted EFS, Windows can keep the user's registry hive loaded
after `disable-linger` until the next reboot.

Domain accounts behave the same, measured on a lab domain
([R4 evidence](R4-EVIDENCE.md#domain-accounts-and-roaming-profiles)). Their
headless logon needs a domain controller. If none is reachable, for example at
boot on a machine away from the network, `winctl levels` shows `background` waiting
with the S4U error, and the broker retries until a domain controller answers. If
the user is signed in meanwhile, the manager starts on a copy of that sign-in, with
the account's full rights and still in session zero. At the sign-out it is stopped,
with `ExecStop=`, and S4U is tried again.
A share in the domain also needs credentials the service supplies itself.
A `User=` system unit of a domain account has the same dependency unless it
sets `UserLogon=session-or-s4u`, which starts it with the token of the
account's signed-in session, also from cached credentials, and stops it when
that session signs out ([session logon](UNIT-REFERENCE.md#session-logon)).

While a headless manager holds a roaming profile, Windows treats the profile as
local on that machine: sign-ins beside the manager neither download nor upload
it. Changes stay on the machine. In the lab run they uploaded at the first
ordinary sign-out after linger was disabled and the profile had unloaded,
subject to Windows' usual synchronization rules. Settings changed on other
machines in the meantime can be overwritten, the registry hive in particular,
because it roams as one file. Keep linger to users without roaming profiles or
to machines they use alone. Microsoft Entra (cloud) accounts are not tested
and are outside supported claims.

A lingering user who is also admitted has two managers while signed in, `background`
and `session`, each with units of its own. Enabling linger starts the first beside the
second. A sign-out ends the second, and the first only while it runs on that sign-in.

A separate SYSTEM process, `winunitd-helper.exe`, holds a private
window station and desktop restricted to SYSTEM and the target SID. It is an
owned process under the broker job, and never starts a user manager itself.
The broker keeps helper cleanup and the bounded readiness read until they finish.
The helper's internal command-line mode is not an operator startup interface.
Existing station names are rejected instead of reusing their permissions.

Lingering users start independently of each other, up to four at a time. A logon
that hangs, for example without a domain controller, holds up nobody else.

Headless launch requires a session-zero SYSTEM broker in its verified root job.
The suspended user process must inherit that job and join its dedicated job
before resuming. Interactive managers continue to use WTS tokens and Windows'
interactive profile ownership.

System status includes `userLevels`, the state of every
[level](USER-LEVELS.md#state-files) of each user, and `userInstances` with at most one
entry per user, for the manager that `winctl --user` without `--level` reaches: the
user-host's last accepted state, launch mode, session ID, manager PID, and current
interactive session count. The mode is `interactive` for `session`. For `background` it is
`headless-s4u`, `headless-session` on a borrowed sign-in, whose session is then the
session ID, or the experimental `headless-store-uri`. These copied decisions are
updated by reconciliation; they are not a fresh kernel liveness query. PID/session observations do not authorize
process termination. Recovery entries retain their retry/error diagnostics.

Linger decisions and counts use the last validated record snapshot. Filesystem
scans and mutations are serialized outside the decision lock and remain tracked
through shutdown. `lingerState` is `pending` before the initial scan, `ready`
after a valid scan, or `degraded` with `lingerError` after a failed observation.
Invalid or unreadable records lose cached authority; reconciliation requests
cleanup of the `background` manager. A `session` manager is not affected.
Records are limited to 64 KiB each, 128 grants, and 4096 directory entries.
An oversized directory is rejected as a whole. External edits take effect on
the next reconciliation; successful control mutations update the snapshot before
returning. `enable-linger` and `disable-linger` are refused, with the reason, while the
[list of the upgrade](USER-LEVELS.md#the-upgrade-to-070) cannot be made or read.
A token obtained for a superseded grant cannot start a manager.

A later logon does not replace a running `background` manager, also when that one
runs on S4U and the logon would offer more. A new start selects a fresh suitable
token.

## Timer delivery and clock domains

`OnBootSec` measures elapsed time since machine boot; `OnStartupSec` measures
elapsed time since this manager started. Adjusting the wall clock does not
consume either delay. Windows uses uptime that includes sleep and hibernation;
see [Windows time](https://learn.microsoft.com/en-us/windows/win32/sysinfo/windows-time).
`OnCalendar` uses civil time, and `OnUnitActiveSec` uses the last successful start
of the target unit, whoever started it and also when that was before the timer was
started. Clock-change/resume notifications reconcile these wall deadlines; the
scheduler also polls as a fallback.

`OnBootSec` runs its target once per Windows boot. A restart of the service or the
timer, or another delay in its file, does not repeat that run. A run that failed,
or that a condition such as `RequiresInteractiveSession=` skipped, does not count,
so the next start of the timer runs it again. `OnStartupSec` counts again whenever
the timer is started. A run at any trigger, also a retried one, covers the boot and
startup delays that have passed by then.

After the clock was set back by at most 24 hours, a calendar time that has already
run does not run a second time. With a larger correction the date of that run
counts as wrong, and the calendar starts anew.

A timer can combine relative and wall triggers. Each retains its own clock
basis: moving the wall clock across the displayed projection of a relative
deadline cannot fire it early. A due wall trigger can activate the target while
the relative delay remains pending; the later elapsed relative trigger remains
eligible. Simultaneously due triggers coalesce into one activation. Recorded
scheduled time identifies the due source rather than an obsolete projection.
The existing start contract coalesces activation of an already active service.

Calendar expressions use the manager's local timezone. A requested civil time
inside a spring-forward gap moves to the first valid instant after that gap on
the same date. A repeated time during rollback uses its first occurrence,
including offset changes shorter than one hour. Reconciliation does not deliver
the second copy; the next matching civil date remains eligible. Persistent
catch-up and interrupted-attempt recovery retain the rules below. A new timer with
`Persistent=yes` also catches up its first time, counted from when it was first
started.

## Failed timer activations

When the target of a timer cannot be started, the timer stays active and goes on
with its next time. `winctl status TIMER` and `winctl list-timers` show the time and
the reason of the last failed activation (`timerLastFailure` and
`timerLastFailureAt` in JSON), and the log of the timer gets a line `activation of
UNIT failed: REASON`. The next successful activation clears it, and so does a stop
of the timer.

A timer with only `OnUnitActiveSec=` has no next time after a failed run, because
that time counts from a successful start. It goes on once its unit has started.

`winctl verify` reports `missing unit UNIT` for a timer whose target does not exist.
A reload accepts such a timer; its target can be added later.

## Timer storage work

Timer arms load persisted state asynchronously. Status and `list-timers` report
storage as `loading`, `ready`, or `failed`; a timer cannot dispatch until its
state is loaded. One reserved loader serves at most 1024 armed timers, with at
most one indexed heap deadline per arm. Reschedule/disarm removes the previous
entry immediately, so repeated activity cannot accumulate stale deadlines. The 32
callback slots include pre-dispatch persistence and completion writes. Storage
calls are serialized outside the scheduler and manager decision locks, and all
shutdown callers join accepted storage work.

One reserved calendar worker computes deadlines outside decision locks. Each arm
coalesces pending changes; stale arm or clock generations cannot publish results.
Timers accept at most 64 `OnCalendar` expressions. Schedule status is `planning`
until a deadline is accepted, `ready` after calculation, `waiting` during storage
load, or `failed` after a storage error. While planning, Next is absent; status
reads copy accepted state without doing calendar searches. Relative-only timers
and admission retries remain independent of the calendar worker. Shutdown joins
accepted calculations.

An occurrence is written before dispatch. A failed read or write suspends further
dispatch for that arm and exposes the storage error. Repair the storage problem
and stop/start the timer to reload its state. Complete files replace previous
state only after write, flush and close succeed. State is bounded to 16 KiB and
uses version 2; legacy unversioned and version 1 timestamps are read and upgraded on the next
save. Unsupported versions, malformed JSON and invalid timestamps fail visibly.

Replacement uses a same-directory temporary file. Windows requests immediate
`MoveFileExW` replacement with `MOVEFILE_WRITE_THROUGH`, without cross-volume
copy fallback; Unix also syncs the parent directory after rename. Every write,
flush, close and replacement error suspends dispatch. If replacement completed
but its acknowledgement failed, the complete new record can remain on disk;
repair/rearm reloads it and retains any pending activation identity. No fallback
truncates the destination. Normal failed writes remove their temporary files;
process death can leave an uncommitted `.timer-*` file, which readers ignore.

The Windows contract follows [MoveFileExW](https://learn.microsoft.com/en-us/windows/win32/api/winbase/nf-winbase-movefileexw).
[Go Rename](https://pkg.go.dev/os#Rename) alone does not promise atomic behavior
on Windows. Native process-crash and sharing-violation tests qualify complete
record recovery on the tested local filesystem. They do not establish universal
power-loss durability for storage controllers, network shares or other filesystems.

Persistent calendar timers write a pending activation ID, target and timestamps
before dispatch, then record activation success or failure. An interrupted
pending record is retried once on the next arm with the same ID. The retry
coalesces calendar occurrences missed through its dispatch time. A completed
result is not replayed; admission overload retains the same pending intent.
Activation success means the start request completed, not that a long-running
workload later exited successfully. Status and timer lists expose this record.

A crash after execution but before its result becomes durable can cause duplicate
execution. These workloads must be idempotent. A pending record whose target or
persistent-calendar mode no longer matches configuration suspends dispatch;
restore the matching configuration or explicitly remove the stopped timer's
state to discard that intent. Stop/disarm prevents further dispatch in the current
arm; a later explicit arm can recover its pending intent.

Older version 1 readers reject version 2 state. Preserve state backups for any
downgrade to an older reader; installer rollback qualification remains R6 work.
Aggregate decision snapshots remain separate R2/R5 work.
