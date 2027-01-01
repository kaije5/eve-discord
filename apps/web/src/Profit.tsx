import { keepPreviousData, useQuery, useQueryClient } from "@tanstack/react-query";
import { useEffect, useMemo, useRef, useState, type FormEvent, type Ref } from "react";
import { Button, ButtonLink, InfoTip, NameSearch, Notice, ResultGate, StatusChip, type Picked } from "./components";
import { EnsureQueryClient } from "./queryClient";
import { quantity } from "./format";
import { bookOf, IdNote, ItemName, itemText, NamesContext, PlaceName, useNames } from "./names";
import { ProfitDetailDialog } from "./ProfitDetail";
import { blueprintWords, BlueprintLines, buildLink, Quality } from "./profitParts";
import { ProfitSettingsDialog } from "./ProfitSettings";
import {
  dismissRow,
  fetchNames,
  fetchProfitList,
  fetchProfitSettings,
  hideBlueprint,
  PROFIT_BASES,
  PROFIT_OBJECTIVES,
  restoreRow,
  unhideBlueprint,
  unwatchItem,
  watchItem,
  type Me,
  type NamesResult,
  type ProfitBasis,
  type ProfitChange,
  type ProfitGroup,
  type ProfitList,
  type ProfitListResult,
  type ProfitObjective,
  type ProfitRow,
  type ProfitSettingsResult,
  type ProfitWatchItem,
} from "./api";
import {
  figureWords,
  isk,
  metricWords,
  OBJECTIVE_WORDS,
  observedAge,
  perHour,
  perHourWords,
  reasonList,
  SALE_PHRASE,
  signedWords,
} from "./profitWords";

interface PageProps {
  me: Me;
  onExpired: () => void;
  headingRef: Ref<HTMLHeadingElement>;
  now?: () => number;
}

export function ProfitPage(props: PageProps) {
  return (
    <EnsureQueryClient>
      <ProfitInner {...props} />
    </EnsureQueryClient>
  );
}

// ---- words shared by the rows ------------------------------------------------------------------

const BASIS_WORDS: Record<ProfitBasis, string> = {
  instant: "Instant sale into buy orders",
  listed: "Sell order at the lowest ask",
};

// ---- actions ----------------------------------------------------------------------------------

interface Actions {
  busy: boolean;
  details: (row: ProfitRow) => void;
  dismiss: (row: ProfitRow) => void;
  restore: (row: ProfitRow) => void;
  hide: (row: ProfitRow) => void;
}

export function RowActions({ row, actions, restoreMode = false }: { row: ProfitRow; actions: Actions; restoreMode?: boolean }) {
  const name = itemText(useNames(), row.product_id);
  return (
    <div className="profit__actions">
      <Button aria-label={`Details: ${name}`} onClick={() => actions.details(row)}>
        Details
      </Button>
      {row.can_build && row.owned && (
        <ButtonLink aria-label={`Build this: ${name}`} href={buildLink(row)}>
          Build this
        </ButtonLink>
      )}
      {restoreMode ? (
        <Button aria-label={`Restore ${name}`} disabled={actions.busy} onClick={() => actions.restore(row)}>
          Restore
        </Button>
      ) : (
        <Button aria-label={`Dismiss ${name}`} disabled={actions.busy} onClick={() => actions.dismiss(row)}>
          Dismiss
        </Button>
      )}
      {row.owned && row.blueprint_id !== null && !restoreMode && (
        <Button aria-label={`Hide blueprint for ${name}`} disabled={actions.busy} onClick={() => actions.hide(row)}>
          Hide blueprint
        </Button>
      )}
    </div>
  );
}

// ---- the ranked table -------------------------------------------------------------------------

const OBJECTIVE_COLUMN: Record<ProfitObjective, string> = {
  profit_per_hour: "Profit per hour",
  margin: "Margin",
  profit_per_m3: "Profit per m³",
  batch_profit: "Batch profit",
};

