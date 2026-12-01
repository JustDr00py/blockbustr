import { useEffect, useState } from "react";
import { api, type AdminLibrary, type CatalogCleanup, type CatalogJob } from "../api";
import { ErrorNote, PageHeader, Toggle, useAction, useLoad } from "../ui";

const load = () => api<AdminLibrary[]>("GET", "/blockbustr/libraries");
const loadLeftovers = () => api<CatalogCleanup>("GET", "/blockbustr/libraries/cleanup");

// The words the reset must be confirmed with (handlers.resetConfirm).
const RESET_CONFIRM = "DELETE CATALOGS";

const plural = (n: number, one: string, many = one + "s") => `${n.toLocaleString()} ${n === 1 ? one : many}`;

export default function Libraries() {
  const { data, error, reload } = useLoad(load);
  const act = useAction();
  const [scanNote, setScanNote] = useState<string>();
  const [editing, setEditing] = useState<{ id: string; name: string }>();

  const save = async () => {
    if (!editing) return;
    const ok = await act.run(
      () => api("POST", `/blockbustr/libraries/${editing.id}`, { Name: editing.name }),
      reload,
    );
    if (ok) setEditing(undefined);
  };
  // move swaps library i with its neighbour (-1 up, +1 down) and saves the
  // whole order.
  const move = (i: number, by: -1 | 1) => {
    if (!data) return;
    const ids = data.map((l) => l.Id);
    [ids[i], ids[i + by]] = [ids[i + by], ids[i]];
    void act.run(() => api("POST", "/blockbustr/libraries/order", { Ids: ids }), reload);
  };
  const setHidden = (l: AdminLibrary, hidden: boolean) =>
    void act.run(() => api("POST", `/blockbustr/libraries/${l.Id}`, { Hidden: hidden }), reload);

  return (
    <>
      <PageHeader title="Libraries">
        <button disabled={act.busy} onClick={() => act.run(() => api("POST", "/Library/Refresh"), () => setScanNote("Library scan started."))}>
          Scan libraries
        </button>
        <button disabled={act.busy} onClick={() => act.run(() => api("POST", "/blockbustr/catalogs/sync"), () => setScanNote("Catalog sync started."))}>
          Sync catalogs
        </button>
      </PageHeader>
      <ErrorNote error={error ?? act.error} />
      {scanNote && <p className="muted">{scanNote}</p>}
      <div className="card">
        <p className="muted small">
          Users get their libraries in this order, unless they set their own in their app's home settings. A hidden library
          leaves every user's library list and Latest rows, but keeps syncing and stays searchable. File and .strm libraries
          come from <code>config.yaml</code>; catalog libraries are created by enabling an addon's catalog on the Addons page,
          and can be renamed here.
        </p>
        <table>
          <thead><tr><th>Order</th><th>Name</th><th>Type</th><th>Source</th><th>Visibility</th><th></th></tr></thead>
          <tbody>
            {data?.map((l, i) => (
              <tr key={l.Id} className={l.Hidden ? "muted" : undefined}>
                <td>
                  <button className="link small" aria-label={`Move ${l.Name} up`} disabled={act.busy || i === 0} onClick={() => move(i, -1)}>↑</button>{" "}
                  <button className="link small" aria-label={`Move ${l.Name} down`} disabled={act.busy || i === data.length - 1} onClick={() => move(i, 1)}>↓</button>
                </td>
                <td>
                  {editing?.id === l.Id ? (
                    <input
                      aria-label={`New name for ${l.Name}`}
                      value={editing.name}
                      autoFocus
                      onChange={(e) => setEditing({ id: l.Id, name: e.target.value })}
                      onKeyDown={(e) => {
                        if (e.key === "Enter") void save();
                        if (e.key === "Escape") setEditing(undefined);
                      }}
                    />
                  ) : (
                    l.Name
                  )}
                </td>
                <td>{l.CollectionType || "mixed"}</td>
                <td className="muted small">{l.Catalog ? "Stremio catalog" : l.Locations.join(", ")}</td>
                <td><Toggle label="Hidden" checked={l.Hidden} disabled={act.busy} onChange={(on) => setHidden(l, on)} /></td>
                <td>
                  {l.Catalog &&
                    (editing?.id === l.Id ? (
                      <>
                        <button disabled={act.busy || !editing.name.trim()} onClick={() => void save()}>Save</button>{" "}
                        <button className="link small" onClick={() => setEditing(undefined)}>Cancel</button>
                      </>
                    ) : (
                      <button
                        className="link small"
                        disabled={act.busy}
                        onClick={() => {
                          act.clearError();
                          setEditing({ id: l.Id, name: l.Name });
                        }}
                      >
                        Rename
                      </button>
                    ))}
                </td>
              </tr>
            ))}
          </tbody>
        </table>
        <button className="link small" onClick={reload}>Refresh list</button>
      </div>
      <CatalogCleanupCard onChanged={reload} />
    </>
  );
}

