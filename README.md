# Mining Control

Watches and controls AxeOS (Bitaxe) miners on the LAN: per-chip error rates, history, alerts,
tuning, electricity cost, solo-mining odds and wallet balance. One Go binary, stdlib only.

## Why it exists

It was built to find out whether one of the two chips in a new Bitaxe 801 was bad. The miner's own page
gives one error rate for the whole board, which hides which chip is failing. Measuring each chip showed
that ASIC 2 made nearly all the errors, and that voltage changed that while clock speed did not:

| Setting | ASIC 1 errors | ASIC 2 errors |
|---|---|---|
| 1150 mV, 525 to 625 MHz | under 0.1% | about 18% |
| 1200 mV, 525 to 690 MHz | under 0.1% | about 4% |

## Run it locally

```sh
go build ./cmd/miningcontrol && LISTEN_ADDR=127.0.0.1:8099 ./miningcontrol
```

Then open http://127.0.0.1:8099. Tests: `go vet ./... && go test -race ./...`

| Variable | Default | Meaning |
|---|---|---|
| `LISTEN_ADDR` | `127.0.0.1:8080` | Anything but loopback requires `ADMIN_PASSWORD` |
| `ADMIN_PASSWORD` | none | Password of the first `admin` account, used only while no accounts exist |
| `ADMIN_RESET` | none | Set to `1` for one start to reset `admin` to `ADMIN_PASSWORD` when locked out |
| `BACKUP_TOKEN` | none | Lets the nightly job read `/api/backup`, and nothing else |
| `MINERS` | `Bitaxe 801=10.50.6.177` | `name=ip,name=ip`. First run only; after that use the page |
| `ALERT_WEBHOOK_URL` | none | Fallback alert address; normally set on the Settings tab |
| `DATA_DIR` | `data` | `state.json` (settings, daily totals, events) and `samples.jsonl` (30 days, one row a minute) |
| `TIMEZONE` | `America/New_York` | For peak hours and daily totals |

## Layout

| Folder | What it holds |
|---|---|
| `cmd/miningcontrol` | Starts the program |
| `internal/app` | The app: monitoring, alerts, tuning, heat protection, accounts, saved files, and the web page in `web/` |
| `internal/axeos` | Talks to the miner |
| `internal/economics` | Electricity cost and solo-mining odds |
| `internal/mempool` | Bitcoin price and wallet balances |
| `internal/notify` | Sends alert messages |
| `deploy` | Kubernetes manifests |

## How the numbers are made

- **ASIC error %**: change in each chip's error counter × 2^32 hashes, divided by time and by that
  chip's hashrate. The miner's own page shows only the total for all chips.
- **Cost**: board watts plus a power supply loss (10% assumed, not measured) × the rate at that hour.
  Gaps over 60 s count as unmeasured. Holidays, which PSEG bills off-peak, are not handled.
- **Rates**: PSEG Long Island Rate 194, December 2026, from greencalculus.com, not from PSEG itself.
- **Useful hashrate**: hashrate minus the error share. Odds and earnings use this.
- **Earnings**: the long-run solo average. Actual income is zero until a block is found.
- **Outside calls**: mempool.space gets a price request every 5 minutes and the payout address about
  every 15.

Clock and voltage changes are limited to the values the board itself lists.

## People

Viewers look, operators also control miners, admins also manage settings, miners and people. Someone
added by an admin has to choose their own password at first sign-in. Five wrong passwords lock that name
for five minutes.

## Protection

- **Heat protection** (Settings, on by default at 66 °C): three hot readings in a row slow the clock one
  step, at most every 3 minutes. At the slowest clock it pauses mining. It never speeds back up by itself.
- **Find best settings** backs off at 66 °C, a regulator at 80 °C or 92% of rated power, and returns to
  the starting setting on failure, cancellation or a portal restart.

## Backups

The `backup` CronJob writes to the NAS at 03:15 and keeps 30 days. Backups hold history and settings, but
no passwords or alert address. To restore, write the file's `state` object to `state.json` and each entry of
`samples` as one line of `samples.jsonl` in `DATA_DIR`, with the app stopped.

## Deploy (miningcontrol-dev)

A push to `dev` tests, builds and pushes the image. The namespace also needs `regcred` for the registry.

```sh
kubectl apply -f deploy/     # first time: the pod waits for the Secret
kubectl -n miningcontrol-dev create secret generic miningcontrol \
  --from-literal=ADMIN_PASSWORD="$(openssl rand -base64 24)" \
  --from-literal=BACKUP_TOKEN="$(openssl rand -hex 32)"
kubectl -n miningcontrol-dev set image deploy/miningcontrol \
  miningcontrol=gitlab.brainchurts.com:5050/mrolsen/miningcontrol:$(git rev-parse HEAD)
```

Data is on a `local-path` volume, so it lives on one node.
