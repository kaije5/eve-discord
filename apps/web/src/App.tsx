import { useCallback, useEffect, useRef, useState } from "react";
import { Button, ButtonLink, DataTable, Notice, Shell, StatusChip, StatusItem, StatusList } from "./components";
import { GrantsPanel } from "./Grants";
import { ObligationsPanel } from "./Obligations";
import { StockPanel } from "./Stock";
import { TripsPanel } from "./Trips";
import { fetchDashboard, fetchMe, logout, signInUrl, type Dashboard, type DiscordDetails, type Me } from "./api";

type View =
  | { kind: "loading" }
  | {
      kind: "signed-in";
      me: Me;
      /** The Discord details load after the workspace and may fail without hiding it. */
      details: Dashboard | "loading" | "unavailable";
      problem?: "sign-out-failed";
    }
  | { kind: "signed-out"; notice?: "signed-out" | "expired" }
  | { kind: "unavailable" };

const isHome = (path: string) => path === "/app" || path === "/app/";

export function App({ path }: { path: string }) {
  const [view, setView] = useState<View>({ kind: "loading" });
  const heading = useRef<HTMLHeadingElement>(null);
  const home = isHome(path);
  // Counts loads and sign-outs; an answer that belongs to an older number is ignored.
  const generation = useRef(0);

  const load = useCallback(async () => {
    setView({ kind: "loading" });
    const mine = ++generation.current;
    const result = await fetchMe();
    if (mine !== generation.current) return;
    if (result.kind !== "signed-in") {
      setView(result);
      return;
    }
    const { me } = result;
    setView({ kind: "signed-in", me, details: "loading" });
    const dashboard = await fetchDashboard();
    // A newer load, or a sign-out that finished meanwhile, makes this answer stale.
    if (mine !== generation.current) return;
    if (dashboard.kind === "signed-out") {
      setView({ kind: "signed-out", notice: "expired" });
      return;
    }
    const details = dashboard.kind === "ok" ? dashboard.dashboard : "unavailable";
    setView((current) => (current.kind === "signed-in" ? { ...current, details } : current));
  }, []);

  useEffect(() => {
    if (home) void load();
  }, [home, load]);

  // Move focus to the page heading when the view changes, so keyboard and screen-reader users land
  // on the new content instead of on a control that has just disappeared.
  useEffect(() => {
    if (view.kind !== "loading") heading.current?.focus();
  }, [view.kind]);

  const signOut = async (me: Me, details: Dashboard | "loading" | "unavailable") => {
    const outcome = await logout(me.csrf_token);
    if (outcome !== "failed") generation.current += 1;
    if (outcome === "done") setView({ kind: "signed-out", notice: "signed-out" });
    else if (outcome === "expired") setView({ kind: "signed-out", notice: "expired" });
    else setView({ kind: "signed-in", me, details, problem: "sign-out-failed" });
  };

  // A session that ended while a request ran: back to sign-in, and answers still in flight stop
  // counting.
  const expired = useCallback(() => {
    generation.current += 1;
    setView({ kind: "signed-out", notice: "expired" });
  }, []);

  return (
    <Shell withNav={home && view.kind === "signed-in"}>
      {!home ? (
        <section className="page page--centered">
          <h1 ref={heading} tabIndex={-1}>
            Page not found
          </h1>
          <p>There is nothing at this address.</p>
          <p>
            <ButtonLink href="/app/">Back to start</ButtonLink>
          </p>
        </section>
      ) : (
        <HomeView view={view} path={path} heading={heading} onRetry={load} onSignOut={signOut} onExpired={expired} />
      )}
    </Shell>
  );
}

function HomeView(props: {
  view: View;
  path: string;
  heading: React.RefObject<HTMLHeadingElement | null>;
  onRetry: () => void;
  onSignOut: (me: Me, details: Dashboard | "loading" | "unavailable") => void;
  onExpired: () => void;
}) {
  const { view, path, heading } = props;
  switch (view.kind) {
    case "loading":
      return (
        <div className="page page--centered">
          <p role="status" className="muted">
            Checking your session…
          </p>
        </div>
      );
    case "unavailable":
      return (
        <section className="page page--centered">
          <h1 ref={heading} tabIndex={-1}>
            Sign-in is unavailable
          </h1>
          <Notice role="alert" tone="problem">
            EVE Companion is temporarily unavailable. Nothing was changed.
          </Notice>
          <p>
            <Button onClick={props.onRetry}>Try again</Button>
          </p>
        </section>
      );
    case "signed-out":
      return (
        <section className="page page--centered">
          <h1 ref={heading} tabIndex={-1} className="headline-welcome">
            Welcome to EVE Companion
          </h1>
          {view.notice === "signed-out" && (
            <Notice role="status" tone="good">
              You are signed out.
            </Notice>
          )}
          {view.notice === "expired" && (
            <Notice role="alert" tone="caution">
              Your session ended. Sign in again to continue.
            </Notice>
          )}
          <p>Sign in with your EVE Online character to open your private workspace.</p>
          <p>
            <ButtonLink variant="primary" href={signInUrl(path)}>
              Sign in with EVE Online
            </ButtonLink>
          </p>
        </section>
      );
    case "signed-in":
      return (
        <Workspace
          me={view.me}
          details={view.details}
          problem={view.problem}
          heading={heading}
          onSignOut={props.onSignOut}
          onExpired={props.onExpired}
        />
      );
  }
}

