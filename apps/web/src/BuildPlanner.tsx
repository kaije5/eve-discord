import { keepPreviousData, useQuery, useQueryClient } from "@tanstack/react-query";
import { useEffect, useMemo, useState, type FormEvent, type Ref } from "react";
import { Button, Dialog, InfoTip, NameSearch, Notice, ResultGate, StatusChip, type Picked } from "./components";
import { EnsureQueryClient } from "./queryClient";
import { bookOf, IdNote, ItemName, itemText, NamesContext, PlaceName, placeText, useNames } from "./names";
import { formatIsk, formatVolume, jobTime, parseMs, quantity, span } from "./format";
import {
  acceptBuy,
  cancelTree,
  clearPick,
  createTree,
  fetchNames,
  fetchOpenTrips,
  fetchTree,
  fetchTreeList,
  flipNode,
  previewTree,
  setPick,
  type BuildNode,
  type BuildTree,
  type FigureReason,
  type Me,
  type OpenTrip,
  type OpenTripsResult,
  type PlannerFigure,
  type PlannerOffer,
  type PlannerPick,
  type PlannerVerdict,
  type TreeChange,
  type NamesResult,
  type TreeListResult,
  type TreeResult,
  type TreeSpecBody,
  type TreeSummary,
} from "./api";

const MAX_QUANTITY = 2_147_483_647;
const MAX_TYPE_ID = 4_294_967_295;

/** A product and units handed over by the profit finder's "Build this"; the form is filled in, nothing is created. */
export interface BuildPrefill {
  product: number;
  units: number;
}

/** Reads `?product=…&units=…` strictly: both must be whole numbers in range, else nothing is prefilled. */
export function parseBuildPrefill(search: string): BuildPrefill | null {
  const q = new URLSearchParams(search);
  const product = q.get("product");
  const units = q.get("units");
  if (product === null || units === null || !/^[1-9]\d{0,9}$/.test(product) || !/^[1-9]\d{0,9}$/.test(units)) return null;
  const p = Number(product);
  const u = Number(units);
  return p <= MAX_TYPE_ID && u <= MAX_QUANTITY ? { product: p, units: u } : null;
}

interface PageProps {
  me: Me;
  onExpired: () => void;
  headingRef: Ref<HTMLHeadingElement>;
  now?: () => number;
  prefill?: BuildPrefill | null;
}

export function BuildPlannerPage(props: PageProps) {
  return (
    <EnsureQueryClient>
      <PlannerInner {...props} />
    </EnsureQueryClient>
  );
}

// ---- words ------------------------------------------------------------------------------------

/** Every id the page is about to show, for one read of their names. */
function idsOf(trees: TreeSummary[], shown: BuildTree[], extra: number[] = []): { types: number[]; stations: string[] } {
  const types = new Set<number>([...trees.map((t) => t.root_type_id), ...extra]);
  const stations = new Set<string>();
  for (const t of shown) {
    types.add(t.root_type_id);
    stations.add(t.location_id);
    for (const n of t.nodes) {
      types.add(n.type_id);
      for (const o of n.offers) stations.add(o.hub_id);
      for (const p of n.stock.picks) stations.add(p.location_id);
      if (n.verdict.hub_id) stations.add(n.verdict.hub_id);
      for (const b of n.verdict.blocks) if (b.hub_id) stations.add(b.hub_id);
    }
  }
  return { types: [...types].sort((a, b) => a - b), stations: [...stations].sort() };
}

const REASON_WORDS: Record<FigureReason, string> = {
  no_price: "no price collected yet",
  price_stale: "the price is stale",
  ladder_too_short: "the market offers fewer units than needed",
  no_hub: "no trade hub is set",
  too_large: "the number is too large to price",
  no_facility_profile: "no facility profile is chosen",
  no_cost_index: "no cost index for the system",
  no_recipe: "no recipe known",
  no_blueprint: "no blueprint you own",
};

const BLOCK_WHY = { unknown: "is unknown", partial: "is only partly priced", stale: "is stale", no_hub: "has no hub" } as const;

/** What a refusal means for the pilot, in the server's fixed vocabulary. `inDialog` words the conflict for a trip too. */
function refusalWords(c: Exclude<TreeChange, { kind: "ok" }>, inDialog: boolean): string {
  switch (c.kind) {
    case "rejected":
      return c.message;
    case "not-found":
      return "This tree no longer exists. Reload the list.";
    case "refused":
      switch (c.code) {
        case "conflict":
          return inDialog
            ? "The trip or the tree changed here or in Discord. Both are reloaded; check them and confirm again."
            : "This tree changed here or in Discord. It is reloaded; check it and try again.";
        case "plan_started":
          return "A plan for this part is already running in Industry. Finish or cancel it there first.";
        case "suggestions_off":
          return "Suggestions are switched off for this workspace.";
        case "dispatch_paused":
          return "Dispatch is switched off, so no line can be added to a trip.";
        case "tree_cycle":
          return "These parts need each other, so there is no order to build them in.";
        case "too_large":
          return "A number in this tree is too large to work with. Use fewer units.";
        case "invalid_tree":
          return "This product cannot be planned as a tree.";
        case "tree_limit":
          return c.limit === "depth"
            ? "This build is more than 8 levels deep. Build fewer parts or plan it in two trees."
            : c.limit === "build_nodes"
              ? "This tree would build more than 30 parts. Build fewer parts yourself and buy the rest."
              : c.limit === "nodes"
                ? "This tree has more than 150 different parts. Plan a smaller product."
                : "A part has more than 50 direct inputs, which is more than a goal can hold.";
      }
      return "The planner refused this change. Nothing was changed.";
    default:
      return "Could not change the tree. Nothing was changed.";
  }
}

