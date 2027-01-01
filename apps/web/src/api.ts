// Client for the same-origin /api/v1 routes (docs/integrations/web-api.md). The session cookie is
// HttpOnly, so this code never sees the session token; it only holds the anti-forgery token.

export interface EnabledModules {
  grants: boolean;
  inventory: boolean;
  contracts: boolean;
  logistics: boolean;
  finance?: boolean;
  today?: boolean;
  industry?: boolean;
  colonies?: boolean;
  planning?: boolean;
}

export interface Me {
  workspace: { id: string; created_at_unix_ms: string };
  characters: { id: string; name: string; primary: boolean }[];
  discord_connected: boolean;
  csrf_token: string;
  modules?: EnabledModules;
}

export type MeResult =
  | { kind: "signed-in"; me: Me }
  | { kind: "signed-out" }
  | { kind: "unavailable" };

export interface DiscordDetails {
  consent_at_unix_ms: string | null;
  delivery: "unknown" | "ok" | "needs_attention";
  delivery_reason: "app_uninstalled" | "blocked" | "other" | null;
  /** `null` when the alert count could not be read; never shown as zero. */
  active_alerts: number | null;
}

export interface Dashboard {
  /** `null` when no Discord account is attached to the workspace. */
  discord: DiscordDetails | null;
}

export type DashboardResult =
  | { kind: "ok"; dashboard: Dashboard }
  | { kind: "signed-out" }
  | { kind: "unavailable" };

export type LogoutResult = "done" | "expired" | "failed";

function isEnabledModules(value: unknown): value is EnabledModules {
  if (typeof value !== "object" || value === null) return false;
  const m = value as Record<string, unknown>;
  return (
    typeof m.grants === "boolean" &&
    typeof m.inventory === "boolean" &&
    typeof m.contracts === "boolean" &&
    typeof m.logistics === "boolean" &&
    (m.finance === undefined || typeof m.finance === "boolean") &&
    [m.today, m.industry, m.colonies, m.planning].every((x) => x === undefined || typeof x === "boolean")
  );
}

function isMe(value: unknown): value is Me {
  if (typeof value !== "object" || value === null) return false;
  const v = value as Record<string, unknown>;
  const ws = v.workspace as Record<string, unknown> | undefined;
  return (
    typeof ws?.id === "string" &&
    typeof ws.created_at_unix_ms === "string" &&
    Array.isArray(v.characters) &&
    v.characters.every(
      (c) =>
        typeof c === "object" &&
        c !== null &&
        typeof (c as Record<string, unknown>).id === "string" &&
        typeof (c as Record<string, unknown>).name === "string" &&
        typeof (c as Record<string, unknown>).primary === "boolean",
    ) &&
    typeof v.discord_connected === "boolean" &&
    typeof v.csrf_token === "string" &&
    (v.modules === undefined || isEnabledModules(v.modules))
  );
}

export async function fetchMe(): Promise<MeResult> {
  try {
    const response = await fetch("/api/v1/me", {
      credentials: "same-origin",
      headers: { Accept: "application/json" },
    });
    if (response.status === 401) return { kind: "signed-out" };
    if (response.status !== 200) return { kind: "unavailable" };
    const body: unknown = await response.json();
    return isMe(body) ? { kind: "signed-in", me: body } : { kind: "unavailable" };
  } catch {
    return { kind: "unavailable" };
  }
}

function isDiscordDetails(value: unknown): value is DiscordDetails {
  if (typeof value !== "object" || value === null) return false;
  const v = value as Record<string, unknown>;
  return (
    (v.consent_at_unix_ms === null || typeof v.consent_at_unix_ms === "string") &&
    (v.delivery === "unknown" || v.delivery === "ok" || v.delivery === "needs_attention") &&
    (v.delivery_reason === null ||
      v.delivery_reason === "app_uninstalled" ||
      v.delivery_reason === "blocked" ||
      v.delivery_reason === "other") &&
    (v.active_alerts === null || typeof v.active_alerts === "number")
  );
}

export async function fetchDashboard(): Promise<DashboardResult> {
  try {
    const response = await fetch("/api/v1/dashboard", {
      credentials: "same-origin",
      headers: { Accept: "application/json" },
    });
    if (response.status === 401) return { kind: "signed-out" };
    if (response.status !== 200) return { kind: "unavailable" };
    const body = (await response.json()) as { discord?: unknown } | null;
    const discord = body?.discord;
    if (discord === null) return { kind: "ok", dashboard: { discord: null } };
    return isDiscordDetails(discord)
      ? { kind: "ok", dashboard: { discord } }
      : { kind: "unavailable" };
  } catch {
    return { kind: "unavailable" };
  }
}

export async function logout(csrfToken: string): Promise<LogoutResult> {
  try {
    const response = await fetch("/api/v1/session/logout", {
      method: "POST",
      credentials: "same-origin",
      headers: { "X-CSRF-Token": csrfToken },
    });
    if (response.status === 204) return "done";
    if (response.status === 401) return "expired";
    return "failed";
  } catch {
    return "failed";
  }
}

// The server accepts only local paths under /app and replaces anything else, so this only avoids
// sending a pointless value.
export function signInUrl(currentPath: string): string {
  const base = "/api/v1/session/login";
  const local = currentPath === "/app" || currentPath.startsWith("/app/");
  return local ? `${base}?return=${encodeURIComponent(currentPath)}` : base;
}

export interface GrantOffer {
  id: string;
  scopes: string[];
}

export type SourceState = "ok" | "stale" | "rate_limited" | "reauth_required" | "upstream_error";

export interface GrantSource {
  source: string;
  last_complete_at_unix_ms: string | null;
  next_eligible_at_unix_ms: string | null;
  state: SourceState;
}

export interface Grant {
  id: string;
  character_id: string;
  scopes: string[];
  features: string[];
  status: "active" | "needs_reauth";
  sources: GrantSource[];
}

export interface GrantsResponse {
  offers: GrantOffer[];
  grants: Grant[];
}

/** `off` is a server where permission grants are not enabled: the page shows no panel. */
export type GrantsResult =
  | { kind: "ok"; grants: GrantsResponse }
  | { kind: "off" }
  | { kind: "signed-out" }
  | { kind: "unavailable" };

const SOURCE_STATES = ["ok", "stale", "rate_limited", "reauth_required", "upstream_error"];

const isStrings = (v: unknown): v is string[] => Array.isArray(v) && v.every((s) => typeof s === "string");
const isNullableString = (v: unknown) => v === null || typeof v === "string";

function isGrantSource(v: unknown): v is GrantSource {
  if (typeof v !== "object" || v === null) return false;
  const s = v as Record<string, unknown>;
  return (
    typeof s.source === "string" &&
    isNullableString(s.last_complete_at_unix_ms) &&
    isNullableString(s.next_eligible_at_unix_ms) &&
    typeof s.state === "string" &&
    SOURCE_STATES.includes(s.state)
  );
}

function isGrant(v: unknown): v is Grant {
  if (typeof v !== "object" || v === null) return false;
  const g = v as Record<string, unknown>;
  return (
    typeof g.id === "string" &&
    typeof g.character_id === "string" &&
    isStrings(g.scopes) &&
    isStrings(g.features) &&
    (g.status === "active" || g.status === "needs_reauth") &&
    Array.isArray(g.sources) &&
    g.sources.every(isGrantSource)
  );
}

function isGrantsResponse(v: unknown): v is GrantsResponse {
  if (typeof v !== "object" || v === null) return false;
  const r = v as Record<string, unknown>;
  return (
    Array.isArray(r.offers) &&
    r.offers.every((o) => typeof o === "object" && o !== null && typeof (o as Record<string, unknown>).id === "string" && isStrings((o as Record<string, unknown>).scopes)) &&
    Array.isArray(r.grants) &&
    r.grants.every(isGrant)
  );
}

export async function fetchGrants(): Promise<GrantsResult> {
  try {
    const response = await fetch("/api/v1/grants", {
      credentials: "same-origin",
      headers: { Accept: "application/json" },
    });
    if (response.status === 404) return { kind: "off" };
    if (response.status === 401) return { kind: "signed-out" };
    if (response.status !== 200) return { kind: "unavailable" };
    const body: unknown = await response.json();
    return isGrantsResponse(body) ? { kind: "ok", grants: body } : { kind: "unavailable" };
  } catch {
    return { kind: "unavailable" };
  }
}

/** A grant that is already gone counts as disconnected: the goal is reached either way. */
export async function disconnectGrant(grantId: string, csrfToken: string): Promise<LogoutResult> {
  try {
    const response = await fetch(`/api/v1/grants/${encodeURIComponent(grantId)}`, {
      method: "DELETE",
      credentials: "same-origin",
      headers: { "X-CSRF-Token": csrfToken },
    });
    if (response.status === 204 || response.status === 404) return "done";
    if (response.status === 401) return "expired";
    return "failed";
  } catch {
    return "failed";
  }
}

export type StartGrantResult =
  | { kind: "ok"; url: string }
  | { kind: "rejected"; message: string }
  | { kind: "expired" }
  | { kind: "failed" };

/** Asks the server for EVE's consent address. Only an https address is ever followed. */
export async function startGrant(
  characterId: string,
  features: string[],
  csrfToken: string,
): Promise<StartGrantResult> {
  try {
    const response = await fetch("/api/v1/grants", {
      method: "POST",
      credentials: "same-origin",
      headers: { "Content-Type": "application/json", "X-CSRF-Token": csrfToken },
      body: JSON.stringify({ character_id: characterId, features }),
    });
    if (response.status === 401) return { kind: "expired" };
    if (response.status === 400) {
      const body = (await response.json()) as { error?: unknown; message?: unknown } | null;
      if (body?.error === "rejected" && typeof body.message === "string") {
        return { kind: "rejected", message: body.message };
      }
      return { kind: "failed" };
    }
    if (response.status !== 200) return { kind: "failed" };
    const body = (await response.json()) as { authorize_url?: unknown } | null;
    const url = body?.authorize_url;
    return typeof url === "string" && url.startsWith("https://") ? { kind: "ok", url } : { kind: "failed" };
  } catch {
    return { kind: "failed" };
  }
}

export type LocationClass = "station" | "solar_system" | "other" | "missing";

export interface StockLine {
  source: "character" | "manual";
  character_id: string | null;
  location_id: string;
  location_class: LocationClass;
  location_label: string | null;
  has_alias: boolean;
  type_id: number;
  type_name: string | null;
  eligible: number;
  assembled: number;
  fitted: number;
  hold: number;
  non_transferable: number;
  unresolved: number;
  reserved: number;
  available: number;
  deficit: number;
  floor: number;
  eligible_change: number | null;
  /** Micro cubic metres as a decimal string; `null` when the static data has no volume. */
  eligible_volume_micro_m3: string | null;
}

export interface StockSnapshot {
  character_id: string;
  committed_at_unix_ms: string;
  observed_at_unix_ms: string | null;
  skipped_invalid: number;
}

export interface ManualEntry {
  id: string;
  location_id: string;
  location_label: string | null;
  type_id: number;
  type_name: string | null;
  quantity: number;
  author: string;
  updated_at_unix_ms: string;
  version: number;
}

export interface StockFloor {
  type_id: number;
  type_name: string | null;
  quantity: number;
}

export interface Stock {
  lines: StockLine[];
  snapshots: StockSnapshot[];
  manual: ManualEntry[];
  floors: StockFloor[];
  reservations_enabled: boolean;
}

/** `off` is a server where inventory is not enabled: the page shows no stock section. */
export type StockResult =
  | { kind: "ok"; stock: Stock }
  | { kind: "off" }
  | { kind: "signed-out" }
  | { kind: "unavailable" };

const isRecord = (v: unknown): v is Record<string, unknown> => typeof v === "object" && v !== null;

