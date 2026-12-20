import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useCallback, useEffect, useState, type FormEvent, type Ref } from "react";
import { Button, DataTable, Notice, StatusChip } from "./components";
import { EnsureQueryClient } from "./queryClient";
import {
  addHold,
  addLine,
  allocateTrip,
  cancelTrip,
  confirmLine,
  createTrip,
  fetchTrip,
  fetchTrips,
  removeHold,
  removeLine,
  reportExit,
  resolveLine,
  type LineInput,
  type Me,
  type Trip,
  type TripChange,
  type TripEvent,
  type TripLine,
  type TripPhase,
  type TripsResult,
} from "./api";

const MAX_TEXT = 80;
/** The server accepts quantities up to the largest signed 32-bit integer. */
const MAX_QUANTITY = 2_147_483_647;

const number = new Intl.NumberFormat("en-US");

const PHASE: Record<TripPhase, { word: string; tone: "neutral" | "good" | "caution" | "problem" }> = {
  draft: { word: "Draft", tone: "neutral" },
  allocated: { word: "Allocated", tone: "neutral" },
  partially_picked_up: { word: "Partly collected", tone: "caution" },
  in_transit: { word: "In transit", tone: "caution" },
  partially_delivered: { word: "Partly delivered", tone: "caution" },
  reconciled: { word: "Complete", tone: "good" },
  cancelled: { word: "Cancelled", tone: "neutral" },
};

const EVENT_WORD: Record<TripEvent["kind"], string> = {
  allocated: "Allocated",
  collected: "Collected",
  delivered: "Delivered",
  returned: "Returned",
  lost: "Lost",
  released: "Released",
};

function whole(text: string, min: number, max: number): number | null {
  if (!/^\d+$/.test(text.trim())) return null;
  const n = Number(text.trim());
  return Number.isSafeInteger(n) && n >= min && n <= max ? n : null;
}

/** Micro cubic metres to a readable "m³" figure with at most two decimals. */
function m3(micro: string): string {
  try {
    const value = BigInt(micro);
    const hundredths = (value + BigInt(5_000)) / BigInt(10_000);
    const whole_ = hundredths / BigInt(100);
    const frac = hundredths % BigInt(100);
    const text = frac === BigInt(0) ? "" : `.${frac.toString().padStart(2, "0")}`.replace(/0$/, "");
    return `${number.format(Number(whole_))}${text} m³`;
  } catch {
    return "unknown";
  }
}

const stamp = (ms: string) => {
  const d = new Date(Number(ms));
  return Number.isNaN(d.getTime()) ? "unknown time" : d.toISOString().slice(0, 16).replace("T", " ") + " UTC";
};

const itemName = (l: { type_name: string | null; type_id: number }) => l.type_name ?? `Type ${l.type_id}`;

/** What a failed change says. `null` means the page already handled it (reload or sign-out). */
function words(change: TripChange): string | null {
  switch (change.kind) {
    case "rejected":
    case "blocked":
      return change.message;
    case "does_not_fit":
      return `Only ${number.format(change.fits)} fit in that hold on this leg.`;
    case "insufficient":
      return `Only ${number.format(change.available)} are available at that place.`;
    case "paused":
      return "Dispatch is paused. New trips, lines and allocations are switched off.";
    case "failed":
      return "Could not save. Check your connection and try again.";
    default:
      return null;
  }
}

/**
 * The trips view. When rendered as a dedicated page (`asPage`), renders an `<h1>` and explains
 * when the logistics module is turned off; as an embedded panel, returns `null` when off.
 */
export function TripsPanel(props: {
  me: Me;
  onExpired: () => void;
  asPage?: boolean;
  headingRef?: Ref<HTMLHeadingElement>;
}) {
  return (
    <EnsureQueryClient>
      <TripsPanelInner {...props} />
    </EnsureQueryClient>
  );
}

