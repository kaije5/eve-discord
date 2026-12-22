import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useCallback, useEffect, useState, type FormEvent, type Ref } from "react";
import { Button, DataTable, Notice, StatusChip } from "./components";
import { EnsureQueryClient } from "./queryClient";
import {
  addManual,
  clearAlias,
  clearFloor,
  deleteManual,
  fetchStock,
  setAlias,
  setFloor,
  updateManual,
  type Me,
  type Stock,
  type StockChange,
  type StockLine,
  type StockResult,
} from "./api";

/** The server accepts quantities up to the largest signed 32-bit integer. */
const MAX_QUANTITY = 2_147_483_647;
const MAX_ALIAS = 60;

const number = new Intl.NumberFormat("en-US");
const date = (ms: string | null) => {
  if (ms === null) return null;
  const d = new Date(Number(ms));
  return Number.isNaN(d.getTime()) ? null : d.toISOString().slice(0, 16).replace("T", " ") + " UTC";
};

/** A whole number within bounds, or `null`. Empty and fractional input are both refused. */
function whole(text: string, min: number, max: number): number | null {
  if (!/^\d+$/.test(text.trim())) return null;
  const n = Number(text.trim());
  return Number.isSafeInteger(n) && n >= min && n <= max ? n : null;
}

const itemName = (line: { type_name: string | null; type_id: number }) =>
  line.type_name ?? `Type ${line.type_id}`;

function placeName(line: StockLine): string {
  if (line.location_label) return line.location_label;
  if (line.location_class === "missing") return `Unknown place ${line.location_id}`;
  if (line.location_class === "solar_system") return `System ${line.location_id}`;
  return `Place ${line.location_id}`;
}

/** Everything the console excludes from the usable count, in one figure. */
const excluded = (l: StockLine) => l.assembled + l.fitted + l.hold + l.non_transferable;

function change(value: number | null) {
  if (value === null || value === 0) return null;
  return (
    <span className="muted">
      {" "}
      ({value > 0 ? "+" : "−"}
      {number.format(Math.abs(value))})
    </span>
  );
}

/**
 * The stock view. When rendered as a dedicated page (`asPage`), renders an `<h1>` and explains
 * when the inventory module is turned off; as an embedded panel, returns `null` when off.
 */
export function StockPanel(props: {
  me: Me;
  onExpired: () => void;
  asPage?: boolean;
  headingRef?: Ref<HTMLHeadingElement>;
  activeCharacterId?: string | null;
}) {
  return (
    <EnsureQueryClient>
      <StockPanelInner {...props} />
    </EnsureQueryClient>
  );
}

