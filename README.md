# codexsub

Use GPT models through a ChatGPT subscription, from Python or Go, the way the Codex CLI
does: device-code login, a pool of accounts that rotates when one hits its usage limit, the
model catalog with `gpt-sol-latest` / `gpt-astra-latest` / `gpt-luna-latest` aliases, and
Responses API requests (streaming, hosted web search, JSON-schema output).

The Codex backend is undocumented and may change; this library tracks what is observed.

## Try it (Python)

```
cd python
uv run python -m codexsub login            # prints a URL and a code; enter it while signed in
uv run python -m codexsub models           # the catalog and where each alias points
uv run python -m codexsub ask --search 'What happened in Lisbon today?'
```

The store (logins, order, usage-limit marks, aliases) is `~/.codexsub` or
`$CODEXSUB_STORE`; files are 0600 in a 0700 directory.

```python
from codexsub.pool import Pool
from codexsub.catalog import Aliases, FileState
from codexsub import responses

pool = Pool("~/.codexsub")
aliases = Aliases(FileState(pool.root / "aliases.json"))
result = await responses.complete(pool, model="gpt-sol-latest", aliases=aliases,
                                  effort="medium", instructions="Be brief.", input="Hi",
                                  tools=[{"type": "web_search"}])
print(result.text)
```

## Go

`go/` is a translation of the same modules (`github.com/NightMachinery/codexsub/go`), reading
and writing the same store and passing the same fixtures.

## Layout

- `python/codexsub/`: `store`, `auth`, `pool`, `spent`, `catalog`, `limits`, `usage`,
  `responses`, `cli`.
- `go/`: the Go module and `cmd/codexsub`.
- `testdata/`: fixtures both test suites read: the catalog, alias cases, usage-limit
  payloads, usage meters, recorded event streams.
- [docs/store-format.md](docs/store-format.md): the on-disk store.
- [docs/backend.md](docs/backend.md): endpoints, headers and behaviour of the backend.

Both implementations must stay in step: a fix lands in both, with a fixture that pins it.

Extracted from [BetterBorg](https://github.com/NightMachinery/betterborg)'s Codex support.
