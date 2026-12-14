# The Codex backend

What is known, as observed by BetterBorg since 2026-09 and by this library.

## Login (device code)

- `POST https://auth.openai.com/api/accounts/deviceauth/usercode` with
  `{"client_id": "app_EMoamEEZ73f0CkXaXp7hrann"}` (the Codex client's public id) returns
  `user_code` (sometimes `usercode`), `device_auth_id` and `interval`.
- The person opens `https://auth.openai.com/codex/device` and enters the code. If OpenAI
  refuses it, device-code authorization must be enabled in the account's ChatGPT security
  settings.
- Poll `POST .../deviceauth/token` with `device_auth_id` and `user_code`; 403 or 404 means
  "not yet". Success returns `authorization_code` and `code_verifier`, exchanged at
  `POST https://auth.openai.com/oauth/token` (`grant_type=authorization_code`,
  `redirect_uri=https://auth.openai.com/deviceauth/callback`) for `access_token`,
  `refresh_token`, `id_token` and `expires_in`.
- The `id_token` is verified against the issuer's JWKS (RS256, audience the client id).
  Its `https://api.openai.com/auth` claim holds `chatgpt_account_id` and
  `chatgpt_plan_type`.
- Refresh: `POST .../oauth/token` with `grant_type=refresh_token`. 400, 401 or 403 means
  the login has lapsed.

## Requests

Base URL `https://chatgpt.com/backend-api/codex`. Headers: `Authorization: Bearer
<access token>` and `ChatGPT-Account-ID: <chatgpt account id>`.

- `POST /responses`: the Responses API. The backend requires `"stream": true` (it answers
  a non-streaming request with `{"detail": "Stream must be set to true"}`) and is used
  with `"store": false`. Hosted tools such as `{"type": "web_search"}` work.
- `GET /models?client_version=1.0.0`: the catalog, `{"models": [...]}`. Entries have
  `slug`, `priority`, `visibility` (`list` or `hide`), `supported_in_api`,
  `supported_reasoning_levels` (`[{"effort": "low"}, ...]`) and `input_modalities`. There
  is no "latest" entry.
- `GET https://chatgpt.com/backend-api/wham/usage`: the account's meters. With header
  `x-openai-codex-luna-reserve: 1` the Luna Reserve meter (`limit_name: gpt-reserve`)
  appears among `additional_rate_limits`.

## Reasoning effort

The API takes `none`, `minimal`, `low`, `medium`, `high`, `xhigh` and `max`, but not every
model takes every level. Probed 2026-10-01: GPT-6.1 Sol and GPT-6 Astra reject `none`;
GPT-6 Luna takes `none` through `max`. `ultra`, listed by the Codex CLI, is rejected.

## Usage limits

A spent plan answers `usage_limit_reached`: as `error.type` in an HTTP error body, or as
`code` in a streamed `error` event, with `resets_at` (epoch seconds, sometimes ms) and/or
`resets_in_seconds`. An ordinary rate limit (`rate_limit_exceeded`) is different. The
`gpt-reserve` slug bills to a separate meter, so a limit there does not mean the account
is spent.