function TripsPanelInner({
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
  const moduleOff = me.modules?.logistics === false;
  const query = useQuery<TripsResult>({
    queryKey: ["trips", me.workspace.id],
    queryFn: async () => {
      const next = await fetchTrips();
      if (next.kind === "unavailable") {
        // A refresh that fails must not hide trips already on screen.
        const prev = queryClient.getQueryData<TripsResult>(["trips", me.workspace.id]);
        if (prev?.kind === "ok") return prev;
      }
      return next;
    },
    enabled: !moduleOff,
  });
  const [trip, setTrip] = useState<Trip | null>(null);
  const [problem, setProblem] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const csrf = me.csrf_token;

  useEffect(() => {
    if (query.data?.kind === "signed-out") onExpired();
  }, [query.data, onExpired]);

  const reloadList = useCallback(async () => {
    await queryClient.invalidateQueries({ queryKey: ["trips", me.workspace.id] });
  }, [queryClient, me.workspace.id]);

  const open = useCallback(
    async (id: string) => {
      setProblem(null);
      const result = await fetchTrip(id);
      if (result.kind === "ok") setTrip(result.trip);
      else if (result.kind === "signed-out") onExpired();
      else if (result.kind === "not-found") {
        setTrip(null);
        setProblem("That trip no longer exists.");
        await reloadList();
      } else setProblem("Could not load the trip. Try again.");
    },
    [onExpired, reloadList],
  );

  /** Runs a change and shows what the server now holds. Returns whether it worked. */
  const run = async (change: Promise<TripChange>): Promise<boolean> => {
    setProblem(null);
    setBusy(true);
    try {
      const outcome = await change;
      if (outcome.kind === "ok") {
        setTrip(outcome.trip);
        void reloadList();
        return true;
      }
      if (outcome.kind === "expired") onExpired();
      else if (outcome.kind === "conflict") {
        if (trip) await open(trip.id);
        setProblem("This trip changed since you opened it, here or in Discord. It is up to date now; check and try again.");
        void reloadList();
      } else setProblem(words(outcome));
      return false;
    } finally {
      setBusy(false);
    }
  };

  const Heading = asPage ? "h1" : "h2";

  if (moduleOff || query.data?.kind === "off") {
    if (!asPage) return null;
    return (
      <section aria-labelledby="trips-heading" className="page trips">
        <Heading id="trips-heading" ref={headingRef} tabIndex={-1}>
          Trips
        </Heading>
        <Notice role="status" tone="caution">
          Trips are turned off on this server.
        </Notice>
      </section>
    );
  }
  if (query.isPending) {
    return asPage ? (
      <section aria-labelledby="trips-heading" className="page trips">
        <Heading id="trips-heading" ref={headingRef} tabIndex={-1}>
          Trips
        </Heading>
        <p className="muted" role="status">
          Loading trips…
        </p>
      </section>
    ) : (
      <p className="muted" role="status">
        Loading trips…
      </p>
    );
  }
  const result = query.data;
  if (!result || result.kind === "signed-out") return null;
  if (result.kind === "unavailable") {
    return asPage ? (
      <section aria-labelledby="trips-heading" className="page trips">
        <Heading id="trips-heading" ref={headingRef} tabIndex={-1}>
          Trips
        </Heading>
        <Notice role="alert" tone="caution">
          Trips are unavailable right now. Reload the page to try again.
        </Notice>
      </section>
    ) : (
      <Notice role="alert" tone="caution">
        Trips are unavailable right now. Reload the page to try again.
      </Notice>
    );
  }

  return (
    <section aria-labelledby="trips-heading" className={asPage ? "page trips" : "trips"}>
      <Heading id="trips-heading" ref={headingRef} tabIndex={asPage ? -1 : undefined}>
        Trips
      </Heading>
      {problem && (
        <Notice role="alert" tone="problem">
          {problem}
        </Notice>
      )}
      {trip ? (
        <TripDetail
          trip={trip}
          characters={me.characters}
          csrf={csrf}
          busy={busy}
          run={run}
          onBack={() => {
            setTrip(null);
            setProblem(null);
            void reloadList();
          }}
        />
      ) : (
        <>
          {result.trips.length === 0 ? (
            <p className="muted">
              No trips yet. A trip plans what to take out, what to bring back and who holds it on the way.
            </p>
          ) : (
            <ul className="stock-list">
              {result.trips.map((t) => (
                <li key={t.id}>
                  <Button aria-label={`${t.name}, ${PHASE[t.phase]?.word ?? t.phase}`} onClick={() => void open(t.id)}>
                    {t.name}
                  </Button>
                  <span>
                    <StatusChip tone={PHASE[t.phase]?.tone ?? "neutral"}>{PHASE[t.phase]?.word ?? t.phase}</StatusChip>
                    {t.to_collect > 0 && <span className="muted"> {number.format(t.to_collect)} to collect</span>}
                    {t.in_custody > 0 && <span className="muted"> {number.format(t.in_custody)} in custody</span>}
                  </span>
                </li>
              ))}
            </ul>
          )}
          <NewTripForm
            busy={busy}
            onCreate={(name, from, to) => run(createTrip(name, from, to, csrf))}
          />
        </>
      )}
    </section>
  );
}

function NewTripForm(props: { busy: boolean; onCreate: (name: string, from: string, to: string) => Promise<boolean> }) {
  const [name, setName] = useState("");
  const [from, setFrom] = useState("");
  const [to, setTo] = useState("");
  const [error, setError] = useState<string | null>(null);
  const submit = async (event: FormEvent) => {
    event.preventDefault();
    const fields = [name, from, to].map((s) => s.trim());
    if (fields.some((s) => s.length === 0 || s.length > MAX_TEXT)) {
      setError(`Fill in all three fields, each at most ${MAX_TEXT} characters.`);
      return;
    }
    setError(null);
    await props.onCreate(fields[0] ?? "", fields[1] ?? "", fields[2] ?? "");
  };
  return (
    <form aria-label="New trip" className="stock-form" onSubmit={(e) => void submit(e)} noValidate>
      <label>
        Name
        <input value={name} onChange={(e) => setName(e.target.value)} maxLength={MAX_TEXT * 2} />
      </label>
      <label>
        From
        <input value={from} onChange={(e) => setFrom(e.target.value)} maxLength={MAX_TEXT * 2} />
      </label>
      <label>
        To
        <input value={to} onChange={(e) => setTo(e.target.value)} maxLength={MAX_TEXT * 2} />
      </label>
      <Button type="submit" variant="primary" disabled={props.busy}>
        Create trip
      </Button>
      {error && (
        <p role="alert" className="field-error">
          {error}
        </p>
      )}
    </form>
  );
}

type Run = (change: Promise<TripChange>) => Promise<boolean>;

function TripDetail(props: { trip: Trip; characters: Me["characters"]; csrf: string; busy: boolean; run: Run; onBack: () => void }) {
  const { trip, csrf, busy, run } = props;
  const phase = PHASE[trip.phase] ?? { word: trip.phase, tone: "neutral" as const };
  const live = trip.phase !== "cancelled" && trip.phase !== "reconciled";
  const canPlan = live && trip.dispatch_enabled;
  const outbound = trip.lines.filter((l) => l.leg === "outbound");
  const back = trip.lines.filter((l) => l.leg === "return");
  const unallocated = outbound.some((l) => !l.allocated);
  const holdName = (id: string) => trip.holds.find((h) => h.id === id)?.name ?? "Unknown hold";
  const [confirmCancel, setConfirmCancel] = useState(false);

  return (
    <div className="trip">
      <p>
        <Button onClick={props.onBack}>All trips</Button>
      </p>
      <h3>{trip.name}</h3>
      <p>
        <StatusChip tone={phase.tone}>{phase.word}</StatusChip>{" "}
        <span className="muted">
          {trip.origin} to {trip.destination}
          {trip.outbound.gate_jumps !== null && ` · ${trip.outbound.gate_jumps} jumps out`}
          {trip.outbound.wormhole_crossings ? ` · ${trip.outbound.wormhole_crossings} wormhole crossings out` : ""}
        </span>
      </p>
      {!trip.dispatch_enabled && (
        <Notice role="status" tone="caution">
          Dispatch is paused. The manifest and custody history stay, and goods already collected can still be
          delivered, returned or marked lost. New trips, lines and allocations are switched off.
        </Notice>
      )}
      {trip.custody_open && (
        <Notice role="status" tone="caution">
          Goods from this trip are still in your custody. Deliver, return or mark them lost to close it.
        </Notice>
      )}

      <ExitSection trip={trip} csrf={csrf} busy={busy} run={run} />

      <h4>Holds</h4>
      <HoldsSection trip={trip} csrf={csrf} busy={busy} run={run} canPlan={canPlan} />

      <h4>Outbound manifest</h4>
      {outbound.length === 0 ? (
        <p className="muted">Nothing is going out yet.</p>
      ) : (
        <DataTable
          caption="Outbound manifest"
          scrollable
          rows={outbound}
          rowKey={(l) => l.id}
          columns={[
            { header: "Item", sortValue: (l) => itemName(l), cell: (l) => itemName(l) },
            { header: "Quantity", numeric: true, sortValue: (l) => l.quantity, cell: (l) => number.format(l.quantity) },
            { header: "Hold", sortValue: (l) => holdName(l.hold_id), cell: (l) => holdName(l.hold_id) },
            {
              header: "Place",
              sortValue: (l) => (l.source ? `${l.source.kind === "manual" ? "Manual " : ""}place ${l.source.location_id}` : "-"),
              cell: (l) => (l.source ? `${l.source.kind === "manual" ? "Manual " : ""}place ${l.source.location_id}` : "-"),
            },
            { header: "Collected", numeric: true, sortValue: (l) => l.collected, cell: (l) => number.format(l.collected) },
            { header: "Delivered", numeric: true, sortValue: (l) => l.delivered, cell: (l) => number.format(l.delivered) },
            {
              header: "Next step",
              cell: (l) => <LineActions line={l} csrf={csrf} busy={busy} run={run} trip={trip} canPlan={canPlan} />,
            },
          ]}
        />
      )}
      {canPlan && (
        <AddLineForm trip={trip} characters={props.characters} leg="outbound" csrf={csrf} busy={busy} run={run} />
      )}
      {canPlan && outbound.length > 0 && unallocated && (
        <p>
          <Button variant="primary" disabled={busy} onClick={() => void run(allocateTrip(trip, csrf))}>
            Reserve stock for this trip
          </Button>
        </p>
      )}

      <ShoppingList lines={back} trip={trip} csrf={csrf} busy={busy} run={run} canPlan={canPlan} />

      <h4>Custody history</h4>
      {trip.history.length === 0 ? (
        <p className="muted">Nothing has moved yet.</p>
      ) : (
        <DataTable
          caption="Custody history"
          scrollable
          rows={trip.history.map((e, i) => ({ e, i }))}
          rowKey={({ i }) => String(i)}
          columns={[
            { header: "When", sortValue: ({ e }) => Number(e.at_unix_ms), cell: ({ e }) => stamp(e.at_unix_ms) },
            { header: "Step", sortValue: ({ e }) => EVENT_WORD[e.kind], cell: ({ e }) => EVENT_WORD[e.kind] },
            {
              header: "Item",
              sortValue: ({ e }) => {
                const line = trip.lines.find((l) => l.type_id === e.type_id);
                return line ? itemName(line) : `Type ${e.type_id}`;
              },
              cell: ({ e }) => {
                const line = trip.lines.find((l) => l.type_id === e.type_id);
                return line ? itemName(line) : `Type ${e.type_id}`;
              },
            },
            { header: "Units", numeric: true, sortValue: ({ e }) => e.quantity, cell: ({ e }) => number.format(e.quantity) },
            { header: "Total after", numeric: true, sortValue: ({ e }) => e.total_after, cell: ({ e }) => number.format(e.total_after) },
            { header: "Via", sortValue: ({ e }) => (e.channel === "discord" ? "Discord" : "Web"), cell: ({ e }) => (e.channel === "discord" ? "Discord" : "Web") },
          ]}
        />
      )}

      {live && (
        <div className="actions">
          {confirmCancel ? (
            <>
              <p>
                Cancel this trip? Stock reserved but not yet collected is released. Goods already collected stay in
                your custody until you deliver, return or mark them lost.
              </p>
              <Button
                variant="primary"
                disabled={busy}
                onClick={() =>
                  void run(cancelTrip(trip, csrf)).then(() => setConfirmCancel(false))
                }
              >
                Yes, cancel trip
              </Button>{" "}
              <Button disabled={busy} onClick={() => setConfirmCancel(false)}>
                Keep trip
              </Button>
            </>
          ) : (
            <Button disabled={busy} onClick={() => setConfirmCancel(true)}>
              Cancel trip
            </Button>
          )}
        </div>
      )}
    </div>
  );
}

function ExitSection(props: { trip: Trip; csrf: string; busy: boolean; run: Run }) {
  const { trip, csrf, busy, run } = props;
  const [label, setLabel] = useState("");
  const [kind, setKind] = useState<"gate" | "wormhole">("wormhole");
  const [error, setError] = useState<string | null>(null);
  const live = trip.phase !== "cancelled" && trip.phase !== "reconciled";
  const submit = async (event: FormEvent) => {
    event.preventDefault();
    const text = label.trim();
    if (text.length === 0 || text.length > MAX_TEXT) {
      setError(`Name the exit system in 1 to ${MAX_TEXT} characters.`);
      return;
    }
    setError(null);
    if (await run(reportExit(trip, text, kind, csrf))) setLabel("");
  };
  return (
    <>
      <h4>Exit</h4>
      {trip.exit ? (
        <p>
          {trip.exit.label} ({trip.exit.kind}), reported {stamp(trip.exit.reported_at_unix_ms)}{" "}
          <StatusChip tone={trip.exit.state === "stale" ? "caution" : "good"}>
            {trip.exit.state === "stale" ? "Stale" : "Fresh"}
          </StatusChip>
        </p>
      ) : (
        <p className="muted">No exit has been reported.</p>
      )}
      {trip.exit?.state === "stale" && (
        <Notice role="status" tone="caution">
          This exit report is stale. A route through a wormhole needs a new report before stock is reserved or
          collected.
        </Notice>
      )}
      {live && (
        <form aria-label="Report exit" className="stock-form" onSubmit={(e) => void submit(e)} noValidate>
          <label>
            Exit system
            <input value={label} onChange={(e) => setLabel(e.target.value)} maxLength={MAX_TEXT * 2} />
          </label>
          <label>
            Kind
            <select value={kind} onChange={(e) => setKind(e.target.value === "gate" ? "gate" : "wormhole")}>
              <option value="wormhole">Wormhole</option>
              <option value="gate">Gate</option>
            </select>
          </label>
          <Button type="submit" disabled={busy}>
            Report exit
          </Button>
          {error && (
            <p role="alert" className="field-error">
              {error}
            </p>
          )}
        </form>
      )}
    </>
  );
}

function HoldsSection(props: { trip: Trip; csrf: string; busy: boolean; run: Run; canPlan: boolean }) {
  const { trip, csrf, busy, run, canPlan } = props;
  const [name, setName] = useState("");
  const [capacity, setCapacity] = useState("");
  const [accepted, setAccepted] = useState("");
  const [error, setError] = useState<string | null>(null);
  const submit = async (event: FormEvent) => {
    event.preventDefault();
    const label = name.trim();
    if (label.length === 0 || label.length > MAX_TEXT || !/^\d{1,15}(\.\d{1,6})?$/.test(capacity.trim())) {
      setError("Give the hold a name and a capacity in m³, for example 12000 or 350.5.");
      return;
    }
    let types: number[] | null = null;
    if (accepted.trim().length > 0) {
      const parsed = accepted.split(",").map((part) => whole(part, 1, MAX_QUANTITY));
      if (parsed.some((n) => n === null)) {
        setError("List the accepted item type ids separated by commas, or leave it empty for a general hold.");
        return;
      }
      types = parsed as number[];
    }
    setError(null);
    if (await run(addHold(trip, { name: label, capacity_m3: capacity.trim(), accepted: types }, csrf))) {
      setName("");
      setCapacity("");
      setAccepted("");
    }
  };
  return (
    <>
      {trip.holds.length === 0 ? (
        <p className="muted">No holds yet. Add the cargo holds of the ships you will fly.</p>
      ) : (
        <DataTable
          caption="Holds"
          scrollable
          rows={trip.holds}
          rowKey={(h) => h.id}
          columns={[
            { header: "Hold", cell: (h) => h.name },
            { header: "Accepts", cell: (h) => (h.accepted ? `${h.accepted.length} item types` : "Anything") },
            { header: "Capacity", numeric: true, cell: (h) => m3(h.capacity_micro_m3) },
            { header: "Out", numeric: true, cell: (h) => m3(h.used_outbound_micro_m3) },
            { header: "Back", numeric: true, cell: (h) => m3(h.used_return_micro_m3) },
            {
              header: "Remove",
              cell: (h) =>
                canPlan ? (
                  <Button
                    aria-label={`Remove hold ${h.name}`}
                    disabled={busy}
                    onClick={() => void run(removeHold(trip, h.id, csrf))}
                  >
                    Remove
                  </Button>
                ) : null,
            },
          ]}
        />
      )}
      {canPlan && (
        <form aria-label="Add hold" className="stock-form" onSubmit={(e) => void submit(e)} noValidate>
          <label>
            Hold name
            <input value={name} onChange={(e) => setName(e.target.value)} maxLength={MAX_TEXT * 2} />
          </label>
          <label>
            Capacity (m³)
            <input value={capacity} inputMode="decimal" onChange={(e) => setCapacity(e.target.value)} />
          </label>
          <label>
            Only these item type ids (optional)
            <input value={accepted} onChange={(e) => setAccepted(e.target.value)} />
          </label>
          <Button type="submit" disabled={busy}>
            Add hold
          </Button>
          {error && (
            <p role="alert" className="field-error">
              {error}
            </p>
          )}
        </form>
      )}
    </>
  );
}

function AddLineForm(props: { trip: Trip; leg: "outbound" | "return"; characters?: Me["characters"]; csrf: string; busy: boolean; run: Run }) {
  const { trip, leg, csrf, busy, run } = props;
  const [hold, setHold] = useState("");
  const [type, setType] = useState("");
  const [quantity, setQuantity] = useState("");
  const [place, setPlace] = useState("");
  const [sourceKind, setSourceKind] = useState<"manual" | "character">("manual");
  const [character, setCharacter] = useState("");
  const characters = props.characters ?? [];
  const characterId = characters.find((entry) => entry.id === character)?.id ?? characters[0]?.id;
  const [reference, setReference] = useState("");
  const [error, setError] = useState<string | null>(null);
  const title = leg === "outbound" ? "Add outbound line" : "Add return line";
  const holdId = hold || trip.holds[0]?.id || "";
  if (trip.holds.length === 0) {
    return <p className="muted">Add a hold before adding lines.</p>;
  }
  const submit = async (event: FormEvent) => {
    event.preventDefault();
    const typeId = whole(type, 1, MAX_QUANTITY);
    const count = whole(quantity, 1, MAX_QUANTITY);
    const placeId = place.trim();
    const validPlace = /^\d{1,19}$/.test(placeId) && BigInt(placeId) > BigInt(0) && BigInt(placeId) <= BigInt("9223372036854775807");
    if (typeId === null || count === null || (leg === "outbound" && !validPlace)) {
      setError(
        leg === "outbound"
          ? "Enter whole numbers for the item type id, the quantity and the place id."
          : "Enter whole numbers for the item type id and the quantity.",
      );
      return;
    }
    let source: LineInput["source"] = null;
    if (leg === "outbound") {
      if (sourceKind === "character") {
        if (!characterId) {
          setError("Choose a linked character.");
          return;
        }
        source = { kind: "character", character_id: characterId, location_id: placeId };
      } else {
        source = { kind: "manual", character_id: null, location_id: placeId };
      }
    }
    setError(null);
    const ok = await run(
      addLine(
        trip,
        {
          leg,
          hold_id: holdId,
          type_id: typeId,
          quantity: count,
          source,
          requirement_ref: reference.trim() || "manual",
        },
        csrf,
      ),
    );
    if (ok) {
      setType("");
      setQuantity("");
      setPlace("");
      setReference("");
    }
  };
  return (
    <form aria-label={title} className="stock-form" onSubmit={(e) => void submit(e)} noValidate>
      <label>
        Hold
        <select value={holdId} onChange={(e) => setHold(e.target.value)}>
          {trip.holds.map((h) => (
            <option key={h.id} value={h.id}>
              {h.name}
            </option>
          ))}
        </select>
      </label>
      <label>
        Item type id
        <input value={type} inputMode="numeric" onChange={(e) => setType(e.target.value)} />
      </label>
      <label>
        Quantity
        <input value={quantity} inputMode="numeric" onChange={(e) => setQuantity(e.target.value)} />
      </label>
      {leg === "outbound" && (
        <>
          <label>
            Stock source
            <select value={sourceKind} onChange={(e) => setSourceKind(e.target.value === "character" ? "character" : "manual")}>
              <option value="manual">Manual stock</option>
              {characters.length > 0 && <option value="character">Synced character stock</option>}
            </select>
          </label>
          {sourceKind === "character" && (
            <label>
              Character
              <select value={characterId ?? ""} onChange={(e) => setCharacter(e.target.value)}>
                {characters.map((entry) => <option key={entry.id} value={entry.id}>{entry.name}</option>)}
              </select>
            </label>
          )}
          <label>
            Place id
            <input value={place} inputMode="numeric" onChange={(e) => setPlace(e.target.value)} />
          </label>
        </>
      )}
      <label>
        What it is for (optional)
        <input value={reference} onChange={(e) => setReference(e.target.value)} maxLength={MAX_TEXT * 2} />
      </label>
      <Button type="submit" disabled={busy}>
        {title}
      </Button>
      {error && (
        <p role="alert" className="field-error">
          {error}
        </p>
      )}
    </form>
  );
}

/** Buttons for the next step of one line, built from totals: "collected is now N; I saw M". */
function LineActions(props: { line: TripLine; trip: Trip; csrf: string; busy: boolean; run: Run; canPlan: boolean }) {
  const { line, csrf, busy, run, trip, canPlan } = props;
  const name = itemName(line);
  const toCollect = line.quantity - line.collected;
  return (
    <div className="trip-actions">
      {line.leg === "outbound" && !line.allocated && trip.phase !== "cancelled" && <span className="muted">Not reserved yet</span>}
      {line.allocated && line.leg === "outbound" && toCollect > 0 && trip.phase !== "cancelled" && (
        <Button disabled={busy} onClick={() => void run(confirmLine("collect", line.id, line.collected, line.quantity, csrf))}>
          {`Collect all of ${name}`}
        </Button>
      )}
      {line.leg === "return" && toCollect > 0 && trip.phase !== "cancelled" && (
        <ReturnStep line={line} csrf={csrf} busy={busy} run={run} />
      )}
      {line.in_custody > 0 && <DeliverControl line={line} csrf={csrf} busy={busy} run={run} />}
      {line.in_custody > 0 && <ResolveControl line={line} csrf={csrf} busy={busy} run={run} />}
      {line.collected === 0 && canPlan && (
        <Button aria-label={`Remove ${name} line`} disabled={busy} onClick={() => void run(removeLine(trip, line.id, csrf))}>
          Remove
        </Button>
      )}
    </div>
  );
}

function DeliverControl(props: { line: TripLine; csrf: string; busy: boolean; run: Run }) {
  const { line, csrf, busy, run } = props;
  const name = itemName(line);
  const [text, setText] = useState(String(line.delivered + line.in_custody));
  const target = whole(text, line.delivered + 1, line.delivered + line.in_custody);
  return (
    <span className="trip-step">
      <label>
        {`Delivered total for ${name}`}
        <input value={text} inputMode="numeric" onChange={(e) => setText(e.target.value)} aria-invalid={target === null} />
      </label>
      <Button
        disabled={busy || target === null}
        onClick={() => target !== null && void run(confirmLine("deliver", line.id, line.delivered, target, csrf))}
      >
        {`Deliver ${name}`}
      </Button>
    </span>
  );
}

function ResolveControl(props: { line: TripLine; csrf: string; busy: boolean; run: Run }) {
  const { line, csrf, busy, run } = props;
  const name = itemName(line);
  const [text, setText] = useState(String(line.in_custody));
  const units = whole(text, 1, line.in_custody);
  return (
    <span className="trip-step">
      <label>
        {`Units of ${name} to settle`}
        <input value={text} inputMode="numeric" onChange={(e) => setText(e.target.value)} aria-invalid={units === null} />
      </label>
      <Button
        disabled={busy || units === null}
        onClick={() => units !== null && void run(resolveLine(line.id, line.returned, line.returned + units, false, csrf))}
      >
        {`Mark ${name} returned`}
      </Button>
      <Button
        disabled={busy || units === null}
        onClick={() => units !== null && void run(resolveLine(line.id, line.lost, line.lost + units, true, csrf))}
      >
        {`Mark ${name} lost`}
      </Button>
    </span>
  );
}

/** Return lines grouped by item: one shopping row per type, with where each part is for. */
function ShoppingList(props: { lines: TripLine[]; trip: Trip; csrf: string; busy: boolean; run: Run; canPlan: boolean }) {
  const { lines, trip, csrf, busy, run, canPlan } = props;
  const groups = new Map<number, TripLine[]>();
  for (const l of lines) groups.set(l.type_id, [...(groups.get(l.type_id) ?? []), l]);
  const rows = [...groups.values()].map((parts) => {
    const first = parts[0];
    return {
      name: first ? itemName(first) : "",
      total: parts.reduce((sum, p) => sum + p.quantity, 0),
      parts,
    };
  });
  const copyable = rows.map((r) => `${r.name} ${r.total}`).join("\n");
  return (
    <section aria-label="Return shopping list" className="trip-shopping">
      <h4>Return shopping list</h4>
      {rows.length === 0 ? (
        <p className="muted">Nothing to bring back yet.</p>
      ) : (
        <>
          <ul className="stock-list">
            {rows.map((r) => (
              <li key={r.parts[0]?.type_id}>
                <span>
                  <strong>{r.name}</strong> <span className="figure">{number.format(r.total)}</span>
                  <ul>
                    {r.parts.map((p) => (
                      <li key={p.id}>
                        {`${p.requirement_ref}: ${number.format(p.quantity)}`}
                        <span className="muted">{` (bought ${number.format(p.collected)}, home ${number.format(p.delivered)})`}</span>
                      </li>
                    ))}
                  </ul>
                </span>
                <div className="trip-actions">
                  {r.parts.map((p) => (
                    <LineActions key={p.id} line={p} trip={trip} csrf={csrf} busy={busy} run={run} canPlan={canPlan} />
                  ))}
                </div>
              </li>
            ))}
          </ul>
          <label className="trip-copy">
            Copyable list
            <textarea readOnly rows={Math.min(rows.length, 8)} value={copyable} aria-label="Copyable list" />
          </label>
        </>
      )}
      {canPlan && <AddLineForm trip={trip} leg="return" csrf={csrf} busy={busy} run={run} />}
    </section>
  );
}

/** Records the total bought for one return line. */
function ReturnStep(props: { line: TripLine; csrf: string; busy: boolean; run: Run }) {
  const { line, csrf, busy, run } = props;
  const name = `${itemName(line)} for ${line.requirement_ref}`;
  const [bought, setBought] = useState(String(line.quantity));
  const target = whole(bought, line.collected + 1, line.quantity);
  return (
    <span className="trip-step">
      <label>
        {`Bought total of ${name}`}
        <input value={bought} inputMode="numeric" onChange={(e) => setBought(e.target.value)} aria-invalid={target === null} />
      </label>
      <Button
        disabled={busy || target === null}
        onClick={() => target !== null && void run(confirmLine("collect", line.id, line.collected, target, csrf))}
      >
        {`Record bought ${name}`}
      </Button>
    </span>
  );
}
