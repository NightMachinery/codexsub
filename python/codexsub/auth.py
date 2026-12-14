"""Device-code login to a ChatGPT account for the Codex backend, and refresh.

The flow is the one the Codex CLI uses: ask for a user code, have the person
enter it at `DEVICE_URL` while signed in, poll until OpenAI grants an
authorization code, then exchange it for tokens. Docs: docs/backend.md.
"""

import asyncio
from dataclasses import dataclass
import re
import time
from typing import Optional

import httpx

from codexsub.store import AuthError

ISSUER = "https://auth.openai.com"
DISCOVERY = f"{ISSUER}/.well-known/openid-configuration"
CLIENT_ID = "app_EMoamEEZ73f0CkXaXp7hrann"  # Public identifier of the Codex client.
DEVICE_URL = f"{ISSUER}/codex/device"
DEVICE_API = f"{ISSUER}/api/accounts/deviceauth"
TOKEN_URL = f"{ISSUER}/oauth/token"
BACKEND_URL = "https://chatgpt.com/backend-api/codex"
AUTH_CLAIM = "https://api.openai.com/auth"
LOGIN_TIMEOUT = 15 * 60
USER_CODE = re.compile(r"[A-Z0-9-]{4,24}")
#: The default message when a login no longer works.
CONNECT_NEEDED = "The ChatGPT login has lapsed; log in again."


@dataclass(frozen=True, repr=False)
class DeviceLogin:
    """A started login: show `user_code` and `DEVICE_URL` to the person."""

    user_code: str
    device_auth_id: str
    interval: int
    deadline: float
    url: str = DEVICE_URL


def _value(data, name, limit=16384):
    value = data.get(name)
    if not isinstance(value, str) or not value or len(value) > limit:
        raise AuthError("OpenAI returned an invalid Codex login response.")
    return value


def _response(response):
    try:
        response.raise_for_status()
        value = response.json()
    except (httpx.HTTPError, ValueError):
        raise AuthError("OpenAI could not complete the Codex sign-in request.") from None
    if not isinstance(value, dict):
        raise AuthError("OpenAI returned an invalid Codex login response.")
    return value


async def start() -> DeviceLogin:
    """Asks OpenAI for a user code."""
    async with httpx.AsyncClient(timeout=15) as client:
        try:
            response = await client.post(f"{DEVICE_API}/usercode", json={"client_id": CLIENT_ID})
        except httpx.HTTPError:
            raise AuthError("OpenAI sign-in is temporarily unavailable.") from None
    data = _response(response)
    code = _value(data, "user_code" if "user_code" in data else "usercode", limit=24)
    try:
        interval = int(data.get("interval", 5))
    except (TypeError, ValueError):
        interval = 5
    if not USER_CODE.fullmatch(code) or not 0 <= interval <= 60:
        raise AuthError("OpenAI returned an invalid Codex sign-in code.")
    return DeviceLogin(
        code,
        _value(data, "device_auth_id", limit=1024),
        max(2, interval),
        time.monotonic() + LOGIN_TIMEOUT,
    )


async def complete(login: DeviceLogin) -> dict:
    """Waits until the person entered the code; the token payload."""
    remaining = max(0, login.deadline - time.monotonic())
    try:
        async with asyncio.timeout(remaining), httpx.AsyncClient(timeout=15) as client:
            while True:
                response = await client.post(f"{DEVICE_API}/token", json={
                    "device_auth_id": login.device_auth_id, "user_code": login.user_code,
                })
                if response.status_code in (403, 404):
                    await asyncio.sleep(login.interval)
                    continue
                grant = _response(response)
                break
            return _response(await client.post(TOKEN_URL, data={
                "grant_type": "authorization_code", "client_id": CLIENT_ID,
                "redirect_uri": f"{ISSUER}/deviceauth/callback",
                "code": _value(grant, "authorization_code"),
                "code_verifier": _value(grant, "code_verifier"),
            }))
    except TimeoutError:
        raise AuthError("The Codex sign-in code expired. Start the login again.") from None
    except httpx.HTTPError:
        raise AuthError("OpenAI sign-in is temporarily unavailable.") from None


@dataclass(frozen=True)
class AccountClaims:
    """Who a Codex login belongs to, from its verified ID token."""

    subject: str
    account_id: str
    email: Optional[str] = None
    plan_type: Optional[str] = None


