import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useCallback, useEffect, useState, type FormEvent, type Ref } from "react";
import { Button, DataTable, Notice, StatusChip } from "./components";
import { EnsureQueryClient } from "./queryClient";
import {
  FINANCE_CATEGORIES,
  addFinanceLot,
  addFinanceSale,
  addFinanceTransfer,
  classifyFinanceRecord,
  deleteFinanceRecord,
  fetchFinance,
  setFinanceSaleFees,
  type FinanceCategory,
  type FinanceChange,
  type FinanceLotInput,
  type FinanceOverview,
  type FinanceResult,
  type FinanceSale,
  type FinanceSaleInput,
  type FinanceTransfer,
  type FinanceTransferInput,
  type FinanceTransferKind,
  type FinanceUnresolvedReason,
  type Me,
} from "./api";

const number = new Intl.NumberFormat("en-US");
const MAX_QUANTITY = 1_000_000_000_000;
const MAX_TYPE_ID = 4_294_967_295;
const MAX_NOTE = 80;
const ISK_INPUT = /^\d+(\.\d{1,2})?$/;
const CHAR_ID = /^\d{1,18}$/;

/** ISK hundredths as text, exact and with thousands separators. Never goes through a float. */
export function formatIsk(hundredths: string): string {
  let value: bigint;
  try {
    value = BigInt(hundredths);
  } catch {
    return "unknown";
  }
  const negative = value < 0n;
  const abs = negative ? -value : value;
  const whole = (abs / 100n).toString().replace(/\B(?=(\d{3})+(?!\d))/g, ",");
  const cents = (abs % 100n).toString().padStart(2, "0");
  return `${negative ? "−" : ""}${whole}.${cents}`;
}

/** Exact integer count from text, with thousands separators. Never goes through a float. */
export function formatCount(raw: string): string {
  let value: bigint;
  try {
    value = BigInt(raw);
  } catch {
    return "unknown";
  }
  const negative = value < 0n;
  const abs = negative ? -value : value;
  const formatted = abs.toString().replace(/\B(?=(\d{3})+(?!\d))/g, ",");
  return `${negative ? "−" : ""}${formatted}`;
}

/** Convert ISK hundredths text into plain editable ISK text (e.g. "320" -> "3.20"), exact via BigInt. */
function editableIsk(hundredths: string | null): string {
  if (hundredths === null) return "";
  try {
    const value = BigInt(hundredths);
    if (value < 0n) return "";
    const whole = (value / 100n).toString();
    const cents = (value % 100n).toString().padStart(2, "0");
    return `${whole}.${cents}`;
  } catch {
    return "";
  }
}

function stamp(ms: string | null): string | null {
  if (ms === null) return null;
  const d = new Date(Number(ms));
  return Number.isNaN(d.getTime()) ? null : d.toISOString().slice(0, 16).replace("T", " ") + " UTC";
}

function whole(text: string, min: number, max: number): number | null {
  const trimmed = text.trim();
  if (!/^\d+$/.test(trimmed)) return null;
  const n = Number(trimmed);
  return Number.isSafeInteger(n) && n >= min && n <= max ? n : null;
}

function toBigInt(raw: string | null): bigint | null {
  if (raw === null) return null;
  try {
    return BigInt(raw);
  } catch {
    return null;
  }
}

/** Parses an optional UTC date-time string (`YYYY-MM-DDTHH:MM[:SS]`) into unix milliseconds text. */
export function parseUtcDateTime(text: string): string | null | "invalid" {
  const trimmed = text.trim();
  if (trimmed === "") return null;
  const match = /^(\d{4})-(\d{2})-(\d{2})[T ](\d{2}):(\d{2})(?::(\d{2}))?$/.exec(trimmed);
  if (!match) return "invalid";
  const y = Number(match[1]);
  const m = Number(match[2]);
  const d = Number(match[3]);
  const hh = Number(match[4]);
  const mm = Number(match[5]);
  const ss = match[6] ? Number(match[6]) : 0;
  if (m < 1 || m > 12 || d < 1 || d > 31 || hh > 23 || mm > 59 || ss > 59) return "invalid";
  const at = Date.UTC(y, m - 1, d, hh, mm, ss, 0);
  if (Number.isNaN(at)) return "invalid";
  const check = new Date(at);
  if (check.getUTCFullYear() !== y || check.getUTCMonth() !== m - 1 || check.getUTCDate() !== d) {
    return "invalid";
  }
  return String(at);
}

const CATEGORY_LABEL: Record<FinanceCategory, string> = {
  unclassified: "Unclassified",
  gas: "Gas",
  pi: "PI",
  manufacturing: "Manufacturing",
  ratting: "Ratting",
  hauling: "Hauling",
  trading: "Trading",
  other: "Other",
};

const REASON_INFO: Record<
  FinanceUnresolvedReason,
  { chip: string; tone: "caution" | "problem"; detail: string }
> = {
  basis_unknown: {
    chip: "Basis unknown",
    tone: "caution",
    detail: "Cost basis is missing for some or all units.",
  },
  fees_unreconciled: {
    chip: "Fees unreconciled",
    tone: "caution",
    detail: "Fees are not confirmed yet. Enter fees or wait for the wallet journal tax row.",
  },
  journal_mismatch: {
    chip: "Journal mismatch",
    tone: "problem",
    detail: "The wallet journal amount disagrees with the market transaction.",
  },
};

