# Deploy on a VPS

Nothing here is applied by itself. Each step changes a live system, so run it when you decide to.

## 1. Service

```
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags='-s -w' -o orbit-gateway ./cmd/orbit-gateway
sudo install -m 755 orbit-gateway /usr/local/bin/
sudo install -d /etc/orbit-gateway
sudo install -m 644 deploy/gateway.json /etc/orbit-gateway/gateway.json   # set orbit.url
sudo install -m 600 /dev/null /etc/orbit-gateway/env                      # the three Orbit values, see below
sudo install -m 644 deploy/orbit-gateway.service /etc/systemd/system/
sudo systemctl daemon-reload && sudo systemctl enable --now orbit-gateway
```

The env file holds only what the gateway needs to reach Orbit. In the Orbit repository, run
`node scripts/admin.mjs agent-token gateway gateway` in `worker/` (token shown once) for `ORBIT_TOKEN`;
`ORBIT_ACCESS_ID` and `ORBIT_ACCESS_SECRET` are the Access service token for `/api/agent`.

Providers, provider keys, combos and agent keys are then added on the Gateway page of Orbit. Providers can
also be written into `gateway.json` with keys in the env file, as in `gateway.example.json`.

The database lands in `/var/lib/orbit-gateway/gateway.db`. A daily copy of the usage ledger, one for each
day of the week, next to it:

```
sudo install -m 644 deploy/orbit-gateway-backup.service deploy/orbit-gateway-backup.timer /etc/systemd/system/
sudo systemctl daemon-reload && sudo systemctl enable --now orbit-gateway-backup.timer
```

## 2. Public address `https://<orbit host>/v1`

The gateway key is the only thing a tool needs. A key is 256 random bits, kept as a hash, so it can not be guessed.
What is left to fear is a leaked one: give each tool its own key with a daily budget and only the combos it needs.
Every key is limited in requests a minute and at once (`limits`), and the bell of Orbit tells when a key is used from
a new country or when refused keys keep coming.

Do these in this order, so `/v1` is never open before its rules are there.

1. **Zero Trust > Access > Applications > Add > Self-hosted**, domain `<orbit host>`, path `v1`, one policy with action
   **Service Auth**. It keeps `/v1` shut until the last step.
2. **Zero Trust > Networks > Tunnels > Create**, type cloudflared. Run the install command it shows on the VPS; the
   token in it goes nowhere else. Then add one public hostname: `<orbit host>`, path `^/v1/`, service
   `http://127.0.0.1:8787` (the port of `listen`). Last, point the DNS record of the host at
   `<tunnel id>.cfargotunnel.com`, proxied. Write down the old record first: putting it back is the way back.
   A tunnel with a local config file works too, with the same rule before any other rule for this host.
3. **Zone > Workers Routes**: add `<orbit host>/v1/*` with Worker **None**. The more specific route wins over the
   Worker's `/*`, so these requests go to the tunnel.
4. **Zone > Security > WAF > Custom rules**, action Block: whatever does not carry a gateway key never reaches the VPS.

   ```
   http.host eq "<orbit host>" and starts_with(http.request.uri.path, "/v1/")
   and not any(starts_with(http.request.headers["authorization"][*], "Bearer ogw_"))
   and not any(starts_with(http.request.headers["x-api-key"][*], "ogw_"))
   ```
5. **Rate limiting rules**: the same host and path, 100 requests in 10 seconds per IP, Block.
6. **Rules > Configuration rules**: the same host and path, Browser Integrity Check off. Coding tools are not browsers.
7. In the Access application of step 1, change the policy to **Bypass**, Everyone. Only `/v1` opens. To shut it again,
   change it back to Service Auth.

Check without a key (403 from Cloudflare), with a wrong one (401 from the gateway), then with a real one (the models):

```
curl -s -o /dev/null -w '%{http_code}\n' https://<orbit host>/v1/models
curl -s https://<orbit host>/v1/models -H "Authorization: Bearer ogw_wrong"
curl -s https://<orbit host>/v1/models -H "Authorization: Bearer $ORBIT_GATEWAY_KEY"
```

To undo: delete the route. The admin port is never routed.

## 3. Changes from Orbit

Orbit receives names, counts and times: day totals, balances, and the last 100 requests without their content.

To let the Gateway page change providers, keys, combos, budgets and switches, run the command it shows in the
folder of the database, then restart:

```
sudo sh -c 'cd /var/lib/orbit-gateway && orbit-gateway manage <code> -config /etc/orbit-gateway/gateway.json'
sudo systemctl restart orbit-gateway
```

A key typed on the page is encrypted in the browser for this machine. Orbit keeps only the encrypted form;
the private key is `seal.key` next to the database, which the backup does not copy. If it is lost, add the
provider keys again. `manage` prints its fingerprint, to compare with the one on the page.
