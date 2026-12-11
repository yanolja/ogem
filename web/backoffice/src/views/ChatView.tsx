import { Suspense, lazy, useEffect, useMemo, useRef, useState } from 'react';
import {
  ArrowUpRight,
  Brain,
  Check,
  ChevronDown,
  ChevronRight,
  Code2,
  Copy,
  DollarSign,
  Download,
  ImagePlus,
  Link2,
  MessageSquarePlus,
  PanelLeft,
  Plus,
  RefreshCw,
  RotateCcw,
  Send,
  SlidersHorizontal,
  Sparkles,
  Square,
  Trash2,
  X,
  Zap,
} from 'lucide-react';
import type { TranslationStrings } from '../i18n';
import type {
  ActivityRequestRecord,
  ChatMessage,
  ChatPane,
  ChatParameters,
  ChatRoom,
  ContentPart,
  ImageAttachment,
  MessageTelemetry,
  NormalizedModel,
  OpenAIMessagePayload,
  ReasoningEffort,
  RegionTag,
  RoutingVariant,
} from '../types';
import {
  ApiError,
  type ApiClientContext,
  applyModelVariant,
} from '../lib/api';
import { streamChatCompletion } from '../lib/chatStream';
import {
  type ComparePresetKind,
  createSessionId,
  estimateCostFromModel,
  exportRoomToMarkdown,
  formatCompactPricePair,
  formatContext,
  formatCostUsd,
  formatLatencyMs,
  formatOverheadUs,
  isChatModel,
} from '../lib/format';
import { MarkdownContent } from '../components/MarkdownContent';
import { ModelPicker } from '../components/ModelPicker';
import { ProviderIcon } from '../components/ProviderIcon';

const ViewCodeModal = lazy(() =>
  import('../components/ViewCodeModal').then((m) => ({ default: m.ViewCodeModal })),
);

interface ChatViewProps {
  models: NormalizedModel[];
  rooms: ChatRoom[];
  activeRoomId: string;
  onSelectRoom: (roomId: string) => void;
  onCreateRoom: (modelIds?: string[], variant?: RoutingVariant) => void;
  onDeleteRoom: (roomId: string) => void;
  onUpdateRoomPanes: (
    roomId: string,
    updater: (prev: ChatPane[]) => ChatPane[],
    autoTitle?: string,
  ) => void;
  onRunMatchup: (preset: ComparePresetKind) => void;
  params: ChatParameters;
  setParams: React.Dispatch<React.SetStateAction<ChatParameters>>;
  apiCtx: ApiClientContext;
  baseUrl: string;
  t: TranslationStrings;
  onRecordSessionRun: (record: ActivityRequestRecord) => void;
}

const VARIANTS: RoutingVariant[] = ['', ':fast', ':nitro', ':floor', ':free', ':thinking'];
const REGION_TAGS: RegionTag[] = ['', 'asia', 'singapore', 'tokyo', 'us'];
const REASONING_EFFORTS: ReasoningEffort[] = ['auto', 'low', 'medium', 'high'];

function makeId(prefix: string): string {
  return `${prefix}_${Date.now().toString(36)}_${Math.random().toString(36).slice(2, 7)}`;
}

function summarizeRoomTitle(prompt: string): string {
  const oneLine = prompt.replace(/\s+/g, ' ').trim();
  if (!oneLine) return '';
  return oneLine.length > 38 ? `${oneLine.slice(0, 38)}…` : oneLine;
}

function toOpenAIMessages(
  systemPrompt: string,
  history: ChatMessage[],
): OpenAIMessagePayload[] {
  const result: OpenAIMessagePayload[] = [];
  if (systemPrompt.trim()) {
    result.push({ role: 'system', content: systemPrompt.trim() });
  }
  for (const msg of history) {
    if (msg.role === 'user') {
      if (msg.images && msg.images.length > 0) {
        const parts: ContentPart[] = [];
        if (msg.content.trim()) {
          parts.push({ type: 'text', text: msg.content });
        }
        for (const img of msg.images) {
          parts.push({ type: 'image_url', image_url: { url: img.dataUrl } });
        }
        result.push({ role: 'user', content: parts });
      } else {
        result.push({ role: 'user', content: msg.content });
      }
    } else if (msg.role === 'assistant' && !msg.error && msg.content) {
      result.push({ role: 'assistant', content: msg.content });
    }
  }
  return result;
}

function ReasoningDisclosure({
  reasoning,
  durationMs,
  streaming,
  label,
  streamingLabel,
}: {
  reasoning: string;
  durationMs?: number | null;
  streaming?: boolean;
  label: string;
  streamingLabel: string;
}) {
  const [expanded, setExpanded] = useState(Boolean(streaming));

  return (
    <div className="reasoning-box">
      <button
        type="button"
        className="reasoning-box__trigger"
        aria-expanded={expanded}
        onClick={() => setExpanded((prev) => !prev)}
      >
        <span className="inline-icon-label">
          {expanded ? (
            <ChevronDown size={13} strokeWidth={1.75} aria-hidden="true" />
          ) : (
            <ChevronRight size={13} strokeWidth={1.75} aria-hidden="true" />
          )}
          <Brain size={12} strokeWidth={1.75} aria-hidden="true" />
          <span>{streaming ? streamingLabel : label}</span>
        </span>
        <span className="mono tabular">
          {durationMs ? `${formatLatencyMs(durationMs)} · ` : ''}
          {reasoning.length} chars
        </span>
      </button>
      {expanded && <div className="reasoning-box__body">{reasoning}</div>}
    </div>
  );
}

