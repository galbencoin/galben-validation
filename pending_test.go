// Pending queue: activation, claims, expiry and local blocks.

package validation

import (
	"bytes"
	"errors"
	"testing"
	"time"

	"galben.org/node/internal/block"
	"galben.org/node/internal/genesis"
	"galben.org/node/internal/identity"
	"galben.org/node/internal/protocol"
	"galben.org/node/internal/state"
	"galben.org/node/internal/transaction"
)

// NewPending creates a queue with the default reconstruction timeout.
func (v *Validator) NewPending(now func() uint64) *Pending {
	return v.NewPendingWithTimeout(now, 0)
}

// Reserve reserves a slot with the next arrival position.
func (q *Pending) Reserve(h block.Header, hash state.Hash) bool {
	return q.ReserveArrival(h, hash, q.Arrival())
}

func TestPendingAndReservation(t *testing.T) {
	f := setup()
	p := f.initial
	first := f.candidate(p)
	other := f
	other.key = must(identity.GenerateKey())
	second := other.candidate(p)
	now := uint64(block.MinimumBlockInterval - 1)
	q := f.v.NewPending(func() uint64 { return now })
	q.elapsed = func() uint64 { return now * uint64(time.Second) }
	if !q.Reserve(first.Header, first.Hash) || q.Reserve(first.Header, first.Hash) {
		t.Fatal("renewed reservation")
	}
	raw := must(second.MarshalBinary())
	if r := q.Submit(p, raw); r.Status != PendingActivation {
		t.Fatal(r)
	}
	if r := q.Submit(p, raw); r.Status != Duplicate {
		t.Fatal(r)
	}
	raw[len(raw)-1] ^= 1
	if _, _, ok := q.Take(p); ok {
		t.Fatal("early activation")
	}
	now = block.MinimumBlockInterval
	if _, _, ok := q.Take(p); ok {
		t.Fatal("ignored reservation")
	}
	if r := q.Submit(p, must(first.MarshalBinary())); r.Status != Valid {
		t.Fatal(r)
	}
	r, _, ok := q.Take(p)
	if !ok || r.View().Tip() != first.Hash {
		t.Fatal("lost order")
	}
	q.Confirm(first.Hash)
	r, _, ok = q.Take(p)
	if !ok || r.View().Tip() != second.Hash {
		t.Fatal("lost alternative")
	}
	q.Confirm(second.Hash)
	if n, m, b := q.Stats(); n+m != 0 || b != 0 {
		t.Fatal(n, m, b)
	}
	if r := q.Submit(p, must(first.MarshalBinary())); r.Status != Duplicate {
		t.Fatal("already delivered")
	}
	q.Retire(p.Tip())
	if !q.Reserve(first.Header, first.Hash) {
		t.Fatal("new reservation")
	}
	if r := q.Submit(p, must(second.MarshalBinary())); r.Status != Valid {
		t.Fatal(r)
	}
	now += 30
	if _, _, ok := q.Take(p); !ok {
		t.Fatal("timeout extended")
	}
}

