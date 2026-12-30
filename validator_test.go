// Complete block validation and rejection of altered blocks.

package validation

import (
	"encoding/binary"
	"errors"
	"sync"
	"testing"

	"galben.org/node/internal/block"
	"galben.org/node/internal/genesis"
	"galben.org/node/internal/identity"
	"galben.org/node/internal/monetary"
	"galben.org/node/internal/poas/asr"
	"galben.org/node/internal/protocol"
	"galben.org/node/internal/state"
	"galben.org/node/internal/transaction"
)

func must[T any](value T, err error) T {
	if err != nil {
		panic(err)
	}
	return value
}
func amount(s string) monetary.Amount { return must(monetary.ParseGLB(s)) }
func recipient(a identity.Address, s string) transaction.Recipient {
	return transaction.Recipient{RecipientAddress: a, Amount: amount(s)}
}

type fixture struct {
	key     *identity.PrivateKey
	id      block.ChainID
	source  state.ID
	sources []state.ID
	reward  identity.Address
	initial *state.View
	v       *Validator
}

func setup() fixture {
	sk := must(identity.GenerateKey())
	id := block.ChainID{1}
	g := must(genesis.CreateGenesisBlock(id, 0, sk))
	c := protocol.NetworkConfig{Mode: protocol.CompiledNetworkMode, ChainID: id, GenesisBlockHash: g.Hash, Consensus: protocol.Consensus{BaseDifficulty: 1000, DifficultyGrowthInterval: 105120}}
	c.Consensus.BaseDifficulty = 2
	view := must(genesis.InitializeGenesisState(c, must(g.MarshalBinary())))
	ctx := g.Header.Context(id)
	var sources []state.ID
	for _, tx := range g.Body {
		sources = append(sources, must(ctx.Hash(tx)))
	}
	return fixture{sk, id, sources[0], sources, identity.Address{99}, view, must(New(DefaultLimits()))}
}

// Solve the low-difficulty synthetic header used only by these tests.
func seal(b *block.Block, id block.ChainID, key *identity.PrivateKey) {
	ctx := b.Header.Context(id)
	b.Header.MerkleRoot = must(b.Body.MerkleRoot(&ctx))
	for i := uint64(0); ; i++ {
		binary.BigEndian.PutUint64(b.Header.Nonce[8:], i)
		hash := must(b.Header.Hash())
		if string(hash[:]) < string(b.Header.PowTarget[:]) {
			break
		}
	}
	if err := b.Sign(id, key); err != nil {
		panic(err)
	}
}

func (f fixture) candidate(p *state.View, extra ...transaction.Transaction) *block.Block {
	height := p.Height() + 1
	prev, _ := p.Header(p.Height())
	pk := f.key.PublicKey()
	proof := must(asr.Generate(f.id, pk, height, p.Tip(), must(p.Ancestors())))
	fees := must(transaction.TotalFees(extra))
	subsidy := must(monetary.BlockSubsidy(height, must(p.FeeHistory())))
	pay := f.reward
	body := block.Body{
		must(transaction.NewBlockSubsidy(transaction.Recipient{RecipientAddress: pay, Amount: subsidy})),
		must(transaction.NewFeePayment(transaction.Recipient{RecipientAddress: pay, Amount: fees})),
	}
	body = append(body, extra...)
	b := &block.Block{Body: body, Header: block.Header{
		Height: height, Version: 1, PublicKey: pk, PreviousBlockHash: p.Tip(),
		Timestamp: prev.ActivationTimestamp, ActivationTimestamp: prev.ActivationTimestamp + block.MinimumBlockInterval,
		FirstBlockHash: proof.FirstBlockHash, ActivityProof: proof.ActivityProof,
		TransactionCount: uint32(len(body)), PowTarget: must(p.Config().Consensus.Target(height, fees)),
	}}
	seal(b, f.id, f.key)
	return b
}

