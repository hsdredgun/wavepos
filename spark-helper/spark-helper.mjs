#!/usr/bin/env node
// spark-helper holds the Spark wallet for WavePos. It serves a tiny API on
// localhost: create a Lightning invoice, check one, read the balance and
// history. Paying invoices is off unless PAY_MAX_SATS is set, and then only
// within that limit per payment and PAY_DAILY_SATS a day. If SWEEP_ADDRESS
// is set, it also moves the balance on-chain from inside this process, so
// the seed never has to be loaded twice.
//
//   node spark-helper.mjs new   create a wallet, write its seed to the file
//   node spark-helper.mjs       run the API (and the sweep, if configured)

import { SparkWallet } from "@buildonspark/spark-sdk";
import bolt11 from "light-bolt11-decoder";
import { createHash } from "node:crypto";
import { readFileSync, renameSync, writeFileSync } from "node:fs";
import http from "node:http";
import { dirname, join } from "node:path";

const env = process.env;
const PORT = Number(env.SPARK_HELPER_PORT || 10040);
const MNEMONIC_FILE = env.SPARK_MNEMONIC_FILE || "/root/.spark-pos/mnemonic";
const NETWORK = env.SPARK_NETWORK || "MAINNET";

// WavePos watches every invoice for 65 minutes, so it must expire first.
const INVOICE_EXPIRY_SECONDS = 3600;

const SWEEP_ADDRESS = env.SWEEP_ADDRESS || "";
// Sweep once the balance is worth SWEEP_THRESHOLD_FIAT in SWEEP_CURRENCY,
// or, if that's unset, once it reaches SWEEP_THRESHOLD_SATS.
const SWEEP_THRESHOLD_FIAT = Number(env.SWEEP_THRESHOLD_FIAT || 0);
const SWEEP_CURRENCY = (env.SWEEP_CURRENCY || "AUD").toUpperCase();
const SWEEP_THRESHOLD_SATS = Number(env.SWEEP_THRESHOLD_SATS || 1_000_000);
const SWEEP_MAX_FEE_PPM = Number(env.SWEEP_MAX_FEE_PPM || 2000);
const SWEEP_SPEED = (env.SWEEP_SPEED || "SLOW").toUpperCase();
const SWEEP_EVERY_MIN = Number(env.SWEEP_EVERY_MIN || 10);
// SWEEP_AT ("03:00") checks once a day at that local time instead of every
// SWEEP_EVERY_MIN minutes. Set TZ (e.g. Europe/London) to pick the zone.
const SWEEP_AT = env.SWEEP_AT || "";

// Paying invoices from the owner's dashboard. PAY_MAX_SATS = 0 turns it off.
// The fee cap is PAY_MAX_FEE_PPM of the amount, but never under 50 sats.
const PAY_MAX_SATS = Number(env.PAY_MAX_SATS || 0);
const PAY_DAILY_SATS = Number(env.PAY_DAILY_SATS || PAY_MAX_SATS);
const PAY_MAX_FEE_PPM = Number(env.PAY_MAX_FEE_PPM || 10_000);
const PAY_LOG = env.PAY_LOG || join(dirname(MNEMONIC_FILE), "payments.json");

const log = (...a) => console.log(new Date().toISOString(), ...a);

// lastSweep is the latest sweep outcome, shown on the dashboard.
let lastSweep = null;
function sweepNote(text) {
  lastSweep = { at: new Date().toISOString(), text };
  log(`sweep: ${text}`);
}

let historyCache = null;

// The wallet does one money-moving job at a time: a payment or the sweep.
let paying = false, sweeping = false;

// Invoices created and not yet settled, by id. The sweep waits while any
// recent one is open, so it never runs while a customer is paying.
const openInvoices = new Map();
const QR_LIFE_MS = 15 * 60_000;

async function open(mnemonic) {
  const { wallet, mnemonic: m } = await SparkWallet.initialize({
    mnemonicOrSeed: mnemonic,
    options: { network: NETWORK },
  });
  return { wallet, mnemonic: m };
}

