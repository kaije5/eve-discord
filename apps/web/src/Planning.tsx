import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useState, type Ref } from "react";
import { Button, InfoTip, Notice, ResultGate } from "./components";
import { EnsureQueryClient } from "./queryClient";
import { quantity } from "./format";
import { fetchPlanning, replanLine, type Me, type PlanningGoal, type PlanningResult } from "./api";

const EXCEPTION_WORDS = {
  missed_pickup: "A pickup was missed.",
  committed_outdated: "The committed recipe is outdated.",
} as const;

interface PageProps {
  me: Me;
  onExpired: () => void;
  headingRef: Ref<HTMLHeadingElement>;
  now?: () => number;
}

export function PlanningPage(props: PageProps) {
  return (
    <EnsureQueryClient>
      <PlanningInner {...props} />
    </EnsureQueryClient>
  );
}

function PlanningInner({ me, onExpired, headingRef }: PageProps) {
  const queryClient = useQueryClient();
  const key = ["planning", me.workspace.id];
  const query = useQuery<PlanningResult>({ queryKey: key, queryFn: fetchPlanning });
  const [busy, setBusy] = useState(false);
  const [problem, setProblem] = useState<string | null>(null);

  const replan = async (goal: PlanningGoal, line: number, policy: "wait" | "buy") => {
    setBusy(true);
    setProblem(null);
    const outcome = await replanLine(goal.id, line, goal.version, policy, me.csrf_token);
    setBusy(false);
    if (outcome.kind === "expired") return onExpired();
    if (outcome.kind === "conflict") setProblem("This goal changed since you loaded it. The list is reloaded; try again.");
    else if (outcome.kind === "rejected") setProblem(outcome.message);
    else if (outcome.kind !== "ok") setProblem("Could not change the plan. Nothing was changed.");
    await queryClient.invalidateQueries({ queryKey: key });
  };

  return (
    <ResultGate query={query} title="Planning" headingRef={headingRef} moduleName="Planning" onExpired={onExpired}>
      {({ planning }) => (
        <section className="page module-page">
          <h1 ref={headingRef} tabIndex={-1}>
            Planning
          </h1>
          <p className="muted">
            Goals, the materials each line still needs, and anything that went wrong. To plan a product from its parts, <a href="/app/planning/build" aria-label="Open the build planner">open the build planner</a>. To see which of your blueprints pay best, <a href="/app/planning/profit" aria-label="Open the profit finder">open the profit finder</a>.
          </p>
          {problem && (
            <Notice role="alert" tone="problem">
              {problem}
            </Notice>
          )}
          <h2>
            Goals <InfoTip label="goals">A goal is a product you want built. Each line is a material it needs, either waited for from your colonies or bought.</InfoTip>
          </h2>
          {planning.goals.length === 0 ? (
            <p className="muted">No goals yet.</p>
          ) : (
            <ul className="module-list">
              {planning.goals.map((goal) => (
                <li key={goal.id} className="module-row module-row--stack" aria-label={goal.name}>
                  <h3 className="module-row__title">{goal.name}</h3>
                  <p className="module-row__meta">
                    <span className="chip">{goal.state === "active" ? "Active" : goal.state === "completed" ? "Completed" : "Cancelled"}</span>
                    <span className="figure">{quantity(goal.units)} units</span>
                  </p>
                  {goal.exceptions.map((e) => (
                    <Notice key={`${e.line_no}:${e.kind}`} role="status" tone="caution">
                      Line {e.line_no}: {EXCEPTION_WORDS[e.kind]}
                    </Notice>
                  ))}
                  <ul className="module-facts">
                    {goal.lines.map((l) => (
                      <li key={l.line_no}>
                        Line {l.line_no}, type {l.type_id}: need {quantity(l.needed_now)} now, still to buy {quantity(l.still_to_buy)}
                        {l.policy === "build" ? `, to build ${quantity(l.to_build)}` : ""}
                        {l.blocked ? ", blocked" : ""}. Policy: {l.policy === "wait" ? "wait for colonies" : l.policy === "build" ? "build, made by its own goal" : "buy"}.
                        {goal.state === "active" && l.policy !== "build" && (
                          <>
                            {" "}
                            <Button
                              disabled={busy}
                              aria-label={`Wait for line ${l.line_no} of ${goal.name}`}
                              onClick={() => void replan(goal, l.line_no, "wait")}
                            >
                              Wait
                            </Button>{" "}
                            <Button
                              disabled={busy}
                              aria-label={`Buy line ${l.line_no} of ${goal.name}`}
                              onClick={() => void replan(goal, l.line_no, "buy")}
                            >
                              Buy
                            </Button>
                          </>
                        )}
                      </li>
                    ))}
                  </ul>
                </li>
              ))}
            </ul>
          )}
        </section>
      )}
    </ResultGate>
  );
}