function isStock(v: unknown): v is Stock {
  if (!isRecord(v)) return false;
  return (
    Array.isArray(v.lines) &&
    v.lines.every(
      (l) =>
        isRecord(l) &&
        (l.source === "character" || l.source === "manual") &&
        typeof l.location_id === "string" &&
        typeof l.type_id === "number" &&
        typeof l.eligible === "number" &&
        typeof l.available === "number" &&
        typeof l.deficit === "number" &&
        typeof l.reserved === "number" &&
        typeof l.unresolved === "number" &&
        typeof l.floor === "number" &&
        typeof l.has_alias === "boolean",
    ) &&
    Array.isArray(v.snapshots) &&
    v.snapshots.every((s) => isRecord(s) && typeof s.character_id === "string" && typeof s.committed_at_unix_ms === "string") &&
    Array.isArray(v.manual) &&
    v.manual.every(
      (m) =>
        isRecord(m) &&
        typeof m.id === "string" &&
        typeof m.location_id === "string" &&
        typeof m.type_id === "number" &&
        typeof m.quantity === "number" &&
        typeof m.version === "number",
    ) &&
    Array.isArray(v.floors) &&
    v.floors.every((f) => isRecord(f) && typeof f.type_id === "number" && typeof f.quantity === "number") &&
    typeof v.reservations_enabled === "boolean"
  );
}

export async function fetchStock(): Promise<StockResult> {
  try {
    const response = await fetch("/api/v1/stock", {
      credentials: "same-origin",
      headers: { Accept: "application/json" },
    });
    if (response.status === 404) return { kind: "off" };
    if (response.status === 401) return { kind: "signed-out" };
    if (response.status !== 200) return { kind: "unavailable" };
    const body: unknown = await response.json();
    return isStock(body) ? { kind: "ok", stock: body } : { kind: "unavailable" };
  } catch {
    return { kind: "unavailable" };
  }
}

/** `rejected` carries a sentence the server wrote for the user; `conflict` means a stale version. */
export type StockChange =
  | { kind: "ok" }
  | { kind: "rejected"; message: string }
  | { kind: "conflict" }
  | { kind: "expired" }
  | { kind: "failed" };

async function apiChange(
  prefix: string,
  method: "POST" | "PUT" | "DELETE",
  path: string,
  csrfToken: string,
  body?: unknown,
): Promise<StockChange> {
  try {
    const headers: Record<string, string> = { "X-CSRF-Token": csrfToken };
    if (body !== undefined) headers["Content-Type"] = "application/json";
    const response = await fetch(`${prefix}${path}`, {
      method,
      credentials: "same-origin",
      headers,
      body: body === undefined ? undefined : JSON.stringify(body),
    });
    if (response.status === 200 || response.status === 204) return { kind: "ok" };
    if (response.status === 401) return { kind: "expired" };
    if (response.status === 409) return { kind: "conflict" };
    if (response.status === 400) {
      const parsed: unknown = await response.json().catch(() => null);
      if (isRecord(parsed) && parsed.error === "rejected" && typeof parsed.message === "string") {
        return { kind: "rejected", message: parsed.message };
      }
    }
    return { kind: "failed" };
  } catch {
    return { kind: "failed" };
  }
}

const stockChange = (method: "POST" | "PUT" | "DELETE", path: string, csrfToken: string, body?: unknown) =>
  apiChange("/api/v1/stock", method, path, csrfToken, body);

export const addManual = (locationId: string, typeId: number, quantity: number, csrf: string) =>
  stockChange("POST", "/manual", csrf, { location_id: locationId, type_id: typeId, quantity });

export const updateManual = (id: string, quantity: number, version: number, csrf: string) =>
  stockChange("PUT", `/manual/${encodeURIComponent(id)}`, csrf, { quantity, version });

export const deleteManual = (id: string, version: number, csrf: string) =>
  stockChange("DELETE", `/manual/${encodeURIComponent(id)}?version=${version}`, csrf);

export const setAlias = (locationId: string, alias: string, csrf: string) =>
  stockChange("PUT", `/aliases/${encodeURIComponent(locationId)}`, csrf, { alias });

export const clearAlias = (locationId: string, csrf: string) =>
  stockChange("DELETE", `/aliases/${encodeURIComponent(locationId)}`, csrf);

export const setFloor = (typeId: number, quantity: number, csrf: string) =>
  stockChange("PUT", `/floors/${typeId}`, csrf, { quantity });

export const clearFloor = (typeId: number, csrf: string) =>
  stockChange("DELETE", `/floors/${typeId}`, csrf);

// ---- obligations (P04) ----------------------------------------------------------------------
// Money is ISK hundredths and volumes are micro m³, both as text so a browser number never rounds
// them; ids and times are text too.

export interface ObligationPlace {
  id: string;
  label: string | null;
}

export interface ObligationItem {
  type_id: number;
  type_name: string | null;
  quantity: number;
  side: "give" | "receive";
  kind: "stack" | "singleton" | "blueprint_copy";
}

export type LineStatus =
  | "priced"
  | "partial"
  | "stale"
  | "no_orders"
  | "not_collected"
  | "unknown_location"
  | "unpriced";

export interface AppraisalLine {
  type_id: number;
  type_name: string | null;
  quantity: number;
  side: "give" | "receive";
  basis: "bid" | "ask";
  status: LineStatus;
  priced_quantity: number;
  value: string;
  ladder_cut: boolean;
  observed_at_unix_ms: string | null;
}

export interface Appraisal {
  lines: AppraisalLine[];
  receive_liquidation: string;
  give_replacement: string;
  isk_in: string;
  isk_out: string;
  complete: boolean;
  net_estimate: string | null;
}

export interface Obligation {
  id: string;
  origin: "esi" | "manual";
  kind: "item_exchange" | "courier";
  role: "issuer" | "assignee" | "acceptor" | null;
  phase: "open" | "expired" | "in_progress" | "overdue" | "settled" | "closed";
  title: string;
  character_id: string | null;
  contract_id: string | null;
  start: ObligationPlace | null;
  end: ObligationPlace | null;
  isk_in: string;
  isk_out: string;
  collateral: string;
  volume_micro_m3: string | null;
  deadline_at_unix_ms: string | null;
  items_state: "none" | "pending" | "known" | "hidden" | "sealed";
  items: ObligationItem[];
  appraisal: Appraisal | null;
  appraisal_note: "hidden" | "sealed" | "pending" | "none" | "not_open" | null;
  stock: { type_id: number; type_name: string | null; needed: number; available: number | null }[];
  evidence_conflict: boolean;
  vanished: boolean;
  reconciliation: "not_required" | "awaiting_assets" | "needs_review" | "no_asset_data" | "acknowledged";
  version: number;
}

export interface ObligationSource {
  character_id: string;
  committed_at_unix_ms: string;
  observed_at_unix_ms: string | null;
  skipped_invalid: number;
  skipped_other: number;
}

export interface Obligations {
  obligations: Obligation[];
  sources: ObligationSource[];
  imports_enabled: boolean;
  reminders_enabled: boolean;
  committed_volume_micro_m3: string;
}

/** `off` is a server where the contracts module is not enabled: the page shows no section. */
export type ObligationsResult =
  | { kind: "ok"; obligations: Obligations }
  | { kind: "off" }
  | { kind: "signed-out" }
  | { kind: "unavailable" };

const isText = (v: unknown): v is string => typeof v === "string";
const isOptionalText = (v: unknown): v is string | null => v === null || isText(v);
const isQuantity = (v: unknown): v is number => typeof v === "number" && Number.isSafeInteger(v) && v >= 0;

function isObligationPlace(v: unknown): v is ObligationPlace {
  return isRecord(v) && isText(v.id) && isOptionalText(v.label);
}

const PHASES = ["open", "expired", "in_progress", "overdue", "settled", "closed"];
const ITEMS_STATES = ["none", "pending", "known", "hidden", "sealed"];
const RECONCILIATION = ["not_required", "awaiting_assets", "needs_review", "no_asset_data", "acknowledged"];
const LINE_STATUS = ["priced", "partial", "stale", "no_orders", "not_collected", "unknown_location", "unpriced"];

function isAppraisal(v: unknown): v is Appraisal {
  return (
    isRecord(v) &&
    Array.isArray(v.lines) &&
    v.lines.every(
      (l) =>
        isRecord(l) &&
        isQuantity(l.type_id) &&
        isOptionalText(l.type_name) &&
        isQuantity(l.quantity) &&
        (l.side === "give" || l.side === "receive") &&
        (l.basis === "bid" || l.basis === "ask") &&
        isText(l.status) &&
        LINE_STATUS.includes(l.status) &&
        isQuantity(l.priced_quantity) &&
        isText(l.value) &&
        typeof l.ladder_cut === "boolean",
    ) &&
    isText(v.receive_liquidation) &&
    isText(v.give_replacement) &&
    typeof v.complete === "boolean" &&
    (v.net_estimate === null || isText(v.net_estimate))
  );
}

function isObligation(v: unknown): v is Obligation {
  return (
    isRecord(v) &&
    isText(v.id) &&
    (v.origin === "esi" || v.origin === "manual") &&
    (v.kind === "item_exchange" || v.kind === "courier") &&
    isText(v.phase) &&
    PHASES.includes(v.phase) &&
    isText(v.title) &&
    (v.role === null || v.role === "issuer" || v.role === "assignee" || v.role === "acceptor") &&
    (v.start === null || isObligationPlace(v.start)) &&
    (v.end === null || isObligationPlace(v.end)) &&
    isText(v.isk_in) &&
    isText(v.isk_out) &&
    isText(v.collateral) &&
    (v.volume_micro_m3 === null || isText(v.volume_micro_m3)) &&
    (v.deadline_at_unix_ms === null || isText(v.deadline_at_unix_ms)) &&
    isText(v.items_state) &&
    ITEMS_STATES.includes(v.items_state) &&
    Array.isArray(v.items) &&
    v.items.every(
      (i) => isRecord(i) && isQuantity(i.type_id) && isOptionalText(i.type_name) && isQuantity(i.quantity)
        && (i.side === "give" || i.side === "receive"),
    ) &&
    (v.appraisal === null || isAppraisal(v.appraisal)) &&
    Array.isArray(v.stock) &&
    v.stock.every((s) => isRecord(s) && isQuantity(s.type_id) && isOptionalText(s.type_name)
      && isQuantity(s.needed) && (s.available === null || isQuantity(s.available))) &&
    typeof v.evidence_conflict === "boolean" &&
    typeof v.vanished === "boolean" &&
    isText(v.reconciliation) &&
    RECONCILIATION.includes(v.reconciliation) &&
    typeof v.version === "number"
  );
}

function isObligations(v: unknown): v is Obligations {
  return (
    isRecord(v) &&
    Array.isArray(v.obligations) &&
    v.obligations.every(isObligation) &&
    Array.isArray(v.sources) &&
    v.sources.every((s) => isRecord(s) && isText(s.character_id) && isText(s.committed_at_unix_ms)
      && isOptionalText(s.observed_at_unix_ms) && isQuantity(s.skipped_invalid) && isQuantity(s.skipped_other)) &&
    typeof v.imports_enabled === "boolean" &&
    typeof v.reminders_enabled === "boolean" &&
    isText(v.committed_volume_micro_m3)
  );
}

export async function fetchObligations(): Promise<ObligationsResult> {
  try {
    const response = await fetch("/api/v1/obligations", {
      credentials: "same-origin",
      headers: { Accept: "application/json" },
    });
    if (response.status === 404) return { kind: "off" };
    if (response.status === 401) return { kind: "signed-out" };
    if (response.status !== 200) return { kind: "unavailable" };
    const body: unknown = await response.json();
    return isObligations(body) ? { kind: "ok", obligations: body } : { kind: "unavailable" };
  } catch {
    return { kind: "unavailable" };
  }
}