func TestFutureAndLimits(t *testing.T) {
	f := setup()
	p := f.initial
	b := f.candidate(p)
	b.Header.Timestamp = 40 + protocol.MaxFutureTimestamp
	b.Header.ActivationTimestamp = must(protocol.BlockInterval(block.MinimumBlockInterval).Activation(b.Header.Timestamp))
	seal(b, f.id, f.key)
	raw := must(b.MarshalBinary())
	now := uint64(39)
	clock := func() uint64 { return now }
	limits := DefaultLimits()
	limits.MaxPendingBlocksMemory = uint64(len(raw) - 1)
	q := must(New(limits)).NewPending(clock)
	if r := q.Submit(p, raw); r.Status != ResourceLimit {
		t.Fatal(r)
	}
	q = f.v.NewPending(clock)
	if r := q.Submit(p, raw); r.Status != PendingValidation {
		t.Fatal(r)
	}
	if n, m, _ := q.Stats(); n != 0 || m != 1 {
		t.Fatal(n, m)
	}
	now = 40
	if res := q.RetryFuture(p); len(res) != 1 || res[0].Status != PendingActivation {
		t.Fatal(res)
	}
	if n, m, _ := q.Stats(); n != 1 || m != 0 {
		t.Fatal(n, m)
	}
	now = b.Header.ActivationTimestamp
	if r, _, ok := q.Take(p); !ok || r.Status != Valid {
		t.Fatal(r)
	}
}
func TestCircularPaymentsAndBatch(t *testing.T) {
	f := setup()
	p := f.initial
	a, b := f.key, must(identity.GenerateKey())
	fromA, fromB := identity.DeriveAddress(a.PublicKey()), identity.DeriveAddress(b.PublicKey())
	ctx := transaction.Context{ChainID: f.id}
	tx := must(transaction.NewTransfer(0, 20, a.PublicKey(), recipient(fromB, "0.5"), amount("0.0001")))
	batch := must(transaction.NewBatchTransfer(0, 20, b.PublicKey(), []transaction.Recipient{recipient(fromA, "0.5"), recipient(identity.Address{3}, "0.1")}, amount("0.0001")))
	if err := ctx.Sign(tx, a); err != nil {
		t.Fatal(err)
	}
	if err := ctx.Sign(batch, b); err != nil {
		t.Fatal(err)
	}
	wdA := f.withdrawal(0, 10, fromA, "0.0001")
	wdB := f.withdrawal(0, 10, fromB, "0.1001")
	bad := *batch
	bad.Signature[0] ^= 1
	if r := f.v.ValidateBlock(p, f.candidate(p, tx, &bad, wdA, wdB), block.MinimumBlockInterval); r.Status != Invalid || !errors.Is(r.Err, identity.ErrSignature) {
		t.Fatal("invalid batch signature", r)
	}
	for _, order := range [][]transaction.Transaction{{tx, batch, wdA, wdB}, {wdB, batch, wdA, tx}} {
		r := f.v.ValidateBlock(p, f.candidate(p, order...), block.MinimumBlockInterval)
		if r.Status != Valid || r.View().Balance(fromA) != (state.Amount{}) || r.View().Balance(fromB) != (state.Amount{}) || r.View().Audit() != nil {
			t.Fatal(r)
		}
	}
}

func TestArrivalBeforePrecheck(t *testing.T) {
	f := setup()
	b := f.candidate(f.initial)
	now := uint64(block.MinimumBlockInterval - 1)
	q := f.v.NewPending(func() uint64 { return now })
	q.elapsed = func() uint64 { return now * uint64(time.Second) }
	a := q.Arrival()
	received := now
	now += 5
	if !q.ReserveArrival(b.Header, b.Hash, a) {
		t.Fatal("missing reservation")
	}
	r := q.reserved[owner(&b.Header)]
	if !r.live((received+29)*uint64(time.Second)) || r.live((received+30)*uint64(time.Second)) {
		t.Fatal("precheck extended reservation")
	}
}

func TestExpiredReservationCapacity(t *testing.T) {
	f := setup()
	b := f.candidate(f.initial)
	q := f.v.NewPending(nil)
	var elapsed uint64
	q.elapsed = func() uint64 { return elapsed }
	h := b.Header
	for i := range 128 {
		h.PublicKey[0] = byte(i)
		if !q.Reserve(h, b.Hash) {
			t.Fatal(i)
		}
	}
	elapsed = uint64(30 * time.Second)
	if q.Reserve(h, b.Hash) {
		t.Fatal("renewed priority")
	}
	h.PublicKey[0] = 128
	if !q.Reserve(h, b.Hash) || len(q.reserved) != 1 {
		t.Fatal("capacity")
	}
}

func TestSingleWaitAndClaim(t *testing.T) {
	f := setup()
	p := f.initial
	b := f.candidate(p)
	now := uint64(block.MinimumBlockInterval)
	var elapsed uint64
	q := f.v.NewPending(func() uint64 { return now })
	q.elapsed = func() uint64 { return elapsed }
	h := b.Header
	h.PublicKey[0] ^= 1
	if !q.Reserve(h, state.Hash{1}) {
		t.Fatal("first")
	}
	elapsed = uint64(10 * time.Second)
	h.PublicKey[0] ^= 2
	if !q.Reserve(h, state.Hash{2}) {
		t.Fatal("second")
	}
	if r := q.Submit(p, must(b.MarshalBinary())); r.Status != Valid {
		t.Fatal(r)
	}
	if _, _, ok := q.Take(p); ok {
		t.Fatal("no wait")
	}
	now = 1000
	elapsed = uint64(30 * time.Second)
	if _, _, ok := q.Take(p); !ok {
		t.Fatal("extended wait")
	}
	if _, _, ok := q.Take(p); ok {
		t.Fatal("duplicate claim")
	}
	q.Release(b.Hash)
	if _, _, ok := q.Take(p); !ok {
		t.Fatal("lost retry")
	}
	q.Confirm(b.Hash)
	if q.HasParent(p.Tip()) {
		t.Fatal("claim retained")
	}
}

