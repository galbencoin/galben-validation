// Chain longer than the fee window. Skipped with -short.

package validation

import (
	"testing"

	"galben.org/node/internal/block"

	"galben.org/node/internal/identity"
	"galben.org/node/internal/transaction"
)

// Cross the ASR and fee-window boundaries on a locally verified chain.
func TestFullFeeWindow(t *testing.T) {
	if testing.Short() {
		t.Skip("long chain")
	}
	f := setup()
	a := must(NewActive(f.initial))
	address := identity.DeriveAddress(f.key.PublicKey())
	f.reward = address
	var firstHash [64]byte
	for h := uint64(1); h <= 2017; h++ {
		p := a.Snapshot()
		var extra []transaction.Transaction
		if h == 1 {
			extra = append(extra, f.withdrawal(0, 2016, address, "1"))
		}
		if h >= 11 {
			stake := must(transaction.NewStakeDeposit(f.key.PublicKey(), amount("5"), amount("0.0001")))
			ctx := transaction.Context{ChainID: f.id, PreviousBlockHash: p.Tip(), PublicKey: f.key.PublicKey()}
			if err := ctx.Sign(stake, f.key); err != nil {
				t.Fatal(err)
			}
			extra = append(extra, stake)
		}
		b := f.candidate(p, extra...)
		if h == 1 {
			firstHash = b.Hash
		}
		if h == 1001 && b.Header.FirstBlockHash != firstHash {
			t.Fatal("ASR did not advance")
		}
		if h == 2017 && b.Body[0].(*transaction.BlockSubsidy).Amount != amount("9.99995") {
			t.Fatal("median discount")
		}
		r := f.v.ValidateBlock(p, b, h*block.MinimumBlockInterval)
		if r.Status != Valid || a.ApplyBlock(r, h*block.MinimumBlockInterval) != nil {
			t.Fatal(h, r)
		}
		if h > 10 {
			a.DropUndoThrough(h - 10)
		}
		if _, ok := a.Snapshot().WithdrawalHistory(address); ok != (h < 2016) {
			t.Fatal("history expiry", h)
		}
	}
	if _, ok := a.Header(firstHash); !ok {
		t.Fatal("missing full header")
	}
	if err := a.Snapshot().Audit(); err != nil {
		t.Fatal(err)
	}
	if err := a.RevertBlock(a.Snapshot().Tip()); err != nil {
		t.Fatal(err)
	}
	if err := a.RevertBlock(a.Snapshot().Tip()); err != nil {
		t.Fatal(err)
	}
	if _, ok := a.Snapshot().WithdrawalHistory(address); !ok {
		t.Fatal("expired history not restored")
	}
}