func (f fixture) withdrawal(ts, until uint64, a identity.Address, n string) *transaction.GenesisWithdrawal {
	return must(transaction.NewGenesisWithdrawal(ts, until, f.source, recipient(a, n)))
}

func TestStateReversalAndAtomicity(t *testing.T) {
	f := setup()
	a := must(NewActive(f.initial))
	sender := identity.DeriveAddress(f.key.PublicKey())
	dest := identity.Address{2}
	wd := f.withdrawal(0, 3, sender, "0.1")
	tx := must(transaction.NewTransfer(0, 4, f.key.PublicKey(), recipient(dest, "0.0999"), amount("0.0001")))
	ctx := transaction.Context{ChainID: f.id}
	if err := ctx.Sign(tx, f.key); err != nil {
		t.Fatal(err)
	}
	if got := f.v.ValidateTransaction(f.initial, tx, 0); got.Status != PendingFunding {
		t.Fatal(got)
	}
	b := f.candidate(f.initial, tx, wd)
	if f.v.ValidateBlock(nil, b, block.MinimumBlockInterval).Status != MissingContext {
		t.Fatal("missing parent")
	}
	r := f.v.ValidateBlock(f.initial, b, block.MinimumBlockInterval-1)
	if r.Status != PendingActivation || a.ApplyBlock(r, block.MinimumBlockInterval-1) == nil {
		t.Fatal(r)
	}
	if err := a.ApplyBlock(r, block.MinimumBlockInterval); err != nil {
		t.Fatal(err)
	}
	p := a.Snapshot()
	if a.ApplyBlock(r, block.MinimumBlockInterval) == nil {
		t.Fatal("duplicate apply")
	}
	if p.Balance(dest) != amount("0.0999") || p.Balance(sender) != amount("0") {
		t.Fatal("joint debit")
	}
	if p.Account(identity.Address{99}).ImmatureBalance != amount("10.0001") {
		t.Fatal("immature rewards")
	}
	if p.Audit() != nil || p.Supply().TotalSupply.Uint64() != 1010*monetary.UnitsPerCoin {
		t.Fatal("supply")
	}
	if _, ok := p.TransferHistory(sender); !ok {
		t.Fatal("missing transfer history at zero balance")
	}
	if _, ok := p.WithdrawalHistory(sender); !ok {
		t.Fatal("missing withdrawal history")
	}
	if got := f.v.ValidateTransaction(p, tx, block.MinimumBlockInterval); !errors.Is(got.Err, state.ErrHistory) {
		t.Fatal(got)
	}
	if got := f.v.ValidateBlock(p, f.candidate(p, wd), 2*block.MinimumBlockInterval); !errors.Is(got.Err, state.ErrHistory) {
		t.Fatal(got)
	}
	dup := f.withdrawal(1, 4, dest, "1")
	if got := f.v.ValidateBlock(p, f.candidate(p, dup, dup), 2*block.MinimumBlockInterval); !errors.Is(got.Err, state.ErrDuplicate) {
		t.Fatal(got)
	}
	first, second := "60", "40"
	if protocol.CompiledNetworkMode == protocol.TestNetwork {
		first, second = "0.6", "0.31"
	}
	bad := f.candidate(p, f.withdrawal(1, 5, dest, first), f.withdrawal(2, 5, dest, second))
	if got := f.v.ValidateBlock(p, bad, 2*block.MinimumBlockInterval); !errors.Is(got.Err, state.ErrReserve) {
		t.Fatal(got)
	}
	reserve, _ := f.initial.Reserve(f.source)
	expected := must(reserve.Sub(amount("0.1")))
	if left, _ := p.Reserve(f.source); left != expected || p.Audit() != nil {
		t.Fatal("partial commit")
	}
	next := f.candidate(p)
	ok := f.v.ValidateBytes(p, must(next.MarshalBinary()), 2*block.MinimumBlockInterval)
	if ok.Status != Valid || a.ApplyBlock(ok, 2*block.MinimumBlockInterval) != nil {
		t.Fatal(ok)
	}
	if a.Snapshot().Balance(identity.Address{99}) != amount("10.0001") {
		t.Fatal("maturity")
	}
	if a.RevertBlock(next.Hash) != nil || a.Snapshot() != p {
		t.Fatal("undo")
	}
	if _, ok := a.Header(next.Hash); !ok {
		t.Fatal("lost complete header")
	}
	alt := f.candidate(p, f.withdrawal(3, 5, dest, "0.02"))
	if err := a.ApplyBlock(f.v.ValidateBlock(p, alt, 2*block.MinimumBlockInterval), 2*block.MinimumBlockInterval); err != nil {
		t.Fatal(err)
	}
	if a.Snapshot().Balance(dest) != amount("0.1199") || ok.View().Balance(dest) != amount("0.0999") {
		t.Fatal("branch isolation")
	}
	if a.RevertBlock(alt.Hash) != nil || a.RevertBlock(b.Hash) != nil || a.Snapshot() != f.initial {
		t.Fatal("genesis restoration")
	}
	if a.Snapshot().Audit() != nil {
		t.Fatal("audit")
	}
}

