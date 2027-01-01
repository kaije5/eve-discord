import { StatusChip } from "./components";
import { quantity } from "./format";
import type { Me, ProfitRow } from "./api";

export const buildLink = (row: ProfitRow) => `/app/planning/build?product=${row.product_id}&units=${row.units}`;

/** Where a row's blueprint comes from, in words: the pilot's character, or the not-owned what-if. */
export function blueprintWords(row: ProfitRow, me: Me): string {
  if (!row.owned) return `Assumed ME ${row.me}, TE ${row.te}`;
  const c = row.character_id === null ? null : me.characters.find((x) => x.id === row.character_id);
  const whose = c ? `${c.name}'s blueprint` : "A blueprint you own";
  return `${whose}, ME ${row.me}, TE ${row.te}`;
}

/** Whose skills priced a row the pilot does not own, said as borrowed and never as the owner's. */
export function borrowedWords(row: ProfitRow, me: Me): string {
  if (row.borrowed_from_character_id === null) return "No character with skills to borrow, so fees stay unknown";
  const c = me.characters.find((x) => x.id === row.borrowed_from_character_id);
  return `Fees and job time borrowed from ${c ? `${c.name}'s` : "another character's"} skills`;
}

export function BlueprintLines({ row, me }: { row: ProfitRow; me: Me }) {
  return (
    <>
      {!row.owned && <p className="muted profit__note">Blueprint not owned, cost of getting one not included</p>}
      <p className="muted profit__note">{blueprintWords(row, me)}</p>
      {!row.owned && <p className="muted profit__note">{borrowedWords(row, me)}</p>}
      <p className="muted profit__note">{`${quantity(row.runs)} runs, ${quantity(row.units)} units`}</p>
      {row.blueprint_stale && <p className="muted profit__note">The blueprint data is out of date: it was last read a while ago.</p>}
      {row.label !== "" && <p className="muted profit__note">{row.label}</p>}
    </>
  );
}

const QUALITY_WORDS = { complete: "Complete", stale: "Stale", partial: "Partial", unknown: "Unknown" } as const;

export function Quality({ row }: { row: ProfitRow }) {
  return (
    <>
      <StatusChip tone={row.quality === "complete" ? "good" : row.quality === "unknown" ? "neutral" : "caution"}>{QUALITY_WORDS[row.quality]}</StatusChip>
      {row.outlier && (
        <>
          {" "}
          <StatusChip tone="caution">Price far from the region average</StatusChip>
        </>
      )}
    </>
  );
}
