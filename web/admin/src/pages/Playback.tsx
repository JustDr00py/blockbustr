import { useCallback, useEffect, useState } from "react";
import { api, type PlaybackEntry, type PlaybackResponse, type PlaybackTotal } from "../api";
import { bytes, ErrorNote, PageHeader, timeAgo } from "../ui";
import Usage from "../usage";

// GET /blockbustr/playback: who played what, which version and addon, how
// it reached the player and what blockbustr proxied for it, with the
// period's plays broken down by addon, client and stream host (usage.tsx). Debrid usage of
// links an addon resolved with its own keys shows here only as these plays;
// the debrid service's account page has the real traffic totals.

const PERIODS = [1, 7, 30, 90, 365];
const POLL_MS = 15000;
// A play with no stop that reported within this long is still going.
const LIVE_MS = 2 * 60 * 1000;

function duration(seconds: number): string {
  const h = Math.floor(seconds / 3600);
  const m = Math.round((seconds % 3600) / 60);
  return h > 0 ? `${h} h ${m} min` : `${m} min`;
}

const period = (days: number) => (days === 1 ? "Last 24 hours" : `Last ${days} days`);

function watched(e: PlaybackEntry): string {
  const end = new Date(e.StoppedAt ?? e.LastSeenAt).getTime();
  const s = Math.max(0, (end - new Date(e.StartedAt).getTime()) / 1000);
  const pct = e.RuntimeTicks ? ` · ${Math.min(100, Math.round((e.PositionTicks * 100) / e.RuntimeTicks))}%` : "";
  return duration(s) + pct;
}

function status(e: PlaybackEntry): { label: string; cls: string } {
  if (e.StoppedAt) return { label: "stopped", cls: "off" };
  if (Date.now() - new Date(e.LastSeenAt).getTime() < LIVE_MS) return { label: "playing", cls: "ok" };
  return { label: "ended", cls: "off" };
}

const deliveryBadge: Record<string, string> = { proxied: "warn", remuxed: "warn", transcoded: "warn", redirected: "ok", local: "" };
// Deliveries whose bytes pass through this server.
const COUNTED = new Set(["proxied", "remuxed", "transcoded"]);