func TestStakeFundingAndMaturity(t *testing.T) {
	f := setup()
	staker := must(identity.GenerateKey())
	address := identity.DeriveAddress(staker.PublicKey())
	a := must(NewActive(f.initial))
	for h := uint64(1); h <= 10; h++ {
		p := a.Snapshot()
		var extra []transaction.Transaction
		if h <= 6 {
			extra = append(extra, must(transaction.NewGenesisWithdrawal((h-1)*block.MinimumBlockInterval, h, f.sources[h-1], recipient(address, "1"))))
		}
		b := f.candidate(p, extra...)
		r := f.v.ValidateBlock(p, b, block.MinimumBlockInterval*h)
		if r.Status != Valid || a.ApplyBlock(r, block.MinimumBlockInterval*h) != nil {
			t.Fatal(h, r)
		}
	}
	p := a.Snapshot()
	if _, ok := p.WithdrawalHistory(address); ok {
		t.Fatal("withdrawal should expire")
	}
	if _, ok := p.Header(1); !ok {
		t.Fatal("historical header")
	}
	stake := func(n string) *transaction.StakeDeposit {
		x := must(transaction.NewStakeDeposit(staker.PublicKey(), amount(n), amount("0.00000001")))
		ctx := transaction.Context{ChainID: f.id, PreviousBlockHash: p.Tip(), PublicKey: f.key.PublicKey()}
		if err := ctx.Sign(x, staker); err != nil {
			t.Fatal(err)
		}
		return x
	}
	for _, n := range []string{"4.99", "6"} {
		b := f.candidate(p, stake(n), must(transaction.NewGenesisWithdrawal(10*block.MinimumBlockInterval, 12, f.sources[6], recipient(address, "0.5"))))
		if r := f.v.ValidateBlock(p, b, 11*block.MinimumBlockInterval); !errors.Is(r.Err, state.ErrStake) {
			t.Fatal(n, r)
		}
	}
	bad := stake("5")
	bad.Signature[0] ^= 1
	if r := f.v.ValidateBlock(p, f.candidate(p, bad), 11*block.MinimumBlockInterval); r.Status != Invalid || !errors.Is(r.Err, identity.ErrSignature) {
		t.Fatal("invalid stake signature", r)
	}
	b := f.candidate(p, stake("2"), stake("3"))
	r := f.v.ValidateBlock(p, b, 11*block.MinimumBlockInterval)
	if r.Status != Valid || a.ApplyBlock(r, 11*block.MinimumBlockInterval) != nil {
		t.Fatal(r)
	}
	p = a.Snapshot()
	if p.Account(address).LockedBalance != amount("5") || p.Balance(address) != amount("0.99999998") || p.Audit() != nil {
		t.Fatal("stake aggregation")
	}
	b = f.candidate(p, stake("5"))
	r = f.v.ValidateBlock(p, b, 12*block.MinimumBlockInterval)
	if r.Status != Valid || r.View().Balance(address) != amount("0.99999997") || r.View().Audit() != nil {
		t.Fatal(r)
	}
	a.DropUndoThrough(11)
	if a.RevertBlock(p.Tip()) != state.ErrContext {
		t.Fatal("missing undo")
	}
	if _, ok := a.Header(p.Tip()); !ok {
		t.Fatal("pruned header")
	}
}