type RunChange = (change: Promise<FinanceChange>) => Promise<boolean>;

/**
 * The Finance view (P09). When rendered as a dedicated page (`asPage`), renders an `<h1>` and
 * explains when the finance module is turned off; as an embedded panel, returns `null` when off.
 */
export function FinancePanel(props: {
  me: Me;
  onExpired: () => void;
  asPage?: boolean;
  headingRef?: Ref<HTMLHeadingElement>;
}) {
  return (
    <EnsureQueryClient>
      <FinancePanelInner {...props} />
    </EnsureQueryClient>
  );
}

function FinancePanelInner({
  me,
  onExpired,
  asPage = false,
  headingRef,
}: {
  me: Me;
  onExpired: () => void;
  asPage?: boolean;
  headingRef?: Ref<HTMLHeadingElement>;
}) {
  const queryClient = useQueryClient();
  const moduleOff = me.modules?.finance === false;
  const [refreshFailed, setRefreshFailed] = useState(false);
  const query = useQuery<FinanceResult>({
    queryKey: ["finance", me.workspace.id],
    queryFn: async () => {
      const next = await fetchFinance();
      if (next.kind === "unavailable") {
        // Keep the last loaded overview on a refresh failure so unfinished form entries stay intact.
        const prev = queryClient.getQueryData<FinanceResult>(["finance", me.workspace.id]);
        if (prev?.kind === "ok") {
          setRefreshFailed(true);
          return prev;
        }
      } else {
        setRefreshFailed(false);
      }
      return next;
    },
    enabled: !moduleOff,
  });
  const [problem, setProblem] = useState<string | null>(null);

  useEffect(() => {
    if (query.data?.kind === "signed-out") onExpired();
  }, [query.data, onExpired]);

  const reload = useCallback(async () => {
    await queryClient.invalidateQueries({ queryKey: ["finance", me.workspace.id] });
  }, [queryClient, me.workspace.id]);

  const run: RunChange = async (change) => {
    setProblem(null);
    const outcome = await change;
    if (outcome.kind === "ok") {
      await reload();
      return true;
    }
    if (outcome.kind === "expired") onExpired();
    else if (outcome.kind === "rejected") setProblem(outcome.message);
    else if (outcome.kind === "conflict") {
      setProblem("That record changed. The list is up to date now; try again.");
      await reload();
    } else {
      setProblem("Could not save. Check your connection and try again.");
    }
    return false;
  };

  const Heading = asPage ? "h1" : "h2";
  const SubHeading = asPage ? "h2" : "h3";
  const SubSubHeading = asPage ? "h3" : "h4";

  if (moduleOff || query.data?.kind === "off") {
    if (!asPage) return null;
    return (
      <section aria-labelledby="finance-heading" className="page finance">
        <Heading id="finance-heading" ref={headingRef} tabIndex={-1}>
          Finance
        </Heading>
        <Notice role="status" tone="caution">
          Finance is turned off on this server.
        </Notice>
      </section>
    );
  }

  if (query.isPending) {
    return asPage ? (
      <section aria-labelledby="finance-heading" className="page finance">
        <Heading id="finance-heading" ref={headingRef} tabIndex={-1}>
          Finance
        </Heading>
        <p className="muted" role="status">
          Loading finance…
        </p>
      </section>
    ) : (
      <p className="muted" role="status">
        Loading finance…
      </p>
    );
  }

  const result = query.data;
  if (!result || result.kind === "signed-out") return null;

  if (result.kind === "unavailable") {
    return asPage ? (
      <section aria-labelledby="finance-heading" className="page finance">
        <Heading id="finance-heading" ref={headingRef} tabIndex={-1}>
          Finance
        </Heading>
        <Notice role="alert" tone="caution">
          Finance is unavailable right now. Reload the page to try again.
        </Notice>
      </section>
    ) : (
      <Notice role="alert" tone="caution">
        Finance is unavailable right now. Reload the page to try again.
      </Notice>
    );
  }

  const data = result.finance;
  const csrf = me.csrf_token;
  const nameOf = (id: string) => me.characters.find((c) => c.id === id)?.name ?? `Character ${id}`;
  const unresolvedSales = data.sales.filter((s) => s.status === "unresolved");
  const realizedSales = data.sales.filter((s) => s.status === "realized");

  return (
    <section aria-labelledby="finance-heading" className={asPage ? "page finance" : "finance"}>
      <Heading id="finance-heading" ref={headingRef} tabIndex={asPage ? -1 : undefined}>
        Finance
      </Heading>
      <p className="muted">
        Tracks realized results from your purchases and sales. Nothing here moves ISK or goods, and
        unresolved sales are never counted as profit.
      </p>

      {!data.imports_enabled && (
        <Notice role="status" tone="caution">
          Wallet imports are switched off. Manual records still work, and anything imported earlier
          stays visible.
        </Notice>
      )}

      {refreshFailed && (
        <Notice role="alert" tone="caution">
          Could not refresh finance data. What you see may be out of date.
        </Notice>
      )}

      {problem && (
        <Notice role="alert" tone="problem">
          {problem}
        </Notice>
      )}

      <WalletSources data={data} nameOf={nameOf} />
      <SummaryStrip data={data} />

      <SubHeading>Unresolved sales</SubHeading>
      <p className="muted">
        Sales with an unknown cost basis, unconfirmed fees, or a wallet journal mismatch. Their
        proceeds are shown separately and are not counted as profit.
      </p>
      {unresolvedSales.length === 0 ? (
        <p className="muted">No unresolved sales.</p>
      ) : (
        <DataTable
          caption="Unresolved sales"
          scrollable
          searchable={asPage}
          searchPlaceholder="Filter unresolved sales…"
          pageSize={asPage ? 25 : undefined}
          rows={unresolvedSales}
          rowKey={(s) => s.id}
          columns={[
            {
              header: "Item",
              sortValue: (s) => s.type_id,
              searchValue: (s) =>
                `Type ${s.type_id} ${s.origin} ${s.character_id ? nameOf(s.character_id) : ""} ${CATEGORY_LABEL[s.category]}`,
              cell: (s) => (
                <>
                  <strong>{`Type ${s.type_id}`}</strong>{" "}
                  <StatusChip>{s.origin === "manual" ? "Manual" : "Wallet"}</StatusChip>
                  <span className="obligation-part muted">
                    {s.character_id ? `${nameOf(s.character_id)} · ` : ""}
                    {stamp(s.sold_at_unix_ms) ?? "Unknown time"}
                  </span>
                </>
              ),
            },
            {
              header: "Qty",
              numeric: true,
              sortValue: (s) => toBigInt(s.quantity),
              cell: (s) => formatCount(s.quantity),
            },
            {
              header: "Proceeds",
              numeric: true,
              sortValue: (s) => toBigInt(s.gross),
              cell: (s) => (
                <>
                  <span className="figure">{`${formatIsk(s.gross)} ISK`}</span>
                  <span className="obligation-part muted">{`${formatIsk(s.unit_price)} ISK/u`}</span>
                </>
              ),
            },
            {
              header: "Cost basis",
              numeric: true,
              sortValue: (s) => toBigInt(s.basis),
              cell: (s) => (
                <>
                  <span className="figure">{`${formatIsk(s.basis)} ISK`}</span>
                  {s.unknown_quantity !== "0" && (
                    <span className="obligation-part">
                      <StatusChip tone="caution">{`${formatCount(s.unknown_quantity)} units unknown`}</StatusChip>
                    </span>
                  )}
                </>
              ),
            },
            {
              header: "Fees",
              numeric: true,
              sortValue: (s) => toBigInt(s.fees),
              cell: (s) => (
                <SaleFeesControl
                  key={`${s.id}:${s.version}`}
                  sale={s}
                  onSave={(fees) => run(setFinanceSaleFees(s.id, fees, s.version, csrf))}
                />
              ),
            },
            {
              header: "Reason",
              sortValue: (s) => (s.reason ? REASON_INFO[s.reason].chip : ""),
              cell: (s) => {
                const info = s.reason ? REASON_INFO[s.reason] : null;
                return info ? (
                  <>
                    <StatusChip tone={info.tone}>{info.chip}</StatusChip>
                    <span className="obligation-part muted">{info.detail}</span>
                  </>
                ) : (
                  <StatusChip tone="caution">Unresolved</StatusChip>
                );
              },
            },
            {
              header: "Activity",
              sortValue: (s) => CATEGORY_LABEL[s.category],
              cell: (s) => (
                <CategorySelect
                  label={`Activity for sale of Type ${s.type_id}`}
                  value={s.category}
                  onChange={(category) => run(classifyFinanceRecord("sales", s.id, category, s.version, csrf))}
                />
              ),
            },
            {
              header: "Actions",
              cell: (s) =>
                s.origin === "manual" ? (
                  <DeleteControl
                    label={`sale of Type ${s.type_id}`}
                    onDelete={() => run(deleteFinanceRecord("sales", s.id, csrf))}
                  />
                ) : (
                  <span className="muted">Imported from wallet</span>
                ),
            },
          ]}
        />
      )}

      <SubHeading>Realized sales</SubHeading>
      {realizedSales.length === 0 ? (
        <p className="muted">
          No realized sales yet. A sale appears here once its cost basis and fees are confirmed.
        </p>
      ) : (
        <DataTable
          caption="Realized sales"
          scrollable
          searchable={asPage}
          searchPlaceholder="Filter realized sales…"
          pageSize={asPage ? 25 : undefined}
          rows={realizedSales}
          rowKey={(s) => s.id}
          columns={[
            {
              header: "Item",
              sortValue: (s) => s.type_id,
              searchValue: (s) =>
                `Type ${s.type_id} ${s.origin} ${s.character_id ? nameOf(s.character_id) : ""} ${CATEGORY_LABEL[s.category]}`,
              cell: (s) => (
                <>
                  <strong>{`Type ${s.type_id}`}</strong>{" "}
                  <StatusChip>{s.origin === "manual" ? "Manual" : "Wallet"}</StatusChip>
                  <span className="obligation-part muted">
                    {s.character_id ? `${nameOf(s.character_id)} · ` : ""}
                    {stamp(s.sold_at_unix_ms) ?? "Unknown time"}
                  </span>
                </>
              ),
            },
            {
              header: "Qty",
              numeric: true,
              sortValue: (s) => toBigInt(s.quantity),
              cell: (s) => formatCount(s.quantity),
            },
            {
              header: "Proceeds",
              numeric: true,
              sortValue: (s) => toBigInt(s.gross),
              cell: (s) => (
                <>
                  <span className="figure">{`${formatIsk(s.gross)} ISK`}</span>
                  <span className="obligation-part muted">{`${formatIsk(s.unit_price)} ISK/u`}</span>
                </>
              ),
            },
            {
              header: "Cost basis",
              numeric: true,
              sortValue: (s) => toBigInt(s.basis),
              cell: (s) => `${formatIsk(s.basis)} ISK`,
            },
            {
              header: "Fees",
              numeric: true,
              sortValue: (s) => toBigInt(s.fees),
              cell: (s) => (
                <SaleFeesControl
                  key={`${s.id}:${s.version}`}
                  sale={s}
                  onSave={(fees) => run(setFinanceSaleFees(s.id, fees, s.version, csrf))}
                />
              ),
            },
            {
              header: "Result",
              numeric: true,
              sortValue: (s) => toBigInt(s.profit),
              cell: (s) => (
                <>
                  <StatusChip tone="good">Realized</StatusChip>{" "}
                  <span className="figure">
                    {s.profit !== null ? `${formatIsk(s.profit)} ISK` : "Unknown"}
                  </span>
                </>
              ),
            },
            {
              header: "Activity",
              sortValue: (s) => CATEGORY_LABEL[s.category],
              cell: (s) => (
                <CategorySelect
                  label={`Activity for sale of Type ${s.type_id}`}
                  value={s.category}
                  onChange={(category) => run(classifyFinanceRecord("sales", s.id, category, s.version, csrf))}
                />
              ),
            },
            {
              header: "Actions",
              cell: (s) =>
                s.origin === "manual" ? (
                  <DeleteControl
                    label={`sale of Type ${s.type_id}`}
                    onDelete={() => run(deleteFinanceRecord("sales", s.id, csrf))}
                  />
                ) : (
                  <span className="muted">Imported from wallet</span>
                ),
            },
          ]}
        />
      )}

      <SubSubHeading>Add a manual sale</SubSubHeading>
      <AddSaleForm
        characters={me.characters}
        onAdd={(input) => run(addFinanceSale(input, csrf))}
      />

      <SubHeading>Purchases</SubHeading>
      {data.lots.length === 0 ? (
        <p className="muted">
          No purchases yet. Add a manual purchase below, or connect finance access under EVE
          permissions in Settings to import wallet buys.
        </p>
      ) : (
        <DataTable
          caption="Purchases"
          scrollable
          searchable={asPage}
          searchPlaceholder="Filter purchases…"
          pageSize={asPage ? 25 : undefined}
          rows={data.lots}
          rowKey={(l) => l.id}
          columns={[
            {
              header: "Item",
              sortValue: (l) => l.type_id,
              searchValue: (l) =>
                `Type ${l.type_id} ${l.origin} ${l.character_id ? nameOf(l.character_id) : ""} ${CATEGORY_LABEL[l.category]}`,
              cell: (l) => (
                <>
                  <strong>{`Type ${l.type_id}`}</strong>{" "}
                  <StatusChip>{l.origin === "manual" ? "Manual" : "Wallet"}</StatusChip>
                  <span className="obligation-part muted">
                    {l.character_id ? `${nameOf(l.character_id)} · ` : ""}
                    {stamp(l.acquired_at_unix_ms) ?? "Unknown time"}
                  </span>
                </>
              ),
            },
            {
              header: "Remaining / Qty",
              numeric: true,
              sortValue: (l) => toBigInt(l.remaining),
              cell: (l) => `${formatCount(l.remaining)} / ${formatCount(l.quantity)}`,
            },
            {
              header: "Unit cost",
              numeric: true,
              sortValue: (l) => toBigInt(l.unit_cost),
              cell: (l) =>
                l.unit_cost !== null ? (
                  `${formatIsk(l.unit_cost)} ISK`
                ) : (
                  <StatusChip tone="caution">Unknown cost</StatusChip>
                ),
            },
            {
              header: "Fees",
              numeric: true,
              sortValue: (l) => toBigInt(l.fees),
              cell: (l) => `${formatIsk(l.fees)} ISK`,
            },
            {
              header: "Activity",
              sortValue: (l) => CATEGORY_LABEL[l.category],
              cell: (l) => (
                <CategorySelect
                  label={`Activity for purchase of Type ${l.type_id}`}
                  value={l.category}
                  onChange={(category) => run(classifyFinanceRecord("lots", l.id, category, l.version, csrf))}
                />
              ),
            },
            {
              header: "Actions",
              cell: (l) =>
                l.origin === "manual" ? (
                  <DeleteControl
                    label={`purchase of Type ${l.type_id}`}
                    onDelete={() => run(deleteFinanceRecord("lots", l.id, csrf))}
                  />
                ) : (
                  <span className="muted">Imported from wallet</span>
                ),
            },
          ]}
        />
      )}

      <SubSubHeading>Add a manual purchase</SubSubHeading>
      <AddLotForm
        characters={me.characters}
        onAdd={(input) => run(addFinanceLot(input, csrf))}
      />

      <SubHeading>Transfers</SubHeading>
      <p className="muted">
        Transfers between your characters are recorded for reference and affect neither proceeds,
        cost nor profit.
      </p>
      {data.transfers.length === 0 ? (
        <p className="muted">No transfers recorded.</p>
      ) : (
        <DataTable
          caption="Transfers"
          scrollable
          rows={data.transfers}
          rowKey={(t) => t.id}
          columns={[
            {
              header: "When",
              sortValue: (t) => toBigInt(t.moved_at_unix_ms),
              cell: (t) => stamp(t.moved_at_unix_ms) ?? "Unknown time",
            },
            {
              header: "Kind",
              sortValue: (t) => t.kind,
              cell: (t) => (t.kind === "isk" ? "ISK" : "Goods"),
            },
            {
              header: "Characters",
              sortValue: (t) => `${nameOf(t.from_character)} to ${nameOf(t.to_character)}`,
              cell: (t) => `${nameOf(t.from_character)} → ${nameOf(t.to_character)}`,
            },
            {
              header: "Details",
              numeric: true,
              cell: (t) => <TransferDetail transfer={t} />,
            },
            {
              header: "Actions",
              cell: (t) => (
                <DeleteControl
                  label={`transfer from ${nameOf(t.from_character)} to ${nameOf(t.to_character)}`}
                  onDelete={() => run(deleteFinanceRecord("transfers", t.id, csrf))}
                />
              ),
            },
          ]}
        />
      )}

      <SubSubHeading>Add a manual transfer</SubSubHeading>
      <AddTransferForm
        characters={me.characters}
        onAdd={(input) => run(addFinanceTransfer(input, csrf))}
      />
    </section>
  );
}

