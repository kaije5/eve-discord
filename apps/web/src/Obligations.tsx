import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useCallback, useEffect, useState, type FormEvent, type Ref } from "react";
import { Button, DataTable, Notice, StatusChip } from "./components";
import { EnsureQueryClient } from "./queryClient";
import {
  acknowledgeObligation,
  addManualObligation,
  deleteObligation,
  fetchObligations,
  setObligationStatus,
  type Appraisal,
  type AppraisalLine,
  type LineStatus,
  type Me,
  type Obligation,
  type ObligationsResult,
  type StockChange,
} from "./api";

const number = new Intl.NumberFormat("en-US");
const MAX_TITLE = 80;
const MAX_ITEMS = 100;
const MAX_QUANTITY = 1_000_000_000_000;

function stamp(ms: string | null): string | null {
  if (ms === null) return null;
  const d = new Date(Number(ms));
  return Number.isNaN(d.getTime()) ? null : d.toISOString().slice(0, 16).replace("T", " ") + " UTC";
}

/** ISK hundredths as text, exact and with thousands separators. Never goes through a float. */
export function formatIsk(hundredths: string): string {
  let value: bigint;
  try {
    value = BigInt(hundredths);
  } catch {
    return "unknown";
  }
  const negative = value < 0n;
  const abs = negative ? -value : value;
  const whole = (abs / 100n).toString().replace(/\B(?=(\d{3})+(?!\d))/g, ",");
  const cents = (abs % 100n).toString().padStart(2, "0");
  return `${negative ? "−" : ""}${whole}.${cents}`;
}

/** Micro cubic metres as m³, trailing zeros dropped. */
export function formatVolume(micro: string): string {
  let value: bigint;
  try {
    value = BigInt(micro);
  } catch {
    return "unknown";
  }
  const whole = (value / 1_000_000n).toString().replace(/\B(?=(\d{3})+(?!\d))/g, ",");
  const frac = (value % 1_000_000n).toString().padStart(6, "0").replace(/0+$/, "");
  return `${whole}${frac ? `.${frac}` : ""} m³`;
}

const itemName = (i: { type_name: string | null; type_id: number }) => i.type_name ?? `Type ${i.type_id}`;
const isZero = (isk: string) => isk === "0";

const PHASE: Record<Obligation["phase"], { word: string; tone: "neutral" | "good" | "caution" | "problem" }> = {
  open: { word: "Open", tone: "neutral" },
  expired: { word: "Expired", tone: "caution" },
  in_progress: { word: "In progress", tone: "neutral" },
  overdue: { word: "Overdue", tone: "problem" },
  settled: { word: "Settled", tone: "good" },
  closed: { word: "Closed", tone: "caution" },
};

const ROLE: Record<NonNullable<Obligation["role"]>, string> = {
  issuer: "You issued it",
  assignee: "Offered to you",
  acceptor: "You accepted it",
};

const LINE_WORDS: Record<LineStatus, string> = {
  priced: "priced from fresh orders",
  partial: "partly priced",
  stale: "market data is out of date",
  no_orders: "no orders on this side",
  not_collected: "market not collected yet",
  unknown_location: "place is not a known station",
  unpriced: "not valued (blueprint copy or assembled item)",
};

function lineText(l: AppraisalLine): string {
  const what = `${l.side === "receive" ? "Receive" : "Give"} ${number.format(l.quantity)} ${itemName(l)}`;
  const basis = l.basis === "bid" ? "at buy orders" : "at sell orders";
  const covered =
    l.status === "partial" ? `Priced ${number.format(l.priced_quantity)} of ${number.format(l.quantity)}` : LINE_WORDS[l.status];
  const value = l.priced_quantity > 0 ? ` ${formatIsk(l.value)} ISK ${basis}` : "";
  const cut = l.ladder_cut ? " More units exist at worse prices than counted." : "";
  return `${what}: ${covered}.${value}${cut}`;
}

function Estimate({ appraisal }: { appraisal: Appraisal }) {
  if (appraisal.net_estimate !== null) {
    return (
      <p>
        Estimate: <span className="figure">{formatIsk(appraisal.net_estimate)} ISK</span>. Items received are valued at
        buy orders, items given at sell orders, plus the ISK in the contract. It is not an offer.
      </p>
    );
  }
  return <p className="muted">No estimate: some items are not fully priced from fresh market data.</p>;
}