function Totals({ rows, days, user, onPick }: {
  rows: PlaybackTotal[];
  days: number;
  user?: string;
  onPick: (id?: string) => void;
}) {
  return (
    <div className="card">
      <h2>Per user, {period(days).toLowerCase()}</h2>
      {rows.length === 0 ? (
        <p className="muted">Nothing played in this period.</p>
      ) : (
        <table>
          <thead><tr><th>User</th><th>Plays</th><th>Time playing</th><th>Proxied</th><th>Last played</th></tr></thead>
          <tbody>
            {rows.map((t) => (
              <tr key={t.UserID ?? t.UserName}>
                <td>
                  {t.UserID ? (
                    <button className="link" onClick={() => onPick(user === t.UserID ? undefined : t.UserID)}>
                      {user === t.UserID ? <b>{t.UserName}</b> : t.UserName}
                    </button>
                  ) : (
                    <span className="muted">{t.UserName} (deleted)</span>
                  )}
                </td>
                <td>{t.Plays}</td>
                <td>{duration(t.Seconds)}</td>
                <td>{bytes(t.Bytes)}</td>
                <td>{timeAgo(t.LastPlayed)}</td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
    </div>
  );
}

export default function PlaybackPage() {
  const [days, setDays] = useState(30);
  const [user, setUser] = useState<string>();
  const [data, setData] = useState<PlaybackResponse>();
  const [older, setOlder] = useState<PlaybackEntry[]>([]);
  const [more, setMore] = useState(false);
  const [error, setError] = useState<string>();

  const query = useCallback(
    (before = 0) => `/blockbustr/playback?days=${days}${user ? `&userId=${user}` : ""}${before ? `&before=${before}` : ""}`,
    [days, user],
  );

  // The newest page, polled; older pages are loaded on demand and kept.
  useEffect(() => {
    let live = true;
    setOlder([]);
    setMore(false);
    const poll = async () => {
      try {
        const r = await api<PlaybackResponse>("GET", query());
        if (!live) return;
        setData(r);
        setMore((m) => m || r.More);
        setError(undefined);
      } catch (e) {
        if (live) setError(e instanceof Error ? e.message : String(e));
      }
    };
    void poll();
    const id = window.setInterval(poll, POLL_MS);
    return () => {
      live = false;
      window.clearInterval(id);
    };
  }, [query]);

  const entries = [...(data?.Entries ?? []), ...older.filter((o) => !data?.Entries.some((e) => e.ID === o.ID))];
  const loadOlder = async () => {
    const last = entries[entries.length - 1];
    if (!last) return;
    try {
      const r = await api<PlaybackResponse>("GET", query(last.ID));
      setOlder((o) => [...o, ...r.Entries]);
      setMore(r.More);
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    }
  };
  const userName = data?.Totals.find((t) => t.UserID === user)?.UserName ?? entries.find((e) => e.UserID === user)?.UserName;

  return (
    <>
      <PageHeader title="Playback">
        <select value={days} onChange={(e) => setDays(Number(e.target.value))} aria-label="Totals period">
          {PERIODS.map((d) => <option key={d} value={d}>{period(d)}</option>)}
        </select>
      </PageHeader>
      <ErrorNote error={error} />
      {data && (
        <>
          <div className="grid">
            <div className="card stat">
              <div className="muted small">Plays{user ? ` by ${userName ?? "this user"}` : ""}</div>
              <div className="value">{data.Usage.Plays.toLocaleString()}</div>
              <div className="muted small">{period(data.Days)}</div>
            </div>
            <div className="card stat">
              <div className="muted small">Time playing</div>
              <div className="value">{duration(data.Usage.Seconds)}</div>
            </div>
            <div className="card stat">
              <div className="muted small">Proxied</div>
              <div className="value">{bytes(data.Usage.Bytes)}</div>
              <div className="muted small">through this server</div>
            </div>
            {!user && (
              <div className="card stat">
                <div className="muted small">Users who played</div>
                <div className="value">{data.Totals.length}</div>
              </div>
            )}
          </div>
          <Usage usage={data.Usage} />
          <Totals rows={data.Totals} days={data.Days} user={user} onPick={setUser} />
          <div className="card">
            <div className="row" style={{ justifyContent: "space-between" }}>
              <h2>{user ? `Plays by ${userName ?? "this user"}` : "All plays"}</h2>
              {user && <button onClick={() => setUser(undefined)}>Show everyone</button>}
            </div>
            <p className="muted small">
              <b>Proxied</b> streams pass through blockbustr and their bytes are counted. <b>Remuxed</b> and{" "}
              <b>transcoded</b> plays are made by ffmpeg, which downloads the source through this server: that download
              is counted (Linux only). <b>Redirected</b> ones go
              straight from the source (a trusted stream proxy, or a link the app may fetch itself) and aren't. Debrid
              links an addon resolved with its own keys count against that addon's debrid account.
            </p>
            {entries.length === 0 ? (
              <p className="muted">No plays logged yet.</p>
            ) : (
              <table>
                <thead>
                  <tr><th>Started</th><th>User · device</th><th>Title</th><th>Version</th><th>Delivery</th><th>Watched</th><th>Proxied</th></tr>
                </thead>
                <tbody>
                  {entries.map((e) => {
                    const st = status(e);
                    return (
                      <tr key={e.ID}>
                        <td title={new Date(e.StartedAt).toLocaleString()}>
                          {timeAgo(e.StartedAt)} <span className={`badge ${st.cls}`}>{st.label}</span>
                        </td>
                        <td>
                          {e.UserName}
                          <div className="muted small">{[e.DeviceName, e.Client].filter(Boolean).join(" · ") || "—"}</div>
                        </td>
                        <td>{e.ItemName}</td>
                        <td>
                          {e.SourceName || <span className="muted">—</span>}
                          {e.Addon && <div className="muted small">{e.Addon}</div>}
                        </td>
                        <td>
                          {e.Delivery ? <span className={`badge ${deliveryBadge[e.Delivery] ?? ""}`}>{e.Delivery}</span> : <span className="muted">—</span>}
                          {e.PlayMethod && <div className="muted small">{e.PlayMethod}</div>}
                          {e.LinkHost && <div className="muted small"><code>{e.LinkHost}</code></div>}
                        </td>
                        <td>{watched(e)}</td>
                        <td>{COUNTED.has(e.Delivery) ? bytes(e.Bytes) : <span className="muted">—</span>}</td>
                      </tr>
                    );
                  })}
                </tbody>
              </table>
            )}
            {more && <button onClick={loadOlder}>Load older</button>}
          </div>
        </>
      )}
    </>
  );
}
