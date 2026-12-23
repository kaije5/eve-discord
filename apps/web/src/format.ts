// Plain-words time and quantity helpers shared by the pages. Times arrive as epoch milliseconds in
// text; the caller passes "now" so tests never read the clock.

const MIN = 60_000;
const HOUR = 60 * MIN;
const DAY = 24 * HOUR;

function span(ms: number): string {
  const abs = Math.abs(ms);
  if (abs < HOUR) return `${Math.max(1, Math.round(abs / MIN))} min`;
  if (abs < 6 * HOUR) {
    const total = Math.round(abs / MIN);
    const h = Math.floor(total / 60);
    const m = total % 60;
    return m === 0 ? `${h} h` : `${h} h ${m} min`;
  }
  if (abs < 2 * DAY) return `${Math.floor(abs / HOUR)} h`;
  return `${Math.floor(abs / DAY)} d`;
}

/** "Due in 2 h", "Overdue by 3 h". */
export function dueWords(dueMs: number, nowMs: number): string {
  const diff = dueMs - nowMs;
  if (Math.abs(diff) < MIN) return "Due now";
  return diff > 0 ? `Due in ${span(diff)}` : `Overdue by ${span(diff)}`;
}

/** "Read 1 h ago": how old the data behind an item is. */
export function ageWords(observedMs: number, nowMs: number): string {
  const age = nowMs - observedMs;
  if (age < MIN) return "Read just now";
  return `Read ${span(age)} ago`;
}

/** Epoch milliseconds in text to a number, or `null` when it is not one. */
export function parseMs(text: string | null): number | null {
  if (text === null) return null;
  const n = Number(text);
  return Number.isFinite(n) ? n : null;
}

/** "2025-12-06 12:00 UTC" for an absolute time. */
export function stampUtc(text: string | null): string {
  const n = parseMs(text);
  if (n === null) return "unknown time";
  const d = new Date(n);
  return Number.isNaN(d.getTime()) ? "unknown time" : `${d.toISOString().slice(0, 16).replace("T", " ")} UTC`;
}

const numberFormat = new Intl.NumberFormat("en-US");

/** A quantity sent as text, with thousands separators; `null` is unknown, never zero. */
export function quantity(text: string | null): string {
  if (text === null) return "Unknown";
  try {
    return numberFormat.format(BigInt(text));
  } catch {
    return "Unknown";
  }
}
