import { useState } from 'react';
import type { TranslationStrings } from '../i18n';
import type { ActivityModelRank, ActivityRequestRecord } from '../types';
import {
  formatCompactNumber,
  formatCostUsd,
  formatLatencyMs,
  formatNumber,
} from '../lib/format';
import { canonicalizeProvider, getProviderDisplayName } from '../lib/providers';
import { ProviderIcon } from './ProviderIcon';

interface VolumeTimelineChartProps {
  records: ActivityRequestRecord[];
  t: TranslationStrings;
}

type VolumeMetric = 'requests' | 'tokens' | 'spend';

interface TimeBucket {
  key: string;
  label: string;
  fullLabel: string;
  requests: number;
  tokens: number;
  spend: number;
}

function buildTimeBuckets(records: ActivityRequestRecord[]): TimeBucket[] {
  const dated = records
    .map((r) => ({ rec: r, ms: Date.parse(r.timestamp) }))
    .filter((item) => Number.isFinite(item.ms))
    .sort((a, b) => a.ms - b.ms);

  if (dated.length === 0) return [];

  const minMs = dated[0].ms;
  const maxMs = dated[dated.length - 1].ms;
  const spanMs = Math.max(0, maxMs - minMs);

  let bucketMode: 'minute' | 'hour' | 'day' = 'hour';
  if (spanMs > 48 * 3600 * 1000) {
    bucketMode = 'day';
  } else if (spanMs < 90 * 60 * 1000) {
    bucketMode = 'minute';
  }

  const map = new Map<string, TimeBucket>();
  for (const { rec, ms } of dated) {
    const d = new Date(ms);
    let key = '';
    let label = '';
    let fullLabel = '';

    if (bucketMode === 'day') {
      const y = d.getFullYear();
      const m = String(d.getMonth() + 1).padStart(2, '0');
      const day = String(d.getDate()).padStart(2, '0');
      key = `${y}-${m}-${day}`;
      label = `${m}/${day}`;
      fullLabel = key;
    } else if (bucketMode === 'hour') {
      const m = String(d.getMonth() + 1).padStart(2, '0');
      const day = String(d.getDate()).padStart(2, '0');
      const hr = String(d.getHours()).padStart(2, '0');
      key = `${d.getFullYear()}-${m}-${day} ${hr}:00`;
      label = `${hr}:00`;
      fullLabel = `${m}/${day} ${hr}:00`;
    } else {
      const hr = String(d.getHours()).padStart(2, '0');
      const min = String(d.getMinutes()).padStart(2, '0');
      key = `${d.toDateString()} ${hr}:${min}`;
      label = `${hr}:${min}`;
      fullLabel = `${hr}:${min}`;
    }

    const existing = map.get(key) ?? {
      key,
      label,
      fullLabel,
      requests: 0,
      tokens: 0,
      spend: 0,
    };
    existing.requests += 1;
    existing.tokens += rec.totalTokens;
    existing.spend += rec.costUsd;
    map.set(key, existing);
  }

  return Array.from(map.values()).slice(-20);
}