if (process.argv[2] === "new") {
  const { wallet, mnemonic } = await open(undefined);
  // "wx" refuses to overwrite an existing seed.
  writeFileSync(MNEMONIC_FILE, mnemonic + "\n", { mode: 0o600, flag: "wx" });
  log(`new ${NETWORK} wallet, seed written to ${MNEMONIC_FILE}`);
  log("identity pubkey:", await wallet.getIdentityPublicKey());
  log("Write the 12 words in that file down on paper (BIP39, Spark wallets restore it).");
  await wallet.cleanupConnections();
  process.exit(0);
}

const { wallet } = await open(readFileSync(MNEMONIC_FILE, "utf8").trim());
log(`spark wallet ready on ${NETWORK}, identity`, await wallet.getIdentityPublicKey());

// toSats reads a Lightspark CurrencyAmount.
function toSats(a) {
  if (!a) return 0;
  switch (a.originalUnit) {
    case "SATOSHI": return a.originalValue;
    case "MILLISATOSHI": return Math.floor(a.originalValue / 1000);
    case "BITCOIN": return Math.round(a.originalValue * 1e8);
  }
  throw new Error(`unexpected fee unit ${a.originalUnit}`);
}

// decodeMemo undoes the base64 Spark's history uses for invoice memos. A
// memo that isn't clean base64 text is returned as is.
function decodeMemo(m) {
  if (!m) return "";
  if (!/^[A-Za-z0-9+/]+={0,2}$/.test(m) || m.length % 4) return m;
  const buf = Buffer.from(m, "base64");
  const text = buf.toString("utf8");
  if (buf.toString("base64") !== m || /[\u0000-\u001f\ufffd]/.test(text)) return m;
  return text;
}

// safeSats is toSats for display: an odd unit shows as 0, not an error.
function safeSats(a) {
  try {
    return toSats(a);
  } catch {
    return 0;
  }
}

// receiveStatus maps a LightningReceiveRequest status to what WavePos needs.
// The customer has paid once the SSP has the Lightning payment; claiming the
// transfer into the wallet follows within seconds. "stuck" means the payer
// paid but the transfer to us failed: staff must look before refunding.
function receiveStatus(s) {
  switch (s) {
    case "LIGHTNING_PAYMENT_RECEIVED":
    case "TRANSFER_COMPLETED":
      return "paid";
    case "TRANSFER_FAILED":
      return "stuck";
    case "TRANSFER_CREATION_FAILED":
    case "REFUND_SIGNING_COMMITMENTS_QUERYING_FAILED":
    case "REFUND_SIGNING_FAILED":
    case "PAYMENT_PREIMAGE_RECOVERING_FAILED":
      return "failed";
  }
  return "pending";
}