def _auth_endpoint(metadata, name):
    url = metadata[name]
    parsed = httpx.URL(url)
    if parsed.scheme != "https" or parsed.host != "auth.openai.com":
        raise AuthError("OpenAI published an unexpected authentication endpoint.")
    return url


def verified_id_claims(token: str, client_id: str = CLIENT_ID, *, require_nonce=False) -> dict:
    """The claims of TOKEN after checking its signature against OpenAI's keys."""
    import jwt

    try:
        discovery = httpx.get(DISCOVERY, timeout=15)
        discovery.raise_for_status()
        response = httpx.get(_auth_endpoint(discovery.json(), "jwks_uri"), timeout=15)
        response.raise_for_status()
        keys = response.json()["keys"]
    except (httpx.HTTPError, ValueError, KeyError):
        raise AuthError("OpenAI's signing keys are unavailable.") from None
    try:
        kid = jwt.get_unverified_header(token)["kid"]
        key = next(key for key in keys if key.get("kid") == kid)
        return jwt.decode(
            token, jwt.PyJWK.from_dict(key).key, algorithms=["RS256"],
            audience=client_id, issuer=ISSUER,
            options={"require": ["sub", "iss", "aud", "exp"] + (["nonce"] if require_nonce else [])},
        )
    except (jwt.PyJWTError, KeyError, StopIteration, TypeError):
        raise AuthError("ChatGPT account verification failed.") from None


def claims_from(claims: dict) -> AccountClaims:
    """The account fields of verified CLAIMS (pure, for tests and the Go twin)."""
    try:
        subject = _value(claims, "sub", limit=256)
        provider_claims = claims[AUTH_CLAIM]
        account = _value(provider_claims, "chatgpt_account_id", limit=128)
        if not re.fullmatch(r"[a-zA-Z0-9_-]+", account):
            raise ValueError
    except (KeyError, AttributeError, ValueError, TypeError, AuthError):
        raise AuthError("OpenAI account verification failed.") from None
    email = claims.get("email")
    plan_type = provider_claims.get("chatgpt_plan_type")
    return AccountClaims(
        subject,
        account,
        email if isinstance(email, str) and len(email) <= 320 else None,
        plan_type if isinstance(plan_type, str) and len(plan_type) <= 64 else None,
    )


def verified_claims(payload: dict) -> AccountClaims:
    """Who the token PAYLOAD belongs to, from its verified `id_token`."""
    try:
        token = _value(payload, "id_token")
    except AuthError:
        raise AuthError("OpenAI account verification failed.") from None
    return claims_from(verified_id_claims(token, CLIENT_ID))


def token_record(payload: dict, previous: dict) -> dict:
    """PREVIOUS updated with the tokens in PAYLOAD and their expiry time."""
    access = _value(payload, "access_token")
    refresh_token = _value({**previous, **payload}, "refresh_token")
    expires = payload.get("expires_in")
    if type(expires) not in (int, float) or not 0 < expires <= 30 * 86400:
        # Some responses encode the expiry only in the access JWT.
        import jwt
        try:
            expires = jwt.decode(access, options={"verify_signature": False})["exp"] - time.time()
        except (jwt.PyJWTError, KeyError, TypeError, ValueError):
            raise AuthError("OpenAI returned incomplete Codex credentials.") from None
        if not 0 < expires <= 30 * 86400:
            raise AuthError("OpenAI returned expired Codex credentials.")
    return {**previous, "access_token": access, "refresh_token": refresh_token,
            "expires_at": time.time() + expires}


def refresh(record: dict, *, connect_needed: str = CONNECT_NEEDED,
            verify=verified_claims) -> dict:
    """RECORD with fresh tokens. Raises `AuthError(connect_needed)` when the
    login no longer works or now belongs to someone else."""
    try:
        response = httpx.post(TOKEN_URL, data={
            "grant_type": "refresh_token", "client_id": CLIENT_ID,
            "refresh_token": record["refresh_token"],
        }, timeout=15)
    except httpx.HTTPError:
        raise AuthError("OpenAI sign-in is temporarily unavailable.") from None
    if response.status_code in (400, 401, 403):
        raise AuthError(connect_needed)
    payload = _response(response)
    if payload.get("id_token"):
        claims = verify(payload)
        if (claims.subject, claims.account_id) != (record["subject"], record["account_id"]):
            raise AuthError(connect_needed)
    return token_record(payload, record)