function SaleCell({ row }: { row: ProfitRow }) {
  const main = row.sale;
  const other = row.other_sale;
  const otherHour = perHour(row.other_profit, row.seconds);
  const otherParts = [`${SALE_PHRASE[other.basis]}: ${signedWords(other.net)}`, `profit ${signedWords(row.other_profit)}`];
  if (otherHour !== null) otherParts.push(perHourWords(otherHour));
  return (
    <>
      <span className="figure">{signedWords(main.net)}</span>
      {row.hub_id !== null && (
        <span className="muted profit__note">
          {SALE_PHRASE[main.basis]} at <PlaceName id={row.hub_id} word="hub" />
        </span>
      )}
      <span className="muted profit__note">{otherParts.join(", ")}</span>
      {(main.basis === "listed" || other.basis === "listed") && (
        <span className="muted profit__note">The listed price assumes the order sells at this price; time to sell unknown.</span>
      )}
    </>
  );
}

function RankedTable({ rows, objective, me, actions }: { rows: ProfitRow[]; objective: ProfitObjective; me: Me; actions: Actions }) {
  const sorted = (name: string) => (OBJECTIVE_COLUMN[objective] === name ? ("descending" as const) : undefined);
  return (
    <div className="table-wrap profit__wrap" tabIndex={0} role="group" aria-label="Ranked products, scroll sideways for more columns">
      <table className="table profit-table" aria-label="Ranked products">
        <thead>
          <tr>
            <th scope="col">Product</th>
            <th scope="col" className="num">
              Invested
            </th>
            <th scope="col" className="num">
              Net sale
            </th>
            <th scope="col" className="num" aria-sort={sorted("Batch profit")}>
              Batch profit
            </th>
            <th scope="col" className="num" aria-sort={sorted("Profit per hour")}>
              Profit per hour
            </th>
            <th scope="col" className="num" aria-sort={sorted("Margin")}>
              Margin
            </th>
            <th scope="col" className="num" aria-sort={sorted("Profit per m³")}>
              Profit per m³
            </th>
            <th scope="col">Data</th>
            <th scope="col">
              <span className="sr-only">Actions</span>
            </th>
          </tr>
        </thead>
        <tbody>
          {rows.map((row) => (
            <RankedRow key={row.product_id} row={row} me={me} actions={actions} />
          ))}
        </tbody>
      </table>
    </div>
  );
}

function RankedRow({ row, me, actions }: { row: ProfitRow; me: Me; actions: Actions }) {
  return (
    <tr>
      <td data-label="Product">
        <strong className="profit__name">
          <ItemName id={row.product_id} />
        </strong>{" "}
        {!row.owned && <StatusChip>Not owned</StatusChip>}
        <BlueprintLines row={row} me={me} />
      </td>
      <td className="num" data-label="Invested">
        <span className="figure">{figureWords(row.invested)}</span>
      </td>
      <td className="num" data-label="Net sale">
        <SaleCell row={row} />
      </td>
      <td className="num" data-label="Batch profit">
        <span className="figure">{signedWords(row.profit)}</span>
      </td>
      <td className="num" data-label="Profit per hour">
        <span className="figure">{metricWords(row.figures.profit_per_hour, "hour")}</span>
      </td>
      <td className="num" data-label="Margin">
        <span className="figure">{metricWords(row.figures.margin_bp, "margin")}</span>
      </td>
      <td className="num" data-label="Profit per m³">
        <span className="figure">{metricWords(row.figures.profit_per_m3, "m3")}</span>
      </td>
      <td data-label="Data">
        <Quality row={row} />
      </td>
      <td data-label="Actions">
        <RowActions row={row} actions={actions} />
      </td>
    </tr>
  );
}

// ---- the groups that are not ranked ----------------------------------------------------------

const GROUPS: { group: Exclude<ProfitGroup, "ranked">; title: string; help: string }[] = [
  { group: "cannot_tell", title: "Can't tell yet", help: "A part of the cost or the sale is unknown, so there is no honest profit. Each unknown part is named. Nothing here is ranked." },
  { group: "stale", title: "Stale", help: "A price is older than the freshness limit. The row is greyed with its age and is not ranked until a new price arrives." },
  { group: "partial", title: "Partial", help: "The market cannot take the whole batch, so the figure would be a guess. The units it can take are shown." },
  { group: "waiting", title: "Waiting for first prices", help: "A hub or item was just added and its prices have not been collected yet. This is not a loss." },
  { group: "loses", title: "Loses ISK", help: "Every figure is known and the batch loses ISK." },
  { group: "filtered", title: "Filtered out", help: "Your minimum margin or cap on ISK invested moved the row out of the ranking. The reason is named." },
  { group: "not_evaluated", title: "Not evaluated", help: "Over a limit: the finder evaluates at most 100 products and 600 markets. Hide blueprints you never build to free room." },
];

