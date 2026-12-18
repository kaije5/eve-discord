import type { Tone } from "./Notice";

/** A pill that always holds a word; colour never carries the state alone. */
export function StatusChip({ tone = "neutral", children }: { tone?: Tone; children: string }) {
  return <span className={tone === "neutral" ? "chip" : `chip chip--${tone}`}>{children}</span>;
}
