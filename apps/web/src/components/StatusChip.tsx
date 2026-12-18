/** A pill that always holds a word; colour never carries the state alone. */
export function StatusChip({ children }: { children: string }) {
  return <span className="chip">{children}</span>;
}