/** What is unknown or partial in a row, part by part, so the pilot sees which part to fix. */
function partProblems(row: ProfitRow): string[] {
  const out: string[] = [];
  const part = (label: string, f: ProfitRow["materials"]) => {
    if (f.state === "complete") return;
    const why = f.reasons.length > 0 ? ` (${reasonList(f.reasons)})` : "";
    out.push(f.state === "partial" ? `${label}: only partly priced${why}` : `${label}: unknown${why}`);
  };
  part("Materials", row.materials);
  part("Install cost", row.install);
  part("Sale", row.sale.gross);
  if (row.sale.fees.state !== "complete") part("Fees", row.sale.fees);
  return out;
}

function GroupBody({ row, list, now }: { row: ProfitRow; list: ProfitList; now: number }) {
  switch (row.group) {
    case "cannot_tell": {
      const problems = partProblems(row);
      return (
        <>
          <p>Can't tell the profit of this batch yet.</p>
          {problems.length > 0 && (
            <ul className="module-facts">
              {problems.map((p) => (
                <li key={p}>{p}</li>
              ))}
            </ul>
          )}
          {row.reasons.length > 0 && <p className="muted profit__note">{`Why: ${reasonList(row.reasons)}.`}</p>}
          {row.before_fees.state === "complete" && row.before_fees.amount !== null && (
            <p>{`Profit before fees ${isk(row.before_fees.amount)} (fees unknown, so this is not ranked and not called profitable).`}</p>
          )}
        </>
      );
    }
    case "stale": {
      const age = observedAge(row, now);
      return (
        <p>{age === null ? "Stale: prices are past the freshness limit." : `Stale: prices seen ${age} ago, past the freshness limit.`}</p>
      );
    }
    case "partial":
      return (
        <>
          <p>{`The market takes ${quantity(row.absorbed)} of ${quantity(row.units)} units.`}</p>
          <p className="muted profit__note">{signedWords(row.profit)}</p>
        </>
      );
    case "waiting":
      return <p>Waiting for first prices: a hub or item was added and its prices have not been collected yet.</p>;
    case "loses":
      return (
        <p>
          Loses <span className="figure">{signedWords(row.profit)}</span> on this batch, <span className="figure">{metricWords(row.figures.profit_per_hour, "hour")}</span>.
        </p>
      );
    case "filtered":
      return (
        <>
          <p>{`Filtered out: ${reasonList(row.reasons)}.`}</p>
          <p className="muted profit__note">{`Batch profit ${signedWords(row.profit)}, margin ${metricWords(row.figures.margin_bp, "margin")}.`}</p>
        </>
      );
    case "not_evaluated":
      return (
        <p>
          {row.limit === "markets"
            ? `Not evaluated: over the market limit of ${quantity(String(list.markets_limit))} markets.`
            : `Not evaluated: over the limit of ${quantity(String(list.products_limit))} products.`}
        </p>
      );
    default:
      return null;
  }
}

function UnrankedGroups({ list, me, actions, now }: { list: ProfitList; me: Me; actions: Actions; now: number }) {
  return (
    <>
      {GROUPS.map(({ group, title, help }) => {
        const rows = list.unranked.filter((r) => r.group === group);
        if (rows.length === 0) return null;
        return (
          <section key={group} className="profit__group" aria-labelledby={`profit-group-${group}`}>
            <h3 id={`profit-group-${group}`}>
              {title} <InfoTip label={title.toLowerCase()}>{help}</InfoTip>
            </h3>
            <ul className="module-list profit__list" aria-label={title}>
              {rows.map((row) => (
                <UnrankedItem key={row.product_id} row={row} list={list} me={me} actions={actions} now={now} />
              ))}
            </ul>
          </section>
        );
      })}
    </>
  );
}