function TelemetryFooter({ telemetry }: { telemetry: MessageTelemetry }) {
  const parts: string[] = [];
  if (telemetry.ttftMs !== null) {
    parts.push(`TTFT ${formatLatencyMs(telemetry.ttftMs)}`);
  }
  if (telemetry.tokensPerSec !== null) {
    parts.push(`${telemetry.tokensPerSec} tok/s`);
  }
  if (telemetry.totalTokens !== null) {
    parts.push(`${telemetry.totalTokens} tok`);
  }
  if (telemetry.costUsd !== null) {
    parts.push(formatCostUsd(telemetry.costUsd));
  }
  if (telemetry.provider) {
    parts.push(
      telemetry.region && telemetry.region !== telemetry.provider
        ? `${telemetry.provider}/${telemetry.region}`
        : telemetry.provider,
    );
  }
  const gwOverhead = formatOverheadUs(telemetry.overheadUs);
  if (gwOverhead) {
    parts.push(gwOverhead);
  }
  if (telemetry.cacheStatus && telemetry.cacheStatus !== 'BYPASS') {
    parts.push(`cache:${telemetry.cacheStatus.toLowerCase()}`);
  }

  if (parts.length === 0) return null;

  return (
    <div className="msg-telemetry">
      {parts.map((part, idx) => (
        <span key={idx} className="msg-telemetry__part">
          {idx > 0 && (
            <span className="msg-telemetry__sep" aria-hidden="true">
              ·
            </span>
          )}
          <span>{part}</span>
        </span>
      ))}
    </div>
  );
}

