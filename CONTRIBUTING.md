# Contributing to MaxIOFS

Thank you for helping. Everyone taking part follows the
[code of conduct](CODE_OF_CONDUCT.md).

## Where to go

| You have | Go to |
|----------|-------|
| A question or an idea | [Discussions](https://github.com/MaxIOFS/MaxIOFS/discussions) |
| A bug | [Issues](https://github.com/MaxIOFS/MaxIOFS/issues), with the version, the steps to reproduce it and the log lines |
| A vulnerability | [In private](SECURITY.md), never in an issue |
| A large change in mind | An issue first, to agree on the approach |

## Build and run

You need Go 1.27.5 or later and Node.js 24 or later.

```bash
git clone https://github.com/MaxIOFS/MaxIOFS.git
cd MaxIOFS
make build                        # console and server
./build/maxiofs --data-dir ./data
```

The console is at `http://127.0.0.1:8081` (`admin` / `admin`) and S3 at
`http://127.0.0.1:8080`. The [architecture](docs/internals/architecture.md)
says what each package does.

## Test

```bash
go test ./internal/bucket/        # the package you changed
go test -timeout 30m ./...        # everything: the default 10 minutes are not enough
cd web/frontend && npm run test:run
```

[TESTING.md](TESTING.md) has the rest.

## Pull requests

- One change in each pull request.
- A test that fails without the change.
- All tests pass, and `gofmt` has nothing to say.
- A line in [CHANGELOG.md](CHANGELOG.md), under *Unreleased*, for a change users
  notice, and the pages of `docs/` it makes wrong.

What you contribute is released under the [MIT license](LICENSE).

## Governance

[Aluisco Ricardo](https://github.com/aluisco) maintains MaxIOFS: reviews and
merges the changes, makes the releases and answers the security reports. What
goes into the product is discussed in the open, in Issues and Discussions, and
the maintainer decides.