function UnrankedItem({ row, list, me, actions, now }: { row: ProfitRow; list: ProfitList; me: Me; actions: Actions; now: number }) {
  const name = itemText(useNames(), row.product_id);
  return (
    <li className={`module-row module-row--stack profit__item${row.group === "stale" ? " is-stale" : ""}`} aria-label={name}>
      <h4 className="module-row__title">
        <ItemName id={row.product_id} /> {!row.owned && <StatusChip>Not owned</StatusChip>}
      </h4>
      <BlueprintLines row={row} me={me} />
      <GroupBody row={row} list={list} now={now} />
      <RowActions row={row} actions={actions} />
    </li>
  );
}

// ---- dismissed rows ---------------------------------------------------------------------------

function DismissedItem({ row, me, actions }: { row: ProfitRow; me: Me; actions: Actions }) {
  const name = itemText(useNames(), row.product_id);
  return (
    <li className="module-row module-row--stack profit__item" aria-label={name}>
      <h4 className="module-row__title">
        <ItemName id={row.product_id} />
      </h4>
      <p className="muted profit__note">{blueprintWords(row, me)}</p>
      <RowActions row={row} actions={actions} restoreMode />
    </li>
  );
}

function Dismissed({ rows, me, actions }: { rows: ProfitRow[]; me: Me; actions: Actions }) {
  if (rows.length === 0) return null;
  return (
    <details className="profit__dismissed">
      <summary>{`Dismissed (${rows.length})`}</summary>
      <p className="muted">A dismissed row stays away until its evidence changes: it comes back on its own when the blueprint changes or the profit rises by half. Restore brings one back now.</p>
      <ul className="module-list profit__list" aria-label="Dismissed products">
        {rows.map((row) => (
          <DismissedItem key={row.product_id} row={row} me={me} actions={actions} />
        ))}
      </ul>
    </details>
  );
}

// ---- watchlist and hidden blueprints ---------------------------------------------------------

const ID = /^[1-9]\d{0,9}$/;

function parseAssumed(text: string, max: number): number | null {
  return /^\d{1,2}$/.test(text.trim()) && Number(text.trim()) <= max ? Number(text.trim()) : null;
}

function changeWords(c: Exclude<ProfitChange<unknown>, { kind: "ok" }>, what: "watch" | "hide" | "dismiss" | "other"): string {
  switch (c.kind) {
    case "limit":
      return what === "watch"
        ? "You can watch at most 50 items. Stop watching one first."
        : what === "hide"
          ? "You can hide at most 500 blueprints. Show one again first."
          : "You can dismiss at most 500 rows. Restore one first.";
    case "invalid":
      return c.message;
    case "conflict":
      return "This changed here or in another window. The list is reloaded; check it and try again.";
    case "not-found":
      return "That row is no longer in the list. The list is reloaded.";
    default:
      return "Could not make that change. Nothing was changed.";
  }
}

function WatchItemRow({
  item,
  busy,
  onSave,
  onRemove,
}: {
  item: ProfitWatchItem;
  busy: boolean;
  onSave: (item: ProfitWatchItem, me: number, te: number) => Promise<string | null>;
  onRemove: (item: ProfitWatchItem) => void;
}) {
  const name = itemText(useNames(), item.product_id);
  const [editing, setEditing] = useState(false);
  const [meText, setMeText] = useState(String(item.assumed_me));
  const [teText, setTeText] = useState(String(item.assumed_te));
  const [problem, setProblem] = useState<string | null>(null);
  const save = async (e: FormEvent) => {
    e.preventDefault();
    const m = parseAssumed(meText, 10);
    const t = parseAssumed(teText, 20);
    if (m === null) return setProblem("Assumed ME is a whole number from 0 to 10.");
    if (t === null) return setProblem("Assumed TE is a whole number from 0 to 20.");
    setProblem(null);
    const failed = await onSave(item, m, t);
    if (failed) setProblem(failed);
    else setEditing(false);
  };
  return (
    <li className="module-row module-row--stack profit__item" aria-label={name}>
      <h4 className="module-row__title">
        <ItemName id={item.product_id} /> <StatusChip>Not owned</StatusChip>
      </h4>
      {editing ? (
        <form className="stock-form" onSubmit={(e) => void save(e)} noValidate>
          <label>
            Assumed ME
            <input inputMode="numeric" value={meText} onChange={(e) => setMeText(e.target.value)} aria-invalid={problem?.includes("ME") || undefined} />
          </label>
          <label>
            Assumed TE
            <input inputMode="numeric" value={teText} onChange={(e) => setTeText(e.target.value)} aria-invalid={problem?.includes("TE") || undefined} />
          </label>
          <Button type="submit" variant="primary" aria-label={`Save assumptions for ${name}`} disabled={busy}>
            Save
          </Button>
          <Button onClick={() => setEditing(false)}>Cancel</Button>
          {problem && <p className="field-error">{problem}</p>}
        </form>
      ) : (
        <>
          <p className="muted profit__note">{`Assumed ME ${item.assumed_me}, TE ${item.assumed_te}`}</p>
          <div className="profit__actions">
            <Button aria-label={`Change assumptions for ${name}`} onClick={() => setEditing(true)}>
              Change assumptions
            </Button>
            <Button aria-label={`Stop watching ${name}`} disabled={busy} onClick={() => onRemove(item)}>
              Stop watching
            </Button>
          </div>
        </>
      )}
    </li>
  );
}