export function ChatView({
  models,
  rooms,
  activeRoomId,
  onSelectRoom,
  onCreateRoom,
  onDeleteRoom,
  onUpdateRoomPanes,
  onRunMatchup,
  params,
  setParams,
  apiCtx,
  baseUrl,
  t,
  onRecordSessionRun,
}: ChatViewProps) {
  const chatModels = useMemo(() => models.filter(isChatModel), [models]);
  const [sidebarOpen, setSidebarOpen] = useState(() =>
    typeof window !== 'undefined' ? window.innerWidth >= 1120 : true,
  );
  const [syncPrompts, setSyncPrompts] = useState(true);
  const [showParams, setShowParams] = useState(false);
  // Escape closes the parameters panel, as it closes the other panels.
  useEffect(() => {
    if (!showParams) return;
    const onKey = (e: KeyboardEvent) => {
      if (e.key === 'Escape') setShowParams(false);
    };
    document.addEventListener('keydown', onKey);
    return () => document.removeEventListener('keydown', onKey);
  }, [showParams]);
  const [showViewCode, setShowViewCode] = useState(false);
  const [draft, setDraft] = useState('');
  const [attachments, setAttachments] = useState<ImageAttachment[]>([]);
  const [copiedMsgId, setCopiedMsgId] = useState<string | null>(null);
  const [exportedFeedback, setExportedFeedback] = useState(false);

  const controllersRef = useRef<Map<string, AbortController>>(new Map());
  const fileInputRef = useRef<HTMLInputElement | null>(null);
  const textareaRef = useRef<HTMLTextAreaElement | null>(null);

  useEffect(() => {
    const map = controllersRef.current;
    return () => {
      for (const ctrl of map.values()) {
        ctrl.abort();
      }
      map.clear();
    };
  }, []);

  const activeRoom = rooms.find((r) => r.id === activeRoomId) ?? rooms[0];
  const panes = activeRoom ? activeRoom.panes : [];
  const currentRoomId = activeRoom?.id ?? activeRoomId;

  const hasAnyMessages = panes.some((p) => p.messages.length > 0);
  const anyStreaming = panes.some((p) => p.isStreaming);

  const adjustTextareaHeight = (el: HTMLTextAreaElement | null) => {
    if (!el) return;
    el.style.height = 'auto';
    el.style.height = `${Math.min(el.scrollHeight, 180)}px`;
  };

  const ctrlKey = (roomId: string, paneId: string) => `${roomId}:${paneId}`;

  const stopPane = (roomId: string, paneId: string) => {
    const key = ctrlKey(roomId, paneId);
    const ctrl = controllersRef.current.get(key);
    if (ctrl) {
      ctrl.abort();
      controllersRef.current.delete(key);
    }
    onUpdateRoomPanes(roomId, (prev) =>
      prev.map((pane) => {
        if (pane.id !== paneId) return pane;
        return {
          ...pane,
          isStreaming: false,
          messages: pane.messages.map((m) => (m.streaming ? { ...m, streaming: false } : m)),
        };
      }),
    );
  };

  const stopAllPanes = (roomId: string) => {
    for (const [key, ctrl] of controllersRef.current.entries()) {
      if (key.startsWith(`${roomId}:`)) {
        ctrl.abort();
        controllersRef.current.delete(key);
      }
    }
    onUpdateRoomPanes(roomId, (prev) =>
      prev.map((pane) => ({
        ...pane,
        isStreaming: false,
        messages: pane.messages.map((m) => (m.streaming ? { ...m, streaming: false } : m)),
      })),
    );
  };

  const runPaneStream = async (
    roomId: string,
    paneId: string,
    modelId: string,
    paneVariant: RoutingVariant,
    historyBeforeAssistant: ChatMessage[],
    assistantMsgId: string,
  ) => {
    const key = ctrlKey(roomId, paneId);
    const existing = controllersRef.current.get(key);
    if (existing) existing.abort();
    const controller = new AbortController();
    controllersRef.current.set(key, controller);

    const effectiveVariant: RoutingVariant = paneVariant || params.variant;
    const payloadMessages = toOpenAIMessages(params.systemPrompt, historyBeforeAssistant);
    const modelMeta = models.find((m) => m.id === modelId);

    try {
      const result = await streamChatCompletion(
        apiCtx,
        {
          model: modelId,
          messages: payloadMessages,
          temperature: params.temperature,
          topP: params.topP,
          maxTokens: params.maxTokens,
          reasoningEffort: params.reasoningEffort,
        },
        {
          variant: effectiveVariant,
          regionTag: params.regionTag,
          sessionAffinity: params.sessionAffinity,
          sessionId: params.sessionId,
        },
        (chunk) => {
          onUpdateRoomPanes(roomId, (prev) =>
            prev.map((pane) => {
              if (pane.id !== paneId) return pane;
              return {
                ...pane,
                messages: pane.messages.map((m) => {
                  if (m.id !== assistantMsgId) return m;
                  const nextTelemetry: MessageTelemetry = {
                    ttftMs: m.telemetry?.ttftMs ?? null,
                    totalMs: m.telemetry?.totalMs ?? null,
                    tokensPerSec: m.telemetry?.tokensPerSec ?? null,
                    promptTokens: chunk.usage?.prompt_tokens ?? m.telemetry?.promptTokens ?? null,
                    completionTokens:
                      chunk.usage?.completion_tokens ?? m.telemetry?.completionTokens ?? null,
                    totalTokens: chunk.usage?.total_tokens ?? m.telemetry?.totalTokens ?? null,
                    costUsd: chunk.headers?.costUsd ? chunk.headers.costUsd : (m.telemetry?.costUsd ?? null),
                    provider: chunk.headers?.provider ?? m.telemetry?.provider ?? null,
                    region: chunk.headers?.region ?? m.telemetry?.region ?? null,
                    resolvedModel: chunk.headers?.model ?? m.telemetry?.resolvedModel ?? null,
                    overheadUs: chunk.headers?.overheadUs ?? m.telemetry?.overheadUs ?? null,
                    cacheStatus: chunk.headers?.cache ?? m.telemetry?.cacheStatus ?? null,
                  };
                  return {
                    ...m,
                    content: chunk.contentDelta ? m.content + chunk.contentDelta : m.content,
                    reasoning: chunk.reasoningDelta
                      ? (m.reasoning || '') + chunk.reasoningDelta
                      : m.reasoning,
                    telemetry: nextTelemetry,
                  };
                }),
              };
            }),
          );
        },
        controller.signal,
      );

      const finalCost =
        result.costUsd !== null
          ? result.costUsd
          : estimateCostFromModel(modelMeta, result.promptTokens, result.completionTokens);

      const finalTelemetry: MessageTelemetry = {
        ttftMs: result.ttftMs,
        totalMs: result.totalMs,
        tokensPerSec: result.tokensPerSec,
        promptTokens: result.promptTokens,
        completionTokens: result.completionTokens,
        totalTokens: result.totalTokens,
        costUsd: finalCost,
        provider: result.provider || modelMeta?.provider || null,
        region: result.region,
        resolvedModel: result.resolvedModel || applyModelVariant(modelId, effectiveVariant),
        overheadUs: result.overheadUs,
        cacheStatus: result.cacheStatus,
      };

      onUpdateRoomPanes(roomId, (prev) =>
        prev.map((pane) => {
          if (pane.id !== paneId) return pane;
          return {
            ...pane,
            isStreaming: false,
            messages: pane.messages.map((m) =>
              m.id === assistantMsgId
                ? {
                    ...m,
                    content: result.content || m.content,
                    reasoning: result.reasoning || m.reasoning,
                    reasoningDurationMs: result.reasoningDurationMs,
                    streaming: false,
                    telemetry: finalTelemetry,
                  }
                : m,
            ),
          };
        }),
      );

      onRecordSessionRun({
        id: makeId('run'),
        timestamp: new Date().toISOString(),
        model: finalTelemetry.resolvedModel || modelId,
        provider: finalTelemetry.provider || 'ogem',
        region: finalTelemetry.region || '',
        promptTokens: result.promptTokens ?? 0,
        completionTokens: result.completionTokens ?? 0,
        totalTokens: result.totalTokens ?? 0,
        costUsd: finalCost ?? 0,
        latencyMs: result.latencyMs ?? result.totalMs,
        overheadUs: result.overheadUs,
        status: result.status,
        cache: result.cacheStatus || '',
        source: 'session',
      });
    } catch (err) {
      if (controller.signal.aborted) {
        return;
      }
      let errMessage = err instanceof Error ? err.message : 'Request failed';
      if (err instanceof ApiError && err.status === 402) {
        errMessage = t.chat.budgetExceeded;
      }
      onUpdateRoomPanes(roomId, (prev) =>
        prev.map((pane) => {
          if (pane.id !== paneId) return pane;
          return {
            ...pane,
            isStreaming: false,
            messages: pane.messages.map((m) =>
              m.id === assistantMsgId ? { ...m, streaming: false, error: errMessage } : m,
            ),
          };
        }),
      );
    } finally {
      if (controllersRef.current.get(key) === controller) {
        controllersRef.current.delete(key);
      }
    }
  };

  const sendPromptText = (overridePrompt?: string) => {
    const promptText = (overridePrompt !== undefined ? overridePrompt : draft).trim();
    const currentImages =
      overridePrompt !== undefined
        ? undefined
        : attachments.length > 0
          ? [...attachments]
          : undefined;
    if (!promptText && (!currentImages || currentImages.length === 0)) return;

    const targetPanes = syncPrompts
      ? panes.filter((p) => Boolean(p.modelId))
      : panes.slice(0, 1).filter((p) => Boolean(p.modelId));

    if (targetPanes.length === 0) return;

    const now = Date.now();
    const launchJobs = targetPanes.map((pane) => {
      const userMsg: ChatMessage = {
        id: makeId('usr'),
        role: 'user',
        content: promptText,
        images: currentImages,
        createdAt: now,
      };
      const assistantMsgId = makeId('ast');
      const assistantMsg: ChatMessage = {
        id: assistantMsgId,
        role: 'assistant',
        content: '',
        createdAt: now,
        streaming: true,
      };
      const historyBeforeAssistant = [...pane.messages, userMsg];
      return {
        paneId: pane.id,
        modelId: pane.modelId,
        variant: pane.variant,
        history: historyBeforeAssistant,
        assistantMsgId,
        assistantMsg,
      };
    });

    const jobsByPaneId = new Map(launchJobs.map((j) => [j.paneId, j]));
    const autoTitle = !hasAnyMessages && promptText ? summarizeRoomTitle(promptText) : undefined;

    onUpdateRoomPanes(
      currentRoomId,
      (prev) =>
        prev.map((pane) => {
          const job = jobsByPaneId.get(pane.id);
          if (!job) return pane;
          return {
            ...pane,
            isStreaming: true,
            messages: [...job.history, job.assistantMsg],
          };
        }),
      autoTitle,
    );

    if (overridePrompt === undefined) {
      setDraft('');
      setAttachments([]);
      if (textareaRef.current) {
        textareaRef.current.style.height = 'auto';
      }
    }

    for (const job of launchJobs) {
      void runPaneStream(
        currentRoomId,
        job.paneId,
        job.modelId,
        job.variant,
        job.history,
        job.assistantMsgId,
      );
    }
  };

  const handleRetryPane = (paneId: string, upToMsgId?: string) => {
    const target = panes.find((p) => p.id === paneId);
    if (!target || !target.modelId) return;

    let searchEnd = target.messages.length - 1;
    if (upToMsgId) {
      const targetIdx = target.messages.findIndex((m) => m.id === upToMsgId);
      if (targetIdx >= 0) searchEnd = targetIdx;
    }

    let lastUserIdx = -1;
    for (let i = searchEnd; i >= 0; i -= 1) {
      if (target.messages[i].role === 'user') {
        lastUserIdx = i;
        break;
      }
    }
    if (lastUserIdx < 0) return;

    const historyBeforeAssistant = target.messages.slice(0, lastUserIdx + 1);
    const assistantMsgId = makeId('ast');
    const freshAssistant: ChatMessage = {
      id: assistantMsgId,
      role: 'assistant',
      content: '',
      createdAt: Date.now(),
      streaming: true,
    };

    onUpdateRoomPanes(currentRoomId, (prev) =>
      prev.map((pane) =>
        pane.id === paneId
          ? { ...pane, isStreaming: true, messages: [...historyBeforeAssistant, freshAssistant] }
          : pane,
      ),
    );

    void runPaneStream(
      currentRoomId,
      target.id,
      target.modelId,
      target.variant,
      historyBeforeAssistant,
      assistantMsgId,
    );
  };

  const handleAddPane = () => {
    if (panes.length >= 4) return;
    const usedIds = new Set(panes.map((p) => p.modelId));
    const nextModel = models.find((m) => !usedIds.has(m.id)) ?? models[0];
    onUpdateRoomPanes(currentRoomId, (prev) => [
      ...prev,
      {
        id: makeId('pane'),
        modelId: nextModel?.id || '',
        variant: '',
        messages: [],
        isStreaming: false,
      },
    ]);
  };

  const handleRemovePane = (paneId: string) => {
    if (panes.length <= 1) return;
    stopPane(currentRoomId, paneId);
    onUpdateRoomPanes(currentRoomId, (prev) => prev.filter((p) => p.id !== paneId));
  };

  const handleClearAll = () => {
    stopAllPanes(currentRoomId);
    onUpdateRoomPanes(currentRoomId, (prev) =>
      prev.map((p) => ({ ...p, messages: [], isStreaming: false })),
    );
  };

  const handleExportMarkdown = () => {
    const md = exportRoomToMarkdown(activeRoom?.title || t.chat.untitledRoom, panes);
    try {
      const blob = new Blob([md], { type: 'text/markdown;charset=utf-8' });
      const url = URL.createObjectURL(blob);
      const a = document.createElement('a');
      a.href = url;
      a.download = `ogem-room-${Date.now()}.md`;
      a.click();
      URL.revokeObjectURL(url);
      setExportedFeedback(true);
      setTimeout(() => setExportedFeedback(false), 1600);
    } catch {
      // Ignore download failure in sandboxed iframes; copy fallback
      void navigator.clipboard?.writeText(md);
    }
  };

  const handleFileChange = (event: React.ChangeEvent<HTMLInputElement>) => {
    const files = event.target.files;
    if (!files || files.length === 0) return;
    for (const file of Array.from(files)) {
      if (!file.type.startsWith('image/')) continue;
      const reader = new FileReader();
      reader.onload = () => {
        if (typeof reader.result === 'string') {
          const dataUrl = reader.result;
          setAttachments((prev) => [
            ...prev.slice(0, 3),
            { id: makeId('img'), name: file.name, dataUrl },
          ]);
        }
      };
      reader.readAsDataURL(file);
    }
    event.target.value = '';
  };

  const handleCopyMessage = async (msgId: string, content: string) => {
    try {
      await navigator.clipboard.writeText(content);
      setCopiedMsgId(msgId);
      setTimeout(() => setCopiedMsgId(null), 1500);
    } catch {
      // Clipboard unavailable
    }
  };

  const primaryPane = panes[0];
  const paneGridClass = `chat-panes chat-panes--${Math.min(Math.max(panes.length, 1), 4)}`;

  const modelLookup = new Map(models.map((m) => [m.id, m]));

  const renderSidebarBody = () => (
    <div className="room-sidebar__inner">
      <button
        type="button"
        className="btn room-sidebar__new-btn"
        onClick={() => onCreateRoom()}
      >
        <MessageSquarePlus size={14} strokeWidth={1.75} aria-hidden="true" />
        <span>{t.chat.newRoom}</span>
      </button>

      <div className="room-sidebar__section">
        <div className="room-sidebar__label">{t.chat.roomsSection}</div>
        <div className="room-list">
          {rooms.map((room) => {
            const isActive = room.id === currentRoomId;
            const turns = Math.max(
              0,
              ...room.panes.map((p) => p.messages.filter((m) => m.role === 'user').length),
            );
            const roomProviders = Array.from(
              new Set(
                room.panes
                  .map((p) => modelLookup.get(p.modelId)?.canonicalProvider || p.modelId.split('/')[0])
                  .filter(Boolean),
              ),
            ).slice(0, 3);

            return (
              <div
                key={room.id}
                className={isActive ? 'room-item room-item--active' : 'room-item'}
                onClick={() => onSelectRoom(room.id)}
              >
                <div className="room-item__main">
                  <div className="room-item__title">{room.title || t.chat.untitledRoom}</div>
                  <div className="room-item__meta">
                    <span className="room-item__icons">
                      {roomProviders.map((prov) => (
                        <ProviderIcon key={prov} provider={prov} size={12} />
                      ))}
                    </span>
                    <span className="mono tabular">
                      {room.panes.length}× · {turns} {t.chat.turnsUnit}
                    </span>
                  </div>
                </div>
                {rooms.length > 1 && (
                  <button
                    type="button"
                    className="room-item__delete"
                    aria-label={t.chat.deleteRoom}
                    title={t.chat.deleteRoom}
                    onClick={(ev) => {
                      ev.stopPropagation();
                      stopAllPanes(room.id);
                      onDeleteRoom(room.id);
                    }}
                  >
                    <Trash2 size={12} strokeWidth={1.75} aria-hidden="true" />
                  </button>
                )}
              </div>
            );
          })}
        </div>
      </div>

      <div className="room-sidebar__section">
        <div className="room-sidebar__label">{t.chat.matchupsSection}</div>
        <div className="matchup-list">
          <button
            type="button"
            className="matchup-btn"
            onClick={() => onRunMatchup('frontier')}
          >
            <Sparkles size={13} strokeWidth={1.75} aria-hidden="true" />
            <span>{t.chat.matchupFrontier}</span>
          </button>
          <button type="button" className="matchup-btn" onClick={() => onRunMatchup('fast')}>
            <Zap size={13} strokeWidth={1.75} aria-hidden="true" />
            <span>{t.chat.matchupFast}</span>
          </button>
          <button type="button" className="matchup-btn" onClick={() => onRunMatchup('cost')}>
            <DollarSign size={13} strokeWidth={1.75} aria-hidden="true" />
            <span>{t.chat.matchupCost}</span>
          </button>
          <button
            type="button"
            className="matchup-btn"
            onClick={() => onRunMatchup('reasoning')}
          >
            <Brain size={13} strokeWidth={1.75} aria-hidden="true" />
            <span>{t.chat.matchupReasoning}</span>
          </button>
        </div>
      </div>
    </div>
  );

  return (
    <div className={sidebarOpen ? 'chat-shell chat-shell--sidebar-open' : 'chat-shell'}>
      {/* Collapsible 248px Left Room Sidebar */}
      {sidebarOpen && (
        <aside className="room-sidebar" aria-label={t.chat.roomsSection}>
          {renderSidebarBody()}
        </aside>
      )}

      {/* Main Chat Room Stage */}
      <div className="chat-workbench">
        <div className="chat-toolbar">
          <div className="chat-toolbar__left">
            <button
              type="button"
              className={sidebarOpen ? 'btn btn--sm toggle-chip--active' : 'btn btn--sm btn--ghost'}
              onClick={() => setSidebarOpen((v) => !v)}
              aria-expanded={sidebarOpen}
              aria-label={t.chat.toggleSidebar}
              title={t.chat.toggleSidebar}
            >
              <PanelLeft size={14} strokeWidth={1.75} aria-hidden="true" />
            </button>
            <h1 className="chat-toolbar__title">{activeRoom?.title || t.chat.title}</h1>
            <button
              type="button"
              className="btn btn--sm"
              disabled={panes.length >= 4}
              title={panes.length >= 4 ? t.chat.paneCountLimit : t.chat.addModel}
              onClick={handleAddPane}
            >
              <Plus size={13} strokeWidth={1.75} aria-hidden="true" />
              <span>{t.chat.addModel}</span>
            </button>
            <button
              type="button"
              className={syncPrompts ? 'toggle-chip toggle-chip--active' : 'toggle-chip'}
              aria-pressed={syncPrompts}
              onClick={() => setSyncPrompts((prev) => !prev)}
            >
              <Link2 size={13} strokeWidth={1.75} aria-hidden="true" />
              <span>{t.chat.syncPrompts}</span>
            </button>
          </div>

          <div className="chat-toolbar__right">
            <button
              type="button"
              className={showParams ? 'toggle-chip toggle-chip--active' : 'toggle-chip'}
              aria-expanded={showParams}
              onClick={() => setShowParams((prev) => !prev)}
            >
              <SlidersHorizontal size={13} strokeWidth={1.75} aria-hidden="true" />
              <span>{t.chat.settings}</span>
            </button>
            <button
              type="button"
              className="btn btn--sm"
              onClick={() => setShowViewCode(true)}
            >
              <Code2 size={13} strokeWidth={1.75} aria-hidden="true" />
              <span>{t.chat.viewCode}</span>
            </button>
            {hasAnyMessages && (
              <button
                type="button"
                className="btn btn--sm btn--ghost"
                onClick={handleExportMarkdown}
              >
                {exportedFeedback ? (
                  <Check size={13} strokeWidth={1.75} aria-hidden="true" />
                ) : (
                  <Download size={13} strokeWidth={1.75} aria-hidden="true" />
                )}
                <span>{exportedFeedback ? t.chat.exported : t.chat.exportMarkdown}</span>
              </button>
            )}
            <button
              type="button"
              className="btn btn--sm btn--ghost"
              disabled={!hasAnyMessages && !anyStreaming}
              onClick={handleClearAll}
            >
              <Trash2 size={13} strokeWidth={1.75} aria-hidden="true" />
              <span>{t.chat.clearAll}</span>
            </button>
          </div>
        </div>

        <div className={showParams ? 'chat-body chat-body--with-params' : 'chat-body'}>
          <div className="chat-stage">
            {!hasAnyMessages ? (
              <div className="launchpad">
                {/* Active Pane Model Selector Strip */}
                <div className="launchpad__selector-strip">
                  {panes.map((pane, idx) => (
                    <div key={pane.id} className="launchpad-pane-chip">
                      <ModelPicker
                        models={chatModels}
                        value={pane.modelId}
                        onChange={(nextModelId) => {
                          onUpdateRoomPanes(currentRoomId, (prev) =>
                            prev.map((p) =>
                              p.id === pane.id ? { ...p, modelId: nextModelId } : p,
                            ),
                          );
                        }}
                        placeholder={t.chat.selectModel}
                        searchPlaceholder={t.chat.searchModels}
                        emptyText={t.chat.noModelsLoaded}
                        freeLabel={t.models.freeLabel}
                        align={idx === panes.length - 1 && panes.length > 1 ? 'right' : 'left'}
                      />
                      <select
                        aria-label={t.chat.routingVariant}
                        className={
                          pane.variant ? 'variant-select variant-select--active' : 'variant-select'
                        }
                        value={pane.variant}
                        onChange={(e) => {
                          const nextVariant = e.target.value as RoutingVariant;
                          onUpdateRoomPanes(currentRoomId, (prev) =>
                            prev.map((p) =>
                              p.id === pane.id ? { ...p, variant: nextVariant } : p,
                            ),
                          );
                        }}
                      >
                        {VARIANTS.map((v) => (
                          <option key={v || 'default'} value={v}>
                            {v || t.chat.variantDefault}
                          </option>
                        ))}
                      </select>
                      {panes.length > 1 && (
                        <button
                          type="button"
                          className="btn btn--ghost btn--icon-sm"
                          title={t.chat.removePane}
                          aria-label={t.chat.removePane}
                          onClick={() => handleRemovePane(pane.id)}
                        >
                          <X size={13} strokeWidth={1.75} aria-hidden="true" />
                        </button>
                      )}
                    </div>
                  ))}
                </div>

                {/* Purposeful Room Launchpad Body */}
                <div className="launchpad__center">
                  <div className="launchpad__roster">
                    {panes.map((pane) => {
                      const meta = modelLookup.get(pane.modelId);
                      const effModel = applyModelVariant(
                        pane.modelId || t.chat.selectModel,
                        pane.variant || params.variant,
                      );
                      return (
                        <div key={pane.id} className="launchpad-model-pill">
                          <ProviderIcon
                            provider={meta?.canonicalProvider || pane.modelId.split('/')[0]}
                            size={15}
                          />
                          <span className="launchpad-model-pill__id mono">{effModel}</span>
                          {meta && (
                            <span className="launchpad-model-pill__meta mono tabular">
                              {formatContext(meta.contextLength)} ·{' '}
                              {formatCompactPricePair(meta, t.models.freeLabel)}
                            </span>
                          )}
                        </div>
                      );
                    })}
                  </div>

                  <div className="launchpad__intro">
                    <h2 className="launchpad__title">{t.chat.launchpadTitle}</h2>
                    <p className="launchpad__subtitle">{t.chat.launchpadSubtitle}</p>
                  </div>

                  <div className="launchpad__grid">
                    {t.chat.starterPrompts.map((starter) => (
                      <button
                        key={starter.label}
                        type="button"
                        className="starter-card"
                        disabled={panes.every((p) => !p.modelId)}
                        onClick={() => sendPromptText(starter.prompt)}
                      >
                        <div className="starter-card__top">
                          <span className="starter-card__cat mono">{starter.category}</span>
                          <ArrowUpRight
                            size={14}
                            strokeWidth={1.75}
                            className="starter-card__arrow"
                            aria-hidden="true"
                          />
                        </div>
                        <div className="starter-card__title">{starter.label}</div>
                        <p className="starter-card__preview">{starter.preview}</p>
                      </button>
                    ))}
                  </div>
                </div>
              </div>
            ) : (
              <div className={paneGridClass}>
                {panes.map((pane, idx) => {
                  const hasUserTurn = pane.messages.some((m) => m.role === 'user');
                  const paneModel = modelLookup.get(pane.modelId);
                  return (
                    <section
                      key={pane.id}
                      className="chat-pane"
                      aria-label={pane.modelId || t.chat.selectModel}
                    >
                      <div className="chat-pane__head">
                        <div className="chat-pane__selector">
                          <ModelPicker
                            models={chatModels}
                            value={pane.modelId}
                            onChange={(nextModelId) => {
                              onUpdateRoomPanes(currentRoomId, (prev) =>
                                prev.map((p) =>
                                  p.id === pane.id ? { ...p, modelId: nextModelId } : p,
                                ),
                              );
                            }}
                            placeholder={t.chat.selectModel}
                            searchPlaceholder={t.chat.searchModels}
                            emptyText={t.chat.noModelsLoaded}
                            freeLabel={t.models.freeLabel}
                            disabled={pane.isStreaming}
                            align={idx === panes.length - 1 && panes.length > 1 ? 'right' : 'left'}
                          />
                          <select
                            aria-label={t.chat.routingVariant}
                            className={
                              pane.variant
                                ? 'variant-select variant-select--active'
                                : 'variant-select'
                            }
                            value={pane.variant}
                            disabled={pane.isStreaming}
                            onChange={(e) => {
                              const nextVariant = e.target.value as RoutingVariant;
                              onUpdateRoomPanes(currentRoomId, (prev) =>
                                prev.map((p) =>
                                  p.id === pane.id ? { ...p, variant: nextVariant } : p,
                                ),
                              );
                            }}
                          >
                            {VARIANTS.map((v) => (
                              <option key={v || 'default'} value={v}>
                                {v || t.chat.variantDefault}
                              </option>
                            ))}
                          </select>
                        </div>

                        <div className="chat-pane__actions">
                          {pane.isStreaming ? (
                            <button
                              type="button"
                              className="btn btn--sm btn--danger"
                              onClick={() => stopPane(currentRoomId, pane.id)}
                            >
                              <Square size={11} strokeWidth={1.75} aria-hidden="true" />
                              <span>{t.chat.stop}</span>
                            </button>
                          ) : (
                            hasUserTurn && (
                              <button
                                type="button"
                                className="btn btn--ghost btn--icon-sm"
                                title={t.chat.retry}
                                aria-label={t.chat.retry}
                                onClick={() => handleRetryPane(pane.id)}
                              >
                                <RotateCcw size={13} strokeWidth={1.75} aria-hidden="true" />
                              </button>
                            )
                          )}

                          {panes.length > 1 && (
                            <button
                              type="button"
                              className="btn btn--ghost btn--icon-sm"
                              title={t.chat.removePane}
                              aria-label={t.chat.removePane}
                              onClick={() => handleRemovePane(pane.id)}
                            >
                              <X size={14} strokeWidth={1.75} aria-hidden="true" />
                            </button>
                          )}
                        </div>
                      </div>

                      <div className="chat-pane__messages">
                        {pane.messages.map((msg) => (
                          <article
                            key={msg.id}
                            className={
                              msg.role === 'user'
                                ? 'msg-block msg-block--user'
                                : 'msg-block msg-block--assistant'
                            }
                          >
                            <div className="msg-block__meta">
                              <span
                                className={
                                  msg.role === 'assistant'
                                    ? 'msg-block__role msg-block__role--assistant'
                                    : 'msg-block__role'
                                }
                              >
                                {msg.role === 'assistant' && (
                                  <ProviderIcon
                                    provider={
                                      paneModel?.canonicalProvider || pane.modelId.split('/')[0]
                                    }
                                    size={13}
                                  />
                                )}
                                <span>
                                  {msg.role === 'user'
                                    ? 'USER'
                                    : msg.telemetry?.resolvedModel || pane.modelId || 'ASSISTANT'}
                                </span>
                              </span>

                              {msg.role === 'assistant' && !msg.streaming && (
                                <div className="msg-block__actions">
                                  {msg.content && (
                                    <button
                                      type="button"
                                      className="btn btn--ghost btn--sm"
                                      onClick={() => handleCopyMessage(msg.id, msg.content)}
                                    >
                                      {copiedMsgId === msg.id ? (
                                        <Check size={12} strokeWidth={1.75} aria-hidden="true" />
                                      ) : (
                                        <Copy size={12} strokeWidth={1.75} aria-hidden="true" />
                                      )}
                                      <span>
                                        {copiedMsgId === msg.id ? t.chat.copied : t.chat.copy}
                                      </span>
                                    </button>
                                  )}
                                  <button
                                    type="button"
                                    className="btn btn--ghost btn--sm"
                                    onClick={() => handleRetryPane(pane.id, msg.id)}
                                  >
                                    <RotateCcw size={12} strokeWidth={1.75} aria-hidden="true" />
                                    <span>{t.chat.regenerate}</span>
                                  </button>
                                </div>
                              )}
                            </div>

                            {msg.role === 'user' ? (
                              <>
                                {msg.content && <p className="msg-user-text">{msg.content}</p>}
                                {msg.images && msg.images.length > 0 && (
                                  <div className="msg-block__images">
                                    {msg.images.map((img) => (
                                      <img
                                        key={img.id}
                                        src={img.dataUrl}
                                        alt={img.name}
                                        className="msg-block__thumb"
                                      />
                                    ))}
                                  </div>
                                )}
                              </>
                            ) : (
                              <>
                                {msg.reasoning && (
                                  <ReasoningDisclosure
                                    reasoning={msg.reasoning}
                                    durationMs={msg.reasoningDurationMs}
                                    streaming={msg.streaming && !msg.content}
                                    label={t.chat.thinkingLabel}
                                    streamingLabel={t.chat.thinkingStreaming}
                                  />
                                )}
                                {msg.error ? (
                                  <div className="msg-error">{msg.error}</div>
                                ) : msg.content ? (
                                  <MarkdownContent
                                    content={msg.content}
                                    copyLabel={t.chat.copy}
                                    copiedLabel={t.chat.copied}
                                  />
                                ) : msg.streaming ? (
                                  <span className="streaming-pulse mono">…</span>
                                ) : null}
                                {msg.telemetry && !msg.streaming && (
                                  <TelemetryFooter telemetry={msg.telemetry} />
                                )}
                              </>
                            )}
                          </article>
                        ))}
                      </div>
                    </section>
                  );
                })}
              </div>
            )}
          </div>

          {showParams && (
            <aside className="params-panel" aria-label={t.chat.paramsTitle}>
              <div className="params-panel__head">
                <h2 className="params-panel__title">{t.chat.paramsTitle}</h2>
                <button
                  type="button"
                  className="btn btn--ghost btn--icon-sm"
                  aria-label={t.viewCode.close}
                  onClick={() => setShowParams(false)}
                >
                  <X size={14} strokeWidth={1.75} aria-hidden="true" />
                </button>
              </div>

              <div className="params-group">
                <label htmlFor="param-system" className="params-label">
                  {t.chat.systemPrompt}
                </label>
                <textarea
                  id="param-system"
                  className="textarea"
                  rows={3}
                  value={params.systemPrompt}
                  placeholder={t.chat.systemPromptPlaceholder}
                  onChange={(e) => setParams((prev) => ({ ...prev, systemPrompt: e.target.value }))}
                />
              </div>

              <div className="params-group">
                <div className="params-label-row">
                  <label htmlFor="param-temp" className="params-label">
                    {t.chat.temperature}
                  </label>
                  <span className="params-val">
                    {params.temperature === null ? (
                      t.chat.modelDefault
                    ) : (
                      <button
                        type="button"
                        className="btn btn--ghost btn--sm"
                        title={t.chat.modelDefault}
                        onClick={() => setParams((prev) => ({ ...prev, temperature: null }))}
                      >
                        {params.temperature.toFixed(2)} ×
                      </button>
                    )}
                  </span>
                </div>
                <input
                  id="param-temp"
                  type="range"
                  min="0"
                  max="2"
                  step="0.05"
                  className="params-slider"
                  value={params.temperature ?? 1}
                  onChange={(e) =>
                    setParams((prev) => ({ ...prev, temperature: Number(e.target.value) }))
                  }
                />
              </div>

              <div className="params-group">
                <div className="params-label-row">
                  <label htmlFor="param-topp" className="params-label">
                    {t.chat.topP}
                  </label>
                  <span className="params-val">
                    {params.topP === null ? (
                      t.chat.modelDefault
                    ) : (
                      <button
                        type="button"
                        className="btn btn--ghost btn--sm"
                        title={t.chat.modelDefault}
                        onClick={() => setParams((prev) => ({ ...prev, topP: null }))}
                      >
                        {params.topP.toFixed(2)} ×
                      </button>
                    )}
                  </span>
                </div>
                <input
                  id="param-topp"
                  type="range"
                  min="0"
                  max="1"
                  step="0.05"
                  className="params-slider"
                  value={params.topP ?? 1}
                  onChange={(e) => setParams((prev) => ({ ...prev, topP: Number(e.target.value) }))}
                />
              </div>

              <div className="params-group">
                <label htmlFor="param-max-tokens" className="params-label">
                  {t.chat.maxTokens}
                </label>
                <input
                  id="param-max-tokens"
                  type="number"
                  min="64"
                  max="32768"
                  step="64"
                  className="input mono"
                  value={params.maxTokens}
                  onChange={(e) => {
                    const val = Math.max(64, Math.min(32768, Number(e.target.value) || 2048));
                    setParams((prev) => ({ ...prev, maxTokens: val }));
                  }}
                />
              </div>

              <div className="params-group">
                <label htmlFor="param-reasoning" className="params-label">
                  {t.chat.reasoningEffort}
                </label>
                <select
                  id="param-reasoning"
                  className="select mono"
                  value={params.reasoningEffort}
                  onChange={(e) =>
                    setParams((prev) => ({
                      ...prev,
                      reasoningEffort: e.target.value as ReasoningEffort,
                    }))
                  }
                >
                  {REASONING_EFFORTS.map((level) => (
                    <option key={level} value={level}>
                      {level}
                    </option>
                  ))}
                </select>
              </div>

              <div className="params-divider" />
              <div className="params-section-label">{t.chat.routingSection}</div>

              <div className="params-group">
                <label htmlFor="param-variant" className="params-label">
                  {t.chat.routingVariant}
                </label>
                <select
                  id="param-variant"
                  className="select mono"
                  value={params.variant}
                  onChange={(e) =>
                    setParams((prev) => ({ ...prev, variant: e.target.value as RoutingVariant }))
                  }
                >
                  {VARIANTS.map((v) => (
                    <option key={v || 'default'} value={v}>
                      {v || t.chat.variantDefault}
                    </option>
                  ))}
                </select>
              </div>

              <div className="params-group">
                <label htmlFor="param-region" className="params-label">
                  {t.chat.regionTag}
                </label>
                <select
                  id="param-region"
                  className="select mono"
                  value={params.regionTag}
                  onChange={(e) =>
                    setParams((prev) => ({ ...prev, regionTag: e.target.value as RegionTag }))
                  }
                >
                  {REGION_TAGS.map((tag) => (
                    <option key={tag || 'none'} value={tag}>
                      {tag || t.chat.regionNone}
                    </option>
                  ))}
                </select>
              </div>

              <div className="params-group">
                <div className="switch-row">
                  <label htmlFor="param-session-affinity" className="params-label">
                    {t.chat.sessionAffinity}
                  </label>
                  <input
                    id="param-session-affinity"
                    type="checkbox"
                    checked={params.sessionAffinity}
                    onChange={(e) =>
                      setParams((prev) => ({
                        ...prev,
                        sessionAffinity: e.target.checked,
                        sessionId: prev.sessionId || createSessionId(),
                      }))
                    }
                  />
                </div>
                <p className="params-hint">{t.chat.sessionAffinityHint}</p>
                {params.sessionAffinity && (
                  <div className="switch-row">
                    <span className="tag">{params.sessionId}</span>
                    <button
                      type="button"
                      className="btn btn--sm btn--ghost"
                      onClick={() =>
                        setParams((prev) => ({ ...prev, sessionId: createSessionId() }))
                      }
                    >
                      <RefreshCw size={12} strokeWidth={1.75} aria-hidden="true" />
                      <span>{t.chat.newSession}</span>
                    </button>
                  </div>
                )}
              </div>
            </aside>
          )}
        </div>

        {/* Elevated Modern Composer */}
        <div className="composer">
          {attachments.length > 0 && (
            <div className="composer__attachments">
              {attachments.map((img) => (
                <div key={img.id} className="attachment-chip">
                  <img src={img.dataUrl} alt={img.name} className="attachment-chip__img" />
                  <span className="attachment-chip__name">{img.name}</span>
                  <button
                    type="button"
                    className="btn btn--ghost btn--icon-sm"
                    aria-label={t.chat.removeImage}
                    onClick={() =>
                      setAttachments((prev) => prev.filter((item) => item.id !== img.id))
                    }
                  >
                    <X size={12} strokeWidth={1.75} aria-hidden="true" />
                  </button>
                </div>
              ))}
            </div>
          )}

          <textarea
            ref={textareaRef}
            className="composer__input"
            rows={2}
            placeholder={t.chat.composerPlaceholder}
            value={draft}
            onChange={(e) => {
              setDraft(e.target.value);
              adjustTextareaHeight(e.target);
            }}
            onKeyDown={(e) => {
              if (e.key === 'Enter' && !e.shiftKey && !e.nativeEvent.isComposing) {
                e.preventDefault();
                sendPromptText();
              }
            }}
          />

          <div className="composer__footer">
            <div className="composer__footer-left">
              <input
                ref={fileInputRef}
                type="file"
                accept="image/*"
                multiple
                className="sr-only"
                onChange={handleFileChange}
              />
              <button
                type="button"
                className="btn btn--sm btn--ghost"
                onClick={() => fileInputRef.current?.click()}
              >
                <ImagePlus size={14} strokeWidth={1.75} aria-hidden="true" />
                <span>{t.chat.attachImage}</span>
              </button>

              {/* Clickable active parameter indicator chips */}
              <div className="composer-param-chips">
                <button
                  type="button"
                  className="param-indicator-chip"
                  onClick={() => setShowParams((v) => !v)}
                  title={t.chat.paramsTitle}
                >
                  temp {params.temperature === null ? 'default' : params.temperature.toFixed(1)}
                </button>
                <button
                  type="button"
                  className="param-indicator-chip"
                  onClick={() => setShowParams((v) => !v)}
                  title={t.chat.paramsTitle}
                >
                  max {params.maxTokens}
                </button>
                {params.variant && (
                  <button
                    type="button"
                    className="param-indicator-chip param-indicator-chip--accent"
                    onClick={() => setShowParams((v) => !v)}
                  >
                    {params.variant}
                  </button>
                )}
                {params.regionTag && (
                  <button
                    type="button"
                    className="param-indicator-chip param-indicator-chip--accent"
                    onClick={() => setShowParams((v) => !v)}
                  >
                    tag:{params.regionTag}
                  </button>
                )}
                {params.systemPrompt.trim() && (
                  <button
                    type="button"
                    className="param-indicator-chip param-indicator-chip--accent"
                    onClick={() => setShowParams((v) => !v)}
                  >
                    sys
                  </button>
                )}
              </div>

              {!syncPrompts && <span className="composer__hint">{t.chat.sendSingleHint}</span>}
            </div>

            <div className="composer__footer-right">
              {anyStreaming ? (
                <button
                  type="button"
                  className="btn btn--danger"
                  onClick={() => stopAllPanes(currentRoomId)}
                >
                  <Square size={12} strokeWidth={1.75} aria-hidden="true" />
                  <span>{t.chat.stop}</span>
                </button>
              ) : (
                <button
                  type="button"
                  className="btn btn--primary"
                  disabled={
                    (!draft.trim() && attachments.length === 0) ||
                    panes.every((p) => !p.modelId)
                  }
                  onClick={() => sendPromptText()}
                >
                  <Send size={13} strokeWidth={1.75} aria-hidden="true" />
                  <span>{t.chat.send}</span>
                </button>
              )}
            </div>
          </div>
        </div>

        {showViewCode && (
          <Suspense fallback={null}>
            <ViewCodeModal
              open={showViewCode}
              onClose={() => setShowViewCode(false)}
              baseUrl={baseUrl}
              modelId={primaryPane?.modelId || models[0]?.id || 'anthropic/claude-sonnet-4'}
              messages={toOpenAIMessages(params.systemPrompt, primaryPane?.messages || [])}
              params={{
                ...params,
                variant: primaryPane?.variant || params.variant,
              }}
              t={t}
            />
          </Suspense>
        )}
      </div>
    </div>
  );
}
