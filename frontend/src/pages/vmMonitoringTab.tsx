import { useQuery } from "@tanstack/react-query";
import { useLayoutEffect, useRef, useState } from "react";
import type { KeyboardEvent, PointerEvent } from "react";
import { api } from "../api";
import type { StorageRange, UsagePoint, UsageRange, VirtualMachine } from "../api";
import { keys, untilLost } from "../app/queries";
import { fill, formatBytes, formatDay, formatRate, formatTime } from "../format";
import { useI18n } from "../i18n";
import type { Language, Messages } from "../i18n";
import { Alert, Card, Empty, Segmented, Spinner } from "../ui";
import { StaleAlert } from "./listParts";

// A step of what is charted, with a value or null for each measure of its charts.
type Point = Pick<UsagePoint, "at" | "state">;
type Usage = { from: string; to: string; stepSeconds: number; points: Point[] };
type Line = { measure: string; name: string; format: (value: number) => string };
// max is the top of the scale; without one it follows the values. of says how much there is, beside the latest value.
// marks are values drawn as lines across it. rest names what is left up to max, told beside each value.
export type Chart = { title: string; lines: Line[]; max?: number; tick: (value: number) => string; of?: string; silent?: string; marks?: Array<{ value: number; label: string; error?: boolean }>; rest?: string };

function chartsOf(vm: VirtualMachine, t: Messages): Chart[] {
  const percent = (value: number) => `${Math.round(value)}%`;
  return [
    { title: "CPU", max: 100, tick: percent, of: fill(t.usageOf, { total: `${vm.cpu} vCPU` }), lines: [{ measure: "cpuPercent", name: "CPU", format: percent }] },
    {
      title: t.usageMemory, max: vm.memoryBytes, tick: formatBytes, of: fill(t.usageOf, { total: formatBytes(vm.memoryBytes) }), silent: t.usageNoMemory,
      lines: [{ measure: "memoryBytes", name: t.usageMemory, format: formatBytes }],
    },
    {
      title: t.usageDisk, tick: formatRate,
      lines: [{ measure: "diskRead", name: t.usageRead, format: formatRate }, { measure: "diskWritten", name: t.usageWritten, format: formatRate }],
    },
    {
      title: t.usageNetwork, tick: formatRate,
      lines: [{ measure: "netReceived", name: t.usageReceived, format: formatRate }, { measure: "netSent", name: t.usageSent, format: formatRate }],
    },
  ];
}

const valueOf = (point: Point, measure: string) => (point as unknown as Record<string, number | null | undefined>)[measure] ?? null;

// MonitoringTab shows what a VM used.
export function MonitoringTab({ projectId, vm }: { projectId: string; vm: VirtualMachine }) {
  const { t } = useI18n();
  return (
    <UsageCharts
      // One made anew under the same name is another VM.
      queryKey={[...keys.vm(projectId, vm.id), "usage", vm.createdAt]}
      load={(range, signal) => api.vmUsage(projectId, vm.id, range, signal)}
      charts={() => chartsOf(vm, t)}
      off={t.usageOff}
    />
  );
}

type UsageChartsProps<T, R> = {
  queryKey: readonly unknown[];
  ranges?: readonly R[];
  load: (range: R, signal: AbortSignal) => Promise<T>;
  charts: (data?: T) => Chart[];
  off: string; // what the state "off" is called
};

