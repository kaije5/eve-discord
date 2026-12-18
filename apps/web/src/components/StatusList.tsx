import type { ReactNode } from "react";
import type { Tone } from "./Notice";

export function StatusList({ children }: { children: ReactNode }) {
  return <ul className="status-list">{children}</ul>;
}

/** The round marker is decoration; the text must state the state in words. */
export function StatusItem({ tone = "neutral", children }: { tone?: Tone; children: ReactNode }) {
  return (
    <li className="status-list__item">
      <span aria-hidden="true" className={`status-list__dot status-list__dot--${tone}`} />
      <span>{children}</span>
    </li>
  );
}
