import { useQuery } from "@tanstack/react-query";
import { useEffect, useRef, useState } from "react";
import { Button, ButtonLink, Dialog, Notice, StatusChip } from "./components";
import { jobTime, parseMs, quantity, span, stampUtc } from "./format";
import { ItemName, itemText, PlaceName, useNames } from "./names";
import { BlueprintLines, borrowedWords, buildLink, Quality } from "./profitParts";
import { fetchProfitRow, markSeen, type Me, type ProfitRow, type ProfitRowDetail, type ProfitRowResult } from "./api";
import { figureWords, isk, metricWords, percentWords, perHourWords, SALE_PHRASE, signedWords } from "./profitWords";

interface Props {
  me: Me;
  product: number;
  /** The list's row for this product, for the title before the detail arrives. */
  summary: ProfitRow | null;
  now: number;
  /** True while the names of what the detail shows are being read, so the dialog shows no half-named rows. */
  namesBusy: boolean;
  /** Tells the page which items and hubs the detail shows, so one read of names covers them. */
  onIds: (ids: { types: number[]; stations: string[] }) => void;
  onClose: () => void;
  onExpired: () => void;
  onDismiss: (row: ProfitRow) => Promise<void>;
  onHide: (row: ProfitRow) => Promise<void>;
}

export function ProfitDetailDialog({ me, product, summary, now, namesBusy, onIds, onClose, onExpired, onDismiss, onHide }: Props) {
  const ws = me.workspace.id;
  const names = useNames();
  const query = useQuery<ProfitRowResult>({
    queryKey: ["profit", "row", ws, product],
    queryFn: () => fetchProfitRow(product),
    staleTime: 0,
    gcTime: 0,
    refetchOnMount: "always",
  });
  const data = query.data;
  const row = data?.kind === "ok" ? data.row : null;
  const [reported, setReported] = useState(false);
  const seenSent = useRef(false);

  useEffect(() => {
    if (data?.kind === "signed-out") onExpired();
  }, [data, onExpired]);

  // Tell the page what the detail shows, in the same step that lets the dialog render it.
  useEffect(() => {
    if (!row) return;
    onIds({ types: row.lines.map((l) => l.type_id), stations: [...row.hubs.map((h) => h.hub_id), ...(row.hub_id ? [row.hub_id] : [])] });
    setReported(true);
  }, [row, onIds]);

  // "Seen" is sent once, after the detail rendered; a read alone writes nothing.
  useEffect(() => {
    if (!row || !reported || namesBusy || seenSent.current) return;
    seenSent.current = true;
    void markSeen(product, me.csrf_token).then((out) => {
      if (out.kind === "expired") onExpired();
    });
  }, [row, reported, namesBusy, product, me.csrf_token, onExpired]);

  const title = itemText(names, product);
  return (
    <Dialog title={title} onClose={onClose} wide>
      {query.isPending && (
        <p className="muted" role="status">
          Loading the detail…
        </p>
      )}
      {data?.kind === "not-found" && (
        <Notice role="status" tone="caution">
          This row is no longer in the list. It may have been dismissed, hidden or changed since the list was read.
        </Notice>
      )}
      {(data?.kind === "unavailable" || data?.kind === "signed-out") && (
        <>
          <Notice role="alert" tone="caution">
            This row could not be read right now. Nothing was changed.
          </Notice>
          <p>
            <Button onClick={() => void query.refetch()}>Try again</Button>
          </p>
        </>
      )}
      {row && (!reported || namesBusy) && (
        <p className="muted" role="status">
          Loading the detail…
        </p>
      )}
      {row && reported && !namesBusy && <DetailBody row={row} summary={summary} me={me} now={now} onDismiss={onDismiss} onHide={onHide} />}
    </Dialog>
  );
}

function since(label: string, then: string | null, now: string | null, words: (v: string) => string): string {
  return `${label}: ${then === null ? "not recorded" : words(then)} then, ${now === null ? "unknown" : words(now)} now`;
}