function Goods({ o }: { o: Obligation }) {
  switch (o.items_state) {
    case "sealed":
      return <>Sealed package: the contents are not shown and not valued.</>;
    case "hidden":
      return <>EVE does not show what this contract contains, so it is not valued.</>;
    case "pending":
      return <>The items have not been read yet.</>;
    case "none":
      return <>No items.</>;
    case "known":
      break;
  }
  return (
    <details>
      <summary>{`${number.format(o.items.length)} ${o.items.length === 1 ? "item" : "items"}`}</summary>
      {o.appraisal ? (
        <>
          <ul className="obligation-lines">
            {o.appraisal.lines.map((l, i) => (
              <li key={i}>{lineText(l)}</li>
            ))}
          </ul>
          <Estimate appraisal={o.appraisal} />
        </>
      ) : (
        <>
          <ul className="obligation-lines">
            {o.items.map((i, n) => (
              <li key={n}>{`${i.side === "receive" ? "Receive" : "Give"} ${number.format(i.quantity)} ${itemName(i)}`}</li>
            ))}
          </ul>
          <p className="muted">Not valued: the contract is no longer open.</p>
        </>
      )}
      {o.stock.map((s) => (
        <p key={s.type_id} className="muted">
          {s.available === null
            ? `Your stock of ${itemName(s)} is unknown.`
            : `You have ${number.format(s.available)} of ${number.format(s.needed)} ${itemName(s)} available.`}
        </p>
      ))}
    </details>
  );
}

function Money({ o }: { o: Obligation }) {
  const parts: string[] = [];
  if (!isZero(o.isk_in)) parts.push(`You receive ${formatIsk(o.isk_in)} ISK`);
  if (!isZero(o.isk_out)) parts.push(`You pay ${formatIsk(o.isk_out)} ISK`);
  if (!isZero(o.collateral)) parts.push(`Collateral ${formatIsk(o.collateral)} ISK`);
  if (o.volume_micro_m3 !== null) parts.push(formatVolume(o.volume_micro_m3));
  if (parts.length === 0) return <>No ISK</>;
  return (
    <>
      {parts.map((p) => (
        <span key={p} className="obligation-part">
          {p}
        </span>
      ))}
    </>
  );
}

const REVIEW_WORDS: Record<Obligation["reconciliation"], string> = {
  not_required: "Not needed",
  no_asset_data: "Assets have not been read yet, so nothing can be checked.",
  awaiting_assets: "Waiting for a newer asset read.",
  needs_review: "Check your hangar in EVE, then mark it reviewed. Nothing was changed for you.",
  acknowledged: "Reviewed",
};

/** Settle, reopen, cancel, remove: only for manual entries. Everything is a guarded change. */
function ManualActions(props: { o: Obligation; run: (change: Promise<StockChange>) => Promise<boolean>; csrf: string }) {
  const { o, run, csrf } = props;
  const [confirming, setConfirming] = useState(false);
  const [busy, setBusy] = useState(false);
  const act = (change: Promise<StockChange>) => {
    setBusy(true);
    void run(change).then(() => setBusy(false));
  };
  const finished = o.phase === "settled" || o.phase === "closed";
  if (confirming) {
    return (
      <div role="group" aria-label={`Confirm removing ${o.title}`}>
        <p>Remove “{o.title}”?</p>
        <div className="button-row">
          <Button disabled={busy} onClick={() => act(deleteObligation(o.id, o.version, csrf))}>
            Yes, remove
          </Button>
          <Button disabled={busy} onClick={() => setConfirming(false)}>
            Keep it
          </Button>
        </div>
      </div>
    );
  }
  return (
    <div className="button-row">
      {finished ? (
        <Button disabled={busy} aria-label={`Reopen ${o.title}`} onClick={() => act(setObligationStatus(o.id, "open", o.version, csrf))}>
          Reopen
        </Button>
      ) : (
        <>
          <Button disabled={busy} aria-label={`Mark ${o.title} as done`} onClick={() => act(setObligationStatus(o.id, "done", o.version, csrf))}>
            Done
          </Button>
          <Button disabled={busy} aria-label={`Cancel ${o.title}`} onClick={() => act(setObligationStatus(o.id, "cancelled", o.version, csrf))}>
            Cancel
          </Button>
        </>
      )}
      <Button disabled={busy} aria-label={`Remove ${o.title}`} onClick={() => setConfirming(true)}>
        Remove
      </Button>
    </div>
  );
}

