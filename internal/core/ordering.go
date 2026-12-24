package core

// OrderingCycleMembers returns every unit that is part of an ordering cycle,
// each with one unit of the same cycle that it waits for. OrderingCycle names
// a single cycle, which is not enough to know what to leave out: cycles can
// overlap. A unit that is only ordered after a cycle is not a member.
func (g *Graph) OrderingCycleMembers() map[string]string {
	members := make(map[string]string)
	if g == nil {
		return members
	}
	// Tarjan's strongly connected components over waitsFor.
	index := make(map[string]int, len(g.nodes))
	low := make(map[string]int, len(g.nodes))
	onStack := make(map[string]bool)
	var stack []string
	var visit func(name string)
	visit = func(name string) {
		index[name] = len(index) + 1
		low[name] = index[name]
		stack = append(stack, name)
		onStack[name] = true
		for _, dep := range g.nodes[name].waitsFor {
			if index[dep] == 0 {
				visit(dep)
				low[name] = min(low[name], low[dep])
			} else if onStack[dep] {
				low[name] = min(low[name], index[dep])
			}
		}
		if low[name] != index[name] {
			return
		}
		component := make(map[string]bool)
		for done := false; !done; {
			last := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			onStack[last] = false
			component[last] = true
			done = last == name
		}
		// A component of one unit yields no peer unless it waits for itself.
		for member := range component {
			for _, dep := range g.nodes[member].waitsFor {
				if component[dep] {
					members[member] = dep
					break
				}
			}
		}
	}
	for _, name := range g.Names() {
		if index[name] == 0 {
			visit(name)
		}
	}
	return members
}
