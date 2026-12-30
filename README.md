# balerss

HTTP server that exposes Bale chats (users, bots, groups, and channels) as RSS 2.0 XML feeds over Bale's WebSocket protobuf RPC protocol.

## Run the RSS server

Set your Bale `access_token` (either the raw JWT or the full `access_token=...` cookie string):

```powershell
$env:BALE_TOKEN = "access_token=..."
go run ./cmd/balerss
```

Then request a chat feed by `uid`:

- `http://localhost:8080/?uid=1423188532`
- `http://localhost:8080/rss?uid=1423188532&limit=50`
- `http://localhost:8080/rss/1423188532`

### Query parameters

- `uid` (required): Bale numeric user, group, or channel ID.
- `limit` (optional, default `50`, max `200`): Number of recent messages to include.
- `type` (optional: `auto`, `user`, `group`, `channel`): Force peer type instead of auto-detecting.
- `nocache=1` (optional): Bypass the short response cache.

### Flags / environment variables

- `-addr` / `ADDR` (default `:8080`): HTTP listen address.
- `-token` / `BALE_TOKEN` / `BALE_COOKIE`: Bale `access_token` JWT or Cookie value.
- `-limit` (default `50`): Default message limit per feed.
- `-cache-ttl` (default `15s`): In-memory feed cache TTL (`0` to disable).
- `-base-url` / `BASE_URL`: Public base URL for `<atom:link>` and `/media` attachment links (derived from request `Host` if unset).

Other endpoints:

- `GET /media?file_id=...&access_hash=...&v=...`: Resolves a fresh signed Bale download URL and returns a `302` redirect (used by RSS `<enclosure>` and inline images).
- `GET /healthz`: Health check.

---

## Bale protobuf reconstruction (web@5.11.0+189009)

`proto/` holds 56 .proto files rebuilt from the minified web client: 54 services, 730 RPCs, about 2,080 messages.
`proto/names.json` maps every message to its generated name and to the JS source id (`module:local`).

## Generate Go

    protoc -I proto \
      --go_out=. --go_opt=module=github.com/you/balecli \
      --go-grpc_out=. --go-grpc_opt=module=github.com/you/balecli \
      $(find proto -name '*.proto')

Replace `github.com/you/balecli` with your module path, and also pass it as `--go-module` when regenerating.

## Regenerate after a new Bale build

    cd tools && npm install
    node emit.mjs --chunks ../chunks --extra ../index_<hash>.js --out ../proto \
      --go-module github.com/you/balecli --names ../proto/names.json
    python3 verify.py ../proto

Edit `names.json` to rename a message; the key is the `// js module:local` comment above it.

## Known limits

- Message and field names are partly guessed: field names are real, message names come from RPC names and the field that references them.
- Enum-typed fields are `int32`; the real enums are listed in `bale/enums/enums.proto` (proto2) and not linked to fields.
- Oneofs show up as plain fields; `optional` scalars were detected from defaults.
- Only what the web client uses exists here.
