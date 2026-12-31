package validation

import (
	"bytes"
	"cmp"
	"errors"
	"math/big"
	"slices"
	"sync"
	"time"

	"galben.org/node/internal/block"
	"galben.org/node/internal/chain"
	"galben.org/node/internal/identity"
	"galben.org/node/internal/p2p"
	"galben.org/node/internal/protocol"
	"galben.org/node/internal/state"
)

// ErrCapacity reports that a local limit was reached, not an invalid block.
var ErrCapacity = errors.New("local candidate queue limit reached")

// producer identifies the only slot that an address has for a given parent.
type producer struct {
	parent  state.Hash
	address identity.Address
}

// entry is a queued frame, either validated or waiting for context or time.
type entry struct {
	raw               []byte
	hash              state.Hash
	owner             producer
	order, activation uint64
	work              *big.Int
	claimed           bool
	expires           uint64
	releaseHistory    func()
	local             bool
	rank              chain.Rank
}

// reservation keeps the arrival order of an announced block while its body is
// downloaded. Times other than activation are monotonic nanoseconds.
type reservation struct {
	hash                        state.Hash
	work                        *big.Int
	order, received, activation uint64
	timeout                     uint64
}

// live reports whether the reservation is still within its deadline.
func (r reservation) live(now uint64) bool {
	return now >= r.received && now-r.received < r.timeout
}

// Pending keeps immutable wire frames, not unbounded provisional account trees.
// Each queue belongs to one network. The clock returns current Unix seconds.
//
// The hooks protect, saveLocal, dropLocal and recoveryGuard are the ports
// toward storage. The ledger installs them, and nil disables each one. The
// elapsed clock is monotonic, so changes to the system time do not affect
// deadlines. A ready entry has passed validation. A future entry waits for
// its parent or for the local clock and has no claim to a producer slot. The
// local fields cache a single validated transition, so that a block mined
// here does not need to be validated twice.
type Pending struct {
	timeout       time.Duration
	protect       func(state.Hash) (func(), error)
	saveLocal     func(state.Hash, uint64, []byte) (uint64, error)
	dropLocal     func(state.Hash) error
	recoveryGuard func(state.Hash, state.Hash, uint64, func(state.Hash) bool) bool
	local         *entry
	localParent   *state.View
	localResult   Result
	mu            sync.Mutex
	validator     *Validator
	now           func() uint64
	elapsed       func() uint64
	spent         map[producer]bool
	families      map[state.Hash]uint64
	seq, used     uint64
	ready         map[producer]*entry
	future        map[state.Hash]*entry
	reserved      map[producer]reservation
	waits         map[state.Hash]producer
	delivered     map[state.Hash]state.Hash
	promoted      []state.Hash
}

// ReconstructionTimeout returns how long a compact reservation lasts.
func (q *Pending) ReconstructionTimeout() time.Duration { return q.timeout }

// NewPendingWithTimeout creates a queue with an explicit timeout. Zero
// selects the protocol default and a nil clock selects the system time.
func (v *Validator) NewPendingWithTimeout(now func() uint64, timeout time.Duration) *Pending {
	if timeout <= 0 {
		timeout = p2p.BlockReconstructionTimeout * time.Second
	}
	if now == nil {
		now = func() uint64 { return uint64(time.Now().Unix()) }
	}
	start := time.Now()
	return &Pending{timeout: timeout, elapsed: func() uint64 { return uint64(time.Since(start)) }, spent: make(map[producer]bool), families: make(map[state.Hash]uint64),
		validator: v, now: now,
		ready:     make(map[producer]*entry),
		future:    make(map[state.Hash]*entry),
		reserved:  make(map[producer]reservation),
		waits:     make(map[state.Hash]producer),
		delivered: make(map[state.Hash]state.Hash),
	}
}

// owner returns the slot that corresponds to a header.
func owner(h *block.Header) producer {
	return producer{h.PreviousBlockHash, identity.DeriveAddress(h.PublicKey)}
}

