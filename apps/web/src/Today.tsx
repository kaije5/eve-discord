import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useState, type Ref } from "react";
import { Button, Notice, ResultGate } from "./components";
import { EnsureQueryClient } from "./queryClient";
import { ageWords, dueWords, parseMs } from "./format";
import { fetchToday, snoozeItem, unsnoozeItem, type Me, type Today, type TodayBand, type TodayItem, type TodayResult } from "./api";

const BANDS: { band: TodayBand; title: string; empty: string }[] = [
  { band: "needs_now", title: "Needs you now", empty: "Nothing needs you right now." },
  { band: "blocked", title: "Blocked goals", empty: "Nothing is blocked." },
  { band: "worth_a_look", title: "Worth a look", empty: "Nothing to look at." },
];

const MODULE_WORDS: Record<string, string> = {
  colonies: "Colonies",
  contracts: "Contracts",
  logistics: "Trips",
  industry: "Industry",
  planning: "Planning",
  grants: "EVE permissions",
};
const moduleWord = (m: string) => MODULE_WORDS[m] ?? "A module";

function ItemRow({
  item,
  now,
  action,
  busy,
}: {
  item: TodayItem;
  now: number;
  action: { label: string; aria: string; run: () => void };
  busy: boolean;
}) {
  const due = parseMs(item.due_unix_ms);
  const seen = parseMs(item.observed_at_unix_ms);
  return (
    <li className="today-item">
      <div className="today-item__body">
        <h3 className="today-item__title">
          <a href={item.link}>{item.title}</a>
        </h3>
        <p className="today-item__meta">
          <span className="chip">{moduleWord(item.source)}</span>
          {due !== null && <span className="figure">{dueWords(due, now)}</span>}
          {seen !== null && <span className="muted">{ageWords(seen, now)}</span>}
        </p>
        {item.detail && <p className="today-item__detail">{item.detail}</p>}
      </div>
      <Button disabled={busy} aria-label={action.aria} onClick={action.run}>
        {action.label}
      </Button>
    </li>
  );
}

export function TodayPage(props: { me: Me; onExpired: () => void; headingRef: Ref<HTMLHeadingElement>; now?: () => number }) {
  return (
    <EnsureQueryClient>
      <TodayInner {...props} />
    </EnsureQueryClient>
  );
}

function TodayInner({ me, onExpired, headingRef, now = Date.now }: { me: Me; onExpired: () => void; headingRef: Ref<HTMLHeadingElement>; now?: () => number }) {
  const queryClient = useQueryClient();
  const key = ["today", me.workspace.id];
  const query = useQuery<TodayResult>({ queryKey: key, queryFn: fetchToday });
  const [busy, setBusy] = useState(false);
  const [problem, setProblem] = useState<string | null>(null);

  const change = async (run: () => ReturnType<typeof snoozeItem>) => {
    setBusy(true);
    setProblem(null);
    const outcome = await run();
    setBusy(false);
    if (outcome.kind === "expired") return onExpired();
    if (outcome.kind === "conflict") {
      setProblem("Too many snoozed items. Show some again first.");
    } else if (outcome.kind !== "ok") {
      setProblem("Could not change that. It may have resolved already; the list is reloaded.");
    }
    await queryClient.invalidateQueries({ queryKey: key });
  };

  return (
    <ResultGate query={query} title="Today" headingRef={headingRef} moduleName="Today" onExpired={onExpired}>
      {({ today }: { today: Today }) => {
        const at = now();
        const down = today.sources.filter((s) => s.state === "unavailable");
        const nothing = today.items.length === 0;
        return (
          <section className="page today">
            <h1 ref={headingRef} tabIndex={-1}>
              Today
            </h1>
            <p className="muted">
              What needs you, most urgent first. An item leaves by itself once EVE data or a recorded action shows
              it is handled.
            </p>
            {down.length > 0 && (
              <Notice role="alert" tone="caution">
                {down.map((s) => moduleWord(s.module)).join(", ")} could not be read. Items from{" "}
                {down.length === 1 ? "it are" : "them are"} missing until it loads again.
              </Notice>
            )}
            {problem && (
              <Notice role="alert" tone="problem">
                {problem}
              </Notice>
            )}
            {BANDS.map(({ band, title, empty }) => {
              const items = today.items.filter((i) => i.band === band);
              const id = `today-${band}`;
              return (
                <section key={band} role="region" aria-labelledby={id} className={`today-band today-band--${band}`}>
                  <h2 id={id}>{title}</h2>
                  {items.length === 0 ? (
                    <p className="muted">{band === "needs_now" && !nothing ? "Nothing needs you right now." : empty}</p>
                  ) : (
                    <ul className="today-list">
                      {items.map((item) => (
                        <ItemRow
                          key={item.key}
                          item={item}
                          now={at}
                          busy={busy}
                          action={{
                            label: "Snooze",
                            aria: `Snooze ${item.title}`,
                            run: () => void change(() => snoozeItem(item.key, me.csrf_token)),
                          }}
                        />
                      ))}
                    </ul>
                  )}
                </section>
              );
            })}
            {today.snoozed.length > 0 && (
              <details className="today-snoozed">
                <summary>Snoozed ({today.snoozed.length})</summary>
                <p className="muted">Snoozed items stay hidden until the facts behind them change.</p>
                <ul className="today-list">
                  {today.snoozed.map((item) => (
                    <ItemRow
                      key={item.key}
                      item={item}
                      now={at}
                      busy={busy}
                      action={{
                        label: "Show again",
                        aria: `Show again: ${item.title}`,
                        run: () => void change(() => unsnoozeItem(item.key, me.csrf_token)),
                      }}
                    />
                  ))}
                </ul>
              </details>
            )}
          </section>
        );
      }}
    </ResultGate>
  );
}