export function VolumeTimelineChart({ records, t }: VolumeTimelineChartProps) {
  const [metric, setMetric] = useState<VolumeMetric>('requests');
  const [hoveredIdx, setHoveredIdx] = useState<number | null>(null);

  const buckets = buildTimeBuckets(records);
  if (buckets.length === 0) return null;

  const getValue = (b: TimeBucket) =>
    metric === 'requests' ? b.requests : metric === 'tokens' ? b.tokens : b.spend;

  const maxVal = Math.max(...buckets.map(getValue), 0.0001);
  const svgW = 560;
  const svgH = 178;
  const padLeft = 42;
  const padRight = 12;
  const padTop = 14;
  const padBottom = 26;
  const plotW = svgW - padLeft - padRight;
  const plotH = svgH - padTop - padBottom;
  const slotW = plotW / Math.max(buckets.length, 1);
  const barW = Math.min(30, Math.max(8, slotW * 0.58));

  const activeBucket = hoveredIdx !== null ? buckets[hoveredIdx] : null;
  const labelStride = buckets.length > 10 ? 3 : buckets.length > 6 ? 2 : 1;

  const formatAxisVal = (val: number) => {
    if (metric === 'spend') return formatCostUsd(val);
    if (metric === 'tokens') return formatCompactNumber(val);
    return formatNumber(val);
  };

  return (
    <div className="analytics-card">
      <div className="analytics-card__head">
        <div>
          <h2 className="analytics-card__title">{t.activity.chartVolumeTitle}</h2>
          {activeBucket ? (
            <div className="analytics-tooltip-inline mono">
              <span>{activeBucket.fullLabel}</span>
              <span className="msg-telemetry__sep">·</span>
              <span>
                {formatNumber(activeBucket.requests)} {t.activity.metricRequests}
              </span>
              <span className="msg-telemetry__sep">·</span>
              <span>
                {formatCompactNumber(activeBucket.tokens)} {t.activity.metricTokens}
              </span>
              <span className="msg-telemetry__sep">·</span>
              <span>{formatCostUsd(activeBucket.spend)}</span>
            </div>
          ) : (
            <div className="analytics-card__sub mono">
              {buckets[0].fullLabel} to {buckets[buckets.length - 1].fullLabel}
            </div>
          )}
        </div>

        <div className="segmented" role="group" aria-label={t.activity.chartVolumeTitle}>
          <button
            type="button"
            className={
              metric === 'requests' ? 'segmented__btn segmented__btn--active' : 'segmented__btn'
            }
            onClick={() => setMetric('requests')}
          >
            {t.activity.metricRequests}
          </button>
          <button
            type="button"
            className={
              metric === 'tokens' ? 'segmented__btn segmented__btn--active' : 'segmented__btn'
            }
            onClick={() => setMetric('tokens')}
          >
            {t.activity.metricTokens}
          </button>
          <button
            type="button"
            className={
              metric === 'spend' ? 'segmented__btn segmented__btn--active' : 'segmented__btn'
            }
            onClick={() => setMetric('spend')}
          >
            {t.activity.metricSpend}
          </button>
        </div>
      </div>

      <div className="chart-svg-wrap">
        <svg
          viewBox={`0 0 ${svgW} ${svgH}`}
          className="chart-svg"
          role="img"
          aria-label={t.activity.chartVolumeTitle}
        >
          {/* Horizontal hairlines & y-axis ticks */}
          {[0, 0.5, 1].map((ratio) => {
            const y = padTop + plotH * (1 - ratio);
            const val = maxVal * ratio;
            return (
              <g key={ratio}>
                <line
                  x1={padLeft}
                  y1={y}
                  x2={svgW - padRight}
                  y2={y}
                  className="chart-grid-line"
                />
                <text x={padLeft - 6} y={y + 3} textAnchor="end" className="chart-axis-text">
                  {ratio === 0 ? '0' : formatAxisVal(val)}
                </text>
              </g>
            );
          })}

          {/* Interactive bars */}
          {buckets.map((bucket, idx) => {
            const val = getValue(bucket);
            const barH = Math.max(3, (val / maxVal) * plotH);
            const cx = padLeft + idx * slotW + slotW / 2;
            const x = cx - barW / 2;
            const y = padTop + plotH - barH;
            const isHovered = hoveredIdx === idx;
            return (
              <g
                key={bucket.key}
                className="chart-bar-group"
                onMouseEnter={() => setHoveredIdx(idx)}
                onMouseLeave={() => setHoveredIdx(null)}
              >
                <rect
                  x={padLeft + idx * slotW}
                  y={padTop}
                  width={slotW}
                  height={plotH}
                  className={isHovered ? 'chart-hit-area chart-hit-area--active' : 'chart-hit-area'}
                />
                <rect
                  x={x}
                  y={y}
                  width={barW}
                  height={barH}
                  rx="3"
                  className={isHovered ? 'chart-bar chart-bar--active' : 'chart-bar'}
                />
                {(idx % labelStride === 0 || idx === buckets.length - 1) && (
                  <text
                    x={cx}
                    y={svgH - 8}
                    textAnchor="middle"
                    className="chart-axis-text"
                  >
                    {bucket.label}
                  </text>
                )}
              </g>
            );
          })}
        </svg>
      </div>
    </div>
  );
}