// UsageCharts shows what something used. While it was off, and where nobody could read it, there is a gap that says so, never 0.
export function UsageCharts<T extends Usage, R extends StorageRange = UsageRange>({ queryKey, ranges = ["1h", "24h"] as R[], load, charts: chartsFor, off }: UsageChartsProps<T, R>) {
  const { t, errorText } = useI18n();
  const [range, setRange] = useState<R>(ranges[0]);
  const [view, setView] = useState<"chart" | "table">("chart");
  // The step under the pointer, by its time: the four charts share it, and it stays in place when newer ones come.
  const [picked, setPicked] = useState<string>();
  const usage = useQuery({
    queryKey: [...queryKey, range],
    queryFn: ({ signal }) => load(range, signal),
    refetchInterval: untilLost<T>(60000),
  });
  const data = usage.data;
  const points: Point[] = data?.points ?? [];
  const charts = chartsFor(data);
  const seen = (state: UsagePoint["state"]) => view === "chart" && points.some((point) => point.state === state);

  return (
    <div className="stack">
      <div className="vm-usage-top">
        <div className="vm-usage-options">
          <Segmented<R>
            name="usage-range"
            label={t.usageRange}
            value={range}
            onChange={(next) => {
              setRange(next);
              setPicked(undefined);
            }}
            options={ranges.map((value) => ({ value, label: { "1h": t.usageHour, "24h": t.usageDay, "7d": t.usageWeek }[value as StorageRange] }))}
          />
          {seen("off") && <span className="vm-usage-key"><i className="vm-usage-off" />{off}</span>}
          {seen("unread") && <span className="vm-usage-key"><i className="vm-usage-unread" />{t.statusUnknown}</span>}
        </div>
        <Segmented<"chart" | "table">
          name="usage-view"
          label={t.usageView}
          value={view}
          onChange={setView}
          options={[
            { value: "chart", label: t.usageChart },
            { value: "table", label: t.usageTable },
          ]}
        />
      </div>
      <StaleAlert query={usage} />
      {!data ? (
        usage.isError ? <Alert tone="error">{errorText(usage.error)}</Alert> : <Empty title={<Spinner label={t.loading} />} />
      ) : points.length === 0 ? (
        <Card><Empty title={t.usageNone} /></Card>
      ) : view === "table" ? (
        <UsageTable charts={charts} points={points} stepSeconds={data.stepSeconds} off={off} />
      ) : (
        <div className="vm-usage-grid" onPointerLeave={() => setPicked(undefined)}>
          {charts.map((chart) => (
            <UsageCard key={chart.title} chart={chart} from={Date.parse(data.from)} to={Date.parse(data.to)} step={data.stepSeconds * 1000}
              points={points} picked={picked} onPick={setPicked} off={off} />
          ))}
        </div>
      )}
    </div>
  );
}

function stateText(state: UsagePoint["state"], off: string, t: Messages) {
  return state === "off" ? off : t.statusUnknown;
}

// when names a step: a minute by its time, a longer one from when to when. A step of a range of days has its day too.
function when(at: string, step: number, language: Language) {
  const start = `${step > 5 * 60000 ? `${formatDay(at, language)} ` : ""}${formatTime(at, language)}`;
  return step <= 60000 ? start : `${start} ~ ${formatTime(new Date(Date.parse(at) + step).toISOString(), language)}`;
}

function UsageTable({ charts, points, stepSeconds, off }: { charts: Chart[]; points: Point[]; stepSeconds: number; off: string }) {
  const { t, language } = useI18n();
  const lines = charts.flatMap((chart) => chart.lines.map((line) => ({
    ...line, rest: undefined as number | undefined, label: chart.lines.length > 1 ? `${chart.title} ${line.name}` : chart.title,
  })).concat(chart.rest && chart.max ? chart.lines.map((line) => ({ ...line, rest: chart.max, label: chart.rest! })) : []));
  return (
    <Card flush>
      <div className="table-wrap vm-usage-table" tabIndex={0} role="region" aria-label={t.usageTable}>
        <table className="table">
          <thead>
            <tr>
              <th>{t.usageTime}</th>
              {lines.map((line) => <th key={line.label} className="num">{line.label}</th>)}
            </tr>
          </thead>
          <tbody>
            {[...points].reverse().map((point) => (
              <tr key={point.at}>
                <td>{when(point.at, stepSeconds * 1000, language)}</td>
                {point.state === "ok" ? (
                  lines.map(({ measure, format, rest, label }) => {
                    const value = valueOf(point, measure);
                    return <td key={label} className="num">{value === null ? "—" : format(rest === undefined ? value : Math.max(0, rest - value))}</td>;
                  })
                ) : (
                  <td colSpan={lines.length} className="muted">{stateText(point.state, off, t)}</td>
                )}
              </tr>
            ))}
          </tbody>
        </table>
      </div>
    </Card>
  );
}

function LineKey({ second }: { second: boolean }) {
  return (
    <svg width="22" height="8" aria-hidden>
      <line className={second ? "vm-usage-line is-second" : "vm-usage-line"} x1="0" x2="22" y1="4" y2="4" />
    </svg>
  );
}

const HEIGHT = 190;
const LEFT = 72;
const RIGHT = 10;
const TOP = 10;
const BOTTOM = 24;

