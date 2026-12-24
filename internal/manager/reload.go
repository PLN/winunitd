package manager

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"

	"github.com/PLN/winunitd/internal/core"
	"github.com/PLN/winunitd/internal/journal"
	"github.com/PLN/winunitd/internal/protocol"
	"github.com/PLN/winunitd/internal/unit"
)

const (
	maxManagedUnits         = journal.MaxRetainedNames // includes builtins and retained removed definitions
	maxConfigurationEntries = 4096
	maxReloadErrors         = 128
	maxReloadErrorBytes     = 128 << 10
)

// Reload reparses unit files and rebuilds the graph. Live processes and
// in-flight lifecycle operations retain their runtime record even if the
// configuration disappears. Parse and directory reads happen outside m.mu;
// graph construction uses a captured retention set outside m.mu. Publication
// validates that set before swapping the graph and runtime records.
//
// The first load of a manager has no previous configuration to fall back on.
// It leaves out unit files that are wrong and accepts the rest, so that they
// start at boot. Every later reload is accepted or rejected as a whole.
func (m *Manager) Reload() (*protocol.DaemonReloadResult, error) {
	return m.reloadWithBuilder(core.Build)
}

// The builder is pure graph planning; it must not mutate accepted definitions.
func (m *Manager) reloadWithBuilder(build func([]*unit.Unit) (*core.Graph, error)) (*protocol.DaemonReloadResult, error) {
	m.configMu.Lock()
	defer m.configMu.Unlock()
	finish, err := m.beginConfigWork()
	if err != nil {
		return nil, err
	}
	defer finish()
	first := !m.loadAttempted
	m.loadAttempted = true
	if first && m.cfg.PreviousCrash != "" {
		// After the warnings of this load, which could push it out of the status.
		defer m.RecordDaemonEvent(journal.DaemonEvent{Code: journal.DaemonEventStopFailed, Reason: m.cfg.PreviousCrash})
	}
	reject := func(err error) (*protocol.DaemonReloadResult, error) {
		m.rejectConfig(err.Error())
		return nil, protocol.ErrFailed(err.Error())
	}
	loaded, skipped, result, err := m.parseUnitDir()
	if err != nil {
		return reject(err)
	}
	m.mu.Lock()
	result.ConfigRevision = m.configRevision
	m.mu.Unlock()
	// A reload candidate is accepted as a whole. An invalid file is not a
	// removal, and valid neighbours must not become visible without it.
	if len(result.Errors) != 0 && !first {
		m.rejectConfig(rejectedReason(skipped))
		return result, nil
	}
	if first {
		loaded, result.Cycle, err = dropOrderingCycles(loaded, m.cfg.UserScope, skipped)
		if err != nil {
			return reject(err)
		}
	}

	loaded = mergeBuiltins(loaded, m.cfg.UserScope)
	links, err := m.readEnabledLinks()
	if err != nil {
		return reject(err)
	}
	accepted := make(map[string]bool, len(loaded))
	for _, u := range loaded {
		accepted[core.NormalizeName(u.Name)] = true
	}
	// Skipped names count too: they fit again once their files are corrected.
	journalNames := sortedNames(accepted)
	for name, s := range skipped {
		if accepted[name] {
			s.reason += "; the built-in target is used instead"
		} else {
			journalNames = append(journalNames, name)
		}
		s.enabled = len(enabledTargetsFrom(links, name)) > 0
		skipped[name] = s
	}
	if len(journalNames) > maxManagedUnits {
		return reject(errors.New("configuration exceeds 1024 units including builtins"))
	}
	unusable, idle := unusableUnits(loaded, skipped)
	// Lifecycle work continues during planning. Retry a bounded number of times
	// if ownership changed; never publish a graph missing newly retained units.
	for attempt := 0; attempt < 3; attempt++ {
		m.mu.Lock()
		snapshot := m.captureReloadOwnershipLocked(accepted)
		m.mu.Unlock()
		if len(journalNames)+len(snapshot.retained) > maxManagedUnits {
			return reject(errors.New("configuration exceeds 1024 units including retained ownership"))
		}
		graphUnits := append([]*unit.Unit(nil), loaded...)
		retainedNames := append([]string(nil), journalNames...)
		for _, u := range snapshot.retained {
			graphUnits = append(graphUnits, u)
			retainedNames = append(retainedNames, u.Name)
		}
		g, buildErr := build(withEnabledWants(graphUnits, links))
		var boot *core.Graph
		if buildErr == nil {
			boot, buildErr = buildBootGraph(g, loaded, unusable, links)
		}
		cycle := ""
		if buildErr == nil {
			if c := g.OrderingCycle(); c != nil {
				cycle = c.Error()
			}
		}
		m.mu.Lock()
		if m.closed {
			m.mu.Unlock()
			return nil, protocol.ErrFailed("manager is shutting down or closed")
		}
		if !m.reloadOwnershipCurrentLocked(accepted, snapshot) {
			m.mu.Unlock()
			continue
		}
		if buildErr != nil {
			m.mu.Unlock()
			return reject(buildErr)
		}
		if cycle != "" {
			result.Cycle = cycle
			m.mu.Unlock()
			m.rejectConfig("ordering cycle: " + cycle)
			return result, nil
		}
		if err := m.journal.RetainNames(retainedNames); err != nil {
			m.mu.Unlock()
			return reject(err)
		}
		known := make(map[string]string)
		for _, issue := range m.configIssuesLocked() {
			known[issue.Unit] = issue.Reason
		}
		dropped := m.replaceLocked(loaded, g, links)
		m.bootGraph, m.skipped, m.unusable, m.idle, m.configError = boot, skipped, unusable, idle, ""
		m.reloadSeq = m.daemonLog.Seq()
		issues := m.configIssuesLocked()
		result.ConfigRevision = m.configRevision
		m.mu.Unlock()
		m.recordConfigIssues(issues, known)
		var cleanupErr error
		for _, td := range dropped {
			if err := td.closeBlocking(); err != nil {
				cleanupErr = errors.Join(cleanupErr, err)
				m.mu.Lock()
				m.closePending = append(m.closePending, td)
				m.mu.Unlock()
			}
		}
		result.Loaded = len(loaded)
		if cleanupErr != nil {
			return result, protocol.ErrFailed("configuration reloaded, but removed units were not cleaned up: " + cleanupErr.Error())
		}
		return result, nil
	}
	return nil, &protocol.Error{Code: protocol.CodeBusy, Message: "configuration ownership changed during reload; retry"}
}