function Watchlist({
  settings,
  busy,
  onAdd,
  onSave,
  onRemove,
}: {
  settings: ProfitSettingsResult | undefined;
  busy: boolean;
  onAdd: (product: number, me: number, te: number) => Promise<string | null>;
  onSave: (item: ProfitWatchItem, me: number, te: number) => Promise<string | null>;
  onRemove: (item: ProfitWatchItem) => void;
}) {
  const [text, setText] = useState("");
  const [pick, setPick] = useState<Picked | null>(null);
  const [meText, setMeText] = useState("0");
  const [teText, setTeText] = useState("0");
  const [problem, setProblem] = useState<string | null>(null);
  const items = settings?.kind === "ok" ? settings.settings.watchlist : [];

  const submit = async (e: FormEvent) => {
    e.preventDefault();
    const typed = text.trim();
    const idText = pick?.id ?? (ID.test(typed) ? typed : null);
    const m = parseAssumed(meText, 10);
    const t = parseAssumed(teText, 20);
    if (idText === null) return setProblem("Choose an item from the list, or type its type id.");
    if (m === null) return setProblem("Assumed ME is a whole number from 0 to 10.");
    if (t === null) return setProblem("Assumed TE is a whole number from 0 to 20.");
    setProblem(null);
    const failed = await onAdd(Number(idText), m, t);
    if (failed) setProblem(failed);
    else {
      setText("");
      setPick(null);
    }
  };

  return (
    <section className="profit__panel" aria-labelledby="profit-watch-h">
      <h2 id="profit-watch-h">
        Watchlist{" "}
        <InfoTip label="the watchlist">
          Watch an item you do not have a blueprint for, to see whether one would pay. It is priced with the ME and TE you assume, labelled "not owned", and the cost of getting a blueprint is not included. It never offers Build this.
        </InfoTip>
      </h2>
      {settings === undefined && (
        <p className="muted" role="status">
          Loading the watchlist…
        </p>
      )}
      {settings !== undefined && settings.kind !== "ok" && (
        <Notice role="alert" tone="caution">
          The watchlist could not be read right now. Nothing was changed.
        </Notice>
      )}
      {settings?.kind === "ok" &&
        (items.length === 0 ? (
          <p className="muted">No watched items yet.</p>
        ) : (
          <ul className="module-list profit__list" aria-label="Watched items">
            {items.map((item) => (
              <WatchItemRow key={item.product_id} item={item} busy={busy} onSave={onSave} onRemove={onRemove} />
            ))}
          </ul>
        ))}
      <form className="stock-form" onSubmit={(e) => void submit(e)} noValidate>
        <NameSearch
          label="Item to watch"
          kind="type"
          text={text}
          picked={pick}
          onChange={(t, p) => {
            setText(t);
            setPick(p);
          }}
          invalid={problem?.startsWith("Choose an item")}
          idWord="item id"
          noMatch="No item by that name. You can type its type id."
        />
        <label>
          Assumed ME
          <input inputMode="numeric" value={meText} onChange={(e) => setMeText(e.target.value)} aria-invalid={problem?.includes("ME") || undefined} />
        </label>
        <label>
          Assumed TE
          <input inputMode="numeric" value={teText} onChange={(e) => setTeText(e.target.value)} aria-invalid={problem?.includes("TE") || undefined} />
        </label>
        <Button type="submit" variant="primary" disabled={busy}>
          Watch item
        </Button>
        {problem && <p className="field-error">{problem}</p>}
      </form>
    </section>
  );
}

