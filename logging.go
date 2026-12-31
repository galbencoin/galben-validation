package validation

import (
	"encoding/hex"
	"errors"
	"log/slog"
	"time"

	"galben.org/node/internal/block"
	"galben.org/node/internal/identity"
	"galben.org/node/internal/monetary"
	"galben.org/node/internal/poas/asr"
	"galben.org/node/internal/poas/pow"
	"galben.org/node/internal/protocol"
	"galben.org/node/internal/state"
	"galben.org/node/internal/transaction"
)

// NewWithLogger creates a validator with an optional diagnostic logger. The
// queues of the validator use the same one.
func NewWithLogger(l Limits, logger *slog.Logger) (*Validator, error) {
	v, err := New(l)
	if err != nil {
		return nil, err
	}
	if logger != nil {
		v.logger = logger.With("component", "validation")
	}
	return v, nil
}

// discard receives the messages of a validator without a logger.
var discard = slog.New(slog.DiscardHandler)

// log returns the logger of the validator. It is never nil.
func (v *Validator) log() *slog.Logger {
	if v.logger == nil {
		return discard
	}
	return v.logger
}

// hashValue formats a hash only if its message is written.
type hashValue state.Hash

// LogValue returns the hash in hexadecimal.
func (h hashValue) LogValue() slog.Value { return slog.StringValue(hex.EncodeToString(h[:])) }

// logBlock records the outcome of a complete block validation.
func (v *Validator) logBlock(b *block.Block, r Result, elapsed time.Duration) {
	v.log().Debug("[validation] Block validated", "height", b.Header.Height, "block_id", hashValue(b.Hash), "status", r.Status.String(), "cause", Cause(r.Err),
		"transactions", b.Header.TransactionCount, "duration", elapsed)
}

// logEntry records a change of a queued block. The caller holds q.mu.
func (q *Pending) logEntry(message string, e *entry) {
	q.validator.log().Debug(message, "block_id", hashValue(e.hash), "local", e.local, "ready", len(q.ready), "deferred", len(q.future),
		"used_bytes", q.used, "limit_bytes", q.validator.limits.MaxPendingBlocksMemory)
}

// String returns the stable name of a status.
func (s Status) String() string {
	switch s {
	case Invalid:
		return "invalid"
	case Valid:
		return "valid"
	case MissingContext:
		return "missing_context"
	case PendingValidation:
		return "pending_validation"
	case PendingActivation:
		return "pending_activation"
	case PendingFunding:
		return "pending_funding"
	case Duplicate:
		return "duplicate"
	case ResourceLimit:
		return "resource_limit"
	}
	return "unknown"
}

// Cause returns a stable category of a validation error that is safe to log. It
// never includes the text of the error.
func Cause(err error) string {
	switch {
	case err == nil:
		return "none"
	case errors.Is(err, state.ErrContext):
		return "missing_context"
	case errors.Is(err, state.ErrParent):
		return "unexpected_parent"
	case errors.Is(err, state.ErrHistory):
		return "used_timestamp"
	case errors.Is(err, state.ErrBalance):
		return "insufficient_funds"
	case errors.Is(err, state.ErrReserve):
		return "genesis_reserve"
	case errors.Is(err, state.ErrStake):
		return "invalid_stake"
	case errors.Is(err, state.ErrReward):
		return "invalid_rewards"
	case errors.Is(err, state.ErrDuplicate):
		return "duplicate_transaction"
	case errors.Is(err, state.ErrConservation), errors.Is(err, monetary.ErrOverflow), errors.Is(err, monetary.ErrUnderflow):
		return "invalid_amounts"
	case errors.Is(err, identity.ErrSignature):
		return "invalid_signature"
	case errors.Is(err, pow.ErrTarget):
		return "invalid_work"
	case errors.Is(err, asr.ErrWindow):
		return "invalid_activity_proof"
	case errors.Is(err, block.ErrHash), errors.Is(err, block.ErrMerkleRoot):
		return "commitment_mismatch"
	case errors.Is(err, block.ErrFormat), errors.Is(err, transaction.ErrFormat), errors.Is(err, protocol.ErrTrailingData):
		return "invalid_format"
	case errors.Is(err, transaction.ErrFee), errors.Is(err, transaction.ErrPayment):
		return "invalid_payment"
	case errors.Is(err, transaction.ErrValidity):
		return "outside_inclusion_window"
	case errors.Is(err, transaction.ErrTimestamp), errors.Is(err, protocol.ErrBeforeParent), errors.Is(err, protocol.ErrInvalidActivation), errors.Is(err, protocol.ErrTimeOverflow):
		return "invalid_time"
	case errors.Is(err, ErrCapacity):
		return "capacity"
	}
	return "other"
}