const obligationChange = (method: "POST" | "PUT" | "DELETE", path: string, csrfToken: string, body?: unknown) =>
  apiChange("/api/v1/obligations", method, path, csrfToken, body);

export interface ManualObligationInput {
  kind: "item_exchange" | "courier";
  title: string;
  start_location_id: string | null;
  end_location_id: string | null;
  isk_in: string;
  isk_out: string;
  collateral: string;
  volume_m3: string | null;
  expires_at_unix_ms: string | null;
  items: { type_id: number; quantity: number; give: boolean }[];
}

export const addManualObligation = (input: ManualObligationInput, csrf: string) =>
  obligationChange("POST", "/manual", csrf, input);

export const setObligationStatus = (id: string, status: "open" | "done" | "cancelled", version: number, csrf: string) =>
  obligationChange("PUT", `/${encodeURIComponent(id)}`, csrf, { status, version });

export const deleteObligation = (id: string, version: number, csrf: string) =>
  obligationChange("DELETE", `/${encodeURIComponent(id)}?version=${version}`, csrf);

export const acknowledgeObligation = (id: string, version: number, csrf: string) =>
  obligationChange("POST", `/${encodeURIComponent(id)}/acknowledge`, csrf, { version });

// --- Trips (P05, docs/integrations/web-api.md) ---

export type TripPhase =
  | "draft"
  | "allocated"
  | "partially_picked_up"
  | "in_transit"
  | "partially_delivered"
  | "reconciled"
  | "cancelled";

export interface TripSummary {
  id: string;
  name: string;
  version: number;
  phase: TripPhase;
  custody_open: boolean;
  updated_at_unix_ms: string;
  to_collect: number;
  in_custody: number;
}

export interface TripHold {
  id: string;
  name: string;
  capacity_micro_m3: string;
  /** `null` is a general hold; otherwise only these item types fit. */
  accepted: number[] | null;
  used_outbound_micro_m3: string;
  used_return_micro_m3: string;
}

export interface TripLine {
  id: string;
  leg: "outbound" | "return";
  type_id: number;
  type_name: string | null;
  quantity: number;
  hold_id: string;
  loaded_volume_micro_m3: string;
  source: { kind: "character" | "manual"; character_id: string | null; location_id: string } | null;
  requirement_ref: string;
  value_limit_hundredths: string | null;
  allocated: boolean;
  collected: number;
  delivered: number;
  returned: number;
  lost: number;
  in_custody: number;
}

export interface TripEvent {
  at_unix_ms: string;
  kind: "allocated" | "collected" | "delivered" | "returned" | "lost" | "released";
  type_id: number;
  quantity: number;
  total_after: number;
  channel: "web" | "discord";
}

export interface Trip {
  id: string;
  name: string;
  version: number;
  phase: TripPhase;
  custody_open: boolean;
  origin: string;
  destination: string;
  outbound: { gate_jumps: number | null; wormhole_crossings: number | null };
  inbound: { gate_jumps: number | null; wormhole_crossings: number | null };
  exit: { label: string; kind: "gate" | "wormhole"; reported_at_unix_ms: string; state: "fresh" | "stale" } | null;
  holds: TripHold[];
  lines: TripLine[];
  history: TripEvent[];
  dispatch_enabled: boolean;
}

export type TripsResult =
  | { kind: "ok"; trips: TripSummary[] }
  | { kind: "off" }
  | { kind: "signed-out" }
  | { kind: "unavailable" };

export type TripResult =
  | { kind: "ok"; trip: Trip }
  | { kind: "not-found" }
  | { kind: "signed-out" }
  | { kind: "unavailable" };

const isTripSummary = (v: unknown): v is TripSummary =>
  isRecord(v) &&
  typeof v.id === "string" &&
  typeof v.name === "string" &&
  typeof v.version === "number" &&
  typeof v.phase === "string" &&
  typeof v.custody_open === "boolean" &&
  typeof v.to_collect === "number" &&
  typeof v.in_custody === "number";

const isTrip = (v: unknown): v is Trip =>
  isRecord(v) &&
  typeof v.id === "string" &&
  typeof v.name === "string" &&
  typeof v.version === "number" &&
  typeof v.phase === "string" &&
  typeof v.custody_open === "boolean" &&
  typeof v.dispatch_enabled === "boolean" &&
  isRecord(v.outbound) &&
  isRecord(v.inbound) &&
  Array.isArray(v.holds) &&
  Array.isArray(v.history) &&
  Array.isArray(v.lines) &&
  v.lines.every(
    (l) =>
      isRecord(l) &&
      typeof l.id === "string" &&
      (l.leg === "outbound" || l.leg === "return") &&
      typeof l.quantity === "number" &&
      typeof l.collected === "number" &&
      typeof l.delivered === "number" &&
      typeof l.returned === "number" &&
      typeof l.lost === "number",
  );

export async function fetchTrips(): Promise<TripsResult> {
  try {
    const response = await fetch("/api/v1/trips", {
      credentials: "same-origin",
      headers: { Accept: "application/json" },
    });
    if (response.status === 404) return { kind: "off" };
    if (response.status === 401) return { kind: "signed-out" };
    if (response.status !== 200) return { kind: "unavailable" };
    const body: unknown = await response.json();
    return isRecord(body) && Array.isArray(body.trips) && body.trips.every(isTripSummary)
      ? { kind: "ok", trips: body.trips as TripSummary[] }
      : { kind: "unavailable" };
  } catch {
    return { kind: "unavailable" };
  }
}

export async function fetchTrip(id: string): Promise<TripResult> {
  try {
    const response = await fetch(`/api/v1/trips/${encodeURIComponent(id)}`, {
      credentials: "same-origin",
      headers: { Accept: "application/json" },
    });
    // The list already told the page whether logistics is on, so a 404 here is a missing trip.
    if (response.status === 404) return { kind: "not-found" };
    if (response.status === 401) return { kind: "signed-out" };
    if (response.status !== 200) return { kind: "unavailable" };
    const body: unknown = await response.json();
    return isTrip(body) ? { kind: "ok", trip: body } : { kind: "unavailable" };
  } catch {
    return { kind: "unavailable" };
  }
}

/**
 * What a change to a trip returned. `conflict` means the version moved on (reload and look);
 * `paused` is dispatch switched off; the others carry the server's own words or numbers.
 */
export type TripChange =
  | { kind: "ok"; trip: Trip }
  | { kind: "rejected"; message: string }
  | { kind: "blocked"; message: string }
  | { kind: "does_not_fit"; fits: number }
  | { kind: "insufficient"; available: number }
  | { kind: "conflict" }
  | { kind: "paused" }
  | { kind: "expired" }
  | { kind: "failed" };

async function tripChange(
  method: "POST" | "PUT" | "DELETE",
  path: string,
  csrfToken: string,
  body?: unknown,
): Promise<TripChange> {
  try {
    const headers: Record<string, string> = { "X-CSRF-Token": csrfToken };
    if (body !== undefined) headers["Content-Type"] = "application/json";
    const response = await fetch(path, {
      method,
      credentials: "same-origin",
      headers,
      body: body === undefined ? undefined : JSON.stringify(body),
    });
    if (response.status === 200) {
      const parsed: unknown = await response.json().catch(() => null);
      return isTrip(parsed) ? { kind: "ok", trip: parsed } : { kind: "failed" };
    }
    if (response.status === 401) return { kind: "expired" };
    const parsed: unknown = await response.json().catch(() => null);
    const error = isRecord(parsed) ? parsed.error : undefined;
    if (response.status === 409) return error === "paused" ? { kind: "paused" } : { kind: "conflict" };
    if (response.status === 400 && isRecord(parsed) && error === "rejected" && typeof parsed.message === "string") {
      return { kind: "rejected", message: parsed.message };
    }
    if (response.status === 422 && isRecord(parsed)) {
      if (error === "blocked" && typeof parsed.message === "string") return { kind: "blocked", message: parsed.message };
      if (error === "does_not_fit" && typeof parsed.fits === "number") return { kind: "does_not_fit", fits: parsed.fits };
      if (error === "insufficient" && typeof parsed.available === "number") {
        return { kind: "insufficient", available: parsed.available };
      }
    }
    return { kind: "failed" };
  } catch {
    return { kind: "failed" };
  }
}

export const createTrip = (name: string, origin: string, destination: string, csrf: string) =>
  tripChange("POST", "/api/v1/trips", csrf, { name, origin, destination });

export const addHold = (
  trip: Trip,
  hold: { name: string; capacity_m3: string; accepted: number[] | null },
  csrf: string,
) => tripChange("POST", `/api/v1/trips/${trip.id}/holds`, csrf, { version: trip.version, ...hold });

export const removeHold = (trip: Trip, holdId: string, csrf: string) =>
  tripChange("DELETE", `/api/v1/trips/${trip.id}/holds/${holdId}?version=${trip.version}`, csrf);

export const reportExit = (trip: Trip, label: string, kind: "gate" | "wormhole", csrf: string) =>
  tripChange("PUT", `/api/v1/trips/${trip.id}/exit`, csrf, { version: trip.version, label, kind });

export interface LineInput {
  leg: "outbound" | "return";
  hold_id: string;
  type_id: number;
  quantity: number;
  source: { kind: "manual"; character_id: null; location_id: string } | { kind: "character"; character_id: string; location_id: string } | null;
  requirement_ref: string;
}

export const addLine = (trip: Trip, line: LineInput, csrf: string) =>
  tripChange("POST", `/api/v1/trips/${trip.id}/lines`, csrf, { version: trip.version, ...line });

export const removeLine = (trip: Trip, lineId: string, csrf: string) =>
  tripChange("DELETE", `/api/v1/trips/${trip.id}/lines/${lineId}?version=${trip.version}`, csrf);

export const allocateTrip = (trip: Trip, csrf: string) =>
  tripChange("POST", `/api/v1/trips/${trip.id}/allocate`, csrf, { version: trip.version });

export const cancelTrip = (trip: Trip, csrf: string) =>
  tripChange("POST", `/api/v1/trips/${trip.id}/cancel`, csrf, { version: trip.version });

/** "Collected (or delivered) is now `target`; I saw `expected`." Repeating it changes nothing. */
export const confirmLine = (
  step: "collect" | "deliver",
  lineId: string,
  expected: number,
  target: number,
  csrf: string,
) => tripChange("POST", `/api/v1/trip-lines/${lineId}/${step}`, csrf, { expected, target });

export const resolveLine = (lineId: string, expected: number, target: number, lost: boolean, csrf: string) =>
  tripChange("POST", `/api/v1/trip-lines/${lineId}/resolve`, csrf, { expected, target, lost });

// --- Finance (P09, docs/integrations/web-api.md) ---
// ISK is integer hundredths as text; quantities, ids and times travel as text so nothing rounds them.

export type FinanceOrigin = "manual" | "wallet";

export const FINANCE_CATEGORIES = [
  "unclassified",
  "gas",
  "pi",
  "manufacturing",
  "ratting",
  "hauling",
  "trading",
  "other",
] as const;

export type FinanceCategory = (typeof FINANCE_CATEGORIES)[number];

export type FinanceSaleStatus = "realized" | "unresolved";
export type FinanceUnresolvedReason = "basis_unknown" | "fees_unreconciled" | "journal_mismatch";
export type FinanceTransferKind = "isk" | "goods";

export interface FinanceSale {
  id: string;
  origin: FinanceOrigin;
  type_id: number;
  quantity: string;
  unit_price: string;
  gross: string;
  fees: string | null;
  basis: string;
  unknown_quantity: string;
  status: FinanceSaleStatus;
  reason: FinanceUnresolvedReason | null;
  profit: string | null;
  category: FinanceCategory;
  character_id: string | null;
  sold_at_unix_ms: string;
  version: number;
}

export interface FinanceLot {
  id: string;
  origin: FinanceOrigin;
  type_id: number;
  quantity: string;
  remaining: string;
  unit_cost: string | null;
  fees: string;
  category: FinanceCategory;
  character_id: string | null;
  acquired_at_unix_ms: string;
  version: number;
}

