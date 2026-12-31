# orbit-gateway

AI model gateway, part of Orbit. See README.md.

- No secrets, tailnet addresses or office data in the repository.
- A provider key never goes into the config file, the database, a log, an error message or a push to Orbit.
- Prompts and answers are never stored or logged.
- API keys only. No subscription sign-ins, and no pretending to be another client.
- Never stitch a broken stream onto another provider's answer.
- Checks: `gofmt -l . && go vet ./... && go test ./...`. Permission, budget and failover changes come with tests.