function WalletSources({ data, nameOf }: { data: FinanceOverview; nameOf: (id: string) => string }) {
  if (data.sources.length === 0) {
    return data.imports_enabled ? (
      <p className="muted">
        Wallet has not been read yet. Connect finance access under EVE permissions in Settings to
        import transactions and journal fees.
      </p>
    ) : null;
  }
  return (
    <ul className="stock-fresh">
      {data.sources.map((s) => (
        <li key={s.character_id}>
          {nameOf(s.character_id)}: wallet read{" "}
          {stamp(s.observed_at_unix_ms ?? s.committed_at_unix_ms) ?? "at an unknown time"}
          {s.skipped_invalid > 0 && (
            <>
              {" "}
              <StatusChip tone="caution">{`${number.format(s.skipped_invalid)} rows skipped`}</StatusChip>
            </>
          )}
          {s.skipped_other > 0 && (
            <>
              {" "}
              <StatusChip>{`${number.format(s.skipped_other)} other journal rows`}</StatusChip>
            </>
          )}
        </li>
      ))}
    </ul>
  );
}

function SummaryStrip({ data }: { data: FinanceOverview }) {
  const unknownUnits = data.unsold_cost_unknown_quantity !== "0";
  return (
    <dl className="finance-summary">
      <div className="finance-summary__item">
        <dt>Realized result</dt>
        <dd className="figure">{`${formatIsk(data.realized_total)} ISK`}</dd>
        <dd className="muted">Reconciled sales only</dd>
      </div>
      <div className="finance-summary__item">
        <dt>Unresolved sales</dt>
        <dd className="figure">
          {`${number.format(data.unresolved_sales)} · ${formatIsk(data.unresolved_gross)} ISK`}
        </dd>
        <dd className="muted">Proceeds not counted as profit</dd>
      </div>
      <div className="finance-summary__item">
        <dt>Unsold cost basis</dt>
        <dd className="figure">{`${formatIsk(data.unsold_cost)} ISK`}</dd>
        <dd className="muted">Remaining units with known cost</dd>
      </div>
      <div className="finance-summary__item">
        <dt>Unsold unknown cost</dt>
        <dd className="figure">
          {`${formatCount(data.unsold_cost_unknown_quantity)} units`}
          {unknownUnits && (
            <>
              {" "}
              <StatusChip tone="caution">Cost unknown</StatusChip>
            </>
          )}
        </dd>
        <dd className="muted">Not counted as zero cost</dd>
      </div>
    </dl>
  );
}