func TestFuturePromotionAtCapacity(t *testing.T) {
	f := setup()
	p := f.initial
	a := f.candidate(p)
	f.key = must(identity.GenerateKey())
	b := f.candidate(p)
	limits := DefaultLimits()
	limits.MaxPendingBlocks = 1
	q := must(New(limits)).NewPending(func() uint64 { return block.MinimumBlockInterval })
	if q.Submit(p, must(a.MarshalBinary())).Status != Valid {
		t.Fatal("first")
	}
	if q.DeferContext(f.initial.Config(), must(b.MarshalBinary())).Status != MissingContext {
		t.Fatal("future")
	}
	_, _, before := q.Stats()
	if result := q.RetryFuture(p); len(result) != 1 || result[0].Status != ResourceLimit {
		t.Fatal(result)
	}
	if n, m, used := q.Stats(); n != 1 || m != 1 || used != before {
		t.Fatal(n, m, used)
	}
	if _, _, ok := q.Take(p); !ok {
		t.Fatal("take")
	}
	q.Confirm(a.Hash)
	if result := q.RetryFuture(p); len(result) != 1 || result[0].Status != Valid {
		t.Fatal(result)
	}
}

func TestPrioritySurvivesActivationDelay(t *testing.T) {
	f := setup()
	p := f.initial
	a := f.candidate(p)
	f.key = must(identity.GenerateKey())
	b := f.candidate(p)
	now := uint64(block.MinimumBlockInterval - 1)
	var elapsed uint64
	q := f.v.NewPending(func() uint64 { return now })
	q.elapsed = func() uint64 { return elapsed }
	if !q.Reserve(a.Header, a.Hash) {
		t.Fatal("reserve")
	}
	for _, raw := range [][]byte{must(b.MarshalBinary()), must(a.MarshalBinary())} {
		if r := q.Submit(p, raw); r.Status != PendingActivation {
			t.Fatal(r)
		}
	}
	elapsed = uint64(time.Minute)
	now = block.MinimumBlockInterval
	if r, _, ok := q.Take(p); !ok || r.View().Tip() != a.Hash {
		t.Fatal("priority lost")
	}
}

func TestIdleFamilyAndOrphanExpiry(t *testing.T) {
	f := setup()
	b := f.candidate(f.initial)
	q := f.v.NewPending(func() uint64 { return block.MinimumBlockInterval })
	var elapsed uint64
	q.elapsed = func() uint64 { return elapsed }
	if !q.Reserve(b.Header, b.Hash) {
		t.Fatal("reservation")
	}
	q.Cancel(b.Header, b.Hash)
	if q.DeferContext(f.initial.Config(), must(b.MarshalBinary())).Status != MissingContext {
		t.Fatal("defer")
	}
	elapsed = uint64(familyIdle)
	q.Sweep()
	if q.Reserve(b.Header, b.Hash) {
		t.Fatal("renewed busy family")
	}
	elapsed = uint64(contextLifetime)
	q.Sweep()
	if _, future, used := q.Stats(); future != 0 || used != 0 || !q.Reserve(b.Header, b.Hash) {
		t.Fatal("orphan budget or priority retained")
	}
}

func TestLocalTransitionRetry(t *testing.T) {
	f := setup()
	b := f.candidate(f.initial)
	now := uint64(block.MinimumBlockInterval - 1)
	q := f.v.NewPending(func() uint64 { return now })
	raw := must(b.MarshalBinary())
	original := bytes.Clone(raw)
	if q.SubmitLocal(f.initial, raw).Status != PendingActivation {
		t.Fatal("submission")
	}
	raw[0] ^= 1
	if _, _, ok := q.Take(f.initial); ok {
		t.Fatal("early")
	}
	now++
	first, frame, ok := q.Take(f.initial)
	if !ok || first.View() != q.localResult.View() || !bytes.Equal(frame, original) {
		t.Fatal("transition not reused")
	}
	frame[0] ^= 1
	q.Release(b.Hash)
	again, frame, ok := q.Take(f.initial)
	if !ok || again.View() != first.View() || !bytes.Equal(frame, original) {
		t.Fatal("retry changed")
	}
	q.Confirm(b.Hash)
	if q.localParent != nil || q.localResult.View() != nil {
		t.Fatal("retained transition")
	}
}

