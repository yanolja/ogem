import { useEffect, useRef, useState } from 'react';
import { Check, ChevronDown, Search } from 'lucide-react';
import type { NormalizedModel } from '../types';
import { formatCompactPricePair, formatContext } from '../lib/format';
import { getProviderDisplayName } from '../lib/providers';
import { ProviderIcon } from './ProviderIcon';

interface ModelPickerProps {
  models: NormalizedModel[];
  value: string;
  onChange: (modelId: string) => void;
  placeholder: string;
  searchPlaceholder: string;
  emptyText: string;
  freeLabel: string;
  disabled?: boolean;
  align?: 'left' | 'right';
}

export function ModelPicker({
  models,
  value,
  onChange,
  placeholder,
  searchPlaceholder,
  emptyText,
  freeLabel,
  disabled,
  align = 'left',
}: ModelPickerProps) {
  const [open, setOpen] = useState(false);
  const [search, setSearch] = useState('');
  const containerRef = useRef<HTMLDivElement | null>(null);
  const searchInputRef = useRef<HTMLInputElement | null>(null);

  useEffect(() => {
    if (!open) return;
    const handleOutside = (event: MouseEvent) => {
      if (containerRef.current && !containerRef.current.contains(event.target as Node)) {
        setOpen(false);
      }
    };
    const handleEsc = (event: KeyboardEvent) => {
      if (event.key === 'Escape') setOpen(false);
    };
    document.addEventListener('mousedown', handleOutside);
    document.addEventListener('keydown', handleEsc);
    const frame = requestAnimationFrame(() => searchInputRef.current?.focus());
    return () => {
      document.removeEventListener('mousedown', handleOutside);
      document.removeEventListener('keydown', handleEsc);
      cancelAnimationFrame(frame);
    };
  }, [open]);

  const selectedModel = models.find((m) => m.id === value);
  const trimmed = search.trim().toLowerCase();
  const filtered = models.filter((m) => {
    if (!trimmed) return true;
    return (
      m.id.toLowerCase().includes(trimmed) ||
      m.name.toLowerCase().includes(trimmed) ||
      m.provider.toLowerCase().includes(trimmed) ||
      m.canonicalProvider.toLowerCase().includes(trimmed) ||
      getProviderDisplayName(m.canonicalProvider).toLowerCase().includes(trimmed)
    );
  });

  return (
    <div className="model-picker" ref={containerRef}>
      <button
        type="button"
        className="model-picker__trigger"
        disabled={disabled}
        aria-haspopup="listbox"
        aria-expanded={open}
        onClick={() => {
          setOpen((prev) => !prev);
          setSearch('');
        }}
        title={value || placeholder}
      >
        <span className="model-picker__trigger-main">
          {selectedModel ? (
            <ProviderIcon provider={selectedModel.canonicalProvider} size={14} />
          ) : null}
          <span className="model-picker__label">{value || placeholder}</span>
        </span>
        <ChevronDown size={13} strokeWidth={1.75} aria-hidden="true" />
      </button>

      {open && (
        <div
          className={
            align === 'right'
              ? 'model-picker__menu model-picker__menu--right'
              : 'model-picker__menu'
          }
          role="listbox"
        >
          <div className="model-picker__search-wrap">
            <div className="filter-search">
              <Search
                size={13}
                strokeWidth={1.75}
                className="filter-search__icon"
                aria-hidden="true"
              />
              <input
                ref={searchInputRef}
                type="text"
                className="input filter-search__input"
                placeholder={searchPlaceholder}
                value={search}
                onChange={(e) => setSearch(e.target.value)}
              />
            </div>
          </div>

          <div className="model-picker__list">
            {filtered.length === 0 ? (
              <div className="model-picker__empty">{emptyText}</div>
            ) : (
              filtered.map((m) => {
                const isSelected = m.id === value;
                return (
                  <button
                    key={m.id}
                    type="button"
                    role="option"
                    aria-selected={isSelected}
                    className={
                      isSelected
                        ? 'model-picker__option model-picker__option--selected'
                        : 'model-picker__option'
                    }
                    onClick={() => {
                      onChange(m.id);
                      setOpen(false);
                    }}
                  >
                    <span className="model-picker__opt-left">
                      <span className="model-picker__opt-icon">
                        <ProviderIcon provider={m.canonicalProvider} size={15} />
                      </span>
                      <span className="model-picker__opt-main">
                        <span className="model-picker__opt-id">{m.id}</span>
                        <span className="model-picker__opt-sub">
                          {getProviderDisplayName(m.canonicalProvider)}
                          {m.contextLength > 0 ? ` · ${formatContext(m.contextLength)}` : ''}
                        </span>
                      </span>
                    </span>

                    <span className="model-picker__opt-right">
                      <span className="model-picker__opt-price">
                        {formatCompactPricePair(m, freeLabel)}
                      </span>
                      {isSelected && (
                        <Check size={13} strokeWidth={2} className="model-picker__check" aria-hidden="true" />
                      )}
                    </span>
                  </button>
                );
              })
            )}
          </div>
        </div>
      )}
    </div>
  );
}
