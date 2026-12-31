// Package validation checks candidates against an immutable parent. Fork
// choice and durable storage are separate from local consensus validation.
package validation

import (
	"errors"
	"fmt"
	"log/slog"
	"math"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"galben.org/node/internal/block"
	"galben.org/node/internal/identity"
	"galben.org/node/internal/poas/asr"
	"galben.org/node/internal/protocol"
	"galben.org/node/internal/state"
	"galben.org/node/internal/transaction"
)

// Status classifies the outcome of a validation.
type Status uint8

// Outcomes of a validation. Only Invalid is a permanent failure. The zero
// value is Invalid, so an unset result is never accepted.
const (
	Invalid Status = iota
	Valid
	MissingContext
	PendingValidation
	PendingActivation
	PendingFunding
	Duplicate
	ResourceLimit
)

// Result is the outcome for one candidate. A result with changes can be
// applied later. The verified field is true once the header and signature are
// authentic.
type Result struct {
	Status   Status
	Err      error
	changes  *state.ChangeSet
	verified bool
}

// View returns the state after the block, or nil if it was not evaluated.
func (r Result) View() *state.View {
	if r.changes == nil {
		return nil
	}
	return r.changes.Result()
}

// failure maps an error to a status. Missing branch data is not the fault of
// the candidate.
func failure(err error) Result {
	if errors.Is(err, state.ErrContext) {
		return Result{Status: MissingContext, Err: err}
	}
	return Result{Status: Invalid, Err: err}
}

// Limits bounds the local resources used for validation and pending blocks.
type Limits struct {
	MaxConcurrentBlockValidations, MaxSignatureWorkers int
	MaxPendingBlocks, MaxFutureBlocks                  int
	MaxPendingBlocksMemory                             uint64
}

// DefaultLimits returns the limits used when the node does not set its own.
func DefaultLimits() Limits { return Limits{2, runtime.GOMAXPROCS(0), 128, 128, 512 << 20} }

// Validator runs the checks. It is stateless apart from two semaphores, so it
// can be shared by several goroutines.
type Validator struct {
	limits                Limits
	slots, signatureSlots chan struct{}
	logger                *slog.Logger
}

// New creates a validator. All limits must be positive.
func New(l Limits) (*Validator, error) {
	if l.MaxConcurrentBlockValidations < 1 || l.MaxSignatureWorkers < 1 || l.MaxPendingBlocks < 1 || l.MaxFutureBlocks < 1 || l.MaxPendingBlocksMemory == 0 {
		return nil, errors.New("invalid validation limits")
	}
	return &Validator{limits: l, slots: make(chan struct{}, l.MaxConcurrentBlockValidations), signatureSlots: make(chan struct{}, l.MaxSignatureWorkers)}, nil
}

// CheckStandalone checks the next height and transaction rules without
// verifying signatures or consulting account state.
func CheckStandalone(parent *state.View, tx transaction.Transaction, now uint64) error {
	if parent == nil {
		return state.ErrContext
	}
	if parent.Height() == math.MaxUint64 {
		return transaction.ErrValidity
	}
	if err := transaction.ValidateStandalone(tx, now, parent.Height()+1); err != nil {
		return err
	}
	r := block.RulesFor(parent.Config())
	if block.TransactionSize(tx, r) > StandaloneCapacity(parent) {
		return transaction.ErrFormat
	}
	return nil
}

// StandaloneCapacity returns the space for one encoded transaction after
// mandatory entries at the next height, or zero when no slot is available.
func StandaloneCapacity(parent *state.View) int {
	if parent == nil || parent.Height() == math.MaxUint64 {
		return 0
	}
	r := block.RulesFor(parent.Config())
	count, size := block.RewardPaymentCount, block.MinOrdinaryBlockSize
	if parent.Height()+1 >= r.StakeActivationHeight {
		count++
		size += transaction.StakeDepositSize
	}
	if r.MaxTransactionsPerBlock <= count {
		return 0
	}
	return r.MaxBlockSize - size
}

// rulesForParent uses the compiled rules when the parent is unknown.
func rulesForParent(parent *state.View) block.Rules {
	if parent == nil {
		return block.DefaultRules()
	}
	return block.RulesFor(parent.Config())
}

// checkFrame verifies commitments without consulting parent state.
func checkFrame(c block.Checked, cfg protocol.NetworkConfig) error {
	b := c.Block()
	if b.Header.Height == 0 {
		return block.ErrFormat
	}
	if err := b.CheckPreliminaryPoW(cfg.Consensus); err != nil {
		return err
	}
	return c.Verify(cfg.ChainID)
}

// checkDeferred authenticates a frame whose parent is not available yet.
func (v *Validator) checkDeferred(cfg protocol.NetworkConfig, raw []byte) (block.Header, error) {
	v.slots <- struct{}{}
	defer func() { <-v.slots }()
	c, err := block.Decode(raw, block.RulesFor(cfg))
	if err != nil {
		return block.Header{}, err
	}
	return c.Block().Header, checkFrame(c, cfg)
}

// ValidateBytes gates deserialization as well as validation.
func (v *Validator) ValidateBytes(parent *state.View, raw []byte, now uint64) Result {
	v.slots <- struct{}{}
	defer func() { <-v.slots }()
	c, err := block.Decode(raw, rulesForParent(parent))
	if err != nil {
		return failure(err)
	}
	return v.validate(parent, c, now)
}

