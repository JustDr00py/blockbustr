import type { PlaybackUsage, UsageGroup } from "./api";
import { bytes } from "./ui";

// The Playback page's usage breakdowns: plays over the period by addon,
// client and stream host, each a donut of shares beside a bar per group
// split by how its plays were delivered.

// Delivery colours, in bar order: the ones that cost this server nothing
// first.
const DELIVERIES: { key: string; label: string; color: string }[] = [
  { key: "redirected", label: "Redirected", color: "var(--ok)" },
  { key: "local", label: "Local file", color: "var(--muted)" },
  { key: "proxied", label: "Proxied", color: "var(--accent)" },
  { key: "remuxed", label: "Remuxed", color: "var(--warn)" },
  { key: "transcoded", label: "Transcoded", color: "var(--danger)" },
  { key: "", label: "Unknown", color: "var(--border)" },
];
// Donut slices, busiest group first; groups past the palette share "other".
export const SLICES = ["#2f6fde", "#2c8a4b", "#a96b00", "#8a5cd6", "#c53b3b", "#1d9aa8"];
export const OTHER = "var(--border)";
export const sliceColor = (i: number) => (i < SLICES.length ? SLICES[i] : OTHER);

/** A donut of values' shares (busiest first), the total in the middle. */
export function Donut({ values, total, label }: { values: number[]; total: number; label: string }) {
  const r = 42;
  const c = 2 * Math.PI * r;
  const slices = values.slice(0, SLICES.length).map((value, i) => ({ value, color: SLICES[i] }));
  const rest = values.slice(SLICES.length).reduce((n, v) => n + v, 0);
  if (rest > 0) slices.push({ value: rest, color: OTHER });
  let offset = 0;
  return (
    <svg viewBox="0 0 120 120" className="donut" role="img" aria-label={`${total} ${label}`}>
      <circle cx="60" cy="60" r={r} fill="none" stroke="var(--border)" strokeWidth="14" />
      {total > 0 &&
        slices.map((s, i) => {
          const len = (s.value / total) * c;
          const el = (
            <circle
              key={i}
              cx="60"
              cy="60"
              r={r}
              fill="none"
              stroke={s.color}
              strokeWidth="14"
              strokeDasharray={`${len} ${c - len}`}
              strokeDashoffset={-offset}
              transform="rotate(-90 60 60)"
            />
          );
          offset += len;
          return el;
        })}
      <text x="60" y="62" textAnchor="middle" className="donut-value">{total.toLocaleString()}</text>
      <text x="60" y="78" textAnchor="middle" className="donut-label">{label}</text>
    </svg>
  );
}

function Bar({ g }: { g: UsageGroup }) {
  const parts = DELIVERIES.filter((d) => (g.Deliveries[d.key] ?? 0) > 0);
  return (
    <div className="usage-bar" role="img" aria-label={parts.map((d) => `${g.Deliveries[d.key]} ${d.label.toLowerCase()}`).join(", ")}>
      {parts.map((d) => (
        <span key={d.key} style={{ flexGrow: g.Deliveries[d.key], background: d.color }} title={`${d.label}: ${g.Deliveries[d.key]}`} />
      ))}
    </div>
  );
}

function Breakdown({ title, groups, total, empty }: {
  title: string;
  groups: UsageGroup[];
  total: number;
  empty: string; // the name shown for plays without one
}) {
  // Bars are drawn against the busiest group.
  const scale = Math.max(1, ...groups.map((g) => g.Plays));
  return (
    <div className="card">
      <h2>{title}</h2>
      <div className="usage">
        <Donut values={groups.map((g) => g.Plays)} total={total} label={total === 1 ? "play" : "plays"} />
        <div className="usage-rows">
          {groups.map((g, i) => (
            <div key={g.Name} className="usage-row">
              <div className="row" style={{ justifyContent: "space-between" }}>
                <span>
                  <i className="swatch" style={{ background: sliceColor(i) }} />
                  {g.Name || <span className="muted">{empty}</span>}
                </span>
                <span className="muted small">
                  {g.Plays.toLocaleString()} {g.Plays === 1 ? "play" : "plays"}
                  {g.Bytes > 0 && ` · ${bytes(g.Bytes)} proxied`}
                </span>
              </div>
              <div style={{ width: `${Math.max(2, (g.Plays / scale) * 100)}%` }}>
                <Bar g={g} />
              </div>
            </div>
          ))}
        </div>
      </div>
    </div>
  );
}

export default function Usage({ usage }: { usage: PlaybackUsage }) {
  if (usage.Plays === 0) return null;
  return (
    <>
      <div className="row small muted usage-legend">
        <span>Bars split by delivery:</span>
        {DELIVERIES.map((d) => (
          <span key={d.key}><i className="swatch" style={{ background: d.color }} />{d.label}</span>
        ))}
      </div>
      <div className="usage-grid">
        <Breakdown title="By addon" groups={usage.Addons} total={usage.Plays} empty="Library files and links" />
        <Breakdown title="By client" groups={usage.Clients} total={usage.Plays} empty="Unknown client" />
      </div>
      <Breakdown title="By stream host" groups={usage.Hosts} total={usage.Plays} empty="No remote host (local files, or no stream request seen)" />
    </>
  );
}
