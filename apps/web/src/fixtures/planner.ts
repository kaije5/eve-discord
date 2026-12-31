// Synthetic build-planner answers for tests: invented type ids, hubs and prices with the shape of the
// real wire forms (docs/integrations/web-api.md). None of it is SDE or market data.
import type { BuildNode, BuildTree, PlannerFigure, PlannerOffer, PlannerSettings, TreeSummary, OpenTrip } from "../api";

export const NOW = 1_800_000_000_000;
export const TREE_ID = "f".repeat(32);
export const HUB_A = "60003760";
export const HUB_B = "60008494";

export const complete = (total: string, fresh = true): PlannerFigure => ({
  state: "complete",
  total,
  priced: total,
  unpriced: "0",
  fresh,
  reasons: [],
});
export const partial = (priced: string, unpriced: string): PlannerFigure => ({
  state: "partial",
  total: null,
  priced,
  unpriced,
  fresh: false,
  reasons: ["ladder_too_short"],
});
export const unknown = (...reasons: PlannerFigure["reasons"]): PlannerFigure => ({
  state: "unknown",
  total: null,
  priced: null,
  unpriced: "0",
  fresh: false,
  reasons,
});

export const offer = (over: Partial<PlannerOffer> = {}): PlannerOffer => ({
  hub_id: HUB_A,
  buy: complete("130000"),
  units_offered: "500",
  hauling_counted: false,
  observed_at_unix_ms: String(NOW - 120_000),
  freshness: "fresh",
  age_seconds: null,
  ...over,
});

export const node = (over: Partial<BuildNode> = {}): BuildNode => ({
  type_id: 34,
  depth: 1,
  quantity: "6",
  mode: "buy",
  buildable: false,
  reason: "no_recipe",
  runs: "0",
  surplus: "0",
  inputs: [],
  goal_id: null,
  position: { received: "0", needed_now: "2", expected_locally: "0", still_to_buy: "4", to_build: "0" },
  stock: { picks: [] },
  committed_not_on_trip: false,
  build: unknown("no_recipe"),
  offers: [offer()],
  verdict: { mark: null, hub_id: null, blocks: [] },
  seconds: null,
  ...over,
});

/** A built hull with a bought mineral, a part that is built and one that cannot be priced. */
export const tree = (over: Partial<BuildTree> = {}): BuildTree => ({
  id: TREE_ID,
  version: 4,
  root_type_id: 5000,
  units: "2",
  source: "character:1",
  location_id: HUB_A,
  nodes: [
    node({
      type_id: 5000,
      depth: 0,
      quantity: "2",
      mode: "build",
      buildable: true,
      reason: null,
      runs: "2",
      goal_id: "a".repeat(32),
      position: null,
      inputs: [
        { type_id: 34, need: "6" },
        { type_id: 5200, need: "2" },
      ],
      build: complete("120050"),
      seconds: "1200",
      offers: [offer({ buy: complete("130000") })],
      verdict: { mark: "build", hub_id: HUB_A, blocks: [] },
    }),
    node({
      type_id: 34,
      depth: 1,
      quantity: "6",
      stock: {
        picks: [
          { source: "character:1", location_id: HUB_A, free: "9", units: "2", counts: true, override: false },
          { source: "manual", location_id: HUB_B, free: "50", units: "4", counts: false, override: false },
        ],
      },
      offers: [
        offer({ hub_id: HUB_A, buy: complete("600") }),
        offer({
          hub_id: HUB_B,
          buy: partial("400", "3"),
          units_offered: "3",
          freshness: "stale",
          age_seconds: 5400,
          observed_at_unix_ms: String(NOW - 5_400_000),
        }),
      ],
    }),
    node({
      type_id: 5200,
      depth: 1,
      quantity: "2",
      build: unknown("no_recipe"),
      offers: [offer({ hub_id: HUB_A, buy: unknown("no_price"), freshness: "unavailable", observed_at_unix_ms: null, units_offered: "0" })],
      position: { received: "0", needed_now: "0", expected_locally: "0", still_to_buy: "2", to_build: "0" },
    }),
  ],
  ...over,
});

export const summary = (over: Partial<TreeSummary> = {}): TreeSummary => ({
  id: TREE_ID,
  root_type_id: 5000,
  units: "2",
  source: "character:1",
  location_id: HUB_A,
  state: "active",
  version: 4,
  goals: 2,
  created_at_unix_ms: String(NOW - 7_200_000),
  updated_at_unix_ms: String(NOW - 3_600_000),
  ...over,
});

export const openTrips = (): OpenTrip[] => [
  {
    id: "t".repeat(32),
    name: "Jita run",
    version: 7,
    origin: "Home",
    destination: "Jita",
    updated_at_unix_ms: String(NOW - 60_000),
    holds: [{ id: "h1", name: "Cargo", capacity_micro_m3: "5000000000", specialised: false, accepted: [] }],
  },
];

export const settings = (over: Partial<PlannerSettings> = {}): PlannerSettings => ({
  hubs: [HUB_A, HUB_B],
  valuation_hub: HUB_A,
  hauling_rate: null,
  facility_profile: null,
  facility_profiles: ["Home station"],
  ...over,
});

/** Invented catalog names for the invented ids above; none of it is SDE data. */
export const catalogNames = () => ({
  types: { "5000": "Synthetic Hull", "34": "Tritanium", "5200": "Rare Part" } as Record<string, string | null>,
  stations: { [HUB_A]: "Jita IV - Moon 4", [HUB_B]: "Hek VIII - Moon 12" } as Record<string, string | null>,
  regions: {} as Record<string, string | null>,
});
