// Limits, standalone transactions and invalid use of the API.

package validation

import (
	"bytes"
	"errors"
	"testing"

	"galben.org/node/internal/block"
	"galben.org/node/internal/identity"
	"galben.org/node/internal/protocol"
	"galben.org/node/internal/state"
	"galben.org/node/internal/transaction"
)

func TestValidatorLimits(t *testing.T) {
	for _, change := range []func(*Limits){
		func(l *Limits) { l.MaxConcurrentBlockValidations = 0 },
		func(l *Limits) { l.MaxSignatureWorkers = -1 },
		func(l *Limits) { l.MaxPendingBlocks = 0 },
		func(l *Limits) { l.MaxFutureBlocks = 0 },
		func(l *Limits) { l.MaxPendingBlocksMemory = 0 },
	} {
		l := DefaultLimits()
		change(&l)
		if v, err := New(l); v != nil || err == nil {
			t.Fatal("accepted invalid limits", l)
		}
	}
}

func TestStandaloneTransactionResults(t *testing.T) {
	f := setup()
	p := f.initial
	sender := identity.DeriveAddress(f.key.PublicKey())
	dest := identity.Address{2}
	ctx := transaction.Context{ChainID: f.id}
	tx := must(transaction.NewTransfer(0, 10, f.key.PublicKey(), recipient(dest, "0.1"), amount("0.0001")))
	batch := must(transaction.NewBatchTransfer(0, 10, f.key.PublicKey(), []transaction.Recipient{recipient(dest, "0.1"), recipient(identity.Address{3}, "0.1")}, amount("0.0001")))
	wd := f.withdrawal(0, 10, sender, "0.2001")
	for _, payment := range []transaction.Transaction{tx, batch} {
		r := f.v.ValidateTransaction(p, payment, 0)
		if r.Status != Invalid || !errors.Is(r.Err, identity.ErrSignature) || r.View() != nil {
			t.Fatal("unverified payment", r)
		}
		if err := ctx.Sign(payment, f.key); err != nil {
			t.Fatal(err)
		}
		r = f.v.ValidateTransaction(p, payment, 0)
		if r.Status != PendingFunding || !errors.Is(r.Err, state.ErrBalance) || r.View() != nil {
			t.Fatal("unfunded payment", r)
		}
	}
	for _, tc := range []struct {
		name   string
		parent *state.View
		tx     transaction.Transaction
		status Status
		err    error
	}{
		{"missing parent", nil, tx, MissingContext, state.ErrContext},
		{"nil transaction", p, nil, Invalid, transaction.ErrFormat},
		{"withdrawal", p, wd, Valid, nil},
		{"over reserve", p, f.withdrawal(0, 10, sender, "101"), Invalid, state.ErrReserve},
		{"not yet eligible", p, f.withdrawal(0, 2017, sender, "1"), Invalid, transaction.ErrValidity},
		{"expired", p, f.withdrawal(0, 0, sender, "1"), Invalid, transaction.ErrValidity},
		{"future", p, f.withdrawal(protocol.MaxFutureTimestamp+1, 10, sender, "1"), Invalid, transaction.ErrTimestamp},
		{"reward", p, must(transaction.NewFeePayment(recipient(dest, "0"))), Invalid, transaction.ErrFormat},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := f.v.ValidateTransaction(tc.parent, tc.tx, 0)
			if r.Status != tc.status || !errors.Is(r.Err, tc.err) || r.View() != nil {
				t.Fatal(r)
			}
		})
	}
	missing := *wd
	missing.GenesisTransactionHash = state.ID{}
	if r := f.v.ValidateTransaction(p, &missing, 0); r.Status != Invalid || !errors.Is(r.Err, state.ErrReserve) {
		t.Fatal("missing reserve", r)
	}
	before := bytes.Clone(p.Metadata())
	b := f.candidate(p, wd)
	r := f.v.ValidateBlock(p, b, block.MinimumBlockInterval)
	if r.Status != Valid || r.View() == nil {
		t.Fatal(r)
	}
	funded := r.View()
	for _, tc := range []struct {
		view   *state.View
		status Status
		err    error
	}{{p, PendingFunding, state.ErrBalance}, {funded, Valid, nil}} {
		if r := CheckTransfer(tc.view, sender, 0, amount("0.2001").Units()); r.Status != tc.status || !errors.Is(r.Err, tc.err) || r.View() != nil {
			t.Fatal(r)
		}
	}
	for _, payment := range []transaction.Transaction{tx, batch} {
		r := f.v.ValidateTransaction(funded, payment, block.MinimumBlockInterval)
		if r.Status != Valid || r.Err != nil || r.View() != nil {
			t.Fatal("funded payment", r)
		}
	}
	if r := f.v.ValidateTransaction(funded, wd, block.MinimumBlockInterval); r.Status != Invalid || !errors.Is(r.Err, state.ErrHistory) {
		t.Fatal("withdrawal replay", r)
	}
	if !bytes.Equal(p.Metadata(), before) || p.Audit() != nil || funded.Audit() != nil {
		t.Fatal("standalone validation mutated parent")
	}
}