// parseUnitDir returns the valid units, and the files that are not by name.
func (m *Manager) parseUnitDir() ([]*unit.Unit, map[string]skippedUnit, *protocol.DaemonReloadResult, error) {
	unitsPath := m.cfg.UnitsDir()
	result := &protocol.DaemonReloadResult{}

	entries, err := readOptionalDirectory(unitsPath)
	if err != nil {
		return nil, nil, nil, err
	}

	var loaded []*unit.Unit
	skipped := make(map[string]skippedUnit)
	fileCount := 0
	errorBytes := 0
	diagnosticsTruncated := false
	addError := func(message string) {
		if diagnosticsTruncated {
			return
		}
		if len(result.Errors) >= maxReloadErrors || errorBytes+len(message) > maxReloadErrorBytes {
			result.Errors = append(result.Errors, "additional configuration errors omitted; correct these errors and retry")
			diagnosticsTruncated = true
			return
		}
		result.Errors = append(result.Errors, message)
		errorBytes += len(message)
	}
	seen := make(map[string]string, len(entries))
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if _, kerr := unit.KindFromName(name); kerr != nil {
			continue
		}
		fileCount++
		if fileCount > maxManagedUnits {
			return nil, nil, nil, errors.New("configuration exceeds 1024 unit files")
		}
		path := filepath.Join(unitsPath, name)
		rep := unit.VerifyPath(path)
		norm := core.NormalizeName(name)
		if prev, ok := seen[norm]; ok {
			message := fmt.Sprintf("duplicate unit %q (%s and %s)", norm, prev, path)
			addError(message)
			skipped[norm] = skippedUnit{path: prev, reason: cutText(message, maxConfigReasonBytes)}
			continue
		}
		seen[norm] = path
		problems := rep.Errors()
		if len(problems) == 0 {
			problems = m.scopeIssues(path, rep.Unit)
		}
		if len(problems) != 0 {
			for _, iss := range problems {
				addError(iss.String())
			}
			skipped[norm] = skippedFile(path, problems)
			continue
		}
		loaded = append(loaded, rep.Unit)
	}
	// Neither file of a duplicate name is used, but the first was parsed above.
	loaded = slices.DeleteFunc(loaded, func(u *unit.Unit) bool {
		_, bad := skipped[core.NormalizeName(u.Name)]
		return bad
	})
	return loaded, skipped, result, nil
}

// scopeIssues reports a valid unit that this kind of manager does not support.
func (m *Manager) scopeIssues(path string, u *unit.Unit) []unit.Issue {
	fail := func(message string) []unit.Issue {
		return []unit.Issue{{Path: path, Severity: unit.SeverityError, Message: message}}
	}
	switch {
	case u == nil:
		return fail("parse produced no unit")
	case m.cfg.UserScope && scmServiceName(u) != "":
		return fail("Type=scm is only supported in the system manager")
	case m.cfg.UserScope && scheduledTaskName(u) != "":
		return fail("Type=scheduled-task is only supported in the system manager")
	}
	issues := unit.UserScopeIssues(u, m.cfg.UserScope)
	issues = append(issues, unit.RegistryScopeIssues(u, m.cfg.UserScope)...)
	return append(issues, unit.EventLogScopeIssues(u, m.cfg.UserScope)...)
}

// A genuinely absent directory is an empty candidate. On Windows ReadDir on
// an existing regular file can also report a not-found error; do not mistake
// that unreadable configuration source for a valid removal of every entry.
func readOptionalDirectory(path string) ([]os.DirEntry, error) {
	return readConfigurationDirectory(path, maxConfigurationEntries)
}

func readConfigurationDirectory(path string, limit int) ([]os.DirEntry, error) {
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		if _, statErr := os.Stat(path); os.IsNotExist(statErr) {
			return nil, nil
		}
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	entries, err := f.ReadDir(limit + 1)
	if err == io.EOF {
		err = nil
	}
	if len(entries) > limit {
		return nil, fmt.Errorf("configuration directory exceeds remaining allowance of %d entries", limit)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	return entries, err
}

// retainWithoutConfig keeps stop routing available until ownership is resolved.
// Native proxies have no process handle; their last configuration still names
// the external service/task that Stop must address. Failed native starts can
// also leave an uncertain external outcome, so only Inactive permits removal.
// Caller holds m.mu.
func (rt *unitRuntime) retainWithoutConfig() bool {
	if (rt.capture != nil && !rt.capture.Complete()) || rt.proc != nil || rt.notify != nil || rt.hub != nil || rt.operations != 0 || rt.cleanupPending() {
		return true
	}
	return rt.nativeTarget() && rt.state != core.Inactive
}

// nativeTarget reports whether the unit stands for a service or a task that
// Windows runs.
func (rt *unitRuntime) nativeTarget() bool {
	u := rt.ownedUnit()
	return scmServiceName(u) != "" || scheduledTaskName(u) != ""
}
