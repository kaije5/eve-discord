import { useQuery } from "@tanstack/react-query";
import type { Ref } from "react";
import { InfoTip, ResultGate } from "./components";
import { EnsureQueryClient } from "./queryClient";
import { ageWords, dueWords, parseMs, quantity } from "./format";
import type { ColonyFlagKind, ColoniesResult, Me } from "./api";
import { fetchColonies } from "./api";

const FLAG_WORDS: Record<ColonyFlagKind, string> = {
  unrouted_extractor: "An extractor is not routed to anything.",
  missing_input: "A factory is missing an input.",
  unknown_recipe: "A factory runs a recipe we do not know.",
  storage_uncertain: "What is in storage is uncertain.",
  stale_layout: "The layout is older than the last read of this colony.",
  extractor_expired: "An extractor has stopped.",
};

interface PageProps {
  me: Me;
  onExpired: () => void;
  headingRef: Ref<HTMLHeadingElement>;
  now?: () => number;
}

export function ColoniesPage(props: PageProps) {
  return (
    <EnsureQueryClient>
      <ColoniesInner {...props} />
    </EnsureQueryClient>
  );
}

const typeName = (id: number) => `Type ${id}`;

function ColoniesInner({ me, onExpired, headingRef, now = Date.now }: PageProps) {
  const query = useQuery<ColoniesResult>({ queryKey: ["colonies", me.workspace.id], queryFn: fetchColonies });
  return (
    <ResultGate query={query} title="Colonies" headingRef={headingRef} moduleName="Colonies" onExpired={onExpired}>
      {({ colonies }) => {
        const at = now();
        return (
          <section className="page module-page">
            <h1 ref={headingRef} tabIndex={-1}>
              Colonies
            </h1>
            <p className="muted">Planetary industry as last read from EVE. Nothing here is edited from this page.</p>
            <h2>
              Planets <InfoTip label="planets">Each planet shows when its extractors stop and what we expect them to yield. An unknown yield is shown as Unknown, never as zero.</InfoTip>
            </h2>
            {colonies.colonies.length === 0 ? (
              <p className="muted">No colonies read yet.</p>
            ) : (
              <ul className="module-list">
                {colonies.colonies.map((c) => {
                  const seen = parseMs(c.observed_at_unix_ms);
                  return (
                    <li key={`${c.character_id}:${c.planet_id}`} className="module-row" aria-label={`${c.planet_type} planet ${c.planet_id}`}>
                      <div className="module-row__body">
                        <h3 className="module-row__title">
                          {c.planet_type[0]?.toUpperCase()}
                          {c.planet_type.slice(1)} planet {c.planet_id}
                        </h3>
                        {seen !== null && <p className="muted">{ageWords(seen, at)}</p>}
                        <ul className="module-facts">
                          {c.pins
                            .filter((p) => p.expiry_unix_ms !== null)
                            .map((p) => {
                              const exp = parseMs(p.expiry_unix_ms);
                              return (
                                <li key={p.pin_id}>
                                  Extractor {p.pin_id}: {exp === null ? "Unknown" : dueWords(exp, at)}
                                </li>
                              );
                            })}
                          {c.expected.map((e) => (
                            <li key={`${e.pin_id}:${e.type_id}`}>
                              {typeName(e.type_id)} ({e.kind}): <span className="figure">{quantity(e.amount)}</span>
                              {e.basis !== "observed" && <span className="muted"> ({e.basis})</span>}
                            </li>
                          ))}
                          {c.flags.map((f, i) => (
                            <li key={`${f.kind}:${i}`}>{FLAG_WORDS[f.kind]}</li>
                          ))}
                        </ul>
                      </div>
                    </li>
                  );
                })}
              </ul>
            )}
            {colonies.pickups.length > 0 && (
              <>
                <h2>Pickups</h2>
                <ul className="module-list">
                  {colonies.pickups.map((p) => (
                    <li key={p.pickup_id} className="module-row">
                      {typeName(p.type_id)}: {quantity(p.proposed_amount)} proposed, {p.state === "confirmed" ? `collected ${quantity(p.collected)}` : "not confirmed yet"}
                    </li>
                  ))}
                </ul>
              </>
            )}
          </section>
        );
      }}
    </ResultGate>
  );
}