function TransferDetail({ transfer }: { transfer: FinanceTransfer }) {
  if (transfer.kind === "isk") {
    return (
      <span className="figure">
        {transfer.amount !== null ? `${formatIsk(transfer.amount)} ISK` : "Unknown amount"}
      </span>
    );
  }
  return (
    <span className="figure">
      {transfer.quantity !== null ? formatCount(transfer.quantity) : "Unknown"} ×{" "}
      {transfer.type_id !== null ? `Type ${transfer.type_id}` : "Unknown item"}
    </span>
  );
}

function CategorySelect(props: {
  label: string;
  value: FinanceCategory;
  onChange: (category: FinanceCategory) => Promise<boolean>;
}) {
  const [busy, setBusy] = useState(false);
  return (
    <select
      aria-label={props.label}
      className="finance-select"
      value={props.value}
      aria-busy={busy}
      onChange={(e) => {
        if (busy) return;
        const next = e.target.value as FinanceCategory;
        setBusy(true);
        void props.onChange(next).then(() => setBusy(false));
      }}
    >
      {FINANCE_CATEGORIES.map((cat) => (
        <option key={cat} value={cat}>
          {CATEGORY_LABEL[cat]}
        </option>
      ))}
    </select>
  );
}

function SaleFeesControl(props: {
  sale: FinanceSale;
  onSave: (fees: string) => Promise<boolean>;
}) {
  const { sale } = props;
  const [editing, setEditing] = useState(false);
  const [text, setText] = useState(() => editableIsk(sale.fees));
  const [error, setError] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);

  const submit = async (event: FormEvent) => {
    event.preventDefault();
    const cleaned = text.trim();
    if (!ISK_INPUT.test(cleaned)) {
      setError("Enter fees as a plain number with at most two decimals, like 3.20 or 0.");
      return;
    }
    setError(null);
    setBusy(true);
    const ok = await props.onSave(cleaned);
    setBusy(false);
    if (ok) setEditing(false);
  };

  if (editing) {
    return (
      <form className="finance-inline-form" onSubmit={(e) => void submit(e)} noValidate>
        <label className="finance-inline-form__label">
          <span className="sr-only">{`Fees (ISK) for sale of Type ${sale.type_id}`}</span>
          <input
            inputMode="decimal"
            value={text}
            placeholder="0.00"
            onChange={(e) => setText(e.target.value)}
            aria-invalid={error !== null}
          />
        </label>
        <Button type="submit" variant="primary" disabled={busy}>
          Save fees
        </Button>
        <Button
          disabled={busy}
          onClick={() => {
            setEditing(false);
            setError(null);
            setText(editableIsk(sale.fees));
          }}
        >
          Cancel
        </Button>
        {error && (
          <p role="alert" className="field-error">
            {error}
          </p>
        )}
      </form>
    );
  }

  return (
    <div className="finance-fees-cell">
      {sale.fees !== null ? (
        <span className="figure">{`${formatIsk(sale.fees)} ISK`}</span>
      ) : (
        <StatusChip tone="caution">Unconfirmed</StatusChip>
      )}
      <Button
        aria-label={
          sale.fees !== null
            ? `Edit fees for sale of Type ${sale.type_id}`
            : `Enter fees for sale of Type ${sale.type_id}`
        }
        onClick={() => {
          setText(editableIsk(sale.fees));
          setError(null);
          setEditing(true);
        }}
      >
        {sale.fees !== null ? "Edit fees" : "Enter fees"}
      </Button>
    </div>
  );
}