const routes = {
  async "/v1/invoice/create"({ amt_sat, memo }) {
    if (!Number.isSafeInteger(amt_sat) || amt_sat < 1) {
      throw Object.assign(new Error("amt_sat must be a positive integer"), { code: 400 });
    }
    const r = await wallet.createLightningInvoice({
      amountSats: amt_sat,
      memo: memo || undefined,
      expirySeconds: INVOICE_EXPIRY_SECONDS,
    });
    openInvoices.set(r.id, Date.now());
    return { id: r.id, invoice: r.invoice.encodedInvoice };
  },

  async "/v1/invoice/status"({ id }) {
    if (typeof id !== "string" || !id) {
      throw Object.assign(new Error("id required"), { code: 400 });
    }
    const r = await wallet.getLightningReceiveRequest(id);
    if (!r) throw Object.assign(new Error("no such invoice"), { code: 404 });
    const status = receiveStatus(r.status);
    if (status !== "pending") openInvoices.delete(id);
    if (status === "stuck") log(`invoice ${id}: paid but transfer failed (${r.status})`);
    return { status, spark_status: r.status };
  },

  "/v1/pay/quote": payQuote,
  "/v1/pay/send": paySend,
  "/v1/pay/status": payStatus,

  async "/v1/balance"() {
    const { satsBalance: b } = await wallet.getBalance();
    return {
      available_sat: String(b.available),
      owned_sat: String(b.owned),
      incoming_sat: String(b.incoming),
      sweep: SWEEP_ADDRESS
        ? {
            address: SWEEP_ADDRESS,
            threshold_fiat: SWEEP_THRESHOLD_FIAT,
            threshold_sat: SWEEP_THRESHOLD_FIAT > 0 ? 0 : SWEEP_THRESHOLD_SATS,
            currency: SWEEP_CURRENCY,
            max_fee_ppm: SWEEP_MAX_FEE_PPM,
            at: SWEEP_AT || null,
            every_min: SWEEP_AT ? null : SWEEP_EVERY_MIN,
            last: lastSweep,
          }
        : null,
      pay: PAY_MAX_SATS > 0
        ? {
            max_sat: PAY_MAX_SATS,
            daily_sat: PAY_DAILY_SATS,
            used_24h_sat: usedToday(),
            max_fee_ppm: PAY_MAX_FEE_PPM,
          }
        : null,
    };
  },

  // history lists every payment the wallet has made or received, newest
  // first. Spark's internal leaf swaps are left out: they move nothing in
  // or out. The whole list is cached briefly so dashboards refreshing every
  // 30 seconds don't page through the history each time.
  async "/v1/history"() {
    if (historyCache && Date.now() - historyCache.at < 20_000) {
      return historyCache.value;
    }
    const PAGE = 200, MAX = 50_000;
    const transfers = [];
    for (let offset = 0; offset < MAX; offset += PAGE) {
      const { transfers: page } = await wallet.getTransfers(PAGE, offset);
      transfers.push(...page);
      if (page.length < PAGE) break;
    }
    const out = [];
    for (const t of transfers) {
      const kind = {
        PREIMAGE_SWAP: "lightning",
        COOPERATIVE_EXIT: "withdrawal",
        TRANSFER: "spark",
        UTXO_SWAP: "deposit",
      }[t.type];
      if (!kind) continue;
      const incoming = t.transferDirection === "INCOMING";
      const ur = t.userRequest || {};
      const st = t.status === "TRANSFER_STATUS_COMPLETED" ? "done"
        : t.status === "TRANSFER_STATUS_EXPIRED" || t.status === "TRANSFER_STATUS_RETURNED" ? "failed"
        : "pending";
      out.push({
        id: t.id,
        time: (t.createdTime || t.updatedTime)?.toISOString() ?? null,
        kind,
        direction: incoming ? "in" : "out",
        sats: incoming ? t.valueReceivedByWallet : t.valueSentByWallet,
        status: st,
        memo: decodeMemo(ur.invoice?.memo) || invoiceMemo(ur.encodedInvoice),
        txid: ur.coopExitTxid ?? "",
        fee_sat: ur.fee ? safeSats(ur.fee) + safeSats(ur.l1BroadcastFee) : null,
      });
    }
    historyCache = { at: Date.now(), value: { payments: out } };
    return historyCache.value;
  },
};

// --- paying invoices --------------------------------------------------------

const bad = (msg) => { throw Object.assign(new Error(msg), { code: 400 }); };

// The pay log remembers every invoice this wallet was asked to pay, by
// payment hash, so the daily limit survives a restart and an invoice is
// never paid twice.
let payLog = {};
try {
  payLog = JSON.parse(readFileSync(PAY_LOG, "utf8"));
} catch (e) {
  if (e.code !== "ENOENT") throw new Error(`${PAY_LOG}: ${e.message}`);
}
// A payment cut off by a restart before Spark answered is unsettled, not
// pending: paying it again reaches the same transfer.
for (const p of Object.values(payLog)) {
  if (p.status === "pending" && !p.request_id) p.status = "error";
}
function savePayLog() {
  writeFileSync(PAY_LOG + ".tmp", JSON.stringify(payLog, null, 2) + "\n", { mode: 0o600 });
  renameSync(PAY_LOG + ".tmp", PAY_LOG);
}

