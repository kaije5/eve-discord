import { useEffect, useState } from "react";
import { Button, Notice, StatusChip } from "./components";
import {
  disconnectGrant,
  fetchGrants,
  startGrant,
  type Grant,
  type GrantsResponse,
  type GrantSource,
  type Me,
} from "./api";

type Load = "loading" | "off" | "unavailable" | { kind: "ok"; data: GrantsResponse };

const STATE_TEXT: Record<GrantSource["state"], string> = {
  ok: "up to date",
  stale: "out of date",
  rate_limited: "waiting for EVE's rate limit",
  reauth_required: "reconnect needed",
  upstream_error: "EVE reported an error",
};

const date = (ms: string) => {
  const d = new Date(Number(ms));
  return Number.isNaN(d.getTime()) ? null : d.toISOString().slice(0, 10);
};

function sourceText(source: GrantSource): string {
  if (source.last_complete_at_unix_ms === null) {
    return source.state === "ok" ? "not synced yet" : `not synced yet (${STATE_TEXT[source.state]})`;
  }
  const when = date(source.last_complete_at_unix_ms);
  return `${STATE_TEXT[source.state]}${when ? `, last complete ${when}` : ""}`;
}

/** The "EVE permissions" panel. It renders nothing when the server has grants switched off. */
export function GrantsPanel({ me, onExpired }: { me: Me; onExpired: () => void }) {
  const [load, setLoad] = useState<Load>("loading");
  const [confirming, setConfirming] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const [problem, setProblem] = useState<string | null>(null);

  useEffect(() => {
    // The panel unmounts on sign-out, so an answer that arrives later is dropped here.
    let live = true;
    void fetchGrants().then((result) => {
      if (!live) return;
      if (result.kind === "ok") setLoad({ kind: "ok", data: result.grants });
      else if (result.kind === "signed-out") onExpired();
      else setLoad(result.kind);
    });
    return () => {
      live = false;
    };
  }, [onExpired]);

  if (load === "loading") return (
      <p className="muted" role="status">
        Loading permissions…
      </p>
    );
  if (load === "off") return null;
  if (load === "unavailable") {
    return (
      <Notice role="alert" tone="caution">
        Permissions are unavailable right now. Reload the page to try again.
      </Notice>
    );
  }
  const { offers, grants } = load.data;
  const nameOf = (id: string) => me.characters.find((c) => c.id === id)?.name ?? `Character ${id}`;

  const disconnect = async (grant: Grant) => {
    setBusy(true);
    setProblem(null);
    const outcome = await disconnectGrant(grant.id, me.csrf_token);
    setBusy(false);
    if (outcome === "expired") return onExpired();
    if (outcome === "failed") {
      setProblem("Could not disconnect. Check your connection and try again.");
      return;
    }
    setConfirming(null);
    setLoad({ kind: "ok", data: { offers, grants: grants.filter((g) => g.id !== grant.id) } });
  };

  const connect = async (characterId: string, features: string[]) => {
    setBusy(true);
    setProblem(null);
    const outcome = await startGrant(characterId, features, me.csrf_token);
    setBusy(false);
    if (outcome.kind === "ok") return window.location.assign(outcome.url);
    if (outcome.kind === "expired") return onExpired();
    setProblem(outcome.kind === "rejected" ? outcome.message : "Could not start the connection. Try again.");
  };

  // The server treats `features` as the complete set the character should end up with, so an
  // additive Connect must repeat what the character already has.
  const withExisting = (characterId: string, feature: string) => [
    ...new Set([
      ...grants.filter((g) => g.character_id === characterId).flatMap((g) => g.features),
      feature,
    ]),
  ];

  const connectable = offers.flatMap((offer) =>
    me.characters
      .filter((c) => !grants.some((g) => g.character_id === c.id && g.features.includes(offer.id)))
      .map((c) => ({ offer, character: c })),
  );

  return (
    <section aria-labelledby="grants-heading" className="grants">
      <h2 id="grants-heading">EVE permissions</h2>
      {problem && (
        <Notice role="alert" tone="problem">
          {problem}
        </Notice>
      )}
      {grants.length === 0 ? (
        <p className="muted">
          No permissions have been granted. Signing in never gives this app access to your game data;
          you choose each permission here.
        </p>
      ) : (
        <ul className="grant-list">
          {grants.map((grant) => {
            const name = nameOf(grant.character_id);
            return (
              <li key={grant.id}>
                <div className="grant-head">
                  <strong>{name}</strong>
                  {grant.status === "needs_reauth" && <StatusChip tone="caution">Reconnect needed</StatusChip>}
                </div>
                <ul className="scopes">
                  {grant.scopes.map((scope) => (
                    <li key={scope}>
                      <code>{scope}</code>
                    </li>
                  ))}
                </ul>
                <ul className="sources">
                  {grant.sources.length === 0 && <li className="muted">Not synced yet</li>}
                  {grant.sources.map((source) => (
                    <li key={source.source}>
                      {source.source}: {sourceText(source)}
                    </li>
                  ))}
                </ul>
                {grant.status === "needs_reauth" && (
                  <p>
                    <span>Reconnect {name} to keep syncing.</span>{" "}
                    <Button disabled={busy} aria-label={`Reconnect ${name}`} onClick={() => void connect(grant.character_id, grant.features)}>
                      Reconnect
                    </Button>
                  </p>
                )}
                {confirming === grant.id ? (
                  <div role="group" aria-label={`Confirm disconnecting ${name}`}>
                    <p>
                      Disconnect {name}? This deletes the stored permission and the data synced with it,
                      and asks EVE to revoke it.
                    </p>
                    <div className="button-row">
                      <Button disabled={busy} onClick={() => void disconnect(grant)}>
                        Yes, disconnect
                      </Button>
                      <Button disabled={busy} onClick={() => { setConfirming(null); setProblem(null); }}>
                        Cancel
                      </Button>
                    </div>
                  </div>
                ) : (
                  <Button disabled={busy} aria-label={`Disconnect ${name}`} onClick={() => { setConfirming(grant.id); setProblem(null); }}>
                    Disconnect
                  </Button>
                )}
              </li>
            );
          })}
        </ul>
      )}
      {connectable.length > 0 && (
        <div className="connect">
          <h3>Connect a permission</h3>
          {connectable.map(({ offer, character }) => (
            <div key={`${offer.id}:${character.id}`} className="connect__item">
              <Button disabled={busy} onClick={() => void connect(character.id, withExisting(character.id, offer.id))}>
                Connect {offer.id} for {character.name}
              </Button>
              <span className="muted">Asks EVE for: {offer.scopes.join(", ")}</span>
            </div>
          ))}
        </div>
      )}
    </section>
  );
}
