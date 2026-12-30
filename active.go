package validation

import (
	"errors"
	"sync"

	"galben.org/node/internal/block"
	"galben.org/node/internal/state"
)

// ErrNotActive reports a result that cannot be applied to the current view.
var ErrNotActive = errors.New("activation not reached or stale validation")

// Active serializes publication, not validation. History roots can be discarded
// independently of the complete headers. Retention never sets a fork-depth rule.
type Active struct {
	mu      sync.RWMutex
	current *state.View
	undo    map[uint64]*state.ChangeSet
	headers map[state.Hash]*block.Header
}

// NewActive starts at the genesis view.
func NewActive(genesis *state.View) (*Active, error) {
	if genesis == nil || genesis.Height() != 0 {
		return nil, state.ErrContext
	}
	h, ok := genesis.Header(0)
	if !ok {
		return nil, state.ErrContext
	}
	return &Active{current: genesis, undo: make(map[uint64]*state.ChangeSet), headers: map[state.Hash]*block.Header{genesis.Tip(): &h}}, nil
}

// Snapshot returns the current view. It is safe to keep and read.
func (a *Active) Snapshot() *state.View { a.mu.RLock(); defer a.mu.RUnlock(); return a.current }

// Header returns a copy of the header of any block applied so far.
func (a *Active) Header(hash state.Hash) (block.Header, bool) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	h, ok := a.headers[hash]
	if !ok {
		return block.Header{}, false
	}
	return *h, true
}

// ApplyBlock publishes the result of a validated block. The result must come
// from the current view, and its activation time must have been reached.
func (a *Active) ApplyBlock(r Result, now uint64) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if r.changes == nil || r.changes.Parent() != a.current {
		return ErrNotActive
	}
	next := r.changes.Result()
	h, ok := next.Header(next.Height())
	if !ok || now < h.ActivationTimestamp {
		return ErrNotActive
	}
	a.undo[next.Height()] = r.changes
	a.headers[next.Tip()] = &h
	a.current = next
	return nil
}

// RevertBlock restores the parent of the active tip. The caller names the tip
// that it expects, which detects a concurrent change.
func (a *Active) RevertBlock(expected state.Hash) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.current.Tip() != expected || a.current.Height() == 0 {
		return state.ErrParent
	}
	height := a.current.Height()
	c := a.undo[height]
	if c == nil {
		return state.ErrContext
	}
	prev, err := c.Revert(a.current)
	if err != nil {
		return err
	}
	delete(a.undo, height)
	a.current = prev
	return nil
}

// DropUndoThrough releases old local rollback roots. A deeper fork then
// needs reconstruction from the verified genesis state.
func (a *Active) DropUndoThrough(height uint64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for h := range a.undo {
		if h <= height {
			delete(a.undo, h)
		}
	}
}
