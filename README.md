# galben-validation

Provides Galben block and transaction validation and pending block management.

This repository is an internal Go module of the Galben node (`galben.org/node/internal/validation`).

## Features

- Full block and standalone transaction validation
- Pending and future block processing
- Active state application and rollback

## Requirements

- Go 1.27.4 or later, as specified in `go.mod`.
- The related Galben modules in sibling directories, using the shared Go workspace.

## Testing

Run from this repository directory:

```sh
go test ./...
```

## License

Released into the public domain under the Unlicense. See [LICENSE](LICENSE) for details.
