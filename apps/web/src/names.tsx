import { createContext, useContext } from "react";
import type { CatalogNames } from "./api";

/**
 * Names for ids, from the catalog. An id with no name (unknown, a structure, or the names could not
 * be read) shows as its id in words, never as nothing; a known name carries its id as secondary text.
 */
export interface NameBook {
  type: (id: number) => string | null;
  station: (id: string) => string | null;
}
export const NO_NAMES: NameBook = { type: () => null, station: () => null };
export const NamesContext = createContext<NameBook>(NO_NAMES);
export const useNames = () => useContext(NamesContext);

export function bookOf(names: CatalogNames | null): NameBook {
  return names ? { type: (id) => names.types[String(id)] ?? null, station: (id) => names.stations[id] ?? null } : NO_NAMES;
}

/** The plain words for an item, for labels and sentences. */
export const itemText = (b: NameBook, id: number) => b.type(id) ?? `Item ${id}`;
/** The plain words for a place: its name, else "<word> <id>" (word is "hub" or "location"). */
export const placeText = (b: NameBook, id: string, word: string) => b.station(id) ?? `${word} ${id}`;

export const IdNote = ({ id }: { id: string | number }) => <span className="id-note">(ID {id})</span>;

/** An item for the eye: name with its id beside it, or "Item <id>" when the name is unknown. */
export function ItemName({ id, note = true }: { id: number; note?: boolean }) {
  const name = useNames().type(id);
  if (name === null) return <>Item {id}</>;
  return note ? (
    <>
      {name} <IdNote id={id} />
    </>
  ) : (
    <>{name}</>
  );
}

export function PlaceName({ id, word }: { id: string; word: string }) {
  const name = useNames().station(id);
  if (name === null) return <>{word} {id}</>;
  return (
    <>
      {name} <IdNote id={id} />
    </>
  );
}
