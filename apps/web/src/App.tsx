import { useCallback, useEffect, useRef, useState } from "react";
import { fetchMe, logout, signInUrl, type Me } from "./api";

type View =
  | { kind: "loading" }
  | { kind: "signed-in"; me: Me; problem?: "sign-out-failed" }
  | { kind: "signed-out"; notice?: "signed-out" | "expired" }
  | { kind: "unavailable" };

const isHome = (path: string) => path === "/app" || path === "/app/";

export function App({ path }: { path: string }) {
  const [view, setView] = useState<View>({ kind: "loading" });
  const heading = useRef<HTMLHeadingElement>(null);
  const home = isHome(path);

  const load = useCallback(async () => {
    setView({ kind: "loading" });
    const result = await fetchMe();
    setView(
      result.kind === "signed-in" ? { kind: "signed-in", me: result.me } : result,
    );
  }, []);

  useEffect(() => {
    if (home) void load();
  }, [home, load]);

  // Move focus to the page heading when the view changes, so keyboard and screen-reader users land
  // on the new content instead of on a control that has just disappeared.
  useEffect(() => {
    if (view.kind !== "loading") heading.current?.focus();
  }, [view.kind]);

  const signOut = async (me: Me) => {
    const outcome = await logout(me.csrf_token);
    if (outcome === "done") setView({ kind: "signed-out", notice: "signed-out" });
    else if (outcome === "expired") setView({ kind: "signed-out", notice: "expired" });
    else setView({ kind: "signed-in", me, problem: "sign-out-failed" });
  };

  return (
    <>
      <a className="skip" href="#main">
        Skip to content
      </a>
      <header className="bar">
        <span className="brand">EVE Companion</span>
      </header>
      <main id="main">
        {!home ? (
          <section>
            <h1 ref={heading} tabIndex={-1}>
              Page not found
            </h1>
            <p>There is nothing at this address.</p>
            <a className="button" href="/app/">
              Back to start
            </a>
          </section>
        ) : (
          <HomeView view={view} path={path} heading={heading} onRetry={load} onSignOut={signOut} />
        )}
      </main>
    </>
  );
}

function HomeView(props: {
  view: View;
  path: string;
  heading: React.RefObject<HTMLHeadingElement | null>;
  onRetry: () => void;
  onSignOut: (me: Me) => void;
}) {
  const { view, path, heading } = props;
  switch (view.kind) {
    case "loading":
      return (
        <p role="status" className="muted">
          Checking your session…
        </p>
      );
    case "unavailable":
      return (
        <section>
          <h1 ref={heading} tabIndex={-1}>
            Sign-in is unavailable
          </h1>
          <p role="alert">EVE Companion is temporarily unavailable. Nothing was changed.</p>
          <button type="button" onClick={props.onRetry}>
            Try again
          </button>
        </section>
      );
    case "signed-out":
      return (
        <section>
          <h1 ref={heading} tabIndex={-1}>
            Welcome to EVE Companion
          </h1>
          {view.notice === "signed-out" && <p role="status">You are signed out.</p>}
          {view.notice === "expired" && (
            <p role="alert">Your session ended. Sign in again to continue.</p>
          )}
          <p>Sign in with your EVE Online character to open your private workspace.</p>
          <a className="button primary" href={signInUrl(path)}>
            Sign in with EVE Online
          </a>
        </section>
      );
    case "signed-in":
      return <Workspace me={view.me} problem={view.problem} heading={heading} onSignOut={props.onSignOut} />;
  }
}

function Workspace(props: {
  me: Me;
  problem?: "sign-out-failed";
  heading: React.RefObject<HTMLHeadingElement | null>;
  onSignOut: (me: Me) => void;
}) {
  const { me } = props;
  const created = new Date(Number(me.workspace.created_at_unix_ms));
  const createdText = Number.isNaN(created.getTime()) ? null : created.toISOString().slice(0, 10);
  return (
    <section>
      <h1 ref={props.heading} tabIndex={-1}>
        Your workspace
      </h1>
      {createdText && <p className="muted">Created {createdText}</p>}
      {props.problem && (
        <p role="alert">Could not sign out. Check your connection and try again.</p>
      )}
      <h2>Characters</h2>
      <ul className="characters">
        {me.characters.map((c) => (
          <li key={c.id}>
            <span>{c.name}</span>
            {c.primary && <span className="tag">Primary</span>}
          </li>
        ))}
      </ul>
      <h2>Discord</h2>
      <p>{me.discord_connected ? "Discord is connected." : "Discord is not connected."}</p>
      <button type="button" onClick={() => props.onSignOut(me)}>
        Sign out
      </button>
    </section>
  );
}