func TestFutureExpiry(t *testing.T) {
	f := setup()
	p := f.initial
	b := f.candidate(p)
	b.Header.Timestamp = 40 + protocol.MaxFutureTimestamp
	b.Header.ActivationTimestamp = must(protocol.BlockInterval(block.MinimumBlockInterval).Activation(b.Header.Timestamp))
	seal(b, f.id, f.key)
	raw := must(b.MarshalBinary())
	limits := DefaultLimits()
	limits.MaxFutureBlocks = 1
	limits.MaxPendingBlocksMemory = uint64(len(raw))
	now, elapsed := uint64(39), uint64(time.Minute)
	q := must(New(limits)).NewPending(func() uint64 { return now })
	q.elapsed = func() uint64 { return elapsed }
	if r := q.Submit(p, raw); r.Status != PendingValidation {
		t.Fatal(r)
	}
	elapsed += uint64(15*time.Minute) - 1
	now = 1
	if r := q.Submit(p, raw); r.Status != Duplicate {
		t.Fatal(r)
	}
	// The network clock moves back between selection and revalidation.
	q.now = func() uint64 {
		q.now = func() uint64 { return now }
		return 40
	}
	if res := q.RetryFuture(p); len(res) != 1 || res[0].Status != Duplicate {
		t.Fatal(res)
	}
	q.Sweep()
	if n, m, used := q.Stats(); n != 0 || m != 1 || used != uint64(len(raw)) {
		t.Fatal(n, m, used)
	}
	elapsed++
	q.Sweep()
	q.Sweep()
	if n, m, used := q.Stats(); n != 0 || m != 0 || used != 0 || !q.Retire(p.Tip()) {
		t.Fatal(n, m, used)
	}
	if r := q.Submit(p, raw); r.Status != PendingValidation {
		t.Fatal(r)
	}
}

func TestSweepDuringFuturePromotion(t *testing.T) {
	f := setup()
	p := f.initial
	b := f.candidate(p)
	b.Header.Timestamp = 40 + protocol.MaxFutureTimestamp
	b.Header.ActivationTimestamp = must(protocol.BlockInterval(block.MinimumBlockInterval).Activation(b.Header.Timestamp))
	seal(b, f.id, f.key)
	raw := must(b.MarshalBinary())
	var elapsed uint64
	q := f.v.NewPending(func() uint64 { return 39 })
	q.elapsed = func() uint64 { return elapsed }
	if r := q.Submit(p, raw); r.Status != PendingValidation {
		t.Fatal(r)
	}
	// Pause validation after RetryFuture has claimed the frame.
	claimed, resume := make(chan struct{}), make(chan struct{})
	calls := 0
	q.now = func() uint64 {
		calls++
		if calls == 2 {
			close(claimed)
			<-resume
		}
		return 40
	}
	done := make(chan []Result, 1)
	go func() { done <- q.RetryFuture(p) }()
	select {
	case <-claimed:
	case res := <-done:
		t.Fatal(res)
	case <-time.After(5 * time.Second):
		close(resume)
		t.Fatal("future promotion did not reach validation")
	}
	elapsed = uint64(15 * time.Minute)
	q.Sweep()
	n, m, used := q.Stats()
	close(resume)
	res := <-done
	if n != 0 || m != 1 || used != uint64(len(raw)) {
		t.Fatal(n, m, used)
	}
	if len(res) != 1 || res[0].Status != PendingActivation {
		t.Fatal(res)
	}
	elapsed += uint64(15 * time.Minute)
	q.Sweep()
	if n, m, used := q.Stats(); n != 1 || m != 0 || used != uint64(len(raw)) {
		t.Fatal(n, m, used)
	}
	q.now = func() uint64 { return b.Header.ActivationTimestamp }
	if r, _, ok := q.Take(p); !ok || r.Status != Valid {
		t.Fatal(r)
	}
	q.Confirm(b.Hash)
	if n, m, used := q.Stats(); n != 0 || m != 0 || used != 0 {
		t.Fatal(n, m, used)
	}
}