// CatalogCleanupCard removes what switching addons leaves behind (the
// libraries of removed addons' catalogs) and, separately, resets every
// catalog library.
function CatalogCleanupCard({ onChanged }: { onChanged: () => void }) {
  const leftovers = useLoad(loadLeftovers);
  const act = useAction();
  const [note, setNote] = useState<string>();
  const [reset, setReset] = useState<CatalogCleanup>();
  const [confirm, setConfirm] = useState("");

  // run's after gets no result: each call keeps its own.
  let result: CatalogCleanup;
  const keep = (p: Promise<CatalogCleanup>) => p.then((r) => (result = r));

  // The cleanup and reset run on the server in the background (minutes on a
  // large library, longer than a proxy waits): start one, then poll.
  const [job, setJob] = useState<CatalogJob>();
  const describe = (j: CatalogJob) => {
    const r = j.Result;
    if (j.Error) return `The ${j.Kind} failed: ${j.Error}`;
    if (!r) return "";
    return j.Kind === "reset"
      ? `Reset: deleted ${plural(r.Libraries.length, "library", "libraries")}, ${plural(r.Titles, "title")} and ${plural(r.History, "watch-history entry", "watch-history entries")}. Catalog sync started.`
      : `Removed ${plural(r.Libraries.length, "library", "libraries")} and ${plural(r.Titles, "title")}; kept ${plural(r.Kept, "watched title")}.`;
  };
  useEffect(() => {
    // A job started earlier (another tab, a reload) is picked up too.
    void api<CatalogJob>("GET", "/blockbustr/libraries/cleanup/status").then((j) => j.Running && setJob(j)).catch(() => {});
  }, []);
  useEffect(() => {
    if (!job?.Running) return;
    const t = setInterval(() => {
      void api<CatalogJob>("GET", "/blockbustr/libraries/cleanup/status")
        .then((j) => {
          setJob(j);
          if (!j.Running) {
            setNote(describe(j));
            leftovers.reload();
            onChanged();
          }
        })
        .catch(() => {}); // a missed poll is retried
    }, 3000);
    return () => clearInterval(t);
  }, [job?.Running]);

  const start = (path: string, body?: unknown) => {
    let started: CatalogJob;
    return act.run(
      () => api<CatalogJob>("POST", path, body).then((j) => (started = j)),
      () => {
        setNote(undefined);
        setJob(started);
      },
    );
  };
  const removeLeftovers = () => start("/blockbustr/libraries/cleanup");
  const previewReset = () => act.run(() => keep(api<CatalogCleanup>("GET", "/blockbustr/libraries/reset")), () => setReset(result));
  const doReset = () =>
    start("/blockbustr/libraries/reset", { Confirm: confirm }).then((ok) => {
      if (ok) {
        setReset(undefined);
        setConfirm("");
      }
    });
  const running = !!job?.Running;

  const l = leftovers.data;
  return (
    <div className="card">
      <h3>Clean up catalogs</h3>
      <ErrorNote error={leftovers.error ?? act.error} />
      {note && <p className="muted">{note}</p>}
      {running && (
        <p>
          <strong>{job?.Kind === "reset" ? "Resetting catalogs" : "Removing leftovers"}…</strong>{" "}
          <span className="muted small">This runs on the server and can take a few minutes; you can leave this page.</span>
        </p>
      )}

      <h4>Leftover libraries</h4>
      <p className="muted small">
        Removing an addon (or a catalog its manifest drops) switches its libraries off but keeps them, in case it comes
        back. Switching addons — AIOStreams to Torrentio and a catalog addon, say — doesn't need anything else: streams
        come from every enabled addon, and a title listed by the new catalogs is the same item, with its watch history.
        Removing the leftovers deletes their titles, except titles another catalog lists and titles someone watched,
        favourited or is partway through, which stay in Continue Watching, Favourites and search.
      </p>
      {l &&
        (l.Libraries.length === 0 ? (
          <p className="muted small">No leftover libraries.</p>
        ) : (
          <>
            <p>
              {l.Libraries.join(", ")}: removing {l.Libraries.length === 1 ? "it" : "them"} deletes {plural(l.Titles, "title")} and
              keeps {plural(l.Kept, "watched title")}.
            </p>
            <button
              disabled={act.busy || running}
              onClick={() => window.confirm(`Remove ${plural(l.Libraries.length, "leftover library", "leftover libraries")}?`) && removeLeftovers()}
            >
              Remove leftovers
            </button>
          </>
        ))}

      <h4>Reset all catalogs</h4>
      <p className="muted small">
        Deletes every catalog library and search result, with <strong>all watch history, favourites and resume points</strong> on
        them, then syncs the enabled catalogs again from scratch. Users, addons, debrid accounts, settings, file libraries and
        stats stay. Back up first (<code>deploy/backup.sh</code>).
      </p>
      {!reset ? (
        <button className="danger" disabled={act.busy || running} onClick={() => void previewReset()}>Preview reset…</button>
      ) : (
        <>
          <p>
            This deletes {plural(reset.Libraries.length, "catalog library", "catalog libraries")}, {plural(reset.Titles, "title")} and{" "}
            <strong>{plural(reset.History, "watch-history entry", "watch-history entries")}</strong>. Type <code>{RESET_CONFIRM}</code> to confirm.
          </p>
          <input aria-label="Confirmation" value={confirm} onChange={(e) => setConfirm(e.target.value)} placeholder={RESET_CONFIRM} />{" "}
          <button className="danger" disabled={act.busy || running || confirm !== RESET_CONFIRM} onClick={() => void doReset()}>Reset catalogs</button>{" "}
          <button className="link small" onClick={() => { setReset(undefined); setConfirm(""); }}>Cancel</button>
        </>
      )}
    </div>
  );
}