// usedToday sums the last 24 hours of payments, fees included, except
// those known to have failed and the invoice given (a retry of itself).
function usedToday(exceptHash) {
  const since = Date.now() - 24 * 3600_000;
  let sum = 0;
  for (const [hash, p] of Object.entries(payLog)) {
    if (hash === exceptHash || p.status === "failed") continue;
    if (Date.parse(p.time) >= since) sum += p.sats + (p.fee_sat || 0);
  }
  return sum;
}

const feeCap = (sats) => Math.max(50, Math.ceil((sats * PAY_MAX_FEE_PPM) / 1e6));

// transferIdFor derives the Spark transfer id from the payment hash. Every
// attempt at one invoice goes out under the same id, so a retry after an
// error or a restart reaches the first attempt instead of paying again.
function transferIdFor(hash) {
  const b = createHash("sha256").update("wavepos-pay:" + hash).digest();
  b[6] = (b[6] & 0x0f) | 0x40;
  b[8] = (b[8] & 0x3f) | 0x80;
  const h = b.subarray(0, 16).toString("hex");
  return `${h.slice(0, 8)}-${h.slice(8, 12)}-${h.slice(12, 16)}-${h.slice(16, 20)}-${h.slice(20)}`;
}

// invoiceMemo is the description of an encoded invoice, or "".
function invoiceMemo(inv) {
  try {
    return inv ? bolt11.decode(inv).description || "" : "";
  } catch {
    return "";
  }
}

// Invoices made by a Spark wallet carry the receiver's Spark identity, as a
// fallback address or as a route hint on this channel id. The SDK then pays
// them Spark to Spark, which is free, instead of over Lightning.
const SPARK_HINT_SCID = "f42400f424000001";
function sparkReceiver(d) {
  if (d.sections.some((s) => s.name === "fallback_address")) return true;
  return (d.route_hints || []).some((hops) =>
    (hops || []).some((h) => h.short_channel_id === SPARK_HINT_SCID));
}

function parseInvoice(raw) {
  if (typeof raw !== "string") bad("invoice required");
  const invoice = raw.trim().replace(/^lightning:/i, "").replace(/\s+/g, "").toLowerCase();
  if (!invoice) bad("invoice required");
  let d;
  try {
    d = bolt11.decode(invoice);
  } catch (e) {
    bad(`not a Lightning invoice (${e.message})`);
  }
  const net = d.sections.find((s) => s.name === "coin_network")?.letters;
  if (NETWORK === "MAINNET" && net !== "bc") bad("that invoice isn't for Bitcoin mainnet");
  const msat = d.sections.find((s) => s.name === "amount")?.value;
  if (!msat) bad("that invoice has no amount: ask for one with the amount in it");
  const sats = Math.ceil(Number(msat) / 1000);
  // expiry is the invoice's lifetime in seconds from its timestamp.
  const created = d.sections.find((s) => s.name === "timestamp")?.value ?? 0;
  const expires = (created + (d.expiry ?? 3600)) * 1000;
  if (expires < Date.now() + 30_000) bad("that invoice has expired: ask for a new one");
  if (!/^[0-9a-f]{64}$/.test(d.payment_hash || "")) bad("invoice has no payment hash");
  return { invoice, sats, hash: d.payment_hash, memo: d.description || "", expires,
    spark: sparkReceiver(d) };
}

// checkPay refuses a payment the limits or the pay log don't allow.
function checkPay({ sats, hash }, fee) {
  if (!(PAY_MAX_SATS > 0)) bad("paying is off: set PAY_MAX_SATS for spark-helper");
  const prev = payLog[hash];
  if (prev?.status === "paid") bad("that invoice is already paid");
  if (prev?.status === "pending") bad("that invoice is being paid already");
  if (prev?.status === "failed") bad("that invoice failed before: ask for a new one");
  if (sats > PAY_MAX_SATS) {
    bad(`${sats.toLocaleString()} sats is over the limit of ${PAY_MAX_SATS.toLocaleString()} per payment`);
  }
  const left = PAY_DAILY_SATS - usedToday(hash);
  if (sats + fee > left) {
    bad(`over the daily limit: ${Math.max(0, left).toLocaleString()} sats left in the last 24 hours`);
  }
}