function StockPanelInner({
  me,
  onExpired,
  asPage = false,
  headingRef,
  activeCharacterId,
}: {
  me: Me;
  onExpired: () => void;
  asPage?: boolean;
  headingRef?: Ref<HTMLHeadingElement>;
  activeCharacterId?: string | null;
}) {
  const queryClient = useQueryClient();
  const moduleOff = me.modules?.inventory === false;
  const query = useQuery<StockResult>({
    queryKey: ["stock", me.workspace.id],
    queryFn: fetchStock,
    enabled: !moduleOff,
  });
  const [problem, setProblem] = useState<string | null>(null);
  const [onlySelected, setOnlySelected] = useState(false);

  useEffect(() => {
    if (query.data?.kind === "signed-out") onExpired();
  }, [query.data, onExpired]);

  const reload = useCallback(async () => {
    await queryClient.invalidateQueries({ queryKey: ["stock", me.workspace.id] });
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
      setProblem("That entry changed or already exists. The list is up to date now; try again.");
      await reload();
    } else setProblem("Could not save. Check your connection and try again.");
    return false;
  };

  const Heading = asPage ? "h1" : "h2";

  if (moduleOff || query.data?.kind === "off") {
    if (!asPage) return null;
    return (
      <section aria-labelledby="stock-heading" className="page stock">
        <Heading id="stock-heading" ref={headingRef} tabIndex={asPage ? -1 : undefined}>
          Stock
        </Heading>
        <Notice role="status" tone="caution">
          Stock is turned off on this server.
        </Notice>
      </section>
    );
  }
  if (query.isPending) {
    return asPage ? (
      <section aria-labelledby="stock-heading" className="page stock">
        <Heading id="stock-heading" ref={headingRef} tabIndex={-1}>
          Stock
        </Heading>
        <p className="muted" role="status">
          Loading stock…
        </p>
      </section>
    ) : (
      <p className="muted" role="status">
        Loading stock…
      </p>
    );
  }
  const result = query.data;
  if (!result || result.kind === "signed-out") return null;
  if (result.kind === "unavailable") {
    return asPage ? (
      <section aria-labelledby="stock-heading" className="page stock">
        <Heading id="stock-heading" ref={headingRef} tabIndex={-1}>
          Stock
        </Heading>
        <Notice role="alert" tone="caution">
          Stock is unavailable right now. Reload the page to try again.
        </Notice>
      </section>
    ) : (
      <Notice role="alert" tone="caution">
        Stock is unavailable right now. Reload the page to try again.
      </Notice>
    );
  }
  const { stock } = result;
  const csrf = me.csrf_token;
  const nameOf = (id: string) => me.characters.find((c) => c.id === id)?.name ?? `Character ${id}`;
  const selectedName = activeCharacterId ? nameOf(activeCharacterId) : null;
  const visibleLines =
    onlySelected && activeCharacterId
      ? stock.lines.filter((l) => l.character_id === activeCharacterId || l.source === "manual")
      : stock.lines;
  const namable = [
    ...new Map(
      stock.lines
        .filter((l) => l.location_class === "other" || l.location_class === "missing" || l.has_alias)
        .map((l) => [l.location_id, l] as const),
    ).values(),
  ];

  // Holds made earlier still reduce what is available after new ones are switched off, so they
  // stay visible: a row with a hold or a shortfall always explains itself.
  const showReserved = stock.reservations_enabled || stock.lines.some((l) => l.reserved > 0 || l.deficit > 0);

  return (
    <section aria-labelledby="stock-heading" className={asPage ? "page stock" : "stock"}>
      <Heading id="stock-heading" ref={headingRef} tabIndex={asPage ? -1 : undefined}>
        Stock
      </Heading>
      {problem && (
        <Notice role="alert" tone="problem">
          {problem}
        </Notice>
      )}
      <Freshness stock={stock} nameOf={nameOf} />
      {asPage && selectedName && me.characters.length > 1 && stock.lines.length > 0 && (
        <div className="filter-bar" role="group" aria-label="Character filter">
          <Button
            variant={!onlySelected ? "primary" : "secondary"}
            aria-pressed={!onlySelected}
            onClick={() => setOnlySelected(false)}
          >
            All characters
          </Button>
          <Button
            variant={onlySelected ? "primary" : "secondary"}
            aria-pressed={onlySelected}
            onClick={() => setOnlySelected(true)}
          >
            {selectedName} + manual
          </Button>
        </div>
      )}
      {stock.lines.length === 0 ? (
        <p className="muted">
          No stock yet. Connect asset access under EVE permissions in Settings to read your hangars, or add a
          manual entry below.
        </p>
      ) : (
        <DataTable
          caption="Stock by place and item"
          scrollable
          searchable={asPage}
          searchPlaceholder="Filter items, places, or characters…"
          pageSize={asPage ? 25 : undefined}
          rows={visibleLines}
          rowKey={(l) => `${l.source}:${l.character_id ?? ""}:${l.location_id}:${l.type_id}`}
          columns={[
            {
              header: "Item",
              sortValue: (l) => itemName(l),
              cell: (l) => itemName(l),
            },
            {
              header: "Whose",
              sortValue: (l) => (l.source === "manual" || l.character_id === null ? "Manual" : nameOf(l.character_id)),
              cell: (l) =>
                l.source === "manual" || l.character_id === null ? (
                  <StatusChip>Manual</StatusChip>
                ) : (
                  nameOf(l.character_id)
                ),
            },
            {
              header: "Place",
              sortValue: (l) => placeName(l),
              cell: (l) => (
                <>
                  {placeName(l)}
                  {l.location_class === "missing" && l.unresolved === 0 && (
                    <> <StatusChip tone="caution">Unresolved</StatusChip></>
                  )}
                </>
              ),
            },
            {
              header: "In stock",
              numeric: true,
              sortValue: (l) => l.eligible,
              cell: (l) => (
                <>
                  {number.format(l.eligible)}
                  {change(l.eligible_change)}
                </>
              ),
            },
            {
              header: "Available",
              numeric: true,
              sortValue: (l) => l.available,
              cell: (l) => number.format(l.available),
            },
            ...(showReserved
              ? [
                  {
                    header: "Reserved",
                    numeric: true,
                    sortValue: (l: StockLine) => l.reserved,
                    cell: (l: StockLine) => (
                      <>
                        {number.format(l.reserved)}
                        {l.deficit > 0 && (
                          <> <StatusChip tone="problem">{`Short by ${number.format(l.deficit)}`}</StatusChip></>
                        )}
                      </>
                    ),
                  },
                ]
              : []),
            {
              header: "Not counted",
              numeric: true,
              sortValue: (l) => excluded(l) + l.unresolved,
              cell: (l) => {
                const count = excluded(l);
                if (l.unresolved === 0) return number.format(count);
                return (
                  <>
                    {count > 0 && <>{number.format(count)} </>}
                    <StatusChip tone="caution">{`${number.format(l.unresolved)} unresolved`}</StatusChip>
                  </>
                );
              },
            },
          ]}
        />
      )}
      <p className="muted">
        “Not counted” is stock that is an assembled ship or container, fitted, in a ship hold, or in a
        place that cannot be used. “Unresolved” is stock whose place could not be worked out from the
        asset list.
      </p>

      {namable.length > 0 && (
        <>
          <h3>Place names</h3>
          <p className="muted">
            Structures cannot be named without more access, so give them a private name. Only you can
            see it.
          </p>
          <ul className="stock-list">
            {namable.map((l) => (
              <AliasRow
                key={l.location_id}
                line={l}
                onSave={(alias) => run(setAlias(l.location_id, alias, csrf))}
                onClear={() => run(clearAlias(l.location_id, csrf))}
              />
            ))}
          </ul>
        </>
      )}

      <h3>Manual stock</h3>
      {stock.manual.length > 0 && (
        <ul className="stock-list">
          {stock.manual.map((m) => (
            <ManualRow
              key={`${m.id}:${m.version}`}
              entry={m}
              onSave={(quantity) => run(updateManual(m.id, quantity, m.version, csrf))}
              onDelete={() => run(deleteManual(m.id, m.version, csrf))}
            />
          ))}
        </ul>
      )}
      <ManualForm onAdd={(location, type, quantity) => run(addManual(location, type, quantity, csrf))} />

      <h3>Keep back</h3>
      <p className="muted">
        A floor holds back that many units of an item from what counts as available.
      </p>
      {stock.floors.length > 0 && (
        <ul className="stock-list">
          {stock.floors.map((f) => (
            <li key={f.type_id}>
              <span>
                {itemName(f)}: <span className="figure">{number.format(f.quantity)}</span>
              </span>
              <Button aria-label={`Remove floor for ${itemName(f)}`} onClick={() => void run(clearFloor(f.type_id, csrf))}>
                Remove
              </Button>
            </li>
          ))}
        </ul>
      )}
      <FloorForm onSet={(type, quantity) => run(setFloor(type, quantity, csrf))} />
    </section>
  );
}

