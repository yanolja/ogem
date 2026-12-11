import { useEffect, useRef, useState } from 'react';
import {
  Activity,
  BookOpen,
  Columns2,
  Cpu,
  MessageSquare,
  Search,
  Server,
  Shield,
  X,
} from 'lucide-react';
import type { TranslationStrings } from '../i18n';
import type { NormalizedModel, ViewId } from '../types';
import {
  type ComparePresetKind,
  formatCompactPricePair,
  formatContext,
} from '../lib/format';
import { getProviderDisplayName } from '../lib/providers';
import { ProviderIcon } from './ProviderIcon';

interface CommandPaletteProps {
  open: boolean;
  onClose: () => void;
  models: NormalizedModel[];
  showAdmin?: boolean;
  t: TranslationStrings;
  onSelectView: (view: ViewId) => void;
  onInspectModel: (model: NormalizedModel) => void;
  onOpenModelInChat: (modelId: string) => void;
  onRunComparePreset: (preset: ComparePresetKind) => void;
}

interface PaletteEntry {
  id: string;
  group: 'models' | 'compare' | 'nav';
  provider?: string;
  title: string;
  subtitle: string;
  actionLabel?: string;
  onExecute: () => void;
  secondaryAction?: {
    label: string;
    onExecute: () => void;
  };
}

