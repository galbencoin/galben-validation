// Admission of deferred frames and reservations in the pending queue.

package validation

import (
	"bytes"
	"errors"
	"testing"
	"time"

	"galben.org/node/internal/block"
	"galben.org/node/internal/protocol"
	"galben.org/node/internal/state"
	"galben.org/node/internal/transaction"
)

func (f fixture) futureCandidate(timestamp uint64) *block.Block {
	b := f.candidate(f.initial)
	b.Header.Timestamp = timestamp
	b.Header.ActivationTimestamp = must(protocol.BlockInterval(block.MinimumBlockInterval).Activation(timestamp))
	seal(b, f.id, f.key)
	return b
}

func TestDeferredCommitments(t *testing.T) {
	f := setup()
	p := f.initial
	b := f.futureCandidate(40 + protocol.MaxFutureTimestamp)
	raw := must(b.MarshalBinary())
	for _, context := range []bool{false, true} {
		for _, offset := range []int{block.HashSize + block.HeaderSize - 1, block.HashSize + block.HeaderSize + 2, len(raw) - 1} {
			now := uint64(39)
			q := f.v.NewPending(func() uint64 { return now })
			if !q.Reserve(b.Header, b.Hash) {
				t.Fatal("reservation")
			}
			submit := func(frame []byte) Result {
				if context {
					return q.DeferContext(p.Config(), frame)
				}
				return q.Submit(p, frame)
			}
			bad := bytes.Clone(raw)
			bad[offset] ^= 1
			if r := submit(bad); r.Status != Invalid {
				t.Fatal(context, offset, r)
			}
			if n, m, used := q.Stats(); n+m != 0 || used != 0 || len(q.reserved) != 1 {
				t.Fatal("invalid frame changed queue", n, m, used)
			}
			want := PendingValidation
			if context {
				want = MissingContext
			}
			if r := submit(raw); r.Status != want {
				t.Fatal(r)
			}
			now = 40
			if results := q.RetryFuture(p); len(results) != 1 || results[0].Status != PendingActivation {
				t.Fatal(results)
			}
			if n, m, used := q.Stats(); n != 1 || m != 0 || used != uint64(len(raw)) {
				t.Fatal(n, m, used)
			}
		}
	}
}

func TestFutureDeadlineAndInvalidPromotion(t *testing.T) {
	f := setup()
	p := f.initial
	now := uint64(0)
	q := f.v.NewPending(func() uint64 { return now })
	limit := uint64(futureLifetime/time.Second) + protocol.MaxFutureTimestamp
	far := must(f.futureCandidate(limit + 1).MarshalBinary())
	if r := q.Submit(p, far); r.Status != ResourceLimit || !errors.Is(r.Err, ErrCapacity) {
		t.Fatal(r)
	}
	b := f.futureCandidate(limit)
	b.Body[0].(*transaction.BlockSubsidy).Amount = amount("11")
	seal(b, f.id, f.key)
	if r := q.Submit(p, must(b.MarshalBinary())); r.Status != PendingValidation {
		t.Fatal(r)
	}
	now = limit
	if results := q.RetryFuture(p); len(results) != 1 || !errors.Is(results[0].Err, state.ErrReward) {
		t.Fatal(results)
	}
	if n, m, used := q.Stats(); n+m != 0 || used != 0 {
		t.Fatal(n, m, used)
	}
	now = 0
	if r := q.DeferContext(p.Config(), far); r.Status != MissingContext {
		t.Fatal(r)
	}
}

func TestDeferredEviction(t *testing.T) {
	f := setup()
	p := f.initial
	raw := must(f.candidate(p).MarshalBinary())
	near, far := f.futureCandidate(block.MinimumBlockInterval+200), f.futureCandidate(block.MinimumBlockInterval+300)
	size := uint64(len(raw))
	limits := DefaultLimits()
	limits.MaxPendingBlocksMemory = 2 * size
	for _, mode := range []string{"remote", "local", "claimed", "guard", "persistence", "protected", "oversized"} {
		t.Run(mode, func(t *testing.T) {
			q := must(New(limits)).NewPending(func() uint64 { return block.MinimumBlockInterval })
			for _, b := range []*block.Block{near, far} {
				if r := q.Submit(p, must(b.MarshalBinary())); r.Status != PendingValidation {
					t.Fatal(r)
				}
			}
			submit := q.SubmitLocal
			want := Valid
			switch mode {
			case "remote":
				submit = q.Submit
			case "claimed":
				q.future[far.Hash].claimed = true
				q.future[near.Hash].claimed = true
				want = ResourceLimit
			case "guard":
				q.SetRecoveryGuard(func(state.Hash, state.Hash, uint64, func(state.Hash) bool) bool { return true })
				want = ResourceLimit
			case "persistence":
				q.SetLocalStore(func(state.Hash, uint64, []byte) (uint64, error) { return 0, state.ErrContext }, nil, 0)
				want = MissingContext
			case "protected":
				q.SetHistoryProtector(func(state.Hash) (func(), error) { return nil, state.ErrContext })
				want = MissingContext
			case "oversized":
				q.future[near.Hash].claimed = true
				if q.CanRestoreLocal(state.Hash{}, size+1) {
					t.Fatal("claimed bytes ignored")
				}
				want = ResourceLimit
			}
			frame := raw
			if mode == "oversized" {
				frame = must(f.candidate(p, f.withdrawal(0, 10, f.reward, "0.1")).MarshalBinary())
			}
			if r := submit(p, frame); r.Status != want {
				t.Fatal(r)
			}
			n, m, used := q.Stats()
			if used != 2*size || q.future[near.Hash] == nil {
				t.Fatal(n, m, used)
			}
			if want == Valid {
				if n != 1 || m != 1 || q.future[far.Hash] != nil {
					t.Fatal("wrong eviction")
				}
			} else if n != 0 || m != 2 || q.future[far.Hash] == nil {
				t.Fatal("eviction on failed admission")
			}
		})
	}
}

