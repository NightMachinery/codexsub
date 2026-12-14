"""Use GPT models through a ChatGPT subscription, via the Codex backend.

Modules: `store` (private JSON records), `auth` (device-code login), `pool`
(accounts and sticky rotation), `spent` (usage-limit memory), `catalog` (the
model catalog and `gpt-<family>-latest` aliases), `limits` (usage-limit
parsing), `usage` (meters), `responses` (requests), `cli`.
"""

from codexsub.store import AuthError

__all__ = ["AuthError"]
__version__ = "0.1.0"