function Freshness({ stock, nameOf }: { stock: Stock; nameOf: (id: string) => string }) {
  if (stock.snapshots.length === 0) {
    return stock.lines.some((l) => l.source === "character") ? null : (
      <p className="muted">Assets have not been read yet.</p>
    );
  }
  return (
    <ul className="stock-fresh">
      {stock.snapshots.map((s) => (
        <li key={s.character_id}>
          {nameOf(s.character_id)}: assets read {date(s.observed_at_unix_ms ?? s.committed_at_unix_ms) ?? "at an unknown time"}
          {s.skipped_invalid > 0 && (
            <> <StatusChip tone="caution">{`${number.format(s.skipped_invalid)} rows skipped`}</StatusChip></>
          )}
        </li>
      ))}
    </ul>
  );
}

function AliasRow(props: {
  line: StockLine;
  onSave: (alias: string) => Promise<boolean>;
  onClear: () => Promise<boolean>;
}) {
  const [text, setText] = useState(props.line.has_alias ? (props.line.location_label ?? "") : "");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const id = `alias-${props.line.location_id}`;
  const save = async (event: FormEvent) => {
    event.preventDefault();
    const alias = text.trim();
    if (alias.length === 0 || alias.length > MAX_ALIAS) {
      setError(`Enter a name of 1 to ${MAX_ALIAS} characters.`);
      return;
    }
    setError(null);
    setBusy(true);
    await props.onSave(alias);
    setBusy(false);
  };
  return (
    <li>
      <form onSubmit={(e) => void save(e)} className="stock-form" noValidate>
        <label htmlFor={id}>Name for place {props.line.location_id}</label>
        <input id={id} value={text} maxLength={MAX_ALIAS * 2} onChange={(e) => setText(e.target.value)} aria-invalid={error !== null} aria-describedby={error ? `${id}-error` : undefined} />
        <Button type="submit" variant="primary" disabled={busy}>
          Save name
        </Button>
        {props.line.has_alias && (
          <Button
            disabled={busy}
            aria-label={`Remove name for place ${props.line.location_id}`}
            onClick={() => {
              setBusy(true);
              void props.onClear().then(() => setBusy(false));
            }}
          >
            Remove name
          </Button>
        )}
        {error && (
          <p id={`${id}-error`} role="alert" className="field-error">
            {error}
          </p>
        )}
      </form>
    </li>
  );
}