function DeleteControl(props: { label: string; onDelete: () => Promise<boolean> }) {
  const [confirming, setConfirming] = useState(false);
  const [busy, setBusy] = useState(false);

  if (confirming) {
    return (
      <div role="group" aria-label={`Confirm removing ${props.label}`}>
        <div className="button-row">
          <Button
            disabled={busy}
            onClick={() => {
              setBusy(true);
              void props.onDelete().then(() => setBusy(false));
            }}
          >
            Yes, remove
          </Button>
          <Button disabled={busy} onClick={() => setConfirming(false)}>
            Keep it
          </Button>
        </div>
      </div>
    );
  }

  return (
    <Button aria-label={`Remove ${props.label}`} onClick={() => setConfirming(true)}>
      Remove
    </Button>
  );
}

function AddSaleForm(props: {
  characters: Me["characters"];
  onAdd: (input: FinanceSaleInput) => Promise<boolean>;
}) {
  const [typeId, setTypeId] = useState("");
  const [quantity, setQuantity] = useState("");
  const [unitPrice, setUnitPrice] = useState("");
  const [fees, setFees] = useState("");
  const [category, setCategory] = useState<FinanceCategory>("unclassified");
  const [characterId, setCharacterId] = useState("");
  const [soldDate, setSoldDate] = useState("");
  const [note, setNote] = useState("");
  const [error, setError] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);

  const submit = async (event: FormEvent) => {
    event.preventDefault();
    const parsedType = whole(typeId, 1, MAX_TYPE_ID);
    const parsedQty = whole(quantity, 1, MAX_QUANTITY);
    if (parsedType === null) return setError("Enter the numeric type id of the item.");
    if (parsedQty === null) return setError("Enter a whole quantity of at least 1.");
    if (!ISK_INPUT.test(unitPrice.trim())) {
      return setError("Enter the price per unit as a plain number with at most two decimals, like 8.50.");
    }
    if (fees.trim() !== "" && !ISK_INPUT.test(fees.trim())) {
      return setError("Enter fees as a plain number with at most two decimals, or leave blank if unconfirmed.");
    }
    const parsedDate = parseUtcDateTime(soldDate);
    if (parsedDate === "invalid") return setError("Enter the sale date and UTC time.");
    if (note.trim().length > MAX_NOTE) return setError(`Keep the note under ${MAX_NOTE} characters.`);

    setError(null);
    setBusy(true);
    const ok = await props.onAdd({
      type_id: parsedType,
      quantity: parsedQty,
      unit_price: unitPrice.trim(),
      fees: fees.trim() === "" ? null : fees.trim(),
      character_id: characterId === "" ? null : characterId,
      sold_at_unix_ms: parsedDate,
      category,
      note: note.trim(),
    });
    setBusy(false);
    if (ok) {
      setTypeId("");
      setQuantity("");
      setUnitPrice("");
      setFees("");
      setCategory("unclassified");
      setCharacterId("");
      setSoldDate("");
      setNote("");
    }
  };

  return (
    <form
      aria-label="Add a manual sale"
      className="stock-form stock-form--add"
      onSubmit={(e) => void submit(e)}
      noValidate
    >
      <label>
        Item type id
        <input inputMode="numeric" value={typeId} onChange={(e) => setTypeId(e.target.value)} />
      </label>
      <label>
        Quantity
        <input inputMode="numeric" value={quantity} onChange={(e) => setQuantity(e.target.value)} />
      </label>
      <label>
        Unit price (ISK)
        <input inputMode="decimal" value={unitPrice} onChange={(e) => setUnitPrice(e.target.value)} />
      </label>
      <label>
        Fees (ISK), optional
        <input inputMode="decimal" value={fees} onChange={(e) => setFees(e.target.value)} />
      </label>
      <label>
        Activity
        <select value={category} onChange={(e) => setCategory(e.target.value as FinanceCategory)}>
          {FINANCE_CATEGORIES.map((cat) => (
            <option key={cat} value={cat}>
              {CATEGORY_LABEL[cat]}
            </option>
          ))}
        </select>
      </label>
      {props.characters.length > 0 && (
        <label>
          Character, optional
          <select value={characterId} onChange={(e) => setCharacterId(e.target.value)}>
            <option value="">Workspace (unspecified)</option>
            {props.characters.map((c) => (
              <option key={c.id} value={c.id}>
                {c.name}
              </option>
            ))}
          </select>
        </label>
      )}
      <label>
        Sold date & time (UTC), optional
        <input type="datetime-local" value={soldDate} onChange={(e) => setSoldDate(e.target.value)} />
      </label>
      <label>
        Note, optional
        <input value={note} maxLength={MAX_NOTE * 2} onChange={(e) => setNote(e.target.value)} />
      </label>
      <Button type="submit" variant="primary" disabled={busy}>
        Add sale
      </Button>
      {error && (
        <p role="alert" className="field-error">
          {error}
        </p>
      )}
    </form>
  );
}