// sendStatus maps a LightningSendRequest status. Only the failure statuses
// mean the invoice was not paid; anything unclear stays pending.
function sendStatus(s) {
  switch (s) {
    case "LIGHTNING_PAYMENT_SUCCEEDED":
    case "PREIMAGE_PROVIDED":
    case "TRANSFER_COMPLETED":
      return "paid";
    case "LIGHTNING_PAYMENT_FAILED":
    case "USER_TRANSFER_VALIDATION_FAILED":
    case "PENDING_USER_SWAP_RETURN":
    case "USER_SWAP_RETURNED":
    case "USER_SWAP_RETURN_FAILED":
      return "failed";
  }
  return "pending";
}

// noteFee records the fee Spark charged. Spark reports 0 until it has
// worked the fee out, so a 0 is ignored: fee_sat keeps the cap the payment
// went out with (what the daily limit counts), fee_paid the real fee.
function noteFee(p, fee) {
  const f = safeSats(fee);
  if (f > 0) p.fee_sat = p.fee_paid = f;
}

async function payQuote({ invoice }) {
  const inv = parseInvoice(invoice);
  checkPay(inv, 0);
  const est = await wallet.getLightningSendFeeEstimate({ encodedInvoice: inv.invoice });
  const fee = Math.ceil(typeof est === "object" ? safeSats(est?.feeEstimate) : Number(est));
  if (!Number.isFinite(fee) || fee < 0) bad("no fee estimate for that invoice");
  if (fee > feeCap(inv.sats)) {
    bad(`fee ${fee} sats is over the cap of ${feeCap(inv.sats)} (${PAY_MAX_FEE_PPM} ppm)`);
  }
  checkPay(inv, fee);
  const { satsBalance } = await wallet.getBalance();
  const avail = Number(satsBalance.available);
  if (inv.sats + fee > avail) {
    bad(`not enough balance: ${avail.toLocaleString()} sats available`);
  }
  return {
    amount_sat: inv.sats,
    fee_sat: fee,
    memo: inv.memo,
    hash: inv.hash,
    expires_at: new Date(inv.expires).toISOString(),
    available_sat: avail,
    daily_left_sat: PAY_DAILY_SATS - usedToday(inv.hash),
    // fee_sat stays the Lightning fee: the SDK falls back to Lightning if
    // the Spark details don't check out, so the cap must cover that.
    spark_direct: inv.spark,
  };
}

async function paySend({ invoice, max_fee_sat }) {
  const inv = parseInvoice(invoice);
  if (!Number.isSafeInteger(max_fee_sat) || max_fee_sat < 0) bad("max_fee_sat required");
  if (max_fee_sat > feeCap(inv.sats)) bad(`max_fee_sat is over the cap of ${feeCap(inv.sats)}`);
  checkPay(inv, max_fee_sat);
  if (sweeping) bad("the sweep to L1 is running: try again in a minute");
  if (paying) bad("another payment is going out: try again in a moment");

  paying = true;
  const p = (payLog[inv.hash] = {
    ...payLog[inv.hash],
    time: new Date().toISOString(),
    sats: inv.sats,
    fee_sat: max_fee_sat,
    memo: inv.memo,
    transfer_id: transferIdFor(inv.hash),
    status: "pending",
  });
  delete p.error;
  savePayLog();
  log(`pay: ${inv.sats} sats (fee up to ${max_fee_sat}) for "${inv.memo}" hash ${inv.hash}`);
  try {
    const r = await wallet.payLightningInvoice({
      invoice: inv.invoice,
      maxFeeSats: max_fee_sat,
      transferId: p.transfer_id,
      preferSpark: true, // free Spark transfer when the invoice allows it
    });
    if (typeof r?.status === "string" && "encodedInvoice" in r) {
      p.request_id = r.id;
      p.spark_status = r.status;
      p.status = sendStatus(r.status);
      noteFee(p, r.fee);
    } else {
      p.status = "paid"; // went Spark to Spark: done, and free
      p.fee_sat = p.fee_paid = 0;
      p.spark_status = "SPARK_TRANSFER";
    }
    log(`pay: ${inv.hash} ${p.status} (${p.spark_status ?? "spark transfer"})`);
    return { status: p.status, hash: inv.hash, fee_sat: p.fee_paid ?? null };
  } catch (e) {
    // The payment may or may not have gone out. Paying the same invoice
    // again reuses the transfer id, so it settles this attempt instead.
    p.status = "error";
    p.error = e.message;
    log(`pay: ${inv.hash} error: ${e.message}`);
    return { status: "error", hash: inv.hash, message: e.message };
  } finally {
    paying = false;
    historyCache = null;
    savePayLog();
  }
}

