import type { UseQueryResult } from "@tanstack/react-query";
import { useEffect, type ReactNode, type Ref } from "react";
import { Button } from "./Button";
import { Notice } from "./Notice";

/**
 * The states every module page shares: loading, module off, unavailable and signed out. Only
 * `ok` reaches `children`, so a page cannot forget one of the states.
 */
export function ResultGate<R extends { kind: string }>({
  query,
  title,
  headingRef,
  moduleName,
  onExpired,
  children,
}: {
  query: UseQueryResult<R>;
  title: string;
  headingRef: Ref<HTMLHeadingElement>;
  moduleName: string;
  onExpired: () => void;
  children: (ok: Extract<R, { kind: "ok" }>) => ReactNode;
}) {
  const data = query.data;
  useEffect(() => {
    if (data?.kind === "signed-out") onExpired();
  }, [data, onExpired]);

  const frame = (body: ReactNode) => (
    <section className="page">
      <h1 ref={headingRef} tabIndex={-1}>
        {title}
      </h1>
      {body}
    </section>
  );

  if (query.isPending) {
    return frame(
      <p className="muted" role="status">
        Loading {moduleName}…
      </p>,
    );
  }
  if (!data || data.kind === "signed-out") return frame(null);
  if (data.kind === "off") {
    return frame(
      <Notice role="status" tone="neutral">
        {title} is switched off for this workspace.
      </Notice>,
    );
  }
  if (data.kind !== "ok") {
    return frame(
      <>
        <Notice role="alert" tone="caution">
          {title} is unavailable right now. Nothing was changed.
        </Notice>
        <p>
          <Button onClick={() => void query.refetch()}>Try again</Button>
        </p>
      </>,
    );
  }
  return <>{children(data as Extract<R, { kind: "ok" }>)}</>;
}
