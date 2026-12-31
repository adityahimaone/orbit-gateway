# Deploy on a VPS

Nothing here is applied by itself. Each step changes a live system, so run it when you decide to.

## 1. Service

```
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags='-s -w' -o orbit-gateway ./cmd/orbit-gateway
sudo install -m 755 orbit-gateway /usr/local/bin/
sudo install -d /etc/orbit-gateway
sudo install -m 644 gateway.example.json /etc/orbit-gateway/gateway.json
sudo install -m 600 /dev/null /etc/orbit-gateway/env      # then add the keys in an editor
sudo install -m 644 deploy/orbit-gateway.service /etc/systemd/system/
sudo systemctl daemon-reload && sudo systemctl enable --now orbit-gateway
```

Edit `gateway.json`: model ids from your providers, their prices, and the hashes from `orbit-gateway key new`.
The database lands in `/var/lib/orbit-gateway/gateway.db`.

A daily copy of the usage ledger, one for each day of the week, next to the database:

```
sudo install -m 644 deploy/orbit-gateway-backup.service deploy/orbit-gateway-backup.timer /etc/systemd/system/
sudo systemctl daemon-reload && sudo systemctl enable --now orbit-gateway-backup.timer
```

## 2. Public address `https://<orbit host>/v1`

Do the three in this order, so `/v1` is never open without Access.

1. **Zero Trust > Access > Applications > Add > Self-hosted**, domain `<orbit host>`, path `v1`, one policy with action
   **Service Auth** and a new service token only for the gateway.
2. **Cloudflare Tunnel** on the VPS, an ingress rule for this host before any other rule for it:

   ```yaml
   - hostname: <orbit host>
     path: ^/v1/
     service: http://127.0.0.1:8787
   ```

   The DNS record of the host must point at this tunnel.
3. **Zone > Workers Routes**: add `<orbit host>/v1/*` with Worker **None**. The more specific route wins over the
   Worker's `/*`, so these requests go to the tunnel.

Check without a token (expect 403 from Access), then with the token and a gateway key (expect the model list):

```
curl -sI https://<orbit host>/v1/models | head -1
curl -s https://<orbit host>/v1/models -H "CF-Access-Client-Id: $CF_ACCESS_CLIENT_ID" \
  -H "CF-Access-Client-Secret: $CF_ACCESS_CLIENT_SECRET" -H "Authorization: Bearer $ORBIT_GATEWAY_KEY"
```

To undo: delete the route. The admin port is never routed.

## 3. Usage in Orbit

Orbit receives names, counts and times: day totals, balances, and the last 100 requests without their content.

The page can also change combos, budgets, switches and agent keys. To allow that, run the command it shows
in the folder of the database, then restart:

```
sudo sh -c 'cd /var/lib/orbit-gateway && orbit-gateway manage <code> -config /etc/orbit-gateway/gateway.json'
sudo systemctl restart orbit-gateway
```

In the Orbit repository, run `node scripts/admin.mjs agent-token gateway gateway` in `worker/` (token shown once).
Put it and the `/api/agent` Access service token in
`/etc/orbit-gateway/env`, and add to `gateway.json`:

```json
"orbit": { "url": "https://<orbit host>", "token_env": "ORBIT_TOKEN",
           "access_client_id_env": "ORBIT_ACCESS_ID", "access_client_secret_env": "ORBIT_ACCESS_SECRET" }
```