// Arrival is captured before preliminary checks. Sequence is shared with Submit.
type Arrival struct{ order, received uint64 }

// Arrival takes the next position in the local arrival order.
func (q *Pending) Arrival() Arrival {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.seq++
	return Arrival{q.seq, q.elapsed()}
}

// ReserveArrival reserves the slot of a producer with an arrival position
// taken earlier. It is called after the compact announcement passes preliminary
// checks. Each producer can reserve only once per parent, and closed
// reservations remain as tombstones until the parent is retired.
func (q *Pending) ReserveArrival(h block.Header, hash state.Hash, a Arrival) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if a.order == 0 || a.order > q.seq {
		return false
	}
	k := owner(&h)
	// Expire old reservations first, so that they do not count toward the
	// limit.
	q.expire()
	if _, active := q.reserved[k]; active || q.spent[k] || len(q.spent) >= 8*q.validator.limits.MaxPendingBlocks || q.ready[k] != nil || len(q.reserved) >= q.validator.limits.MaxPendingBlocks {
		return false
	}
	work, err := chain.BlockWork(h.Height, h.PowTarget)
	if err != nil || h.Height == 0 {
		return false
	}
	r := reservation{hash, work, a.order, a.received, h.ActivationTimestamp, uint64(q.timeout)}
	if !r.live(q.elapsed()) {
		return false
	}
	q.spent[k] = true
	q.families[k.parent] = q.elapsed()
	q.reserved[k] = r
	return true
}

// expire removes the reservations past their deadline. It needs q.mu.
func (q *Pending) expire() {
	now := q.elapsed()
	for k, r := range q.reserved {
		if !r.live(now) {
			delete(q.reserved, k)
			q.validator.log().Debug("[validation] Block reservation expired", "block_id", hashValue(r.hash), "timeout", q.timeout)
		}
	}
}

// Lifetimes of idle parents and deferred frames.
const (
	familyIdle      = 5 * time.Minute
	contextLifetime = 15 * time.Minute
	futureLifetime  = 15 * time.Minute
)

// Sweep discards expired frames waiting for context or network time. A family retains
// its non-renewal marks throughout any active reservation or queued work.
func (q *Pending) Sweep() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.expire()
	now := q.elapsed()
	for id, e := range q.future {
		if !e.claimed && e.expires != 0 && now >= e.expires {
			delete(q.future, id)
			q.used -= uint64(len(e.raw))
			q.logEntry("[validation] Deferred block expired", e)
		}
	}
	// Forget the parents that have no queued work and no recent activity.
	for parent, last := range q.families {
		if now-last >= uint64(familyIdle) && !q.hasParent(parent) && !q.hasReservation(parent) {
			delete(q.families, parent)
		}
	}
	for k := range q.spent {
		if _, ok := q.families[k.parent]; !ok {
			delete(q.spent, k)
		}
	}
}

// Cancel removes a reservation after its reconstruction fails.
func (q *Pending) Cancel(h block.Header, hash state.Hash) {
	q.mu.Lock()
	defer q.mu.Unlock()
	k := owner(&h)
	if r, ok := q.reserved[k]; ok && r.hash == hash {
		delete(q.reserved, k)
	}
}

// Stats returns the number of ready and deferred frames and their total size.
func (q *Pending) Stats() (pending, future int, wireBytes uint64) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.ready), len(q.future), q.used
}

// CanReplace reports whether any validated block outranks the active tip. An
// equal rank does not count, since the active tip keeps its position.
func (q *Pending) CanReplace(tip chain.Rank) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, e := range q.ready {
		if chain.Better(e.rank, tip) {
			return true
		}
	}
	return false
}

// Due reports whether a family has a block to activate or a deferred frame to
// recheck. Other families do not need their parent view yet.
func (q *Pending) Due(parent state.Hash) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	now := q.now()
	for k, e := range q.ready {
		if k.parent == parent && e.activation <= now {
			return true
		}
	}
	for _, e := range q.future {
		if e.owner.parent == parent && protocol.WithinClockLimit(e.activation, now) {
			return true
		}
	}
	return false
}

