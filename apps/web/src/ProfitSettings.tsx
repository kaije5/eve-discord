import type { UseQueryResult } from "@tanstack/react-query";
import { useId, useState, type FormEvent, type ReactNode } from "react";
import { Button, Dialog, InfoTip, NameSearch, Notice, type Picked } from "./components";
import { IdNote, useNames } from "./names";
import { saveProfitSettings, PROFIT_BASES, PROFIT_OBJECTIVES, type Me, type ProfitBasis, type ProfitObjective, type ProfitSettings, type ProfitSettingsResult } from "./api";
import { formatIsk } from "./format";
import { bpToPercentText, iskToHundredths, OBJECTIVE_WORDS, percentToBp } from "./profitWords";

const ID = /^[1-9]\d{0,18}$/;
const MAX_HUBS = 3;

const BASIS_WORDS: Record<ProfitBasis, string> = {
  instant: "Instant sale into buy orders",
  listed: "Sell order at the lowest ask",
};

interface Props {
  me: Me;
  settings: UseQueryResult<ProfitSettingsResult>;
  onClose: () => void;
  onExpired: () => void;
  onSaved: () => Promise<void>;
  onReload: () => Promise<void>;
}

export function ProfitSettingsDialog({ me, settings, onClose, onExpired, onSaved, onReload }: Props) {
  const data = settings.data;
  return (
    <Dialog title="Profit finder settings" onClose={onClose} wide>
      {settings.isPending && (
        <p className="muted" role="status">
          Loading the settings…
        </p>
      )}
      {data && data.kind !== "ok" && (
        <>
          <Notice role="alert" tone="caution">
            The settings could not be read right now. Nothing was changed.
          </Notice>
          <p>
            <Button onClick={() => void settings.refetch()}>Try again</Button>
          </p>
        </>
      )}
      {data?.kind === "ok" && <SettingsForm key={data.settings.version} me={me} s={data.settings} onExpired={onExpired} onSaved={onSaved} onReload={onReload} />}
    </Dialog>
  );
}

/** One option: its label and control, with the information bubble beside it (the settings rule). */
function Field({ label, tip, children }: { label: string; tip: ReactNode; children: ReactNode }) {
  return (
    <div className="profit-field">
      <div className="profit-field__main">{children}</div>
      <InfoTip label={label}>{tip}</InfoTip>
    </div>
  );
}

