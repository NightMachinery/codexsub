# Store format

A store is a directory of mode 0700 holding JSON files of mode 0600. Readers refuse files
or directories that group or others can access. Writers hold an exclusive `flock` on
`<name>.lock` next to the file, write a temporary file in the same directory, `fsync` it
and rename it over the target.

- `<account id>.json`: one logged-in account. `account id` matches `[a-zA-Z0-9_-]{1,128}`
  (the ChatGPT account id) and is none of `order`, `spent` and `aliases`, the store's
  own files.

  ```json
  {"mode": "codex-device", "subject": "<id token sub>", "account_id": "<chatgpt account id>",
   "client_id": "app_...", "owner_id": <any JSON>, "email": "...", "plan_type": "plus",
   "added_at": <epoch seconds>, "access_token": "...", "refresh_token": "...",
   "expires_at": <epoch seconds>}
  ```

  Credentials are refreshed when fewer than 30 s remain. Unknown keys are kept.
- `order.json`: the account ids in the order they are tried, `["id1", "id2"]`.
- `spent.json`: accounts over their usage limit, `{"<account id>": <epoch seconds>}`;
  entries in the past are ignored and dropped on the next write. (Apps may keep these
  marks elsewhere, such as Redis.)
- `aliases.json`: where each alias points, and which families the catalog no longer
  offers:

  ```json
  {"aliases": {"gpt-sol-latest": {"slug": "gpt-6.2-sol", "levels": ["low", "medium"],
                                  "modalities": ["text", "image"]}},
   "missing": ["gpt-astra-latest"]}
  ```

  An alias absent from `aliases` points at its family's pinned slug.
