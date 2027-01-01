import { QueryClient, QueryClientProvider, useQuery, useQueryClient } from "@tanstack/react-query";
import {
  Outlet,
  RouterProvider,
  createBrowserHistory,
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
  useRouter,
  useRouterState,
} from "@tanstack/react-router";
import { createContext, useCallback, useContext, useEffect, useMemo, useRef, useState, type Ref } from "react";
import { Button, ButtonLink, DataTable, InfoTip, Notice, Shell, StatusChip, StatusItem, StatusList } from "./components";
import { FinancePanel } from "./Finance";
import { GrantsPanel } from "./Grants";
import { ColoniesPage as ColoniesView } from "./Colonies";
import { IndustryPage as IndustryView } from "./Industry";
import { PlanningPage as PlanningView } from "./Planning";
import { BuildPlannerPage as BuildPlannerView, parseBuildPrefill } from "./BuildPlanner";
import { ProfitPage as ProfitView } from "./Profit";
import { PlannerSettingsSection } from "./PlannerSettings";
import { TodayPage as TodayView } from "./Today";
import { ObligationsPanel } from "./Obligations";
import { StockPanel } from "./Stock";
import { TripsPanel } from "./Trips";
import {
  fetchDashboard,
  fetchMe,
  logout,
  signInUrl,
  type Dashboard,
  type DashboardResult,
  type DiscordDetails,
  type Me,
  type MeResult,
} from "./api";
import { createAppQueryClient } from "./queryClient";

interface WorkspaceContextValue {
  me: Me;
  details: Dashboard | "loading" | "unavailable";
  problem?: "sign-out-failed";
  activeCharacterId: string | null;
  setActiveCharacterId: (id: string) => void;
  headingRef: Ref<HTMLHeadingElement>;
  onSignOut: () => void;
  onExpired: () => void;
}

const WorkspaceContext = createContext<WorkspaceContextValue | null>(null);

function useWorkspace(): WorkspaceContextValue {
  const ctx = useContext(WorkspaceContext);
  if (!ctx) throw new Error("WorkspaceContext is not mounted");
  return ctx;
}

const KNOWN_ROUTES = new Set(["/", "/industry", "/colonies", "/planning", "/planning/build", "/planning/profit", "/settings", "/logistics/stock", "/logistics/obligations", "/logistics/trips", "/finance"]);

function normalizeAppPath(pathname: string): string {
  const stripped = pathname.startsWith("/app") ? pathname.slice(4) || "/" : pathname || "/";
  return stripped.length > 1 ? stripped.replace(/\/+$/, "") : stripped;
}

