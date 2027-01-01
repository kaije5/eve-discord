// Words and exact figures for the profit finder page. Every amount is integer hundredths carried as
// text and handled as a BigInt; nothing here goes through a float. The page never ranks or decides:
// it only writes down what the server said.
import { formatIsk, parseMs, quantity, span } from "./format";
import type { ProfitFigure, ProfitMetric, ProfitObjective, ProfitReason, ProfitRow, ProfitSale, ProfitSigned } from "./api";

export const REASON_WORDS: Record<ProfitReason, string> = {
  no_price: "no price collected yet",
  price_stale: "a price is older than the freshness limit",
  ladder_too_short: "the market has fewer units than needed",
  no_hub: "no trade hub is set",
  too_large: "a number is too large to price",
  no_facility_profile: "no facility profile is chosen",
  no_cost_index: "no cost index for the system",
  no_recipe: "no manufacturing recipe",
  no_blueprint: "no blueprint",
  no_blueprint_runs: "the blueprint has no runs left",
  no_job_time: "no job time (skills not read)",
  no_fee_rate: "no fee rate (skills not read)",
  no_bids: "no buy orders to sell into",
  batch_not_absorbed: "the market cannot take the whole batch",
  over_limit: "over a limit",
  no_volume: "the item has no volume",
  no_investment: "nothing is invested",
  stale_skills: "skills are out of date",
  below_min_margin: "below your minimum margin",
  over_exposure_cap: "over your cap on ISK invested",
};

export const reasonList = (reasons: ProfitReason[]) => reasons.map((r) => REASON_WORDS[r]).join("; ");

export const OBJECTIVE_WORDS: Record<ProfitObjective, string> = {
  profit_per_hour: "Profit per hour",
  margin: "Margin",
  profit_per_m3: "Profit per m³",
  batch_profit: "Batch profit",
};

export const isk = (hundredths: string) => `${formatIsk(hundredths)} ISK`;

/** An amount, the priced part of one, or the word Unknown with why: an unknown amount is never a number. */
export function figureWords(f: ProfitFigure): string {
  if (f.state === "complete" && f.total !== null) return isk(f.total);
  const why = f.reasons.length > 0 ? ` (${reasonList(f.reasons)})` : "";
  if (f.state === "partial" && f.priced !== null) return `At least ${isk(f.priced)} for the priced part; ${quantity(f.unpriced)} units have no price${why}`;
  return `Unknown${why}`;
}

export function signedWords(s: ProfitSigned): string {
  if (s.state === "complete" && s.amount !== null) return isk(s.amount);
  const why = s.reasons.length > 0 ? ` (${reasonList(s.reasons)})` : "";
  if (s.state === "partial" && s.priced !== null) return `Priced part only: ${isk(s.priced)}${why}`;
  return `Unknown${why}`;
}

/** Floor division of BigInts: towards minus infinity, so a loss is never understated. */
export function floorDiv(a: bigint, b: bigint): bigint {
  const q = a / b;
  return a % b !== 0n && a < 0n !== b < 0n ? q - 1n : q;
}

/** Basis points as a percentage with two decimals, exact: 525 is "5.25 %". */
export function percentWords(bp: string): string {
  let v: bigint;
  try {
    v = BigInt(bp);
  } catch {
    return "Unknown";
  }
  const abs = v < 0n ? -v : v;
  return `${v < 0n ? "−" : ""}${abs / 100n}.${(abs % 100n).toString().padStart(2, "0")} %`;
}

export type MetricKind = "hour" | "margin" | "m3";

const UNIT: Record<MetricKind, string> = { hour: "ISK/h", margin: "", m3: "ISK/m³" };

export function metricWords(m: ProfitMetric, kind: MetricKind): string {
  if (m.value === null) return m.reason ? `Unknown (${REASON_WORDS[m.reason]})` : "Unknown";
  return kind === "margin" ? percentWords(m.value) : `${formatIsk(m.value)} ${UNIT[kind]}`;
}

/** Profit an hour for a profit and a job time in seconds, floored. Unknown without both. */
export function perHour(profit: ProfitSigned, seconds: string | null): string | null {
  if (profit.state !== "complete" || profit.amount === null || seconds === null) return null;
  try {
    const t = BigInt(seconds);
    if (t <= 0n) return null;
    return floorDiv(BigInt(profit.amount) * 3600n, t).toString();
  } catch {
    return null;
  }
}

export const perHourWords = (hundredths: string) => `${formatIsk(hundredths)} ISK/h`;

export const SALE_PHRASE: Record<ProfitSale["basis"], string> = {
  instant: "Into buy orders",
  listed: "Listed at the lowest ask",
};

/** Words for how old a row's prices are. */
export function observedAge(row: ProfitRow, now: number): string | null {
  const at = parseMs(row.observed_at_unix_ms);
  return at === null ? null : span(Math.max(0, now - at));
}

/** Percent typed by the pilot ("5", "5.25") to basis points, or null when it is not one. */
export function percentToBp(text: string): number | null {
  const m = /^(\d{1,4})(?:\.(\d{1,2}))?$/.exec(text.trim());
  if (!m) return null;
  const bp = Number(m[1]) * 100 + Number((m[2] ?? "").padEnd(2, "0") || "0");
  return bp <= 1_000_000 ? bp : null;
}

/** ISK typed by the pilot ("1,234.50") to integer hundredths as text; never a float. */
export function iskToHundredths(text: string): string | null {
  const m = /^(\d{1,3}(?:,\d{3})+|\d+)(?:\.(\d{1,2}))?$/.exec(text.trim());
  if (!m) return null;
  const whole = (m[1] ?? "").replace(/,/g, "");
  const h = BigInt(whole) * 100n + BigInt((m[2] ?? "").padEnd(2, "0") || "0");
  return h > 0n && h < 1n << 62n ? h.toString() : null;
}

/** Basis points back to the text the pilot would type: 525 is "5.25", 500 is "5". */
export function bpToPercentText(bp: number): string {
  const frac = bp % 100;
  if (frac === 0) return String(bp / 100);
  return `${Math.floor(bp / 100)}.${String(frac).padStart(2, "0").replace(/0$/, "")}`;
}
