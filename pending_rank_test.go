// Replacement of queued blocks by others with more work.

package validation

import (
	"errors"
	"slices"
	"testing"

	"galben.org/node/internal/block"
	"galben.org/node/internal/chain"
	"galben.org/node/internal/identity"
	"galben.org/node/internal/protocol"
	"galben.org/node/internal/state"
)

// rankFixture returns an active chain of two blocks and the wire frame of a
// block by a new producer on any parent.
func rankFixture(t *testing.T) (f fixture, active []*state.View, frame func(*state.View) ([]byte, state.Hash)) {
	t.Helper()
	f = setup()
	frame = func(p *state.View) ([]byte, state.Hash) {
		other := f
		other.key = must(identity.GenerateKey())
		b := other.candidate(p)
		return must(b.MarshalBinary()), b.Hash
	}
	active = []*state.View{f.initial}
	for range 2 {
		raw, _ := frame(active[len(active)-1])
		r := f.v.ValidateBytes(active[len(active)-1], raw, 10*block.MinimumBlockInterval)
		if r.Status != Valid {
			t.Fatal(r)
		}
		active = append(active, r.View())
	}
	return f, active, frame
}

func rankOf(v *state.View) chain.Rank {
	h, _ := v.Header(v.Height())
	return chain.Rank{Work: v.Work(), Height: v.Height(), Parent: h.PreviousBlockHash, Active: true}
}

func TestCanReplaceTip(t *testing.T) {
	f, active, frame := rankFixture(t)
	tip := active[2]
	q := f.v.NewPending(func() uint64 { return 10 * block.MinimumBlockInterval })
	if q.CanReplace(rankOf(tip)) {
		t.Fatal("empty queue")
	}
	for i, tc := range []struct {
		parent *state.View
		want   bool
	}{
		{active[0], false},
		{active[1], false}, // Same work and height as the tip.
		{tip, true},
	} {
		raw, id := frame(tc.parent)
		if r := q.Submit(tc.parent, raw); r.Status != Valid {
			t.Fatal(i, r)
		}
		if got := q.CanReplace(rankOf(tip)); got != tc.want {
			t.Fatal("wrong pause", i, got)
		}
		e := q.ready[q.producerOf(id)]
		if e.rank.Height != tc.parent.Height()+1 || e.rank.Work.Cmp(tc.parent.Work()) <= 0 {
			t.Fatal("wrong rank", i, e.rank)
		}
	}
}

func (q *Pending) producerOf(id state.Hash) producer {
	for k, e := range q.ready {
		if e.hash == id {
			return k
		}
	}
	return producer{}
}

func TestWeakerBlockDisplaced(t *testing.T) {
	_, active, frame := rankFixture(t)
	root, tip := active[0], active[2]
	size := func() uint64 { raw, _ := frame(root); return uint64(len(raw)) }()
	for _, limit := range []string{"count", "bytes"} {
		for _, mode := range []string{"local", "remote", "equal", "stored local", "claimed", "persistence", "protected"} {
			t.Run(limit+" "+mode, func(t *testing.T) {
				limits := DefaultLimits()
				if limit == "count" {
					limits.MaxPendingBlocks = 2
				} else {
					limits.MaxPendingBlocksMemory = 2 * size
				}
				q := must(New(limits)).NewPending(func() uint64 { return 10 * block.MinimumBlockInterval })
				pins := map[state.Hash]int{}
				q.SetHistoryProtector(func(id state.Hash) (func(), error) {
					pins[id]++
					return func() { pins[id]-- }, nil
				})
				fill := q.Submit
				if mode == "stored local" {
					fill = q.SubmitLocal
				}
				var frames [][]byte
				var ids []state.Hash
				for range 2 {
					raw, id := frame(root)
					if r := fill(root, raw); r.Status != Valid {
						t.Fatal(r)
					}
					frames, ids = append(frames, raw), append(ids, id)
				}
				parent, submit, want := tip, q.SubmitLocal, Valid
				switch mode {
				case "remote":
					submit = q.Submit
				case "equal":
					parent, want = root, ResourceLimit
				case "stored local":
					want = ResourceLimit
				case "claimed":
					for _, e := range q.ready {
						e.claimed = true
					}
					want = ResourceLimit
				case "persistence":
					q.SetLocalStore(func(state.Hash, uint64, []byte) (uint64, error) { return 0, state.ErrContext }, nil, 0)
					want = MissingContext
				case "protected":
					q.SetHistoryProtector(func(state.Hash) (func(), error) { return nil, state.ErrContext })
					want = MissingContext
				}
				raw, id := frame(parent)
				r := submit(parent, raw)
				if r.Status != want || (want == ResourceLimit) != errors.Is(r.Err, ErrCapacity) {
					t.Fatal(r)
				}
				n, m, used := q.Stats()
				if n != 2 || m != 0 || used != 2*size {
					t.Fatal("limit exceeded or block lost", n, m, used)
				}
				if want != Valid {
					if !q.hasReady(ids[0]) || !q.hasReady(ids[1]) || pins[root.Tip()] != 2 {
						t.Fatal("displaced a block without a replacement")
					}
					return
				}
				// The latest arrival leaves first among equals.
				if !q.hasReady(id) || !q.hasReady(ids[0]) || q.hasReady(ids[1]) || pins[root.Tip()] != 1 || pins[tip.Tip()] != 1 {
					t.Fatal("wrong block displaced", pins)
				}
				result, _, ok := q.Take(tip)
				if !ok || result.View().Tip() != id {
					t.Fatal("new block not selected")
				}
				q.Confirm(id)
				if r := q.Submit(root, frames[1]); r.Status != Valid || !q.hasReady(ids[1]) {
					t.Fatal("displaced block excluded", r)
				}
			})
		}
	}
}

