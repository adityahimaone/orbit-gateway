# orbit-gateway

A small AI model gateway: one address for every coding tool, API keys only, part of [Orbit](https://github.com/adityahimaone/orbit).

- `/v1/chat/completions`, `/v1/messages`, `/v1/responses`, `/v1/messages/count_tokens`, `/v1/embeddings`, `/v1/models`
- Same format in and out is passed through. Different formats are translated by the translators of
  [CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI) (MIT), pinned in `go.mod`.
- Combos with `fallback`, `round_robin`, `sticky`, `cheapest` and `fastest`; several keys per provider with weights
- Fails over only before the first byte of an answer. A stream that breaks later is reported, never stitched.
- Per tool keys with allowed combos, daily budget, requests per minute, kill switch and "no training" providers only
- Usage and cost ledger in SQLite. Prompts and answers are never stored or logged.

## Start

```
go build -o orbit-gateway ./cmd/orbit-gateway
cp gateway.example.json gateway.json        # put real model ids and prices in
./orbit-gateway key new                     # key for the tool, hash for the config
DEEPSEEK_API_KEY=... ./orbit-gateway serve
./orbit-gateway explain -model coding       # where would this go?
./orbit-gateway stats
```

Point a tool at it:

```
ORBIT_GATEWAY_KEY=ogw_... ./orbit-gateway connect claude -url http://127.0.0.1:8787   # undo: undo claude
./orbit-gateway connect codex -url http://127.0.0.1:8787 -model coding                  # prints the settings
```

## Config

| Field | Meaning |
|---|---|
| `providers[].endpoints` | base URL per format: `chat`, `messages`, `responses`, the same value an SDK takes |
| `providers[].keys[].env` | name of the variable that holds the key. Keys are never written in the file. |
| `providers[].may_train` | set `false` only when the provider's terms say it does not train on your prompts |
| `providers[].models[]` | `price_in`, `price_out`, `price_cache_read`, `price_cache_write` in USD per million tokens |
| `providers[].auth`, `headers`, `session_header` | for providers that differ from the default |
| `combos[].match` | client model names the combo answers, such as `claude-*` |
| `combos[].compact` | shorten long tool output. It changes what the model reads, so it is off by default. |
| `agent_keys[]` | `combos`, `daily_budget_usd`, `requests_per_minute`, `require_no_training`, `disabled` |
| `orbit` | `url`, `token_env`, `access_client_id_env`, `access_client_secret_env`, `interval_seconds` |

`kill -HUP` (or `systemctl reload`) reloads the config. A broken config is refused and the old one stays.

## Limits

- A budget is checked before a request starts, so requests already running can pass it a little.
- Days and budgets are counted in UTC. Costs are estimates from the prices you typed.
- A provider that only speaks `responses` serves only `responses` clients.
- `count_tokens` is estimated (header `x-orbit-estimate`) unless a `messages` provider answers it.
- Cooldowns and request-per-minute counts are in memory and reset on restart.

Deploying to a server: [deploy/README.md](deploy/README.md).