async function payStatus({ hash }) {
  const p = payLog[hash];
  if (!p) throw Object.assign(new Error("no such payment"), { code: 404 });
  if (p.status === "pending" && p.request_id) {
    const r = await wallet.getLightningSendRequest(p.request_id);
    if (r) {
      p.spark_status = r.status;
      p.status = sendStatus(r.status);
      noteFee(p, r.fee);
      if (p.status !== "pending") {
        log(`pay: ${hash} ${p.status} (${r.status})`);
        historyCache = null;
        savePayLog();
      }
    }
  }
  return { status: p.status, fee_sat: p.fee_paid ?? null, spark_status: p.spark_status ?? null };
}

function send(res, code, v) {
  res.writeHead(code, { "Content-Type": "application/json" });
  res.end(JSON.stringify(v));
}

const server = http.createServer((req, res) => {
  const route = routes[req.url];
  if (!route) return send(res, 404, { message: "not found" });
  if (req.method !== "POST") return send(res, 405, { message: "POST only" });

  let body = "";
  req.setEncoding("utf8");
  req.on("data", (c) => {
    body += c;
    if (body.length > 8192) req.destroy();
  });
  req.on("end", async () => {
    try {
      send(res, 200, await route(body ? JSON.parse(body) : {}));
    } catch (e) {
      const code = e.code === 400 || e.code === 404 ? e.code : 500;
      log(`${req.url}: ${e.message}`);
      send(res, code, { message: e.message });
    }
  });
});

// Loopback only: the API has no auth of its own. WavePos only lets the owner
// key reach the pay routes.
server.listen(PORT, "127.0.0.1", () => log(`listening on 127.0.0.1:${PORT}`));

// --- optional sweep to an on-chain address ---------------------------------

let lastRefused = 0;

async function getJSON(url) {
  const res = await fetch(url, { signal: AbortSignal.timeout(10_000) });
  if (!res.ok) throw new Error(`${url}: HTTP ${res.status}`);
  return res.json();
}

// btcPrice returns the BTC price in SWEEP_CURRENCY: Coinbase, then Kraken.
async function btcPrice() {
  let p;
  try {
    const j = await getJSON(`https://api.coinbase.com/v2/prices/BTC-${SWEEP_CURRENCY}/spot`);
    p = Number(j?.data?.amount);
  } catch (e) {
    const j = await getJSON(`https://api.kraken.com/0/public/Ticker?pair=XBT${SWEEP_CURRENCY}`);
    p = Number(Object.values(j?.result ?? {})[0]?.c?.[0]);
  }
  if (!(p > 0) || !Number.isFinite(p)) throw new Error(`no BTC/${SWEEP_CURRENCY} price`);
  return p;
}

async function thresholdSats() {
  if (SWEEP_THRESHOLD_FIAT > 0) {
    return Math.round((SWEEP_THRESHOLD_FIAT / (await btcPrice())) * 1e8);
  }
  return SWEEP_THRESHOLD_SATS;
}