function DetailBody({
  row,
  me,
  now,
  onDismiss,
  onHide,
}: {
  row: ProfitRowDetail;
  summary: ProfitRow | null;
  me: Me;
  now: number;
  onDismiss: (row: ProfitRow) => Promise<void>;
  onHide: (row: ProfitRow) => Promise<void>;
}) {
  const names = useNames();
  const name = itemText(names, row.product_id);
  const character = row.character_id === null ? null : me.characters.find((c) => c.id === row.character_id);
  const main = row.sale;
  const last = row.last_seen;
  const seenAt = last ? parseMs(last.seen_at_unix_ms) : null;
  const realized = row.realized;
  const realizedMargin = realized?.margin_bp ? `, margin ${percentWords(realized.margin_bp)}` : "";

  return (
    <div className="profit-detail">
      <p>
        <Quality row={row} />
      </p>
      <BlueprintLines row={row} me={me} />

      <section aria-labelledby="profit-d-materials">
        <h3 id="profit-d-materials">Materials</h3>
        <p className="muted">
          Free stock is valued at what it would sell for, so an owned input is not free. The rest is bought at the cheapest hub.
        </p>
        <div className="table-wrap profit__wrap" tabIndex={0} role="group" aria-label="Materials, scroll sideways for more columns">
          <table className="table profit-table" aria-label="Materials">
            <thead>
              <tr>
                <th scope="col">Material</th>
                <th scope="col" className="num">
                  Needed
                </th>
                <th scope="col" className="num">
                  From free stock
                </th>
                <th scope="col" className="num">
                  Stock value
                </th>
                <th scope="col" className="num">
                  Bought
                </th>
                <th scope="col" className="num">
                  Cost
                </th>
                <th scope="col">Notes</th>
              </tr>
            </thead>
            <tbody>
              {row.lines.map((l) => (
                <tr key={l.type_id}>
                  <td data-label="Material">
                    <ItemName id={l.type_id} />
                  </td>
                  <td className="num" data-label="Needed">
                    {quantity(l.need)}
                  </td>
                  <td className="num" data-label="From free stock">
                    {quantity(l.from_stock)}
                  </td>
                  <td className="num" data-label="Stock value">
                    {figureWords(l.stock)}
                  </td>
                  <td className="num" data-label="Bought">
                    {figureWords(l.buy)}
                  </td>
                  <td className="num" data-label="Cost">
                    {figureWords(l.cost)}
                  </td>
                  <td data-label="Notes">{l.has_recipe && <StatusChip>Could be built</StatusChip>}</td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
        {row.parts_with_recipe > 0 && (
          <p className="muted">{`${row.parts_with_recipe} parts have a recipe. Here they are bought; the build planner compares building each one.`}</p>
        )}
      </section>

      <section aria-labelledby="profit-d-time">
        <h3 id="profit-d-time">Install, time and sale</h3>
        <ul className="module-facts">
          <li>{`Materials ${figureWords(row.materials)}`}</li>
          <li>{`Install cost ${figureWords(row.install)}`}</li>
          <li>{`Invested ${figureWords(row.invested)}`}</li>
          <li>{`Job time ${jobTime(row.seconds)}`}</li>
          <li>{`${SALE_PHRASE[main.basis]}: gross ${figureWords(main.gross)}`}</li>
          <li>{`Fees ${figureWords(main.fees)}`}</li>
          <li>{main.hauling_counted ? `Hauling counted ${figureWords(main.hauling)}` : "Hauling not counted"}</li>
          <li>{`Net sale ${signedWords(main.net)}`}</li>
          <li>{`Batch profit ${signedWords(row.profit)}`}</li>
          <li>{`Profit per hour ${metricWords(row.figures.profit_per_hour, "hour")}`}</li>
        </ul>
        <p className="muted">
          {row.owned
            ? character
              ? `Fee rates and job time come from ${character.name}.`
              : "No character is tied to this row, so its fee rates and job time may be unknown."
            : `${borrowedWords(row, me)}. You do not own this blueprint, so this is a what-if.`}
        </p>
      </section>

      <section aria-labelledby="profit-d-hubs">
        <h3 id="profit-d-hubs">Sale by hub</h3>
        <p className="muted">The headline is the hub with the highest complete, fresh profit. Every hub stays visible here.</p>
        <div className="table-wrap profit__wrap" tabIndex={0} role="group" aria-label="Sale by hub, scroll sideways for more columns">
          <table className="table profit-table" aria-label="Sale by hub">
            <thead>
              <tr>
                <th scope="col">Hub</th>
                <th scope="col" className="num">
                  Into buy orders
                </th>
                <th scope="col" className="num">
                  Profit
                </th>
                <th scope="col" className="num">
                  Listed at the lowest ask
                </th>
                <th scope="col" className="num">
                  Profit
                </th>
              </tr>
            </thead>
            <tbody>
              {row.hubs.map((h) => (
                <tr key={h.hub_id}>
                  <td data-label="Hub">
                    <PlaceName id={h.hub_id} word="Hub" />
                  </td>
                  <td className="num" data-label="Into buy orders">
                    {signedWords(h.instant.net)}
                  </td>
                  <td className="num" data-label="Profit (buy orders)">
                    {signedWords(h.instant_profit)}
                  </td>
                  <td className="num" data-label="Listed at the lowest ask">
                    {signedWords(h.listed.net)}
                  </td>
                  <td className="num" data-label="Profit (listed)">
                    {signedWords(h.listed_profit)}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
        <p className="muted">Listed figures assume the order sells at this price; time to sell unknown. Relisting fees are not counted.</p>
      </section>

      {realized && (
        <section aria-labelledby="profit-d-realized">
          <h3 id="profit-d-realized">Last realized sale of this item</h3>
          <p>{`${quantity(realized.units)} units, profit ${isk(realized.profit)}${realizedMargin}, sold ${stampUtc(realized.sold_at_unix_ms)}`}</p>
          <p className="muted">From your finance records, any origin. It is shown beside the estimate, not inside it.</p>
        </section>
      )}

      <section aria-label="Since you last looked">
        <h3>Since you last looked</h3>
        {last === null ? (
          <p>No earlier view: this is the first time you looked at this row.</p>
        ) : (
          <>
            <p>{seenAt === null ? "You looked at this row before." : `You last looked ${span(Math.max(0, now - seenAt))} ago.`}</p>
            <ul className="module-facts">
              <li>{since("Invested", last.invested, row.invested.total, isk)}</li>
              <li>{since("Gross sale", last.gross, main.gross.total, isk)}</li>
              <li>{since("Fees", last.fees, main.fees.total, isk)}</li>
              <li>{since("Profit", last.profit, row.profit.amount, isk)}</li>
              <li>{since("Profit per hour", last.profit_per_hour, row.figures.profit_per_hour.value, perHourWords)}</li>
            </ul>
          </>
        )}
      </section>

      <div className="profit__actions">
        {row.can_build && row.owned && (
          <ButtonLink variant="primary" aria-label={`Build this: ${name}`} href={buildLink(row)}>
            Build this
          </ButtonLink>
        )}
        <Button aria-label={`Dismiss ${name}`} onClick={() => void onDismiss(row)}>
          Dismiss
        </Button>
        {row.owned && row.blueprint_id !== null && (
          <Button aria-label={`Hide blueprint for ${name}`} onClick={() => void onHide(row)}>
            Hide blueprint
          </Button>
        )}
      </div>
    </div>
  );
}
