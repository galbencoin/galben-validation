package validation

import (
	"math"
	"math/big"

	"galben.org/node/internal/identity"
	"galben.org/node/internal/state"
	"galben.org/node/internal/transaction"
)

// ValidateTransaction neither reserves funds nor updates either replay history.
// PendingFunding is advisory: another entry in a candidate may cover the debit.
func (v *Validator) ValidateTransaction(parent *state.View, tx transaction.Transaction, now uint64) Result {
	if parent == nil {
		return failure(state.ErrContext)
	}
	if parent.Height() == math.MaxUint64 {
		return failure(transaction.ErrValidity)
	}
	if err := transaction.ValidateStandalone(tx, now, parent.Height()+1); err != nil {
		return failure(err)
	}
	ctx := transaction.Context{ChainID: parent.Config().ChainID}
	var key identity.PublicKey
	var ts uint64
	cost := new(big.Int)
	switch x := tx.(type) {
	case *transaction.Transfer:
		key, ts = x.SenderPublicKey, x.Timestamp
		cost.Add(x.Amount.Units(), x.Fee.Units())
	case *transaction.BatchTransfer:
		key, ts = x.SenderPublicKey, x.Timestamp
		cost = x.Fee.Units()
		for _, r := range x.Recipients {
			cost.Add(cost, r.Amount.Units())
		}
	case *transaction.GenesisWithdrawal:
		if last, ok := parent.WithdrawalHistory(x.RecipientAddress); ok && x.Timestamp <= last.Timestamp {
			return failure(state.ErrHistory)
		}
		n, ok := parent.Reserve(x.GenesisTransactionHash)
		if !ok || x.Amount.Cmp(n) > 0 {
			return failure(state.ErrReserve)
		}
		return Result{Status: Valid}
	default:
		return failure(transaction.ErrFormat)
	}
	sender := identity.DeriveAddress(key)
	if last, ok := parent.TransferHistory(sender); ok && ts <= last.Timestamp {
		return failure(state.ErrHistory)
	}
	if err := v.verify(&ctx, tx, key); err != nil {
		return failure(err)
	}
	a := parent.Account(sender)
	// Both version 1 schedules mature at the next height.
	funds := a.AvailableBalance.Units()
	funds.Add(funds, a.LockedBalance.Units()).Add(funds, a.ImmatureBalance.Units())
	if funds.Cmp(cost) < 0 {
		return Result{Status: PendingFunding, Err: state.ErrBalance}
	}
	return Result{Status: Valid}
}