func TestInvalidCommitmentsAndSignatures(t *testing.T) {
	f := setup()
	p := f.initial
	b := f.candidate(p)
	b.Body[0].(*transaction.BlockSubsidy).Amount = amount("11")
	seal(b, f.id, f.key)
	if got := f.v.ValidateBlock(p, b, block.MinimumBlockInterval); !errors.Is(got.Err, state.ErrReward) {
		t.Fatal(got)
	}
	b = f.candidate(p)
	b.Header.ActivityProof[0] ^= 1
	seal(b, f.id, f.key)
	if got := f.v.ValidateBlock(p, b, block.MinimumBlockInterval); got.Status != Invalid {
		t.Fatal("ASR", got)
	}
	b = f.candidate(p)
	b.Header.PowTarget = must(p.Config().Consensus.Target(1, amount("0.01")))
	seal(b, f.id, f.key)
	if got := f.v.ValidateBlock(p, b, block.MinimumBlockInterval); got.Status != Invalid {
		t.Fatal("wrong final PoW", got)
	}
	tx := must(transaction.NewTransfer(0, 10, f.key.PublicKey(), recipient(identity.Address{2}, "1"), amount("0.0001")))
	b = f.candidate(p, tx)
	if got := f.v.ValidateBlock(p, b, block.MinimumBlockInterval); !errors.Is(got.Err, identity.ErrSignature) {
		t.Fatal(got)
	}
	if p.Audit() != nil {
		t.Fatal("state mutation")
	}
}

func TestConcurrentCandidates(t *testing.T) {
	f := setup()
	a := must(NewActive(f.initial))
	b := f.candidate(f.initial)
	var wg sync.WaitGroup
	wins := make(chan bool, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := f.v.ValidateBlock(f.initial, b, block.MinimumBlockInterval)
			if r.Status != Valid {
				t.Error(r)
			}
			if a.ApplyBlock(r, block.MinimumBlockInterval) == nil {
				wins <- true
			}
		}()
	}
	wg.Wait()
	if len(wins) != 1 {
		t.Fatal(len(wins))
	}
}

func TestBlockRejections(t *testing.T) {
	f := setup()
	first := f.candidate(f.initial)
	p := f.v.ValidateBlock(f.initial, first, block.MinimumBlockInterval).View()
	for _, tc := range []struct {
		name   string
		change func(*block.Block)
		reseal bool
		err    error
	}{
		{"producer signature", func(b *block.Block) { b.Signature[0] ^= 1 }, false, identity.ErrSignature},
		{"body commitment", func(b *block.Block) { b.Body[0].(*transaction.BlockSubsidy).RecipientAddress[0] ^= 1 }, false, nil},
		{"before parent", func(b *block.Block) { b.Header.Timestamp-- }, true, protocol.ErrBeforeParent},
		{"activation", func(b *block.Block) { b.Header.ActivationTimestamp++ }, true, protocol.ErrInvalidActivation},
		{"height", func(b *block.Block) { b.Header.Height++ }, true, state.ErrParent},
		{"first hash", func(b *block.Block) { b.Header.FirstBlockHash[0] ^= 1 }, true, asr.ErrWindow},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := f.candidate(p)
			tc.change(b)
			if tc.reseal {
				seal(b, f.id, f.key)
			}
			r := f.v.ValidateBlock(p, b, 2*block.MinimumBlockInterval)
			if r.Status != Invalid || r.Err == nil || tc.err != nil && !errors.Is(r.Err, tc.err) || r.View() != nil {
				t.Fatal(r)
			}
		})
	}
}
