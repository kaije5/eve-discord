import {
  columnFilteringFeature,
  createFilteredRowModel,
  createPaginatedRowModel,
  createSortedRowModel,
  filterFns,
  globalFilteringFeature,
  rowPaginationFeature,
  rowSortingFeature,
  sortFns,
  tableFeatures,
  useTable,
  type ColumnDef,
  type PaginationState,
  type Row as TableRow,
  type RowData,
  type SortingState,
} from "@tanstack/react-table";
import { useId, useMemo, useRef, useState, type ReactNode } from "react";
import { Button } from "./Button";

const features = tableFeatures({
  rowSortingFeature,
  columnFilteringFeature,
  globalFilteringFeature,
  rowPaginationFeature,
  sortedRowModel: createSortedRowModel(),
  filteredRowModel: createFilteredRowModel(),
  paginatedRowModel: createPaginatedRowModel(),
  sortFns,
  filterFns,
});

export interface Column<Row> {
  /** Optional stable column identifier (defaults to `header`). */
  id?: string;
  header: string;
  /** Figures are right-aligned with tabular numerals. */
  numeric?: boolean;
  /** Plain value used by TanStack Table for sorting and, unless `searchValue` is set, global search. */
  sortValue?: (row: Row) => string | number | bigint | null | undefined;
  /** Optional plain value used by TanStack Table for global search without changing sorting. */
  searchValue?: (row: Row) => string | number | bigint | null | undefined;
  /** Whether clicking the header sorts this column. Defaults to true when `sortValue` is set. */
  sortable?: boolean;
  cell: (row: Row) => ReactNode;
}

function SortIcon({ direction }: { direction: false | "asc" | "desc" }) {
  return (
    <svg
      className={direction ? "table__sort-icon table__sort-icon--active" : "table__sort-icon"}
      width="14"
      height="14"
      viewBox="0 0 14 14"
      fill="none"
      aria-hidden="true"
    >
      <path
        d="M4.25 5.25L7 2.5L9.75 5.25"
        stroke="currentColor"
        strokeWidth="1.5"
        strokeLinecap="round"
        strokeLinejoin="round"
        opacity={direction === "desc" ? 0.3 : 1}
      />
      <path
        d="M4.25 8.75L7 11.5L9.75 8.75"
        stroke="currentColor"
        strokeWidth="1.5"
        strokeLinecap="round"
        strokeLinejoin="round"
        opacity={direction === "asc" ? 0.3 : 1}
      />
    </svg>
  );
}

function compareBigInts(a: unknown, b: unknown): number | null {
  if (typeof a === "bigint" || typeof b === "bigint") {
    if (typeof a === "bigint" && typeof b === "bigint") {
      return a < b ? -1 : a > b ? 1 : 0;
    }
    return typeof a === "bigint" ? 1 : -1;
  }
  return null;
}