function ManualRow(props: {
  entry: Stock["manual"][number];
  onSave: (quantity: number) => Promise<boolean>;
  onDelete: () => Promise<boolean>;
}) {
  const { entry } = props;
  const [text, setText] = useState(String(entry.quantity));
  const [confirming, setConfirming] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const name = itemName(entry);
  const id = `manual-${entry.id}`;
  const save = async (event: FormEvent) => {
    event.preventDefault();
    const quantity = whole(text, 1, MAX_QUANTITY);
    if (quantity === null) {
      setError(`Enter a whole number from 1 to ${number.format(MAX_QUANTITY)}.`);
      return;
    }
    setError(null);
    setBusy(true);
    await props.onSave(quantity);
    setBusy(false);
  };
  return (
    <li>
      <p>
        <strong>{name}</strong> at {entry.location_label ?? `place ${entry.location_id}`}
        <span className="muted"> · set by {entry.author} {date(entry.updated_at_unix_ms) ?? ""}</span>
      </p>
      <form onSubmit={(e) => void save(e)} className="stock-form" noValidate>
        <label htmlFor={id}>Quantity of {name}</label>
        <input id={id} inputMode="numeric" value={text} onChange={(e) => setText(e.target.value)} aria-invalid={error !== null} aria-describedby={error ? `${id}-error` : undefined} />
        <Button type="submit" variant="primary" disabled={busy}>
          Save quantity
        </Button>
        {error && (
          <p id={`${id}-error`} role="alert" className="field-error">
            {error}
          </p>
        )}
      </form>
      {confirming ? (
        <div role="group" aria-label={`Confirm removing ${name}`}>
          <p>Remove this manual entry for {name}?</p>
          <div className="button-row">
            <Button disabled={busy} onClick={() => { setBusy(true); void props.onDelete().then(() => setBusy(false)); }}>
              Yes, remove
            </Button>
            <Button disabled={busy} onClick={() => setConfirming(false)}>
              Cancel
            </Button>
          </div>
        </div>
      ) : (
        <Button aria-label={`Remove manual entry for ${name}`} onClick={() => setConfirming(true)}>
          Remove
        </Button>
      )}
    </li>
  );
}

