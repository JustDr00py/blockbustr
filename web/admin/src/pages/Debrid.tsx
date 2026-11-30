import { useEffect, useState } from "react";
import { api, type DebridAccount, type DebridListing, type DebridStatus, type DebridUsage } from "../api";
import { ErrorNote, PageHeader, Toggle, useAction, useLoad } from "../ui";
import { Donut, sliceColor } from "../usage";

const load = () => api<DebridListing>("GET", "/blockbustr/debrid");
const names: Record<string, string> = { realdebrid: "Real-Debrid", torbox: "TorBox", offcloud: "Offcloud" };

export default function Debrid() {
  const { data, error, reload } = useLoad(load);
  return (
    <>
      <PageHeader title="Debrid accounts" />
      <ErrorNote error={error} />
      {data && !data.CanStore && (
        <p className="error">Set BLOCKBUSTR_SECRET_KEY to store debrid keys (they're kept encrypted with it).</p>
      )}
      <p className="muted small">
        Changes apply immediately. A key in <code>.env</code> or <code>config.yaml</code> only adds its account the first time;
        after that this page owns the key, and a change here survives restarts.
      </p>
      {data?.Providers.map((p) => (
        <AccountCard key={p} provider={p} account={data.Accounts.find((a) => a.Provider === p)} canStore={data.CanStore} onChanged={reload} />
      ))}
      <ProviderUsagePanel />
    </>
  );
}

// Lookup outcomes, in bar order: good first.
const OUTCOMES: { key: string; label: string; color: string; note: string }[] = [
  { key: "served", label: "Served", color: "var(--ok)", note: "the account gave a working link" },
  { key: "cached_elsewhere", label: "Cached elsewhere", color: "var(--accent)", note: "passed over for a later account that had it cached" },
  { key: "not_cached", label: "Not cached", color: "var(--warn)", note: "added, still downloading" },
  { key: "refused", label: "Refused", color: "#8a5cd6", note: "the account wouldn't take it: full queue, bad key, outage" },
  { key: "failed", label: "Failed", color: "var(--danger)", note: "the torrent failed, had no video, or the link didn't work" },
];
const USAGE_PERIODS = [1, 7, 30];

function ProviderUsagePanel() {
  const [days, setDays] = useState(1);
  const [usage, setUsage] = useState<DebridUsage>();
  const [error, setError] = useState<string>();
  useEffect(() => {
    let live = true;
    api<DebridUsage>("GET", `/blockbustr/debrid/usage?days=${days}`)
      .then((u) => {
        if (!live) return;
        setUsage(u);
        setError(undefined);
      })
      .catch((e) => {
        if (live) setError(e instanceof Error ? e.message : String(e));
      });
    return () => {
      live = false;
    };
  }, [days]);
  const rows = usage?.Providers ?? [];
  const total = rows.reduce((n, p) => n + p.Total, 0);
  const scale = Math.max(1, ...rows.map((p) => p.Total));
  return (
    <div className="card">
      <div className="row" style={{ justifyContent: "space-between" }}>
        <h2 style={{ margin: 0 }}>Provider usage</h2>
        <div className="row">
          {USAGE_PERIODS.map((d) => (
            <button key={d} className={d === days ? "primary" : ""} onClick={() => setDays(d)}>{d === 1 ? "24h" : `${d}d`}</button>
          ))}
        </div>
      </div>
      <p className="muted small">
        Lookups that reached blockbustr's own accounts. Links an addon resolved with its own debrid keys don't reach them,
        and a link answered from the cache isn't asked again.
      </p>
      <ErrorNote error={error} />
      {usage && total === 0 && <p className="muted">No lookups on these accounts in this period.</p>}
      {total > 0 && (
        <>
          <div className="usage" style={{ marginBottom: 12 }}>
            <Donut values={rows.map((p) => p.Total)} total={total} label={total === 1 ? "lookup" : "lookups"} />
            <div className="usage-rows">
              {rows.map((p, i) => (
                <div key={p.Provider} className="usage-row">
                  <div className="row" style={{ justifyContent: "space-between" }}>
                    <span><i className="swatch" style={{ background: sliceColor(i) }} />{names[p.Provider] ?? p.Provider}</span>
                    <span className="muted small">
                      {p.Total.toLocaleString()} {p.Total === 1 ? "lookup" : "lookups"}
                      {` · ${Math.round(((p.Outcomes.served ?? 0) * 100) / p.Total)}% served`}
                    </span>
                  </div>
                  <div style={{ width: `${Math.max(2, (p.Total / scale) * 100)}%` }}>
                    <div className="usage-bar">
                      {OUTCOMES.filter((o) => (p.Outcomes[o.key] ?? 0) > 0).map((o) => (
                        <span key={o.key} style={{ flexGrow: p.Outcomes[o.key], background: o.color }} title={`${o.label}: ${p.Outcomes[o.key]}`} />
                      ))}
                    </div>
                  </div>
                </div>
              ))}
              <div className="row small muted usage-legend">
                {OUTCOMES.map((o) => (
                  <span key={o.key} title={o.note}><i className="swatch" style={{ background: o.color }} />{o.label}</span>
                ))}
              </div>
            </div>
          </div>
          <table>
            <thead>
              <tr><th>Provider</th>{OUTCOMES.map((o) => <th key={o.key} title={o.note}>{o.label}</th>)}<th>Total</th></tr>
            </thead>
            <tbody>
              {rows.map((p) => (
                <tr key={p.Provider}>
                  <td>{names[p.Provider] ?? p.Provider}</td>
                  {OUTCOMES.map((o) => (
                    <td key={o.key} className={(p.Outcomes[o.key] ?? 0) === 0 ? "muted" : ""}>{(p.Outcomes[o.key] ?? 0).toLocaleString()}</td>
                  ))}
                  <td>{p.Total.toLocaleString()}</td>
                </tr>
              ))}
            </tbody>
          </table>
        </>
      )}
    </div>
  );
}

function AccountCard({ provider, account, canStore, onChanged }: {
  provider: string;
  account?: DebridAccount;
  canStore: boolean;
  onChanged: () => Promise<void>;
}) {
  const act = useAction();
  const [key, setKey] = useState("");
  const [priority, setPriority] = useState(account?.Priority ?? 0);
  const [status, setStatus] = useState<DebridStatus>();
  const put = (body: object) => act.run(() => api("POST", `/blockbustr/debrid/${provider}`, body), onChanged);

  return (
    <div className="card">
      <div className="row" style={{ justifyContent: "space-between" }}>
        <h2 style={{ margin: 0 }}>
          {names[provider] ?? provider}{" "}
          {!account ? <span className="badge off">not set up</span> : account.Active ? <span className="badge ok">active</span> : <span className="badge warn">inactive</span>}
        </h2>
        {account && (
          <div className="row">
            <Toggle label="Enabled" checked={account.Enabled} disabled={act.busy} onChange={(v) => put({ Enabled: v })} />
            <label className="row small">
              Priority
              <input type="number" value={priority} onChange={(e) => setPriority(Number(e.target.value))} onBlur={() => priority !== account.Priority && put({ Priority: priority })} />
            </label>
            <button
              disabled={act.busy || !account.Active}
              onClick={() => act.run(async () => setStatus(await api<DebridStatus>("GET", `/blockbustr/debrid/${provider}/status`)))}
            >
              Check key
            </button>
            <button className="danger" disabled={act.busy} onClick={() => window.confirm(`Remove the ${names[provider] ?? provider} account?`) && act.run(() => api("DELETE", `/blockbustr/debrid/${provider}`), onChanged)}>
              Remove
            </button>
          </div>
        )}
      </div>
      {status && (
        <p className={status.OK ? "" : "error"}>
          {status.OK
            ? `Key works${status.PremiumUntil ? ` · premium until ${new Date(status.PremiumUntil).toLocaleDateString()}` : ""}.`
            : `Key check failed: ${status.Error}`}
        </p>
      )}
      <ErrorNote error={act.error} />
      <form
        className="row"
        style={{ marginTop: 8 }}
        onSubmit={(e) => {
          e.preventDefault();
          void put({ ApiKey: key.trim() }).then((ok) => ok && setKey(""));
        }}
      >
        <input type="password" placeholder={account ? "Replace API key" : "API key"} value={key} onChange={(e) => setKey(e.target.value)} autoComplete="off" style={{ flex: 1, minWidth: 200 }} />
        <button className="primary" type="submit" disabled={act.busy || !canStore || !key.trim()}>{account ? "Replace key" : "Add account"}</button>
      </form>
    </div>
  );
}