export function DataTable<Row extends RowData>({
  caption,
  columns,
  rows,
  rowKey,
  scrollable = false,
  searchable = false,
  searchPlaceholder = "Filter rows…",
  pageSize,
  emptyMessage = "No matching rows.",
}: {
  caption: string;
  columns: Column<Row>[];
  rows: Row[];
  rowKey: (row: Row) => string;
  /** A wide table scrolls sideways on a narrow screen, so it must take keyboard focus to be read. */
  scrollable?: boolean;
  /** Adds a client-side filter input powered by TanStack Table. */
  searchable?: boolean;
  searchPlaceholder?: string;
  /** Enables pagination when set and rows exceed this count. */
  pageSize?: number;
  emptyMessage?: string;
}) {
  const searchId = useId();
  const [sorting, setSorting] = useState<SortingState>([]);
  const [globalFilter, setGlobalFilter] = useState("");
  const effectivePageSize = pageSize ?? Math.max(rows.length, 1);
  const [pagination, setPagination] = useState<PaginationState>({
    pageIndex: 0,
    pageSize: effectivePageSize,
  });

  const colMeta = useMemo(() => {
    const map = new Map<string, Column<Row>>();
    for (const c of columns) map.set(c.id ?? c.header, c);
    return map;
  }, [columns]);
  const colMetaRef = useRef(colMeta);
  colMetaRef.current = colMeta;

  // Keep column definitions structurally stable by column key while reading fresh cell/sort
  // callbacks from colMetaRef, so parent state updates (like active selection or busy flags)
  // always re-render cells without resetting table state.
  const colSignature = columns
    .map((c) => `${c.id ?? c.header}:${c.header}:${c.sortable ?? c.sortValue !== undefined}:${c.searchValue !== undefined}`)
    .join("|");

  const columnDefs = useMemo<ColumnDef<typeof features, Row, unknown>[]>(
    () =>
      columns.map((c) => {
        const id = c.id ?? c.header;
        const canSort = c.sortable ?? c.sortValue !== undefined;
        return {
          id,
          header: c.header,
          accessorFn: (row) => colMetaRef.current.get(id)?.sortValue?.(row) ?? null,
          enableSorting: canSort,
          sortDescFirst: c.numeric ? true : undefined,
          sortingFn: (rowA: TableRow<typeof features, Row>, rowB: TableRow<typeof features, Row>, columnId: string) => {
            const big = compareBigInts(rowA.getValue(columnId), rowB.getValue(columnId));
            if (big !== null) return big;
            return sortFns.alphanumeric(rowA, rowB, columnId);
          },
          enableGlobalFilter: c.searchValue !== undefined || c.sortValue !== undefined,
          cell: (ctx) => colMetaRef.current.get(id)?.cell(ctx.row.original) ?? null,
        };
      }),
    // eslint-disable-next-line react-hooks/exhaustive-deps
    [colSignature],
  );

  const activePagination: PaginationState = pageSize
    ? { pageIndex: pagination.pageIndex, pageSize }
    : { pageIndex: 0, pageSize: Math.max(rows.length, 1) };

  const table = useTable<typeof features, Row>({
    features,
    data: rows,
    columns: columnDefs,
    getRowId: (row) => rowKey(row),
    globalFilterFn: (row, columnId, filterValue) => {
      const search = String(filterValue).toLowerCase();
      const meta = colMetaRef.current.get(columnId);
      const raw = meta?.searchValue ? meta.searchValue(row.original) : row.getValue(columnId);
      return raw !== null && raw !== undefined && String(raw).toLowerCase().includes(search);
    },
    state: {
      sorting,
      globalFilter,
      pagination: activePagination,
    },
    onSortingChange: setSorting,
    onGlobalFilterChange: (updater) => {
      setGlobalFilter(updater);
      setPagination((p) => ({ ...p, pageIndex: 0 }));
    },
    onPaginationChange: setPagination,
  });

  const filteredCount = table.getFilteredRowModel().rows.length;
  const visibleRows = table.getRowModel().rows;
  const showPagination = Boolean(pageSize && filteredCount > pageSize);
  const pageCount = table.getPageCount();
  const currentPage = activePagination.pageIndex + 1;

  return (
    <div className="data-table">
      {searchable && (
        <div className="table-toolbar">
          <label className="table-search" htmlFor={searchId}>
            <span className="sr-only">Filter {caption}</span>
            <input
              id={searchId}
              type="search"
              className="table-search__input"
              value={globalFilter}
              onChange={(e) => {
                setGlobalFilter(e.target.value);
                setPagination((p) => ({ ...p, pageIndex: 0 }));
              }}
              placeholder={searchPlaceholder}
            />
          </label>
          <p className="table-toolbar__count muted" role="status">
            {globalFilter.trim()
              ? `Showing ${filteredCount} of ${rows.length}`
              : `${rows.length} ${rows.length === 1 ? "row" : "rows"}`}
          </p>
        </div>
      )}
      <div
        className="table-wrap"
        {...(scrollable ? { tabIndex: 0, role: "region", "aria-label": caption } : {})}
      >
        <table className="table">
          <caption>{caption}</caption>
          <thead>
            {table.getHeaderGroups().map((headerGroup) => (
              <tr key={headerGroup.id}>
                {headerGroup.headers.map((header) => {
                  const meta = colMeta.get(header.column.id);
                  const numeric = meta?.numeric;
                  const canSort = header.column.getCanSort();
                  const sorted = header.column.getIsSorted();
                  const ariaSort = canSort
                    ? sorted === "asc"
                      ? "ascending"
                      : sorted === "desc"
                        ? "descending"
                        : "none"
                    : undefined;
                  return (
                    <th
                      key={header.id}
                      scope="col"
                      className={numeric ? "num" : undefined}
                      aria-sort={ariaSort}
                    >
                      {canSort ? (
                        <button
                          type="button"
                          className={numeric ? "table__sort table__sort--num" : "table__sort"}
                          onClick={header.column.getToggleSortingHandler()}
                        >
                          <span>
                            <table.FlexRender header={header} />
                          </span>
                          <SortIcon direction={sorted} />
                        </button>
                      ) : (
                        <table.FlexRender header={header} />
                      )}
                    </th>
                  );
                })}
              </tr>
            ))}
          </thead>
          <tbody>
            {visibleRows.length === 0 ? (
              <tr>
                <td colSpan={columns.length} className="muted">
                  {emptyMessage}
                </td>
              </tr>
            ) : (
              visibleRows.map((row) => (
                <tr key={row.id}>
                  {row.getAllCells().map((cell) => {
                    const meta = colMeta.get(cell.column.id);
                    return (
                      <td key={cell.id} className={meta?.numeric ? "num figure" : undefined}>
                        <table.FlexRender cell={cell} />
                      </td>
                    );
                  })}
                </tr>
              ))
            )}
          </tbody>
        </table>
      </div>
      {showPagination && (
        <div className="table-pagination" role="navigation" aria-label={`${caption} pages`}>
          <Button
            disabled={!table.getCanPreviousPage()}
            onClick={() => table.previousPage()}
          >
            Previous
          </Button>
          <span className="muted figure">
            Page {currentPage} of {pageCount}
          </span>
          <Button
            disabled={!table.getCanNextPage()}
            onClick={() => table.nextPage()}
          >
            Next
          </Button>
        </div>
      )}
    </div>
  );
}