const sourceLabel = (source: string, me: Me) => {
  if (source === "manual") return "Manual stock";
  const c = me.characters.find((x) => `character:${x.id}` === source);
  return c ? `${c.name}'s stock` : "A character's stock";
};

/** Age in words from the server's age when it gave one, else from the observation time. */
function seenWords(o: PlannerOffer, now: number): string | null {
  if (o.age_seconds !== null) return span(o.age_seconds * 1000);
  const at = parseMs(o.observed_at_unix_ms);
  return at === null ? null : span(Math.max(0, now - at));
}

// ---- figures ----------------------------------------------------------------------------------

function Reasons({ reasons }: { reasons: FigureReason[] }) {
  if (reasons.length === 0) return null;
  return <span className="muted"> ({reasons.map((r) => REASON_WORDS[r]).join("; ")})</span>;
}

/** An amount, a lower bound or "Unknown": an unknown amount is never drawn as a number. */
function FigureText({ figure, none }: { figure: PlannerFigure; none?: string }) {
  if (figure.state === "complete" && figure.total !== null) {
    return <span className="figure">{formatIsk(figure.total)} ISK</span>;
  }
  if (figure.state === "partial" && figure.priced !== null) {
    return (
      <>
        <span className="figure">At least {formatIsk(figure.priced)} ISK</span>
        <span className="muted">
          {" "}
          for the priced part; {quantity(figure.unpriced)} units have no price
        </span>
        <Reasons reasons={figure.reasons} />
      </>
    );
  }
  return (
    <>
      <span className="figure">{none ?? "Unknown"}</span>
      <Reasons reasons={figure.reasons} />
    </>
  );
}

/** The same words as FigureText, as one plain string for a sentence. */
function figureString(f: PlannerFigure): string {
  if (f.state === "complete" && f.total !== null) return `${formatIsk(f.total)} ISK`;
  const why = f.reasons.length > 0 ? ` (${f.reasons.map((r) => REASON_WORDS[r]).join("; ")})` : "";
  if (f.state === "partial" && f.priced !== null) return `at least ${formatIsk(f.priced)} ISK for the priced part, ${quantity(f.unpriced)} units have no price${why}`;
  return `unknown${why}`;
}

function BuildPanel({ node, verdict }: { node: BuildNode; verdict: PlannerVerdict }) {
  const names = useNames();
  const stale = node.build.state === "complete" && !node.build.fresh;
  return (
    <section aria-label={`Build cost of ${itemText(names, node.type_id)}`} className={`compare__side${stale ? " is-stale" : ""}`}>
      <h4 className="compare__title">Build</h4>
      <p className="compare__figure">
        <FigureText figure={node.build} />
      </p>
      {node.build.state !== "unknown" && node.seconds !== null && <p className="muted">Job time {jobTime(node.seconds)}</p>}
      {stale && <p className="muted">Stale: built from prices past the freshness limit.</p>}
      {verdict.mark === "build" && <StatusChip tone="good">Cheaper to build</StatusChip>}
      <p className="muted">Formula not yet checked in game</p>
    </section>
  );
}

function OfferRow({
  node,
  offer,
  verdict,
  now,
  onAdd,
}: {
  node: BuildNode;
  offer: PlannerOffer;
  verdict: PlannerVerdict;
  now: number;
  onAdd: (() => void) | null;
}) {
  const names = useNames();
  const stale = offer.freshness === "stale";
  const seen = seenWords(offer, now);
  const cheaper = verdict.mark === "buy" && verdict.hub_id === offer.hub_id;
  return (
    <tr className={stale ? "is-stale" : undefined}>
      <td data-label="Hub">
        <PlaceName id={offer.hub_id} word="Hub" />
      </td>
      <td className="num" data-label="Cost">
        <FigureText figure={offer.buy} none={offer.freshness === "unavailable" ? "No price data" : "Unknown"} />
        <br />
        <span className="muted">{offer.hauling_counted ? "Hauling counted" : "Hauling not counted"}</span>
      </td>
      <td className="num figure nowrap" data-label="Units offered">{quantity(offer.units_offered)}</td>
      <td data-label="Price age">
        {offer.freshness === "unavailable" ? (
          <span className="muted">Not seen yet</span>
        ) : stale ? (
          <span>Stale: seen {seen ?? "a while"} ago, past the freshness limit</span>
        ) : (
          <span className="muted">Seen {seen ?? "just now"}{seen ? " ago" : ""}</span>
        )}
        {cheaper && (
          <>
            {" "}
            <StatusChip tone="good">Cheaper to buy</StatusChip>
          </>
        )}
      </td>
      <td className="nowrap">
        {onAdd && (
          <Button aria-label={`Add to trip: ${itemText(names, node.type_id)} at ${placeText(names, offer.hub_id, "hub")}`} onClick={onAdd}>
            Add to trip
          </Button>
        )}
      </td>
    </tr>
  );
}