function ManualForm({ onAdd }: { onAdd: (location: string, type: number, quantity: number) => Promise<boolean> }) {
  const [location, setLocation] = useState("");
  const [type, setType] = useState("");
  const [quantity, setQuantity] = useState("");
  const [error, setError] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const submit = async (event: FormEvent) => {
    event.preventDefault();
    const typeId = whole(type, 1, 4_294_967_295);
    const amount = whole(quantity, 1, MAX_QUANTITY);
    if (!/^\d+$/.test(location.trim()) || location.trim().length > 20) {
      setError("Enter the numeric id of a station or structure.");
      return;
    }
    if (typeId === null) {
      setError("Enter the numeric type id of the item.");
      return;
    }
    if (amount === null) {
      setError(`Enter a whole number from 1 to ${number.format(MAX_QUANTITY)}.`);
      return;
    }
    setError(null);
    setBusy(true);
    const ok = await onAdd(location.trim(), typeId, amount);
    setBusy(false);
    if (ok) {
      setLocation("");
      setType("");
      setQuantity("");
    }
  };
  return (
    <form onSubmit={(e) => void submit(e)} className="stock-form stock-form--add" noValidate aria-label="Add manual stock">
      <label>
        Place id
        <input inputMode="numeric" value={location} onChange={(e) => setLocation(e.target.value)} />
      </label>
      <label>
        Item type id
        <input inputMode="numeric" value={type} onChange={(e) => setType(e.target.value)} />
      </label>
      <label>
        Quantity
        <input inputMode="numeric" value={quantity} onChange={(e) => setQuantity(e.target.value)} />
      </label>
      <Button type="submit" variant="primary" disabled={busy}>
        Add manual stock
      </Button>
      {error && (
        <p role="alert" className="field-error">
          {error}
        </p>
      )}
    </form>
  );
}

function FloorForm({ onSet }: { onSet: (type: number, quantity: number) => Promise<boolean> }) {
  const [type, setType] = useState("");
  const [quantity, setQuantity] = useState("");
  const [error, setError] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const submit = async (event: FormEvent) => {
    event.preventDefault();
    const typeId = whole(type, 1, 4_294_967_295);
    const amount = whole(quantity, 1, MAX_QUANTITY);
    if (typeId === null || amount === null) {
      setError("Enter the numeric type id and a whole quantity of at least 1.");
      return;
    }
    setError(null);
    setBusy(true);
    const ok = await onSet(typeId, amount);
    setBusy(false);
    if (ok) {
      setType("");
      setQuantity("");
    }
  };
  return (
    <form onSubmit={(e) => void submit(e)} className="stock-form stock-form--add" noValidate aria-label="Keep back stock">
      <label>
        Floor item type id
        <input inputMode="numeric" value={type} onChange={(e) => setType(e.target.value)} />
      </label>
      <label>
        Floor quantity
        <input inputMode="numeric" value={quantity} onChange={(e) => setQuantity(e.target.value)} />
      </label>
      <Button type="submit" variant="primary" disabled={busy}>
        Set floor
      </Button>
      {error && (
        <p role="alert" className="field-error">
          {error}
        </p>
      )}
    </form>
  );
}