// Promoted returns the deferred frames accepted since the last call. They were
// not relayed on arrival.
func (q *Pending) Promoted() []state.Hash {
	q.mu.Lock()
	defer q.mu.Unlock()
	ids := q.promoted
	q.promoted = nil
	return ids
}

// SetHistoryProtector installs the storage hook before the queue is used.
// The hook runs under the queue lock and must not call back into Pending.
func (q *Pending) SetHistoryProtector(protect func(state.Hash) (func(), error)) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.protect = protect
}

// Submit validates outside the queue lock. Only fully validated blocks can
// occupy a producer's slot. Future frames have no priority or slot rights.
func (q *Pending) Submit(parent *state.View, raw []byte) Result {
	return q.submit(parent, raw, false, 0)
}

// SubmitLocal retains at most one validated transition for an exact parent.
func (q *Pending) SubmitLocal(parent *state.View, raw []byte) Result {
	return q.submit(parent, raw, true, 0)
}

// SetLocalStore reserves the recovered sequence range even when a clock
// rollback delays validation of some entries. Install before accepting work.
func (q *Pending) SetLocalStore(save func(state.Hash, uint64, []byte) (uint64, error), drop func(state.Hash) error, last uint64) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.saveLocal, q.dropLocal = save, drop
	q.seq = max(q.seq, last)
}

// SetRecoveryGuard protects inherited siblings through the incoming block's
// activation time, or the current time if later. A pending block must not
// take the last slot from a sibling that will be eligible when it activates.
// The callback runs under the queue lock; it must not reenter Pending.
func (q *Pending) SetRecoveryGuard(guard func(parent, id state.Hash, through uint64, admitted func(state.Hash) bool) bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.recoveryGuard = guard
}

// hasReady reports whether a block is queued or already delivered.
func (q *Pending) hasReady(id state.Hash) bool {
	for _, e := range q.ready {
		if e.hash == id {
			return true
		}
	}
	_, delivered := q.delivered[id]
	return delivered
}

// ReconcileLocal recognizes a durable candidate already in the ready queue.
// A network retry of the same frame must retain its original local order.
func (q *Pending) ReconcileLocal(id state.Hash, order uint64) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, e := range q.ready {
		if e.hash == id {
			e.local, e.order = true, order
			q.seq = max(q.seq, order)
			return true
		}
	}
	return false
}

// CanRestoreLocal avoids reading a durable frame before queue space is
// available. RestoreLocal repeats this check under the admission lock.
func (q *Pending) CanRestoreLocal(id state.Hash, size uint64) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	_, ok := q.admission(id, size, true, nil)
	return ok
}

// weaker lists the remote blocks that rank below a new one, worst first. Local
// and claimed blocks are never displaced.
func (q *Pending) weaker(rank chain.Rank) []*entry {
	var list []*entry
	for _, e := range q.ready {
		if !e.local && !e.claimed && chain.Better(rank, e.rank) {
			list = append(list, e)
		}
	}
	slices.SortFunc(list, func(a, b *entry) int {
		return cmp.Or(a.rank.Work.Cmp(b.rank.Work), cmp.Compare(a.rank.Height, b.rank.Height), cmp.Compare(b.order, a.order))
	})
	return list
}