function BuyPanel({ node, now, onAdd }: { node: BuildNode; now: number; onAdd: ((hub: string) => void) | null }) {
  const names = useNames();
  const canAdd = (o: PlannerOffer) => onAdd !== null && o.freshness !== "unavailable" && o.buy.state !== "unknown";
  return (
    <section aria-label={`Buy cost of ${itemText(names, node.type_id)}`} className="compare__side">
      <h4 className="compare__title">Buy</h4>
      {node.offers.length === 0 ? (
        <p>
          <span className="figure">No price data</span> <span className="muted">(no trade hub is set)</span>
        </p>
      ) : (
        <div className="table-wrap" tabIndex={0} role="group" aria-label={`Hubs for ${itemText(names, node.type_id)}`}>
          <table className="table">
            <thead>
              <tr>
                <th scope="col">Hub</th>
                <th scope="col" className="num">
                  Cost for {quantity(node.quantity)} units
                </th>
                <th scope="col" className="num">
                  Units offered
                </th>
                <th scope="col">Price age</th>
                <th scope="col">
                  <span className="sr-only">Action</span>
                </th>
              </tr>
            </thead>
            <tbody>
              {node.offers.map((o) => (
                <OfferRow key={o.hub_id} node={node} offer={o} verdict={node.verdict} now={now} onAdd={canAdd(o) ? () => onAdd?.(o.hub_id) : null} />
              ))}
            </tbody>
          </table>
        </div>
      )}
    </section>
  );
}

function NotRanked({ verdict }: { verdict: PlannerVerdict }) {
  const names = useNames();
  if (verdict.mark !== null) return null;
  const parts = verdict.blocks.map((b) => {
    const side = b.side === "build" ? "Build cost" : b.hub_id ? `Buy at ${placeText(names, b.hub_id, "hub")}` : "Buy cost";
    return `${side} ${BLOCK_WHY[b.why]}`;
  });
  return <p className="muted">Not ranked: {parts.length > 0 ? `${parts.join("; ")}.` : "nothing to compare it with."}</p>;
}

// ---- one part ---------------------------------------------------------------------------------

interface NodeActions {
  busy: boolean;
  flip: (node: BuildNode, mode: "build" | "buy") => void;
  pick: (node: BuildNode, pick: PlannerPick) => void;
  unpick: (node: BuildNode) => void;
  add: (node: BuildNode, hub: string) => void;
}

function PickRow({ node, pick, me, actions, canChoose }: { node: BuildNode; pick: PlannerPick; me: Me; actions: NodeActions | null; canChoose: boolean }) {
  const names = useNames();
  return (
    <li>
      <span>
        {sourceLabel(pick.source, me)} at <PlaceName id={pick.location_id} word="location" />:{" "}
        <span className="figure">{quantity(pick.free)}</span> free, <span className="figure">{quantity(pick.units)}</span> used
      </span>{" "}
      {pick.counts ? <StatusChip tone="good">Counts as needed now</StatusChip> : <StatusChip tone="caution">Advice only: move it yourself</StatusChip>}
      {pick.override && (
        <>
          {" "}
          <StatusChip>Your pick</StatusChip>
        </>
      )}
      {actions && canChoose && !pick.override && (
        <>
          {" "}
          <Button
            disabled={actions.busy}
            aria-label={`Use this stock for ${itemText(names, node.type_id)} at ${placeText(names, pick.location_id, "location")}`}
            onClick={() => actions.pick(node, pick)}
          >
            Use this stock
          </Button>
        </>
      )}
    </li>
  );
}