function RootLayout() {
  const router = useRouter();
  const queryClient = useQueryClient();
  const pathname = useRouterState({ select: (s) => s.location.pathname });
  const relativePath = normalizeAppPath(pathname);
  const isKnownRoute = KNOWN_ROUTES.has(relativePath);
  const lastFocusedHeading = useRef<HTMLHeadingElement | null>(null);
  // Focus each page's heading as soon as it mounts, including after async route transitions.
  const headingRef = useCallback((node: HTMLHeadingElement | null) => {
    if (node && node !== lastFocusedHeading.current) {
      lastFocusedHeading.current = node;
      node.focus();
    } else if (!node) {
      lastFocusedHeading.current = null;
    }
  }, []);

  const [signedOutNotice, setSignedOutNotice] = useState<"signed-out" | "expired" | null>(null);
  const [signOutProblem, setSignOutProblem] = useState(false);
  const [selectedCharacterId, setSelectedCharacterId] = useState<string | null>(null);

  const meQuery = useQuery<MeResult>({
    queryKey: ["me"],
    queryFn: fetchMe,
    enabled: isKnownRoute && signedOutNotice === null,
  });

  const me = signedOutNotice === null && meQuery.data?.kind === "signed-in" ? meQuery.data.me : null;

  const dashboardQuery = useQuery<DashboardResult>({
    queryKey: ["dashboard", me?.workspace.id],
    queryFn: fetchDashboard,
    enabled: isKnownRoute && me !== null,
  });

  const onExpired = useCallback(() => {
    setSignOutProblem(false);
    setSignedOutNotice("expired");
    void queryClient.cancelQueries();
    queryClient.clear();
  }, [queryClient]);

  useEffect(() => {
    if (dashboardQuery.data?.kind === "signed-out") {
      onExpired();
    }
  }, [dashboardQuery.data, onExpired]);

  const activeCharacterId = useMemo(() => {
    if (!me || me.characters.length === 0) return null;
    if (selectedCharacterId && me.characters.some((c) => c.id === selectedCharacterId)) {
      return selectedCharacterId;
    }
    return me.characters.find((c) => c.primary)?.id ?? me.characters[0]?.id ?? null;
  }, [me, selectedCharacterId]);

  const activeCharacterName = useMemo(
    () => me?.characters.find((c) => c.id === activeCharacterId)?.name ?? null,
    [me, activeCharacterId],
  );

  const viewKind = !isKnownRoute
    ? "not-found"
    : signedOutNotice !== null
      ? "signed-out"
      : meQuery.isPending
        ? "loading"
        : meQuery.data?.kind ?? "unavailable";

  const onSignOut = useCallback(async () => {
    if (!me) return;
    setSignOutProblem(false);
    const outcome = await logout(me.csrf_token);
    if (outcome === "done") {
      setSignedOutNotice("signed-out");
      void queryClient.cancelQueries();
      queryClient.clear();
    } else if (outcome === "expired") {
      onExpired();
    } else {
      setSignOutProblem(true);
    }
  }, [me, onExpired, queryClient]);

  const onRetry = useCallback(() => {
    setSignedOutNotice(null);
    void queryClient.invalidateQueries({ queryKey: ["me"] });
  }, [queryClient]);

  const onNavigate = useCallback(
    (to: string) => {
      void router.navigate({ to });
    },
    [router],
  );

  const details: Dashboard | "loading" | "unavailable" =
    dashboardQuery.isPending
      ? "loading"
      : dashboardQuery.data?.kind === "ok"
        ? dashboardQuery.data.dashboard
        : "unavailable";

  const workspaceValue = useMemo<WorkspaceContextValue | null>(
    () =>
      me
        ? {
            me,
            details,
            problem: signOutProblem ? "sign-out-failed" : undefined,
            activeCharacterId,
            setActiveCharacterId: setSelectedCharacterId,
            headingRef,
            onSignOut: () => void onSignOut(),
            onExpired,
          }
        : null,
    [me, details, signOutProblem, activeCharacterId, onSignOut, onExpired],
  );

  const fullPath = relativePath === "/" ? "/app/" : `/app${relativePath}`;

  return (
    <Shell
      withNav={isKnownRoute && me !== null}
      currentPath={relativePath}
      activeCharacterName={activeCharacterName}
      onNavigate={onNavigate}
    >
      {!isKnownRoute ? (
        <section className="page page--centered">
          <h1 ref={headingRef} tabIndex={-1}>
            Page not found
          </h1>
          <p>There is nothing at this address.</p>
          <p>
            <ButtonLink href="/app/">Back to start</ButtonLink>
          </p>
        </section>
      ) : viewKind === "loading" ? (
        <div className="page page--centered">
          <p role="status" className="muted">
            Checking your session…
          </p>
        </div>
      ) : viewKind === "unavailable" ? (
        <section className="page page--centered">
          <h1 ref={headingRef} tabIndex={-1}>
            Sign-in is unavailable
          </h1>
          <Notice role="alert" tone="problem">
            EVE Companion is temporarily unavailable. Nothing was changed.
          </Notice>
          <p>
            <Button onClick={onRetry}>Try again</Button>
          </p>
        </section>
      ) : viewKind === "signed-out" ? (
        <section className="page page--centered">
          <h1 ref={headingRef} tabIndex={-1} className="headline-welcome">
            Welcome to EVE Companion
          </h1>
          {signedOutNotice === "signed-out" && (
            <Notice role="status" tone="good">
              You are signed out.
            </Notice>
          )}
          {signedOutNotice === "expired" && (
            <Notice role="alert" tone="caution">
              Your session ended. Sign in again to continue.
            </Notice>
          )}
          <p>Sign in with your EVE Online character to open your private workspace.</p>
          <p>
            <ButtonLink variant="primary" href={signInUrl(fullPath)}>
              Sign in with EVE Online
            </ButtonLink>
          </p>
        </section>
      ) : workspaceValue ? (
        <WorkspaceContext.Provider value={workspaceValue}>
          <Outlet />
        </WorkspaceContext.Provider>
      ) : null}
    </Shell>
  );
}

