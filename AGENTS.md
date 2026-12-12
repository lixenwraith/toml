This is a contract, not a suggestion.

This file holds what agents need to know of toml alone. The rules every
lixenwraith repository shares are in [AGENTS-COMMON.md](AGENTS-COMMON.md), and
they bind every repository in the task: read them before this file. Line 1 of each
copy is its version; `head -n1 ../*/AGENTS-COMMON.md` lists the copies in the
task's checkouts, and where another lixenwraith repository's copy is higher than
this one's, read that copy first. Where this file and AGENTS-COMMON.md disagree,
this file holds for toml.

# toml

A deterministic TOML subset encoder, decoder and formatter using Go standard
library, with a macro expander for parsed documents (`macro`).

## Scope

- The module imports only the standard library.
- The module is at v0: a change may break the API or what the encoder writes, and
  takes the next minor version; never hold or narrow a fix for backward
  compatibility.

## Gates

`go build ./...`, `go vet ./...`, `gofmt -l` on changed files and `go test ./...`.
- A change to code a fuzz target reads runs that target a minute
  (`go test -run '^$' -fuzz '^FuzzRoundTrip$' -fuzztime=1m`).
- CI runs the `-race` tests, with the `GOARCH=386` tests and the fuzz targets.