export interface FinanceTransfer {
  id: string;
  kind: FinanceTransferKind;
  from_character: string;
  to_character: string;
  type_id: number | null;
  quantity: string | null;
  amount: string | null;
  moved_at_unix_ms: string;
}

export interface FinanceSource {
  character_id: string;
  committed_at_unix_ms: string;
  observed_at_unix_ms: string | null;
  skipped_invalid: number;
  skipped_other: number;
}

export interface FinanceOverview {
  sales: FinanceSale[];
  lots: FinanceLot[];
  transfers: FinanceTransfer[];
  sources: FinanceSource[];
  realized_total: string;
  unresolved_gross: string;
  unresolved_sales: number;
  unsold_cost: string;
  unsold_cost_unknown_quantity: string;
  imports_enabled: boolean;
}

/** `off` is a server where the finance module is not enabled. */
export type FinanceResult =
  | { kind: "ok"; finance: FinanceOverview }
  | { kind: "off" }
  | { kind: "signed-out" }
  | { kind: "unavailable" };

export type FinanceChange = StockChange;

const FINANCE_REASONS: readonly string[] = ["basis_unknown", "fees_unreconciled", "journal_mismatch"];

const isFinanceCategory = (v: unknown): v is FinanceCategory =>
  isText(v) && (FINANCE_CATEGORIES as readonly string[]).includes(v);

const isFinanceOrigin = (v: unknown): v is FinanceOrigin => v === "manual" || v === "wallet";

function isFinanceSale(v: unknown): v is FinanceSale {
  if (!isRecord(v)) return false;
  const statusOk =
    (v.status === "realized" && isText(v.profit) && v.reason === null) ||
    (v.status === "unresolved" && v.profit === null && isText(v.reason) && FINANCE_REASONS.includes(v.reason));
  return (
    isText(v.id) &&
    isFinanceOrigin(v.origin) &&
    isQuantity(v.type_id) &&
    isText(v.quantity) &&
    isText(v.unit_price) &&
    isText(v.gross) &&
    isOptionalText(v.fees) &&
    isText(v.basis) &&
    isText(v.unknown_quantity) &&
    statusOk &&
    isFinanceCategory(v.category) &&
    isOptionalText(v.character_id) &&
    isText(v.sold_at_unix_ms) &&
    isQuantity(v.version)
  );
}

function isFinanceLot(v: unknown): v is FinanceLot {
  return (
    isRecord(v) &&
    isText(v.id) &&
    isFinanceOrigin(v.origin) &&
    isQuantity(v.type_id) &&
    isText(v.quantity) &&
    isText(v.remaining) &&
    isOptionalText(v.unit_cost) &&
    isText(v.fees) &&
    isFinanceCategory(v.category) &&
    isOptionalText(v.character_id) &&
    isText(v.acquired_at_unix_ms) &&
    isQuantity(v.version)
  );
}

function isFinanceTransfer(v: unknown): v is FinanceTransfer {
  return (
    isRecord(v) &&
    isText(v.id) &&
    (v.kind === "isk" || v.kind === "goods") &&
    isText(v.from_character) &&
    isText(v.to_character) &&
    (v.type_id === null || isQuantity(v.type_id)) &&
    isOptionalText(v.quantity) &&
    isOptionalText(v.amount) &&
    isText(v.moved_at_unix_ms)
  );
}

function isFinanceOverview(v: unknown): v is FinanceOverview {
  return (
    isRecord(v) &&
    Array.isArray(v.sales) &&
    v.sales.every(isFinanceSale) &&
    Array.isArray(v.lots) &&
    v.lots.every(isFinanceLot) &&
    Array.isArray(v.transfers) &&
    v.transfers.every(isFinanceTransfer) &&
    Array.isArray(v.sources) &&
    v.sources.every(
      (s) =>
        isRecord(s) &&
        isText(s.character_id) &&
        isText(s.committed_at_unix_ms) &&
        isOptionalText(s.observed_at_unix_ms) &&
        isQuantity(s.skipped_invalid) &&
        isQuantity(s.skipped_other),
    ) &&
    isText(v.realized_total) &&
    isText(v.unresolved_gross) &&
    isQuantity(v.unresolved_sales) &&
    isText(v.unsold_cost) &&
    isText(v.unsold_cost_unknown_quantity) &&
    typeof v.imports_enabled === "boolean"
  );
}

export async function fetchFinance(): Promise<FinanceResult> {
  try {
    const response = await fetch("/api/v1/finance", {
      credentials: "same-origin",
      headers: { Accept: "application/json" },
    });
    if (response.status === 404) return { kind: "off" };
    if (response.status === 401) return { kind: "signed-out" };
    if (response.status !== 200) return { kind: "unavailable" };
    const body: unknown = await response.json();
    return isFinanceOverview(body) ? { kind: "ok", finance: body } : { kind: "unavailable" };
  } catch {
    return { kind: "unavailable" };
  }
}

const financeChange = (method: "POST" | "PUT" | "DELETE", path: string, csrfToken: string, body?: unknown) =>
  apiChange("/api/v1/finance", method, path, csrfToken, body);

export interface FinanceLotInput {
  type_id: number;
  quantity: number;
  unit_cost: string | null;
  fees: string;
  character_id: string | null;
  acquired_at_unix_ms: string | null;
  category: FinanceCategory;
  note: string;
}

export interface FinanceSaleInput {
  type_id: number;
  quantity: number;
  unit_price: string;
  fees: string | null;
  character_id: string | null;
  sold_at_unix_ms: string | null;
  category: FinanceCategory;
  note: string;
}

export interface FinanceTransferInput {
  kind: FinanceTransferKind;
  from_character: string;
  to_character: string;
  type_id: number | null;
  quantity: number | null;
  amount: string | null;
  moved_at_unix_ms: string | null;
  note: string;
}

export const addFinanceLot = (input: FinanceLotInput, csrf: string) =>
  financeChange("POST", "/lots", csrf, input);

export const addFinanceSale = (input: FinanceSaleInput, csrf: string) =>
  financeChange("POST", "/sales", csrf, input);

export const addFinanceTransfer = (input: FinanceTransferInput, csrf: string) =>
  financeChange("POST", "/transfers", csrf, input);

export const setFinanceSaleFees = (id: string, fees: string, version: number, csrf: string) =>
  financeChange("PUT", `/sales/${encodeURIComponent(id)}/fees`, csrf, { fees, version });

export const classifyFinanceRecord = (
  kind: "lots" | "sales",
  id: string,
  category: FinanceCategory,
  version: number,
  csrf: string,
) => financeChange("PUT", `/${kind}/${encodeURIComponent(id)}/category`, csrf, { category, version });

export const deleteFinanceRecord = (kind: "lots" | "sales" | "transfers", id: string, csrf: string) =>
  financeChange("DELETE", `/${kind}/${encodeURIComponent(id)}`, csrf);

// ---- L02: Today and the industry, colonies and planning pages (ADR 0038) ----

const isStr = (v: unknown): v is string => typeof v === "string";
const isStrOrNull = (v: unknown): v is string | null => v === null || typeof v === "string";
const isNum = (v: unknown): v is number => typeof v === "number" && Number.isFinite(v);
const isArr = <T>(v: unknown, check: (x: unknown) => x is T): v is T[] => Array.isArray(v) && v.every(check);

async function getJson<T>(
  path: string,
  validate: (body: unknown) => body is T,
): Promise<{ kind: "ok"; value: T } | { kind: "off" } | { kind: "signed-out" } | { kind: "unavailable" }> {
  try {
    const response = await fetch(path, { credentials: "same-origin", headers: { Accept: "application/json" } });
    if (response.status === 404) return { kind: "off" };
    if (response.status === 401) return { kind: "signed-out" };
    if (response.status !== 200) return { kind: "unavailable" };
    const body: unknown = await response.json();
    return validate(body) ? { kind: "ok", value: body } : { kind: "unavailable" };
  } catch {
    return { kind: "unavailable" };
  }
}

export type TodayBand = "needs_now" | "blocked" | "worth_a_look";

export interface TodayItem {
  /** Names the item for snoozing; never shown. */
  key: string;
  source: string;
  band: TodayBand;
  due_unix_ms: string | null;
  title: string;
  detail: string | null;
  link: string;
  observed_at_unix_ms: string | null;
}

export interface Today {
  items: TodayItem[];
  snoozed: TodayItem[];
  sources: { module: string; state: "ok" | "unavailable" }[];
}

export type TodayResult =
  | { kind: "ok"; today: Today }
  | { kind: "off" }
  | { kind: "signed-out" }
  | { kind: "unavailable" };

function isTodayItem(v: unknown): v is TodayItem {
  return (
    isRecord(v) &&
    isStr(v.key) &&
    isStr(v.source) &&
    (v.band === "needs_now" || v.band === "blocked" || v.band === "worth_a_look") &&
    isStrOrNull(v.due_unix_ms) &&
    isStr(v.title) &&
    isStrOrNull(v.detail) &&
    isStr(v.link) &&
    v.link.startsWith("/app/") &&
    isStrOrNull(v.observed_at_unix_ms)
  );
}

function isToday(v: unknown): v is Today {
  return (
    isRecord(v) &&
    isArr(v.items, isTodayItem) &&
    isArr(v.snoozed, isTodayItem) &&
    isArr(
      v.sources,
      (s): s is Today["sources"][number] =>
        isRecord(s) && isStr(s.module) && (s.state === "ok" || s.state === "unavailable"),
    )
  );
}

export async function fetchToday(): Promise<TodayResult> {
  const r = await getJson("/api/v1/today", isToday);
  return r.kind === "ok" ? { kind: "ok", today: r.value } : r;
}

const todayChange = (method: "PUT" | "DELETE", key: string, csrf: string) =>
  apiChange("/api/v1/today/snoozes", method, `/${encodeURIComponent(key)}`, csrf);

export const snoozeItem = (key: string, csrf: string) => todayChange("PUT", key, csrf);
export const unsnoozeItem = (key: string, csrf: string) => todayChange("DELETE", key, csrf);

export type JobStatus = "reserved" | "running" | "finished" | "delivered" | "cancelled";

export interface IndustryPlan {
  id: string;
  name: string;
  blueprint_id: string;
  product_type_id: number;
  runs: string;
  status: JobStatus;
  ends_at_unix_ms: string | null;
  install_fee: string | null;
  expected_output: string;
  delivered_output: string | null;
  inputs: { type_id: number; quantity: string; reservation_held: boolean }[];
  version: number;
}

export interface IndustryBlueprint {
  id: string;
  blueprint_type_id: number;
  product_type_id: number;
  kind: "original" | "copy";
  runs_remaining: string | null;
  committed_runs: string;
  me_level: number;
  te_level: number;
  owner_character_id: string | null;
  recipe_version: string;
}

export interface Industry {
  plans_enabled: boolean;
  blueprints: IndustryBlueprint[];
  plans: IndustryPlan[];
}

export type IndustryResult =
  | { kind: "ok"; industry: Industry }
  | { kind: "off" }
  | { kind: "signed-out" }
  | { kind: "unavailable" };

const JOB_STATUSES = ["reserved", "running", "finished", "delivered", "cancelled"];

function isIndustryPlan(v: unknown): v is IndustryPlan {
  return (
    isRecord(v) &&
    isStr(v.id) &&
    isStr(v.name) &&
    isStr(v.blueprint_id) &&
    isNum(v.product_type_id) &&
    isStr(v.runs) &&
    isStr(v.status) &&
    JOB_STATUSES.includes(v.status) &&
    isStrOrNull(v.ends_at_unix_ms) &&
    isStrOrNull(v.install_fee) &&
    isStr(v.expected_output) &&
    isStrOrNull(v.delivered_output) &&
    isArr(
      v.inputs,
      (i): i is IndustryPlan["inputs"][number] =>
        isRecord(i) && isNum(i.type_id) && isStr(i.quantity) && typeof i.reservation_held === "boolean",
    ) &&
    isNum(v.version)
  );
}