func TestLocalPersistenceAdmission(t *testing.T) {
	f := setup()
	p := f.initial
	b := f.candidate(p)
	raw := must(b.MarshalBinary())
	now := uint64(block.MinimumBlockInterval - 1)
	q := f.v.NewPending(func() uint64 { return now })
	calls, pins := 0, 0
	q.SetHistoryProtector(func(parent state.Hash) (func(), error) {
		pins++
		return func() { pins-- }, nil
	})
	q.SetLocalStore(func(id state.Hash, order uint64, frame []byte) (uint64, error) {
		calls++
		if id != b.Hash || order == 0 || !bytes.Equal(frame, raw) {
			t.Fatal("wrong local record")
		}
		if calls == 1 {
			return 0, ErrCapacity
		}
		return order, nil
	}, nil, 0)
	if r := q.SubmitLocal(p, raw); r.Err != ErrCapacity || r.Status == PendingActivation {
		t.Fatal("acknowledged failed persistence", r)
	}
	if n, m, used := q.Stats(); n+m != 0 || used != 0 || pins != 0 || q.local != nil || q.localParent != nil || q.localResult.View() != nil {
		t.Fatal("failed write leaked admission")
	}
	if r := q.SubmitLocal(p, raw); r.Status != PendingActivation || calls != 2 || pins != 1 {
		t.Fatal("retry failed", r)
	}
	if r := q.SubmitLocal(p, raw); r.Status != Duplicate || calls != 2 {
		t.Fatal("duplicate rewritten")
	}
	other := f
	other.key = must(identity.GenerateKey())
	if r := q.Submit(p, must(other.candidate(p).MarshalBinary())); r.Status != PendingActivation || calls != 2 {
		t.Fatal("remote frame persisted")
	}
	now = block.MinimumBlockInterval
	third := f
	third.key = must(identity.GenerateKey())
	if r := q.Submit(p, must(third.candidate(p).MarshalBinary())); r.Status != Valid || q.local == nil || q.local.hash != b.Hash {
		t.Fatal("remote admission displaced the local transition", r)
	}
}

func TestLocalRestoreOrder(t *testing.T) {
	f := setup()
	p := f.initial
	first := f.candidate(p)
	f.key = must(identity.GenerateKey())
	second := f.candidate(p)
	q := f.v.NewPending(func() uint64 { return block.MinimumBlockInterval })
	q.SetLocalStore(func(state.Hash, uint64, []byte) (uint64, error) {
		t.Fatal("restoration rewrote a record")
		return 0, nil
	}, nil, 12)
	if r := q.RestoreLocal(p, must(second.MarshalBinary()), 12); r.Status != Valid {
		t.Fatal(r)
	}
	if r := q.RestoreLocal(p, must(first.MarshalBinary()), 9); r.Status != Valid {
		t.Fatal(r)
	}
	if r, _, ok := q.Take(p); !ok || r.View().Tip() != first.Hash || q.Arrival().order <= 12 {
		t.Fatal("arrival order lost")
	}
}

func TestTakeFrameOwnership(t *testing.T) {
	for _, path := range []string{"remote", "local"} {
		t.Run(path, func(t *testing.T) {
			f := setup()
			p := f.initial
			b := f.candidate(p)
			original := must(b.MarshalBinary())
			q := f.v.NewPending(func() uint64 { return block.MinimumBlockInterval })
			released := 0
			q.SetHistoryProtector(func(state.Hash) (func(), error) {
				return func() { released++ }, nil
			})
			submit := q.Submit
			if path == "local" {
				submit = q.SubmitLocal
			}
			if r := submit(p, original); r.Status != Valid {
				t.Fatal(r)
			}
			// Move the clock back after selection but before handoff.
			calls := 0
			q.now = func() uint64 {
				calls++
				if calls == 1 {
					return block.MinimumBlockInterval
				}
				return block.MinimumBlockInterval - 1
			}
			if r, frame, ok := q.Take(p); ok || frame != nil || r.Status != PendingActivation {
				t.Fatal("activation changed during claim", r)
			}
			q.now = func() uint64 { return block.MinimumBlockInterval }
			start := make(chan struct{})
			claims := make(chan []byte, 2)
			for range 2 {
				go func() {
					<-start
					r, frame, ok := q.Take(p)
					if ok && r.Status != Valid || ok != (frame != nil) {
						t.Error("inconsistent claim result")
					}
					claims <- frame
				}()
			}
			close(start)
			frame, other := <-claims, <-claims
			if frame == nil {
				frame, other = other, frame
			}
			if other != nil || !bytes.Equal(frame, original) {
				t.Fatal("expected exactly one complete frame")
			}
			for i := range frame {
				frame[i] ^= 0xff
			}
			if !bytes.Equal(q.ReadyFrame(b.Hash), original) {
				t.Fatal("consumer changed the claimed frame")
			}
			q.Release(b.Hash)
			if n, future, used := q.Stats(); n != 1 || future != 0 || used != uint64(len(original)) || released != 0 {
				t.Fatal("release lost the frame or its protection")
			}
			r, retry, ok := q.Take(p)
			if !ok || r.Status != Valid || !bytes.Equal(retry, original) {
				t.Fatal("retry did not return the original signed frame")
			}
			q.Confirm(b.Hash)
			q.Confirm(b.Hash)
			q.Release(b.Hash)
			if n, future, used := q.Stats(); n != 0 || future != 0 || used != 0 || released != 1 {
				t.Fatal("confirmation did not release resources exactly once")
			}
			if !q.Retire(p.Tip()) || len(q.delivered) != 0 || len(q.waits) != 0 {
				t.Fatal("retired family retained claim markers")
			}
		})
	}
}

