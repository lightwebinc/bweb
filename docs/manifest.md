# The domain's manifest, from its bindings

`/manifest.json` at a domain's root is where BRC-68 (`metanet.trust`),
BRC-169 and BRC-180 (`metanet.overlays`) clients look. A bweb site does not
make it up at request time: the publisher writes it from the zone's
bindings and stores it as an ordinary object of the site bound at the name,
so it is proven like any other object (derived configuration, ruled
2026-12-20, question 8).

| Binding (bcommon `docs/bindings.md`) | Becomes |
| --- | --- |
| `_overlay.<name> TXT "v=overlay1 service=<tm_ or ls_ name> url=<https base URL>"`, one for each service | `metanet.overlays[service] = url` |
| `_trust.<name> TXT "v=trust1 key=<66 hex> name=<5 to 30> note=<5 to 50> [icon=<https URL>]"`, at most one | `metanet.trust` = `{name, note, icon, publicKey}` |

```bash
# bindings.txt: the zone's _overlay and _trust TXT records (a rendered zone file), one a line
bweb manifest write -bindings bindings.txt -name example.com -base app-manifest.json -out manifest.json
# store manifest.json in the site's bucket with bstore, as any object
bweb manifest check -bindings bindings.txt -name example.com -url https://example.com/manifest.json
```

`-name` is required. Every `_overlay` and `_trust` line must be a TXT
record with its owner (absolute, or relative to the apex), standing at
that name: a bare binding text could be any domain's, so it is refused.

`write` replaces `metanet.overlays` and `metanet.trust` and keeps every
other member of `-base` (a web app manifest's `name`, `icons` and the
rest, numbers as written). Its output is canonical: one set of bindings
over one base gives one file, byte for byte, and `-out` replaces the file
whole (a temporary file renamed over it). `check` exits 1 unless the stored or served file's
`metanet.overlays` and `metanet.trust` are exactly what the bindings say,
compared as canonical JSON (an extra key or an empty `icon` disagrees);
`-pin` holds the server's TLS key to the host record's. The loopback
checker's `/v1/observe` answers the manifest's bytes as a node would serve
them, so bdns's plan and prober make the same comparison.

A `_trust` binding is written only where the owner chooses to show a key: a
publisher is a pseudonym until it says otherwise.
