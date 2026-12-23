import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useState, type Ref } from "react";
import { Button, InfoTip, Notice, ResultGate } from "./components";
import { EnsureQueryClient } from "./queryClient";
import { dueWords, parseMs, quantity } from "./format";
import { deliverPlan, fetchIndustry, type IndustryPlan, type IndustryResult, type JobStatus, type Me } from "./api";

const STATUS_WORDS: Record<JobStatus, string> = {
  reserved: "Reserved",
  running: "Running",
  finished: "Finished, not delivered",
  delivered: "Delivered",
  cancelled: "Cancelled",
};

interface PageProps {
  me: Me;
  onExpired: () => void;
  headingRef: Ref<HTMLHeadingElement>;
  now?: () => number;
}

export function IndustryPage(props: PageProps) {
  return (
    <EnsureQueryClient>
      <IndustryInner {...props} />
    </EnsureQueryClient>
  );
}

function IndustryInner({ me, onExpired, headingRef, now = Date.now }: PageProps) {
  const queryClient = useQueryClient();
  const key = ["industry", me.workspace.id];
  const query = useQuery<IndustryResult>({ queryKey: key, queryFn: fetchIndustry });
  const [busy, setBusy] = useState(false);
  const [problem, setProblem] = useState<string | null>(null);

  const deliver = async (plan: IndustryPlan) => {
    setBusy(true);
    setProblem(null);
    const outcome = await deliverPlan(plan.id, Number(plan.expected_output), me.csrf_token);
    setBusy(false);
    if (outcome.kind === "expired") return onExpired();
    if (outcome.kind === "rejected") setProblem(outcome.message);
    else if (outcome.kind === "conflict") setProblem("This plan changed since you loaded it. The list is reloaded.");
    else if (outcome.kind !== "ok") setProblem("Could not record the delivery. Nothing was changed.");
    await queryClient.invalidateQueries({ queryKey: key });
  };

  return (
    <ResultGate query={query} title="Industry" headingRef={headingRef} moduleName="Industry" onExpired={onExpired}>
      {({ industry }) => {
        const at = now();
        return (
          <section className="page module-page">
            <h1 ref={headingRef} tabIndex={-1}>
              Industry
            </h1>
            <p className="muted">Your production plans and what each one is waiting for.</p>
            {problem && (
              <Notice role="alert" tone="problem">
                {problem}
              </Notice>
            )}
            <h2>
              Plans <InfoTip label="plans">A plan reserves materials for a number of runs of one blueprint. It ends when the job is delivered.</InfoTip>
            </h2>
            {industry.plans.length === 0 ? (
              <p className="muted">No production plans yet.</p>
            ) : (
              <ul className="module-list">
                {industry.plans.map((plan) => {
                  const ends = parseMs(plan.ends_at_unix_ms);
                  return (
                    <li key={plan.id} className="module-row" aria-label={plan.name}>
                      <div className="module-row__body">
                        <h3 className="module-row__title">{plan.name}</h3>
                        <p className="module-row__meta">
                          <span className="chip">{STATUS_WORDS[plan.status]}</span>
                          <span className="figure">{quantity(plan.runs)} runs</span>
                          {ends !== null && plan.status !== "delivered" && plan.status !== "cancelled" && (
                            <span>{dueWords(ends, at)}</span>
                          )}
                        </p>
                        <p className="muted">
                          Expected output {quantity(plan.expected_output)}
                          {plan.delivered_output !== null && <>, delivered {quantity(plan.delivered_output)}</>}
                        </p>
                      </div>
                      {plan.status === "finished" && (
                        <Button disabled={busy} aria-label={`Record delivery of ${plan.name}`} onClick={() => void deliver(plan)}>
                          Record delivery
                        </Button>
                      )}
                    </li>
                  );
                })}
              </ul>
            )}
            {industry.blueprints.length > 0 && (
              <>
                <h2>Blueprints</h2>
                <p className="muted">{industry.blueprints.length} known.</p>
              </>
            )}
          </section>
        );
      }}
    </ResultGate>
  );
}
