package manager

import (
	"fmt"
	"sort"
	"strings"

	"github.com/PLN/winunitd/internal/core"
	"github.com/PLN/winunitd/internal/journal"
	"github.com/PLN/winunitd/internal/protocol"
	"github.com/PLN/winunitd/internal/unit"
)

const (
	// maxConfigReasonBytes and maxConfigIssues keep status and list-units
	// within one RPC message, also when every one of 1024 unit files is wrong.
	maxConfigReasonBytes = 192
	maxConfigIssues      = 128
	// maxConfigWarnings is how many units one load records in the daemon log
	// before a single record counts the rest; its queue holds 32.
	maxConfigWarnings = 16
)

// skippedUnit is a unit file the first load left out of the graph.
type skippedUnit struct {
	path    string
	reason  string
	line    int
	enabled bool
}

func skippedFile(path string, issues []unit.Issue) skippedUnit {
	first := issues[0]
	reason := cutText(first.Message, maxConfigReasonBytes)
	if first.Line > 0 {
		reason += fmt.Sprintf(" at line %d", first.Line)
	}
	if more := len(issues) - 1; more > 0 {
		reason += " (and " + counted(more, "more error") + ")"
	}
	return skippedUnit{path: path, reason: reason, line: first.Line}
}

// dropOrderingCycles moves the unit files in an ordering cycle from files to
// skipped. It repeats because a dropped file can uncover the built-in target
// it replaced, with an order of its own. Built-in targets alone have no cycle.
func dropOrderingCycles(files []*unit.Unit, userScope bool, skipped map[string]skippedUnit) (kept []*unit.Unit, cycle string, err error) {
	for {
		g, err := core.Build(mergeBuiltins(files, userScope))
		if err != nil {
			return nil, "", err
		}
		members := g.OrderingCycleMembers()
		if len(members) == 0 {
			return files, cycle, nil
		}
		if cycle == "" {
			cycle = g.OrderingCycle().Error()
		}
		kept = nil
		for _, u := range files {
			name := core.NormalizeName(u.Name)
			if peer, ok := members[name]; ok {
				skipped[name] = skippedUnit{path: u.Path, reason: "ordering cycle with " + peer}
				continue
			}
			kept = append(kept, u)
		}
		if len(kept) == len(files) {
			return nil, "", fmt.Errorf("ordering cycle: %s", cycle)
		}
		files = kept
	}
}

// unusableUnits returns the loaded units that cannot run because a unit they
// need is absent, with the reason. They stay loaded; boot leaves them out.
// Idle are the timers and watches whose service cannot start. Boot arms them
// as before, so that they work once the service is repaired.
func unusableUnits(units []*unit.Unit, skipped map[string]skippedUnit) (unusable, idle map[string]string) {
	loaded := make(map[string]bool, len(units))
	for _, u := range units {
		loaded[core.NormalizeName(u.Name)] = true
	}
	unusable, idle = make(map[string]string), make(map[string]string)
	why := func(verb string, names []string) string {
		for _, name := range names {
			name = core.NormalizeName(name)
			_, bad := skipped[name]
			switch {
			case name == "":
			case !loaded[name] && bad:
				return verb + " " + name + ", which has a configuration error"
			case !loaded[name]:
				return verb + " missing " + name
			case unusable[name] != "":
				return verb + " " + name + ", which cannot start"
			}
		}
		return ""
	}
	for changed := true; changed; {
		changed = false
		for _, u := range units {
			name := core.NormalizeName(u.Name)
			if unusable[name] != "" {
				continue
			}
			reason := why("requires", u.Requires)
			if reason == "" {
				reason = why("binds to", u.BindsTo)
			}
			if reason != "" {
				unusable[name] = reason
				changed = true
			}
		}
	}
	for _, u := range units {
		name := core.NormalizeName(u.Name)
		if reason := why("activates", activatedUnits(u)); reason != "" && unusable[name] == "" {
			idle[name] = reason
		}
	}
	return unusable, idle
}

func activatedUnits(u *unit.Unit) []string {
	switch {
	case u.Kind == unit.KindTimer && u.Timer != nil:
		return []string{u.Timer.Unit}
	case u.Kind == unit.KindPath || u.Kind == unit.KindRegistry || u.Kind == unit.KindEventLog:
		return []string{unit.CompanionService(u.Name)}
	}
	return nil
}

// buildBootGraph is the graph boot plans against: without the unusable units,
// so a Wants= or enablement of one cannot fail the whole plan. Everything that
// requires an unusable unit is unusable itself, so only weak edges are lost.
// Removed units that the full graph keeps while they run are not in units.
func buildBootGraph(full *core.Graph, units []*unit.Unit, unusable map[string]string, links map[string][]string) (*core.Graph, error) {
	if len(unusable) == 0 && len(full.Names()) == len(units) {
		return full, nil
	}
	var usable []*unit.Unit
	for _, u := range units {
		if unusable[core.NormalizeName(u.Name)] == "" {
			usable = append(usable, u)
		}
	}
	return core.Build(withEnabledWants(usable, links))
}

// rejectConfig records why a load or reload was not accepted. The previous
// configuration, if any, stays in use.
func (m *Manager) rejectConfig(reason string) {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	text := "reload rejected"
	if m.configRevision == "" {
		text = "no units loaded"
	}
	m.configError = cutText(text+": "+reason, maxConfigReasonBytes)
	full := m.configError
	m.mu.Unlock()
	m.recordConfigWarning("", full, text+", see winctl status")
}