func TestActiveGuards(t *testing.T) {
	f := setup()
	p := f.initial
	if a, err := NewActive(nil); a != nil || !errors.Is(err, state.ErrContext) {
		t.Fatal(a, err)
	}
	a := must(NewActive(p))
	if h, ok := a.Header(p.Tip()); !ok || h.Height != 0 {
		t.Fatal("genesis header unavailable")
	}
	if _, ok := a.Header(state.Hash{}); ok {
		t.Fatal("unknown header")
	}
	if err := a.RevertBlock(p.Tip()); !errors.Is(err, state.ErrParent) {
		t.Fatal(err)
	}
	b := f.candidate(p)
	r := f.v.ValidateBlock(p, b, block.MinimumBlockInterval)
	if r.Status != Valid || r.View() == nil {
		t.Fatal(r)
	}
	if next, err := NewActive(r.View()); next != nil || !errors.Is(err, state.ErrContext) {
		t.Fatal(next, err)
	}
	for _, invalid := range []Result{{}, failure(state.ErrContext)} {
		if err := a.ApplyBlock(invalid, block.MinimumBlockInterval); !errors.Is(err, ErrNotActive) || a.Snapshot() != p {
			t.Fatal(err)
		}
	}
	if err := a.ApplyBlock(r, block.MinimumBlockInterval-1); !errors.Is(err, ErrNotActive) || a.Snapshot() != p {
		t.Fatal(err)
	}
	if err := a.ApplyBlock(r, block.MinimumBlockInterval); err != nil {
		t.Fatal(err)
	}
	if err := a.RevertBlock(p.Tip()); !errors.Is(err, state.ErrParent) || a.Snapshot() != r.View() {
		t.Fatal(err)
	}
	if err := a.RevertBlock(b.Hash); err != nil || a.Snapshot() != p {
		t.Fatal(err)
	}
}

func TestMalformedBlockAdmission(t *testing.T) {
	f := setup()
	p := f.initial
	b := f.candidate(p)
	raw := must(b.MarshalBinary())
	q := f.v.NewPending(func() uint64 { return block.MinimumBlockInterval })
	if r := f.v.ValidateBlock(p, nil, block.MinimumBlockInterval); r.Status != Invalid || !errors.Is(r.Err, block.ErrFormat) {
		t.Fatal(r)
	}
	badHash := bytes.Clone(raw)
	badHash[0] ^= 1
	for _, frame := range [][]byte{nil, raw[:block.FixedSize-1], raw[:len(raw)-1], append(bytes.Clone(raw), 0), badHash} {
		if r := f.v.ValidateBytes(p, frame, block.MinimumBlockInterval); r.Status != Invalid || r.Err == nil || r.View() != nil {
			t.Fatal("malformed frame validated", r)
		}
		if r := q.Submit(p, frame); r.Status != Invalid || r.Err == nil {
			t.Fatal("malformed frame admitted", r)
		}
		if n, future, used := q.Stats(); n != 0 || future != 0 || used != 0 {
			t.Fatal("malformed frame consumed resources", n, future, used)
		}
	}
	if r := q.Submit(p, raw); r.Status != Valid {
		t.Fatal("valid frame rejected after malformed inputs", r)
	}
}

func TestPendingProtectionAndDiscard(t *testing.T) {
	f := setup()
	p := f.initial
	b := f.candidate(p)
	raw := must(b.MarshalBinary())
	q := f.v.NewPending(func() uint64 { return block.MinimumBlockInterval })
	pins, releases := 0, 0
	q.SetHistoryProtector(func(id state.Hash) (func(), error) {
		if id != p.Tip() {
			t.Fatal("wrong parent")
		}
		pins++
		if pins == 1 {
			return nil, state.ErrContext
		}
		return func() { releases++ }, nil
	})
	if r := q.Submit(p, raw); r.Status != MissingContext || !errors.Is(r.Err, state.ErrContext) {
		t.Fatal(r)
	}
	if n, future, used := q.Stats(); n != 0 || future != 0 || used != 0 || releases != 0 {
		t.Fatal("failed protection leaked resources")
	}
	if r := q.Submit(p, raw); r.Status != Valid {
		t.Fatal(r)
	}
	q.Saved(b.Hash)
	q.Discard(b.Hash)
	if q.ReadySize(b.Hash) != len(raw) || q.Retire(p.Tip()) || releases != 0 {
		t.Fatal("unclaimed frame was released")
	}
	frame := q.ReadyFrame(b.Hash)
	clear(frame)
	if !bytes.Equal(q.ReadyFrame(b.Hash), raw) {
		t.Fatal("ReadyFrame exposed queue storage")
	}
	if r, frame, ok := q.Take(p); !ok || r.Status != Valid || !bytes.Equal(frame, raw) {
		t.Fatal(r)
	}
	q.Saved(b.Hash)
	q.Saved(b.Hash)
	if releases != 1 || q.ReadySize(b.Hash) != len(raw) {
		t.Fatal("Saved did not transfer protection exactly once")
	}
	q.Discard(b.Hash)
	q.Discard(b.Hash)
	if n, future, used := q.Stats(); n != 0 || future != 0 || used != 0 || releases != 1 || !q.Retire(p.Tip()) {
		t.Fatal("discard leaked resources")
	}
	if r := q.Submit(p, raw); r.Status != Valid {
		t.Fatal("discard incorrectly marked frame as delivered", r)
	}
	if _, _, ok := q.Take(p); !ok {
		t.Fatal("resubmitted frame unavailable")
	}
	q.Confirm(b.Hash)
	if releases != 2 {
		t.Fatal("confirmation did not release new protection")
	}
}