export function CommandPalette({
  open,
  onClose,
  models,
  showAdmin = false,
  t,
  onSelectView,
  onInspectModel,
  onOpenModelInChat,
  onRunComparePreset,
}: CommandPaletteProps) {
  const [query, setQuery] = useState('');
  const [activeIndex, setActiveIndex] = useState(0);
  const inputRef = useRef<HTMLInputElement | null>(null);

  useEffect(() => {
    if (!open) return;
    setQuery('');
    setActiveIndex(0);
    const frame = requestAnimationFrame(() => {
      inputRef.current?.focus();
    });
    return () => cancelAnimationFrame(frame);
  }, [open]);

  if (!open) {
    return null;
  }

  const trimmed = query.trim().toLowerCase();

  const matchingModels = models
    .filter((m) => {
      if (!trimmed) return true;
      return (
        m.id.toLowerCase().includes(trimmed) ||
        m.name.toLowerCase().includes(trimmed) ||
        m.provider.toLowerCase().includes(trimmed) ||
        m.canonicalProvider.toLowerCase().includes(trimmed)
      );
    })
    .slice(0, trimmed ? 12 : 6);

  const modelEntries: PaletteEntry[] = matchingModels.map((model) => ({
    id: `model-${model.id}`,
    group: 'models',
    provider: model.canonicalProvider,
    title: model.id,
    subtitle: `${getProviderDisplayName(model.canonicalProvider)} · ${formatContext(model.contextLength)} · ${formatCompactPricePair(model, t.models.freeLabel)}`,
    actionLabel: t.palette.openInChat,
    onExecute: () => {
      onOpenModelInChat(model.id);
      onClose();
    },
    secondaryAction: {
      label: t.palette.inspectModel,
      onExecute: () => {
        onInspectModel(model);
        onClose();
      },
    },
  }));

  const rawComparePresets: PaletteEntry[] = [
    {
      id: 'compare-frontier',
      group: 'compare',
      title: t.palette.compareFrontierTitle,
      subtitle: t.palette.compareFrontierDesc,
      onExecute: () => {
        onRunComparePreset('frontier');
        onClose();
      },
    },
    {
      id: 'compare-fast',
      group: 'compare',
      title: t.palette.compareFastTitle,
      subtitle: t.palette.compareFastDesc,
      onExecute: () => {
        onRunComparePreset('fast');
        onClose();
      },
    },
    {
      id: 'compare-cost',
      group: 'compare',
      title: t.palette.compareCostTitle,
      subtitle: t.palette.compareCostDesc,
      onExecute: () => {
        onRunComparePreset('cost');
        onClose();
      },
    },
    {
      id: 'compare-reasoning',
      group: 'compare',
      title: t.palette.compareReasoningTitle,
      subtitle: t.palette.compareReasoningDesc,
      onExecute: () => {
        onRunComparePreset('reasoning');
        onClose();
      },
    },
  ];
  const comparePresets: PaletteEntry[] = rawComparePresets.filter((item) => {
    if (!trimmed) return true;
    return (
      item.title.toLowerCase().includes(trimmed) ||
      item.subtitle.toLowerCase().includes(trimmed) ||
      'compare'.includes(trimmed) ||
      '비교'.includes(trimmed)
    );
  });

  const baseNavItems: Array<{ id: ViewId; label: string; desc: string }> = [
    { id: 'chat', label: t.nav.chat, desc: t.chat.title },
    { id: 'models', label: t.nav.models, desc: t.models.title },
    { id: 'providers', label: t.nav.providers, desc: t.providers.title },
    { id: 'activity', label: t.nav.activity, desc: t.activity.title },
    ...(showAdmin ? [{ id: 'admin' as ViewId, label: t.nav.admin, desc: t.admin.title }] : []),
    { id: 'docs', label: t.nav.docs, desc: t.docs.title },
  ];

  const navEntries: PaletteEntry[] = baseNavItems
    .filter((item) => {
      if (!trimmed) return true;
      return (
        item.label.toLowerCase().includes(trimmed) ||
        item.desc.toLowerCase().includes(trimmed) ||
        item.id.includes(trimmed)
      );
    })
    .map((item) => ({
      id: `nav-${item.id}`,
      group: 'nav',
      title: item.label,
      subtitle: item.desc,
      onExecute: () => {
        onSelectView(item.id);
        onClose();
      },
    }));

  const allEntries = [...modelEntries, ...comparePresets, ...navEntries];
  const clampedIndex = allEntries.length === 0 ? 0 : Math.min(activeIndex, allEntries.length - 1);

  const handleKeyDown = (e: React.KeyboardEvent) => {
    if (e.key === 'Escape') {
      e.preventDefault();
      onClose();
      return;
    }
    if (e.key === 'ArrowDown') {
      e.preventDefault();
      if (allEntries.length > 0) {
        setActiveIndex((prev) => (prev + 1) % allEntries.length);
      }
      return;
    }
    if (e.key === 'ArrowUp') {
      e.preventDefault();
      if (allEntries.length > 0) {
        setActiveIndex((prev) => (prev - 1 + allEntries.length) % allEntries.length);
      }
      return;
    }
    if (e.key === 'Enter') {
      const current = allEntries[clampedIndex];
      if (current) {
        e.preventDefault();
        current.onExecute();
      }
    }
  };

  const renderGroupIcon = (entry: PaletteEntry) => {
    if (entry.group === 'models' && entry.provider) {
      return <ProviderIcon provider={entry.provider} size={15} />;
    }
    if (entry.group === 'compare') {
      return <Columns2 size={14} strokeWidth={1.75} aria-hidden="true" />;
    }
    if (entry.id === 'nav-chat') {
      return <MessageSquare size={14} strokeWidth={1.75} aria-hidden="true" />;
    }
    if (entry.id === 'nav-models') {
      return <Cpu size={14} strokeWidth={1.75} aria-hidden="true" />;
    }
    if (entry.id === 'nav-providers') {
      return <Server size={14} strokeWidth={1.75} aria-hidden="true" />;
    }
    if (entry.id === 'nav-activity') {
      return <Activity size={14} strokeWidth={1.75} aria-hidden="true" />;
    }
    if (entry.id === 'nav-admin') {
      return <Shield size={14} strokeWidth={1.75} aria-hidden="true" />;
    }
    return <BookOpen size={14} strokeWidth={1.75} aria-hidden="true" />;
  };

  const renderSection = (label: string, entries: PaletteEntry[], offset: number) => {
    if (entries.length === 0) return null;
    return (
      <div>
        <div className="palette-group-label">{label}</div>
        {entries.map((entry, idx) => {
          const flatIndex = offset + idx;
          const isActive = flatIndex === clampedIndex;
          return (
            <div
              key={entry.id}
              role="option"
              aria-selected={isActive}
              className={isActive ? 'palette-item palette-item--active' : 'palette-item'}
              onMouseEnter={() => setActiveIndex(flatIndex)}
              onClick={entry.onExecute}
            >
              <div className="palette-item__left">
                <span className="palette-item__icon">{renderGroupIcon(entry)}</span>
                <div className="palette-item__text">
                  <div className="palette-item__title">{entry.title}</div>
                  <div className="palette-item__desc">{entry.subtitle}</div>
                </div>
              </div>
              <div className="row-actions">
                {entry.secondaryAction && (
                  <button
                    type="button"
                    className="btn btn--sm btn--ghost"
                    onClick={(ev) => {
                      ev.stopPropagation();
                      entry.secondaryAction?.onExecute();
                    }}
                  >
                    {entry.secondaryAction.label}
                  </button>
                )}
                {entry.actionLabel && <span className="tag tag--accent">{entry.actionLabel}</span>}
              </div>
            </div>
          );
        })}
      </div>
    );
  };

  return (
    <div
      className="overlay-scrim"
      onClick={(e) => {
        if (e.target === e.currentTarget) onClose();
      }}
      onKeyDown={handleKeyDown}
    >
      <div
        className="palette-dialog"
        role="dialog"
        aria-modal="true"
        aria-label={t.nav.searchPlaceholder}
      >
        <div className="palette-search-row">
          <Search size={16} strokeWidth={1.75} aria-hidden="true" />
          <input
            ref={inputRef}
            type="text"
            className="palette-input"
            placeholder={t.palette.placeholder}
            value={query}
            onChange={(e) => {
              setQuery(e.target.value);
              setActiveIndex(0);
            }}
            aria-label={t.palette.placeholder}
          />
          <button
            type="button"
            className="btn btn--ghost btn--icon-sm"
            onClick={onClose}
            aria-label={t.palette.hintClose}
          >
            <X size={15} strokeWidth={1.75} aria-hidden="true" />
          </button>
        </div>

        <div className="palette-list" role="listbox">
          {allEntries.length === 0 ? (
            <div className="palette-empty">{t.palette.empty}</div>
          ) : (
            <>
              {renderSection(t.palette.groupModels, modelEntries, 0)}
              {renderSection(t.palette.groupCompare, comparePresets, modelEntries.length)}
              {renderSection(
                t.palette.groupNav,
                navEntries,
                modelEntries.length + comparePresets.length,
              )}
            </>
          )}
        </div>

        <div className="palette-footer">
          <div className="palette-hints">
            <span className="palette-hint-item">
              <kbd className="kbd">↑</kbd>
              <kbd className="kbd">↓</kbd>
              <span>{t.palette.hintNavigate}</span>
            </span>
            <span className="palette-hint-item">
              <kbd className="kbd">↵</kbd>
              <span>{t.palette.hintSelect}</span>
            </span>
            <span className="palette-hint-item">
              <kbd className="kbd">Esc</kbd>
              <span>{t.palette.hintClose}</span>
            </span>
          </div>
          <span className="mono">{models.length} models</span>
        </div>
      </div>
    </div>
  );
}