function SettingsPage() {
  const { me, details, problem, activeCharacterId, setActiveCharacterId, headingRef, onSignOut, onExpired } =
    useWorkspace();
  const created = new Date(Number(me.workspace.created_at_unix_ms));
  const createdText = Number.isNaN(created.getTime()) ? null : created.toISOString().slice(0, 10);

  return (
    <section className="page">
      <h1 ref={headingRef} tabIndex={-1}>
        Settings
      </h1>
      {createdText && <p className="muted">Workspace created {createdText}</p>}
      {problem && (
        <Notice role="alert" tone="problem">
          Could not sign out. Check your connection and try again.
        </Notice>
      )}

      <section aria-labelledby="account-heading" className="settings-category">
        <h2 id="account-heading">Account</h2>
        <h3>
          Active character{" "}
          <InfoTip label="active character">
            Chooses which pilot is highlighted in the top bar and which character logistics views filter to. It changes
            nothing in EVE and nothing is sent anywhere.
          </InfoTip>
        </h3>
        <DataTable
          caption="Characters"
          rows={me.characters}
          rowKey={(c) => c.id}
          columns={[
            {
              header: "Character",
              sortValue: (c) => c.name,
              cell: (c) => c.name,
            },
            {
              header: "Role",
              sortValue: (c) => (c.primary ? "Primary" : "Alt"),
              cell: (c) => (c.primary ? <StatusChip>Primary</StatusChip> : <span className="muted">Alt</span>),
            },
            {
              header: "Active",
              cell: (c) =>
                c.id === activeCharacterId ? (
                  <StatusChip tone="good">Selected</StatusChip>
                ) : (
                  <Button aria-label={`Select ${c.name}`} onClick={() => setActiveCharacterId(c.id)}>
                    Select
                  </Button>
                ),
            },
          ]}
        />
        <div className="actions">
          <Button onClick={onSignOut}>Sign out</Button>
          <InfoTip label="signing out">
            Ends this session on this browser. Your workspace, characters and permissions are kept; you sign in with EVE
            Online again to come back.
          </InfoTip>
        </div>
      </section>

      <GrantsPanel me={me} onExpired={onExpired} />

      {me.modules?.planning !== false && <PlannerSettingsSection me={me} onExpired={onExpired} />}

      <section aria-labelledby="notifications-heading" className="settings-category">
        <h2 id="notifications-heading">Notifications</h2>
        <h3>
          Discord{" "}
          <InfoTip label="Discord">
            Discord is optional. Once connected it adds commands and private notifications. Connect it by running
            /eve-login in Discord; there is nothing to switch on here.
          </InfoTip>
        </h3>
        <p>{me.discord_connected ? "Discord is connected." : "Discord is not connected."}</p>
        {!me.discord_connected && (
          <p className="muted">Run /eve-login in Discord with one of these characters to connect it.</p>
        )}
        <DiscordPanel connected={me.discord_connected} details={details} />
      </section>
    </section>
  );
}