func TestTakeTransientRevalidation(t *testing.T) {
	f := setup()
	p := f.initial
	b := f.candidate(p)
	raw := must(b.MarshalBinary())
	q := f.v.NewPending(func() uint64 { return block.MinimumBlockInterval })
	if r := q.Submit(p, raw); r.Status != Valid {
		t.Fatal(r)
	}
	e := q.ready[owner(&b.Header)]
	for _, result := range []Result{failure(state.ErrContext), {Status: PendingValidation}, {Status: PendingActivation}} {
		e.claimed = true
		r, ok := q.checkClaim(p.Tip(), e, result)
		if ok || r.Status != result.Status || e.claimed || !bytes.Equal(q.ReadyFrame(b.Hash), raw) {
			t.Fatal("transient result consumed the candidate", r)
		}
	}
	if _, frame, ok := q.Take(p); !ok || !bytes.Equal(frame, raw) {
		t.Fatal("retry failed after transient revalidation")
	}
	q.Confirm(b.Hash)
}

func TestTakeInvalidSibling(t *testing.T) {
	f := setup()
	p := f.initial
	first := f.candidate(p)
	f.key = must(identity.GenerateKey())
	second := f.candidate(p)
	q := f.v.NewPending(func() uint64 { return block.MinimumBlockInterval })
	drops := 0
	q.SetLocalStore(nil, func(id state.Hash) error {
		if id != first.Hash {
			t.Fatal("discarded the wrong candidate")
		}
		drops++
		if drops == 1 {
			return ErrCapacity
		}
		return nil
	}, 0)
	if r := q.SubmitLocal(p, must(first.MarshalBinary())); r.Status != Valid {
		t.Fatal(r)
	}
	if r := q.SubmitLocal(p, must(second.MarshalBinary())); r.Status != Valid {
		t.Fatal(r)
	}
	// Only the second transition is cached. Force the first to fail revalidation.
	clear(q.ready[owner(&first.Header)].raw)
	if r, _, ok := q.Take(p); ok || r.Status != MissingContext || r.Err != ErrCapacity || q.ReadySize(first.Hash) == 0 {
		t.Fatal("failed durable discard lost the candidate", r)
	}
	if r, _, ok := q.Take(p); ok || r.Status != Invalid || r.Err == nil || q.ReadySize(first.Hash) != 0 || drops != 2 {
		t.Fatal("permanent rejection retained the candidate", r)
	}
	if r, _, ok := q.Take(p); !ok || r.View().Tip() != second.Hash {
		t.Fatal("invalid candidate blocked its sibling")
	}
	q.Confirm(second.Hash)
}