// admission plans eviction under q.mu. Commit only after protection and
// durable storage succeed. A promotion replaces its own frame for free.
// Without a rank, the new block cannot displace validated ones.
func (q *Pending) admission(id state.Hash, size uint64, restored bool, rank *chain.Rank) ([]*entry, bool) {
	l := q.validator.limits
	limit := l.MaxPendingBlocksMemory
	if size > limit && !restored {
		return nil, false
	}
	// A single inherited frame may exceed a reduced limit when admitted alone.
	available := max(limit, size) - size
	used := q.used
	if old := q.future[id]; old != nil {
		used -= uint64(len(old.raw))
	}
	var evict, weaker []*entry
	if full := len(q.ready) >= l.MaxPendingBlocks; full || used > available {
		if rank != nil {
			weaker = q.weaker(*rank)
		}
		if full {
			if len(weaker) == 0 {
				return nil, false
			}
			evict, weaker = weaker[:1:1], weaker[1:]
			used -= uint64(len(evict[0].raw))
		}
	}
	// Enough space without touching any other entry.
	if used <= available {
		return evict, true
	}
	var candidates []*entry
	for hash, e := range q.future {
		if hash != id && !e.claimed {
			candidates = append(candidates, e)
		}
	}
	// Evict the deferred frames furthest in the future first, then the weaker
	// validated blocks.
	slices.SortFunc(candidates, func(a, b *entry) int {
		return cmp.Compare(b.activation, a.activation)
	})
	for _, e := range append(candidates, weaker...) {
		evict = append(evict, e)
		used -= uint64(len(e.raw))
		if used <= available {
			return evict, true
		}
	}
	return nil, false
}

// RestoreLocal revalidates the signed frame without rewriting its record.
func (q *Pending) RestoreLocal(parent *state.View, raw []byte, order uint64) Result {
	if order == 0 {
		return failure(block.ErrFormat)
	}
	return q.submit(parent, raw, true, order)
}

// submit is the common path for remote, local and restored blocks. It
// validates without the lock, checks the queue again and then commits all
// changes at once.
func (q *Pending) submit(parent *state.View, raw []byte, local bool, restored uint64) Result {
	if len(raw) < block.FixedSize || len(raw) > block.MaxBlockSize {
		return failure(block.ErrFormat)
	}
	var h block.Header
	if err := h.UnmarshalBinary(raw[block.HashSize : block.HashSize+block.HeaderSize]); err != nil {
		return failure(err)
	}
	hash := state.Hash(raw[:block.HashSize])
	k := owner(&h)
	// Discard known blocks before paying for the validation.
	q.mu.Lock()
	stored := q.ready[k]
	_, seen := q.delivered[hash]
	q.mu.Unlock()
	if seen || (stored != nil && stored.hash == hash) {
		return Result{Status: Duplicate}
	}
	// Validate the same private snapshot that will back the claim. Neither
	// the submitter nor the persistence callback owns these bytes.
	owned := bytes.Clone(raw)
	r := q.validator.ValidateBytes(parent, owned, q.now())
	if r.Status == Invalid {
		// Only an authenticated block can cancel the reservation of its
		// producer.
		if r.verified {
			q.Cancel(h, hash)
		}
		return r
	}
	if r.Status == MissingContext {
		return r
	}
	// The queue may have changed during validation, so repeat the checks.
	q.mu.Lock()
	defer q.mu.Unlock()
	if _, seen := q.delivered[hash]; seen {
		return Result{Status: Duplicate}
	}
	size := uint64(len(raw))
	full := Result{Status: ResourceLimit, Err: ErrCapacity}
	if r.Status == PendingValidation {
		if restored != 0 {
			return r
		}
		// Local work cannot be ahead of the clock that produced it.
		if local {
			return failure(protocol.ErrBeforeParent)
		}
		if q.future[hash] != nil {
			return Result{Status: Duplicate}
		}
	} else if q.ready[k] != nil {
		return Result{Status: Duplicate}
	}
	// Deferred frames share the same byte budget as ready siblings.
	if restored == 0 && q.recoveryGuard != nil && q.recoveryGuard(k.parent, hash, max(q.now(), h.ActivationTimestamp), q.hasReady) {
		return full
	}
	if r.Status == PendingValidation {
		return q.deferFrame(owned, k, hash, h.Timestamp, r)
	}
	rank := chain.Rank{Work: r.View().Work(), Height: h.Height, Parent: k.parent}
	evict, ok := q.admission(hash, size, restored != 0, &rank)
	if !ok {
		return full
	}
	// Acquire protection before publishing the slot, including promotions.
	var release func()
	if q.protect != nil {
		var err error
		release, err = q.protect(k.parent)
		if err != nil {
			return Result{Status: MissingContext, Err: err}
		}
	}
	order := restored
	if order == 0 {
		q.seq++
		order = q.seq
		// Use the position of the announcement instead of the end of the
		// download.
		if res, ok := q.reserved[k]; ok && res.hash == hash && res.live(q.elapsed()) {
			order = res.order
		}
		// Save local work before publishing it, so that it survives a
		// restart.
		if local && q.saveLocal != nil {
			var err error
			order, err = q.saveLocal(hash, order, raw)
			if err != nil {
				if release != nil {
					release()
				}
				return Result{Status: MissingContext, Err: err}
			}
		}
	}
	q.seq = max(q.seq, order)
	// Nothing can fail from here on. Apply the eviction and publish the
	// entry.
	delete(q.reserved, k)
	for _, e := range evict {
		if q.ready[e.owner] == e {
			// The block stays unknown, so another copy can be admitted later.
			q.remove(e)
			q.logEntry("[validation] Queued block evicted", e)
			continue
		}
		delete(q.future, e.hash)
		q.used -= uint64(len(e.raw))
		q.logEntry("[validation] Deferred block evicted", e)
	}
	if old := q.future[hash]; old != nil {
		delete(q.future, hash)
		q.used -= uint64(len(old.raw))
	}
	// Siblings share the parent, so comparing the work of the block is
	// enough.
	work := new(big.Int).Sub(rank.Work, parent.Work())
	q.ready[k] = &entry{raw: owned, hash: hash, owner: k, order: order, activation: h.ActivationTimestamp, work: work, releaseHistory: release, local: local, rank: rank}
	// Share the single transition slot. Local work has priority and
	// deferred remote blocks never pin a parent while waiting for time.
	if local || r.Status == Valid && (q.local == nil || !q.local.local) {
		q.local, q.localParent, q.localResult = q.ready[k], parent, r
	}
	q.used += size
	q.logEntry("[validation] Block queued for activation", q.ready[k])
	// Activation is mediated by Take, which rechecks the context.
	return Result{Status: r.Status}
}