function TodayRoute() {
  const { me, headingRef, onExpired } = useWorkspace();
  return <TodayView me={me} onExpired={onExpired} headingRef={headingRef} />;
}

function IndustryRoute() {
  const { me, headingRef, onExpired } = useWorkspace();
  return <IndustryView me={me} onExpired={onExpired} headingRef={headingRef} />;
}

function ColoniesRoute() {
  const { me, headingRef, onExpired } = useWorkspace();
  return <ColoniesView me={me} onExpired={onExpired} headingRef={headingRef} />;
}

function PlanningRoute() {
  const { me, headingRef, onExpired } = useWorkspace();
  return <PlanningView me={me} onExpired={onExpired} headingRef={headingRef} />;
}

function BuildPlannerRoute() {
  const { me, headingRef, onExpired } = useWorkspace();
  const search = useRouterState({ select: (st) => st.location.searchStr });
  return <BuildPlannerView me={me} onExpired={onExpired} headingRef={headingRef} prefill={parseBuildPrefill(search)} />;
}

function ProfitRoute() {
  const { me, headingRef, onExpired } = useWorkspace();
  return <ProfitView me={me} onExpired={onExpired} headingRef={headingRef} />;
}

function StockPage() {
  const { me, activeCharacterId, headingRef, onExpired } = useWorkspace();
  return <StockPanel me={me} onExpired={onExpired} asPage headingRef={headingRef} activeCharacterId={activeCharacterId} />;
}

function ObligationsPage() {
  const { me, headingRef, onExpired } = useWorkspace();
  return <ObligationsPanel me={me} onExpired={onExpired} asPage headingRef={headingRef} />;
}

function TripsPage() {
  const { me, headingRef, onExpired } = useWorkspace();
  return <TripsPanel me={me} onExpired={onExpired} asPage headingRef={headingRef} />;
}

function FinancePage() {
  const { me, headingRef, onExpired } = useWorkspace();
  return <FinancePanel me={me} onExpired={onExpired} asPage headingRef={headingRef} />;
}

const rootRoute = createRootRoute({
  component: RootLayout,
  notFoundComponent: () => null,
});

const indexRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/",
  component: TodayRoute,
});

const industryRoute = createRoute({ getParentRoute: () => rootRoute, path: "/industry", component: IndustryRoute });
const coloniesRoute = createRoute({ getParentRoute: () => rootRoute, path: "/colonies", component: ColoniesRoute });
const planningRoute = createRoute({ getParentRoute: () => rootRoute, path: "/planning", component: PlanningRoute });
const buildPlannerRoute = createRoute({ getParentRoute: () => rootRoute, path: "/planning/build", component: BuildPlannerRoute });
const profitRoute = createRoute({ getParentRoute: () => rootRoute, path: "/planning/profit", component: ProfitRoute });

const settingsRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/settings",
  component: SettingsPage,
});

const stockRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/logistics/stock",
  component: StockPage,
});

const obligationsRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/logistics/obligations",
  component: ObligationsPage,
});

const tripsRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/logistics/trips",
  component: TripsPage,
});

const financeRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/finance",
  component: FinancePage,
});

const routeTree = rootRoute.addChildren([indexRoute, industryRoute, coloniesRoute, planningRoute, buildPlannerRoute, profitRoute, settingsRoute, stockRoute, obligationsRoute, tripsRoute, financeRoute]);

export function App({ path, queryClient }: { path?: string; queryClient?: QueryClient }) {
  const [client] = useState(() => queryClient ?? createAppQueryClient());
  const [router] = useState(() => {
    const history = path !== undefined ? createMemoryHistory({ initialEntries: [path] }) : createBrowserHistory();
    return createRouter({
      routeTree,
      basepath: "/app",
      history,
      defaultPreload: "intent",
    });
  });

  return (
    <QueryClientProvider client={client}>
      <RouterProvider router={router} />
    </QueryClientProvider>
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