function Workspace(props: {
  me: Me;
  details: Dashboard | "loading" | "unavailable";
  problem?: "sign-out-failed";
  heading: React.RefObject<HTMLHeadingElement | null>;
  onSignOut: (me: Me, details: Dashboard | "loading" | "unavailable") => void;
  onExpired: () => void;
}) {
  const { me } = props;
  const created = new Date(Number(me.workspace.created_at_unix_ms));
  const createdText = Number.isNaN(created.getTime()) ? null : created.toISOString().slice(0, 10);
  return (
    <section className="page">
      <h1 ref={props.heading} tabIndex={-1}>
        Your workspace
      </h1>
      {createdText && <p className="muted">Created {createdText}</p>}
      {props.problem && (
        <Notice role="alert" tone="problem">
          Could not sign out. Check your connection and try again.
        </Notice>
      )}
      <h2>Characters</h2>
      <DataTable
        caption="Characters"
        rows={me.characters}
        rowKey={(c) => c.id}
        columns={[
          { header: "Character", cell: (c) => c.name },
          { header: "Role", cell: (c) => (c.primary ? <StatusChip>Primary</StatusChip> : null) },
        ]}
      />
      <h2>Discord</h2>
      <p>{me.discord_connected ? "Discord is connected." : "Discord is not connected."}</p>
      {!me.discord_connected && (
        <p className="muted">
          Run /eve-login in Discord with one of these characters to connect it. Discord is optional:
          it adds commands and private notifications.
        </p>
      )}
      <DiscordPanel connected={me.discord_connected} details={props.details} />
      <GrantsPanel me={me} onExpired={props.onExpired} />
      <StockPanel me={me} onExpired={props.onExpired} />
      <ObligationsPanel me={me} onExpired={props.onExpired} />
      <TripsPanel me={me} onExpired={props.onExpired} />
      <div className="actions">
        <Button onClick={() => props.onSignOut(me, props.details)}>Sign out</Button>
      </div>
    </section>
  );
}

const REASONS = {
  blocked: "you blocked the app or closed direct messages",
  app_uninstalled: "the app is no longer installed for you",
  other: "Discord reported a delivery error",
} as const;

function DiscordPanel(props: { connected: boolean; details: Dashboard | "loading" | "unavailable" }) {
  if (!props.connected) return null;
  if (props.details === "loading") {
    return (
      <p className="muted" role="status">
        Loading Discord details…
      </p>
    );
  }
  if (props.details === "unavailable") {
    return (
      <Notice role="alert" tone="caution">
        Discord details are unavailable right now. Reload the page to try again.
      </Notice>
    );
  }
  const discord = props.details.discord;
  if (!discord) return null;
  return <DiscordDetailsList discord={discord} />;
}

function DiscordDetailsList({ discord }: { discord: DiscordDetails }) {
  const consent =
    discord.consent_at_unix_ms === null
      ? null
      : new Date(Number(discord.consent_at_unix_ms)).toISOString().slice(0, 10);
  return (
    <StatusList>
      <StatusItem tone={consent ? "good" : "caution"}>
        {consent
          ? `Notifications are on since ${consent}.`
          : "Notifications are off. Run /eve-test-notification in Discord to turn them on."}
      </StatusItem>
      <StatusItem
        tone={
          discord.delivery === "ok" ? "good" : discord.delivery === "needs_attention" ? "problem" : "neutral"
        }
      >
        {discord.delivery === "ok" && "Direct messages work."}
        {discord.delivery === "unknown" && "Direct messages have not been tested yet."}
        {discord.delivery === "needs_attention" &&
          `Direct messages need attention: ${REASONS[discord.delivery_reason ?? "other"]}.`}
      </StatusItem>
      <StatusItem>
        Active alerts:{" "}
        <span className="figure">{discord.active_alerts === null ? "unavailable" : discord.active_alerts}</span>
      </StatusItem>
    </StatusList>
  );
}