async function sweep() {
  for (const [id, t] of openInvoices) {
    if (Date.now() - t > QR_LIFE_MS) openInvoices.delete(id);
  }
  if (openInvoices.size > 0) return "busy"; // a customer may be paying right now
  if (paying) return "busy";

  const { satsBalance } = await wallet.getBalance();
  const avail = Number(satsBalance.available);
  const threshold = await thresholdSats();
  if (avail < threshold) return;
  // Asking for a quote can make the SSP swap leaves, so after a refusal
  // don't ask again for an hour.
  if (Date.now() - lastRefused < 3600_000) return;

  const q = await wallet.getWithdrawalFeeQuote({
    amountSats: avail,
    withdrawalAddress: SWEEP_ADDRESS,
  });
  if (!q) {
    sweepNote(`no fee quote for ${avail} sats`);
    lastRefused = Date.now();
    return;
  }
  const speed = SWEEP_SPEED[0] + SWEEP_SPEED.slice(1).toLowerCase();
  const fee = toSats(q[`userFee${speed}`]) + toSats(q[`l1BroadcastFee${speed}`]);
  const ppm = Math.round((fee * 1e6) / avail);
  if (ppm > SWEEP_MAX_FEE_PPM) {
    sweepNote(`fee ${fee} sats (${ppm} ppm) > ${SWEEP_MAX_FEE_PPM} ppm on ${avail}, not sweeping`);
    lastRefused = Date.now();
    return;
  }

  sweepNote(`withdrawing ${avail} sats (fee ${fee}, ${ppm} ppm, ${SWEEP_SPEED})`);
  const r = await wallet.withdraw({
    onchainAddress: SWEEP_ADDRESS,
    exitSpeed: SWEEP_SPEED,
    feeQuoteId: q.id,
    feeAmountSats: fee,
    amountSats: avail,
    deductFeeFromWithdrawalAmount: true,
  });
  sweepNote(`sent ${avail} sats (fee ${fee}): ${r?.status ?? "status unknown"}` +
    (r?.coopExitTxid ? `, txid ${r.coopExitTxid}` : ""));
}

if (SWEEP_ADDRESS) {
  if (!["FAST", "MEDIUM", "SLOW"].includes(SWEEP_SPEED)) {
    throw new Error(`SWEEP_SPEED must be FAST, MEDIUM or SLOW, not ${SWEEP_SPEED}`);
  }
  const from = SWEEP_THRESHOLD_FIAT > 0
    ? `${SWEEP_THRESHOLD_FIAT} ${SWEEP_CURRENCY}`
    : `${SWEEP_THRESHOLD_SATS} sats`;
  const when = SWEEP_AT ? `daily at ${SWEEP_AT} (${Intl.DateTimeFormat().resolvedOptions().timeZone})`
    : `every ${SWEEP_EVERY_MIN} min`;
  log(`sweep: to ${SWEEP_ADDRESS} from ${from}, max ${SWEEP_MAX_FEE_PPM} ppm, ${when}`);

  const runOnce = async () => {
    if (sweeping) return null;
    sweeping = true;
    try {
      return await sweep();
    } catch (e) {
      sweepNote(`error: ${e.message}`);
      return null;
    } finally {
      sweeping = false;
    }
  };

  if (SWEEP_AT) {
    const m = /^(\d{1,2}):(\d{2})$/.exec(SWEEP_AT);
    if (!m || Number(m[1]) > 23 || Number(m[2]) > 59) {
      throw new Error(`SWEEP_AT must be HH:MM, not ${SWEEP_AT}`);
    }
    // msUntilNext is the time to the next SWEEP_AT in local time.
    const msUntilNext = () => {
      const now = new Date(), next = new Date(now);
      next.setHours(Number(m[1]), Number(m[2]), 0, 0);
      if (next <= now) next.setDate(next.getDate() + 1);
      return next - now;
    };
    const daily = async () => {
      // A customer paying at that moment delays it by 15 minutes.
      if ((await runOnce()) === "busy") return setTimeout(daily, QR_LIFE_MS);
      setTimeout(daily, msUntilNext());
    };
    setTimeout(daily, msUntilNext());
  } else {
    setInterval(runOnce, SWEEP_EVERY_MIN * 60_000);
  }
}

async function shutdown(sig) {
  log(`${sig}, shutting down`);
  server.close();
  await wallet.cleanupConnections().catch(() => {});
  process.exit(0);
}
process.on("SIGTERM", () => shutdown("SIGTERM"));
process.on("SIGINT", () => shutdown("SIGINT"));
