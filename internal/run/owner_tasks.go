package run

import (
	"slices"

	"github.com/google/uuid"
)

// ownerTasks uses the immutable dispatch order as the index into a private
// slice while the task set matches the catalog. Expanded runs and checkpoints
// can have a different set of IDs and use byID instead.
type ownerTasks struct {
	order  map[uuid.UUID]int
	states []OwnerTaskState
	byID   map[uuid.UUID]*OwnerTaskState
}

func newOwnerTasks(topo RunTopology) ownerTasks {
	states := make([]OwnerTaskState, len(topo.Order))
	pending := func(id uuid.UUID) OwnerTaskState {
		degree := len(topo.Predecessors[id])
		return OwnerTaskState{Status: TaskStatusPending, Attempt: 1, indegree: degree, inReady: degree == 0}
	}
	for id, i := range topo.Order {
		// Order promises dispatch order, not necessarily contiguous or unique
		// ranks. An already initialized slot indicates a duplicate rank.
		if i < 0 || i >= len(states) || states[i].Status != "" {
			byID := make(map[uuid.UUID]*OwnerTaskState, len(states))
			idx := 0
			for taskID := range topo.Order {
				states[idx] = pending(taskID)
				byID[taskID] = &states[idx]
				idx++
			}
			return ownerTasks{byID: byID}
		}
		states[i] = pending(id)
	}
	return ownerTasks{order: topo.Order, states: states}
}

func (t *ownerTasks) get(id uuid.UUID) *OwnerTaskState {
	if t.byID != nil {
		return t.byID[id]
	}
	if i, ok := t.order[id]; ok {
		return &t.states[i]
	}
	return nil
}

func (t *ownerTasks) has(id uuid.UUID) bool {
	if t.byID != nil {
		_, ok := t.byID[id]
		return ok
	}
	_, ok := t.order[id]
	return ok
}

func (t *ownerTasks) count() int { return len(t.states) + len(t.byID) }

func (t *ownerTasks) all(yield func(uuid.UUID, *OwnerTaskState) bool) {
	for id, i := range t.order {
		if !yield(id, &t.states[i]) {
			return
		}
	}
	for id, task := range t.byID {
		if !yield(id, task) {
			return
		}
	}
}

// ExpandTask replaces a catalog task with independently keyed instances.
// Transfer pointers into the existing slice exactly once, before mutation.
func (t *ownerTasks) mutable() map[uuid.UUID]*OwnerTaskState {
	if t.byID == nil {
		byID := make(map[uuid.UUID]*OwnerTaskState, len(t.states))
		for id, i := range t.order {
			byID[id] = &t.states[i]
		}
		*t = ownerTasks{byID: byID}
	}
	return t.byID
}

func (t *ownerTasks) clone() ownerTasks {
	if t.byID == nil {
		return ownerTasks{order: t.order, states: slices.Clone(t.states)}
	}
	byID := make(map[uuid.UUID]*OwnerTaskState, len(t.byID))
	states := make([]OwnerTaskState, len(t.byID))
	i := 0
	for id, task := range t.byID {
		if task == nil {
			continue
		}
		states[i] = *task
		byID[id] = &states[i]
		i++
	}
	return ownerTasks{byID: byID}
}