// RetryFuture rechecks frames when their timestamp enters the clock window.
func (q *Pending) RetryFuture(parent *state.View) []Result {
	if parent == nil {
		return []Result{failure(state.ErrContext)}
	}
	q.mu.Lock()
	// Claim the due frames under the lock and validate them outside it.
	now := q.now()
	var due []*entry
	for _, e := range q.future {
		if !e.claimed && e.owner.parent == parent.Tip() && protocol.WithinClockLimit(e.activation, now) {
			due = append(due, e)
			e.claimed = true
		}
	}
	q.mu.Unlock()
	out := make([]Result, 0, len(due))
	for _, e := range due {
		r := q.Submit(parent, e.raw)
		q.mu.Lock()
		if q.future[e.hash] == e {
			e.claimed = false
			if r.Status == Invalid || (r.Status == Duplicate && (q.ready[e.owner] != nil || q.delivered[e.hash] == e.owner.parent)) {
				delete(q.future, e.hash)
				q.used -= uint64(len(e.raw))
			}
		}
		if r.Status == Valid || r.Status == PendingActivation {
			q.promoted = append(q.promoted, e.hash)
			// The owner may never collect them. Keep the most recent ones.
			q.promoted = q.promoted[max(0, len(q.promoted)-q.validator.limits.MaxFutureBlocks):]
		}
		q.mu.Unlock()
		out = append(out, r)
	}
	return out
}