function PartRow({ node, me, now, actions }: { node: BuildNode; me: Me; now: number; actions: NodeActions | null }) {
  const name = itemText(useNames(), node.type_id);
  const p = node.position;
  const buyable = node.mode === "buy" && actions !== null && p !== null && p.still_to_buy !== "0";
  const hasOverride = node.stock.picks.some((x) => x.override);
  return (
    <li className="part" aria-label={name} style={{ "--depth": node.depth } as React.CSSProperties}>
      <div className="part__head">
        <h3 className="part__title">
          <ItemName id={node.type_id} />
        </h3>
        <StatusChip tone={node.mode === "build" ? "good" : "neutral"}>{node.mode === "build" ? "Built" : "Bought"}</StatusChip>
        <span className="figure">{quantity(node.quantity)} needed</span>
        {node.mode === "build" && (
          <span className="muted">
            {quantity(node.runs)} runs, {quantity(node.surplus)} surplus
          </span>
        )}
      </div>
      {node.committed_not_on_trip && (
        <Notice role="status" tone="caution">
          You committed to buy this, but no trip carries it. Add it to a trip again to finish.
        </Notice>
      )}
      <div className="compare">
        <BuildPanel node={node} verdict={node.verdict} />
        <BuyPanel node={node} now={now} onAdd={buyable ? (hub) => actions?.add(node, hub) : null} />
      </div>
      <NotRanked verdict={node.verdict} />
      {p && (
        <p className="part__position">
          <span>Received {quantity(p.received)}</span>{" · "}
          <span>Needed now {quantity(p.needed_now)}</span>{" · "}
          <span>Expected locally {quantity(p.expected_locally)}</span>{" · "}
          <span>Still to buy {quantity(p.still_to_buy)}</span>{" · "}
          <span>To build {quantity(p.to_build)}</span>
        </p>
      )}
      {node.stock.picks.length > 0 && (
        <ul className="module-facts" aria-label={`Stock for ${name}`}>
          {node.stock.picks.map((k) => (
            <PickRow key={`${k.source}:${k.location_id}`} node={node} pick={k} me={me} actions={actions} canChoose={node.stock.picks.length > 1} />
          ))}
        </ul>
      )}
      {actions && hasOverride && (
        <p>
          <Button disabled={actions.busy} aria-label={`Use the automatic pick (${name})`} onClick={() => actions.unpick(node)}>
            Use the automatic pick
          </Button>
        </p>
      )}
      {actions && node.depth > 0 && (
        <p>
          {node.mode === "build" ? (
            <Button disabled={actions.busy} aria-label={`Buy this part instead (${name})`} onClick={() => actions.flip(node, "buy")}>
              Buy this part instead
            </Button>
          ) : node.buildable ? (
            <Button disabled={actions.busy} aria-label={`Build this part (${name})`} onClick={() => actions.flip(node, "build")}>
              Build this part
            </Button>
          ) : (
            <span className="muted">Cannot be built: {REASON_WORDS[node.reason ?? "no_recipe"]}</span>
          )}
        </p>
      )}
    </li>
  );
}

// ---- settings the tree needs ------------------------------------------------------------------

function neededSettings(tree: BuildTree): { profile: boolean; hub: boolean } {
  const figs = tree.nodes.flatMap((n) => [n.build, ...n.offers.map((o) => o.buy)]);
  return {
    profile: figs.some((f) => f.reasons.includes("no_facility_profile")),
    hub: figs.some((f) => f.reasons.includes("no_hub")) || tree.nodes.some((n) => n.verdict.blocks.some((b) => b.why === "no_hub")),
  };
}

function SettingsNeeded({ tree }: { tree: BuildTree }) {
  const need = neededSettings(tree);
  if (!need.profile && !need.hub) return null;
  return (
    <section aria-label="Settings this tree needs" className="settings-needed">
      {need.profile && (
        <Notice role="status" tone="caution">
          No facility profile is chosen, so the cost of using a facility is unknown and building cannot be compared. Choose one in Settings, under Build planner,
          or add one in Industry first.{" "}
          <a href="/app/settings" aria-label="Open Build planner settings">
            Open Build planner settings
          </a>
        </Notice>
      )}
      {need.hub && (
        <Notice role="status" tone="caution">
          No trade hub is set, so there are no buy prices to compare. Add a hub in Settings, under Build planner.{" "}
          <a href="/app/settings" aria-label="Open Build planner settings">
            Open Build planner settings
          </a>
        </Notice>
      )}
    </section>
  );
}

// ---- the accept dialog ------------------------------------------------------------------------