function AddLotForm(props: {
  characters: Me["characters"];
  onAdd: (input: FinanceLotInput) => Promise<boolean>;
}) {
  const [typeId, setTypeId] = useState("");
  const [quantity, setQuantity] = useState("");
  const [unitCost, setUnitCost] = useState("");
  const [fees, setFees] = useState("");
  const [category, setCategory] = useState<FinanceCategory>("unclassified");
  const [characterId, setCharacterId] = useState("");
  const [acquiredDate, setAcquiredDate] = useState("");
  const [note, setNote] = useState("");
  const [error, setError] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);

  const submit = async (event: FormEvent) => {
    event.preventDefault();
    const parsedType = whole(typeId, 1, MAX_TYPE_ID);
    const parsedQty = whole(quantity, 1, MAX_QUANTITY);
    if (parsedType === null) return setError("Enter the numeric type id of the item.");
    if (parsedQty === null) return setError("Enter a whole quantity of at least 1.");
    if (unitCost.trim() !== "" && !ISK_INPUT.test(unitCost.trim())) {
      return setError("Enter unit cost as a plain number with at most two decimals, or leave blank if unknown.");
    }
    const feeText = fees.trim() === "" ? "0" : fees.trim();
    if (!ISK_INPUT.test(feeText)) {
      return setError("Enter fees as a plain number with at most two decimals, like 0.");
    }
    const parsedDate = parseUtcDateTime(acquiredDate);
    if (parsedDate === "invalid") return setError("Enter the purchase date and UTC time.");
    if (note.trim().length > MAX_NOTE) return setError(`Keep the note under ${MAX_NOTE} characters.`);

    setError(null);
    setBusy(true);
    const ok = await props.onAdd({
      type_id: parsedType,
      quantity: parsedQty,
      unit_cost: unitCost.trim() === "" ? null : unitCost.trim(),
      fees: feeText,
      character_id: characterId === "" ? null : characterId,
      acquired_at_unix_ms: parsedDate,
      category,
      note: note.trim(),
    });
    setBusy(false);
    if (ok) {
      setTypeId("");
      setQuantity("");
      setUnitCost("");
      setFees("");
      setCategory("unclassified");
      setCharacterId("");
      setAcquiredDate("");
      setNote("");
    }
  };

  return (
    <form
      aria-label="Add a manual purchase"
      className="stock-form stock-form--add"
      onSubmit={(e) => void submit(e)}
      noValidate
    >
      <label>
        Item type id
        <input inputMode="numeric" value={typeId} onChange={(e) => setTypeId(e.target.value)} />
      </label>
      <label>
        Quantity
        <input inputMode="numeric" value={quantity} onChange={(e) => setQuantity(e.target.value)} />
      </label>
      <label>
        Unit cost (ISK), optional
        <input inputMode="decimal" value={unitCost} onChange={(e) => setUnitCost(e.target.value)} />
      </label>
      <label>
        Fees (ISK), optional
        <input inputMode="decimal" value={fees} onChange={(e) => setFees(e.target.value)} />
      </label>
      <label>
        Activity
        <select value={category} onChange={(e) => setCategory(e.target.value as FinanceCategory)}>
          {FINANCE_CATEGORIES.map((cat) => (
            <option key={cat} value={cat}>
              {CATEGORY_LABEL[cat]}
            </option>
          ))}
        </select>
      </label>
      {props.characters.length > 0 && (
        <label>
          Character, optional
          <select value={characterId} onChange={(e) => setCharacterId(e.target.value)}>
            <option value="">Workspace (unspecified)</option>
            {props.characters.map((c) => (
              <option key={c.id} value={c.id}>
                {c.name}
              </option>
            ))}
          </select>
        </label>
      )}
      <label>
        Acquired date & time (UTC), optional
        <input type="datetime-local" value={acquiredDate} onChange={(e) => setAcquiredDate(e.target.value)} />
      </label>
      <label>
        Note, optional
        <input value={note} maxLength={MAX_NOTE * 2} onChange={(e) => setNote(e.target.value)} />
      </label>
      <Button type="submit" variant="primary" disabled={busy}>
        Add purchase
      </Button>
      {error && (
        <p role="alert" className="field-error">
          {error}
        </p>
      )}
    </form>
  );
}

