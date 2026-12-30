package validation

import (
	"math/big"

	"galben.org/node/internal/identity"
	"galben.org/node/internal/state"
	"galben.org/node/internal/transaction"
)

// ValidateTransaction neither reserves funds nor updates either replay history.
// PendingFunding is advisory: another entry in a candidate may cover the debit.
func (v *Validator) ValidateTransaction(parent *state.View, tx transaction.Transaction, now uint64) Result {
	if err := CheckStandalone(parent, tx, now); err != nil {
		return failure(err)
	}
	ctx := transaction.Context{ChainID: parent.Config().ChainID}
	var key identity.PublicKey
	var ts uint64
	cost := new(big.Int)
	// Calculate the total debit, including the fee.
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
		return CheckWithdrawal(parent, x.RecipientAddress, x.Timestamp, x.GenesisTransactionHash, x.Amount.Units())
	default:
		return failure(transaction.ErrFormat)
	}
	sender := identity.DeriveAddress(key)
	return checkTransfer(parent, sender, ts, cost, func() error {
		return v.verify(&ctx, tx, key)
	})
}

// CheckWithdrawal checks the state of a structurally valid withdrawal.
func CheckWithdrawal(parent *state.View, address state.Address, ts uint64, source state.ID, cost *big.Int) Result {
	if last, ok := parent.WithdrawalHistory(address); ok && ts <= last.Timestamp {
		return failure(state.ErrHistory)
	}
	n, ok := parent.Reserve(source)
	if !ok || cost.Cmp(n.Units()) > 0 {
		return failure(state.ErrReserve)
	}
	return Result{Status: Valid}
}

// CheckTransfer rechecks history and funding for an already verified payment.
func CheckTransfer(parent *state.View, sender state.Address, ts uint64, cost *big.Int) Result {
	return checkTransfer(parent, sender, ts, cost, nil)
}

// checkTransfer checks history, signature and funds in that order. A nil
// verify skips the signature.
func checkTransfer(parent *state.View, sender state.Address, ts uint64, cost *big.Int, verify func() error) Result {
	// A sender must use increasing timestamps while its history is active.
	if last, ok := parent.TransferHistory(sender); ok && ts <= last.Timestamp {
		return failure(state.ErrHistory)
	}
	if verify != nil {
		if err := verify(); err != nil {
			return failure(err)
		}
	}
	funds := parent.NextFunds(sender)
	if funds.Cmp(cost) < 0 {
		return Result{Status: PendingFunding, Err: state.ErrBalance}
	}
	return Result{Status: Valid}
}