function AcceptDialog({
  node,
  hub,
  trips,
  now,
  error,
  busy,
  onClose,
  onConfirm,
}: {
  node: BuildNode;
  hub: string;
  trips: OpenTripsResult | undefined;
  now: number;
  error: string | null;
  busy: boolean;
  onClose: () => void;
  onConfirm: (trip: OpenTrip, hold: string) => void;
}) {
  const names = useNames();
  const list = trips?.kind === "ok" ? trips.trips : [];
  const [tripId, setTripId] = useState<string>("");
  const [hold, setHold] = useState("");
  const trip = list.find((t) => t.id === tripId) ?? list[0];
  const offer = node.offers.find((o) => o.hub_id === hub);
  const qty = quantity(node.position?.still_to_buy ?? null);
  const name = itemText(names, node.type_id);
  const holdName = trip?.holds.find((h) => h.id === hold)?.name;
  const seen = offer ? seenWords(offer, now) : null;
  return (
    <Dialog title={`Add ${name} to a trip`} onClose={onClose}>
      <p>
        Buy {qty} × <ItemName id={node.type_id} />
      </p>
      {offer && (
        <p>
          {`Price seen at ${placeText(names, hub, "hub")}: ${figureString(offer.buy)}.`}
        </p>
      )}
      {offer?.freshness === "stale" && (
        <p className="is-stale">
          Price is older than the freshness limit (seen {seen ?? "a while"} ago). Only the quantity goes on the trip, not the price.
        </p>
      )}
      {trips?.kind === "ok" && list.length === 0 && (
        <Notice role="status" tone="caution">
          You have no open trip that takes a return line. Make one in Trips first, then come back.
        </Notice>
      )}
      {trips !== undefined && trips.kind !== "ok" && (
        <Notice role="alert" tone="caution">
          Your trips could not be read right now. Nothing was changed.
        </Notice>
      )}
      {trip && (
        <div className="stock-form">
          <label>
            Trip
            <select
              value={trip.id}
              onChange={(e) => {
                setTripId(e.target.value);
                setHold("");
              }}
            >
              {list.map((t) => (
                <option key={t.id} value={t.id}>
                  {t.name} ({t.origin} to {t.destination})
                </option>
              ))}
            </select>
          </label>
          <label>
            Hold
            <select value={hold} onChange={(e) => setHold(e.target.value)}>
              <option value="">First hold that takes it</option>
              {trip.holds.map((h) => (
                <option key={h.id} value={h.id}>
                  {h.name} ({formatVolume(h.capacity_micro_m3)})
                </option>
              ))}
            </select>
          </label>
        </div>
      )}
      <h3 className="dialog__sub">What will be created</h3>
      <ul className="module-facts">
        <li>
          Commits the shopping suggestion for {qty} × {name}.
        </li>
        {trip && (
          <li>
            Adds one return line of {qty} × {name} to the trip {trip.name}, {holdName ? `in the hold ${holdName}` : "in the first hold that takes it"}.
          </li>
        )}
      </ul>
      <p className="muted">Nothing is bought for you; you buy the goods in EVE yourself. Repeating this adds no second line.</p>
      {error && (
        <Notice role="alert" tone="problem">
          {error}
        </Notice>
      )}
      <p>
        <Button variant="primary" disabled={busy || !trip} onClick={() => trip && onConfirm(trip, hold)}>
          Add to trip
        </Button>
      </p>
    </Dialog>
  );
}

// ---- the new-tree form ------------------------------------------------------------------------

function NewTreeForm({
  me,
  busy,
  error,
  prefill,
  onPreview,
  onCreate,
}: {
  me: Me;
  prefill: BuildPrefill | null;
  busy: boolean;
  error: string | null;
  onPreview: (spec: TreeSpecBody) => void;
  onCreate: (spec: TreeSpecBody) => void;
}) {
  const book = useNames();
  const [root, setRoot] = useState(prefill ? String(prefill.product) : "");
  const [rootPick, setRootPick] = useState<Picked | null>(null);
  const [units, setUnits] = useState(prefill ? String(prefill.units) : "1");
  // A product handed over by name-less id shows its catalog name as soon as the names arrive, unless the pilot typed over it.
  const prefillName = prefill ? book.type(prefill.product) : null;
  useEffect(() => {
    if (prefill && prefillName !== null && root === String(prefill.product) && rootPick === null) {
      setRoot(prefillName);
      setRootPick({ id: String(prefill.product), name: prefillName });
    }
  }, [prefill, prefillName, root, rootPick]);
  const [source, setSource] = useState("manual");
  const [location, setLocation] = useState("");
  const [locationPick, setLocationPick] = useState<Picked | null>(null);
  const [buildAll, setBuildAll] = useState(false);
  const [problem, setProblem] = useState<string | null>(null);

  const read = (): TreeSpecBody | null => {
    // A choice from the list wins; failing that, text that is a plain id is taken as the id.
    const idOf = (text: string, pick: Picked | null) => pick?.id ?? (/^[1-9]\d{0,18}$/.test(text.trim()) ? text.trim() : null);
    const rootId = idOf(root, rootPick);
    const locationId = idOf(location, locationPick);
    const r = rootId !== null ? Number(rootId) : NaN;
    const u = /^\d+$/.test(units.trim()) ? Number(units.trim()) : NaN;
    const refuse = (message: string) => {
      setProblem(message);
      return null;
    };
    if (!Number.isSafeInteger(r) || r < 1 || r > MAX_TYPE_ID) return refuse("Choose an item from the list, or type its type id.");
    if (!Number.isSafeInteger(u) || u < 1 || u > MAX_QUANTITY) return refuse("Units must be a whole number from 1 to 2,147,483,647.");
    if (locationId === null) return refuse("Choose a build location from the list, or type its id.");
    setProblem(null);
    return { root_type_id: r, units: u, source, location_id: locationId, build_all: buildAll };
  };
  const submit = (e: FormEvent, then: (s: TreeSpecBody) => void) => {
    e.preventDefault();
    const spec = read();
    if (spec) then(spec);
  };

  return (
    <form className="stock-form" onSubmit={(e) => submit(e, onPreview)} noValidate>
      <NameSearch
        label="Item"
        kind="type"
        text={root}
        picked={rootPick}
        onChange={(t, p) => {
          setRoot(t);
          setRootPick(p);
        }}
        invalid={problem?.startsWith("Choose an item")}
        idWord="item id"
        noMatch="No item by that name. You can type its type id."
      />
      <label>
        Units
        <input inputMode="numeric" value={units} onChange={(e) => setUnits(e.target.value)} aria-invalid={problem?.startsWith("Units") || undefined} />
      </label>
      <label>
        Take stock from
        <select value={source} onChange={(e) => setSource(e.target.value)}>
          <option value="manual">Manual stock</option>
          {me.characters.map((c) => (
            <option key={c.id} value={`character:${c.id}`}>
              {c.name}
            </option>
          ))}
        </select>
      </label>
      <NameSearch
        label="Build location"
        kind="station"
        text={location}
        picked={locationPick}
        onChange={(t, p) => {
          setLocation(t);
          setLocationPick(p);
        }}
        invalid={problem?.startsWith("Choose a build")}
        idWord="location id"
        noMatch="No station by that name. Stations are named system then owner, like Jita - Caldari Navy Assembly Plant. For a structure, type its id."
      />
      <label className="check">
        <input type="checkbox" checked={buildAll} onChange={(e) => setBuildAll(e.target.checked)} />
        Build every part you own a blueprint for
      </label>
      {problem && <p className="field-error">{problem}</p>}
      {error && (
        <p className="field-error" role="alert">
          {error}
        </p>
      )}
      <div className="button-row">
        <Button type="submit" disabled={busy}>
          Preview
        </Button>
        <Button variant="primary" disabled={busy} onClick={(e) => submit(e as unknown as FormEvent, onCreate)}>
          Create tree
        </Button>
        <InfoTip label="creating a tree">
          Preview reads the recipes, your stock and the market and saves nothing. Create saves the tree and makes one goal for each part you build; nothing is built
          or bought for you.
        </InfoTip>
      </div>
    </form>
  );
}

