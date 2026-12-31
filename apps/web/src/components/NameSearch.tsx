import { useQuery } from "@tanstack/react-query";
import { useId, useState, type KeyboardEvent } from "react";
import { searchNames } from "../api";

/** What the pilot chose: an id, and the catalog name when the choice came from a hit. */
export interface Picked {
  id: string;
  name: string | null;
}

interface Props {
  label: string;
  kind: "type" | "station";
  /** What the box shows. */
  text: string;
  picked: Picked | null;
  onChange: (text: string, picked: Picked | null) => void;
  invalid?: boolean;
  /** Words for the typed-id option, e.g. "location id" gives "Use location id 123". */
  idWord: string;
  /** Words for "nothing matched". */
  noMatch: string;
}

const ID = /^[1-9]\d{0,18}$/;

/**
 * A text box that searches the catalog by name while the pilot types (WAI-ARIA combobox with a list
 * popup: arrows move, Enter chooses, Escape closes). A typed id is always allowed, because a
 * structure has no catalog name. Nothing is chosen until the pilot chooses it.
 */
export function NameSearch({ label, kind, text, picked, onChange, invalid, idWord, noMatch }: Props) {
  const uid = useId();
  const inputId = `${uid}-input`;
  const listId = `${uid}-list`;
  const noteId = `${uid}-note`;
  const [open, setOpen] = useState(false);
  const [active, setActive] = useState(-1);
  const needle = text.trim();
  const searching = open && needle !== "" && picked === null;
  const query = useQuery({
    queryKey: ["planner", "search", kind, needle],
    queryFn: () => searchNames(kind, needle),
    enabled: searching,
    staleTime: 60_000,
  });
  const hits = searching && query.data?.kind === "ok" ? query.data.hits : [];
  const failed = searching && query.data !== undefined && query.data.kind !== "ok";
  const asId = searching && ID.test(needle) ? needle : null;
  const options: (Picked & { typed?: boolean })[] = [
    ...hits.map((h) => ({ id: h.id, name: h.name })),
    ...(asId ? [{ id: asId, name: null, typed: true }] : []),
  ];
  const showList = searching && options.length > 0;
  const optionId = (i: number) => `${uid}-opt-${i}`;
  const note = !searching
    ? null
    : failed
      ? "The search could not be read right now. You can still type an id."
      : query.data?.kind === "ok" && hits.length === 0
        ? noMatch
        : null;

  const choose = (o: Picked) => {
    onChange(o.name ?? o.id, o);
    setOpen(false);
    setActive(-1);
  };
  const onKey = (e: KeyboardEvent<HTMLInputElement>) => {
    if (e.key === "ArrowDown") {
      e.preventDefault();
      setOpen(true);
      setActive((a) => (options.length === 0 ? -1 : Math.min(a + 1, options.length - 1)));
    } else if (e.key === "ArrowUp") {
      e.preventDefault();
      setActive((a) => (options.length === 0 ? -1 : Math.max(a - 1, 0)));
    } else if (e.key === "Enter" && showList && active >= 0 && options[active]) {
      e.preventDefault();
      choose(options[active]);
    } else if (e.key === "Escape" && open) {
      e.preventDefault();
      setOpen(false);
      setActive(-1);
    }
  };

  return (
    // The label is a sibling of the list, not its parent: a wrapping label would put every option
    // into the box's accessible name while the list is open.
    <div className="combo">
      <label htmlFor={inputId}>{label}</label>
      <input
        id={inputId}
        role="combobox"
        aria-autocomplete="list"
        aria-expanded={showList}
        aria-controls={showList ? listId : undefined}
        aria-activedescendant={showList && active >= 0 ? optionId(active) : undefined}
        aria-describedby={note ? noteId : undefined}
        aria-invalid={invalid || undefined}
        autoComplete="off"
        value={text}
        onChange={(e) => {
          onChange(e.target.value, null);
          setOpen(true);
          setActive(-1);
        }}
        onKeyDown={onKey}
        onBlur={() => {
          setOpen(false);
          setActive(-1);
        }}
      />
      {note && (
        <span id={noteId} className="muted combo__note" role="status">
          {note}
        </span>
      )}
      {showList && (
        <ul id={listId} role="listbox" aria-label={label} className="combo__list">
          {options.map((o, i) => (
            <li
              key={`${o.typed ? "id" : "hit"}:${o.id}`}
              id={optionId(i)}
              role="option"
              aria-selected={i === active}
              className={i === active ? "combo__option is-active" : "combo__option"}
              // Keep the focus in the input: a blur here would close the list before the click lands.
              onMouseDown={(e) => e.preventDefault()}
              onClick={() => choose(o)}
            >
              {o.typed ? (
                `Use ${idWord} ${o.id}`
              ) : (
                <>
                  <span>{o.name}</span> <span className="muted id-note">{o.id}</span>
                </>
              )}
            </li>
          ))}
        </ul>
      )}
    </div>
  );
}
