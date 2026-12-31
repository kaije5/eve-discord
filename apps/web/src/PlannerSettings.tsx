import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useEffect, useState, type FormEvent } from "react";
import { Button, InfoTip, Notice } from "./components";
import { EnsureQueryClient } from "./queryClient";
import { formatIsk } from "./format";
import { fetchPlannerSettings, savePlannerSettings, type Me, type PlannerSettings, type PlannerSettingsResult } from "./api";

const MAX_HUBS = 8;
const ISK_INPUT = /^\d+(\.\d{1,2})?$/;

/** ISK as typed ("12.5") to hundredths as text ("1250"), exactly and without a float. */
function toHundredths(text: string): string {
  const [whole = "0", frac = ""] = text.split(".");
  return (BigInt(whole) * 100n + BigInt(frac.padEnd(2, "0"))).toString();
}

/** The "Build planner" category of Settings: hubs, the valuation hub, the hauling rate and the facility profile. */
export function PlannerSettingsSection(props: { me: Me; onExpired: () => void }) {
  return (
    <EnsureQueryClient>
      <SettingsInner {...props} />
    </EnsureQueryClient>
  );
}

function SettingsInner({ me, onExpired }: { me: Me; onExpired: () => void }) {
  const queryClient = useQueryClient();
  const key = ["planner", "settings", me.workspace.id];
  const query = useQuery<PlannerSettingsResult>({ queryKey: key, queryFn: fetchPlannerSettings });
  const data = query.data;

  useEffect(() => {
    if (data?.kind === "signed-out") onExpired();
  }, [data, onExpired]);

  if (query.isPending || !data || data.kind === "off" || data.kind === "signed-out") return null;
  if (data.kind !== "ok") {
    return (
      <section aria-labelledby="planner-settings-heading" className="settings-category">
        <h2 id="planner-settings-heading">Build planner</h2>
        <Notice role="status" tone="caution">
          Build planner settings could not be read right now. Nothing was changed.
        </Notice>
        <p>
          <Button onClick={() => void query.refetch()}>Try again</Button>
        </p>
      </section>
    );
  }
  return (
    <SettingsForm
      initial={data.settings}
      csrf={me.csrf_token}
      onExpired={onExpired}
      onSaved={(s) => queryClient.setQueryData(key, { kind: "ok", settings: s } satisfies PlannerSettingsResult)}
    />
  );
}