func TestPendingWorkAndFamilyIsolation(t *testing.T) {
	f := setup()
	p := f.initial
	first := f.candidate(p)
	other := f
	other.key = must(identity.GenerateKey())
	sender := identity.DeriveAddress(other.key.PublicKey())
	tx := must(transaction.NewTransfer(0, 10, other.key.PublicKey(), recipient(identity.Address{4}, "0.1"), amount("0.0001")))
	ctx := transaction.Context{ChainID: f.id}
	if err := ctx.Sign(tx, other.key); err != nil {
		t.Fatal(err)
	}
	second := other.candidate(p, tx, other.withdrawal(0, 10, sender, "0.1001"))
	q := f.v.NewPending(func() uint64 { return 2 * block.MinimumBlockInterval })
	if r := q.Submit(p, must(first.MarshalBinary())); r.Status != Valid {
		t.Fatal(r)
	}
	if r := q.Submit(p, must(second.MarshalBinary())); r.Status != Valid {
		t.Fatal(r)
	}
	childParent := mustResult(t, f.v.ValidateBlock(p, first, block.MinimumBlockInterval))
	child := f.candidate(childParent)
	if r := q.Submit(childParent, must(child.MarshalBinary())); r.Status != Valid {
		t.Fatal(r)
	}
	if r, _, ok := q.Take(p); !ok || r.View().Tip() != second.Hash {
		t.Fatal("greater work did not take priority over earlier arrival")
	}
	q.Confirm(second.Hash)
	if r, _, ok := q.Take(p); !ok || r.View().Tip() != first.Hash {
		t.Fatal("candidate from another family selected")
	}
	q.Confirm(first.Hash)
	if q.HasParent(p.Tip()) || !q.HasParent(childParent.Tip()) || !q.Retire(p.Tip()) || q.Retire(childParent.Tip()) {
		t.Fatal("retirement crossed families")
	}
	if r, _, ok := q.Take(childParent); !ok || r.View().Tip() != child.Hash {
		t.Fatal("child candidate lost")
	}
	q.Confirm(child.Hash)
}

func mustResult(t *testing.T, r Result) *state.View {
	t.Helper()
	if r.Status != Valid || r.Err != nil || r.View() == nil {
		t.Fatal(r)
	}
	return r.View()
}

func TestPendingInvalidInputs(t *testing.T) {
	f := setup()
	p := f.initial
	b := f.candidate(p)
	raw := must(b.MarshalBinary())
	q := f.v.NewPending(func() uint64 { return block.MinimumBlockInterval })
	if q.ReserveArrival(b.Header, b.Hash, Arrival{}) {
		t.Fatal("admitted zero arrival")
	}
	h := b.Header
	h.PowTarget = [64]byte{}
	if q.Reserve(h, b.Hash) {
		t.Fatal("admitted invalid work")
	}
	if r := q.RestoreLocal(p, raw, 0); r.Status != Invalid || !errors.Is(r.Err, block.ErrFormat) {
		t.Fatal(r)
	}
	if r, _, ok := q.Take(nil); ok || r.Status != MissingContext || !errors.Is(r.Err, state.ErrContext) {
		t.Fatal(r)
	}
	if r := q.RetryFuture(nil); len(r) != 1 || r[0].Status != MissingContext || !errors.Is(r[0].Err, state.ErrContext) {
		t.Fatal(r)
	}
	if r := q.Submit(nil, raw); r.Status != MissingContext || !errors.Is(r.Err, state.ErrContext) {
		t.Fatal(r)
	}
	badHash := bytes.Clone(raw)
	badHash[0] ^= 1
	for _, frame := range [][]byte{nil, badHash} {
		if r := q.DeferContext(f.initial.Config(), frame); r.Status != Invalid || r.Err == nil {
			t.Fatal(r)
		}
	}
	if q.ReadyFrame(b.Hash) != nil || q.ReadySize(b.Hash) != 0 {
		t.Fatal("unvalidated frame marked ready")
	}
	if n, future, used := q.Stats(); n != 0 || future != 0 || used != 0 {
		t.Fatal("invalid inputs leaked queue resources")
	}
}