function SettingsForm({
  me,
  s,
  onExpired,
  onSaved,
  onReload,
}: {
  me: Me;
  s: ProfitSettings;
  onExpired: () => void;
  onSaved: () => Promise<void>;
  onReload: () => Promise<void>;
}) {
  const names = useNames();
  const uid = useId();
  const stationName = (id: string) => names.station(id) ?? null;
  const [objective, setObjective] = useState<ProfitObjective>(s.objective);
  const [basis, setBasis] = useState<ProfitBasis>(s.basis);
  const [runs, setRuns] = useState(String(s.batch_runs));
  const [hubs, setHubs] = useState<string[]>(s.hubs);
  const [hubNames, setHubNames] = useState<Record<string, string>>({});
  const [hubText, setHubText] = useState("");
  const [valuation, setValuation] = useState(s.valuation_hub ? (stationName(s.valuation_hub) ?? s.valuation_hub) : "");
  const [valuationPick, setValuationPick] = useState<Picked | null>(s.valuation_hub ? { id: s.valuation_hub, name: stationName(s.valuation_hub) } : null);
  const [source, setSource] = useState(s.build?.source ?? "manual");
  const [build, setBuild] = useState(s.build ? (stationName(s.build.location_id) ?? s.build.location_id) : "");
  const [buildPick, setBuildPick] = useState<Picked | null>(s.build ? { id: s.build.location_id, name: stationName(s.build.location_id) } : null);
  const [feeChar, setFeeChar] = useState(s.fee_character_id ?? "");
  const [profile, setProfile] = useState(s.facility_profile ?? "");
  const [margin, setMargin] = useState(s.min_margin_bp === null ? "" : bpToPercentText(s.min_margin_bp));
  const [cap, setCap] = useState(s.exposure_cap === null ? "" : formatIsk(s.exposure_cap));
  const [problem, setProblem] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);

  const hubLabel = (id: string) => hubNames[id] ?? stationName(id) ?? `Hub ${id}`;

  const submit = async (e: FormEvent) => {
    e.preventDefault();
    const refuse = (message: string) => setProblem(message);
    const runsText = runs.trim();
    const batch = /^\d{1,4}$/.test(runsText) ? Number(runsText) : NaN;
    if (!Number.isInteger(batch) || batch < 1 || batch > 1000) return refuse("Batch runs is a whole number from 1 to 1,000.");

    const placeOf = (text: string, pick: Picked | null) => (pick?.id ?? (ID.test(text.trim()) ? text.trim() : null));
    let valuationHub: string | null = null;
    if (valuation.trim() !== "") {
      valuationHub = placeOf(valuation, valuationPick);
      if (valuationHub === null) return refuse("Choose a valuation hub from the list, or type its id.");
    }
    let buildBody: { source: string; location_id: string } | null = null;
    if (build.trim() !== "") {
      const loc = placeOf(build, buildPick);
      if (loc === null) return refuse("Choose a build location from the list, or type its id.");
      buildBody = { source, location_id: loc };
    }
    let minMargin: number | null = null;
    if (margin.trim() !== "") {
      minMargin = percentToBp(margin);
      if (minMargin === null) return refuse("Minimum margin is a percentage with at most two decimals, for example 5 or 5.25.");
    }
    let exposure: string | null = null;
    if (cap.trim() !== "") {
      exposure = iskToHundredths(cap);
      if (exposure === null) return refuse("Cap on ISK invested is a positive amount of ISK with at most two decimals.");
    }

    setProblem(null);
    setBusy(true);
    const out = await saveProfitSettings(
      {
        objective,
        basis,
        batch_runs: batch,
        hubs,
        valuation_hub: valuationHub,
        build: buildBody,
        facility_profile: profile === "" ? null : profile,
        min_margin_bp: minMargin,
        exposure_cap: exposure,
        fee_character_id: feeChar === "" ? null : feeChar,
        version: s.version,
      },
      me.csrf_token,
    );
    setBusy(false);
    if (out.kind === "expired") return onExpired();
    if (out.kind === "ok") return onSaved();
    if (out.kind === "conflict") {
      setProblem("These settings changed here or in another window. They are reloaded; check them and save again.");
      return onReload();
    }
    setProblem(out.kind === "invalid" ? out.message : "The settings were not saved. Nothing was changed.");
  };

  return (
    <form className="profit-settings" onSubmit={(e) => void submit(e)} noValidate>
      <Field label="ranking" tip="The figure the list is sorted by. Profit per hour is the default. Only rows with every part known and fresh, and a profit, are ranked.">
        <label htmlFor={`${uid}-objective`}>Rank by</label>
        <select id={`${uid}-objective`} value={objective} onChange={(e) => setObjective(e.target.value as ProfitObjective)}>
          {PROFIT_OBJECTIVES.map((o) => (
            <option key={o} value={o}>
              {OBJECTIVE_WORDS[o]}
            </option>
          ))}
        </select>
      </Field>

      <Field
        label="sale price"
        tip="Instant sale sells into the buy orders and pays tax only; it needs no guess about how long a listing takes. A sell order at the lowest ask pays tax and broker fee and assumes it sells at that price."
      >
        <label htmlFor={`${uid}-basis`}>Sale price</label>
        <select id={`${uid}-basis`} value={basis} onChange={(e) => setBasis(e.target.value as ProfitBasis)}>
          {PROFIT_BASES.map((b) => (
            <option key={b} value={b}>
              {BASIS_WORDS[b]}
            </option>
          ))}
        </select>
      </Field>

      <Field label="batch runs" tip="How many runs one batch has, 1 to 1,000. A copy is limited to the runs it has left. Profit, profit per hour and the ISK invested are for one batch; margin is not affected.">
        <label htmlFor={`${uid}-runs`}>Batch runs</label>
        <input id={`${uid}-runs`} inputMode="numeric" value={runs} onChange={(e) => setRuns(e.target.value)} aria-invalid={problem?.startsWith("Batch runs") || undefined} />
      </Field>

      <Field label="trade hubs" tip="The hubs the finder reads prices at, up to three. Each extra region costs market collection, and the finder holds at most 600 markets, so one hub is the default.">
        <fieldset className="profit-hubs">
          <legend>Trade hubs</legend>
          {hubs.length === 0 ? (
            <p className="muted">No hub chosen yet.</p>
          ) : (
            <ul className="module-list" aria-label="Chosen hubs">
              {hubs.map((id) => (
                <li key={id} className="module-row">
                  <span>
                    <span>{hubLabel(id)}</span> {(hubNames[id] ?? stationName(id)) !== null && <IdNote id={id} />}
                  </span>
                  <Button aria-label={`Remove hub ${hubLabel(id)}`} onClick={() => setHubs((h) => h.filter((x) => x !== id))}>
                    Remove
                  </Button>
                </li>
              ))}
            </ul>
          )}
          {hubs.length < MAX_HUBS ? (
            <NameSearch
              label="Add a hub"
              kind="station"
              text={hubText}
              picked={null}
              onChange={(t, p) => {
                if (p === null) return setHubText(t);
                setHubText("");
                setHubs((h) => (h.includes(p.id) || h.length >= MAX_HUBS ? h : [...h, p.id]));
                if (p.name) setHubNames((n) => ({ ...n, [p.id]: p.name as string }));
              }}
              idWord="hub id"
              noMatch="No station by that name. Stations are named system then owner, like Jita - Caldari Navy Assembly Plant."
            />
          ) : (
            <p className="muted">Three hubs is the most. Remove one to add another.</p>
          )}
        </fieldset>
      </Field>

      <Field label="valuation hub" tip="Free stock is valued at the best buy order of this hub, so an item you already own is never counted as free.">
        <NameSearch
          label="Valuation hub"
          kind="station"
          text={valuation}
          picked={valuationPick}
          onChange={(t, p) => {
            setValuation(t);
            setValuationPick(p);
          }}
          invalid={problem?.startsWith("Choose a valuation")}
          idWord="hub id"
          noMatch="No station by that name."
        />
      </Field>

      <Field
        label="build location"
        tip="Where you build. Free stock is taken from the chosen stock source at this place. With none set, no stock is used and each row says stock is not considered."
      >
        <label htmlFor={`${uid}-source`}>Take stock from</label>
        <select id={`${uid}-source`} value={source} onChange={(e) => setSource(e.target.value)}>
          <option value="manual">Manual stock</option>
          {me.characters.map((c) => (
            <option key={c.id} value={`character:${c.id}`}>
              {c.name}
            </option>
          ))}
        </select>
        <NameSearch
          label="Build location"
          kind="station"
          text={build}
          picked={buildPick}
          onChange={(t, p) => {
            setBuild(t);
            setBuildPick(p);
          }}
          invalid={problem?.startsWith("Choose a build")}
          idWord="location id"
          noMatch="No station by that name. For a structure, type its id."
        />
      </Field>

      <Field
        label="skills for items you do not own"
        tip="A watched item has no blueprint owner, so it borrows one character's skills for its sales tax, broker fee and job time. That is what lets it be priced after fees and ranked. Without a choice the finder uses your build character, then the lowest character id that owns a blueprint and has fresh skills. If the character you choose has no skills or stale ones, the item stays unranked and says so. Items you own always use their owner's skills."
      >
        <label htmlFor={`${uid}-feechar`}>Character whose skills price items you do not own</label>
        <select id={`${uid}-feechar`} value={feeChar} onChange={(e) => setFeeChar(e.target.value)}>
          <option value="">Default: your build character, then a blueprint owner</option>
          {me.characters.map((c) => (
            <option key={c.id} value={c.id}>
              {c.name}
            </option>
          ))}
        </select>
      </Field>

      <Field
        label="facility profile"
        tip="The facility bonuses and fees for install cost. Leave it empty to use your only profile. With several profiles and none chosen, install cost is unknown. Profiles are made in Settings, Build planner."
      >
        <label htmlFor={`${uid}-profile`}>Facility profile</label>
        <select id={`${uid}-profile`} value={profile} onChange={(e) => setProfile(e.target.value)}>
          <option value="">No named profile (use the only one)</option>
          {s.facility_profiles.map((p) => (
            <option key={p} value={p}>
              {p}
            </option>
          ))}
        </select>
      </Field>

      <Field label="minimum margin" tip="Rows that earn less than this margin move to Filtered out, with the reason. Leave it empty for no minimum.">
        <label htmlFor={`${uid}-margin`}>Minimum margin (%)</label>
        <input id={`${uid}-margin`} inputMode="decimal" value={margin} onChange={(e) => setMargin(e.target.value)} aria-invalid={problem?.startsWith("Minimum margin") || undefined} />
      </Field>

      <Field label="cap on ISK invested" tip="Rows that need more ISK than this before the first sale move to Filtered out, with the reason. Leave it empty for no cap.">
        <label htmlFor={`${uid}-cap`}>Cap on ISK invested</label>
        <input id={`${uid}-cap`} inputMode="decimal" value={cap} onChange={(e) => setCap(e.target.value)} aria-invalid={problem?.startsWith("Cap on ISK") || undefined} />
      </Field>

      {problem && (
        <p className="field-error" role="alert">
          {problem}
        </p>
      )}
      <div className="profit__actions">
        <Button type="submit" variant="primary" disabled={busy}>
          Save settings
        </Button>
      </div>
    </form>
  );
}
