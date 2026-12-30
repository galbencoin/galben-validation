# galben-validation

Provides Galben block and transaction validation and pending block management.

This repository is an internal Go module of the Galben node (`galben.org/node/internal/validation`).

## Features

- Full block and standalone transaction validation
- Pending and future block processing
- Active state application and rollback

## Validator

Create a `Validator` with `New` and a set of `Limits`. It checks candidates against an immutable parent view and never selects a branch or writes to disk.

| Method | Purpose |
| --- | --- |
| `ValidateBytes` | Decodes and validates a serialized block |
| `ValidateBlock` | Validates a decoded block. Do not modify it during the call. |
| `ValidateTransaction` | Validates an individual transaction for the next height without reserving funds |

Block validation checks the structure, parent, activity window, timing, preliminary proof of work, commitments and signatures first. Then it evaluates the state transition, stake, rewards, final proof of work and activity proof.

`DefaultLimits` returns these values:

| Limit | Default |
| --- | ---: |
| `MaxConcurrentBlockValidations` | 2 |
| `MaxSignatureWorkers` | `GOMAXPROCS` |
| `MaxPendingBlocks` | 128 |
| `MaxFutureBlocks` | 128 |
| `MaxPendingBlocksMemory` | 512 MiB |

## Results

| Status | Meaning |
| --- | --- |
| `Valid` | All checks passed. |
| `Invalid` | A rule was broken. `Err` holds the cause. |
| `MissingContext` | Required branch data is not available. |
| `PendingValidation` | The timestamp is too far ahead of the local clock. |
| `PendingActivation` | The block is valid but its activation time has not been reached. |
| `PendingFunding` | The transaction is valid but the sender lacks funds at the next height. |
| `Duplicate` | The block or transaction is already known. |
| `ResourceLimit` | A local queue limit was reached. |

## Pending blocks

`Pending` keeps validated blocks until activation. It admits one candidate per producer and parent. Among eligible siblings it selects the one with the most work, then the earliest arrival.

When a limit is reached, a new block displaces waiting remote blocks that rank below it by accumulated work and then height. Local blocks and blocks claimed by `Take` are never displaced. If this does not free enough space, the new block receives `ResourceLimit`. `CanReplace` reports whether any waiting block ranks above a tip.

`Reserve` keeps the arrival position of a compact announcement while the block is reconstructed. A reservation lasts 30 seconds by default and later announcements do not extend it. Frames that wait for context or for the local clock expire after 15 minutes. `RetryFuture` validates the frames that the local clock now accepts, and `Promoted` returns their hashes once.

`Due` reports whether a parent has an eligible candidate, without its context. `Take` claims it and rechecks its context. Finish each claim with `Confirm`, `Discard` or `Release`. Call `Sweep` periodically to remove expired entries.

## Active state

`Active` publishes one view at a time in memory. `ApplyBlock` requires a result based on the current view and a reached activation time. `RevertBlock` restores the previous view while its undo data is retained. The node uses `galben-ledger` for durable activation instead.

## Flow

```text
Submit(parent view, frame)
  -> ValidateBytes   structure, parent, timing, work, signatures, state, proofs
  -> Invalid         reject
  -> clock too far   keep the frame and check it again with RetryFuture
  -> otherwise       occupy the slot of the producer and parent

activation time reached
  -> Due(parent) -> Take(parent view) -> the ledger stores and activates the block
  -> Confirm, Discard or Release
```

`Take` validates the block again unless its transition is still cached. A result is never applied to a parent other than the one it was checked against.

## Ports and adapters

`Pending` receives its storage dependencies as functions. `galben-ledger` installs them at startup, and the queue works without them in tests.

| Port | Installed with | Purpose |
| --- | --- | --- |
| `now func() uint64` | `NewPending` | Local clock in Unix seconds |
| `protect` | `SetHistoryProtector` | Prevents pruning of the history that a queued block needs |
| `save`, `drop` | `SetLocalStore` | Durable journal of blocks mined by this node |
| `guard` | `SetRecoveryGuard` | Keeps space for local blocks recovered after a restart |

The hooks run under the queue lock and must not call back into `Pending`.

| Consumer | Uses |
| --- | --- |
| `galben-ledger` | `Validator` and `Pending` for every candidate block |
| `galben-mempool` | `CheckStandalone`, `CheckTransfer`, `CheckWithdrawal` and `Validator` |
| `galben-mining` | `Validator`, to check a mined block before submitting it |
| `galben-storage-disk` | `Validator`, in `Frame.Validate`, to check a decoded frame without decoding it again |
| `galben-config` | `Limits` and `DefaultLimits` |

## Example

```go
package validation_test

import (
	"fmt"
	"time"

	"galben.org/node/internal/state"
	"galben.org/node/internal/validation"
)

// check validates one received frame against the active view.
func check(parent *state.View, raw []byte) (*state.View, error) {
	v, err := validation.New(validation.DefaultLimits())
	if err != nil {
		return nil, err
	}
	r := v.ValidateBytes(parent, raw, uint64(time.Now().Unix()))
	switch r.Status {
	case validation.Valid, validation.PendingActivation:
		return r.View(), nil
	default:
		// Err is nil for PendingValidation, so report the status too.
		return nil, fmt.Errorf("block not accepted (status %d): %v", r.Status, r.Err)
	}
}
```

Create one `Validator` for the whole node. Its limits only work if every caller shares it.

## Requirements

- Go 1.27.4 or later, as specified in `go.mod`.
- The Galben module versions pinned in `go.mod`, from the module cache or a configured proxy. To work on several modules together, add their sibling checkouts to a local Go workspace.

## Build

This is a library, so `go build` only checks that it compiles. Build it once for each profile:

```sh
go build ./...
go build -tags=testnet ./...
```

## Testing

Run both build profiles from this repository directory:

```sh
go test ./...
go test -tags=testnet ./...
```

`TestFullFeeWindow` validates a chain of 2,017 blocks. Add `-short` to skip it.

## License

Released into the public domain under the Unlicense. See [LICENSE](LICENSE) for details.