function Review(props: { o: Obligation; run: (change: Promise<StockChange>) => Promise<boolean>; csrf: string }) {
  const { o } = props;
  const [busy, setBusy] = useState(false);
  return (
    <>
      <span>{REVIEW_WORDS[o.reconciliation]}</span>
      {o.reconciliation === "needs_review" && (
        <>
          {" "}
          <Button
            disabled={busy}
            aria-label={`Mark reviewed: ${o.title}`}
            onClick={() => {
              setBusy(true);
              void props.run(acknowledgeObligation(o.id, o.version, props.csrf)).then(() => setBusy(false));
            }}
          >
            Mark reviewed
          </Button>
        </>
      )}
    </>
  );
}

/**
 * The contracts and obligations view. When rendered as a dedicated page (`asPage`), renders an
 * `<h1>` and explains when the contracts module is turned off; as an embedded panel, returns `null`.
 */
export function ObligationsPanel(props: {
  me: Me;
  onExpired: () => void;
  asPage?: boolean;
  headingRef?: Ref<HTMLHeadingElement>;
}) {
  return (
    <EnsureQueryClient>
      <ObligationsPanelInner {...props} />
    </EnsureQueryClient>
  );
}

function ObligationsPanelInner({
  me,
  onExpired,
  asPage = false,
  headingRef,
}: {
  me: Me;
  onExpired: () => void;
  asPage?: boolean;
  headingRef?: Ref<HTMLHeadingElement>;
}) {
  const queryClient = useQueryClient();
  const moduleOff = me.modules?.contracts === false;
  const query = useQuery<ObligationsResult>({
    queryKey: ["obligations", me.workspace.id],
    queryFn: fetchObligations,
    enabled: !moduleOff,
  });
  const [problem, setProblem] = useState<string | null>(null);

  useEffect(() => {
    if (query.data?.kind === "signed-out") onExpired();
  }, [query.data, onExpired]);

  const reload = useCallback(async () => {
    await queryClient.invalidateQueries({ queryKey: ["obligations", me.workspace.id] });
  }, [queryClient, me.workspace.id]);

  /** Runs a change, then shows what the server now holds. Returns whether it worked. */
  const run = async (change: Promise<StockChange>): Promise<boolean> => {
    setProblem(null);
    const outcome = await change;
    if (outcome.kind === "ok") {
      await reload();
      return true;
    }
    if (outcome.kind === "expired") onExpired();
    else if (outcome.kind === "rejected") setProblem(outcome.message);
    else if (outcome.kind === "conflict") {
      setProblem("That entry changed. The list is up to date now; try again.");
      await reload();
    } else setProblem("Could not save. Check your connection and try again.");
    return false;
  };

  const Heading = asPage ? "h1" : "h2";

  if (moduleOff || query.data?.kind === "off") {
    if (!asPage) return null;
    return (
      <section aria-labelledby="obligations-heading" className="page obligations">
        <Heading id="obligations-heading" ref={headingRef} tabIndex={-1}>
          Contracts and obligations
        </Heading>
        <Notice role="status" tone="caution">
          Contracts and obligations are turned off on this server.
        </Notice>
      </section>
    );
  }
  if (query.isPending) {
    return asPage ? (
      <section aria-labelledby="obligations-heading" className="page obligations">
        <Heading id="obligations-heading" ref={headingRef} tabIndex={-1}>
          Contracts and obligations
        </Heading>
        <p className="muted" role="status">
          Loading contracts…
        </p>
      </section>
    ) : (
      <p className="muted" role="status">
        Loading contracts…
      </p>
    );
  }
  const result = query.data;
  if (!result || result.kind === "signed-out") return null;
  if (result.kind === "unavailable") {
    return asPage ? (
      <section aria-labelledby="obligations-heading" className="page obligations">
        <Heading id="obligations-heading" ref={headingRef} tabIndex={-1}>
          Contracts and obligations
        </Heading>
        <Notice role="alert" tone="caution">
          Contracts are unavailable right now. Reload the page to try again.
        </Notice>
      </section>
    ) : (
      <Notice role="alert" tone="caution">
        Contracts are unavailable right now. Reload the page to try again.
      </Notice>
    );
  }
  const data = result.obligations;
  const csrf = me.csrf_token;
  const nameOf = (id: string) => me.characters.find((c) => c.id === id)?.name ?? `Character ${id}`;

  return (
    <section aria-labelledby="obligations-heading" className={asPage ? "page obligations" : "obligations"}>
      <Heading id="obligations-heading" ref={headingRef} tabIndex={asPage ? -1 : undefined}>
        Contracts and obligations
      </Heading>
      <p className="muted">
        This page shows what you owe and are owed and reminds you of deadlines. Nothing is transferred for you: you move
        items and ISK yourself in EVE, and prices here are estimates from collected market orders.
      </p>
      {!data.imports_enabled && (
        <Notice role="status" tone="caution">
          Importing contracts is switched off. You see what was saved earlier; nothing new is read.
        </Notice>
      )}
      {!data.reminders_enabled && (
        <Notice role="status" tone="caution">
          Reminders are switched off. No deadline reminders are sent.
        </Notice>
      )}
      {problem && (
        <Notice role="alert" tone="problem">
          {problem}
        </Notice>
      )}
      {data.sources.length === 0 ? (
        data.imports_enabled && <p className="muted">Contracts have not been read yet. Connect contract access under EVE permissions in Settings.</p>
      ) : (
        <ul className="stock-fresh">
          {data.sources.map((s) => (
            <li key={s.character_id}>
              {nameOf(s.character_id)}: contracts read {stamp(s.observed_at_unix_ms ?? s.committed_at_unix_ms) ?? "at an unknown time"}
              {s.skipped_invalid > 0 && (
                <>
                  {" "}
                  <StatusChip tone="caution">{`${number.format(s.skipped_invalid)} contracts skipped`}</StatusChip>
                </>
              )}
              {s.skipped_other > 0 && (
                <>
                  {" "}
                  <StatusChip>{`${number.format(s.skipped_other)} not yours`}</StatusChip>
                </>
              )}
            </li>
          ))}
        </ul>
      )}
      <p>{`Courier volume you have taken on: ${formatVolume(data.committed_volume_micro_m3)}.`}</p>

      {data.obligations.length === 0 ? (
        <p className="muted">No obligations yet. Add one below, or connect contract access under EVE permissions in Settings.</p>
      ) : (
        <DataTable
          caption="Obligations"
          scrollable
          searchable={asPage}
          searchPlaceholder="Filter contracts, places, or states…"
          pageSize={asPage ? 25 : undefined}
          rows={data.obligations}
          rowKey={(o) => o.id}
          columns={[
            {
              header: "Contract",
              sortValue: (o) => o.title,
              searchValue: (o) =>
                [
                  o.title,
                  o.start ? (o.start.label ?? `Place ${o.start.id}`) : "",
                  o.end ? (o.end.label ?? `Place ${o.end.id}`) : "",
                ]
                  .filter(Boolean)
                  .join(" "),
              cell: (o) => (
                <>
                  <strong>{o.title}</strong>
                  <span className="obligation-part muted">
                    {o.origin === "manual" ? "Added by hand" : "From EVE"} · {o.kind === "courier" ? "Courier" : "Item exchange"}
                    {o.role ? ` · ${ROLE[o.role]}` : ""}
                  </span>
                  {o.start && (
                    <span className="obligation-part muted">
                      {o.start.label ?? `Place ${o.start.id}`}
                      {o.end ? ` → ${o.end.label ?? `place ${o.end.id}`}` : ""}
                    </span>
                  )}
                </>
              ),
            },
            {
              header: "State",
              sortValue: (o) => PHASE[o.phase].word,
              cell: (o) => (
                <>
                  <StatusChip tone={PHASE[o.phase].tone}>{PHASE[o.phase].word}</StatusChip>
                  {o.vanished && <span className="obligation-part">No longer in EVE’s list. It may have been deleted or the list was cut short.</span>}
                  {o.evidence_conflict && <span className="obligation-part">Acceptance records disagree; the first one seen is kept.</span>}
                </>
              ),
            },
            {
              header: "Due",
              sortValue: (o) => (o.deadline_at_unix_ms ? Number(o.deadline_at_unix_ms) : Number.MAX_SAFE_INTEGER),
              cell: (o) => stamp(o.deadline_at_unix_ms) ?? "No deadline",
            },
            { header: "ISK and volume", cell: (o) => <Money o={o} /> },
            { header: "Goods", cell: (o) => <Goods o={o} /> },
            {
              header: "Review",
              sortValue: (o) => REVIEW_WORDS[o.reconciliation],
              cell: (o) => <Review o={o} run={run} csrf={csrf} />,
            },
            {
              header: "Actions",
              cell: (o) =>
                o.origin === "manual" ? <ManualActions o={o} run={run} csrf={csrf} /> : <span className="muted">Imported from EVE</span>,
            },
          ]}
        />
      )}
      <ManualForm onAdd={(input) => run(addManualObligation(input, csrf))} />
    </section>
  );
}

