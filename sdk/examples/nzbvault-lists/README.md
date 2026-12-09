# nzbvault lists

A hosted Ether plugin (`kind: integration`, capability `list_source`) with
two lists, refreshed every hour:

| List | Catalog | nzbvault query |
|---|---|---|
| `movies` | `movie/movies` | `type=movie` |
| `shows` | `series/shows` | `type=tv` |

Each list holds the titles that have an available release in nzbvault. The
plugin pages
`GET <baseUrl>/api/v1/titles/available?type=<movie|tv>&limit=500&cursor=<c>`
and expects `{items: [{tmdb_id, imdb_id, tvdb_id, ...}], next_cursor}`. It
reads up to 2,000 titles per list, which is Ether's per-list limit, and emits
`tmdb:`, `tt` or `tvdb:` ids with all known external ids attached.

- A read at `skip=0` syncs: it follows the cursor, caches the list in KV,
  and serves later `skip` pages from that cache. A sync within 5 minutes of
  the last reuses the cache.
- The first request of a sync sends `If-None-Match` with the last `ETag`.
  A `304` keeps the cached list.
- HTTP errors, invalid JSON and responses without `items` fail the read
  with a `provider_error`. A rejected key reports `401`.

## Settings

- `baseUrl`: defaults to `http://nzbvault-catalog.nzbvault.svc:8080`. Use
  the catalogue service, not the Newznab indexer host: Ether refuses plugin
  fetches to any configured indexer host.
- `apiKey` (secret): a read-only nzbvault key, sent as
  `Authorization: Bearer <key>`.

`permissions.network` declares `nzbvault-catalog.nzbvault.svc`. It is a
cluster-local name, so the owner also grants the exact host
`nzbvault-catalog.nzbvault.svc:8080` after install.

## Build and test

From the repository root:

```sh
# Pack the .etherpkg (bundles src/plugin.ts into dist/plugin.js):
go run ./cmd/ether plugin pack -o nzbvault-lists.etherpkg sdk/examples/nzbvault-lists

# Or write it from the tests, without building the ether binary:
cd sdk/examples
NZBVAULT_LISTS_PKG_OUT=/tmp/nzbvault-lists.etherpkg \
  GOMAXPROCS=2 go test -p 2 -count=1 -run NzbvaultLists .
```

The tests (`sdk/examples/nzbvault_lists_test.go`) check the package and run
the plugin in the hosted runtime against an `httptest` nzbvault. They cover
paging, the 2,000-title limit, movies and shows, the auth header, ETag
revalidation and the error cases. One test also installs the plugin through
the plugin manager and previews a collection from each list.