function HiddenBlueprints({ settings, busy, onShow }: { settings: ProfitSettingsResult | undefined; busy: boolean; onShow: (blueprint: number) => void }) {
  const names = useNames();
  const hidden = settings?.kind === "ok" ? settings.settings.hidden : [];
  return (
    <section className="profit__panel" aria-labelledby="profit-hidden-h">
      <h2 id="profit-hidden-h">
        Hidden blueprints{" "}
        <InfoTip label="hidden blueprints">A hidden blueprint is left out of the list and frees room under the limits. Show it again at any time.</InfoTip>
      </h2>
      {settings === undefined && (
        <p className="muted" role="status">
          Loading hidden blueprints…
        </p>
      )}
      {settings?.kind === "ok" &&
        (hidden.length === 0 ? (
          <p className="muted">No hidden blueprints.</p>
        ) : (
          <ul className="module-list profit__list" aria-label="Hidden blueprints list">
            {hidden.map((id) => {
              const name = names.type(id) ?? `Blueprint ${id}`;
              return (
                <li key={id} className="module-row" aria-label={name}>
                  <span>
                    {name} {names.type(id) !== null && <IdNote id={id} />}
                  </span>
                  <Button aria-label={`Show again: ${name}`} disabled={busy} onClick={() => onShow(id)}>
                    Show again
                  </Button>
                </li>
              );
            })}
          </ul>
        ))}
    </section>
  );
}

// ---- the page ---------------------------------------------------------------------------------

/** Every id the page is about to show, for one read of their names. */
function idsOf(list: ProfitList | undefined, settings: ProfitSettingsResult | undefined, extra: { types: number[]; stations: string[] }) {
  const types = new Set<number>(extra.types);
  const stations = new Set<string>(extra.stations);
  for (const r of [...(list?.ranked ?? []), ...(list?.unranked ?? []), ...(list?.dismissed ?? [])]) {
    types.add(r.product_id);
    if (r.hub_id) stations.add(r.hub_id);
  }
  if (settings?.kind === "ok") {
    const s = settings.settings;
    for (const w of s.watchlist) types.add(w.product_id);
    for (const h of s.hidden) types.add(h);
    for (const h of s.hubs) stations.add(h);
    if (s.valuation_hub) stations.add(s.valuation_hub);
    if (s.build) stations.add(s.build.location_id);
  }
  return { types: [...types].sort((a, b) => a - b), stations: [...stations].sort() };
}

