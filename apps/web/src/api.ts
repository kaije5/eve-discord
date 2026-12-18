// Client for the same-origin /api/v1 routes (docs/integrations/web-api.md). The session cookie is
// HttpOnly, so this code never sees the session token; it only holds the anti-forgery token.

export interface Me {
  workspace: { id: string; created_at_unix_ms: string };
  characters: { id: string; name: string; primary: boolean }[];
  discord_connected: boolean;
  csrf_token: string;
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
    typeof v.csrf_token === "string"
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