interface MarketShareChartProps {
  rankings: ActivityModelRank[];
  highlightedModel: string | null;
  onHighlightModel: (model: string | null) => void;
  t: TranslationStrings;
}

const SERIES_CLASSES = [
  'chart-series-1',
  'chart-series-2',
  'chart-series-3',
  'chart-series-4',
  'chart-series-5',
  'chart-series-6',
];

export function MarketShareChart({
  rankings,
  highlightedModel,
  onHighlightModel,
  t,
}: MarketShareChartProps) {
  if (rankings.length === 0) return null;

  const totalRequests = rankings.reduce((sum, r) => sum + r.requests, 0);
  if (totalRequests <= 0) return null;

  const topFive = rankings.slice(0, 5);
  const rest = rankings.slice(5);
  const restRequests = rest.reduce((sum, r) => sum + r.requests, 0);

  const slices = [
    ...topFive.map((item, idx) => ({
      id: item.model,
      label: item.model,
      provider: item.provider,
      requests: item.requests,
      pct: (item.requests / totalRequests) * 100,
      seriesClass: SERIES_CLASSES[idx % SERIES_CLASSES.length],
    })),
    ...(restRequests > 0
      ? [
          {
            id: '__other__',
            label: `${t.activity.otherModels} (${rest.length})`,
            provider: 'ogem',
            requests: restRequests,
            pct: (restRequests / totalRequests) * 100,
            seriesClass: SERIES_CLASSES[5],
          },
        ]
      : []),
  ];

  return (
    <div className="analytics-card">
      <div className="analytics-card__head">
        <h2 className="analytics-card__title">{t.activity.chartShareTitle}</h2>
        <span className="analytics-card__sub mono">
          {formatNumber(totalRequests)} {t.activity.metricRequests}
        </span>
      </div>

      <div className="stacked-share-bar" role="img" aria-label={t.activity.chartShareTitle}>
        {slices.map((slice) => {
          const isDimmed = highlightedModel !== null && highlightedModel !== slice.id;
          return (
            <button
              key={slice.id}
              type="button"
              className={`stacked-share-segment ${slice.seriesClass}${isDimmed ? ' is-dimmed' : ''}`}
              style={{ width: `${Math.max(slice.pct, 2)}%` }}
              title={`${slice.label}: ${slice.pct.toFixed(1)}% (${formatNumber(slice.requests)})`}
              onMouseEnter={() => onHighlightModel(slice.id)}
              onMouseLeave={() => onHighlightModel(null)}
            />
          );
        })}
      </div>

      <div className="share-legend">
        {slices.map((slice) => {
          const isActive = highlightedModel === slice.id;
          return (
            <div
              key={slice.id}
              className={isActive ? 'share-legend__item share-legend__item--active' : 'share-legend__item'}
              onMouseEnter={() => onHighlightModel(slice.id)}
              onMouseLeave={() => onHighlightModel(null)}
            >
              <span className="share-legend__left">
                <span className={`share-legend__swatch ${slice.seriesClass}`} aria-hidden="true" />
                {slice.id !== '__other__' && (
                  <ProviderIcon
                    provider={slice.id.includes('/') ? slice.id.split('/')[0] : slice.provider || slice.id}
                    size={13}
                  />
                )}
                <span className="share-legend__label mono">{slice.label}</span>
              </span>
              <span className="share-legend__pct mono tabular">{slice.pct.toFixed(1)}%</span>
            </div>
          );
        })}
      </div>
    </div>
  );
}