func TestLiveReservationCleanup(t *testing.T) {
	f := setup()
	b := f.candidate(f.initial)
	parent := f.initial.Tip()
	for _, timeout := range []time.Duration{30 * time.Second, 10 * time.Minute} {
		q := f.v.NewPendingWithTimeout(func() uint64 { return block.MinimumBlockInterval }, timeout)
		var elapsed uint64
		q.elapsed = func() uint64 { return elapsed }
		if !q.Reserve(b.Header, b.Hash) {
			t.Fatal("reservation")
		}
		k := owner(&b.Header)
		original := q.reserved[k]
		elapsed = uint64(timeout / 2)
		q.Sweep()
		if q.HasParent(parent) || q.Retire(parent) || !q.spent[k] || q.Reserve(b.Header, b.Hash) || q.reserved[k] != original {
			t.Fatal("live reservation lost or replaced")
		}
		elapsed = uint64(timeout)
		q.Sweep()
		if !q.Retire(parent) || len(q.reserved)+len(q.families)+len(q.spent) != 0 {
			t.Fatal("expired family retained")
		}
		if !q.Reserve(b.Header, b.Hash) {
			t.Fatal("new family")
		}
		q.Cancel(b.Header, b.Hash)
		if !q.Retire(parent) {
			t.Fatal("cancelled reservation retained")
		}
	}
}

func TestReservationPriorityAndLimits(t *testing.T) {
	f := setup()
	p := f.initial
	b := f.candidate(p)
	h := b.Header
	h.PublicKey[0] ^= 1
	clock := func() uint64 { return block.MinimumBlockInterval }
	for _, later := range []bool{true, false} {
		q := f.v.NewPending(clock)
		if !later {
			h.PowTarget = [64]byte{63: 1}
			if !q.Reserve(h, state.Hash{1}) {
				t.Fatal("different work")
			}
		}
		if r := q.Submit(p, must(b.MarshalBinary())); r.Status != Valid {
			t.Fatal(r)
		}
		if later && !q.Reserve(h, state.Hash{1}) {
			t.Fatal("late arrival")
		}
		if _, _, ok := q.Take(p); !ok {
			t.Fatal("unexpected wait", later)
		}
	}
	limits := DefaultLimits()
	limits.MaxPendingBlocks = 1
	q := must(New(limits)).NewPending(clock)
	for i := byte(0); i <= 8; i++ {
		h.PreviousBlockHash[0] = i
		if q.Reserve(h, state.Hash{1}) != (i < 8) {
			t.Fatal("mark limit", i)
		}
		q.Cancel(h, state.Hash{1})
	}
}

func TestRecoveredAdmissionOrder(t *testing.T) {
	f := setup()
	b := f.candidate(f.initial)
	q := f.v.NewPending(func() uint64 { return block.MinimumBlockInterval })
	q.SetLocalStore(nil, nil, 20)
	if q.Arrival().order <= 20 {
		t.Fatal("reused recovered order")
	}
	oversized := DefaultLimits().MaxPendingBlocksMemory + 1
	if !q.CanRestoreLocal(b.Hash, oversized) {
		t.Fatal("empty queue")
	}
	if r := q.Submit(f.initial, must(b.MarshalBinary())); r.Status != Valid {
		t.Fatal(r)
	}
	if q.CanRestoreLocal(state.Hash{}, oversized) || !q.ReconcileLocal(b.Hash, 40) || q.Arrival().order <= 40 {
		t.Fatal("recovery order or capacity")
	}
	if e := q.ready[owner(&b.Header)]; !e.local || e.order != 40 {
		t.Fatal("durable order lost")
	}
}
