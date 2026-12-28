# WavePos

A tiny point-of-sale for taking Bitcoin payments at a shop counter, built on
a [Spark](https://www.spark.money/) wallet.

Punch in an amount in your local currency, the customer picks a tip and
scans a Lightning QR, and the screen goes green when it's paid. There are no
Lightning channels to open, no inbound liquidity to manage, and no domain to
buy. An owner dashboard shows your takings, the tips you owe staff, and lets
you pay Lightning invoices.

<p>
  <img src="docs/keypad.jpg" alt="WavePos keypad" height="320">
  <img src="docs/invoice.jpg" alt="WavePos invoice QR" height="320">
</p>

> [!WARNING]
> **Young software holding real money.** The wallet is a hot wallet on the
> machine that runs WavePos. Treat this as a "we also accept Bitcoin" option,
> keep the auto-sweep on, and don't keep more in it than you can afford to
> lose.

## Features

- **Fiat keypad** with live BTC conversion (Coinbase, with Kraken as fallback).
- **Tips**: after Charge the customer picks No tip, 5, 10, 15% or a custom
  amount. Tips go into one shared jar.
- **The server owns each bill.** It watches every QR it ever made for about
  an hour, including ones replaced, timed out or cancelled. If one of those
  gets paid anyway, the till shows a red alert instead of the money going
  unnoticed. A reload or a sleeping tablet picks the bill up where it was.
- **Owner dashboard**: balance, today / this month / all time, the full
  payment history with CSV export, tips owed to staff, and the sweep's
  progress.
- **Pay invoices from the dashboard** (optional), with per-payment and daily
  limits. Pay tips shows the sats to ask staff for, then clears them.
- **Daily auto-sweep** of the balance to an on-chain address once it's worth
  more than a set amount, with a fee cap.
- **Two keys**: the shop key opens the till only; the owner key opens
  everything.

## How it works

```
Tablet browser ──HTTPS──> wavepos (Go, one binary) ──HTTP, localhost──> spark-helper (Node)
                                                                              │
                                                                   Spark wallet (holds the seed)
```

- **wavepos** serves the till and the dashboard, converts fiat to sats and
  keeps track of bills. It never sees the seed.
- **spark-helper** is a small Node program that holds the Spark wallet
  (Spark's SDK is JavaScript only). It listens on `127.0.0.1` only and can
  create invoices, check them, and read the balance and history. It pays
  invoices only if you turn that on, and runs the sweep from inside the same
  process, so the seed is loaded in one place.
- Customers pay with **any Lightning wallet**.

## Setup

These steps run as root, for example in a dedicated container or VM. Adjust
the `/root/...` paths if you run it as another user.

**You need:** Linux with systemd, Node.js 20 or newer with `npm`, `openssl`,
and a [Tailscale](https://tailscale.com/) account if you want the public
HTTPS address from step 5.

### 1. Install

Download the binary and the helper from
[Releases](https://github.com/hsdredgun/wavepos/releases) (Linux amd64 and
arm64, checksums in `SHA256SUMS`):

```sh
cd /tmp
base=https://github.com/hsdredgun/wavepos/releases/latest/download
# Use wavepos-linux-arm64 on a Raspberry Pi
curl -fLO $base/wavepos-linux-amd64 -fLO $base/spark-helper.tar.gz -fLO $base/SHA256SUMS
sha256sum --ignore-missing -c SHA256SUMS
install -m 755 wavepos-linux-amd64 /usr/local/bin/wavepos
tar xzf spark-helper.tar.gz -C /opt
cd /opt/spark-helper && npm install --omit=dev
```

Or build from a clone: `go build -o wavepos .` and copy the `spark-helper`
folder to `/opt/spark-helper`.

### 2. Create the wallet

```sh
mkdir -m 700 -p /root/.spark-pos
cd /opt/spark-helper && node spark-helper.mjs new
```

This writes a 12-word BIP39 seed to `/root/.spark-pos/mnemonic`. **Write
those words down on paper**: they are the wallet. To use an existing Spark
wallet instead, put its 12 words in that file (`chmod 600`). Only one
program may use a seed at a time.

### 3. Keys

The shop key opens the till; the owner key opens the dashboard as well.
Make both:

```sh
(umask 077; openssl rand -hex 16 > /root/.wavepos-key)
(umask 077; openssl rand -hex 16 > /root/.wavepos-owner-key)
```

Open `https://<your-pos>/?k=<shop key>` once on the till and add it to the
home screen. Staff just tap the icon. Open
`https://<your-pos>/dashboard?o=<owner key>` on your own phone or laptop.
Anyone without a key sees `Locked`.

Keep the owner link to yourself: with paying turned on (step 7), it can
send money out up to your daily limit. If it leaks, write a new owner key
and restart WavePos.

### 4. Run both with systemd

Install the example service files from this repo's `contrib/` folder:

```sh
cd /etc/systemd/system
raw=https://raw.githubusercontent.com/hsdredgun/wavepos/main/contrib
curl -fLO $raw/spark-helper.service -fLO $raw/wavepos.service
```

Add your keys to the `ExecStart=` line in
`/etc/systemd/system/wavepos.service` (see [Settings](#settings)):

```
ExecStart=/usr/local/bin/wavepos \
  -listen 127.0.0.1:8080 \
  -currency AUD \
  -key-file /root/.wavepos-key \
  -owner-key-file /root/.wavepos-owner-key
```

```sh
systemctl daemon-reload && systemctl enable --now spark-helper wavepos
```

Try it at `http://127.0.0.1:8080` on the machine itself. To reach it from
other devices on your network, change `-listen` to `:8080`.

### 5. Put it online with Tailscale Funnel

[Funnel](https://tailscale.com/kb/1223/funnel) gives you a public
`https://<machine>.<tailnet>.ts.net` address with a real certificate. You
don't need a domain or port forwarding, and the till doesn't need Tailscale
installed.

```sh
tailscale up --hostname=wavepos
tailscale funnel --bg 8080
```

A new Funnel name can take up to half an hour to show up in public DNS.

If this runs in a **Proxmox LXC container**, give it a TUN device first by
adding this to `/etc/pve/lxc/<id>.conf` on the host, then rebooting the
container:

```
lxc.cgroup2.devices.allow: c 10:200 rwm
lxc.mount.entry: /dev/net/tun dev/net/tun none bind,create=file
```

### 6. Auto-sweep to cold storage

spark-helper can move the whole balance to an on-chain address once it's
worth more than a set amount. Add a drop-in:

```sh
mkdir -p /etc/systemd/system/spark-helper.service.d
cat > /etc/systemd/system/spark-helper.service.d/sweep.conf <<'EOF'
[Service]
Environment=SWEEP_ADDRESS=bc1q...your-address...
Environment=SWEEP_THRESHOLD_FIAT=500
Environment=SWEEP_CURRENCY=AUD
Environment=SWEEP_MAX_FEE_PPM=1000
Environment=SWEEP_AT=03:00
Environment=TZ=Europe/London
EOF
systemctl daemon-reload && systemctl restart spark-helper
journalctl -u spark-helper -n 5 --no-pager
```

Check that the address in the log line matches your wallet's, character for
character. A wrong address sends everything where you can't get it back.

| Variable | Default | |
|---|---|---|
| `SWEEP_ADDRESS` | empty (off) | On-chain address to sweep to |
| `SWEEP_THRESHOLD_FIAT` | `0` | Sweep once the balance is worth this much in `SWEEP_CURRENCY` |
| `SWEEP_CURRENCY` | `AUD` | |
| `SWEEP_THRESHOLD_SATS` | `1000000` | Used instead when `SWEEP_THRESHOLD_FIAT` is 0 |
| `SWEEP_MAX_FEE_PPM` | `2000` | Skip the sweep if the fee is higher than this share of the amount (1000 ppm = 0.1%) |
| `SWEEP_SPEED` | `SLOW` | `FAST`, `MEDIUM` or `SLOW` |
| `SWEEP_AT` | empty | Check once a day at this local time (`HH:MM`); set `TZ` for the time zone |
| `SWEEP_EVERY_MIN` | `10` | Check this often instead, when `SWEEP_AT` is empty |

The sweep waits while a customer may be paying, and never runs during a
payment from the dashboard. Its last result shows on the dashboard.

### 7. Paying invoices from the dashboard (optional)

Off by default. To turn it on, set limits in sats:

```sh
cat > /etc/systemd/system/spark-helper.service.d/pay.conf <<'EOF'
[Service]
Environment=PAY_MAX_SATS=300000
Environment=PAY_DAILY_SATS=500000
EOF
systemctl daemon-reload && systemctl restart spark-helper
```

A **Pay invoice** button then appears on the dashboard's Balance tile. Paste
an invoice, check the amount, fee and description, and confirm. The Tips
tile gets a **Pay tips** button too (see [Tips](#tips)).

| Variable | Default | |
|---|---|---|
| `PAY_MAX_SATS` | `0` (off) | Largest single payment |
| `PAY_DAILY_SATS` | `PAY_MAX_SATS` | Most paid in any 24 hours, fees included |
| `PAY_MAX_FEE_PPM` | `10000` | Fee cap as a share of the amount (never under 50 sats) |

Safeguards:

- Only the owner key reaches the pay routes; with no owner key set, paying
  is refused.
- The same invoice can never be paid twice. Every attempt at one invoice
  goes out as the same Spark transfer, so a retry after an error or a
  restart can't pay it again.
- Invoices without an amount, expired ones and ones for another network are
  refused.
- spark-helper keeps a log of payments in `payments.json` next to the seed,
  so the daily limit holds across restarts.

## Settings

WavePos settings are flags on the `ExecStart=` line of
`/etc/systemd/system/wavepos.service`. A flag you leave out uses its default.
After a change:

```sh
systemctl daemon-reload && systemctl restart wavepos
```

| Flag | Default | |
|---|---|---|
| `-listen` | `127.0.0.1:8080` | Use `:8080` to also allow LAN access |
| `-currency` | `AUD` | A currency with cents that Coinbase/Kraken quote against BTC (USD, EUR, GBP…). Currencies without decimals, such as JPY or KRW, aren't supported yet |
| `-memo` | empty | Prefix for the invoice memo. Payers can read it, so leave it empty if you'd rather not name your shop |
| `-key-file` | empty | Shop key file; empty leaves the till unlocked |
| `-owner-key-file` | empty | Owner key file; empty lets the shop key open the dashboard |
| `-tips` | `5,10,15` | Tip percentages after Charge (up to 4; a Custom button is always added), or `off` |
| `-max-bill` | `1000` | Largest bill in whole currency units, against fat-fingered amounts |
| `-data-dir` | `/var/lib/wavepos` | Where the tip payout ledger is kept |
| `-icon` | empty | Your logo as a PNG (180×180 works best), shown in the browser tab and as the home-screen icon |
| `-spark` | `http://127.0.0.1:10040` | spark-helper's address |

spark-helper's own settings are environment variables: `SPARK_HELPER_PORT`
(`10040`), `SPARK_MNEMONIC_FILE` (`/root/.spark-pos/mnemonic`), plus the
sweep and pay ones above.

## Tips

Each invoice memo ends with the sale and the tip, for example
`40.00 AUD + tip 5.00 AUD`. The dashboard adds the tips up and subtracts
every payout. What's left is **Tips owed to staff**, in your currency and in
sats at today's price.

To pay them, tap **Pay tips**: the dashboard shows the sats to ask your staff
for. They send you an invoice for that amount, you paste it, confirm, and the
tips are cleared. A smaller invoice clears its share; a bigger one is refused.

A tip can't be more than the sale (or 20.00 on small sales), so a
slip of the finger can't charge a customer double.

## Troubleshooting

| Symptom | Cause and fix |
|---|---|
| Red alert: "overpaid" or "paid on it afterwards" | A customer paid an old QR as well as the new one, or paid after the bill was cancelled. The money is in the wallet: refund them, or count it towards what they owe, then tap Done. |
| Red alert: Spark couldn't move a payment into the wallet | The customer paid, but the transfer to the wallet failed. Check `journalctl -u spark-helper` and the wallet before refunding. |
| "Lost track of the bill (server restarted)" | Bills live in WavePos's memory. Check the dashboard's payment list to see what was paid before charging again. |
| Page says `Locked` | The link is missing `?k=<key>` (till) or `?o=<key>` (dashboard). Open the full link once and re-add it to the home screen. |
| `spark-helper unreachable` | Check `systemctl status spark-helper` and its log. |
| Funnel address doesn't load ("server not found") | A new Funnel name can take up to half an hour to reach public DNS. Check with `dig +short <name>.ts.net @1.1.1.1`. Once that prints an IP, toggle the tablet's Wi-Fi to clear its cached "not found". |
| `No BTC/<currency> rate` | The machine can't reach Coinbase or Kraken, or neither quotes your currency code. |
| Sweep note says `not sweeping` | The fee was above `SWEEP_MAX_FEE_PPM`. It tries again at the next check; the fee as a share drops as the balance grows. |
| Pay says "Not sure it went through" | Spark didn't confirm either way. Wait a minute and press Pay again: it reuses the same transfer, so it can't pay twice. |
| After a power cut the POS stays down | The machine or container doesn't start on boot. On Proxmox: `pct set <id> --onboot 1`. |

## Upgrading from v0.2 (Wavelength)

v0.3 replaces Wavelength with Spark, which has no per-payment or balance
limits, so bills are no longer split. Empty the Wavelength wallet first,
then follow the setup above. `-waved`, `-macaroon`, `-max-invoice-sats` and
`-max-balance-sats` are gone, and `wave-sweep` is replaced by spark-helper's
own sweep.

## License

MIT