// Deferred frames leave before any validated block.
func TestDeferredFramesLeaveFirst(t *testing.T) {
	f, active, frame := rankFixture(t)
	root, tip := active[0], active[2]
	ready, id := frame(root)
	later := f.futureCandidate(10*block.MinimumBlockInterval + protocol.MaxFutureTimestamp + 1)
	limits := DefaultLimits()
	limits.MaxPendingBlocksMemory = 2 * uint64(len(ready))
	q := must(New(limits)).NewPending(func() uint64 { return 10 * block.MinimumBlockInterval })
	if r := q.Submit(root, ready); r.Status != Valid {
		t.Fatal(r)
	}
	if r := q.Submit(root, must(later.MarshalBinary())); r.Status != PendingValidation {
		t.Fatal(r)
	}
	raw, _ := frame(tip)
	if r := q.Submit(tip, raw); r.Status != Valid {
		t.Fatal(r)
	}
	if n, m, _ := q.Stats(); n != 2 || m != 0 || !q.hasReady(id) {
		t.Fatal("validated block left before a deferred one", n, m)
	}
}

func TestDueFamily(t *testing.T) {
	f := setup()
	p := f.initial
	now := uint64(0)
	q := f.v.NewPending(func() uint64 { return now })
	b := f.candidate(p)
	if q.Due(p.Tip()) {
		t.Fatal("empty family")
	}
	if r := q.Submit(p, must(b.MarshalBinary())); r.Status != PendingActivation {
		t.Fatal(r)
	}
	if q.Due(p.Tip()) {
		t.Fatal("early activation")
	}
	now = block.MinimumBlockInterval
	if !q.Due(p.Tip()) || q.Due(state.Hash{1}) {
		t.Fatal("activation not reported")
	}
	now = 0
	q = f.v.NewPending(func() uint64 { return now })
	f.key = must(identity.GenerateKey())
	later := f.futureCandidate(protocol.MaxFutureTimestamp + 1)
	if r := q.Submit(p, must(later.MarshalBinary())); r.Status != PendingValidation {
		t.Fatal(r)
	}
	if q.Due(p.Tip()) || len(q.RetryFuture(p)) != 0 || len(q.Promoted()) != 0 {
		t.Fatal("frame outside the clock window")
	}
	now = 1
	if !q.Due(p.Tip()) {
		t.Fatal("deferred frame not reported")
	}
	if r := q.RetryFuture(p); len(r) != 1 || r[0].Status != PendingActivation {
		t.Fatal(r)
	}
	if ids := q.Promoted(); !slices.Equal(ids, []state.Hash{later.Hash}) || len(q.Promoted()) != 0 {
		t.Fatal("promotion not reported once", len(ids))
	}
}