function isIndustryBlueprint(v: unknown): v is IndustryBlueprint {
  return (
    isRecord(v) &&
    isStr(v.id) &&
    isNum(v.blueprint_type_id) &&
    isNum(v.product_type_id) &&
    (v.kind === "original" || v.kind === "copy") &&
    isStrOrNull(v.runs_remaining) &&
    isStr(v.committed_runs) &&
    isNum(v.me_level) &&
    isNum(v.te_level) &&
    isStrOrNull(v.owner_character_id) &&
    isStr(v.recipe_version)
  );
}

function isIndustry(v: unknown): v is Industry {
  return (
    isRecord(v) &&
    typeof v.plans_enabled === "boolean" &&
    isArr(v.blueprints, isIndustryBlueprint) &&
    isArr(v.plans, isIndustryPlan)
  );
}

export async function fetchIndustry(): Promise<IndustryResult> {
  const r = await getJson("/api/v1/industry", isIndustry);
  return r.kind === "ok" ? { kind: "ok", industry: r.value } : r;
}

export const deliverPlan = (planId: string, quantity: number, csrf: string) =>
  apiChange("/api/v1/industry", "POST", `/plans/${encodeURIComponent(planId)}/deliver`, csrf, { quantity });

export type ColonyFlagKind =
  | "unrouted_extractor"
  | "missing_input"
  | "unknown_recipe"
  | "storage_uncertain"
  | "stale_layout"
  | "extractor_expired";

export interface Colony {
  character_id: string;
  planet_id: string;
  planet_type: string;
  last_update_unix_ms: string;
  observed_at_unix_ms: string;
  pins: { pin_id: string; type_id: number; expiry_unix_ms: string | null }[];
  flags: { kind: ColonyFlagKind; type_id?: number }[];
  expected: {
    pin_id: string;
    type_id: number;
    kind: "extraction" | "production";
    /** `null` is unknown, never zero. */
    amount: string | null;
    basis: "observed" | "assumed" | "unknown";
    until_unix_ms: string | null;
  }[];
}

export interface Colonies {
  colonies: Colony[];
  pickups: {
    pickup_id: string;
    character_id: string;
    planet_id: string;
    type_id: number;
    proposed_amount: string | null;
    proposed_basis: "observed" | "assumed" | "unknown";
    collected: string | null;
    state: "proposed" | "confirmed";
  }[];
}

export type ColoniesResult =
  | { kind: "ok"; colonies: Colonies }
  | { kind: "off" }
  | { kind: "signed-out" }
  | { kind: "unavailable" };

const BASES = ["observed", "assumed", "unknown"];
const FLAGS = ["unrouted_extractor", "missing_input", "unknown_recipe", "storage_uncertain", "stale_layout", "extractor_expired"];

function isColony(v: unknown): v is Colony {
  return (
    isRecord(v) &&
    isStr(v.character_id) &&
    isStr(v.planet_id) &&
    isStr(v.planet_type) &&
    isStr(v.last_update_unix_ms) &&
    isStr(v.observed_at_unix_ms) &&
    isArr(v.pins, (p): p is Colony["pins"][number] => isRecord(p) && isStr(p.pin_id) && isNum(p.type_id) && isStrOrNull(p.expiry_unix_ms)) &&
    isArr(v.flags, (f): f is Colony["flags"][number] => isRecord(f) && isStr(f.kind) && FLAGS.includes(f.kind)) &&
    isArr(
      v.expected,
      (e): e is Colony["expected"][number] =>
        isRecord(e) &&
        isStr(e.pin_id) &&
        isNum(e.type_id) &&
        (e.kind === "extraction" || e.kind === "production") &&
        isStrOrNull(e.amount) &&
        isStr(e.basis) &&
        BASES.includes(e.basis) &&
        isStrOrNull(e.until_unix_ms),
    )
  );
}

function isColonies(v: unknown): v is Colonies {
  return (
    isRecord(v) &&
    isArr(v.colonies, isColony) &&
    isArr(
      v.pickups,
      (p): p is Colonies["pickups"][number] =>
        isRecord(p) &&
        isStr(p.pickup_id) &&
        isStr(p.character_id) &&
        isStr(p.planet_id) &&
        isNum(p.type_id) &&
        isStrOrNull(p.proposed_amount) &&
        isStr(p.proposed_basis) &&
        BASES.includes(p.proposed_basis) &&
        isStrOrNull(p.collected) &&
        (p.state === "proposed" || p.state === "confirmed"),
    )
  );
}

export async function fetchColonies(): Promise<ColoniesResult> {
  const r = await getJson("/api/v1/colonies", isColonies);
  return r.kind === "ok" ? { kind: "ok", colonies: r.value } : r;
}

export interface PlanningGoal {
  id: string;
  name: string;
  product_type_id: number;
  units: string;
  state: "active" | "completed" | "cancelled";
  version: number;
  plan_id: string | null;
  inputs_consumed: boolean;
  delivered_output: string | null;
  surplus_exportable: string;
  exported: string;
  lines: {
    line_no: number;
    revision: number;
    type_id: number;
    quantity: string;
    policy: "wait" | "buy" | "build";
    received: string;
    needed_now: string;
    expected_locally: string;
    still_to_buy: string;
    /** Units a child goal builds (the build planner, L03). */
    to_build: string;
    blocked: boolean;
  }[];
  suggestions: {
    id: string;
    line_no: number;
    type_id: number;
    kind: "pickup" | "shopping";
    quantity: string;
    status: string;
    due_at_unix_ms: string | null;
    received: string;
  }[];
  exceptions: { line_no: number; kind: "missed_pickup" | "committed_outdated" }[];
}

export interface Planning {
  suggestions_enabled: boolean;
  goals: PlanningGoal[];
}

export type PlanningResult =
  | { kind: "ok"; planning: Planning }
  | { kind: "off" }
  | { kind: "signed-out" }
  | { kind: "unavailable" };

function isGoal(v: unknown): v is PlanningGoal {
  return (
    isRecord(v) &&
    isStr(v.id) &&
    isStr(v.name) &&
    isNum(v.product_type_id) &&
    isStr(v.units) &&
    (v.state === "active" || v.state === "completed" || v.state === "cancelled") &&
    isNum(v.version) &&
    isStrOrNull(v.plan_id) &&
    typeof v.inputs_consumed === "boolean" &&
    isStrOrNull(v.delivered_output) &&
    isStr(v.surplus_exportable) &&
    isStr(v.exported) &&
    isArr(
      v.lines,
      (l): l is PlanningGoal["lines"][number] =>
        isRecord(l) &&
        isNum(l.line_no) &&
        isNum(l.revision) &&
        isNum(l.type_id) &&
        isStr(l.quantity) &&
        (l.policy === "wait" || l.policy === "buy" || l.policy === "build") &&
        isStr(l.received) &&
        isStr(l.needed_now) &&
        isStr(l.expected_locally) &&
        isStr(l.still_to_buy) &&
        isStr(l.to_build) &&
        typeof l.blocked === "boolean",
    ) &&
    isArr(
      v.suggestions,
      (s): s is PlanningGoal["suggestions"][number] =>
        isRecord(s) &&
        isStr(s.id) &&
        isNum(s.line_no) &&
        isNum(s.type_id) &&
        (s.kind === "pickup" || s.kind === "shopping") &&
        isStr(s.quantity) &&
        isStr(s.status) &&
        isStrOrNull(s.due_at_unix_ms) &&
        isStr(s.received),
    ) &&
    isArr(
      v.exceptions,
      (e): e is PlanningGoal["exceptions"][number] =>
        isRecord(e) && isNum(e.line_no) && (e.kind === "missed_pickup" || e.kind === "committed_outdated"),
    )
  );
}

function isPlanning(v: unknown): v is Planning {
  return isRecord(v) && typeof v.suggestions_enabled === "boolean" && isArr(v.goals, isGoal);
}

export async function fetchPlanning(): Promise<PlanningResult> {
  const r = await getJson("/api/v1/planning", isPlanning);
  return r.kind === "ok" ? { kind: "ok", planning: r.value } : r;
}

export const replanLine = (goalId: string, line: number, version: number, policy: "wait" | "buy", csrf: string) =>
  apiChange("/api/v1/planning", "POST", `/goals/${encodeURIComponent(goalId)}/lines/${line}/replan`, csrf, {
    version,
    policy,
  });

// ---- L03: the build planner (ADR 0046) ----
// ISK is integer hundredths as text. A figure that is unknown has no amount (`total` and `priced` are
// null), never 0; a validator that sees an amount on an unknown figure, or none on a complete one,
// refuses the whole answer instead of showing a guess.

export type FigureReason =
  | "no_price"
  | "price_stale"
  | "ladder_too_short"
  | "no_hub"
  | "too_large"
  | "no_facility_profile"
  | "no_cost_index"
  | "no_recipe"
  | "no_blueprint";
const FIGURE_REASONS: readonly string[] = [
  "no_price", "price_stale", "ladder_too_short", "no_hub", "too_large", "no_facility_profile", "no_cost_index", "no_recipe", "no_blueprint",
];

export interface PlannerFigure {
  state: "unknown" | "partial" | "complete";
  total: string | null;
  priced: string | null;
  unpriced: string;
  fresh: boolean;
  reasons: FigureReason[];
}

export interface PlannerOffer {
  hub_id: string;
  buy: PlannerFigure;
  units_offered: string;
  hauling_counted: boolean;
  observed_at_unix_ms: string | null;
  freshness: "fresh" | "stale" | "unavailable";
  age_seconds: number | null;
}

export interface PlannerVerdict {
  mark: "build" | "buy" | null;
  hub_id: string | null;
  blocks: { side: "build" | "buy"; hub_id: string | null; why: "unknown" | "partial" | "stale" | "no_hub" }[];
}

export interface PlannerPick {
  source: string;
  location_id: string;
  free: string;
  units: string;
  counts: boolean;
  override: boolean;
}

export interface BuildNode {
  type_id: number;
  depth: number;
  quantity: string;
  mode: "build" | "buy";
  buildable: boolean;
  reason: "no_recipe" | "no_blueprint" | null;
  runs: string;
  surplus: string;
  inputs: { type_id: number; need: string }[];
  goal_id: string | null;
  position: { received: string; needed_now: string; expected_locally: string; still_to_buy: string; to_build: string } | null;
  stock: { picks: PlannerPick[] };
  committed_not_on_trip: boolean;
  build: PlannerFigure;
  offers: PlannerOffer[];
  verdict: PlannerVerdict;
  seconds: string | null;
}

export interface BuildTree {
  /** `null` in a preview. */
  id: string | null;
  version: number | null;
  root_type_id: number;
  units: string;
  source: string;
  location_id: string;
  nodes: BuildNode[];
}

export interface TreeSummary {
  id: string;
  root_type_id: number;
  units: string;
  source: string;
  location_id: string;
  state: "active" | "cancelled";
  version: number;
  goals: number;
  created_at_unix_ms: string;
  updated_at_unix_ms: string;
}

export interface OpenTrip {
  id: string;
  name: string;
  version: number;
  origin: string;
  destination: string;
  updated_at_unix_ms: string;
  holds: { id: string; name: string; capacity_micro_m3: string; specialised: boolean; accepted: number[] }[];
}

export interface PlannerSettings {
  hubs: string[];
  valuation_hub: string | null;
  /** Hundredths of ISK per cubic metre. */
  hauling_rate: string | null;
  facility_profile: string | null;
  facility_profiles: string[];
}

const DIGITS = /^[0-9]+$/;
const isDigits = (v: unknown): v is string => typeof v === "string" && DIGITS.test(v);
const isDigitsOrNull = (v: unknown): v is string | null => v === null || isDigits(v);

