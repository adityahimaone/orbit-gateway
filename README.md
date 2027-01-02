# orbit-gateway

A small AI model gateway: one address for every coding tool, API keys only, part of [Orbit](https://github.com/adityahimaone/orbit).

- `/v1/chat/completions`, `/v1/messages`, `/v1/responses`, `/v1/messages/count_tokens`, `/v1/embeddings`, `/v1/models`
- `/v1/models` lists the combos and, for a key without a combo list, every `provider/model` of the
  providers it may use
- Same format in and out is passed through. Different formats are translated by the translators of
  [CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI) (MIT), pinned in `go.mod`.
- Combos with `fallback`, `round_robin`, `sticky`, `cheapest`, `fastest`, `smart` and `fusion`; several keys per provider with weights
- Balances from the DeepSeek and OpenRouter APIs, and a free combo to fall to when a budget is used up
- Combos, budgets, switches and agent keys can be changed from the Gateway page of Orbit, signed with your passkey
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
./orbit-gateway test -model coding          # try every provider of a model
./orbit-gateway tail                        # watch requests, without their content
./orbit-gateway backup -out usage.db
```

Point a tool at it:

```
ORBIT_GATEWAY_KEY=ogw_... ./orbit-gateway connect claude -url http://127.0.0.1:8787   # undo: undo claude
./orbit-gateway connect codex -url http://127.0.0.1:8787 -model coding                  # prints the settings
./orbit-gateway connect opencode -url http://127.0.0.1:8787 -model coding               # prints the settings
```

## Config

| Field | Meaning |
|---|---|
| `limits` | `requests_per_minute` (120) for an agent key without its own, `concurrent` (16) requests of one key at a time |
| `providers[].endpoints` | base URL per format: `chat`, `messages`, `responses`, the same value an SDK takes |
| `providers[].keys[].env` | name of the variable that holds the key. Keys are never written in the file. Keys can also be added from Orbit, below. |
| `providers[].may_train` | set `false` only when the provider's terms say it does not train on your prompts |
| `providers[].models[]` | `price_in`, `price_out`, `price_cache_read`, `price_cache_write` in USD per million tokens. `context` is how many tokens the model takes: a longer request goes to the other steps first. |
| `providers[].auth`, `headers`, `session_header` | for providers that differ from the default |
| `combos[].match` | client model names the combo answers, such as `claude-*` |
| `combos[].compact` | shorten long tool output. It changes what the model reads, so it is off by default. |
| `agent_keys[]` | `combos`, `daily_budget_usd`, `requests_per_minute`, `require_no_training`, `disabled` |
| `providers[].balance`, `balance_url` | `deepseek` or `openrouter` asks that provider what is left. The key is sent to that address. |
| `combos[].strategy` | see below; `light_max_chars` is the size limit of `smart` (4000) |
| `agent_keys[].over_budget_combo` | where a key goes after its budget. Every model in it must be priced at 0. |
| `orbit` | `url`, `token_env`, `access_client_id_env`, `access_client_secret_env`, `interval_seconds` |

`kill -HUP` (or `systemctl reload`) reloads the config. A broken config is refused and the old one stays.

## Strategies

- `fallback` in the listed order, `round_robin` takes turns, `sticky` keeps a conversation on one step,
  `cheapest` and `fastest` sort by your prices and by measured time to first byte.
- `smart` sends a short request without tools, images or files to the cheapest step, everything else in order.
- `fusion` asks every step but the last, then the last one writes the reply from their answers. It costs as many
  calls, adds their waiting time, and is skipped for requests with tools.

## Changes from Orbit

Off until you run `orbit-gateway manage CODE` (the code is on the Gateway page) in the folder of the database.
Orbit can then add providers and provider keys, change combos, budgets, limits and on/off switches, and make or
revoke agent keys. It can not change or remove the addresses and keys written in the config file. Each change is
signed by your passkey over its exact text and checked here, and every result goes in the `audit` table. What
was changed is kept in `control.json` next to the database; delete that file and restart to go back to the
config file. `manage off` takes the right away again.

A provider key typed on the page is encrypted in the browser to this machine's key (`seal.key`, made on first
start): ECDH P-256, HKDF-SHA256, AES-256-GCM, bound to the provider's name and addresses. Orbit and
`control.json` hold only the encrypted form. This protects a leaked database or backup; it does not protect
against someone who can change the code of the Orbit page you type into.

## The local page

The Gateway pages of Orbit can also be served by the gateway itself, on its admin address, for use without Orbit
or next to it. It is off until you make a login token in the folder of the database:

```
./orbit-gateway ui on     # prints the token once; run again for a new one, which ends every session
./orbit-gateway ui off
ssh -L 8788:127.0.0.1:8788 you@gateway-machine   # from your computer, then open http://127.0.0.1:8788
```

It answers only requests from this machine with a loopback Host header, keeps a 12 hour HttpOnly session, and
slows down wrong tokens. Saving there needs no passkey: the token is the proof. Every change is written to the
`audit` table as `local-ui`. A change still waiting in Orbit replaces what was saved here, because Orbit signs
the whole set of settings. Provider keys are encrypted in the browser as on Orbit.

Engine only: leave it off, or build with `go build -tags noui` to leave the page out of the binary.

The page is built from the web app of Orbit and kept gzipped in `internal/ui/dist`. To update it:
`scripts/ui.sh ../orbit` (needs Node and pnpm).

## Limits

- A budget is checked before a request starts, so requests already running can pass it a little.
- Days and budgets are counted in UTC. Costs are estimates from the prices you typed.
- A provider that only speaks `responses` serves only `responses` clients.
- `count_tokens` is estimated (header `x-orbit-estimate`) unless a `messages` provider answers it.
- Cooldowns and request-per-minute counts are in memory and reset on restart.

Deploying to a server: [deploy/README.md](deploy/README.md).
