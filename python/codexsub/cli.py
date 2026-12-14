"""`codexsub`: log in accounts, list them, read the catalog, ask a question.

The store defaults to `$CODEXSUB_STORE` or `~/.codexsub`.
"""

import argparse
import asyncio
import os
from pathlib import Path
import sys

from codexsub import auth, catalog, responses, usage
from codexsub.pool import Pool


def default_store() -> Path:
    return Path(os.environ.get("CODEXSUB_STORE") or "~/.codexsub").expanduser()


def _aliases(pool: Pool) -> catalog.Aliases:
    return catalog.Aliases(catalog.FileState(pool.root / "aliases.json"))


async def _login(pool: Pool, args) -> None:
    login = await auth.start()
    print(f"Open {login.url} and enter the code {login.user_code} within 15 minutes.", flush=True)
    payload = await auth.complete(login)
    account = pool.add(payload, owner_id=args.owner)
    print(f"Logged in {account.label}.")


async def _accounts(pool: Pool, args) -> None:
    for account in pool.accounts():
        spent = await pool.spent_until(account.account_id)
        line = f"{account.account_id}  {account.label}"
        if spent:
            line += f"  spent until {spent:%Y-%m-%d %H:%M} UTC"
        if args.usage:
            token, chatgpt = pool.credentials(account.account_id)
            meters = await usage.fetch_usage(token, chatgpt)
            if meters and meters.primary and meters.primary.used_percent is not None:
                line += f"  used {meters.primary.used_percent:.0f}%"
        print(line)


async def _models(pool: Pool, args) -> None:
    account = await pool.active() or next(iter(pool.accounts()), None)
    if account is None:
        sys.exit(pool.no_account)
    token, chatgpt = pool.credentials(account.account_id)
    models = await catalog.fetch_catalog(token, chatgpt)
    aliases = _aliases(pool)
    for change in await aliases.apply(models):
        print(change.message())
    for entry in models:
        print(f"{entry.get('slug')}  visibility={entry.get('visibility')}"
              f"  api={entry.get('supported_in_api')}")
    for alias_id in aliases.ids():
        res = aliases.resolution_for(alias_id)
        print(f"{alias_id} -> {res.slug}  levels: {', '.join(res.reasoning_levels)}")


async def _ask(pool: Pool, args) -> None:
    aliases = _aliases(pool)
    await aliases.load()
    result = await responses.complete(
        pool,
        model=args.model,
        aliases=aliases,
        effort=args.effort,
        instructions=args.instructions,
        input=args.prompt,
        tools=[{"type": "web_search"}] if args.search else None,
    )
    print(result.text)
    print(f"[{result.model or aliases.slug_for(args.model)}, {result.web_searches} searches,"
          f" usage {result.usage}]", file=sys.stderr)


def main(argv=None) -> None:
    parser = argparse.ArgumentParser(prog="codexsub", description=__doc__)
    parser.add_argument("--store", type=Path, default=default_store())
    commands = parser.add_subparsers(dest="command", required=True)
    login = commands.add_parser("login", help="add a ChatGPT account by device code")
    login.add_argument("--owner", default=None, help="who logged it in (free text)")
    accounts = commands.add_parser("accounts", help="list the pool")
    accounts.add_argument("--usage", action="store_true", help="also read each account's meter")
    commands.add_parser("models", help="read the catalog and update the aliases")
    ask = commands.add_parser("ask", help="one request, to test the setup")
    ask.add_argument("prompt")
    ask.add_argument("--model", default="gpt-luna-latest")
    ask.add_argument("--effort", default=None)
    ask.add_argument("--search", action="store_true", help="allow hosted web search")
    ask.add_argument("--instructions", default="Answer briefly.")
    args = parser.parse_args(argv)
    pool = Pool(args.store)
    handler = {"login": _login, "accounts": _accounts, "models": _models, "ask": _ask}
    try:
        asyncio.run(handler[args.command](pool, args))
    except (auth.AuthError, responses.CodexError) as exc:
        sys.exit(str(exc))


if __name__ == "__main__":
    main()