// rejectedReason summarizes a candidate that has bad unit files.
func rejectedReason(bad map[string]skippedUnit) string {
	names := sortedNames(bad)
	if len(names) == 0 {
		return "configuration error"
	}
	reason := names[0] + ": " + bad[names[0]].reason
	if more := len(names) - 1; more > 0 {
		reason += ", and " + counted(more, "more unit")
	}
	return reason
}

// configIssuesLocked lists every unit with a configuration problem by name.
func (m *Manager) configIssuesLocked() []protocol.ConfigIssue {
	issues := make([]protocol.ConfigIssue, 0, len(m.skipped)+len(m.unusable)+len(m.idle))
	for name, s := range m.skipped {
		issues = append(issues, protocol.ConfigIssue{Unit: name, Reason: s.reason})
	}
	for _, loaded := range []map[string]string{m.unusable, m.idle} {
		for name, reason := range loaded {
			issues = append(issues, protocol.ConfigIssue{Unit: name, Reason: reason})
		}
	}
	sort.Slice(issues, func(i, j int) bool { return issues[i].Unit < issues[j].Unit })
	return issues
}

func (m *Manager) configProblemLocked(name string) string {
	if s, ok := m.skipped[name]; ok {
		return s.reason
	}
	if reason := m.unusable[name]; reason != "" {
		return reason
	}
	return m.idle[name]
}

// skippedStatusLocked is the status row of a unit that has no runtime record.
func (m *Manager) skippedStatusLocked(name string) (protocol.UnitStatus, bool) {
	s, ok := m.skipped[name]
	if _, loaded := m.units[name]; !ok || loaded {
		return protocol.UnitStatus{}, false
	}
	kind, _ := unit.KindFromName(name)
	return protocol.UnitStatus{
		Name: name, Kind: string(kind), Path: s.path, Enabled: s.enabled,
		LoadState: "error", ActiveState: core.Failed.String(),
		Reason: core.ReasonConfiguration, Error: s.reason, ConfigError: s.reason,
	}, true
}

// notLoadedLocked explains why name has no runtime record.
func (m *Manager) notLoadedLocked(name string) error {
	if s, ok := m.skipped[name]; ok {
		return protocol.ErrFailed(fmt.Sprintf("unit %q is not loaded: %s; correct %s and run winctl daemon-reload", name, s.reason, s.path))
	}
	return protocol.ErrNotFound(name)
}

// recordConfigIssues writes the problems of an accepted load to the daemon log
// and the Windows event log. Those already known before it are not repeated.
func (m *Manager) recordConfigIssues(issues []protocol.ConfigIssue, skipped map[string]skippedUnit, before map[string]string) {
	recorded, left := 0, 0
	for _, issue := range issues {
		if before[issue.Unit] == issue.Reason {
			continue
		}
		if recorded == maxConfigWarnings {
			left++
			continue
		}
		recorded++
		fallback := "configuration error, see winctl status"
		if line := skipped[issue.Unit].line; line > 0 {
			fallback = fmt.Sprintf("configuration error at line %d, see winctl status", line)
		}
		m.recordConfigWarning(issue.Unit, issue.Reason, fallback)
	}
	if left > 0 {
		m.recordConfigWarning("", counted(left, "more unit")+" with a configuration problem, see winctl status", "")
	}
}

// warnStopConflict records that a stop plan ignored contradicting waits. The
// plan still stops every unit. Recording does not block, so m.mu may be held.
func (m *Manager) warnStopConflict(plan *core.Transaction) {
	c := plan.StopConflict()
	if c == nil {
		return
	}
	kind := "Requires/BindsTo/PartOf"
	if c.Ordering {
		kind = "After/Before"
	}
	text := fmt.Sprintf("stop order conflict with %s (%s), waits ignored in this stop: %d", c.Other, kind, c.Dropped)
	m.recordConfigWarning(c.Unit, text, "stop order conflict")
}

func (m *Manager) recordConfigWarning(name, reason, fallback string) {
	name = cutText(name, journal.MaxDaemonReasonBytes/2)
	m.RecordDaemonEvent(journal.DaemonEvent{
		Code: journal.DaemonEventConfigurationWarning, Unit: name,
		Reason: configWarningReason(name, reason, fallback),
	})
}

// configWarningReason fits a problem into the daemon log and event 1006. Both
// drop a text that is too long or looks like it quotes a unit file, and the
// event holds the unit name and the reason together. The fallback replaces a
// text they would drop, so that a record never lacks a reason.
func configWarningReason(name, reason, fallback string) string {
	room := journal.MaxDaemonReasonBytes
	prefix := ""
	if name != "" {
		prefix = name + " "
	}
	reason = cutText(reason, room-len(prefix))
	if _, ok := journal.PublicDetail(prefix + reason); ok {
		return reason
	}
	return fallback
}

// cutText shortens s to at most limit bytes of valid UTF-8.
func cutText(s string, limit int) string {
	s = strings.ToValidUTF8(s, "?")
	if len(s) <= limit {
		return s
	}
	const mark = " ..."
	return strings.ToValidUTF8(s[:limit-len(mark)], "") + mark
}

func counted(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

func sortedNames[V any](m map[string]V) []string {
	names := make([]string, 0, len(m))
	for name := range m {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}
