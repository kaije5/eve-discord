// Synthetic profit-finder answers for tests: invented type ids, hubs and ISK with the shape of the real
// wire forms (contracts/http/v1.openapi.yaml). None of it is SDE data or a market price.
import type {
  ProfitFigure,
  ProfitList,
  ProfitMetric,
  ProfitReason,
  ProfitRow,
  ProfitRowDetail,
  ProfitSale,
  ProfitSettings,
  ProfitSigned,
} from "../api";
import { HUB_A, HUB_B, NOW } from "./planner";

export { NOW, HUB_A, HUB_B };

export const LABEL = "formula not yet checked in game";

export const complete = (total: string, fresh = true): ProfitFigure => ({ state: "complete", total, priced: total, unpriced: "0", fresh, reasons: [] });
export const partialFigure = (priced: string, unpriced: string, ...reasons: ProfitReason[]): ProfitFigure => ({
  state: "partial",
  total: null,
  priced,
  unpriced,
  fresh: true,
  reasons,
});
export const unknown = (...reasons: ProfitReason[]): ProfitFigure => ({ state: "unknown", total: null, priced: null, unpriced: "0", fresh: false, reasons });

export const signed = (amount: string, fresh = true): ProfitSigned => ({ state: "complete", amount, priced: amount, fresh, reasons: [] });
export const unknownSigned = (...reasons: ProfitReason[]): ProfitSigned => ({ state: "unknown", amount: null, priced: null, fresh: false, reasons });

export const metric = (value: string | null, reason: ProfitReason | null = null): ProfitMetric => ({ value, reason });

export const sale = (basis: "instant" | "listed", net: string, over: Partial<ProfitSale> = {}): ProfitSale => ({
  basis,
  gross: complete("1600000"),
  fees: complete("100000"),
  hauling: complete("0"),
  hauling_counted: false,
  net: signed(net),
  before_fees: signed("1600000"),
  ...over,
});

/** Product 5000 on a blueprint the pilot owns: profit 5,000.00 ISK a batch, 15,000.00 ISK an hour. */
export const row = (over: Partial<ProfitRow> = {}): ProfitRow => ({
  product_id: 5000,
  group: "ranked",
  reasons: [],
  quality: "complete",
  outlier: false,
  formula: "not_yet_checked",
  label: LABEL,
  watched: false,
  owned: true,
  can_build: true,
  blueprint_id: 5001,
  character_id: "1",
  borrowed_from_character_id: null,
  blueprint_stale: false,
  me: 10,
  te: 20,
  runs: "10",
  units: "100",
  absorbed: "100",
  hub_id: HUB_A,
  materials: complete("800000"),
  install: complete("200000"),
  invested: complete("1000000"),
  parts_with_recipe: 0,
  seconds: "1200",
  sale: sale("instant", "1500000"),
  other_sale: sale("listed", "1700000"),
  profit: signed("500000"),
  other_profit: signed("700000"),
  before_fees: signed("600000"),
  figures: { profit_per_hour: metric("1500000"), margin_bp: metric("5000"), profit_per_m3: metric("25000") },
  observed_at_unix_ms: String(NOW - 120_000),
  rank_value: "1500000",
  limit: null,
  ...over,
});

export const ranked = (): ProfitRow[] => [
  row(),
  row({
    product_id: 5300,
    blueprint_id: 5301,
    character_id: "2",
    me: 4,
    te: 8,
    units: "20",
    runs: "20",
    profit: signed("90000"),
    other_profit: signed("120000"),
    sale: sale("instant", "290000"),
    other_sale: sale("listed", "320000"),
    invested: complete("200000"),
    figures: { profit_per_hour: metric("450000"), margin_bp: metric("4500"), profit_per_m3: metric("1200") },
    rank_value: "450000",
  }),
];

const unranked = (product: number, group: ProfitRow["group"], over: Partial<ProfitRow> = {}): ProfitRow =>
  row({
    product_id: product,
    group,
    blueprint_id: product + 1,
    profit: unknownSigned(),
    other_profit: unknownSigned(),
    before_fees: unknownSigned(),
    sale: sale("instant", "0", { net: unknownSigned() }),
    other_sale: sale("listed", "0", { net: unknownSigned() }),
    figures: { profit_per_hour: metric(null), margin_bp: metric(null), profit_per_m3: metric(null) },
    rank_value: null,
    quality: "unknown",
    ...over,
  });