function ProfitInner({ me, onExpired, headingRef, now = Date.now }: PageProps) {
  const queryClient = useQueryClient();
  const ws = me.workspace.id;
  const [view, setView] = useState<{ objective?: ProfitObjective; basis?: ProfitBasis }>({});
  const [busy, setBusy] = useState(false);
  const [problem, setProblem] = useState<string | null>(null);
  const [done, setDone] = useState<string | null>(null);
  const [detail, setDetail] = useState<number | null>(null);
  const [settingsOpen, setSettingsOpen] = useState(false);
  const [detailIds, setDetailIds] = useState<{ types: number[]; stations: string[] }>({ types: [], stations: [] });

  const listKey = ["profit", "list", ws, view.objective ?? "", view.basis ?? ""];
  const list = useQuery<ProfitListResult>({ queryKey: listKey, queryFn: () => fetchProfitList(view), placeholderData: keepPreviousData });
  const settingsQuery = useQuery<ProfitSettingsResult>({ queryKey: ["profit", "settings", ws], queryFn: fetchProfitSettings });

  const data = list.data?.kind === "ok" ? list.data.list : undefined;
  const wanted = idsOf(data, settingsQuery.data, detailIds);
  const namesEnabled = list.isFetched && settingsQuery.isFetched && (wanted.types.length > 0 || wanted.stations.length > 0);
  const namesQuery = useQuery<NamesResult>({
    queryKey: ["profit", "names", ws, wanted.types.join(","), wanted.stations.join(",")],
    queryFn: () => fetchNames(wanted),
    enabled: namesEnabled,
    staleTime: 5 * 60_000,
    placeholderData: keepPreviousData,
  });
  const book = useMemo(() => bookOf(namesQuery.data?.kind === "ok" ? namesQuery.data.names : null), [namesQuery.data]);
  // Names are decoration: a failed read leaves the ids, with no message. But the first read is awaited,
  // so the rows do not flash ids and then change under the pilot's pointer.
  const namesWaiting = namesEnabled && namesQuery.isPending;

  useEffect(() => {
    if (settingsQuery.data?.kind === "signed-out") onExpired();
  }, [settingsQuery.data, onExpired]);

  const reload = async () => {
    await Promise.all([
      queryClient.invalidateQueries({ queryKey: ["profit", "list", ws] }),
      queryClient.invalidateQueries({ queryKey: ["profit", "settings", ws] }),
    ]);
  };

  /** Runs one write; says in words what a refusal means and reads the page again either way. */
  const run = async <T,>(call: () => Promise<ProfitChange<T>>, what: "watch" | "hide" | "dismiss" | "other"): Promise<{ ok: boolean; words: string | null }> => {
    setBusy(true);
    setProblem(null);
    setDone(null);
    const out = await call();
    setBusy(false);
    if (out.kind === "expired") {
      onExpired();
      return { ok: false, words: null };
    }
    if (out.kind === "ok") {
      await reload();
      return { ok: true, words: null };
    }
    const words = changeWords(out, what);
    await reload();
    return { ok: false, words };
  };

  const page = async (call: () => Promise<ProfitChange<unknown>>, what: "hide" | "dismiss" | "other") => {
    const r = await run(call, what);
    if (r.words) setProblem(r.words);
    return r.ok;
  };

  const actions: Actions = {
    busy,
    details: (row) => setDetail(row.product_id),
    dismiss: (row) => void page(() => dismissRow(row.product_id, me.csrf_token), "dismiss"),
    restore: (row) => void page(() => restoreRow(row.product_id, me.csrf_token), "other"),
    hide: (row) => row.blueprint_id !== null && void page(() => hideBlueprint(row.blueprint_id as number, me.csrf_token), "hide"),
  };

  const watch = async (call: () => Promise<ProfitChange<unknown>>) => (await run(call, "watch")).words;

  const clock = now();
  const detailRow = detail === null ? null : [...(data?.ranked ?? []), ...(data?.unranked ?? []), ...(data?.dismissed ?? [])].find((r) => r.product_id === detail);

  const lastGood = useRef<ProfitList | null>(null);
  if (data) lastGood.current = data;

  const render = (l: ProfitList, refreshFailed: boolean) => (
    <section className="page module-page profit">
      <h1 ref={headingRef} tabIndex={-1}>
        Profit finder
      </h1>
      <p className="muted">
        Which of your blueprints, and which items you watch, pay best for the time and ISK they use. The finder only proposes: it places no order, starts no job and moves no item. You confirm every step in the game.
      </p>
      {l.formula === "not_yet_checked" && (
        <Notice role="status" tone="caution">
          Formulas not yet checked in game: install cost, job time and fees come from formulas the owner has not compared with the in-game dialog yet, so every figure can be slightly off. Material need uses the blueprint's ME only, so profit is more likely under-stated than over-stated.
        </Notice>
      )}
      {refreshFailed && (
        <Notice role="alert" tone="caution">
          The latest read failed, so this list may be out of date. Nothing was changed.{" "}
          <Button onClick={() => void list.refetch()}>Try again</Button>
        </Notice>
      )}
      {problem && (
        <Notice role="alert" tone="problem">
          {problem}
        </Notice>
      )}
      {done && (
        <Notice role="status" tone="good">
          {done}
        </Notice>
      )}

      <div className="profit__controls stock-form">
        <label>
          Rank by
          <select value={l.objective} onChange={(e) => setView((v) => ({ ...v, objective: e.target.value as ProfitObjective }))}>
            {PROFIT_OBJECTIVES.map((o) => (
              <option key={o} value={o}>
                {OBJECTIVE_WORDS[o]}
              </option>
            ))}
          </select>
        </label>
        <label>
          Sale price
          <select value={l.basis} onChange={(e) => setView((v) => ({ ...v, basis: e.target.value as ProfitBasis }))}>
            {PROFIT_BASES.map((b) => (
              <option key={b} value={b}>
                {BASIS_WORDS[b]}
              </option>
            ))}
          </select>
        </label>
        <Button onClick={() => setSettingsOpen(true)}>Settings</Button>
        <InfoTip label="this view">
          Rank by and Sale price change this view only and save nothing. Settings holds the saved choices: hubs, batch size, facility profile and limits.
        </InfoTip>
      </div>
      <p className="muted">{`${quantity(String(l.markets))} of ${quantity(String(l.markets_limit))} markets in use, up to ${quantity(String(l.products_limit))} products.`}</p>
      <p className="muted">
        Each row is worked out on its own, as if you built it now. Stock and market depth are not shared between rows, so the profits do not add up to a plan.
      </p>

      {namesWaiting ? (
        <p className="muted" role="status">
          Loading names…
        </p>
      ) : (
        <>
          {!l.configured ? (
            <Notice role="status" tone="neutral">
              Choose a trade hub in the settings to see what pays best. Nothing is evaluated before one is chosen.{" "}
              <Button onClick={() => setSettingsOpen(true)}>Open settings</Button>
            </Notice>
          ) : l.ranked.length === 0 && l.unranked.length === 0 && l.dismissed.length === 0 ? (
            <Notice role="status" tone="neutral">
              No blueprints have been read yet. Connect a character with the blueprints permission, or watch an item below.
            </Notice>
          ) : (
            <>
              <h2>
                Ranked{" "}
                <InfoTip label="ranked products">
                  Only rows whose every price is known and fresh, and that earn ISK, are ranked. The server orders them; this page never re-ranks.
                </InfoTip>
              </h2>
              {l.ranked.length === 0 ? (
                <p className="muted">Nothing is ranked yet. The groups below say why.</p>
              ) : (
                <RankedTable rows={l.ranked} objective={l.objective} me={me} actions={actions} />
              )}
              {l.unranked.length > 0 && <h2>Not ranked</h2>}
              <UnrankedGroups list={l} me={me} actions={actions} now={clock} />
              <Dismissed rows={l.dismissed} me={me} actions={actions} />
            </>
          )}
          <Watchlist
            settings={settingsQuery.data}
            busy={busy}
            onAdd={(p, m, t) => watch(() => watchItem(p, m, t, me.csrf_token))}
            onSave={(item, m, t) => watch(() => watchItem(item.product_id, m, t, me.csrf_token))}
            onRemove={(item) => void page(() => unwatchItem(item.product_id, me.csrf_token), "other")}
          />
          <HiddenBlueprints settings={settingsQuery.data} busy={busy} onShow={(id) => void page(() => unhideBlueprint(id, me.csrf_token), "other")} />
        </>
      )}

      {detail !== null && (
        <ProfitDetailDialog
          me={me}
          product={detail}
          summary={detailRow ?? null}
          now={clock}
          namesBusy={namesQuery.isFetching}
          onIds={setDetailIds}
          onClose={() => {
            setDetail(null);
            setDetailIds({ types: [], stations: [] });
          }}
          onExpired={onExpired}
          onDismiss={async (row) => {
            if (await page(() => dismissRow(row.product_id, me.csrf_token), "dismiss")) setDetail(null);
          }}
          onHide={async (row) => {
            if (row.blueprint_id !== null && (await page(() => hideBlueprint(row.blueprint_id as number, me.csrf_token), "hide"))) setDetail(null);
          }}
        />
      )}
      {settingsOpen && (
        <ProfitSettingsDialog
          me={me}
          settings={settingsQuery}
          onClose={() => setSettingsOpen(false)}
          onExpired={onExpired}
          onSaved={async () => {
            setSettingsOpen(false);
            setView({});
            setDone("Settings saved.");
            await reload();
          }}
          onReload={reload}
        />
      )}
    </section>
  );

  return (
    <NamesContext.Provider value={book}>
      {list.data?.kind === "unavailable" && lastGood.current ? (
        render(lastGood.current, true)
      ) : (
        <ResultGate query={list} title="Profit finder" headingRef={headingRef} moduleName="Profit finder" onExpired={onExpired}>
          {(ok) => render(ok.list, false)}
        </ResultGate>
      )}
    </NamesContext.Provider>
  );
}
