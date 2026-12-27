# Mining Control

Watches and controls AxeOS (Bitaxe) miners on the LAN: per-chip error rates, history, alerts,
tuning, electricity cost, solo-mining odds and wallet balance. One Go binary, stdlib only.

## Run it locally

```sh
go build -o miningcontrol . && LISTEN_ADDR=127.0.0.1:8099 ./miningcontrol
```

Then open http://127.0.0.1:8099. Tests: `go vet ./... && go test -race ./...`

| Variable | Default | Meaning |
|---|---|---|
| `LISTEN_ADDR` | `127.0.0.1:8080` | Anything but loopback requires `ADMIN_PASSWORD` |
| `ADMIN_PASSWORD` | none | HTTP Basic password; any username works |
| `MINERS` | `Bitaxe 801=10.50.6.177` | `name=ip,name=ip`. First run only; after that use the page |
| `ALERT_WEBHOOK_URL` | none | ntfy, Discord or Slack URL. Treat it as a secret |
| `DATA_DIR` | `data` | `state.json` (settings, daily totals, events) and `samples.jsonl` (30 days, one row a minute) |
| `TIMEZONE` | `America/New_York` | For peak hours and daily totals |

## How the numbers are made

- **ASIC error %**: change in each chip's error counter × 2^32 hashes, divided by time and by that
  chip's hashrate. The miner's own page shows only the total for all chips.
- **Cost**: board watts plus a power supply loss (10% assumed, not measured) × the rate at that hour.
  Gaps over 60 s count as unmeasured. Holidays, which PSEG bills off-peak, are not handled.
- **Rates**: PSEG Long Island Rate 194, December 2026, from greencalculus.com, not from PSEG itself.
- **Earnings**: the long-run solo average. Actual income is zero until a block is found.
- **Outside calls**: mempool.space gets a price request every 5 minutes and the payout address about
  every 15.

Clock and voltage changes are limited to the values the board itself lists.

## Deploy (miningcontrol-dev)

A push to `dev` tests, builds and pushes the image. The namespace also needs `regcred` for the registry.

```sh
kubectl apply -f deploy/     # first time: the pod waits for the Secret
kubectl -n miningcontrol-dev create secret generic miningcontrol \
  --from-literal=ADMIN_PASSWORD="$(openssl rand -base64 24)"
kubectl -n miningcontrol-dev set image deploy/miningcontrol \
  miningcontrol=gitlab.brainchurts.com:5050/mrolsen/miningcontrol:$(git rev-parse HEAD)
```

Data is on a `local-path` volume: it lives on one node and is not backed up.