// best selects only siblings. Work takes precedence over local arrival order.
func (q *Pending) best(parent state.Hash, now uint64) *entry {
	var best *entry
	for _, e := range q.ready {
		if e.owner.parent != parent || e.activation > now {
			continue
		}
		if best == nil || e.work.Cmp(best.work) > 0 || (e.work.Cmp(best.work) == 0 && e.order < best.order) {
			best = e
		}
	}
	if best == nil {
		return nil
	}
	// This candidate has already waited once for an earlier announcement.
	if k, ok := q.waits[best.hash]; ok {
		if r := q.reserved[k]; r.live(q.elapsed()) && r.activation <= now {
			return nil
		}
		return best
	}
	// Look for an earlier announcement with the same work. If there is one,
	// give it the chance to finish its reconstruction.
	var first producer
	var order uint64
	for k, r := range q.reserved {
		if k.parent == parent && r.order < best.order && r.activation <= now && r.live(q.elapsed()) && r.work.Cmp(best.work) == 0 && (order == 0 || r.order < order) {
			first, order = k, r.order
		}
	}
	if order != 0 {
		q.waits[best.hash] = first
		return nil
	}
	return best
}

// Take claims an eligible sibling and returns a caller-owned copy of its
// signed frame. The queue retains the original until Confirm or Discard.
func (q *Pending) Take(parent *state.View) (Result, []byte, bool) {
	if parent == nil {
		return failure(state.ErrContext), nil, false
	}
	q.mu.Lock()
	e := q.best(parent.Tip(), q.now())
	cached := q.local == e && q.localParent == parent
	r := q.localResult
	// Only one caller can hold the claim.
	if e != nil && !e.claimed {
		e.claimed = true
	} else {
		e = nil
	}
	q.mu.Unlock()
	if e == nil {
		return Result{}, nil, false
	}
	if cached {
		// best checks activation before and after the claim.
		r.Status = Valid
	} else {
		r = q.validator.ValidateBytes(parent, e.raw, q.now())
	}
	r, ok := q.checkClaim(parent.Tip(), e, r)
	if !ok {
		return r, nil, false
	}
	// The claimed frame is immutable. Copy it outside the queue lock.
	return r, bytes.Clone(e.raw), true
}

// checkClaim decides what happens to a claimed entry after validation. It
// returns true only if the entry is still the best eligible candidate.
func (q *Pending) checkClaim(parent state.Hash, e *entry, r Result) (Result, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.ready[e.owner] != e || !e.claimed {
		return Result{}, false
	}
	if r.Status == Invalid {
		if e.local && q.dropLocal != nil {
			if err := q.dropLocal(e.hash); err != nil {
				e.claimed = false
				return Result{Status: MissingContext, Err: err}, false
			}
		}
		q.remove(e)
		return r, false
	}
	// Missing context, clock deferrals and changes in sibling priority
	// release only the claim. They do not invalidate the stored frame.
	if r.Status == Valid {
		now := q.now()
		if now < e.activation {
			r.Status = PendingActivation
		} else if q.best(parent, now) == e {
			return r, true
		}
	}
	e.claimed = false
	return r, false
}

// Saved transfers responsibility to the durable intent before publication.
func (q *Pending) Saved(id state.Hash) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, e := range q.ready {
		if e.hash == id && e.claimed && e.releaseHistory != nil {
			e.releaseHistory()
			e.releaseHistory = nil
			return
		}
	}
}

// remove deletes a ready entry and releases everything attached to it.
func (q *Pending) remove(e *entry) {
	if e.releaseHistory != nil {
		e.releaseHistory()
	}
	if q.local == e {
		q.local, q.localParent, q.localResult = nil, nil, Result{}
	}
	delete(q.ready, e.owner)
	delete(q.waits, e.hash)
	q.used -= uint64(len(e.raw))
}

// Discard removes a claimed candidate after a permanent failure.
func (q *Pending) Discard(id state.Hash) {
	q.finish(id, false)
}

// Confirm removes a claimed candidate after it has been activated.
func (q *Pending) Confirm(id state.Hash) {
	q.finish(id, true)
}

// finish removes a claimed entry. A delivered hash is remembered so that
// later copies are recognized as duplicates.
func (q *Pending) finish(id state.Hash, delivered bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, e := range q.ready {
		if e.hash != id || !e.claimed {
			continue
		}
		if delivered {
			q.delivered[e.hash] = e.owner.parent
		}
		q.remove(e)
		return
	}
}

