package validation

import (
	"testing"
	"time"

	"galben.org/node/internal/identity"
	"galben.org/node/internal/state"
	"galben.org/node/internal/transaction"
)

func TestPendingAndReservation(t *testing.T) {
	f := setup()
	p := f.initial
	first := f.candidate(p)
	other := f
	other.key = must(identity.GenerateKey())
	second := other.candidate(p)
	now := uint64(290)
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
	now = 300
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
	b.Header.Timestamp = 100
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
	now = 300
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
	tx := must(transaction.NewTransfer(0, 20, a.PublicKey(), recipient(fromB, "5"), amount("0.0001")))
	batch := must(transaction.NewBatchTransfer(0, 20, b.PublicKey(), []transaction.Recipient{recipient(fromA, "5"), recipient(identity.Address{3}, "1")}, amount("0.0001")))
	if err := ctx.Sign(tx, a); err != nil {
		t.Fatal(err)
	}
	if err := ctx.Sign(batch, b); err != nil {
		t.Fatal(err)
	}
	wdA := f.withdrawal(0, 10, fromA, "0.0001")
	wdB := f.withdrawal(0, 10, fromB, "1.0001")
	for _, order := range [][]transaction.Transaction{{tx, batch, wdA, wdB}, {wdB, batch, wdA, tx}} {
		r := f.v.ValidateBlock(p, f.candidate(p, order...), 300)
		if r.Status != Valid || r.View().Balance(fromA) != (state.Amount{}) || r.View().Balance(fromB) != (state.Amount{}) || r.View().Audit() != nil {
			t.Fatal(r)
		}
	}
}

func TestArrivalBeforePrecheck(t *testing.T) {
	f := setup()
	b := f.candidate(f.initial)
	now := uint64(270)
	q := f.v.NewPending(func() uint64 { return now })
	q.elapsed = func() uint64 { return now * uint64(time.Second) }
	a := q.Arrival()
	now = 275
	if !q.ReserveArrival(b.Header, b.Hash, a) {
		t.Fatal("missing reservation")
	}
	r := q.reserved[owner(&b.Header)]
	if !r.live(299*uint64(time.Second)) || r.live(300*uint64(time.Second)) {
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
	now := uint64(300)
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
	q := must(New(limits)).NewPending(func() uint64 { return 300 })
	if q.Submit(p, must(a.MarshalBinary())).Status != Valid {
		t.Fatal("first")
	}
	if q.DeferContext(must(b.MarshalBinary())).Status != MissingContext {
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
	now := uint64(270)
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
	now = 300
	if r, _, ok := q.Take(p); !ok || r.View().Tip() != a.Hash {
		t.Fatal("priority lost")
	}
}

func TestIdleFamilyAndOrphanExpiry(t *testing.T) {
	f := setup()
	b := f.candidate(f.initial)
	q := f.v.NewPending(func() uint64 { return 300 })
	var elapsed uint64
	q.elapsed = func() uint64 { return elapsed }
	if !q.Reserve(b.Header, b.Hash) {
		t.Fatal("reservation")
	}
	q.Cancel(b.Header, b.Hash)
	if q.DeferContext(must(b.MarshalBinary())).Status != MissingContext {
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
	now := uint64(299)
	q := f.v.NewPending(func() uint64 { return now })
	raw := must(b.MarshalBinary())
	if q.SubmitLocal(f.initial, raw).Status != PendingActivation {
		t.Fatal("submission")
	}
	raw[0] ^= 1
	if _, _, ok := q.Take(f.initial); ok {
		t.Fatal("early")
	}
	now++
	first, frame, ok := q.Take(f.initial)
	if !ok || first.View() != q.localResult.View() {
		t.Fatal("transition not reused")
	}
	frame[0] ^= 1
	q.Release(b.Hash)
	again, frame, ok := q.Take(f.initial)
	if !ok || again.View() != first.View() || frame[0] != b.Hash[0] {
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
	b.Header.Timestamp = 100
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
	b.Header.Timestamp = 100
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
	q.now = func() uint64 { return 300 }
	if r, _, ok := q.Take(p); !ok || r.Status != Valid {
		t.Fatal(r)
	}
	q.Confirm(b.Hash)
	if n, m, used := q.Stats(); n != 0 || m != 0 || used != 0 {
		t.Fatal(n, m, used)
	}
}