// ValidateBlock requires that the caller not mutate b during the call.
func (v *Validator) ValidateBlock(parent *state.View, b *block.Block, now uint64) Result {
	v.slots <- struct{}{}
	defer func() { <-v.slots }()
	if b == nil || b.Header.Version != block.Version || b.Header.Height == 0 {
		return failure(block.ErrFormat)
	}
	c, err := b.Check(rulesForParent(parent))
	if err != nil {
		return failure(err)
	}
	return v.validate(parent, c, now)
}

// validate runs the checks that do not need the state first, ordered by cost,
// and leaves the transition for the end. The body was checked with the rules of
// the parent.
func (v *Validator) validate(parent *state.View, c block.Checked, now uint64) (result Result) {
	start := time.Now()
	defer func() { v.logBlock(c.Block(), result, time.Since(start)) }()
	rules, h := c.Rules(), &c.Block().Header
	if h.Height == 0 {
		return failure(block.ErrFormat)
	}
	// The candidate must extend exactly this parent.
	if parent == nil || h.PreviousBlockHash != parent.Tip() {
		return failure(state.ErrContext)
	}
	if parent.Height() == math.MaxUint64 || h.Height != parent.Height()+1 {
		return failure(state.ErrParent)
	}
	prev, ok := parent.Header(parent.Height())
	if !ok {
		return failure(state.ErrContext)
	}
	branch, err := parent.Ancestors()
	if err != nil {
		return failure(err)
	}
	if err := asr.WindowSize(rules.ASRWindow).CheckWindow(h.Height, h.PreviousBlockHash, branch); err != nil {
		return failure(err)
	}
	if h.FirstBlockHash != branch[0].Hash {
		return failure(asr.ErrWindow)
	}
	timing, err := protocol.BlockInterval(rules.MinimumBlockInterval).CheckBlock(h.Timestamp, h.ActivationTimestamp, prev.ActivationTimestamp, now)
	if err != nil {
		return failure(err)
	}
	// Check hash, preliminary work, producer signature and Merkle root.
	if err := checkFrame(c, parent.Config()); err != nil {
		return failure(err)
	}
	if timing == protocol.PendingValidation {
		return Result{Status: PendingValidation, verified: true}
	}
	r := v.validateTransition(parent, c, branch, timing)
	r.verified = true
	return r
}

// validateTransition checks everything that depends on account state. The
// exact target needs the real fees, so the final proof of work is checked
// here.
func (v *Validator) validateTransition(parent *state.View, c block.Checked, branch []asr.Ancestor, timing protocol.TimeStatus) Result {
	cfg, b := parent.Config(), c.Block()
	h := &b.Header
	ctx := h.Context(cfg.ChainID)
	// Two transactions in the block cannot share an identifier.
	ids := make(map[state.ID]struct{}, len(b.Body))
	for i, tx := range b.Body {
		id, err := ctx.Hash(tx)
		if err != nil {
			return failure(err)
		}
		if _, ok := ids[id]; ok {
			return failure(fmt.Errorf("entry %d: %w", i, state.ErrDuplicate))
		}
		ids[id] = struct{}{}
	}
	if err := v.verifyAll(&ctx, b.Body); err != nil {
		return failure(err)
	}
	t, err := parent.PrepareChecked(c)
	if err != nil {
		return failure(err)
	}
	if err := t.CheckStake(); err != nil {
		return failure(err)
	}
	if err := t.CheckRewards(); err != nil {
		return failure(err)
	}
	if err := cfg.Consensus.Verify(h.Height, t.Fees(), b.Hash, h.PowTarget); err != nil {
		return failure(err)
	}
	proof := asr.Proof{FirstBlockHash: h.FirstBlockHash, ActivityProof: h.ActivityProof}
	if err := proof.VerifyWindow(asr.WindowSize(c.Rules().ASRWindow), cfg.ChainID, h.PublicKey, h.Height, h.PreviousBlockHash, branch); err != nil {
		return failure(err)
	}
	changes, err := t.Finish()
	if err != nil {
		return failure(err)
	}
	status := Valid
	if timing == protocol.PendingActivation {
		status = PendingActivation
	}
	return Result{Status: status, changes: changes}
}

// verify checks one signature within the global limit of workers.
func (v *Validator) verify(ctx *transaction.Context, tx transaction.Transaction, key identity.PublicKey) error {
	v.signatureSlots <- struct{}{}
	defer func() { <-v.signatureSlots }()
	return ctx.Verify(tx, key)
}

// Workers write disjoint error slots. Report the first failing entry in wire order.
func (v *Validator) verifyAll(ctx *transaction.Context, body block.Body) error {
	var next atomic.Int64
	errs := make([]error, len(body))
	var wg sync.WaitGroup
	for i := 0; i < min(len(body), v.limits.MaxSignatureWorkers); i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				j := int(next.Add(1) - 1)
				if j >= len(body) {
					return
				}
				// Rewards and genesis withdrawals carry no signature.
				switch x := body[j].(type) {
				case *transaction.Transfer:
					errs[j] = v.verify(ctx, x, x.SenderPublicKey)
				case *transaction.BatchTransfer:
					errs[j] = v.verify(ctx, x, x.SenderPublicKey)
				case *transaction.StakeDeposit:
					errs[j] = v.verify(ctx, x, x.SenderPublicKey)
				}
			}
		}()
	}
	wg.Wait()
	for j, err := range errs {
		if err != nil {
			return fmt.Errorf("signature %d: %w", j, err)
		}
	}
	return nil
}