func TestRemoteTransitionScope(t *testing.T) {
	f := setup()
	g := must(genesis.CreateGenesisBlock(f.id, 0, f.key))
	wire := must(g.MarshalBinary())
	net := protocol.NetworkConfig{Mode: protocol.CompiledNetworkMode, ChainID: f.id, GenesisBlockHash: g.Hash, Consensus: protocol.Consensus{BaseDifficulty: 1000, DifficultyGrowthInterval: 105120}}
	net.Consensus.BaseDifficulty = 2
	p := must(genesis.InitializeGenesisState(net, wire))
	other := must(genesis.InitializeGenesisState(net, wire))
	b := f.candidate(p)
	original := must(b.MarshalBinary())
	raw := bytes.Clone(original)
	now := uint64(block.MinimumBlockInterval)
	q := f.v.NewPending(func() uint64 { return now })
	if r := q.Submit(p, raw); r.Status != Valid {
		t.Fatal(r)
	}
	clear(raw)
	cached := q.localResult.View()
	if cached == nil {
		t.Fatal("missing immediate transition")
	}
	now = block.MinimumBlockInterval - 1
	if _, _, ok := q.Take(p); ok {
		t.Fatal("early cached claim")
	}
	now = block.MinimumBlockInterval
	r, data, ok := q.Take(p)
	if !ok || r.View() != cached || !bytes.Equal(data, original) {
		t.Fatal("snapshot or transition changed")
	}
	q.Release(b.Hash)
	r, data, ok = q.Take(other)
	if !ok || r.View() == cached || !bytes.Equal(data, original) || !bytes.Equal(r.View().Metadata(), cached.Metadata()) {
		t.Fatal("transition reused across distinct parent views")
	}
	q.Confirm(b.Hash)
	if q.local != nil || q.localParent != nil || q.localResult.View() != nil {
		t.Fatal("confirmed remote transition retained")
	}
	now = block.MinimumBlockInterval - 1
	q = f.v.NewPending(func() uint64 { return now })
	if r := q.Submit(p, original); r.Status != PendingActivation || q.localParent != nil {
		t.Fatal("deferred remote transition retained", r)
	}
	now = block.MinimumBlockInterval
	if r, _, ok := q.Take(p); !ok || r.Status != Valid {
		t.Fatal("deferred claim failed", r)
	}
}

func BenchmarkBlockReception(b *testing.B) {
	f := setup()
	p := f.initial
	candidate := f.candidate(p)
	raw := must(candidate.MarshalBinary())
	b.Run("decode", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			var decoded block.Block
			if err := decoded.UnmarshalBinary(raw); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("serialize", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := candidate.MarshalBinary(); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("validate", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if r := f.v.ValidateBlock(p, candidate, block.MinimumBlockInterval); r.Status != Valid {
				b.Fatal(r)
			}
		}
	})
	for _, path := range []string{"reference", "remote", "deferred", "local"} {
		b.Run(path, func(b *testing.B) {
			b.ReportAllocs()
			var reused int
			for b.Loop() {
				now := uint64(block.MinimumBlockInterval)
				q := f.v.NewPending(func() uint64 { return now })
				submit := q.Submit
				if path == "local" {
					submit = q.SubmitLocal
				}
				if path == "local" || path == "deferred" {
					now = block.MinimumBlockInterval - 1
				}
				if r := submit(p, raw); r.Err != nil {
					b.Fatal(r)
				}
				if path == "reference" {
					// Original remote path always revalidated at Take.
					q.local, q.localParent, q.localResult = nil, nil, Result{}
				}
				now = block.MinimumBlockInterval
				r, _, ok := q.Take(p)
				if !ok || r.Status != Valid {
					b.Fatal(r)
				}
				if r.View() == q.localResult.View() {
					reused++
				}
				q.Confirm(candidate.Hash)
			}
			// Submit and any cache miss each call ValidateBytes once.
			passes := float64(2*b.N-reused) / float64(b.N)
			b.ReportMetric(passes, "decodes/block")
			b.ReportMetric(passes, "validations/block")
			b.ReportMetric(float64(reused)/float64(b.N), "reused/block")
		})
	}
}

func TestCustomPriorityDeadline(t *testing.T) {
	f := setup()
	b := f.candidate(f.initial)
	q := f.v.NewPendingWithTimeout(func() uint64 { return 1 }, 2*time.Second)
	var elapsed uint64
	q.elapsed = func() uint64 { return elapsed }
	a := q.Arrival()
	elapsed = uint64(2*time.Second - 1)
	if !q.ReserveArrival(b.Header, b.Hash, a) {
		t.Fatal("reservation expired early")
	}
	elapsed++
	q.Sweep()
	if len(q.reserved) != 0 || q.Reserve(b.Header, b.Hash) {
		t.Fatal("expired reservation survived or was renewed")
	}
	if f.v.NewPending(nil).ReconstructionTimeout() != 30*time.Second {
		t.Fatal("per-queue timeout changed the default")
	}
}
