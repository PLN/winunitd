package manager

import "slices"

// Reserve native capacity before spawning; a slow earlier query does not delay
// later sessions when another place is available. It reports whether every
// session got its query.
func (h *UserHost) dispatchReconcileRequests(requests map[uint32]uint64) bool {
	ids := make([]uint32, 0, len(requests))
	for id := range requests {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	h.mu.Lock()
	cursor := h.lastReconcileSession
	h.mu.Unlock()
	start := 0
	for start < len(ids) && ids[start] <= cursor {
		start++
	}
	ids = append(append(make([]uint32, 0, len(ids)), ids[start:]...), ids[:start]...)
	started := h.dispatchNativeUserWork(len(ids), func(i int, work *userNativeWork, done func()) {
		id := ids[i]
		h.mu.Lock()
		h.lastReconcileSession = id
		h.mu.Unlock()
		go func() {
			defer done()
			h.queryAcceptedUserLogon(id, requests[id], work)
		}()
	})
	for _, id := range ids[started:] {
		h.finishSessionRequest(id, requests[id])
	}
	return started == len(ids)
}