interface ItemRow {
  type: string;
  quantity: string;
  give: boolean;
}

const ISK = /^\d+(\.\d{1,2})?$/;
const VOLUME = /^\d+(\.\d{1,6})?$/;
const PLACE = /^\d{1,18}$/;

function ManualForm({ onAdd }: { onAdd: (input: Parameters<typeof addManualObligation>[0]) => Promise<boolean> }) {
  const [kind, setKind] = useState<"courier" | "item_exchange">("courier");
  const [title, setTitle] = useState("");
  const [from, setFrom] = useState("");
  const [to, setTo] = useState("");
  const [iskIn, setIskIn] = useState("");
  const [iskOut, setIskOut] = useState("");
  const [collateral, setCollateral] = useState("");
  const [volume, setVolume] = useState("");
  const [due, setDue] = useState("");
  const [items, setItems] = useState<ItemRow[]>([{ type: "", quantity: "", give: true }]);
  const [error, setError] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);

  const setItem = (i: number, patch: Partial<ItemRow>) =>
    setItems((rows) => rows.map((r, n) => (n === i ? { ...r, ...patch } : r)));

  const submit = async (event: FormEvent) => {
    event.preventDefault();
    const name = title.trim();
    if (name.length === 0 || name.length > MAX_TITLE) return setError(`Enter a title of 1 to ${MAX_TITLE} characters.`);
    let parsedItems: { type_id: number; quantity: number; give: boolean }[] = [];
    if (kind === "courier") {
      if (!VOLUME.test(volume.trim()) || Number(volume) <= 0) {
        return setError("Enter the volume in m³ as a number above zero, with at most six decimals.");
      }
    } else {
      for (const row of items) {
        const type = Number(row.type.trim());
        const quantity = Number(row.quantity.trim());
        if (!/^\d+$/.test(row.type.trim()) || !Number.isSafeInteger(type) || type < 1 || type > 4_294_967_295) {
          return setError("Enter the numeric type id of every item.");
        }
        if (!/^\d+$/.test(row.quantity.trim()) || !Number.isSafeInteger(quantity) || quantity < 1 || quantity > MAX_QUANTITY) {
          return setError("Enter a whole quantity of at least 1 for every item.");
        }
        parsedItems.push({ type_id: type, quantity, give: row.give });
      }
      if (parsedItems.length === 0 || parsedItems.length > MAX_ITEMS) return setError(`List 1 to ${MAX_ITEMS} items.`);
    }
    const money = (text: string) => (text.trim() === "" ? "0" : text.trim());
    for (const text of [iskIn, iskOut, collateral]) {
      if (!ISK.test(money(text))) return setError("Enter ISK as a plain number with at most two decimals, like 1500000.50.");
    }
    if (kind === "item_exchange" && !PLACE.test(from.trim())) {
      return setError("Enter the numeric id of the station where the exchange is made.");
    }
    for (const place of [from, to]) {
      if (place.trim() !== "" && !PLACE.test(place.trim())) return setError("Enter place ids as numbers.");
    }
    let expires: string | null = null;
    if (due !== "") {
      const [y, m, d] = due.split("-").map(Number);
      const at = Date.UTC(y ?? 0, (m ?? 1) - 1, d ?? 1, 23, 59, 59, 999);
      if (Number.isNaN(at)) return setError("Enter the deadline as a date.");
      expires = String(at);
    }
    if (kind !== "item_exchange") parsedItems = [];
    setError(null);
    setBusy(true);
    const ok = await onAdd({
      kind,
      title: name,
      start_location_id: from.trim() === "" ? null : from.trim(),
      end_location_id: to.trim() === "" ? null : to.trim(),
      isk_in: money(iskIn),
      isk_out: money(iskOut),
      collateral: money(collateral),
      volume_m3: kind === "courier" ? volume.trim() : null,
      expires_at_unix_ms: expires,
      items: parsedItems,
    });
    setBusy(false);
    if (ok) {
      setTitle("");
      setFrom("");
      setTo("");
      setIskIn("");
      setIskOut("");
      setCollateral("");
      setVolume("");
      setDue("");
      setItems([{ type: "", quantity: "", give: true }]);
    }
  };

  return (
    <form onSubmit={(e) => void submit(e)} className="stock-form stock-form--add" noValidate aria-label="Add a manual obligation">
      <label>
        Kind
        <select value={kind} onChange={(e) => setKind(e.target.value as "courier" | "item_exchange")}>
          <option value="courier">Courier</option>
          <option value="item_exchange">Item exchange</option>
        </select>
      </label>
      <label>
        Title
        <input value={title} onChange={(e) => setTitle(e.target.value)} />
      </label>
      <label>
        Place id (from)
        <input inputMode="numeric" value={from} onChange={(e) => setFrom(e.target.value)} />
      </label>
      <label>
        Place id (to), optional
        <input inputMode="numeric" value={to} onChange={(e) => setTo(e.target.value)} />
      </label>
      <label>
        ISK you receive
        <input inputMode="decimal" value={iskIn} onChange={(e) => setIskIn(e.target.value)} />
      </label>
      <label>
        ISK you pay
        <input inputMode="decimal" value={iskOut} onChange={(e) => setIskOut(e.target.value)} />
      </label>
      {kind === "courier" && (
        <>
          <label>
            Collateral ISK
            <input inputMode="decimal" value={collateral} onChange={(e) => setCollateral(e.target.value)} />
          </label>
          <label>
            Volume (m³)
            <input inputMode="decimal" value={volume} onChange={(e) => setVolume(e.target.value)} />
          </label>
        </>
      )}
      <label>
        Deadline (UTC date), optional
        <input type="date" value={due} onChange={(e) => setDue(e.target.value)} />
      </label>
      {kind === "item_exchange" &&
        items.map((row, i) => (
          <fieldset key={i} className="obligation-item">
            <legend>{`Item ${i + 1}`}</legend>
            <label>
              {`Item type id ${i + 1}`}
              <input inputMode="numeric" value={row.type} onChange={(e) => setItem(i, { type: e.target.value })} />
            </label>
            <label>
              {`Quantity ${i + 1}`}
              <input inputMode="numeric" value={row.quantity} onChange={(e) => setItem(i, { quantity: e.target.value })} />
            </label>
            <label>
              {`Direction ${i + 1}`}
              <select value={row.give ? "give" : "receive"} onChange={(e) => setItem(i, { give: e.target.value === "give" })}>
                <option value="give">You give it</option>
                <option value="receive">You receive it</option>
              </select>
            </label>
            {items.length > 1 && (
              <Button aria-label={`Remove item ${i + 1}`} onClick={() => setItems((rows) => rows.filter((_, n) => n !== i))}>
                Remove item
              </Button>
            )}
          </fieldset>
        ))}
      {kind === "item_exchange" && items.length < MAX_ITEMS && (
        <Button onClick={() => setItems((rows) => [...rows, { type: "", quantity: "", give: true }])}>Add item</Button>
      )}
      <Button type="submit" variant="primary" disabled={busy}>
        Add obligation
      </Button>
      {error && (
        <p role="alert" className="field-error">
          {error}
        </p>
      )}
    </form>
  );
}
