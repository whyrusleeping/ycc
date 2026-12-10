import { useMemo, useState } from "react";
import { errorMessage } from "../../api/client";
import { useHostPerformance } from "../../api/queries";
import { Icon } from "../../ui/icons";
import { SAMPLE_MS, formatValue, history, segments, type Metric, type Reading } from "./model";

const clock = new Intl.DateTimeFormat(undefined, { timeStyle: "medium" });
const names = { cpu: "CPU utilization", memory: "Memory used", gpu: "GPU utilization" };

function MetricCard({ rows, metric }: { rows: Reading[]; metric: Metric }) {
  const latest = rows[rows.length - 1];
  const start = Math.min(rows[0].time, latest.time - SAMPLE_MS);
  const runs = segments(rows, metric);
  const max = metric === "memory" ? Math.max(1, ...rows.map((r) => Math.max(r.memory ?? 0, r.total ?? 0))) : 100;
  const x = (time: number) => 2 + 996 * (time - start) / (latest.time - start);
  const y = (value: number) => 78 - 76 * value / max;
  const name = names[metric];
  return (
    <section className="usage-card host-metric" aria-labelledby={`host-${metric}`}>
      <h2 id={`host-${metric}`}>{name}</h2>
      <strong className="host-current">{formatValue(metric, latest[metric])}</strong>
      {metric === "gpu" && <span className="muted"> · Average of reporting GPUs</span>}
      {metric === "memory" && <span className="muted"> · Total: {formatValue(metric, latest.total)}</span>}
      {runs.length === 0 ? <p className="muted small">No {name.toLowerCase()} readings in this hour.</p> : (
        <div className="host-chart">
          <div className="host-y-axis" aria-hidden="true"><span>{formatValue(metric, max)}</span><span>{formatValue(metric, 0)}</span></div>
          <svg viewBox="0 0 1000 80" preserveAspectRatio="none" role="img"
            aria-label={`${name}, ${clock.format(start)} to ${clock.format(latest.time)}, from ${formatValue(metric, 0)} to ${formatValue(metric, max)}. Timestamped readings are in the sample history table.`}>
            {runs.map((run, i) => run.length === 1 ? (
              <circle key={i} cx={x(run[0].time)} cy={y(run[0].value)} r="2" fill="currentColor" />
            ) : (
              <polyline key={i} points={run.map((p) => `${x(p.time).toFixed(2)},${y(p.value).toFixed(2)}`).join(" ")}
                fill="none" stroke="currentColor" strokeWidth="2" vectorEffect="non-scaling-stroke" />
            ))}
          </svg>
          <div className="host-x-axis" aria-hidden="true"><span>{clock.format(start)}</span><span>{clock.format(latest.time)}</span></div>
        </div>
      )}
    </section>
  );
}

function SampleHistory({ rows }: { rows: Reading[] }) {
  const [open, setOpen] = useState(false);
  return (
    <details className="host-samples" onToggle={(e) => setOpen(e.currentTarget.open)}>
      <summary>Sample history ({rows.length})</summary>
      {open && <div className="usage-table-wrap"><table className="usage-table">
        <caption className="sr-only">Host performance samples in chronological order</caption>
        <thead><tr>{["Local time", "CPU", "Memory used", "Memory total", "GPU"].map((name) => <th scope="col" key={name}>{name}</th>)}</tr></thead>
        <tbody>{rows.map((row) => <tr key={row.time}>
          <th scope="row">{clock.format(row.time)}</th><td>{formatValue("cpu", row.cpu)}</td>
          <td>{formatValue("memory", row.memory)}</td><td>{formatValue("memory", row.total)}</td><td>{formatValue("gpu", row.gpu)}</td>
        </tr>)}</tbody>
      </table></div>}
    </details>
  );
}

export function HostPerformancePage() {
  const query = useHostPerformance();
  const rows = useMemo(() => history(query.data ?? []), [query.data]);
  const latest = rows.at(-1);
  return (
    <div className="page host-performance">
      <header className="page-head">
        <h1>Host performance</h1>
        <button type="button" className="btn ghost" aria-label="Refresh host performance" title="Refresh host performance"
          data-track="hostPerformance.refresh" disabled={query.isFetching} onClick={() => void query.refetch()}><Icon name="refresh" size={15} /></button>
      </header>
      <p>CPU, memory and GPU on the machine running the daemon. Readings are sampled every 10 seconds.</p>
      {query.isError && <p className="error" role="alert">Couldn’t load host performance: {errorMessage(query.error)}{latest && " Showing the last received samples."}</p>}
      {latest ? <>
        <p className="muted">Up to one hour of history. Latest sample: <time dateTime={new Date(latest.time).toISOString()}>{new Date(latest.time).toLocaleString()}</time>. Gaps mean no reading.</p>
        <div className="host-metrics">{(["cpu", "memory", "gpu"] as const).map((metric) => <MetricCard key={metric} metric={metric} rows={rows} />)}</div>
        <SampleHistory rows={rows} />
      </> : query.isPending ? <p className="muted" role="status">Loading host performance…</p>
        : !query.isError && <p className="muted" role="status">No samples yet. Waiting for the daemon’s next reading.</p>}
    </div>
  );
}