interface ProviderComparisonChartProps {
  records: ActivityRequestRecord[];
  rankings: ActivityModelRank[];
  t: TranslationStrings;
}

export function ProviderComparisonChart({
  records,
  rankings,
  t,
}: ProviderComparisonChartProps) {
  const byProv = new Map<
    string,
    { canonical: string; requests: number; spend: number; latencySum: number; latencyCount: number }
  >();

  if (records.length > 0) {
    for (const r of records) {
      const canonical = canonicalizeProvider(r.provider || r.model.split('/')[0]);
      const entry = byProv.get(canonical) ?? {
        canonical,
        requests: 0,
        spend: 0,
        latencySum: 0,
        latencyCount: 0,
      };
      entry.requests += 1;
      entry.spend += r.costUsd;
      if (r.latencyMs > 0) {
        entry.latencySum += r.latencyMs;
        entry.latencyCount += 1;
      }
      byProv.set(canonical, entry);
    }
  } else {
    for (const r of rankings) {
      const canonical = canonicalizeProvider(r.provider || r.model.split('/')[0]);
      const entry = byProv.get(canonical) ?? {
        canonical,
        requests: 0,
        spend: 0,
        latencySum: 0,
        latencyCount: 0,
      };
      entry.requests += r.requests;
      entry.spend += r.costUsd;
      if (r.avgLatencyMs > 0) {
        entry.latencySum += r.avgLatencyMs * r.requests;
        entry.latencyCount += r.requests;
      }
      byProv.set(canonical, entry);
    }
  }

  const rows = Array.from(byProv.values())
    .map((entry) => ({
      canonical: entry.canonical,
      requests: entry.requests,
      spend: entry.spend,
      avgLatency: entry.latencyCount > 0 ? entry.latencySum / entry.latencyCount : 0,
    }))
    .sort((a, b) => b.requests - a.requests || b.spend - a.spend)
    .slice(0, 6);

  if (rows.length === 0) return null;

  const maxLatency = Math.max(...rows.map((r) => r.avgLatency), 1);
  const maxSpend = Math.max(...rows.map((r) => r.spend), 0.0001);

  return (
    <div className="analytics-card">
      <div className="analytics-card__head">
        <h2 className="analytics-card__title">{t.activity.chartProvidersTitle}</h2>
        <span className="analytics-card__sub mono">
          {rows.length} {t.nav.providers}
        </span>
      </div>

      <div className="prov-compare-list">
        {rows.map((row) => {
          const latPct = row.avgLatency > 0 ? Math.max(4, (row.avgLatency / maxLatency) * 100) : 0;
          const spendPct = row.spend > 0 ? Math.max(4, (row.spend / maxSpend) * 100) : 0;
          return (
            <div key={row.canonical} className="prov-compare-row">
              <div className="prov-compare-row__head">
                <span className="inline-icon-label">
                  <ProviderIcon provider={row.canonical} size={15} />
                  <span className="prov-compare-row__name">
                    {getProviderDisplayName(row.canonical)}
                  </span>
                </span>
                <span className="prov-compare-row__stats mono tabular">
                  <span>{formatLatencyMs(row.avgLatency || null)}</span>
                  <span className="msg-telemetry__sep">·</span>
                  <span>{formatCostUsd(row.spend)}</span>
                  <span className="msg-telemetry__sep">·</span>
                  <span>{formatNumber(row.requests)} req</span>
                </span>
              </div>

              <div className="prov-compare-bars">
                <div className="prov-bar-track" title={`Avg latency: ${formatLatencyMs(row.avgLatency || null)}`}>
                  <div className="prov-bar-fill prov-bar-fill--latency" style={{ width: `${latPct}%` }} />
                </div>
                <div className="prov-bar-track" title={`Spend: ${formatCostUsd(row.spend)}`}>
                  <div className="prov-bar-fill prov-bar-fill--spend" style={{ width: `${spendPct}%` }} />
                </div>
              </div>
            </div>
          );
        })}
      </div>
    </div>
  );
}
