import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useEffect, useState } from "react";
import { Button, InfoTip, Notice, StatusChip } from "./components";
import { EnsureQueryClient } from "./queryClient";
import {
  disconnectGrant,
  fetchGrants,
  startGrant,
  type Grant,
  type GrantsResult,
  type GrantSource,
  type Me,
} from "./api";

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

/** The "EVE permissions" panel. Renders nothing when the server has grants switched off. */
export function GrantsPanel(props: { me: Me; onExpired: () => void }) {
  return (
    <EnsureQueryClient>
      <GrantsPanelInner {...props} />
    </EnsureQueryClient>
  );
}

function GrantsPanelInner({ me, onExpired }: { me: Me; onExpired: () => void }) {
  const queryClient = useQueryClient();
  const moduleOff = me.modules?.grants === false;
  const query = useQuery<GrantsResult>({
    queryKey: ["grants", me.workspace.id],
    queryFn: fetchGrants,
    enabled: !moduleOff,
  });

  const [confirming, setConfirming] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const [problem, setProblem] = useState<string | null>(null);

  useEffect(() => {
    if (query.data?.kind === "signed-out") onExpired();
  }, [query.data, onExpired]);

  if (moduleOff) return null;
  if (query.isPending) {
    return (
      <p className="muted" role="status">
        Loading permissions…
      </p>
    );
  }
  const result = query.data;
  if (!result || result.kind === "off" || result.kind === "signed-out") return null;
  if (result.kind === "unavailable") {
    return (
      <Notice role="alert" tone="caution">
        Permissions are unavailable right now. Reload the page to try again.
      </Notice>
    );
  }
  const { offers, grants } = result.grants;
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
    queryClient.setQueryData<GrantsResult>(["grants", me.workspace.id], {
      kind: "ok",
      grants: { offers, grants: grants.filter((g) => g.id !== grant.id) },
    });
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
    <section aria-labelledby="eve-access-heading" className="settings-category">
    <h2 id="eve-access-heading">EVE access</h2>
    <section aria-labelledby="grants-heading" className="grants">
      <h3 id="grants-heading">
        EVE permissions{" "}
        <InfoTip label="EVE permissions">
          Permissions let this app read parts of your EVE data, such as assets or contracts. Signing in alone gives it
          none. You can remove a permission at any time.
        </InfoTip>
      </h3>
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
                    <InfoTip label={`reconnecting ${name}`}>
                      Sends you to EVE to approve the same permissions again. Syncing resumes once you approve.
                    </InfoTip>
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
                  <>
                    <Button disabled={busy} aria-label={`Disconnect ${name}`} onClick={() => { setConfirming(grant.id); setProblem(null); }}>
                      Disconnect
                    </Button>
                    <InfoTip label={`disconnecting ${name}`}>
                      Asks you to confirm first. Disconnecting deletes the stored permission and the data synced with it.
                    </InfoTip>
                  </>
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
              <InfoTip label={`connecting ${offer.id} for ${character.name}`}>
                Sends you to EVE to approve this one permission for {character.name}. Nothing is read until you approve.
              </InfoTip>
              <span className="muted">Asks EVE for: {offer.scopes.join(", ")}</span>
            </div>
          ))}
        </div>
      )}
    </section>
    </section>
  );
}
