import { useState } from 'react';
import {
  Check,
  Columns2,
  Copy,
  LayoutGrid,
  List,
  MessageSquare,
  RotateCcw,
  Search,
  SlidersHorizontal,
  X,
} from 'lucide-react';
import type { TranslationStrings } from '../i18n';
import type { NormalizedModel } from '../types';
import { formatContext, formatPricePer1M, isChatModel } from '../lib/format';
import { getProviderDisplayName } from '../lib/providers';
import { ProviderIcon } from '../components/ProviderIcon';

interface ModelsViewProps {
  models: NormalizedModel[];
  loading: boolean;
  error: string | null;
  t: TranslationStrings;
  onInspectModel: (model: NormalizedModel) => void;
  onOpenInChat: (modelId: string) => void;
  onOpenCompareBatch: (modelIds: string[]) => void;
}

type SortKey = 'name-asc' | 'price-asc' | 'price-desc' | 'context-desc';
type LayoutMode = 'list' | 'grid';
type ContextFilter = 0 | 128_000 | 200_000 | 1_000_000;
type PriceFilter = 'any' | 'free' | '0.5' | '2' | '5';

export function ModelsView({
  models,
  loading,
  error,
  t,
  onInspectModel,
  onOpenInChat,
  onOpenCompareBatch,
}: ModelsViewProps) {
  const [search, setSearch] = useState('');
  const [selectedProvider, setSelectedProvider] = useState<string>('all');
  const [modText, setModText] = useState(false);
  const [modImage, setModImage] = useState(false);
  const [modAudio, setModAudio] = useState(false);
  const [minContext, setMinContext] = useState<ContextFilter>(0);
  const [priceBand, setPriceBand] = useState<PriceFilter>('any');
  const [filterVision, setFilterVision] = useState(false);
  const [filterTools, setFilterTools] = useState(false);
  const [filterReasoning, setFilterReasoning] = useState(false);
  const [sortBy, setSortBy] = useState<SortKey>('name-asc');
  const [layout, setLayout] = useState<LayoutMode>('list');
  const [copiedId, setCopiedId] = useState<string | null>(null);
  const [compareIds, setCompareIds] = useState<string[]>([]);
  const [mobileFiltersOpen, setMobileFiltersOpen] = useState(false);

  // Models per provider the gateway routes them to, as on the Providers page.
  // The maker (Anthropic for anthropic/claude-sonnet-5-5) is not a provider here.
  const providerCountsMap = new Map<string, number>();
  let imageModCount = 0;
  let audioModCount = 0;
  for (const m of models) {
    providerCountsMap.set(m.routeProvider, (providerCountsMap.get(m.routeProvider) ?? 0) + 1);
    if (m.hasVision) imageModCount += 1;
    if (m.hasAudio) audioModCount += 1;
  }

  const canonicalProviders = Array.from(providerCountsMap.entries()).sort(
    (a, b) => b[1] - a[1] || a[0].localeCompare(b[0]),
  );

  const trimmed = search.trim().toLowerCase();

  const filtered = models
    .filter((m) => {
      if (selectedProvider !== 'all' && m.routeProvider !== selectedProvider) return false;
      if (modText && !m.inputModalities.some((x) => x.toLowerCase().includes('text'))) return false;
      if (modImage && !m.hasVision) return false;
      if (modAudio && !m.hasAudio) return false;
      if (minContext > 0 && m.contextLength < minContext) return false;
      if (priceBand === 'free' && !m.isFree) return false;
      if (priceBand === '0.5' && (!m.hasPricing || m.inputPricePer1M > 0.5)) return false;
      if (priceBand === '2' && (!m.hasPricing || m.inputPricePer1M > 2)) return false;
      if (priceBand === '5' && (!m.hasPricing || m.inputPricePer1M > 5)) return false;
      if (filterVision && !m.hasVision) return false;
      if (filterTools && !m.hasTools) return false;
      if (filterReasoning && !m.hasReasoning) return false;
      if (trimmed) {
        return (
          m.id.toLowerCase().includes(trimmed) ||
          m.name.toLowerCase().includes(trimmed) ||
          m.provider.toLowerCase().includes(trimmed) ||
          m.canonicalProvider.toLowerCase().includes(trimmed) ||
          getProviderDisplayName(m.canonicalProvider).toLowerCase().includes(trimmed) ||
          getProviderDisplayName(m.routeProvider).toLowerCase().includes(trimmed)
        );
      }
      return true;
    })
    .sort((a, b) => {
      if (sortBy === 'price-asc') {
        const aP = a.hasPricing ? a.inputPricePer1M + a.outputPricePer1M : Number.POSITIVE_INFINITY;
        const bP = b.hasPricing ? b.inputPricePer1M + b.outputPricePer1M : Number.POSITIVE_INFINITY;
        return aP - bP || a.id.localeCompare(b.id);
      }
      if (sortBy === 'price-desc') {
        const aP = a.hasPricing ? a.inputPricePer1M + a.outputPricePer1M : -1;
        const bP = b.hasPricing ? b.inputPricePer1M + b.outputPricePer1M : -1;
        return bP - aP || a.id.localeCompare(b.id);
      }
      if (sortBy === 'context-desc') {
        return b.contextLength - a.contextLength || a.id.localeCompare(b.id);
      }
      return a.id.localeCompare(b.id);
    });

  const activeFilterCount =
    (selectedProvider !== 'all' ? 1 : 0) +
    (modText ? 1 : 0) +
    (modImage ? 1 : 0) +
    (modAudio ? 1 : 0) +
    (minContext > 0 ? 1 : 0) +
    (priceBand !== 'any' ? 1 : 0) +
    (filterVision ? 1 : 0) +
    (filterTools ? 1 : 0) +
    (filterReasoning ? 1 : 0);

  const hasAnyFilters = Boolean(trimmed) || activeFilterCount > 0;

  const resetFilters = () => {
    setSearch('');
    setSelectedProvider('all');
    setModText(false);
    setModImage(false);
    setModAudio(false);
    setMinContext(0);
    setPriceBand('any');
    setFilterVision(false);
    setFilterTools(false);
    setFilterReasoning(false);
  };

  const handleCopyId = async (event: React.MouseEvent, modelId: string) => {
    event.stopPropagation();
    try {
      await navigator.clipboard.writeText(modelId);
      setCopiedId(modelId);
      setTimeout(() => setCopiedId(null), 1500);
    } catch {
      // Clipboard unavailable
    }
  };

  const toggleCompareModel = (event: React.MouseEvent, modelId: string) => {
    event.stopPropagation();
    setCompareIds((prev) => {
      if (prev.includes(modelId)) {
        return prev.filter((id) => id !== modelId);
      }
      if (prev.length >= 4) {
        return [...prev.slice(1), modelId];
      }
      return [...prev, modelId];
    });
  };

  const renderCapabilityTags = (m: NormalizedModel) => {
    const items: React.ReactNode[] = [];
    if (m.hasVision) items.push(<span key="v" className="tag">{t.models.filterVision}</span>);
    if (m.hasTools) items.push(<span key="t" className="tag">{t.models.filterTools}</span>);
    if (m.hasReasoning) {
      items.push(
        <span key="r" className="tag tag--accent">
          {t.models.filterReasoning}
        </span>,
      );
    }
    if (m.isFree) {
      items.push(
        <span key="f" className="tag tag--ok">
          {t.models.filterFree}
        </span>,
      );
    }
    if (items.length === 0) return null;
    return <span className="cap-list">{items}</span>;
  };

  const renderSidebarContent = () => (
    <div className="explorer-sidebar__inner">
      <div className="explorer-sidebar__header">
        <span className="explorer-sidebar__heading">{t.models.filtersButton}</span>
        {activeFilterCount > 0 && (
          <button
            type="button"
            className="btn btn--ghost btn--sm"
            onClick={resetFilters}
          >
            <RotateCcw size={12} strokeWidth={1.75} aria-hidden="true" />
            <span>{t.models.resetFilters}</span>
          </button>
        )}
      </div>

      {/* Input Modalities */}
      <div className="filter-section">
        <div className="filter-section__label">{t.models.sidebarModalities}</div>
        <div className="filter-pill-grid">
          <button
            type="button"
            className={modText ? 'filter-pill filter-pill--active' : 'filter-pill'}
            aria-pressed={modText}
            onClick={() => setModText((v) => !v)}
          >
            <span>{t.models.modText}</span>
            <span className="filter-pill__count">{models.length}</span>
          </button>
          <button
            type="button"
            className={modImage ? 'filter-pill filter-pill--active' : 'filter-pill'}
            aria-pressed={modImage}
            onClick={() => setModImage((v) => !v)}
          >
            <span>{t.models.modImage}</span>
            <span className="filter-pill__count">{imageModCount}</span>
          </button>
          <button
            type="button"
            className={modAudio ? 'filter-pill filter-pill--active' : 'filter-pill'}
            aria-pressed={modAudio}
            onClick={() => setModAudio((v) => !v)}
          >
            <span>{t.models.modAudio}</span>
            <span className="filter-pill__count">{audioModCount}</span>
          </button>
        </div>
      </div>

      {/* Context Length */}
      <div className="filter-section">
        <div className="filter-section__label">{t.models.sidebarContext}</div>
        <div className="filter-choice-grid">
          {(
            [
              { val: 0, label: t.models.ctxAny },
              { val: 128_000, label: '128K+' },
              { val: 200_000, label: '200K+' },
              { val: 1_000_000, label: '1M+' },
            ] as Array<{ val: ContextFilter; label: string }>
          ).map((opt) => (
            <button
              key={opt.val}
              type="button"
              className={minContext === opt.val ? 'filter-chip filter-chip--active' : 'filter-chip'}
              aria-pressed={minContext === opt.val}
              onClick={() => setMinContext(opt.val)}
            >
              {opt.label}
            </button>
          ))}
        </div>
      </div>

      {/* Prompt Pricing */}
      <div className="filter-section">
        <div className="filter-section__label">{t.models.sidebarPricing}</div>
        <div className="filter-choice-grid">
          {(
            [
              { val: 'any', label: t.models.priceAny },
              { val: 'free', label: t.models.priceFree },
              { val: '0.5', label: t.models.priceUnder05 },
              { val: '2', label: t.models.priceUnder2 },
              { val: '5', label: t.models.priceUnder5 },
            ] as Array<{ val: PriceFilter; label: string }>
          ).map((opt) => (
            <button
              key={opt.val}
              type="button"
              className={priceBand === opt.val ? 'filter-chip filter-chip--active' : 'filter-chip'}
              aria-pressed={priceBand === opt.val}
              onClick={() => setPriceBand(opt.val)}
            >
              {opt.label}
            </button>
          ))}
        </div>
      </div>

      {/* Capabilities */}
      <div className="filter-section">
        <div className="filter-section__label">{t.models.sidebarCapabilities}</div>
        <div className="filter-choice-grid">
          <button
            type="button"
            className={filterVision ? 'filter-chip filter-chip--active' : 'filter-chip'}
            aria-pressed={filterVision}
            onClick={() => setFilterVision((v) => !v)}
          >
            {t.models.filterVision}
          </button>
          <button
            type="button"
            className={filterTools ? 'filter-chip filter-chip--active' : 'filter-chip'}
            aria-pressed={filterTools}
            onClick={() => setFilterTools((v) => !v)}
          >
            {t.models.filterTools}
          </button>
          <button
            type="button"
            className={filterReasoning ? 'filter-chip filter-chip--active' : 'filter-chip'}
            aria-pressed={filterReasoning}
            onClick={() => setFilterReasoning((v) => !v)}
          >
            {t.models.filterReasoning}
          </button>
        </div>
      </div>

      {/* Canonical Providers */}
      {canonicalProviders.length > 0 && (
        <div className="filter-section">
          <div className="filter-section__label">{t.models.sidebarProviders}</div>
          <div className="provider-filter-list">
            <button
              type="button"
              className={
                selectedProvider === 'all'
                  ? 'provider-filter-item provider-filter-item--active'
                  : 'provider-filter-item'
              }
              onClick={() => setSelectedProvider('all')}
            >
              <span className="provider-filter-item__left">{t.models.allProviders}</span>
              <span className="provider-filter-item__count mono tabular">{models.length}</span>
            </button>
            {canonicalProviders.map(([prov, count]) => (
              <button
                key={prov}
                type="button"
                className={
                  selectedProvider === prov
                    ? 'provider-filter-item provider-filter-item--active'
                    : 'provider-filter-item'
                }
                onClick={() => setSelectedProvider(selectedProvider === prov ? 'all' : prov)}
              >
                <span className="provider-filter-item__left">
                  <ProviderIcon provider={prov} size={14} />
                  <span className="provider-filter-item__name">{getProviderDisplayName(prov)}</span>
                </span>
                <span className="provider-filter-item__count mono tabular">{count}</span>
              </button>
            ))}
          </div>
        </div>
      )}
    </div>
  );

  const selectedCompareModels = compareIds
    .map((id) => models.find((m) => m.id === id))
    .filter((m): m is NormalizedModel => Boolean(m));

  return (
    <div className="view-container">
      <div className="section-head">
        <div className="section-head__titles">
          <h1 className="section-head__title">{t.models.title}</h1>
          <p className="section-head__subtitle">{t.models.subtitle}</p>
        </div>
        <div className="section-head__actions">
          <span className="tag mono">
            {filtered.length} {t.models.countSuffix}
          </span>
        </div>
      </div>

      {error && <div className="msg-error mb-sm">{error}</div>}

      <div className="explorer-layout">
        {/* Sticky Desktop Left Filter Sidebar */}
        <aside className="explorer-sidebar" aria-label={t.models.filtersButton}>
          {renderSidebarContent()}
        </aside>

        {/* Right Catalog Column */}
        <div
          className={
            selectedCompareModels.length > 0
              ? 'explorer-main explorer-main--with-tray'
              : 'explorer-main'
          }
        >
          <div className="explorer-toolbar">
            <div className="filter-search explorer-toolbar__search">
              <Search
                size={14}
                strokeWidth={1.75}
                className="filter-search__icon"
                aria-hidden="true"
              />
              <input
                type="text"
                className="input filter-search__input"
                placeholder={t.models.searchPlaceholder}
                value={search}
                onChange={(e) => setSearch(e.target.value)}
              />
            </div>

            <div className="explorer-toolbar__controls">
              <button
                type="button"
                className={
                  activeFilterCount > 0
                    ? 'btn btn--sm explorer-mobile-filter-btn toggle-chip--active'
                    : 'btn btn--sm explorer-mobile-filter-btn'
                }
                onClick={() => setMobileFiltersOpen(true)}
              >
                <SlidersHorizontal size={13} strokeWidth={1.75} aria-hidden="true" />
                <span>
                  {t.models.filtersButton}
                  {activeFilterCount > 0 ? ` (${activeFilterCount})` : ''}
                </span>
              </button>

              <select
                aria-label={t.models.sortLabel}
                className="select explorer-sort-select"
                value={sortBy}
                onChange={(e) => setSortBy(e.target.value as SortKey)}
              >
                <option value="name-asc">{t.models.sortNameAsc}</option>
                <option value="price-asc">{t.models.sortPriceAsc}</option>
                <option value="price-desc">{t.models.sortPriceDesc}</option>
                <option value="context-desc">{t.models.sortContextDesc}</option>
              </select>

              <div className="segmented" role="group" aria-label="View layout">
                <button
                  type="button"
                  className={
                    layout === 'list' ? 'segmented__btn segmented__btn--active' : 'segmented__btn'
                  }
                  aria-pressed={layout === 'list'}
                  onClick={() => setLayout('list')}
                >
                  <List size={13} strokeWidth={1.75} aria-hidden="true" />
                  <span>{t.models.viewList}</span>
                </button>
                <button
                  type="button"
                  className={
                    layout === 'grid' ? 'segmented__btn segmented__btn--active' : 'segmented__btn'
                  }
                  aria-pressed={layout === 'grid'}
                  onClick={() => setLayout('grid')}
                >
                  <LayoutGrid size={13} strokeWidth={1.75} aria-hidden="true" />
                  <span>{t.models.viewGrid}</span>
                </button>
              </div>
            </div>
          </div>

          {loading && models.length === 0 ? (
            <div className="empty-state">
              <div className="empty-state__title mono">Loading /api/v1/models…</div>
            </div>
          ) : filtered.length === 0 ? (
            <div className="empty-state">
              <div className="empty-state__title">{t.models.emptyTitle}</div>
              <p className="empty-state__hint">{t.models.emptyHint}</p>
              {hasAnyFilters && (
                <button type="button" className="btn btn--sm" onClick={resetFilters}>
                  {t.models.clearFilters}
                </button>
              )}
            </div>
          ) : layout === 'list' ? (
            <div className="editorial-model-list" role="list">
              {filtered.map((m) => {
                const isCompared = compareIds.includes(m.id);
                const inputPriceText = formatPricePer1M(
                  m.inputPricePer1M,
                  t.models.freeLabel,
                  m.hasPricing,
                );
                const outputPriceText = formatPricePer1M(
                  m.outputPricePer1M,
                  t.models.freeLabel,
                  m.hasPricing,
                );
                return (
                  <article
                    key={m.id}
                    role="listitem"
                    className={
                      isCompared
                        ? 'editorial-model-row editorial-model-row--selected'
                        : 'editorial-model-row'
                    }
                    onClick={() => onInspectModel(m)}
                  >
                    <div className="editorial-model-row__left">
                      <span className="provider-badge-frame">
                        <ProviderIcon provider={m.canonicalProvider} size={18} />
                      </span>
                      <div className="editorial-model-row__info">
                        <div className="editorial-model-row__title-line">
                          <span className="model-cell__name">{m.name}</span>
                          {renderCapabilityTags(m)}
                        </div>
                        <div className="editorial-model-row__id-line">
                          <span className="model-id-chip">
                            <span className="model-cell__id">{m.id}</span>
                            <button
                              type="button"
                              className="inline-copy-btn"
                              title={t.chat.copy}
                              aria-label={`Copy ${m.id}`}
                              onClick={(ev) => handleCopyId(ev, m.id)}
                            >
                              {copiedId === m.id ? (
                                <Check size={11} strokeWidth={1.85} aria-hidden="true" />
                              ) : (
                                <Copy size={11} strokeWidth={1.75} aria-hidden="true" />
                              )}
                            </button>
                          </span>
                          <span className="editorial-model-row__provider-label">
                            {routeLabel(m)}
                          </span>
                        </div>
                      </div>
                    </div>

                    <div className="editorial-model-row__right">
                      <div className="spec-cluster mono tabular">
                        <span className="spec-cluster__item">
                          <strong>{formatContext(m.contextLength)}</strong> {t.models.ctxLabel}
                        </span>
                        <span className="msg-telemetry__sep" aria-hidden="true">
                          ·
                        </span>
                        {m.hasPricing ? (
                          <>
                            <span className="spec-cluster__item">
                              <strong>{inputPriceText}</strong>
                              {!m.isFree ? `/M ${t.models.inLabel}` : ''}
                            </span>
                            <span className="msg-telemetry__sep" aria-hidden="true">
                              ·
                            </span>
                            <span className="spec-cluster__item">
                              <strong>{outputPriceText}</strong>
                              {!m.isFree ? `/M ${t.models.outLabel}` : ''}
                            </span>
                          </>
                        ) : (
                          <span className="spec-cluster__item">-</span>
                        )}
                      </div>

                      <div className="row-actions">
                        <button
                          type="button"
                          className="btn btn--sm"
                            disabled={!isChatModel(m)}
                            title={isChatModel(m) ? undefined : t.models.notChatModel}
                          onClick={(ev) => {
                            ev.stopPropagation();
                            onOpenInChat(m.id);
                          }}
                        >
                          <MessageSquare size={12} strokeWidth={1.75} aria-hidden="true" />
                          <span>{t.models.actionChat}</span>
                        </button>
                        <button
                          type="button"
                          className={
                            isCompared
                              ? 'btn btn--sm toggle-chip--active'
                              : 'btn btn--sm btn--ghost'
                          }
                          aria-pressed={isCompared}
                          disabled={!isChatModel(m)}
                          onClick={(ev) => toggleCompareModel(ev, m.id)}
                        >
                          {isCompared ? (
                            <Check size={12} strokeWidth={2} aria-hidden="true" />
                          ) : (
                            <Columns2 size={12} strokeWidth={1.75} aria-hidden="true" />
                          )}
                          <span>
                            {isCompared ? t.models.actionComparing : t.models.actionCompare}
                          </span>
                        </button>
                      </div>
                    </div>
                  </article>
                );
              })}
            </div>
          ) : (
            <div className="models-grid models-grid--explorer">
              {filtered.map((m) => {
                const isCompared = compareIds.includes(m.id);
                return (
                  <article
                    key={m.id}
                    className={isCompared ? 'model-card model-card--selected' : 'model-card'}
                    onClick={() => onInspectModel(m)}
                  >
                    <div className="model-card__top">
                      <div className="model-card__identity">
                        <span className="provider-badge-frame">
                          <ProviderIcon provider={m.canonicalProvider} size={17} />
                        </span>
                        <div className="model-card__titles">
                          <div className="model-cell__name">{m.name}</div>
                          <div className="model-cell__id-row">
                            <span className="model-cell__id">{m.id}</span>
                            <button
                              type="button"
                              className="inline-copy-btn"
                              aria-label={`Copy ${m.id}`}
                              onClick={(ev) => handleCopyId(ev, m.id)}
                            >
                              {copiedId === m.id ? (
                                <Check size={11} strokeWidth={1.85} aria-hidden="true" />
                              ) : (
                                <Copy size={11} strokeWidth={1.75} aria-hidden="true" />
                              )}
                            </button>
                          </div>
                        </div>
                      </div>
                    </div>

                    <div className="model-card__metrics">
                      <div>
                        <div className="metric-pair__label">{t.models.colContext}</div>
                        <div className="metric-pair__value">{formatContext(m.contextLength)}</div>
                      </div>
                      <div>
                        <div className="metric-pair__label">{t.models.colInputPrice}</div>
                        <div className="metric-pair__value">
                          {formatPricePer1M(m.inputPricePer1M, t.models.freeLabel, m.hasPricing)}
                        </div>
                      </div>
                      <div>
                        <div className="metric-pair__label">{t.models.colOutputPrice}</div>
                        <div className="metric-pair__value">
                          {formatPricePer1M(m.outputPricePer1M, t.models.freeLabel, m.hasPricing)}
                        </div>
                      </div>
                    </div>

                    <div className="model-card__footer">
                      {renderCapabilityTags(m) || (
                        <span className="tag">{routeLabel(m)}</span>
                      )}
                      <div className="row-actions">
                        <button
                          type="button"
                          className="btn btn--sm"
                            disabled={!isChatModel(m)}
                            title={isChatModel(m) ? undefined : t.models.notChatModel}
                          onClick={(ev) => {
                            ev.stopPropagation();
                            onOpenInChat(m.id);
                          }}
                        >
                          {t.models.actionChat}
                        </button>
                        <button
                          type="button"
                          className={
                            isCompared
                              ? 'btn btn--sm toggle-chip--active'
                              : 'btn btn--sm btn--ghost'
                          }
                          aria-pressed={isCompared}
                          disabled={!isChatModel(m)}
                          onClick={(ev) => toggleCompareModel(ev, m.id)}
                        >
                          {isCompared ? t.models.actionComparing : t.models.actionCompare}
                        </button>
                      </div>
                    </div>
                  </article>
                );
              })}
            </div>
          )}
        </div>
      </div>

      {/* Mobile Filter Drawer */}
      {mobileFiltersOpen && (
        <div
          className="drawer-scrim drawer-scrim--left"
          onClick={(e) => {
            if (e.target === e.currentTarget) setMobileFiltersOpen(false);
          }}
        >
          <aside className="mobile-filter-drawer" role="dialog" aria-modal="true">
            <div className="mobile-filter-drawer__top">
              <span className="modal-dialog__title">{t.models.filtersButton}</span>
              <button
                type="button"
                className="btn btn--ghost btn--icon-sm"
                onClick={() => setMobileFiltersOpen(false)}
                aria-label={t.viewCode.close}
              >
                <X size={16} strokeWidth={1.75} aria-hidden="true" />
              </button>
            </div>
            <div className="mobile-filter-drawer__body">{renderSidebarContent()}</div>
          </aside>
        </div>
      )}

      {/* Sticky Compare Selection Bar */}
      {selectedCompareModels.length > 0 && (
        <div className="compare-tray" role="region" aria-label={t.models.compareBarOpen}>
          <div className="compare-tray__inner">
            <div className="compare-tray__left">
              <span className="compare-tray__count mono">
                {selectedCompareModels.length}/4 {t.models.compareBarSelected}
              </span>
              <div className="compare-tray__chips">
                {selectedCompareModels.map((m) => (
                  <span key={m.id} className="compare-chip">
                    <ProviderIcon provider={m.canonicalProvider} size={13} />
                    <span className="compare-chip__id mono">{m.id}</span>
                    <button
                      type="button"
                      className="compare-chip__remove"
                      aria-label={`Remove ${m.id}`}
                      onClick={() => setCompareIds((prev) => prev.filter((id) => id !== m.id))}
                    >
                      <X size={11} strokeWidth={2} aria-hidden="true" />
                    </button>
                  </span>
                ))}
              </div>
            </div>

            <div className="compare-tray__actions">
              <button
                type="button"
                className="btn btn--sm btn--ghost"
                onClick={() => setCompareIds([])}
              >
                {t.models.compareBarClear}
              </button>
              <button
                type="button"
                className="btn btn--sm btn--primary"
                onClick={() => {
                  onOpenCompareBatch(selectedCompareModels.map((m) => m.id));
                  setCompareIds([]);
                }}
              >
                <Columns2 size={13} strokeWidth={1.75} aria-hidden="true" />
                <span>{t.models.compareBarOpen}</span>
              </button>
            </div>
          </div>
        </div>
      )}
    </div>
  );
}

// "Anthropic via OpenRouter" when the maker and the route differ, else the one name.
function routeLabel(m: NormalizedModel): string {
  const maker = getProviderDisplayName(m.canonicalProvider);
  const route = getProviderDisplayName(m.routeProvider);
  return m.canonicalProvider === m.routeProvider ? route : `${maker} via ${route}`;
}