// Call after expire with q.mu held. Reservations alone are not schedulable.
func (q *Pending) hasReservation(parent state.Hash) bool {
	for k := range q.reserved {
		if k.parent == parent {
			return true
		}
	}
	return false
}

// Retire releases a parent's local queue after its alternatives have been handed off.
func (q *Pending) Retire(parent state.Hash) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.expire()
	if q.hasParent(parent) || q.hasReservation(parent) {
		return false
	}
	delete(q.families, parent)
	for k := range q.spent {
		if k.parent == parent {
			delete(q.spent, k)
		}
	}
	for hash, p := range q.delivered {
		if p == parent {
			delete(q.delivered, hash)
		}
	}
	return true
}

// Release lets a candidate be retried after a failed storage commit.
func (q *Pending) Release(id state.Hash) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, e := range q.ready {
		if e.hash == id {
			e.claimed = false
		}
	}
}

// HasParent reports whether any queued frame depends on this parent.
func (q *Pending) HasParent(id state.Hash) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.hasParent(id)
}

// hasParent is the version of HasParent for callers that hold q.mu.
func (q *Pending) hasParent(id state.Hash) bool {
	for k := range q.ready {
		if k.parent == id {
			return true
		}
	}
	for _, e := range q.future {
		if e.owner.parent == id {
			return true
		}
	}
	return false
}

// DeferContext authenticates the frame before reserving its hash. State
// and transaction checks still run when the parent becomes available.
func (q *Pending) DeferContext(cfg protocol.NetworkConfig, raw []byte) Result {
	if len(raw) < block.FixedSize || len(raw) > block.MaxBlockSize {
		return failure(block.ErrFormat)
	}
	owned := bytes.Clone(raw)
	h, err := q.validator.checkDeferred(cfg, owned)
	if err != nil {
		return failure(err)
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.deferFrame(owned, owner(&h), state.Hash(owned[:block.HashSize]), h.Timestamp, Result{Status: MissingContext, Err: state.ErrContext})
}

// deferFrame runs with q.mu held. Only the first admission sets the deadline.
func (q *Pending) deferFrame(raw []byte, k producer, hash state.Hash, timestamp uint64, r Result) Result {
	if q.future[hash] != nil {
		return Result{Status: Duplicate}
	}
	l := q.validator.limits
	if len(q.future) >= l.MaxFutureBlocks || q.used > l.MaxPendingBlocksMemory || uint64(len(raw)) > l.MaxPendingBlocksMemory-q.used {
		return Result{Status: ResourceLimit, Err: ErrCapacity}
	}
	// Frames without context keep their own lifetime. Frames ahead of the
	// clock are accepted only if they can become valid before it ends.
	lifetime := contextLifetime
	if r.Status == PendingValidation {
		now := q.now()
		if timestamp > now && timestamp-now > protocol.MaxFutureTimestamp+uint64(futureLifetime/time.Second) {
			return Result{Status: ResourceLimit, Err: ErrCapacity}
		}
		lifetime = futureLifetime
	}
	q.future[hash] = &entry{raw: raw, owner: k, hash: hash, activation: timestamp, expires: q.elapsed() + uint64(lifetime)}
	q.used += uint64(len(raw))
	q.logEntry("[validation] Block deferred", q.future[hash])
	return r
}

// ReadyFrame only serves candidates that passed complete prevalidation.
func (q *Pending) ReadyFrame(id state.Hash) []byte {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, e := range q.ready {
		if e.hash == id {
			return bytes.Clone(e.raw)
		}
	}
	return nil
}

// ReadySize returns the frame size of a ready block, or zero if unknown.
func (q *Pending) ReadySize(id state.Hash) int {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, e := range q.ready {
		if e.hash == id {
			return len(e.raw)
		}
	}
	return 0
}
