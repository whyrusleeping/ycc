import { timestampMs } from "@bufbuild/protobuf/wkt";
import type { HostPerformanceSample } from "../../gen/ycc/v1/ycc_pb";

export const SAMPLE_MS = 10_000;
export const HOUR_MS = 60 * 60_000;
export type Metric = "cpu" | "memory" | "gpu";
export interface Reading {
  time: number;
  cpu?: number;
  gpu?: number;
  memory?: number;
  total?: number;
}

function percent(value?: number) {
  return value !== undefined && value >= 0 && value <= 100 ? value : undefined;
}

/** Keep the daemon clock as the time base, even when the browser's clock differs. */
export function history(samples: readonly HostPerformanceSample[]): Reading[] {
  const rows = samples.flatMap((s) => s.timestamp ? [{
    time: timestampMs(s.timestamp),
    cpu: percent(s.cpuPercent),
    gpu: percent(s.gpuPercent),
    memory: s.memoryUsedBytes === undefined ? undefined : Number(s.memoryUsedBytes),
    total: s.memoryTotalBytes === undefined ? undefined : Number(s.memoryTotalBytes),
  }] : []);
  const end = rows.at(-1)?.time;
  return end === undefined ? [] : rows.filter((r) => r.time >= end - HOUR_MS);
}

/** Contiguous reported points only. Allow jitter, but break across a missed tick. */
export function segments(rows: readonly Reading[], metric: Metric): { time: number; value: number }[][] {
  const runs: { time: number; value: number }[][] = [];
  let previous: number | undefined;
  for (const row of rows) {
    const value = row[metric];
    if (value === undefined) {
      previous = undefined;
      continue;
    }
    if (previous === undefined || row.time - previous > SAMPLE_MS * 1.5) runs.push([]);
    runs[runs.length - 1].push({ time: row.time, value });
    previous = row.time;
  }
  return runs;
}

const units = ["B", "KiB", "MiB", "GiB", "TiB", "PiB", "EiB"];
const number = new Intl.NumberFormat(undefined, { maximumFractionDigits: 1 });
export function formatValue(metric: Metric, value?: number): string {
  if (value === undefined) return "Unavailable";
  if (metric !== "memory") return `${number.format(value)}%`;
  let unit = 0;
  while (value >= 1024 && unit < units.length - 1) {
    value /= 1024;
    unit++;
  }
  return `${number.format(value)} ${units[unit]}`;
}