function isFigure(v: unknown): v is PlannerFigure {
  if (!isRecord(v) || typeof v.fresh !== "boolean" || !isDigits(v.unpriced)) return false;
  if (!isArr(v.reasons, (r): r is FigureReason => typeof r === "string" && FIGURE_REASONS.includes(r))) return false;
  if (!isDigitsOrNull(v.total) || !isDigitsOrNull(v.priced)) return false;
  switch (v.state) {
    case "complete":
      return v.total !== null && v.priced === v.total;
    case "partial":
      return v.total === null && v.priced !== null;
    case "unknown":
      return v.total === null && v.priced === null;
    default:
      return false;
  }
}

function isOffer(v: unknown): v is PlannerOffer {
  return (
    isRecord(v) &&
    isDigits(v.hub_id) &&
    isFigure(v.buy) &&
    isDigits(v.units_offered) &&
    typeof v.hauling_counted === "boolean" &&
    isDigitsOrNull(v.observed_at_unix_ms) &&
    (v.freshness === "fresh" || v.freshness === "stale" || v.freshness === "unavailable") &&
    (v.age_seconds === null || (isNum(v.age_seconds) && v.age_seconds >= 0))
  );
}

const isSide = (v: unknown) => v === "build" || v === "buy";

function isVerdict(v: unknown): v is PlannerVerdict {
  return (
    isRecord(v) &&
    (v.mark === null || isSide(v.mark)) &&
    (v.hub_id === null || isDigits(v.hub_id)) &&
    isArr(
      v.blocks,
      (b): b is PlannerVerdict["blocks"][number] =>
        isRecord(b) &&
        isSide(b.side) &&
        (b.hub_id === null || isDigits(b.hub_id)) &&
        (b.why === "unknown" || b.why === "partial" || b.why === "stale" || b.why === "no_hub"),
    )
  );
}

const isPlace = (v: unknown): v is string => isDigits(v);
const isSource = (v: unknown): v is string => typeof v === "string" && /^(manual|character:[0-9]+)$/.test(v);

function isPick(v: unknown): v is PlannerPick {
  return (
    isRecord(v) &&
    isSource(v.source) &&
    isPlace(v.location_id) &&
    isDigits(v.free) &&
    isDigits(v.units) &&
    typeof v.counts === "boolean" &&
    typeof v.override === "boolean"
  );
}

function isNode(v: unknown): v is BuildNode {
  return (
    isRecord(v) &&
    isNum(v.type_id) &&
    isNum(v.depth) &&
    isDigits(v.quantity) &&
    (v.mode === "build" || v.mode === "buy") &&
    typeof v.buildable === "boolean" &&
    (v.reason === null || v.reason === "no_recipe" || v.reason === "no_blueprint") &&
    isDigits(v.runs) &&
    isDigits(v.surplus) &&
    isArr(v.inputs, (i): i is BuildNode["inputs"][number] => isRecord(i) && isNum(i.type_id) && isDigits(i.need)) &&
    (v.goal_id === null || isStr(v.goal_id)) &&
    (v.position === null ||
      (isRecord(v.position) &&
        [v.position.received, v.position.needed_now, v.position.expected_locally, v.position.still_to_buy, v.position.to_build].every(isDigits))) &&
    isRecord(v.stock) &&
    isArr(v.stock.picks, isPick) &&
    typeof v.committed_not_on_trip === "boolean" &&
    isFigure(v.build) &&
    isArr(v.offers, isOffer) &&
    isVerdict(v.verdict) &&
    isDigitsOrNull(v.seconds)
  );
}

function isTree(v: unknown): v is BuildTree {
  return (
    isRecord(v) &&
    (v.id === null || isStr(v.id)) &&
    (v.version === null || isNum(v.version)) &&
    isNum(v.root_type_id) &&
    isDigits(v.units) &&
    isSource(v.source) &&
    isPlace(v.location_id) &&
    isArr(v.nodes, isNode)
  );
}

function isSummary(v: unknown): v is TreeSummary {
  return (
    isRecord(v) &&
    isStr(v.id) &&
    isNum(v.root_type_id) &&
    isDigits(v.units) &&
    isSource(v.source) &&
    isPlace(v.location_id) &&
    (v.state === "active" || v.state === "cancelled") &&
    isNum(v.version) &&
    isNum(v.goals) &&
    isDigits(v.created_at_unix_ms) &&
    isDigits(v.updated_at_unix_ms)
  );
}

function isOpenTrip(v: unknown): v is OpenTrip {
  return (
    isRecord(v) &&
    isStr(v.id) &&
    isStr(v.name) &&
    isNum(v.version) &&
    isStr(v.origin) &&
    isStr(v.destination) &&
    isDigits(v.updated_at_unix_ms) &&
    isArr(
      v.holds,
      (h): h is OpenTrip["holds"][number] =>
        isRecord(h) && isStr(h.id) && isStr(h.name) && isDigits(h.capacity_micro_m3) && typeof h.specialised === "boolean" && isArr(h.accepted, isNum),
    )
  );
}

function isPlannerSettings(v: unknown): v is PlannerSettings {
  return (
    isRecord(v) &&
    isArr(v.hubs, isPlace) &&
    (v.valuation_hub === null || isPlace(v.valuation_hub)) &&
    isDigitsOrNull(v.hauling_rate) &&
    isStrOrNull(v.facility_profile) &&
    isArr(v.facility_profiles, isStr)
  );
}

export type TreeListResult =
  | { kind: "ok"; trees: TreeSummary[] }
  | { kind: "off" }
  | { kind: "signed-out" }
  | { kind: "unavailable" };

export async function fetchTreeList(): Promise<TreeListResult> {
  const r = await getJson("/api/v1/planning/trees", (b): b is { trees: TreeSummary[] } => isRecord(b) && isArr(b.trees, isSummary));
  return r.kind === "ok" ? { kind: "ok", trees: r.value.trees } : r;
}

export type TreeResult =
  | { kind: "ok"; tree: BuildTree }
  | { kind: "not-found" }
  | { kind: "signed-out" }
  | { kind: "unavailable" };

/** One tree, priced again by the server on every read. A 404 means this tree is gone. */
export async function fetchTree(id: string): Promise<TreeResult> {
  const r = await getJson(`/api/v1/planning/trees/${encodeURIComponent(id)}`, isTree);
  if (r.kind === "ok") return { kind: "ok", tree: r.value };
  return r.kind === "off" ? { kind: "not-found" } : r;
}

export type OpenTripsResult =
  | { kind: "ok"; trips: OpenTrip[] }
  | { kind: "off" }
  | { kind: "signed-out" }
  | { kind: "unavailable" };

export async function fetchOpenTrips(): Promise<OpenTripsResult> {
  const r = await getJson("/api/v1/planning/open-trips", (b): b is { trips: OpenTrip[] } => isRecord(b) && isArr(b.trips, isOpenTrip));
  return r.kind === "ok" ? { kind: "ok", trips: r.value.trips } : r;
}

/** Catalog names by id. An id the catalog does not know is null; a missing key was never asked. */
export interface CatalogNames {
  types: Record<string, string | null>;
  stations: Record<string, string | null>;
  regions: Record<string, string | null>;
}

export type NamesResult =
  | { kind: "ok"; names: CatalogNames }
  | { kind: "off" }
  | { kind: "signed-out" }
  | { kind: "unavailable" };

/** The most distinct ids the server answers in one request, over the three kinds together. */
const MAX_NAMES = 100;

const isNameMap = (v: unknown): v is Record<string, string | null> => isRecord(v) && Object.values(v).every(isStrOrNull);
const isCatalogNames = (b: unknown): b is CatalogNames => isRecord(b) && isNameMap(b.types) && isNameMap(b.stations) && isNameMap(b.regions);

/**
 * The names of the ids asked for. More than 100 distinct ids go out as several requests; if any of
 * them fails the whole answer is unavailable, so the page falls back to ids rather than half names.
 */
export async function fetchNames(ask: { types?: number[]; stations?: string[]; regions?: number[] }): Promise<NamesResult> {
  const all: [keyof CatalogNames, string][] = [
    ...[...new Set(ask.types ?? [])].map((i): [keyof CatalogNames, string] => ["types", String(i)]),
    ...[...new Set(ask.stations ?? [])].map((i): [keyof CatalogNames, string] => ["stations", i]),
    ...[...new Set(ask.regions ?? [])].map((i): [keyof CatalogNames, string] => ["regions", String(i)]),
  ];
  const names: CatalogNames = { types: {}, stations: {}, regions: {} };
  for (let at = 0; at < all.length; at += MAX_NAMES) {
    const part: Record<keyof CatalogNames, string[]> = { types: [], stations: [], regions: [] };
    for (const [kind, i] of all.slice(at, at + MAX_NAMES)) part[kind].push(i);
    const query = (Object.keys(part) as (keyof CatalogNames)[])
      .filter((k) => part[k].length > 0)
      .map((k) => `${k}=${encodeURIComponent(part[k].join(","))}`)
      .join("&");
    const r = await getJson(`/api/v1/planning/names?${query}`, isCatalogNames);
    if (r.kind !== "ok") return r;
    Object.assign(names.types, r.value.types);
    Object.assign(names.stations, r.value.stations);
    Object.assign(names.regions, r.value.regions);
  }
  return { kind: "ok", names };
}

export interface NameHit {
  id: string;
  name: string;
}

export type NameSearchResult =
  | { kind: "ok"; hits: NameHit[] }
  | { kind: "off" }
  | { kind: "signed-out" }
  | { kind: "unavailable" };

const isNameHit = (v: unknown): v is NameHit => isRecord(v) && isStr(v.id) && /^[1-9]\d{0,18}$/.test(v.id) && isStr(v.name);

/** Finds marketable items or NPC stations by name. Blank text finds nothing and asks nobody. */
export async function searchNames(kind: "type" | "station", text: string, limit = 10): Promise<NameSearchResult> {
  const q = text.trim();
  if (q === "") return { kind: "ok", hits: [] };
  const r = await getJson(
    `/api/v1/planning/names/search?kind=${kind}&q=${encodeURIComponent(q)}&limit=${limit}`,
    (b): b is { hits: NameHit[] } => isRecord(b) && isArr(b.hits, isNameHit),
  );
  return r.kind === "ok" ? { kind: "ok", hits: r.value.hits } : r;
}

export type PlannerSettingsResult =
  | { kind: "ok"; settings: PlannerSettings }
  | { kind: "off" }
  | { kind: "signed-out" }
  | { kind: "unavailable" };

export async function fetchPlannerSettings(): Promise<PlannerSettingsResult> {
  const r = await getJson("/api/v1/planning/settings", isPlannerSettings);
  return r.kind === "ok" ? { kind: "ok", settings: r.value } : r;
}

/** Why the server did not do what was asked, by its stable code. */
export type RefusalCode =
  | "conflict"
  | "plan_started"
  | "suggestions_off"
  | "dispatch_paused"
  | "tree_limit"
  | "tree_cycle"
  | "too_large"
  | "invalid_tree";
const REFUSALS: readonly string[] = ["conflict", "plan_started", "suggestions_off", "dispatch_paused", "tree_limit", "tree_cycle", "too_large", "invalid_tree"];

type PlannerChange<T> =
  | { kind: "ok"; value: T }
  | { kind: "expired" }
  | { kind: "not-found" }
  | { kind: "rejected"; message: string }
  | { kind: "refused"; code: RefusalCode; limit?: string }
  | { kind: "failed" };

export type TreeChange =
  | { kind: "ok"; tree: BuildTree }
  | Exclude<PlannerChange<never>, { kind: "ok" }>;
export type SettingsChange =
  | { kind: "ok"; settings: PlannerSettings }
  | Exclude<PlannerChange<never>, { kind: "ok" }>;