function AddTransferForm(props: {
  characters: Me["characters"];
  onAdd: (input: FinanceTransferInput) => Promise<boolean>;
}) {
  const hasMultipleChars = props.characters.length >= 2;
  const [kind, setKind] = useState<FinanceTransferKind>("isk");
  const [fromChar, setFromChar] = useState(() => props.characters[0]?.id ?? "");
  const [toChar, setToChar] = useState(() => props.characters[1]?.id ?? "");
  const [amount, setAmount] = useState("");
  const [typeId, setTypeId] = useState("");
  const [quantity, setQuantity] = useState("");
  const [movedDate, setMovedDate] = useState("");
  const [note, setNote] = useState("");
  const [error, setError] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);

  const submit = async (event: FormEvent) => {
    event.preventDefault();
    const from = fromChar.trim();
    const to = toChar.trim();
    if (!CHAR_ID.test(from) || from === "0" || !CHAR_ID.test(to) || to === "0") {
      return setError("Choose valid character ids for both sides of the transfer.");
    }
    if (from === to) {
      return setError("Choose two different characters for a transfer.");
    }
    let parsedType: number | null = null;
    let parsedQty: number | null = null;
    let parsedAmount: string | null = null;
    if (kind === "isk") {
      if (!ISK_INPUT.test(amount.trim())) {
        return setError("Enter the ISK amount as a plain number with at most two decimals, like 1000000.");
      }
      parsedAmount = amount.trim();
    } else {
      parsedType = whole(typeId, 1, MAX_TYPE_ID);
      parsedQty = whole(quantity, 1, MAX_QUANTITY);
      if (parsedType === null) return setError("Enter the numeric type id of the item.");
      if (parsedQty === null) return setError("Enter a whole quantity of at least 1.");
    }
    const parsedDate = parseUtcDateTime(movedDate);
    if (parsedDate === "invalid") return setError("Enter the transfer date and UTC time.");
    if (note.trim().length > MAX_NOTE) return setError(`Keep the note under ${MAX_NOTE} characters.`);

    setError(null);
    setBusy(true);
    const ok = await props.onAdd({
      kind,
      from_character: from,
      to_character: to,
      type_id: parsedType,
      quantity: parsedQty,
      amount: parsedAmount,
      moved_at_unix_ms: parsedDate,
      note: note.trim(),
    });
    setBusy(false);
    if (ok) {
      setAmount("");
      setTypeId("");
      setQuantity("");
      setMovedDate("");
      setNote("");
    }
  };

  return (
    <form
      aria-label="Add a manual transfer"
      className="stock-form stock-form--add"
      onSubmit={(e) => void submit(e)}
      noValidate
    >
      <label>
        Transfer kind
        <select value={kind} onChange={(e) => setKind(e.target.value as FinanceTransferKind)}>
          <option value="isk">ISK</option>
          <option value="goods">Goods</option>
        </select>
      </label>
      {hasMultipleChars ? (
        <>
          <label>
            From character
            <select value={fromChar} onChange={(e) => setFromChar(e.target.value)}>
              {props.characters.map((c) => (
                <option key={c.id} value={c.id}>
                  {c.name}
                </option>
              ))}
            </select>
          </label>
          <label>
            To character
            <select value={toChar} onChange={(e) => setToChar(e.target.value)}>
              {props.characters.map((c) => (
                <option key={c.id} value={c.id}>
                  {c.name}
                </option>
              ))}
            </select>
          </label>
        </>
      ) : (
        <>
          <label>
            From character id
            <input inputMode="numeric" value={fromChar} onChange={(e) => setFromChar(e.target.value)} />
          </label>
          <label>
            To character id
            <input inputMode="numeric" value={toChar} onChange={(e) => setToChar(e.target.value)} />
          </label>
        </>
      )}
      {kind === "isk" ? (
        <label>
          Amount (ISK)
          <input inputMode="decimal" value={amount} onChange={(e) => setAmount(e.target.value)} />
        </label>
      ) : (
        <>
          <label>
            Item type id
            <input inputMode="numeric" value={typeId} onChange={(e) => setTypeId(e.target.value)} />
          </label>
          <label>
            Quantity
            <input inputMode="numeric" value={quantity} onChange={(e) => setQuantity(e.target.value)} />
          </label>
        </>
      )}
      <label>
        Transfer date & time (UTC), optional
        <input type="datetime-local" value={movedDate} onChange={(e) => setMovedDate(e.target.value)} />
      </label>
      <label>
        Note, optional
        <input value={note} maxLength={MAX_NOTE * 2} onChange={(e) => setNote(e.target.value)} />
      </label>
      <Button type="submit" variant="primary" disabled={busy}>
        Add transfer
      </Button>
      {error && (
        <p role="alert" className="field-error">
          {error}
        </p>
      )}
    </form>
  );
}
