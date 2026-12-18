import type { ReactNode } from "react";

export type Tone = "neutral" | "good" | "caution" | "problem";

/** A message in words with a tone rule. `alert` interrupts; `status` is announced politely. */
export function Notice({
  role,
  tone = "caution",
  children,
}: {
  role: "alert" | "status";
  tone?: Tone;
  children: ReactNode;
}) {
  return (
    <p role={role} className={`notice notice--${tone}`}>
      {children}
    </p>
  );
}