async function plannerChange<T>(
  method: "POST" | "PUT" | "DELETE",
  path: string,
  csrf: string,
  body: unknown,
  validate: (b: unknown) => b is T,
): Promise<PlannerChange<T>> {
  try {
    const headers: Record<string, string> = { "X-CSRF-Token": csrf, Accept: "application/json" };
    if (body !== undefined) headers["Content-Type"] = "application/json";
    const response = await fetch(path, {
      method,
      credentials: "same-origin",
      headers,
      body: body === undefined ? undefined : JSON.stringify(body),
    });
    if (response.status === 401) return { kind: "expired" };
    if (response.status === 404) return { kind: "not-found" };
    const parsed: unknown = await response.json().catch(() => null);
    if (response.status === 200 || response.status === 201) {
      return validate(parsed) ? { kind: "ok", value: parsed } : { kind: "failed" };
    }
    if (response.status === 400 || response.status === 409) {
      if (isRecord(parsed) && parsed.error === "rejected" && isStr(parsed.message)) return { kind: "rejected", message: parsed.message };
      if (isRecord(parsed) && isStr(parsed.error) && REFUSALS.includes(parsed.error)) {
        const out: { kind: "refused"; code: RefusalCode; limit?: string } = { kind: "refused", code: parsed.error as RefusalCode };
        if (isStr(parsed.limit)) out.limit = parsed.limit;
        return out;
      }
    }
    return { kind: "failed" };
  } catch {
    return { kind: "failed" };
  }
}

async function treeChange(method: "POST" | "PUT" | "DELETE", path: string, csrf: string, body?: unknown): Promise<TreeChange> {
  const r = await plannerChange(method, path, csrf, body, isTree);
  return r.kind === "ok" ? { kind: "ok", tree: r.value } : r;
}

const TREES = "/api/v1/planning/trees";
const treePath = (tree: string) => `${TREES}/${encodeURIComponent(tree)}`;

export interface TreeSpecBody {
  root_type_id: number;
  units: number;
  /** `manual` or `character:<id>`. */
  source: string;
  location_id: string;
  build_all?: boolean;
  build?: number[];
}

export const previewTree = (spec: TreeSpecBody, csrf: string) => treeChange("POST", `${TREES}/preview`, csrf, spec);
export const createTree = (spec: TreeSpecBody, csrf: string) => treeChange("POST", TREES, csrf, spec);
export const flipNode = (tree: string, node: number, version: number, mode: "build" | "buy", csrf: string) =>
  treeChange("PUT", `${treePath(tree)}/nodes/${node}/mode`, csrf, { version, mode });
export const setPick = (tree: string, node: number, version: number, source: string, location: string, csrf: string) =>
  treeChange("PUT", `${treePath(tree)}/nodes/${node}/pick`, csrf, { version, source, location_id: location });
export const clearPick = (tree: string, node: number, version: number, csrf: string) =>
  treeChange("DELETE", `${treePath(tree)}/nodes/${node}/pick?version=${version}`, csrf);
export const acceptBuy = (tree: string, node: number, body: { trip: string; trip_version: number; hold?: string }, csrf: string) =>
  treeChange("POST", `${treePath(tree)}/nodes/${node}/accept`, csrf, body);
export const cancelTree = (tree: string, version: number, csrf: string) =>
  treeChange("POST", `${treePath(tree)}/cancel`, csrf, { version });

export async function savePlannerSettings(
  s: { hubs: string[]; valuation_hub: string; hauling_rate: string | null; facility_profile: string | null },
  csrf: string,
): Promise<SettingsChange> {
  const r = await plannerChange("PUT", "/api/v1/planning/settings", csrf, s, isPlannerSettings);
  return r.kind === "ok" ? { kind: "ok", settings: r.value } : r;
}

// ---- L04: the profit finder (ADR 0047) ----
// ISK is integer hundredths as text. A figure that is unknown has no amount, never 0; a validator that
// sees an amount on an unknown figure, or none on a complete one, refuses the whole answer.

export type ProfitReason =
  | "no_price"
  | "price_stale"
  | "ladder_too_short"
  | "no_hub"
  | "too_large"
  | "no_facility_profile"
  | "no_cost_index"
  | "no_recipe"
  | "no_blueprint"
  | "no_blueprint_runs"
  | "no_job_time"
  | "no_fee_rate"
  | "no_bids"
  | "batch_not_absorbed"
  | "over_limit"
  | "no_volume"
  | "no_investment"
  | "stale_skills"
  | "below_min_margin"
  | "over_exposure_cap";
const PROFIT_REASONS: readonly string[] = [
  "no_price", "price_stale", "ladder_too_short", "no_hub", "too_large", "no_facility_profile", "no_cost_index", "no_recipe", "no_blueprint",
  "no_blueprint_runs", "no_job_time", "no_fee_rate", "no_bids", "batch_not_absorbed", "over_limit", "no_volume", "no_investment", "stale_skills",
  "below_min_margin", "over_exposure_cap",
];
const isProfitReason = (v: unknown): v is ProfitReason => isStr(v) && PROFIT_REASONS.includes(v);

export type ProfitObjective = "profit_per_hour" | "margin" | "profit_per_m3" | "batch_profit";
export type ProfitBasis = "instant" | "listed";
export const PROFIT_OBJECTIVES: readonly ProfitObjective[] = ["profit_per_hour", "margin", "profit_per_m3", "batch_profit"];
export const PROFIT_BASES: readonly ProfitBasis[] = ["instant", "listed"];
export type ProfitGroup = "ranked" | "cannot_tell" | "stale" | "partial" | "waiting" | "loses" | "filtered" | "not_evaluated";
const PROFIT_GROUPS: readonly string[] = ["ranked", "cannot_tell", "stale", "partial", "waiting", "loses", "filtered", "not_evaluated"];

export interface ProfitFigure {
  state: "unknown" | "partial" | "complete";
  total: string | null;
  priced: string | null;
  unpriced: string;
  fresh: boolean;
  reasons: ProfitReason[];
}
export interface ProfitSigned {
  state: "unknown" | "partial" | "complete";
  amount: string | null;
  priced: string | null;
  fresh: boolean;
  reasons: ProfitReason[];
}
export interface ProfitMetric {
  value: string | null;
  reason: ProfitReason | null;
}
export interface ProfitSale {
  basis: ProfitBasis;
  gross: ProfitFigure;
  fees: ProfitFigure;
  hauling: ProfitFigure;
  hauling_counted: boolean;
  net: ProfitSigned;
  before_fees: ProfitSigned;
}
export interface ProfitRow {
  product_id: number;
  group: ProfitGroup;
  reasons: ProfitReason[];
  quality: "complete" | "stale" | "partial" | "unknown";
  outlier: boolean;
  formula: "not_yet_checked" | "checked";
  label: string;
  watched: boolean;
  owned: boolean;
  can_build: boolean;
  blueprint_id: number | null;
  character_id: string | null;
  /** The character whose skills priced a row the pilot does not own; null for an owned row or when none could be named. */
  borrowed_from_character_id: string | null;
  blueprint_stale: boolean;
  me: number;
  te: number;
  runs: string;
  units: string;
  absorbed: string;
  hub_id: string | null;
  materials: ProfitFigure;
  install: ProfitFigure;
  invested: ProfitFigure;
  parts_with_recipe: number;
  seconds: string | null;
  sale: ProfitSale;
  other_sale: ProfitSale;
  profit: ProfitSigned;
  other_profit: ProfitSigned;
  before_fees: ProfitSigned;
  figures: { profit_per_hour: ProfitMetric; margin_bp: ProfitMetric; profit_per_m3: ProfitMetric };
  observed_at_unix_ms: string | null;
  rank_value: string | null;
  limit: "products" | "markets" | null;
}
export interface ProfitLine {
  type_id: number;
  need: string;
  from_stock: string;
  stock: ProfitFigure;
  buy: ProfitFigure;
  cost: ProfitFigure;
  has_recipe: boolean;
}
export interface ProfitHubSale {
  hub_id: string;
  instant: ProfitSale;
  listed: ProfitSale;
  instant_profit: ProfitSigned;
  listed_profit: ProfitSigned;
}
export interface ProfitRealized {
  units: string;
  gross: string;
  profit: string;
  margin_bp: string | null;
  sold_at_unix_ms: string;
}
export interface ProfitLastSeen {
  invested: string | null;
  gross: string | null;
  fees: string | null;
  profit: string | null;
  profit_per_hour: string | null;
  observed_at_unix_ms: string;
  seen_at_unix_ms: string;
}
export interface ProfitRowDetail extends ProfitRow {
  lines: ProfitLine[];
  hubs: ProfitHubSale[];
  realized: ProfitRealized | null;
  last_seen: ProfitLastSeen | null;
}
export interface ProfitList {
  configured: boolean;
  formula: "not_yet_checked" | "checked";
  label: string;
  objective: ProfitObjective;
  basis: ProfitBasis;
  markets: number;
  markets_limit: number;
  products_limit: number;
  ranked: ProfitRow[];
  unranked: ProfitRow[];
  dismissed: ProfitRow[];
}
export interface ProfitWatchItem {
  product_id: number;
  assumed_me: number;
  assumed_te: number;
  added_at_unix_ms: string;
}
export interface ProfitLists {
  watchlist: ProfitWatchItem[];
  hidden: number[];
}
export interface ProfitSettings extends ProfitLists {
  objective: ProfitObjective;
  basis: ProfitBasis;
  batch_runs: number;
  hubs: string[];
  valuation_hub: string | null;
  build: { source: string; location_id: string } | null;
  facility_profile: string | null;
  min_margin_bp: number | null;
  exposure_cap: string | null;
  /** The character whose skills price items the pilot does not own; null means the default. */
  fee_character_id: string | null;
  version: number;
  facility_profiles: string[];
}

const isUnsigned = (v: unknown): v is string => isStr(v) && /^[0-9]+$/.test(v);
const isSigned = (v: unknown): v is string => isStr(v) && /^-?[0-9]+$/.test(v);
const isUnsignedOrNull = (v: unknown): v is string | null => v === null || isUnsigned(v);
const isSignedOrNull = (v: unknown): v is string | null => v === null || isSigned(v);
const isPlaceText = (v: unknown): v is string => isStr(v) && /^[1-9][0-9]{0,18}$/.test(v);
const isPositiveInt = (v: unknown): v is number => isNum(v) && Number.isInteger(v) && v >= 1;
const isState = (v: unknown): v is "unknown" | "partial" | "complete" => v === "unknown" || v === "partial" || v === "complete";

function isProfitFigure(v: unknown): v is ProfitFigure {
  if (!isRecord(v) || !isState(v.state) || !isUnsignedOrNull(v.total) || !isUnsignedOrNull(v.priced)) return false;
  if (!isUnsigned(v.unpriced) || typeof v.fresh !== "boolean" || !isArr(v.reasons, isProfitReason)) return false;
  if (v.state === "complete") return v.total !== null;
  if (v.state === "partial") return v.total === null && v.priced !== null;
  return v.total === null && v.priced === null;
}
function isProfitSigned(v: unknown): v is ProfitSigned {
  if (!isRecord(v) || !isState(v.state) || !isSignedOrNull(v.amount) || !isSignedOrNull(v.priced)) return false;
  if (typeof v.fresh !== "boolean" || !isArr(v.reasons, isProfitReason)) return false;
  if (v.state === "complete") return v.amount !== null;
  if (v.state === "partial") return v.amount === null && v.priced !== null;
  return v.amount === null && v.priced === null;
}
const isProfitMetric = (v: unknown): v is ProfitMetric =>
  isRecord(v) && isSignedOrNull(v.value) && (v.reason === null || isProfitReason(v.reason)) && (v.value === null || v.reason === null);