// ---- the page ---------------------------------------------------------------------------------

function TreeBody({ tree, me, now, actions }: { tree: BuildTree; me: Me; now: number; actions: NodeActions | null }) {
  return (
    <>
      <SettingsNeeded tree={tree} />
      <ol className="part-list" aria-label="Parts of this tree">
        {tree.nodes.map((n) => (
          <PartRow key={n.type_id} node={n} me={me} now={now} actions={actions} />
        ))}
      </ol>
    </>
  );
}

function PlannerInner({ me, onExpired, headingRef, now = Date.now, prefill = null }: PageProps) {
  const queryClient = useQueryClient();
  const ws = me.workspace.id;
  const listKey = ["planner", "trees", ws];
  const [selected, setSelected] = useState<string | null>(null);
  const [problem, setProblem] = useState<string | null>(null);
  const [formError, setFormError] = useState<string | null>(null);
  const [done, setDone] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const [preview, setPreview] = useState<BuildTree | null>(null);
  const [confirmCancel, setConfirmCancel] = useState(false);
  const [dialog, setDialog] = useState<{ node: number; hub: string } | null>(null);
  const [dialogError, setDialogError] = useState<string | null>(null);

  const list = useQuery<TreeListResult>({ queryKey: listKey, queryFn: fetchTreeList });
  const trees: TreeSummary[] = list.data?.kind === "ok" ? list.data.trees : [];

  useEffect(() => {
    if (selected === null && trees[0]) setSelected(trees[0].id);
  }, [selected, trees]);

  const treeKey = ["planner", "tree", ws, selected];
  const treeQuery = useQuery<TreeResult>({ queryKey: treeKey, queryFn: () => fetchTree(selected ?? ""), enabled: selected !== null });
  const tripsQuery = useQuery<OpenTripsResult>({
    queryKey: ["planner", "open-trips", ws],
    queryFn: fetchOpenTrips,
    enabled: selected !== null && treeQuery.data?.kind === "ok",
    staleTime: 0,
  });

  useEffect(() => {
    if (treeQuery.data?.kind === "signed-out" || tripsQuery.data?.kind === "signed-out") onExpired();
  }, [treeQuery.data, tripsQuery.data, onExpired]);

  const tree = treeQuery.data?.kind === "ok" ? treeQuery.data.tree : null;

  // One read of the names of everything the page shows. It waits until the list and the selected
  // tree have answered, so the first read is one request, and it keeps the last names while the
  // next tree loads. Names are decoration: a failed read leaves the ids, with no message.
  const settled = list.isSuccess && (trees.length === 0 || (selected !== null && !treeQuery.isPending));
  const wanted = idsOf(trees, [tree, preview].filter((t): t is BuildTree => t !== null), prefill ? [prefill.product] : []);
  const namesQuery = useQuery<NamesResult>({
    queryKey: ["planner", "names", ws, wanted.types.join(","), wanted.stations.join(",")],
    queryFn: () => fetchNames(wanted),
    enabled: settled && (wanted.types.length > 0 || wanted.stations.length > 0),
    staleTime: 5 * 60_000,
    placeholderData: keepPreviousData,
  });
  const book = useMemo(() => bookOf(namesQuery.data?.kind === "ok" ? namesQuery.data.names : null), [namesQuery.data]);
  const state = trees.find((t) => t.id === selected)?.state ?? "active";
  const active = state === "active" && tree?.id != null;
  const clock = now();

  const reload = async () => {
    await Promise.all([queryClient.invalidateQueries({ queryKey: listKey }), queryClient.invalidateQueries({ queryKey: ["planner", "tree", ws] }), queryClient.invalidateQueries({ queryKey: ["planner", "open-trips", ws] })]);
  };

  /** Runs one write. A good answer replaces the tree on screen; anything else is said in words and the page is read again. */
  const write = async (call: () => Promise<TreeChange>, inDialog = false): Promise<TreeChange | null> => {
    setBusy(true);
    setProblem(null);
    setDialogError(null);
    setDone(null);
    const out = await call();
    setBusy(false);
    if (out.kind === "expired") {
      onExpired();
      return null;
    }
    if (out.kind === "ok") {
      if (out.tree.id) queryClient.setQueryData(["planner", "tree", ws, out.tree.id], { kind: "ok", tree: out.tree } satisfies TreeResult);
      await queryClient.invalidateQueries({ queryKey: listKey });
      return out;
    }
    (inDialog ? setDialogError : setProblem)(refusalWords(out, inDialog));
    await reload();
    return out;
  };

  const actions: NodeActions | null = active
    ? {
        busy,
        flip: (n, mode) => void write(() => flipNode(tree.id as string, n.type_id, tree.version as number, mode, me.csrf_token)),
        pick: (n, p) => void write(() => setPick(tree.id as string, n.type_id, tree.version as number, p.source, p.location_id, me.csrf_token)),
        unpick: (n) => void write(() => clearPick(tree.id as string, n.type_id, tree.version as number, me.csrf_token)),
        add: (n, hub) => {
          setDialogError(null);
          setDialog({ node: n.type_id, hub });
          void reload();
        },
      }
    : null;
  const tripsReady = tripsQuery.data !== undefined;
  const nodeActions = actions && tripsReady ? actions : actions ? { ...actions, add: () => {} } : null;

  const dialogNode = dialog && tree ? tree.nodes.find((n) => n.type_id === dialog.node) : undefined;

  const confirm = async (trip: OpenTrip, hold: string) => {
    if (!tree?.id || !dialogNode || !dialog) return;
    const qty = quantity(dialogNode.position?.still_to_buy ?? null);
    const body = { trip: trip.id, trip_version: trip.version, ...(hold ? { hold } : {}) };
    const out = await write(() => acceptBuy(tree.id as string, dialogNode.type_id, body, me.csrf_token), true);
    if (out?.kind === "ok") {
      setDialog(null);
      setDone(`Added ${qty} × ${itemText(book, dialogNode.type_id)} to the trip ${trip.name}. Repeating this adds nothing.`);
    }
  };

  const submitNew = async (spec: TreeSpecBody, create: boolean) => {
    setFormError(null);
    setPreview(null);
    const out = await write(() => (create ? createTree(spec, me.csrf_token) : previewTree(spec, me.csrf_token)));
    if (!out) return;
    if (out.kind !== "ok") {
      setProblem(null);
      setFormError(refusalWords(out, false));
    } else if (create && out.tree.id) {
      setSelected(out.tree.id);
      setConfirmCancel(false);
    } else if (!create) {
      setPreview(out.tree);
    }
  };

  const doCancel = async () => {
    if (!tree?.id) return;
    setConfirmCancel(false);
    await write(() => cancelTree(tree.id as string, tree.version as number, me.csrf_token));
  };

  const open = (id: string) => {
    setSelected(id);
    setConfirmCancel(false);
    setProblem(null);
    setDone(null);
  };

  
  return (
    <NamesContext.Provider value={book}>
      <ResultGate query={list} title="Build planner" headingRef={headingRef} moduleName="Build planner" onExpired={onExpired}>
        {() => (
          <section className="page module-page build-planner">
            <h1 ref={headingRef} tabIndex={-1}>
              Build planner
            </h1>
            <p className="muted">
              Break a product into its parts, compare building and buying each one, and put what you buy on a trip. The planner only proposes; you build and buy in EVE yourself.
            </p>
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

            <h2>
              Your trees <InfoTip label="your trees">Each tree is one product and its parts. Cancelled trees stay in the list for reference; the list shows the newest 50.</InfoTip>
            </h2>
            {trees.length === 0 ? (
              <p className="muted">No build trees yet.</p>
            ) : (
              <ul className="module-list" aria-label="Your trees">
                {trees.map((t) => (
                  <li key={t.id} className="module-row">
                    <div>
                      <h3 className="module-row__title">
                        <ItemName id={t.root_type_id} note={false} /> × {quantity(t.units)} {book.type(t.root_type_id) !== null && <IdNote id={t.root_type_id} />}
                      </h3>
                      <p className="module-row__meta">
                        <StatusChip tone={t.state === "active" ? "good" : "neutral"}>{t.state === "active" ? "Active" : "Cancelled"}</StatusChip>
                        <span className="muted">
                          {t.goals} goals, changed {span(Math.max(0, clock - (parseMs(t.updated_at_unix_ms) ?? clock)))} ago
                        </span>
                      </p>
                    </div>
                    {t.id === selected ? (
                      <span className="muted">Open below</span>
                    ) : (
                      <Button aria-label={`Open tree: ${itemText(book, t.root_type_id)} × ${quantity(t.units)}`} onClick={() => open(t.id)}>
                        Open
                      </Button>
                    )}
                  </li>
                ))}
              </ul>
            )}

            {selected !== null && (
              <section aria-label="Selected tree" className="build-planner__tree">
                {treeQuery.isPending && (
                  <p className="muted" role="status">
                    Loading the tree…
                  </p>
                )}
                {treeQuery.data?.kind === "not-found" && <Notice role="status" tone="caution">This tree no longer exists.</Notice>}
                {(treeQuery.data?.kind === "unavailable" || treeQuery.data?.kind === "signed-out") && !tree && (
                  <>
                    <Notice role="alert" tone="caution">
                      This tree could not be read right now. Nothing was changed.
                    </Notice>
                    <p>
                      <Button onClick={() => void treeQuery.refetch()}>Try again</Button>
                    </p>
                  </>
                )}
                {tree && (
                  <>
                    <h2>
                      <ItemName id={tree.root_type_id} note={false} /> × {quantity(tree.units)} {book.type(tree.root_type_id) !== null && <IdNote id={tree.root_type_id} />}{" "}
                      <StatusChip tone={state === "active" ? "good" : "neutral"}>{state === "active" ? "Active" : "Cancelled"}</StatusChip>
                    </h2>
                    <p className="muted">
                      Builds at <PlaceName id={tree.location_id} word="location" />
                    </p>
                    {state === "cancelled" ? (
                      <Notice role="status" tone="neutral">
                        This tree is cancelled. It is kept for reference and changes nothing.
                      </Notice>
                    ) : (
                      <div className="button-row">
                        {confirmCancel ? (
                          <>
                            <p>
                              Cancelling stops every goal of this tree and releases its market watch. Anything you committed or put on a trip stays.
                            </p>
                            <Button variant="primary" disabled={busy} onClick={() => void doCancel()}>
                              Yes, cancel this tree
                            </Button>
                            <Button onClick={() => setConfirmCancel(false)}>Keep tree</Button>
                          </>
                        ) : (
                          <Button disabled={busy} onClick={() => setConfirmCancel(true)}>
                            Cancel tree
                          </Button>
                        )}
                      </div>
                    )}
                    {treeQuery.data?.kind === "unavailable" && (
                      <Notice role="alert" tone="caution">
                        The latest read failed, so this may be out of date. Nothing was changed.
                      </Notice>
                    )}
                    <TreeBody tree={tree} me={me} now={clock} actions={nodeActions} />
                  </>
                )}
              </section>
            )}

            <h2>
              Plan a new build <InfoTip label="planning a new build">Enter the product, how many you want and where you build. The planner reads your recipes and blueprints, your free stock and the hub prices.</InfoTip>
            </h2>
            {prefill && (
              <Notice role="status" tone="neutral">
                Filled in from the profit finder: {quantity(String(prefill.units))} × <ItemName id={prefill.product} note={false} />. Choose a build location, then preview. Nothing is created until you press Create tree.
              </Notice>
            )}
            <NewTreeForm me={me} busy={busy} error={formError} prefill={prefill} onPreview={(s) => void submitNew(s, false)} onCreate={(s) => void submitNew(s, true)} />
            {preview && (
              <section aria-label="Preview" className="build-planner__tree">
                <Notice role="status" tone="neutral">
                  Preview: nothing is saved yet.
                </Notice>
                <h2>
                  <ItemName id={preview.root_type_id} note={false} /> × {quantity(preview.units)}{" "}
                  {book.type(preview.root_type_id) !== null && <IdNote id={preview.root_type_id} />}
                </h2>
                <TreeBody tree={preview} me={me} now={clock} actions={null} />
              </section>
            )}

            {dialog && dialogNode && (
              <AcceptDialog
                node={dialogNode}
                hub={dialog.hub}
                trips={tripsQuery.data}
                now={clock}
                error={dialogError}
                busy={busy}
                onClose={() => setDialog(null)}
                onConfirm={(t, h) => void confirm(t, h)}
              />
            )}
          </section>
        )}
      </ResultGate>
    </NamesContext.Provider>
  );
}
