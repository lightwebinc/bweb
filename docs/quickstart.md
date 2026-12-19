# Quickstart

A static site, published to bstore and served by `bweb`, on one machine. The
script runs every step below and checks what a browser would get.

```bash
examples/quickstart/quickstart.sh            # run, check, tear down
KEEP=1 examples/quickstart/quickstart.sh     # leave it running
examples/quickstart/quickstart.sh down       # tear down a kept run
```

| Needs | |
| --- | --- |
| Linux | the script uses GNU `sed` and `sha256sum`; on macOS, run it in a Linux VM or container |
| Docker | with Compose v2 |
| AWS CLI | v2, for the put |
| curl | for the checks |
| Time | about ten minutes the first time: the images, and 100 blocks of a local chain |

| Setting | Default | |
| --- | --- | --- |
| `WEB_PORT` | `8480` | where `bweb` answers, on `127.0.0.1` |
| `BSTORE_S3_PORT` | `9000` | where the bstore gateway answers, on `127.0.0.1` |
| `BSTORE_VERSION` | `0.48.2` | the bstore release the sandbox runs |
| `WORK` | `~/.cache/bweb-quickstart` | the run's files |

## What it builds

```mermaid
flowchart LR
  subgraph sandbox["bstore quickstart sandbox (Docker)"]
    C["chain<br/>local regtest"]
    HA["host A"] --- HB["host B"]
    PA["provider A"] --- PB["provider B"]
    G["gateway<br/>bstore s3d"]
  end
  CLI["AWS CLI"] -->|"s3 cp"| G
  G -->|"entries"| HA
  G -->|"pieces"| PA
  G --> PB
  W["bweb<br/>built from this checkout"] -->|"S3 GET on the sandbox network"| G
  R(["curl"]) -->|"Host: site.example"| W
```

The sandbox is bstore's own quickstart, at the pinned release. It carries
records and pieces to the hosts and providers point to point: there is no
multicast plane on one machine. Everything else is what a web node runs.

## The steps

**1. The sandbox.** The script fetches bstore's `deploy/quickstart/compose.yaml`
at the pinned release and turns on two gateway settings a web node needs
(`keep_fetched`, and read bounds above a writer's defaults; see
[operations.md](operations.md)). It then creates the bucket owner's identity
and funds it from the local chain. It also creates a bucket named `site_...`,
two providers and the gateway's identity, and starts everything. Last, the
owner names the gateway a writer of the bucket.

**2. Publish.** The sample site in [examples/static-site](../examples/static-site)
is put with the AWS CLI, as to any S3 bucket:

```bash
aws --endpoint-url http://127.0.0.1:9000 s3 cp --recursive examples/static-site/ s3://site-.../
bstore anchor
```

The anchor is the owner's step: one token names every file of this version.
Until it is mined, the files are written but not part of the site.

**3. Serve.** `bweb` is built into an image from this checkout and started on
the sandbox's network with [examples/quickstart/bweb.json](../examples/quickstart/bweb.json):
the site answers to `site.example` and reads bucket `site-...` through the
gateway.

**4. Read.** The checks a browser's requests make:

| Request | Answer |
| --- | --- |
| `GET /` | `200`, `index.html` |
| `GET /about/` | `200`, `about/index.html` |
| `GET /about` | `301` to `/about/` |
| `GET /assets/style.css` | `200`, with the site's `Cache-Control` rule |
| `GET /no-such-page` | `404`, the site's `404.html` |
| `GET /assets/logo.svg`, `Range: bytes=0-63` | `206`, the first 64 bytes |
| `GET /`, `If-None-Match: "<etag>"` | `304` |

It also checks that the `ETag` is the SHA-256 of `index.html`: the hash the
gateway held the bytes to before it served them.

**5. The gateway inside `bweb`.** The sandbox's gateway is stopped, and `bweb`
is started again with [examples/quickstart/bweb-gateway.json](../examples/quickstart/bweb-gateway.json),
whose `store.gateway` names a gateway configuration on the same data
directory. `bweb` opens the gateway in its own process and reads it by a
call; the checks of step 4 are made again and answer the same. Its
`store.host_id` is the sandbox gateway's host id (`quickstart-gateway`): the
gateway's identity is leased to that id, and a container has no lasting
host name of its own. With
`store.gateway_s3` the same process still answers S3 on port 9000, so a
kept run (`KEEP=1`) is one process that serves the site and takes its puts.

## Try it yourself

With `KEEP=1`:

```bash
curl -i -H 'Host: site.example' http://127.0.0.1:8480/
curl -H 'Host: site.example' http://127.0.0.1:8480/.well-known/bweb/health
```

Put an entry in the deny list and read again. The run's files are in `WORK`;
the list is re-read when it changes:

```bash
WORK=${WORK:-${XDG_CACHE_HOME:-$HOME/.cache}/bweb-quickstart}
echo "sha256:$(sha256sum examples/static-site/index.html | cut -d' ' -f1)" >> "$WORK/deny.txt"
curl -i -H 'Host: site.example' http://127.0.0.1:8480/     # 451
```

Change a page, put it, anchor, and read it again: the new version is served
once its token is mined.

## Next

- [Configuration](configuration.md): sites, header rules, the store.
- [Operations](operations.md): a web node on a real host, behind TLS.
- [Architecture](architecture.md): what happens on each read.