const isProfitSale = (v: unknown): v is ProfitSale =>
  isRecord(v) &&
  (v.basis === "instant" || v.basis === "listed") &&
  isProfitFigure(v.gross) &&
  isProfitFigure(v.fees) &&
  isProfitFigure(v.hauling) &&
  typeof v.hauling_counted === "boolean" &&
  isProfitSigned(v.net) &&
  isProfitSigned(v.before_fees);

function isProfitRow(v: unknown): v is ProfitRow {
  if (!isRecord(v)) return false;
  const f = v.figures;
  return (
    isPositiveInt(v.product_id) &&
    isStr(v.group) &&
    PROFIT_GROUPS.includes(v.group) &&
    isArr(v.reasons, isProfitReason) &&
    (v.quality === "complete" || v.quality === "stale" || v.quality === "partial" || v.quality === "unknown") &&
    typeof v.outlier === "boolean" &&
    (v.formula === "not_yet_checked" || v.formula === "checked") &&
    isStr(v.label) &&
    typeof v.watched === "boolean" &&
    typeof v.owned === "boolean" &&
    typeof v.can_build === "boolean" &&
    (v.blueprint_id === null || isPositiveInt(v.blueprint_id)) &&
    (v.character_id === null || isPlaceText(v.character_id)) &&
    (v.borrowed_from_character_id === null || isPlaceText(v.borrowed_from_character_id)) &&
    typeof v.blueprint_stale === "boolean" &&
    isNum(v.me) &&
    isNum(v.te) &&
    isUnsigned(v.runs) &&
    isUnsigned(v.units) &&
    isUnsigned(v.absorbed) &&
    (v.hub_id === null || isPlaceText(v.hub_id)) &&
    isProfitFigure(v.materials) &&
    isProfitFigure(v.install) &&
    isProfitFigure(v.invested) &&
    isNum(v.parts_with_recipe) &&
    isUnsignedOrNull(v.seconds) &&
    isProfitSale(v.sale) &&
    isProfitSale(v.other_sale) &&
    isProfitSigned(v.profit) &&
    isProfitSigned(v.other_profit) &&
    isProfitSigned(v.before_fees) &&
    isRecord(f) &&
    isProfitMetric(f.profit_per_hour) &&
    isProfitMetric(f.margin_bp) &&
    isProfitMetric(f.profit_per_m3) &&
    isUnsignedOrNull(v.observed_at_unix_ms) &&
    isSignedOrNull(v.rank_value) &&
    (v.limit === null || v.limit === "products" || v.limit === "markets") &&
    // A watchlist row is never offered a build: the blueprint is not the pilot's (D1).
    (v.owned || !v.can_build)
  );
}

function isProfitRowDetail(v: unknown): v is ProfitRowDetail {
  if (!isProfitRow(v)) return false;
  const d = v as unknown as Record<string, unknown>;
  const realized = d.realized;
  const seen = d.last_seen;
  return (
    isArr(d.lines, (l): l is ProfitLine =>
      isRecord(l) &&
      isPositiveInt(l.type_id) &&
      isUnsigned(l.need) &&
      isUnsigned(l.from_stock) &&
      isProfitFigure(l.stock) &&
      isProfitFigure(l.buy) &&
      isProfitFigure(l.cost) &&
      typeof l.has_recipe === "boolean",
    ) &&
    isArr(d.hubs, (h): h is ProfitHubSale =>
      isRecord(h) && isPlaceText(h.hub_id) && isProfitSale(h.instant) && isProfitSale(h.listed) && isProfitSigned(h.instant_profit) && isProfitSigned(h.listed_profit),
    ) &&
    (realized === null ||
      (isRecord(realized) && isUnsigned(realized.units) && isUnsigned(realized.gross) && isSigned(realized.profit) && isSignedOrNull(realized.margin_bp) && isUnsigned(realized.sold_at_unix_ms))) &&
    (seen === null ||
      (isRecord(seen) &&
        isSignedOrNull(seen.invested) &&
        isSignedOrNull(seen.gross) &&
        isSignedOrNull(seen.fees) &&
        isSignedOrNull(seen.profit) &&
        isSignedOrNull(seen.profit_per_hour) &&
        isUnsigned(seen.observed_at_unix_ms) &&
        isUnsigned(seen.seen_at_unix_ms)))
  );
}

const isObjective = (v: unknown): v is ProfitObjective => isStr(v) && (PROFIT_OBJECTIVES as readonly string[]).includes(v);
const isBasis = (v: unknown): v is ProfitBasis => v === "instant" || v === "listed";

function isProfitList(v: unknown): v is ProfitList {
  return (
    isRecord(v) &&
    typeof v.configured === "boolean" &&
    (v.formula === "not_yet_checked" || v.formula === "checked") &&
    isStr(v.label) &&
    isObjective(v.objective) &&
    isBasis(v.basis) &&
    isNum(v.markets) &&
    isNum(v.markets_limit) &&
    isNum(v.products_limit) &&
    isArr(v.ranked, isProfitRow) &&
    isArr(v.unranked, isProfitRow) &&
    isArr(v.dismissed, isProfitRow)
  );
}

const isWatchItem = (v: unknown): v is ProfitWatchItem =>
  isRecord(v) && isPositiveInt(v.product_id) && isNum(v.assumed_me) && isNum(v.assumed_te) && isUnsigned(v.added_at_unix_ms);
const isProfitLists = (v: unknown): v is ProfitLists => isRecord(v) && isArr(v.watchlist, isWatchItem) && isArr(v.hidden, isPositiveInt);

function isProfitSettings(v: unknown): v is ProfitSettings {
  if (!isProfitLists(v)) return false;
  const s = v as unknown as Record<string, unknown>;
  const b = s.build;
  return (
    isObjective(s.objective) &&
    isBasis(s.basis) &&
    isNum(s.batch_runs) &&
    isArr(s.hubs, isPlaceText) &&
    (s.valuation_hub === null || isPlaceText(s.valuation_hub)) &&
    (b === null || (isRecord(b) && isStr(b.source) && isPlaceText(b.location_id))) &&
    isStrOrNull(s.facility_profile) &&
    (s.min_margin_bp === null || isNum(s.min_margin_bp)) &&
    (s.exposure_cap === null || isUnsigned(s.exposure_cap)) &&
    (s.fee_character_id === null || isPlaceText(s.fee_character_id)) &&
    isNum(s.version) &&
    isArr(s.facility_profiles, isStr)
  );
}

export type ProfitListResult =
  | { kind: "ok"; list: ProfitList }
  | { kind: "off" }
  | { kind: "signed-out" }
  | { kind: "unavailable" };

/** The list, with this view's objective and price basis when the pilot switched them without saving. */
export async function fetchProfitList(view: { objective?: ProfitObjective; basis?: ProfitBasis } = {}): Promise<ProfitListResult> {
  const q: string[] = [];
  if (view.objective) q.push(`objective=${view.objective}`);
  if (view.basis) q.push(`basis=${view.basis}`);
  const r = await getJson(`/api/v1/planning/profit${q.length > 0 ? `?${q.join("&")}` : ""}`, isProfitList);
  return r.kind === "ok" ? { kind: "ok", list: r.value } : r;
}

export type ProfitSettingsResult =
  | { kind: "ok"; settings: ProfitSettings }
  | { kind: "off" }
  | { kind: "signed-out" }
  | { kind: "unavailable" };

export async function fetchProfitSettings(): Promise<ProfitSettingsResult> {
  const r = await getJson("/api/v1/planning/profit/settings", isProfitSettings);
  return r.kind === "ok" ? { kind: "ok", settings: r.value } : r;
}

export type ProfitRowResult =
  | { kind: "ok"; row: ProfitRowDetail }
  | { kind: "not-found" }
  | { kind: "signed-out" }
  | { kind: "unavailable" };

/** One row in full. A 404 means the product is no longer evaluated (for example its blueprint was hidden). */
export async function fetchProfitRow(product: number): Promise<ProfitRowResult> {
  const r = await getJson(`/api/v1/planning/profit/${product}`, isProfitRowDetail);
  if (r.kind === "ok") return { kind: "ok", row: r.value };
  return r.kind === "off" ? { kind: "not-found" } : r;
}

export type ProfitChange<T> =
  | { kind: "ok"; value: T }
  | { kind: "expired" }
  | { kind: "not-found" }
  | { kind: "conflict" }
  | { kind: "limit" }
  | { kind: "invalid"; message: string }
  | { kind: "failed" };

async function profitChange<T>(
  method: "POST" | "PUT" | "DELETE",
  path: string,
  csrf: string,
  body: unknown,
  validate: (b: unknown) => b is T,
): Promise<ProfitChange<T>> {
  try {
    const headers: Record<string, string> = { "X-CSRF-Token": csrf, Accept: "application/json" };
    if (body !== undefined) headers["Content-Type"] = "application/json";
    const response = await fetch(path, {
      method,
      credentials: "same-origin",
      headers,
      body: body === undefined ? undefined : JSON.stringify(body),
    });
    if (response.status === 401) return { kind: "expired" };
    if (response.status === 404) return { kind: "not-found" };
    const parsed: unknown = await response.json().catch(() => null);
    if (response.status === 200) return validate(parsed) ? { kind: "ok", value: parsed } : { kind: "failed" };
    if (response.status === 409 && isRecord(parsed)) {
      if (parsed.error === "profit_limit") return { kind: "limit" };
      if (parsed.error === "conflict") return { kind: "conflict" };
    }
    if (response.status === 400 && isRecord(parsed) && parsed.error === "invalid_watch" && isStr(parsed.message)) return { kind: "invalid", message: parsed.message };
    if (response.status === 400 && isRecord(parsed) && parsed.error === "rejected" && isStr(parsed.message)) return { kind: "invalid", message: parsed.message };
    return { kind: "failed" };
  } catch {
    return { kind: "failed" };
  }
}

const PROFIT = "/api/v1/planning/profit";
const isEmptyObject = (v: unknown): v is Record<string, never> => isRecord(v);

export interface ProfitSettingsBody {
  objective: ProfitObjective;
  basis: ProfitBasis;
  batch_runs: number;
  hubs: string[];
  valuation_hub: string | null;
  build: { source: string; location_id: string } | null;
  facility_profile: string | null;
  min_margin_bp: number | null;
  /** Hundredths of ISK as text. */
  exposure_cap: string | null;
  fee_character_id: string | null;
  /** The version the page saw; a stale one is a conflict. */
  version: number;
}

export const saveProfitSettings = (body: ProfitSettingsBody, csrf: string) => profitChange("PUT", `${PROFIT}/settings`, csrf, body, isProfitSettings);
export const watchItem = (product: number, assumedMe: number, assumedTe: number, csrf: string) =>
  profitChange("POST", `${PROFIT}/watch`, csrf, { product_id: product, assumed_me: assumedMe, assumed_te: assumedTe }, isProfitLists);
export const unwatchItem = (product: number, csrf: string) => profitChange("DELETE", `${PROFIT}/watch/${product}`, csrf, undefined, isProfitLists);
export const hideBlueprint = (blueprint: number, csrf: string) => profitChange("POST", `${PROFIT}/hidden`, csrf, { blueprint_id: blueprint }, isProfitLists);
export const unhideBlueprint = (blueprint: number, csrf: string) => profitChange("DELETE", `${PROFIT}/hidden/${blueprint}`, csrf, undefined, isProfitLists);
export const dismissRow = (product: number, csrf: string) => profitChange("POST", `${PROFIT}/dismissed`, csrf, { product_id: product }, isEmptyObject);
export const restoreRow = (product: number, csrf: string) => profitChange("DELETE", `${PROFIT}/dismissed/${product}`, csrf, undefined, isEmptyObject);
/** Records what the pilot saw for a row. The server keeps at most one a product an hour. */
export const markSeen = (product: number, csrf: string) =>
  profitChange("POST", `${PROFIT}/${product}/seen`, csrf, undefined, (b): b is { recorded: boolean } => isRecord(b) && typeof b.recorded === "boolean");
