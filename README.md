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

## Requirements

- Go 1.27.4 or later, as specified in `go.mod`.
- The Galben module versions pinned in `go.mod`, from the module cache or a configured proxy. To work on several modules together, add their sibling checkouts to a local Go workspace.

## Testing

Run both build profiles from this repository directory:

```sh
go test ./...
go test -tags=testnet ./...
```

`TestFullFeeWindow` validates a chain of 2,017 blocks. Add `-short` to skip it.

## License

Released into the public domain under the Unlicense. See [LICENSE](LICENSE) for details.