// scaleTop is the round number at or above the highest value: 1, 2 or 5 times a power of ten of KiB, MiB or GiB.
function scaleTop(highest: number) {
  for (let unit = 1024; ; unit *= 1024) {
    for (const n of [1, 2, 5, 10, 20, 50, 100, 200, 500]) {
      if (n * unit >= highest && n * unit >= 10 * 1024) {
        return n * unit;
      }
    }
  }
}

type CardProps = { chart: Chart; from: number; to: number; step: number; points: Point[]; picked?: string; onPick: (at?: string) => void; off: string };

function UsageCard({ chart, from, to, step, points, picked, onPick, off }: CardProps) {
  const { t, language } = useI18n();
  const box = useRef<HTMLDivElement>(null);
  const [width, setWidth] = useState(560);
  const last = points[points.length - 1];
  const { lines } = chart;
  const untold = chart.silent && points.some((point) => point.state === "ok") && lines.every((line) => points.every((point) => valueOf(point, line.measure) === null));
  useLayoutEffect(() => {
    const element = box.current;
    if (!element) {
      return;
    }
    const measure = () => setWidth(Math.max(240, element.clientWidth));
    measure();
    const observer = new ResizeObserver(measure);
    observer.observe(element);
    return () => observer.disconnect();
  }, [untold]);

  const max = chart.max ?? scaleTop(Math.max(...points.flatMap((point) => lines.map((line) => valueOf(point, line.measure) ?? 0))));
  const right = chart.marks ? 44 : RIGHT;
  const xAt = (time: number) => LEFT + ((width - LEFT - right) * (time - from)) / (to - from);
  const x = (point: Point) => xAt(Date.parse(point.at) + step / 2);
  const bottom = HEIGHT - BOTTOM;
  const y = (value: number) => TOP + (bottom - TOP) * (1 - Math.min(value, max) / max);
  const pickedIndex = points.findIndex((point) => point.at === picked);
  const shown = points[pickedIndex];

  // Each stretch that is not known gets one area; a measure that alone is missing in a known step is only a gap in its line.
  const gaps: Array<{ state: UsagePoint["state"]; start: number; end: number }> = [];
  for (const point of points) {
    const start = Date.parse(point.at);
    const before = gaps[gaps.length - 1];
    if (point.state !== "ok") {
      if (before && before.state === point.state && before.end === start) {
        before.end = start + step;
      } else {
        gaps.push({ state: point.state, start, end: start + step });
      }
    }
  }
  const path = (measure: string) =>
    points.map((point, i) => {
      const value = valueOf(point, measure);
      if (value === null) {
        return "";
      }
      const alone = (i === 0 || valueOf(points[i - 1], measure) === null);
      // A single known step between gaps would be a line without length: it gets a short one.
      if (alone && (i === points.length - 1 || valueOf(points[i + 1], measure) === null)) {
        return `M${(x(point) - 2).toFixed(1)} ${y(value).toFixed(1)}h4`;
      }
      return `${alone ? "M" : "L"}${x(point).toFixed(1)} ${y(value).toFixed(1)}`;
    }).join("");

  const point = (event: PointerEvent<SVGSVGElement>) => {
    const time = from + ((event.clientX - event.currentTarget.getBoundingClientRect().left - LEFT) / (width - LEFT - right)) * (to - from);
    const index = Math.floor((time - Date.parse(points[0].at)) / step);
    onPick(points[Math.max(0, Math.min(points.length - 1, index))].at);
  };
  const move = (event: KeyboardEvent) => {
    const by = { ArrowLeft: -1, ArrowRight: 1 }[event.key];
    if (by) {
      event.preventDefault();
      const next = pickedIndex < 0 ? points.length - 1 : pickedIndex + by;
      onPick(points[Math.max(0, Math.min(points.length - 1, next))].at);
    } else if (event.key === "Escape") {
      onPick(undefined);
    }
  };

  return (
    <Card title={chart.title}>
      <div className="vm-usage-legend">
        {lines.map((line, i) => {
          const value = valueOf(last, line.measure);
          const note = lines.length > 1 ? line.name : last.state !== "ok" ? stateText(last.state, off, t) : value === null ? "" : chart.of;
          return (
            <span key={line.measure} className="vm-usage-now">
              {lines.length > 1 && <LineKey second={i > 0} />}
              <strong>{value === null ? "—" : line.format(value)}</strong>
              <small>{note}</small>
            </span>
          );
        })}
      </div>
      {untold ? (
        <div className="vm-usage-silent">{chart.silent}</div>
      ) : (
        <div className="vm-usage-plot" ref={box}>
          <svg width={width} height={HEIGHT} role="img" tabIndex={0} aria-label={fill(t.usageChartLabel, { title: chart.title })}
            onPointerMove={point} onPointerDown={point} onKeyDown={move} onBlur={() => onPick(undefined)}>
            {[0, max / 2, max].map((value) => (
              <g key={value}>
                <line className="vm-usage-grid-line" x1={LEFT} x2={width - right} y1={y(value)} y2={y(value)} />
                <text x={LEFT - 8} y={y(value) + 4} textAnchor="end">{chart.tick(value)}</text>
              </g>
            ))}
            {(width < 380 ? [0, 2, 4] : [0, 1, 2, 3, 4]).map((n) => {
              const time = from + ((to - from) * n) / 4;
              return (
                <text key={n} x={xAt(time)} y={HEIGHT - 6} textAnchor={n === 0 ? "start" : n === 4 ? "end" : "middle"}>
                  {(to - from > 24 * 3600000 ? formatDay : formatTime)(new Date(time).toISOString(), language)}
                </text>
              );
            })}
            {chart.marks?.map((mark) => (
              <g key={mark.label}>
                <line className={mark.error ? "vm-usage-mark is-error" : "vm-usage-mark"} x1={LEFT} x2={width - right} y1={y(mark.value)} y2={y(mark.value)} />
                <text x={width - right + 8} y={y(mark.value) + 4}>{mark.label}</text>
              </g>
            ))}
            {gaps.map((gap) => {
              const start = xAt(gap.start);
              const size = xAt(gap.end) - start;
              return (
                <g key={gap.start} data-gap={gap.state}>
                  {gap.state === "off" ? (
                    <rect className="vm-usage-off" x={start} y={TOP} width={size} height={bottom - TOP} />
                  ) : (
                    <Hatch x={start} width={size} />
                  )}
                  {size > 70 && <text x={start + size / 2} y={(TOP + bottom) / 2 + 4} textAnchor="middle">{stateText(gap.state, off, t)}</text>}
                </g>
              );
            })}
            {lines.map((line, i) => <path key={line.measure} className={i ? "vm-usage-line is-second" : "vm-usage-line"} d={path(line.measure)} />)}
            {shown && <line className="vm-usage-cursor" x1={x(shown)} x2={x(shown)} y1={TOP} y2={bottom} />}
            {shown && lines.map((line, i) => {
              const value = valueOf(shown, line.measure);
              return value !== null && <circle key={line.measure} className={i ? "vm-usage-dot is-second" : "vm-usage-dot"} cx={x(shown)} cy={y(value)} r="4" />;
            })}
          </svg>
          {shown && (
            <div className="vm-usage-tip" role="status" style={x(shown) > width * 0.6 ? { right: width - x(shown) + 10 } : { left: x(shown) + 10 }}>
              <div className="muted">{when(shown.at, step, language)}{step > 60000 && ` ${t.usageAverage}`}</div>
              {shown.state !== "ok" ? (
                <div>{stateText(shown.state, off, t)}</div>
              ) : (
                lines.map((line, i) => {
                  const value = valueOf(shown, line.measure);
                  return (
                    <div key={line.measure}>
                      {lines.length > 1 && <LineKey second={i > 0} />}
                      <strong>{value === null ? t.statusUnknown : line.format(value)}</strong>
                      {lines.length > 1 && line.name}
                      {chart.rest && chart.max && value !== null && <div>{`${chart.rest} ${line.format(Math.max(0, chart.max - value))}`}</div>}
                    </div>
                  );
                })
              )}
            </div>
          )}
        </div>
      )}
    </Card>
  );
}

// Hatch fills an area with slanted lines, so that it is told from a plain one without its colour.
function Hatch({ x, width }: { x: number; width: number }) {
  const height = HEIGHT - BOTTOM - TOP;
  let lines = "";
  for (let start = -height; start < width; start += 8) {
    const [a, b] = [Math.max(0, start), Math.min(width, start + height)];
    lines += `M${(x + a).toFixed(1)} ${(TOP + height - (a - start)).toFixed(1)}L${(x + b).toFixed(1)} ${(TOP + height - (b - start)).toFixed(1)}`;
  }
  return <path className="vm-usage-unread" d={lines} />;
}
