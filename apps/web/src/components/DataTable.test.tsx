import { render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { describe, expect, it } from "vitest";
import { DataTable } from "./DataTable";

interface Item {
  id: string;
  name: string;
  qty: number;
}

const rows: Item[] = [
  { id: "1", name: "Pyerite", qty: 500 },
  { id: "2", name: "Tritanium", qty: 100 },
  { id: "3", name: "Mexallon", qty: 250 },
];

describe("DataTable (TanStack Table)", () => {
  it("sorts columns ascending and descending with aria-sort", async () => {
    render(
      <DataTable
        caption="Minerals"
        rows={rows}
        rowKey={(r) => r.id}
        columns={[
          { header: "Item", sortValue: (r) => r.name, cell: (r) => r.name },
          { header: "Quantity", numeric: true, sortValue: (r) => r.qty, cell: (r) => r.qty },
        ]}
      />,
    );

    const qtyHeader = screen.getByRole("columnheader", { name: "Quantity" });
    expect(qtyHeader).toHaveAttribute("aria-sort", "none");

    const sortBtn = within(qtyHeader).getByRole("button", { name: "Quantity" });
    await userEvent.click(sortBtn);
    expect(qtyHeader).toHaveAttribute("aria-sort", "descending");
    let bodyRows = screen.getAllByRole("row").slice(1);
    expect(bodyRows.map((r) => r.textContent)).toEqual(["Pyerite500", "Mexallon250", "Tritanium100"]);

    await userEvent.click(sortBtn);
    expect(qtyHeader).toHaveAttribute("aria-sort", "ascending");
    bodyRows = screen.getAllByRole("row").slice(1);
    expect(bodyRows.map((r) => r.textContent)).toEqual(["Tritanium100", "Mexallon250", "Pyerite500"]);
  });

  it("filters rows when searchable is enabled", async () => {
    render(
      <DataTable
        caption="Minerals"
        searchable
        searchPlaceholder="Filter minerals…"
        rows={rows}
        rowKey={(r) => r.id}
        columns={[
          { header: "Item", sortValue: (r) => r.name, cell: (r) => r.name },
          { header: "Quantity", numeric: true, sortValue: (r) => r.qty, cell: (r) => r.qty },
        ]}
      />,
    );

    const input = screen.getByPlaceholderText("Filter minerals…");
    await userEvent.type(input, "trit");
    expect(screen.getByRole("status")).toHaveTextContent("Showing 1 of 3");
    const bodyRows = screen.getAllByRole("row").slice(1);
    expect(bodyRows).toHaveLength(1);
    expect(bodyRows[0]).toHaveTextContent("Tritanium");
  });

  it("uses searchValue for global filtering without changing sortValue ordering", async () => {
    const detailed = [
      { id: "1", name: "Beta", place: "Amarr VIII" },
      { id: "2", name: "Alpha", place: "Jita IV" },
    ];
    render(
      <DataTable
        caption="Shipments"
        searchable
        searchPlaceholder="Filter shipments…"
        rows={detailed}
        rowKey={(r) => r.id}
        columns={[
          {
            header: "Name",
            sortValue: (r) => r.name,
            searchValue: (r) => `${r.name} ${r.place}`,
            cell: (r) => (
              <>
                {r.name} ({r.place})
              </>
            ),
          },
        ]}
      />,
    );

    const nameHeader = screen.getByRole("columnheader", { name: "Name" });
    await userEvent.click(within(nameHeader).getByRole("button", { name: "Name" }));
    expect(screen.getAllByRole("row").slice(1).map((r) => r.textContent)).toEqual([
      "Alpha (Jita IV)",
      "Beta (Amarr VIII)",
    ]);

    await userEvent.type(screen.getByPlaceholderText("Filter shipments…"), "amarr");
    const filtered = screen.getAllByRole("row").slice(1);
    expect(filtered).toHaveLength(1);
    expect(filtered[0]).toHaveTextContent("Beta (Amarr VIII)");
  });

  it("paginates rows when pageSize is smaller than the row count", async () => {
    render(
      <DataTable
        caption="Minerals"
        pageSize={2}
        rows={rows}
        rowKey={(r) => r.id}
        columns={[{ header: "Item", sortValue: (r) => r.name, cell: (r) => r.name }]}
      />,
    );

    expect(screen.getByText("Page 1 of 2")).toBeInTheDocument();
    expect(screen.getAllByRole("row").slice(1)).toHaveLength(2);
    expect(screen.getByRole("button", { name: "Previous" })).toBeDisabled();

    await userEvent.click(screen.getByRole("button", { name: "Next" }));
    expect(screen.getByText("Page 2 of 2")).toBeInTheDocument();
    expect(screen.getAllByRole("row").slice(1)).toHaveLength(1);
    expect(screen.getByRole("button", { name: "Next" })).toBeDisabled();
  });

  it("sorts BigInt values above Number.MAX_SAFE_INTEGER exactly", async () => {
    const bigRows = [
      { id: "a", label: "Mid", value: 9007199254740992n },
      { id: "b", label: "High", value: 9007199254740993n },
      { id: "c", label: "Unknown", value: null as bigint | null },
    ];
    render(
      <DataTable
        caption="Big figures"
        rows={bigRows}
        rowKey={(r) => r.id}
        columns={[
          { header: "Name", cell: (r) => r.label },
          {
            header: "Amount",
            numeric: true,
            sortValue: (r) => r.value,
            cell: (r) => (r.value === null ? "Unknown" : r.value.toString()),
          },
        ]}
      />,
    );

    const amountBtn = within(screen.getByRole("columnheader", { name: "Amount" })).getByRole("button", {
      name: "Amount",
    });
    // Numeric columns sort descending first, placing High (..93) strictly before Mid (..92) and Unknown last.
    await userEvent.click(amountBtn);
    expect(screen.getAllByRole("row").slice(1).map((r) => r.textContent)).toEqual([
      "High9007199254740993",
      "Mid9007199254740992",
      "UnknownUnknown",
    ]);

    await userEvent.click(amountBtn);
    expect(screen.getAllByRole("row").slice(1).map((r) => r.textContent)).toEqual([
      "UnknownUnknown",
      "Mid9007199254740992",
      "High9007199254740993",
    ]);
  });
});
