import type { ReactNode } from "react";

export interface Column<Row> {
  header: string;
  /** Figures are right-aligned with tabular numerals. */
  numeric?: boolean;
  cell: (row: Row) => ReactNode;
}

export function DataTable<Row>({
  caption,
  columns,
  rows,
  rowKey,
  scrollable = false,
}: {
  caption: string;
  columns: Column<Row>[];
  rows: Row[];
  rowKey: (row: Row) => string;
  /** A wide table scrolls sideways on a narrow screen, so it must take keyboard focus to be read. */
  scrollable?: boolean;
}) {
  return (
    <div
      className="table-wrap"
      {...(scrollable ? { tabIndex: 0, role: "region", "aria-label": caption } : {})}
    >
      <table className="table">
        <caption>{caption}</caption>
        <thead>
          <tr>
            {columns.map((c) => (
              <th key={c.header} scope="col" className={c.numeric ? "num" : undefined}>
                {c.header}
              </th>
            ))}
          </tr>
        </thead>
        <tbody>
          {rows.map((row) => (
            <tr key={rowKey(row)}>
              {columns.map((c) => (
                <td key={c.header} className={c.numeric ? "num figure" : undefined}>
                  {c.cell(row)}
                </td>
              ))}
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}