/** One product for each group the page must show, with the reason in the wire form. */
export const unrankedRows = (): ProfitRow[] => [
  unranked(5100, "cannot_tell", {
    reasons: ["no_price", "no_fee_rate"],
    materials: unknown("no_price"),
    invested: unknown("no_price"),
    before_fees: signed("600000"),
  }),
  unranked(5200, "partial", {
    reasons: ["batch_not_absorbed"],
    units: "10",
    absorbed: "6",
    quality: "partial",
    profit: { state: "partial", amount: null, priced: "300000", fresh: true, reasons: ["batch_not_absorbed"] },
  }),
  unranked(5400, "stale", {
    reasons: ["price_stale"],
    quality: "stale",
    observed_at_unix_ms: String(NOW - 5_400_000),
    profit: signed("400000", false),
    invested: complete("1000000", false),
  }),
  unranked(5500, "waiting", { reasons: ["no_price"], observed_at_unix_ms: null }),
  unranked(5600, "loses", {
    quality: "complete",
    profit: signed("-250000"),
    figures: { profit_per_hour: metric("-750000"), margin_bp: metric("-2500"), profit_per_m3: metric(null, "no_volume") },
  }),
  unranked(5700, "filtered", { reasons: ["below_min_margin"], quality: "complete", profit: signed("10000") }),
  unranked(5800, "not_evaluated", { reasons: ["over_limit"], limit: "markets", blueprint_id: 5801 }),
  unranked(5900, "not_evaluated", { reasons: ["over_limit"], limit: "products", blueprint_id: 5901 }),
];

/** A product on the watchlist: no blueprint of the pilot's, priced at assumed ME 2 and TE 4. */
export const watchRow = (over: Partial<ProfitRow> = {}): ProfitRow =>
  row({
    product_id: 6000,
    watched: true,
    owned: false,
    can_build: false,
    blueprint_id: null,
    character_id: null,
    borrowed_from_character_id: "2",
    me: 2,
    te: 4,
    profit: signed("250000"),
    rank_value: "300000",
    figures: { profit_per_hour: metric("300000"), margin_bp: metric("2500"), profit_per_m3: metric("500") },
    ...over,
  });

export const list = (over: Partial<ProfitList> = {}): ProfitList => ({
  configured: true,
  formula: "not_yet_checked",
  label: LABEL,
  objective: "profit_per_hour",
  basis: "instant",
  markets: 120,
  markets_limit: 600,
  products_limit: 100,
  ranked: ranked(),
  unranked: unrankedRows(),
  dismissed: [],
  ...over,
});

export const profitSettings = (over: Partial<ProfitSettings> = {}): ProfitSettings => ({
  objective: "profit_per_hour",
  basis: "instant",
  batch_runs: 10,
  hubs: [HUB_A],
  valuation_hub: HUB_A,
  build: { source: "manual", location_id: HUB_B },
  facility_profile: "Home station",
  min_margin_bp: null,
  exposure_cap: null,
  fee_character_id: null,
  version: 3,
  facility_profiles: ["Home station", "Second station"],
  watchlist: [{ product_id: 6000, assumed_me: 2, assumed_te: 4, added_at_unix_ms: String(NOW - 86_400_000) }],
  hidden: [7001],
  ...over,
});

export const detail = (over: Partial<ProfitRowDetail> = {}): ProfitRowDetail => ({
  ...row(),
  lines: [
    { type_id: 34, need: "900", from_stock: "400", stock: complete("40000"), buy: complete("360000"), cost: complete("400000"), has_recipe: false },
    { type_id: 5200, need: "20", from_stock: "0", stock: complete("0"), buy: complete("400000"), cost: complete("400000"), has_recipe: true },
  ],
  hubs: [
    {
      hub_id: HUB_A,
      instant: sale("instant", "1500000"),
      listed: sale("listed", "1700000"),
      instant_profit: signed("500000"),
      listed_profit: signed("700000"),
    },
    {
      hub_id: HUB_B,
      instant: sale("instant", "1400000"),
      listed: sale("listed", "1650000"),
      instant_profit: signed("400000"),
      listed_profit: signed("650000"),
    },
  ],
  realized: { units: "50", gross: "900000", profit: "120000", margin_bp: "1333", sold_at_unix_ms: String(NOW - 172_800_000) },
  last_seen: {
    invested: "1000000",
    gross: "1500000",
    fees: "100000",
    profit: "400000",
    profit_per_hour: "1200000",
    observed_at_unix_ms: String(NOW - 7_200_000),
    seen_at_unix_ms: String(NOW - 3_600_000),
  },
  ...over,
});

/** Invented catalog names for the invented ids above. */
export const profitNames = () => ({
  types: {
    "5000": "Synthetic Hull",
    "5300": "Synthetic Frame",
    "5100": "Unpriced Gadget",
    "5200": "Thin Market Part",
    "5400": "Old Price Widget",
    "5500": "New Hub Item",
    "5600": "Money Pit",
    "5700": "Low Margin Rig",
    "5800": "Market Limit Item",
    "5900": "Product Limit Item",
    "6000": "Watched Cruiser",
    "34": "Tritanium",
    "7001": "Synthetic Hull Blueprint",
  } as Record<string, string | null>,
  stations: { [HUB_A]: "Jita IV - Moon 4", [HUB_B]: "Hek VIII - Moon 12" } as Record<string, string | null>,
  regions: {} as Record<string, string | null>,
});
