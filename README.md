# bweb

A web origin whose servers compete. `bweb` serves websites kept in
[bstore](https://github.com/lightwebinc/bstore) buckets over plain HTTP: `GET`
and `HEAD`, free to the reader, behind whatever web server an operator already
runs.

> Experimental and private. Nothing here is frozen.

## What is here

| Path | What |
| --- | --- |
| `cmd/bweb` | the server |
| `internal/web` | sites, the deny list, the store interface and its S3 implementation |
| `cmd/probe` | a test tool: sequences of reads to a store over one connection |

## Run

```bash
go build -o bin/bweb ./cmd/bweb
bin/bweb -config bweb.json
```

Configuration and behavior: [docs/server.md](docs/server.md).

## Test

```bash
go vet ./... && go test -race ./...
```