function SettingsForm({ initial, csrf, onExpired, onSaved }: { initial: PlannerSettings; csrf: string; onExpired: () => void; onSaved: (s: PlannerSettings) => void }) {
  const [hubs, setHubs] = useState(initial.hubs);
  const [valuation, setValuation] = useState(initial.valuation_hub ?? initial.hubs[0] ?? "");
  const [rate, setRate] = useState(initial.hauling_rate === null ? "" : formatIsk(initial.hauling_rate).replaceAll(",", ""));
  const [profile, setProfile] = useState(initial.facility_profile ?? "");
  const [newHub, setNewHub] = useState("");
  const [hubProblem, setHubProblem] = useState<string | null>(null);
  const [problem, setProblem] = useState<string | null>(null);
  const [saved, setSaved] = useState(false);
  const [busy, setBusy] = useState(false);

  const addHub = () => {
    const h = newHub.trim();
    if (!/^[1-9]\d{0,18}$/.test(h)) return setHubProblem("A hub id is a number, like the station id shown in the market.");
    if (hubs.includes(h)) return setHubProblem("That hub is already in the list.");
    if (hubs.length >= MAX_HUBS) return setHubProblem("At most 8 hubs.");
    setHubProblem(null);
    setHubs([...hubs, h]);
    if (!valuation) setValuation(h);
    setNewHub("");
  };
  const removeHub = (h: string) => {
    const next = hubs.filter((x) => x !== h);
    setHubs(next);
    if (valuation === h) setValuation(next[0] ?? "");
    setHubProblem(null);
  };

  const save = async (e: FormEvent) => {
    e.preventDefault();
    setSaved(false);
    const trimmed = rate.trim();
    if (trimmed !== "" && !ISK_INPUT.test(trimmed)) return setProblem("Enter ISK as a plain number with at most two decimals, like 12.50.");
    setProblem(null);
    setBusy(true);
    const out = await savePlannerSettings(
      { hubs, valuation_hub: valuation, hauling_rate: trimmed === "" ? null : toHundredths(trimmed), facility_profile: profile === "" ? null : profile },
      csrf,
    );
    setBusy(false);
    if (out.kind === "expired") return onExpired();
    if (out.kind === "ok") {
      onSaved(out.settings);
      return setSaved(true);
    }
    setProblem(out.kind === "rejected" ? out.message : "Could not save the build planner settings. Nothing was changed.");
  };

  return (
    <section aria-labelledby="planner-settings-heading" className="settings-category">
      <h2 id="planner-settings-heading">Build planner</h2>
      <form onSubmit={(e) => void save(e)} noValidate>
        <h3>
          Facility profile{" "}
          <InfoTip label="facility profile">
            The facility the install cost of a built part is read for. With no choice, the planner uses your only profile; with several profiles and no choice, build costs stay unknown. It changes
            nothing in EVE or in Industry.
          </InfoTip>
        </h3>
        <div className="stock-form">
          <label>
            Facility profile
            <select value={profile} onChange={(e) => setProfile(e.target.value)}>
              <option value="">No choice: use the only profile, if there is just one</option>
              {initial.facility_profiles.map((p) => (
                <option key={p} value={p}>
                  {p}
                </option>
              ))}
            </select>
          </label>
        </div>
        {initial.facility_profiles.length === 0 && (
          <Notice role="status" tone="caution">
            You have no facility profile yet, so the cost of building a part is unknown. Add one in Industry, then choose it here.{" "}
            <a href="/app/industry">Open Industry</a>
          </Notice>
        )}

        <h3>
          Trade hubs{" "}
          <InfoTip label="trade hubs">
            The stations whose market prices each part is compared at. Up to 8. The planner reads prices that are already collected; it does not poll for you.
          </InfoTip>
        </h3>
        {hubs.length === 0 ? (
          <Notice role="status" tone="caution">
            No trade hub is set, so trees have no buy prices. Add at least one hub below.
          </Notice>
        ) : (
          <ul className="module-facts" aria-label="Trade hubs">
            {hubs.map((h) => (
              <li key={h}>
                <span className="figure">Hub {h}</span>{" "}
                <Button aria-label={`Remove hub ${h}`} onClick={() => removeHub(h)}>
                  Remove
                </Button>
              </li>
            ))}
          </ul>
        )}
        <div className="stock-form">
          <label>
            Hub station id
            <input inputMode="numeric" value={newHub} onChange={(e) => setNewHub(e.target.value)} aria-invalid={hubProblem ? true : undefined} />
          </label>
          <Button onClick={addHub}>Add hub</Button>
          {hubProblem && <p className="field-error">{hubProblem}</p>}
        </div>

        <h3>
          Hub that values your stock{" "}
          <InfoTip label="the hub that values your stock">
            Stock you already own is valued at what it would sell for at this hub, so owned parts are never free. It must be one of the hubs above.
          </InfoTip>
        </h3>
        <div className="stock-form">
          <label>
            Hub that values your stock
            <select value={valuation} onChange={(e) => setValuation(e.target.value)} disabled={hubs.length === 0}>
              {hubs.map((h) => (
                <option key={h} value={h}>
                  Hub {h}
                </option>
              ))}
            </select>
          </label>
        </div>

        <h3>
          Hauling rate{" "}
          <InfoTip label="the hauling rate">
            ISK per cubic metre added to what a part costs to buy, for moving it to where you build. Leave it empty to leave hauling out; each price then says "Hauling not counted".
          </InfoTip>
        </h3>
        <div className="stock-form">
          <label>
            Hauling rate, ISK per m³
            <input inputMode="decimal" value={rate} onChange={(e) => setRate(e.target.value)} aria-invalid={problem?.startsWith("Enter ISK") || undefined} />
          </label>
        </div>

        {problem && (
          <p className="field-error" role={problem.startsWith("Enter ISK") ? undefined : "alert"}>
            {problem}
          </p>
        )}
        {saved && (
          <Notice role="status" tone="good">
            Build planner settings saved.
          </Notice>
        )}
        <div className="actions">
          <Button variant="primary" type="submit" disabled={busy || hubs.length === 0} aria-label="Save build planner settings">
            Save
          </Button>
          <InfoTip label="saving these settings">
            Replaces all of the build planner settings above at once and asks the market to collect prices for the hubs you chose. Trees already planned are priced again with them on the next read.
          </InfoTip>
        </div>
      </form>
    </section>
  );
}
