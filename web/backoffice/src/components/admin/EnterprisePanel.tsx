import { useCallback, useEffect, useState } from 'react';
import {
  AlertTriangle,
  Bot,
  Check,
  Copy,
  KeyRound,
  Lock,
  OctagonX,
  Play,
  Plus,
  Power,
  RefreshCw,
  Search,
  Server,
  Shield,
  ShieldCheck,
  Trash2,
  X,
} from 'lucide-react';
import type { TranslationStrings } from '../../i18n';
import type { ApiClientContext } from '../../lib/api';
import {
  type A2AAdapterType,
  type A2AAgentItem,
  type GuardrailKind,
  type GuardrailMode,
  type GuardrailPolicyItem,
  type MCPAuthMode,
  type MCPServerItem,
  type MCPToolsetItem,
  type SCIMTokenItem,
  type SecretsManagerStatus,
  createSCIMToken,
  deleteA2AAgent,
  deleteGuardrailPolicy,
  deleteMCPServer,
  deleteSCIMToken,
  fetchSecretsStatus,
  isSubsystemUnavailableError,
  killA2AAgent,
  listA2AAgents,
  listGuardrailPolicies,
  listMCPServers,
  listMCPToolsets,
  listSCIMTokens,
  resumeA2AAgent,
  upsertA2AAgent,
  upsertGuardrailPolicy,
  upsertMCPServer,
} from '../../lib/adminApi';
import { fetchAuthConfig, hasAnyPermission } from '../../lib/auth';
import { formatFullTimestamp } from '../../lib/format';
import { resolveActiveBaseUrl } from '../../lib/host';
import type { AuthConfig, AuthUser } from '../../types';

interface EnterprisePanelProps {
  apiCtx: ApiClientContext;
  authUser: AuthUser | null;
  t: TranslationStrings;
}

const GUARDRAIL_KINDS: readonly GuardrailKind[] = [
  'presidio',
  'lakera',
  'azure_content_safety',
  'openai_moderation',
  'bedrock_guardrail',
  'pii',
  'prompt_injection',
  'keyword',
  'webhook',
];

const GUARDRAIL_MODES: readonly GuardrailMode[] = [
  'pre_call',
  'during_call',
  'post_call',
  'logging_only',
  'pre_mcp_call',
  'post_mcp_call',
];

const MCP_AUTH_MODES: readonly MCPAuthMode[] = [
  'none',
  'bearer',
  'static',
  'oauth2_client_credentials',
  'caller_passthrough',
  'byok',
];

const A2A_ADAPTERS: readonly A2AAdapterType[] = [
  'a2a',
  'vertex_agent',
  'bedrock_agentcore',
  'langgraph',
  'azure_foundry',
];

const GUARDRAIL_TEMPLATES: Record<GuardrailKind, string> = {
  presidio: JSON.stringify(
    {
      analyzer_url: 'https://presidio.example.com/analyze',
      score_threshold: 0.7,
      action: 'mask',
    },
    null,
    2,
  ),
  lakera: JSON.stringify(
    {
      api_key: '${secret:lakera_api_key}',
      action: 'block',
    },
    null,
    2,
  ),
  azure_content_safety: JSON.stringify(
    {
      endpoint: 'https://your-resource.cognitiveservices.azure.com',
      api_key: '${secret:azure_content_safety_key}',
      severity_threshold: 4,
      enable_prompt_shield: true,
      action: 'block',
    },
    null,
    2,
  ),
  openai_moderation: JSON.stringify(
    {
      api_key: '${secret:openai_api_key}',
      model: 'omni-moderation-latest',
      score_threshold: 0.7,
      action: 'block',
    },
    null,
    2,
  ),
  bedrock_guardrail: JSON.stringify(
    {
      guardrail_id: 'your-guardrail-id',
      guardrail_version: 'DRAFT',
      region: 'us-east-1',
      action: 'block',
    },
    null,
    2,
  ),
  pii: JSON.stringify(
    {
      action: 'mask',
    },
    null,
    2,
  ),
  prompt_injection: JSON.stringify(
    {
      threshold: 0.7,
      action: 'block',
    },
    null,
    2,
  ),
  keyword: JSON.stringify(
    {
      keywords: ['confidential', 'internal-only'],
      action: 'block',
    },
    null,
    2,
  ),
  webhook: JSON.stringify(
    {
      url: 'https://guardrail.example.com/evaluate',
      failure_mode: 'closed',
    },
    null,
    2,
  ),
};

function parseCsvList(raw: string): string[] {
  return raw
    .split(/[,\n]/)
    .map((s) => s.trim())
    .filter(Boolean);
}

function formatOptionalTime(iso?: string | null): string {
  if (!iso || iso.startsWith('0001-01-01')) return '-';
  return formatFullTimestamp(iso);
}

type ConfirmDeleteState =
  | { kind: 'scim'; id: string; label: string }
  | { kind: 'guardrail'; id: string; label: string }
  | { kind: 'mcp'; name: string; label: string }
  | { kind: 'agent'; id: string; label: string };

export function EnterprisePanel({ apiCtx, authUser, t }: EnterprisePanelProps) {
  const canManageScim = hasAnyPermission(authUser, [
    'users:write',
    'config:write',
    'config:reload',
  ]);
  const canManagePolicies = hasAnyPermission(authUser, [
    'config:write',
    'config:reload',
  ]);

  const te = t.admin.enterprise;

  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);

  // Identity & Secrets state
  const [authCfg, setAuthCfg] = useState<AuthConfig | null>(null);
  const [secretsStatus, setSecretsStatus] = useState<SecretsManagerStatus | null>(null);
  const [secretsUnavailable, setSecretsUnavailable] = useState(false);

  // SCIM v2 Tokens state
  const [scimTokens, setScimTokens] = useState<SCIMTokenItem[]>([]);
  const [scimEnabled, setScimEnabled] = useState(true);
  const [scimUnavailable, setScimUnavailable] = useState(false);
  const [scimSecretBanner, setScimSecretBanner] = useState<{
    name: string;
    token: string;
  } | null>(null);
  const [copiedScimSecret, setCopiedScimSecret] = useState(false);

  // SCIM Create Modal
  const [scimModalOpen, setScimModalOpen] = useState(false);
  const [scimName, setScimName] = useState('');
  const [scimOrgId, setScimOrgId] = useState('');
  const [scimDomains, setScimDomains] = useState('');

  // Guardrail Policies state
  const [guardrails, setGuardrails] = useState<GuardrailPolicyItem[]>([]);
  const [guardrailsEnabled, setGuardrailsEnabled] = useState(true);
  const [guardrailsUnavailable, setGuardrailsUnavailable] = useState(false);
  const [guardrailSearch, setGuardrailSearch] = useState('');
  const [guardrailKindFilter, setGuardrailKindFilter] = useState('');
  const [guardrailModeFilter, setGuardrailModeFilter] = useState('');
  const [guardrailBusyId, setGuardrailBusyId] = useState<string | null>(null);

  // Guardrail Create Modal
  const [guardrailModalOpen, setGuardrailModalOpen] = useState(false);
  const [grName, setGrName] = useState('');
  const [grKind, setGrKind] = useState<GuardrailKind>('presidio');
  const [grMode, setGrMode] = useState<GuardrailMode>('pre_call');
  const [grScopeOrg, setGrScopeOrg] = useState('');
  const [grScopeTeam, setGrScopeTeam] = useState('');
  const [grScopeKey, setGrScopeKey] = useState('');
  const [grConfigJson, setGrConfigJson] = useState(GUARDRAIL_TEMPLATES.presidio);
  const [grJsonError, setGrJsonError] = useState<string | null>(null);
  const [grEnabled, setGrEnabled] = useState(true);

  // MCP Servers & Toolsets state
  const [mcpServers, setMcpServers] = useState<MCPServerItem[]>([]);
  const [mcpToolsets, setMcpToolsets] = useState<MCPToolsetItem[]>([]);
  const [mcpEnabled, setMcpEnabled] = useState(true);
  const [mcpUnavailable, setMcpUnavailable] = useState(false);

  // MCP Register Modal
  const [mcpModalOpen, setMcpModalOpen] = useState(false);
  const [mcpName, setMcpName] = useState('');
  const [mcpTransport, setMcpTransport] = useState<'streamable_http' | 'stdio'>('streamable_http');
  const [mcpUrl, setMcpUrl] = useState('');
  const [mcpCommand, setMcpCommand] = useState('');
  const [mcpArgs, setMcpArgs] = useState('');
  const [mcpAuthMode, setMcpAuthMode] = useState<MCPAuthMode>('none');
  const [mcpAuthToken, setMcpAuthToken] = useState('');
  const [mcpTokenUrl, setMcpTokenUrl] = useState('');
  const [mcpClientId, setMcpClientId] = useState('');
  const [mcpClientSecret, setMcpClientSecret] = useState('');
  const [mcpScopes, setMcpScopes] = useState('');
  const [mcpAllowPrivate, setMcpAllowPrivate] = useState(false);
  const [mcpServerEnabled, setMcpServerEnabled] = useState(true);

  // A2A Agents state
  const [agents, setAgents] = useState<A2AAgentItem[]>([]);
  const [agentsEnabled, setAgentsEnabled] = useState(true);
  const [agentsUnavailable, setAgentsUnavailable] = useState(false);
  const [agentBusyId, setAgentBusyId] = useState<string | null>(null);

  // A2A Register Modal
  const [agentModalOpen, setAgentModalOpen] = useState(false);
  const [agentName, setAgentName] = useState('');
  const [agentAdapter, setAgentAdapter] = useState<A2AAdapterType>('a2a');
  const [agentEndpoint, setAgentEndpoint] = useState('');
  const [agentDesc, setAgentDesc] = useState('');
  const [agentTeams, setAgentTeams] = useState('');
  const [agentKeys, setAgentKeys] = useState('');
  const [agentOrgs, setAgentOrgs] = useState('');
  const [agentEnabled, setAgentEnabled] = useState(true);

  // Shared submit + confirm delete state
  const [submitting, setSubmitting] = useState(false);
  const [confirmDelete, setConfirmDelete] = useState<ConfirmDeleteState | null>(null);

  const loadAll = useCallback(async () => {
    setLoading(true);
    setError(null);

    const authBase =
      apiCtx.mode === 'apikey'
        ? resolveActiveBaseUrl(apiCtx.mode, apiCtx.standaloneConfig)
        : undefined;

    try {
      const [authRes, secretsRes, scimRes, guardrailsRes, mcpRes, toolsetsRes, agentsRes] =
        await Promise.allSettled([
          fetchAuthConfig(authBase),
          fetchSecretsStatus(apiCtx),
          listSCIMTokens(apiCtx),
          listGuardrailPolicies(apiCtx),
          listMCPServers(apiCtx),
          listMCPToolsets(apiCtx),
          listA2AAgents(apiCtx),
        ]);

      const unexpectedErrors: string[] = [];

      if (authRes.status === 'fulfilled') {
        setAuthCfg(authRes.value);
      }

      if (secretsRes.status === 'fulfilled') {
        setSecretsStatus(secretsRes.value);
        setSecretsUnavailable(false);
      } else if (isSubsystemUnavailableError(secretsRes.reason)) {
        setSecretsStatus(null);
        setSecretsUnavailable(true);
      } else {
        setSecretsStatus(null);
        setSecretsUnavailable(false);
        unexpectedErrors.push(
          secretsRes.reason instanceof Error
            ? secretsRes.reason.message
            : 'Failed to load secrets status',
        );
      }

      if (scimRes.status === 'fulfilled') {
        setScimTokens(scimRes.value.tokens);
        setScimEnabled(scimRes.value.enabled);
        setScimUnavailable(false);
      } else if (isSubsystemUnavailableError(scimRes.reason)) {
        setScimTokens([]);
        setScimEnabled(false);
        setScimUnavailable(true);
      } else {
        setScimTokens([]);
        setScimUnavailable(false);
        unexpectedErrors.push(
          scimRes.reason instanceof Error ? scimRes.reason.message : 'Failed to load SCIM tokens',
        );
      }

      if (guardrailsRes.status === 'fulfilled') {
        setGuardrails(guardrailsRes.value.policies);
        setGuardrailsEnabled(guardrailsRes.value.enabled);
        setGuardrailsUnavailable(false);
      } else if (isSubsystemUnavailableError(guardrailsRes.reason)) {
        setGuardrails([]);
        setGuardrailsEnabled(false);
        setGuardrailsUnavailable(true);
      } else {
        setGuardrails([]);
        setGuardrailsUnavailable(false);
        unexpectedErrors.push(
          guardrailsRes.reason instanceof Error
            ? guardrailsRes.reason.message
            : 'Failed to load guardrail policies',
        );
      }

      if (mcpRes.status === 'fulfilled') {
        setMcpServers(mcpRes.value.servers);
        setMcpEnabled(mcpRes.value.enabled);
        setMcpUnavailable(false);
      } else if (isSubsystemUnavailableError(mcpRes.reason)) {
        setMcpServers([]);
        setMcpEnabled(false);
        setMcpUnavailable(true);
      } else {
        setMcpServers([]);
        setMcpUnavailable(false);
        unexpectedErrors.push(
          mcpRes.reason instanceof Error ? mcpRes.reason.message : 'Failed to load MCP servers',
        );
      }

      if (toolsetsRes.status === 'fulfilled') {
        setMcpToolsets(toolsetsRes.value.toolsets);
      } else {
        setMcpToolsets([]);
      }

      if (agentsRes.status === 'fulfilled') {
        setAgents(agentsRes.value.agents);
        setAgentsEnabled(agentsRes.value.enabled);
        setAgentsUnavailable(false);
      } else if (isSubsystemUnavailableError(agentsRes.reason)) {
        setAgents([]);
        setAgentsEnabled(false);
        setAgentsUnavailable(true);
      } else {
        setAgents([]);
        setAgentsUnavailable(false);
        unexpectedErrors.push(
          agentsRes.reason instanceof Error
            ? agentsRes.reason.message
            : 'Failed to load A2A agents',
        );
      }

      if (unexpectedErrors.length > 0) {
        setError(unexpectedErrors[0]);
      }
    } finally {
      setLoading(false);
    }
  }, [apiCtx]);

  useEffect(() => {
    void loadAll();
  }, [loadAll]);

  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.key !== 'Escape') return;
      setScimModalOpen(false);
      setGuardrailModalOpen(false);
      setMcpModalOpen(false);
      setAgentModalOpen(false);
      setConfirmDelete(null);
    };
    window.addEventListener('keydown', onKey);
    return () => window.removeEventListener('keydown', onKey);
  }, []);

  // --- SCIM handlers ---
  const openScimModal = () => {
    setScimName('');
    setScimOrgId('');
    setScimDomains('');
    setScimModalOpen(true);
  };

  const handleCreateScimToken = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!scimName.trim()) return;
    setSubmitting(true);
    setError(null);
    try {
      const created = await createSCIMToken(apiCtx, {
        name: scimName.trim(),
        org_id: scimOrgId.trim() || undefined,
        allowed_domains: parseCsvList(scimDomains),
        active: true,
      });
      setScimModalOpen(false);
      if (created.token) {
        setScimSecretBanner({
          name: created.name || scimName.trim(),
          token: created.token,
        });
        setCopiedScimSecret(false);
      }
      await loadAll();
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Failed to create SCIM token');
    } finally {
      setSubmitting(false);
    }
  };

  const handleCopyScimSecret = async () => {
    if (!scimSecretBanner) return;
    try {
      await navigator.clipboard.writeText(scimSecretBanner.token);
      setCopiedScimSecret(true);
      window.setTimeout(() => setCopiedScimSecret(false), 2500);
    } catch {
      // Clipboard may be unavailable in insecure contexts
    }
  };

  // --- Guardrails handlers ---
  const openGuardrailModal = () => {
    setGrName('');
    setGrKind('presidio');
    setGrMode('pre_call');
    setGrScopeOrg('');
    setGrScopeTeam('');
    setGrScopeKey('');
    setGrConfigJson(GUARDRAIL_TEMPLATES.presidio);
    setGrJsonError(null);
    setGrEnabled(true);
    setGuardrailModalOpen(true);
  };

  const handleGuardrailKindChange = (nextKind: GuardrailKind) => {
    const prevDefault = GUARDRAIL_TEMPLATES[grKind];
    setGrKind(nextKind);
    if (!grConfigJson.trim() || grConfigJson.trim() === prevDefault.trim()) {
      setGrConfigJson(GUARDRAIL_TEMPLATES[nextKind]);
      setGrJsonError(null);
    }
  };

  const handleCreateGuardrail = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!grName.trim()) return;
    let normalizedConfig = '{}';
    const rawJson = grConfigJson.trim();
    if (rawJson) {
      try {
        const parsed = JSON.parse(rawJson);
        if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) {
          setGrJsonError(te.guardrailsInvalidJson);
          return;
        }
        normalizedConfig = JSON.stringify(parsed);
      } catch {
        setGrJsonError(te.guardrailsInvalidJson);
        return;
      }
    }
    setGrJsonError(null);
    setSubmitting(true);
    setError(null);
    try {
      await upsertGuardrailPolicy(apiCtx, {
        name: grName.trim(),
        kind: grKind,
        mode: grMode,
        config_json: normalizedConfig,
        scope_org_id: grScopeOrg.trim() || undefined,
        scope_team_id: grScopeTeam.trim() || undefined,
        scope_key_id: grScopeKey.trim() || undefined,
        enabled: grEnabled,
      });
      setGuardrailModalOpen(false);
      await loadAll();
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Failed to save guardrail policy');
    } finally {
      setSubmitting(false);
    }
  };

  const handleToggleGuardrail = async (policy: GuardrailPolicyItem) => {
    const busyKey = policy.id || policy.name;
    setGuardrailBusyId(busyKey);
    setError(null);
    try {
      await upsertGuardrailPolicy(apiCtx, {
        id: policy.id || undefined,
        name: policy.name,
        kind: policy.kind,
        mode: policy.mode,
        config_json: policy.config_json || '{}',
        scope_org_id: policy.scope_org_id,
        scope_team_id: policy.scope_team_id,
        scope_key_id: policy.scope_key_id,
        enabled: !policy.enabled,
      });
      await loadAll();
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Failed to update guardrail policy');
    } finally {
      setGuardrailBusyId(null);
    }
  };

  // --- MCP handlers ---
  const openMcpModal = () => {
    setMcpName('');
    setMcpTransport('streamable_http');
    setMcpUrl('');
    setMcpCommand('');
    setMcpArgs('');
    setMcpAuthMode('none');
    setMcpAuthToken('');
    setMcpTokenUrl('');
    setMcpClientId('');
    setMcpClientSecret('');
    setMcpScopes('');
    setMcpAllowPrivate(false);
    setMcpServerEnabled(true);
    setMcpModalOpen(true);
  };

  const handleRegisterMcpServer = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!mcpName.trim()) return;
    if (mcpTransport === 'streamable_http' && !mcpUrl.trim()) return;
    if (mcpTransport === 'stdio' && !mcpCommand.trim()) return;

    setSubmitting(true);
    setError(null);
    try {
      await upsertMCPServer(apiCtx, {
        name: mcpName.trim(),
        transport: mcpTransport,
        url: mcpTransport === 'streamable_http' ? mcpUrl.trim() : undefined,
        command: mcpTransport === 'stdio' ? mcpCommand.trim() : undefined,
        args: mcpTransport === 'stdio' ? parseCsvList(mcpArgs) : undefined,
        enabled: mcpServerEnabled,
        allow_private_networks: mcpTransport === 'streamable_http' ? mcpAllowPrivate : undefined,
        auth:
          mcpTransport === 'streamable_http' && mcpAuthMode !== 'none'
            ? {
                mode: mcpAuthMode,
                token: mcpAuthToken.trim() || undefined,
                token_url: mcpTokenUrl.trim() || undefined,
                client_id: mcpClientId.trim() || undefined,
                client_secret: mcpClientSecret.trim() || undefined,
                scopes: parseCsvList(mcpScopes),
              }
            : undefined,
      });
      setMcpModalOpen(false);
      await loadAll();
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Failed to register MCP server');
    } finally {
      setSubmitting(false);
    }
  };

  // --- A2A Agent handlers ---
  const openAgentModal = () => {
    setAgentName('');
    setAgentAdapter('a2a');
    setAgentEndpoint('');
    setAgentDesc('');
    setAgentTeams('');
    setAgentKeys('');
    setAgentOrgs('');
    setAgentEnabled(true);
    setAgentModalOpen(true);
  };

  const handleRegisterAgent = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!agentName.trim() || !agentEndpoint.trim()) return;
    setSubmitting(true);
    setError(null);
    try {
      await upsertA2AAgent(apiCtx, {
        name: agentName.trim(),
        adapter: agentAdapter,
        endpoint_url: agentEndpoint.trim(),
        description: agentDesc.trim() || undefined,
        allowed_teams: parseCsvList(agentTeams),
        allowed_keys: parseCsvList(agentKeys),
        allowed_orgs: parseCsvList(agentOrgs),
        enabled: agentEnabled,
      });
      setAgentModalOpen(false);
      await loadAll();
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Failed to register A2A agent');
    } finally {
      setSubmitting(false);
    }
  };

  const handleToggleAgentKillSwitch = async (agent: A2AAgentItem) => {
    const targetId = agent.id || agent.name;
    setAgentBusyId(targetId);
    setError(null);
    try {
      if (agent.killed) {
        await resumeA2AAgent(apiCtx, targetId);
      } else {
        await killA2AAgent(apiCtx, targetId, 'Halted from Enterprise Control Plane');
      }
      await loadAll();
    } catch (err) {
      setError(
        err instanceof Error
          ? err.message
          : agent.killed
            ? 'Failed to resume agent'
            : 'Failed to activate agent kill switch',
      );
    } finally {
      setAgentBusyId(null);
    }
  };

  // --- Shared Delete confirmation handler ---
  const handleConfirmDeleteExecute = async () => {
    if (!confirmDelete) return;
    setSubmitting(true);
    setError(null);
    try {
      switch (confirmDelete.kind) {
        case 'scim':
          await deleteSCIMToken(apiCtx, confirmDelete.id);
          break;
        case 'guardrail':
          await deleteGuardrailPolicy(apiCtx, confirmDelete.id);
          break;
        case 'mcp':
          await deleteMCPServer(apiCtx, confirmDelete.name);
          break;
        case 'agent':
          await deleteA2AAgent(apiCtx, confirmDelete.id);
          break;
      }
      setConfirmDelete(null);
      await loadAll();
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Delete operation failed');
    } finally {
      setSubmitting(false);
    }
  };

  const activeScimCount = scimTokens.filter((tok) => tok.active).length;
  const killedAgentsCount = agents.filter((a) => a.killed).length;

  const grQuery = guardrailSearch.trim().toLowerCase();
  const filteredGuardrails = guardrails.filter((p) => {
    if (guardrailKindFilter && p.kind !== guardrailKindFilter) return false;
    if (guardrailModeFilter && p.mode !== guardrailModeFilter) return false;
    if (!grQuery) return true;
    return (
      p.name.toLowerCase().includes(grQuery) ||
      p.kind.toLowerCase().includes(grQuery) ||
      p.mode.toLowerCase().includes(grQuery) ||
      (p.scope_org_id || '').toLowerCase().includes(grQuery) ||
      (p.scope_team_id || '').toLowerCase().includes(grQuery) ||
      (p.scope_key_id || '').toLowerCase().includes(grQuery)
    );
  });

  const confirmDeleteMessage = confirmDelete
    ? confirmDelete.kind === 'scim'
      ? te.scimDeleteConfirm
      : confirmDelete.kind === 'guardrail'
        ? te.guardrailsDeleteConfirm
        : confirmDelete.kind === 'mcp'
          ? te.mcpDeleteConfirm
          : te.agentsDeleteConfirm
    : '';

  return (
    <div className="admin-panel admin-stack-lg">
      {error && (
        <div className="msg-error" role="alert">
          {error}
        </div>
      )}

      {/* ================================================================== */}
      {/* 1. Identity, Secrets Status Strip & SCIM v2 Provisioning Tokens    */}
      {/* ================================================================== */}
      <section className="admin-ops-card" aria-labelledby="ent-identity-heading">
        <div className="subsection__head">
          <div>
            <h2 id="ent-identity-heading" className="subsection__title inline-icon-label">
              <Lock size={15} strokeWidth={1.75} aria-hidden="true" />
              <span>{te.identityTitle}</span>
            </h2>
            <p className="params-hint">{te.identitySubtitle}</p>
          </div>
          <div className="row-actions">
            <button
              type="button"
              className="btn btn--sm"
              disabled={loading}
              onClick={() => void loadAll()}
            >
              <RefreshCw size={13} strokeWidth={1.75} aria-hidden="true" />
              <span>{t.admin.refresh}</span>
            </button>
          </div>
        </div>

        <div className="enterprise-status-grid">
          {/* SAML 2.0 Card */}
          <div className="enterprise-status-card">
            <div className="enterprise-status-card__head">
              <span className="enterprise-status-card__title">{te.samlCardTitle}</span>
              <span className={authCfg?.samlEnabled ? 'tag tag--ok' : 'tag'}>
                {authCfg?.samlEnabled ? t.admin.enabled : t.admin.disabled}
              </span>
            </div>
            <dl className="enterprise-kv-list">
              <div className="enterprise-kv-row">
                <dt>{te.samlProviderLabel}</dt>
                <dd className="mono">{authCfg?.samlProviderName || 'SAML SSO'}</dd>
              </div>
              <div className="enterprise-kv-row">
                <dt>{te.samlLoginPathLabel}</dt>
                <dd className="mono">{authCfg?.samlLoginUrl || '/auth/saml/login'}</dd>
              </div>
              <div className="enterprise-kv-row">
                <dt>{te.samlMetadataPathLabel}</dt>
                <dd className="mono">{authCfg?.samlMetadataUrl || '/auth/saml/metadata'}</dd>
              </div>
            </dl>
          </div>

          {/* External Secret Manager Card */}
          <div className="enterprise-status-card">
            <div className="enterprise-status-card__head">
              <span className="enterprise-status-card__title">{te.secretsCardTitle}</span>
              <span className={secretsStatus?.enabled ? 'tag tag--ok' : 'tag'}>
                {secretsUnavailable
                  ? te.notConfigured
                  : secretsStatus?.enabled
                    ? t.admin.enabled
                    : t.admin.disabled}
              </span>
            </div>
            {secretsUnavailable ? (
              <p className="params-hint">{te.secretsUnavailable}</p>
            ) : (
              <dl className="enterprise-kv-list">
                <div className="enterprise-kv-row">
                  <dt>{te.secretsProviderLabel}</dt>
                  <dd className="mono">{secretsStatus?.provider || '-'}</dd>
                </div>
                <div className="enterprise-kv-row">
                  <dt>{te.secretsModeLabel}</dt>
                  <dd>
                    <span className={secretsStatus?.read_only ? 'tag tag--warn' : 'tag'}>
                      {secretsStatus?.read_only ? te.secretsReadOnly : te.secretsReadWrite}
                    </span>
                  </dd>
                </div>
                <div className="enterprise-kv-row">
                  <dt>{te.secretsKeyMirrorLabel}</dt>
                  <dd>
                    <span className={secretsStatus?.virtual_key_mirror ? 'tag tag--accent' : 'tag'}>
                      {secretsStatus?.virtual_key_mirror ? te.secretsMirrorOn : te.secretsMirrorOff}
                    </span>
                  </dd>
                </div>
              </dl>
            )}
          </div>

          {/* SCIM v2 Directory Sync Card */}
          <div className="enterprise-status-card">
            <div className="enterprise-status-card__head">
              <span className="enterprise-status-card__title">{te.scimCardTitle}</span>
              <span className={!scimUnavailable && scimEnabled ? 'tag tag--ok' : 'tag'}>
                {scimUnavailable
                  ? te.notConfigured
                  : scimEnabled
                    ? t.admin.enabled
                    : t.admin.disabled}
              </span>
            </div>
            <dl className="enterprise-kv-list">
              <div className="enterprise-kv-row">
                <dt>{te.scimEndpointLabel}</dt>
                <dd className="mono">/scim/v2</dd>
              </div>
              <div className="enterprise-kv-row">
                <dt>{te.scimActiveTokensLabel}</dt>
                <dd className="mono">
                  {activeScimCount} / {scimTokens.length}
                </dd>
              </div>
            </dl>
          </div>
        </div>

        {/* SCIM v2 Bearer Tokens CRUD */}
        <div className="enterprise-subblock">
          <div className="subsection__head">
            <div>
              <h3 className="enterprise-subblock__title inline-icon-label">
                <KeyRound size={14} strokeWidth={1.75} aria-hidden="true" />
                <span>{te.scimTokensTitle}</span>
                <span className="tag">{scimTokens.length}</span>
              </h3>
              <p className="params-hint">{te.scimTokensSubtitle}</p>
            </div>
            {canManageScim && !scimUnavailable && scimEnabled && (
              <button
                type="button"
                className="btn btn--sm btn--primary"
                onClick={openScimModal}
              >
                <Plus size={14} strokeWidth={1.75} aria-hidden="true" />
                <span>{te.scimCreateToken}</span>
              </button>
            )}
          </div>

          {scimSecretBanner && (
            <div className="secret-banner" role="status" aria-live="polite">
              <div className="secret-banner__head">
                <div className="inline-icon-label">
                  <KeyRound size={15} strokeWidth={1.75} aria-hidden="true" />
                  <strong>{te.scimSecretTitle}</strong>
                  <span className="tag">{scimSecretBanner.name}</span>
                </div>
                <button
                  type="button"
                  className="btn btn--sm btn--ghost"
                  onClick={() => setScimSecretBanner(null)}
                >
                  {t.admin.keys.dismissBanner}
                </button>
              </div>
              <p className="secret-banner__warn">
                <AlertTriangle size={13} strokeWidth={1.75} aria-hidden="true" />
                <span>{te.scimSecretWarn}</span>
              </p>
              <div className="secret-banner__code-row">
                <code className="secret-banner__key mono">{scimSecretBanner.token}</code>
                <button
                  type="button"
                  className="btn btn--sm btn--primary"
                  onClick={() => void handleCopyScimSecret()}
                >
                  {copiedScimSecret ? (
                    <Check size={13} strokeWidth={1.75} aria-hidden="true" />
                  ) : (
                    <Copy size={13} strokeWidth={1.75} aria-hidden="true" />
                  )}
                  <span>{copiedScimSecret ? t.admin.copied : t.admin.copy}</span>
                </button>
              </div>
            </div>
          )}

          {scimUnavailable || !scimEnabled ? (
            <div className="admin-info-banner">
              <Shield size={15} strokeWidth={1.75} aria-hidden="true" />
              <span>{te.scimUnavailable}</span>
            </div>
          ) : scimTokens.length === 0 ? (
            <p className="params-hint">{te.scimEmpty}</p>
          ) : (
            <div className="table-scroll">
              <table className="spec-table">
                <thead>
                  <tr>
                    <th>{te.scimColName}</th>
                    <th>{te.scimColOrg}</th>
                    <th>{te.scimColDomains}</th>
                    <th>{te.scimColStatus}</th>
                    <th>{te.scimColLastUsed}</th>
                    <th>{te.scimColCreated}</th>
                    {canManageScim && <th aria-label="Actions" />}
                  </tr>
                </thead>
                <tbody>
                  {scimTokens.map((tok) => (
                    <tr key={tok.id || tok.name}>
                      <td>
                        <div className="model-cell">
                          <span className="model-cell__name">{tok.name}</span>
                          {tok.id && <span className="model-cell__id">{tok.id}</span>}
                        </div>
                      </td>
                      <td className="mono">{tok.org_id || '-'}</td>
                      <td>
                        {tok.allowed_domains && tok.allowed_domains.length > 0 ? (
                          <div className="cap-list">
                            {tok.allowed_domains.map((dom) => (
                              <span key={dom} className="tag">
                                {dom}
                              </span>
                            ))}
                          </div>
                        ) : (
                          <span className="params-hint">*</span>
                        )}
                      </td>
                      <td>
                        <span className={tok.active ? 'tag tag--ok' : 'tag'}>
                          {tok.active ? t.admin.active : t.admin.inactive}
                        </span>
                      </td>
                      <td className="mono admin-cell-muted">
                        {formatOptionalTime(tok.last_used_at)}
                      </td>
                      <td className="mono admin-cell-muted">
                        {formatOptionalTime(tok.created_at)}
                      </td>
                      {canManageScim && (
                        <td>
                          <div className="row-actions">
                            <button
                              type="button"
                              className="btn btn--ghost btn--icon-sm admin-btn-danger-icon"
                              title={t.admin.delete}
                              aria-label={t.admin.delete}
                              onClick={() =>
                                setConfirmDelete({
                                  kind: 'scim',
                                  id: tok.id,
                                  label: tok.name || tok.id,
                                })
                              }
                            >
                              <Trash2 size={13} strokeWidth={1.75} aria-hidden="true" />
                            </button>
                          </div>
                        </td>
                      )}
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          )}
        </div>
      </section>

      {/* ================================================================== */}
      {/* 2. Guardrail Policies CRUD                                         */}
      {/* ================================================================== */}
      <section className="admin-ops-card" aria-labelledby="ent-guardrails-heading">
        <div className="subsection__head">
          <div>
            <h2 id="ent-guardrails-heading" className="subsection__title inline-icon-label">
              <ShieldCheck size={15} strokeWidth={1.75} aria-hidden="true" />
              <span>{te.guardrailsTitle}</span>
              <span className="tag">{guardrails.length}</span>
            </h2>
            <p className="params-hint">{te.guardrailsSubtitle}</p>
          </div>
          {canManagePolicies && !guardrailsUnavailable && guardrailsEnabled && (
            <button
              type="button"
              className="btn btn--sm btn--primary"
              onClick={openGuardrailModal}
            >
              <Plus size={14} strokeWidth={1.75} aria-hidden="true" />
              <span>{te.guardrailsAddButton}</span>
            </button>
          )}
        </div>

        {guardrailsUnavailable || !guardrailsEnabled ? (
          <div className="admin-info-banner">
            <Shield size={15} strokeWidth={1.75} aria-hidden="true" />
            <span>{te.guardrailsUnavailable}</span>
          </div>
        ) : (
          <>
            <div className="admin-toolbar">
              <div className="filter-search">
                <Search
                  size={14}
                  strokeWidth={1.75}
                  className="filter-search__icon"
                  aria-hidden="true"
                />
                <input
                  type="text"
                  className="input filter-search__input"
                  placeholder={te.guardrailsSearchPlaceholder}
                  value={guardrailSearch}
                  onChange={(e) => setGuardrailSearch(e.target.value)}
                  aria-label={te.guardrailsSearchPlaceholder}
                />
              </div>
              <div className="admin-toolbar__filters">
                <select
                  className="select trace-select"
                  value={guardrailKindFilter}
                  onChange={(e) => setGuardrailKindFilter(e.target.value)}
                  aria-label={te.guardrailsFilterKind}
                >
                  <option value="">
                    {te.guardrailsFilterKind}: {t.admin.all}
                  </option>
                  {GUARDRAIL_KINDS.map((kind) => (
                    <option key={kind} value={kind}>
                      {kind}
                    </option>
                  ))}
                </select>
                <select
                  className="select trace-select"
                  value={guardrailModeFilter}
                  onChange={(e) => setGuardrailModeFilter(e.target.value)}
                  aria-label={te.guardrailsFilterMode}
                >
                  <option value="">
                    {te.guardrailsFilterMode}: {t.admin.all}
                  </option>
                  {GUARDRAIL_MODES.map((mode) => (
                    <option key={mode} value={mode}>
                      {mode}
                    </option>
                  ))}
                </select>
              </div>
            </div>

            {filteredGuardrails.length === 0 ? (
              <p className="params-hint">{te.guardrailsEmpty}</p>
            ) : (
              <div className="table-scroll">
                <table className="spec-table">
                  <thead>
                    <tr>
                      <th>{te.guardrailsColName}</th>
                      <th>{te.guardrailsColKind}</th>
                      <th>{te.guardrailsColMode}</th>
                      <th>{te.guardrailsColScope}</th>
                      <th>{te.guardrailsColStatus}</th>
                      {canManagePolicies && <th aria-label="Actions" />}
                    </tr>
                  </thead>
                  <tbody>
                    {filteredGuardrails.map((policy) => {
                      const rowKey = policy.id || policy.name;
                      const isBusy = guardrailBusyId === rowKey;
                      const hasScope = Boolean(
                        policy.scope_org_id || policy.scope_team_id || policy.scope_key_id,
                      );
                      const modeTone =
                        policy.mode === 'logging_only'
                          ? 'tag tag--warn'
                          : policy.mode === 'pre_mcp_call' || policy.mode === 'post_mcp_call'
                            ? 'tag tag--accent'
                            : 'tag';

                      return (
                        <tr key={rowKey}>
                          <td>
                            <div className="model-cell">
                              <span className="model-cell__name">{policy.name}</span>
                              {policy.id && policy.id !== policy.name && (
                                <span className="model-cell__id">{policy.id}</span>
                              )}
                            </div>
                          </td>
                          <td>
                            <span className="tag tag--accent mono">{policy.kind}</span>
                          </td>
                          <td>
                            <span className={`${modeTone} mono`}>{policy.mode}</span>
                          </td>
                          <td>
                            {hasScope ? (
                              <div className="cap-list">
                                {policy.scope_org_id && (
                                  <span className="tag mono">org:{policy.scope_org_id}</span>
                                )}
                                {policy.scope_team_id && (
                                  <span className="tag tag--accent mono">
                                    team:{policy.scope_team_id}
                                  </span>
                                )}
                                {policy.scope_key_id && (
                                  <span className="tag mono">key:{policy.scope_key_id}</span>
                                )}
                              </div>
                            ) : (
                              <span className="params-hint">{te.guardrailsScopeGlobal}</span>
                            )}
                          </td>
                          <td>
                            <span className={policy.enabled ? 'tag tag--ok' : 'tag'}>
                              {policy.enabled ? t.admin.enabled : t.admin.disabled}
                            </span>
                          </td>
                          {canManagePolicies && (
                            <td>
                              <div className="row-actions">
                                <button
                                  type="button"
                                  className="btn btn--ghost btn--icon-sm"
                                  disabled={isBusy}
                                  title={
                                    policy.enabled
                                      ? te.guardrailsActionDisable
                                      : te.guardrailsActionEnable
                                  }
                                  aria-label={
                                    policy.enabled
                                      ? te.guardrailsActionDisable
                                      : te.guardrailsActionEnable
                                  }
                                  onClick={() => void handleToggleGuardrail(policy)}
                                >
                                  <Power size={13} strokeWidth={1.75} aria-hidden="true" />
                                </button>
                                <button
                                  type="button"
                                  className="btn btn--ghost btn--icon-sm admin-btn-danger-icon"
                                  disabled={isBusy}
                                  title={t.admin.delete}
                                  aria-label={t.admin.delete}
                                  onClick={() =>
                                    setConfirmDelete({
                                      kind: 'guardrail',
                                      id: policy.id || policy.name,
                                      label: policy.name,
                                    })
                                  }
                                >
                                  <Trash2 size={13} strokeWidth={1.75} aria-hidden="true" />
                                </button>
                              </div>
                            </td>
                          )}
                        </tr>
                      );
                    })}
                  </tbody>
                </table>
              </div>
            )}
          </>
        )}
      </section>

      {/* ================================================================== */}
      {/* 3. MCP Servers & Named Toolsets Registry                           */}
      {/* ================================================================== */}
      <section className="admin-ops-card" aria-labelledby="ent-mcp-heading">
        <div className="subsection__head">
          <div>
            <h2 id="ent-mcp-heading" className="subsection__title inline-icon-label">
              <Server size={15} strokeWidth={1.75} aria-hidden="true" />
              <span>{te.mcpTitle}</span>
              <span className="tag">{mcpServers.length}</span>
            </h2>
            <p className="params-hint">{te.mcpSubtitle}</p>
          </div>
          {canManagePolicies && !mcpUnavailable && mcpEnabled && (
            <button
              type="button"
              className="btn btn--sm btn--primary"
              onClick={openMcpModal}
            >
              <Plus size={14} strokeWidth={1.75} aria-hidden="true" />
              <span>{te.mcpAddButton}</span>
            </button>
          )}
        </div>

        {mcpUnavailable || !mcpEnabled ? (
          <div className="admin-info-banner">
            <Server size={15} strokeWidth={1.75} aria-hidden="true" />
            <span>{te.mcpUnavailable}</span>
          </div>
        ) : (
          <>
            {mcpServers.length === 0 ? (
              <p className="params-hint">{te.mcpEmpty}</p>
            ) : (
              <div className="table-scroll">
                <table className="spec-table">
                  <thead>
                    <tr>
                      <th>{te.mcpColName}</th>
                      <th>{te.mcpColTransport}</th>
                      <th>{te.mcpColTarget}</th>
                      <th>{te.mcpColAuth}</th>
                      <th>{te.mcpColStatus}</th>
                      {canManagePolicies && <th aria-label="Actions" />}
                    </tr>
                  </thead>
                  <tbody>
                    {mcpServers.map((srv) => {
                      const targetText =
                        srv.transport === 'stdio'
                          ? [srv.command, ...(srv.args || [])].filter(Boolean).join(' ')
                          : srv.url || '-';
                      return (
                        <tr key={srv.name}>
                          <td className="mono">{srv.name}</td>
                          <td>
                            <span
                              className={
                                srv.transport === 'stdio'
                                  ? 'tag tag--warn mono'
                                  : 'tag tag--accent mono'
                              }
                            >
                              {srv.transport}
                            </span>
                          </td>
                          <td>
                            <span className="mono enterprise-truncate-url" title={targetText}>
                              {targetText}
                            </span>
                          </td>
                          <td>
                            <span className="tag mono">{srv.auth_mode || 'none'}</span>
                          </td>
                          <td>
                            <span
                              className={
                                srv.connected
                                  ? 'tag tag--ok'
                                  : srv.enabled
                                    ? 'tag tag--ok'
                                    : 'tag'
                              }
                            >
                              {srv.connected
                                ? te.mcpConnected
                                : srv.enabled
                                  ? t.admin.enabled
                                  : t.admin.disabled}
                            </span>
                          </td>
                          {canManagePolicies && (
                            <td>
                              <div className="row-actions">
                                <button
                                  type="button"
                                  className="btn btn--ghost btn--icon-sm admin-btn-danger-icon"
                                  title={t.admin.delete}
                                  aria-label={t.admin.delete}
                                  onClick={() =>
                                    setConfirmDelete({
                                      kind: 'mcp',
                                      name: srv.name,
                                      label: srv.name,
                                    })
                                  }
                                >
                                  <Trash2 size={13} strokeWidth={1.75} aria-hidden="true" />
                                </button>
                              </div>
                            </td>
                          )}
                        </tr>
                      );
                    })}
                  </tbody>
                </table>
              </div>
            )}

            {/* Named Toolsets */}
            <div className="enterprise-subblock">
              <h3 className="enterprise-subblock__title inline-icon-label">
                <span>{te.mcpToolsetsTitle}</span>
                <span className="tag">{mcpToolsets.length}</span>
              </h3>
              {mcpToolsets.length === 0 ? (
                <p className="params-hint">{te.mcpToolsetsEmpty}</p>
              ) : (
                <div className="enterprise-toolset-list">
                  {mcpToolsets.map((ts) => (
                    <div key={ts.name} className="enterprise-toolset-row">
                      <span className="enterprise-toolset-row__name mono">{ts.name}</span>
                      <div className="cap-list">
                        {ts.tools.map((pattern) => (
                          <span key={pattern} className="tag mono">
                            {pattern}
                          </span>
                        ))}
                      </div>
                    </div>
                  ))}
                </div>
              )}
            </div>
          </>
        )}
      </section>

      {/* ================================================================== */}
      {/* 4. A2A Agents Registry & 1-Click Kill Switch                       */}
      {/* ================================================================== */}
      <section className="admin-ops-card" aria-labelledby="ent-agents-heading">
        <div className="subsection__head">
          <div>
            <h2 id="ent-agents-heading" className="subsection__title inline-icon-label">
              <Bot size={15} strokeWidth={1.75} aria-hidden="true" />
              <span>{te.agentsTitle}</span>
              <span className="tag">{agents.length}</span>
              {killedAgentsCount > 0 && (
                <span className="tag tag--err">
                  {killedAgentsCount} {te.agentsKilledBadgeSuffix}
                </span>
              )}
            </h2>
            <p className="params-hint">{te.agentsSubtitle}</p>
          </div>
          {canManagePolicies && !agentsUnavailable && agentsEnabled && (
            <button
              type="button"
              className="btn btn--sm btn--primary"
              onClick={openAgentModal}
            >
              <Plus size={14} strokeWidth={1.75} aria-hidden="true" />
              <span>{te.agentsAddButton}</span>
            </button>
          )}
        </div>

        {agentsUnavailable || !agentsEnabled ? (
          <div className="admin-info-banner">
            <Bot size={15} strokeWidth={1.75} aria-hidden="true" />
            <span>{te.agentsUnavailable}</span>
          </div>
        ) : agents.length === 0 ? (
          <p className="params-hint">{te.agentsEmpty}</p>
        ) : (
          <div className="table-scroll">
            <table className="spec-table">
              <thead>
                <tr>
                  <th>{te.agentsColName}</th>
                  <th>{te.agentsColAdapter}</th>
                  <th>{te.agentsColEndpoint}</th>
                  <th>{te.agentsColAccess}</th>
                  <th>{te.agentsColStatus}</th>
                  {canManagePolicies && <th aria-label="Actions" />}
                </tr>
              </thead>
              <tbody>
                {agents.map((agent) => {
                  const rowKey = agent.id || agent.name;
                  const isBusy = agentBusyId === rowKey;
                  const hasScope = Boolean(
                    (agent.allowed_teams && agent.allowed_teams.length > 0) ||
                      (agent.allowed_keys && agent.allowed_keys.length > 0) ||
                      (agent.allowed_orgs && agent.allowed_orgs.length > 0),
                  );
                  const statusClass = agent.killed
                    ? 'tag tag--err'
                    : agent.enabled
                      ? 'tag tag--ok'
                      : 'tag';
                  const statusText = agent.killed
                    ? te.agentsStatusKilled
                    : agent.enabled
                      ? te.agentsStatusActive
                      : te.agentsStatusDisabled;

                  return (
                    <tr key={rowKey} className={agent.killed ? 'enterprise-row--killed' : undefined}>
                      <td>
                        <div className="model-cell">
                          <span className="model-cell__name">{agent.name}</span>
                          {agent.description ? (
                            <span className="model-cell__id">{agent.description}</span>
                          ) : (
                            agent.id &&
                            agent.id !== agent.name && (
                              <span className="model-cell__id">{agent.id}</span>
                            )
                          )}
                        </div>
                      </td>
                      <td>
                        <span className="tag tag--accent mono">{agent.adapter}</span>
                      </td>
                      <td>
                        <span
                          className="mono enterprise-truncate-url"
                          title={agent.endpoint_url}
                        >
                          {agent.endpoint_url || '-'}
                        </span>
                      </td>
                      <td>
                        {hasScope ? (
                          <div className="cap-list">
                            {agent.allowed_orgs?.map((org) => (
                              <span key={`org-${org}`} className="tag mono">
                                org:{org}
                              </span>
                            ))}
                            {agent.allowed_teams?.map((tm) => (
                              <span key={`tm-${tm}`} className="tag tag--accent mono">
                                team:{tm}
                              </span>
                            ))}
                            {agent.allowed_keys?.map((k) => (
                              <span key={`key-${k}`} className="tag mono">
                                key:{k}
                              </span>
                            ))}
                          </div>
                        ) : (
                          <span className="params-hint">{te.agentsAccessAll}</span>
                        )}
                      </td>
                      <td>
                        <span className={statusClass} title={agent.killed_reason || undefined}>
                          {statusText}
                        </span>
                      </td>
                      {canManagePolicies && (
                        <td>
                          <div className="row-actions">
                            <button
                              type="button"
                              className={
                                agent.killed
                                  ? 'btn btn--sm enterprise-btn-resume'
                                  : 'btn btn--sm btn--danger'
                              }
                              disabled={isBusy}
                              onClick={() => void handleToggleAgentKillSwitch(agent)}
                            >
                              {agent.killed ? (
                                <Play size={12} strokeWidth={1.85} aria-hidden="true" />
                              ) : (
                                <OctagonX size={12} strokeWidth={1.85} aria-hidden="true" />
                              )}
                              <span>
                                {agent.killed ? te.agentsActionResume : te.agentsActionKill}
                              </span>
                            </button>
                            <button
                              type="button"
                              className="btn btn--ghost btn--icon-sm admin-btn-danger-icon"
                              disabled={isBusy}
                              title={t.admin.delete}
                              aria-label={t.admin.delete}
                              onClick={() =>
                                setConfirmDelete({
                                  kind: 'agent',
                                  id: rowKey,
                                  label: agent.name,
                                })
                              }
                            >
                              <Trash2 size={13} strokeWidth={1.75} aria-hidden="true" />
                            </button>
                          </div>
                        </td>
                      )}
                    </tr>
                  );
                })}
              </tbody>
            </table>
          </div>
        )}
      </section>

      {/* ================================================================== */}
      {/* Modal: Create SCIM v2 Token                                        */}
      {/* ================================================================== */}
      {scimModalOpen && (
        <div
          className="overlay-scrim"
          onClick={(e) => {
            if (e.target === e.currentTarget) setScimModalOpen(false);
          }}
        >
          <div
            className="modal-dialog"
            role="dialog"
            aria-modal="true"
            aria-labelledby="ent-scim-modal-title"
          >
            <div className="modal-dialog__head">
              <h3 id="ent-scim-modal-title" className="modal-dialog__title">
                {te.scimModalTitle}
              </h3>
              <button
                type="button"
                className="btn btn--ghost btn--icon-sm"
                onClick={() => setScimModalOpen(false)}
                aria-label={t.admin.close}
              >
                <X size={16} strokeWidth={1.75} aria-hidden="true" />
              </button>
            </div>
            <form onSubmit={(e) => void handleCreateScimToken(e)}>
              <div className="modal-dialog__body">
                <div className="params-group">
                  <label htmlFor="scim-name" className="params-label">
                    {te.scimFieldName} *
                  </label>
                  <input
                    id="scim-name"
                    type="text"
                    className="input"
                    value={scimName}
                    onChange={(e) => setScimName(e.target.value)}
                    placeholder={te.scimFieldNamePlaceholder}
                    required
                  />
                </div>
                <div className="params-group">
                  <label htmlFor="scim-org" className="params-label">
                    {te.scimFieldOrg}
                  </label>
                  <input
                    id="scim-org"
                    type="text"
                    className="input mono"
                    value={scimOrgId}
                    onChange={(e) => setScimOrgId(e.target.value)}
                    placeholder={te.scimFieldOrgPlaceholder}
                  />
                </div>
                <div className="params-group">
                  <label htmlFor="scim-domains" className="params-label">
                    {te.scimFieldDomains}
                  </label>
                  <input
                    id="scim-domains"
                    type="text"
                    className="input mono"
                    value={scimDomains}
                    onChange={(e) => setScimDomains(e.target.value)}
                    placeholder={te.scimFieldDomainsPlaceholder}
                  />
                </div>
              </div>
              <div className="modal-dialog__foot">
                <button
                  type="button"
                  className="btn"
                  onClick={() => setScimModalOpen(false)}
                >
                  {t.admin.cancel}
                </button>
                <button
                  type="submit"
                  className="btn btn--primary"
                  disabled={submitting || !scimName.trim()}
                >
                  {t.admin.create}
                </button>
              </div>
            </form>
          </div>
        </div>
      )}

      {/* ================================================================== */}
      {/* Modal: Create Guardrail Policy                                     */}
      {/* ================================================================== */}
      {guardrailModalOpen && (
        <div
          className="overlay-scrim"
          onClick={(e) => {
            if (e.target === e.currentTarget) setGuardrailModalOpen(false);
          }}
        >
          <div
            className="modal-dialog modal-dialog--wide"
            role="dialog"
            aria-modal="true"
            aria-labelledby="ent-guardrail-modal-title"
          >
            <div className="modal-dialog__head">
              <h3 id="ent-guardrail-modal-title" className="modal-dialog__title">
                {te.guardrailsModalTitle}
              </h3>
              <button
                type="button"
                className="btn btn--ghost btn--icon-sm"
                onClick={() => setGuardrailModalOpen(false)}
                aria-label={t.admin.close}
              >
                <X size={16} strokeWidth={1.75} aria-hidden="true" />
              </button>
            </div>
            <form onSubmit={(e) => void handleCreateGuardrail(e)}>
              <div className="modal-dialog__body">
                <div className="admin-form-grid">
                  <div className="params-group">
                    <label htmlFor="gr-name" className="params-label">
                      {te.guardrailsFieldName} *
                    </label>
                    <input
                      id="gr-name"
                      type="text"
                      className="input"
                      value={grName}
                      onChange={(e) => setGrName(e.target.value)}
                      placeholder={te.guardrailsFieldNamePlaceholder}
                      required
                    />
                  </div>
                  <div className="params-group">
                    <label htmlFor="gr-kind" className="params-label">
                      {te.guardrailsFieldKind}
                    </label>
                    <select
                      id="gr-kind"
                      className="select"
                      value={grKind}
                      onChange={(e) => handleGuardrailKindChange(e.target.value as GuardrailKind)}
                    >
                      {GUARDRAIL_KINDS.map((kind) => (
                        <option key={kind} value={kind}>
                          {kind}
                        </option>
                      ))}
                    </select>
                  </div>
                  <div className="params-group">
                    <label htmlFor="gr-mode" className="params-label">
                      {te.guardrailsFieldMode}
                    </label>
                    <select
                      id="gr-mode"
                      className="select"
                      value={grMode}
                      onChange={(e) => setGrMode(e.target.value as GuardrailMode)}
                    >
                      {GUARDRAIL_MODES.map((mode) => (
                        <option key={mode} value={mode}>
                          {mode}
                        </option>
                      ))}
                    </select>
                  </div>
                  <div className="params-group">
                    <label htmlFor="gr-scope-org" className="params-label">
                      {te.guardrailsFieldScopeOrg}
                    </label>
                    <input
                      id="gr-scope-org"
                      type="text"
                      className="input mono"
                      value={grScopeOrg}
                      onChange={(e) => setGrScopeOrg(e.target.value)}
                      placeholder="org-id"
                    />
                  </div>
                  <div className="params-group">
                    <label htmlFor="gr-scope-team" className="params-label">
                      {te.guardrailsFieldScopeTeam}
                    </label>
                    <input
                      id="gr-scope-team"
                      type="text"
                      className="input mono"
                      value={grScopeTeam}
                      onChange={(e) => setGrScopeTeam(e.target.value)}
                      placeholder="team-id"
                    />
                  </div>
                  <div className="params-group">
                    <label htmlFor="gr-scope-key" className="params-label">
                      {te.guardrailsFieldScopeKey}
                    </label>
                    <input
                      id="gr-scope-key"
                      type="text"
                      className="input mono"
                      value={grScopeKey}
                      onChange={(e) => setGrScopeKey(e.target.value)}
                      placeholder="key-id"
                    />
                  </div>
                </div>

                <div className="params-group">
                  <div className="enterprise-label-row">
                    <label htmlFor="gr-config-json" className="params-label">
                      {te.guardrailsFieldConfigJson}
                    </label>
                    <button
                      type="button"
                      className="btn btn--sm btn--ghost"
                      onClick={() => {
                        setGrConfigJson(GUARDRAIL_TEMPLATES[grKind]);
                        setGrJsonError(null);
                      }}
                    >
                      {te.guardrailsResetTemplate}
                    </button>
                  </div>
                  <textarea
                    id="gr-config-json"
                    className="input mono enterprise-json-textarea"
                    rows={6}
                    value={grConfigJson}
                    onChange={(e) => {
                      setGrConfigJson(e.target.value);
                      if (grJsonError) setGrJsonError(null);
                    }}
                  />
                  {grJsonError && <div className="msg-error">{grJsonError}</div>}
                </div>

                <label className="admin-checkbox-row">
                  <input
                    type="checkbox"
                    checked={grEnabled}
                    onChange={(e) => setGrEnabled(e.target.checked)}
                  />
                  <span>{te.guardrailsFieldEnabled}</span>
                </label>
              </div>
              <div className="modal-dialog__foot">
                <button
                  type="button"
                  className="btn"
                  onClick={() => setGuardrailModalOpen(false)}
                >
                  {t.admin.cancel}
                </button>
                <button
                  type="submit"
                  className="btn btn--primary"
                  disabled={submitting || !grName.trim()}
                >
                  {t.admin.save}
                </button>
              </div>
            </form>
          </div>
        </div>
      )}

      {/* ================================================================== */}
      {/* Modal: Register MCP Server                                         */}
      {/* ================================================================== */}
      {mcpModalOpen && (
        <div
          className="overlay-scrim"
          onClick={(e) => {
            if (e.target === e.currentTarget) setMcpModalOpen(false);
          }}
        >
          <div
            className="modal-dialog modal-dialog--wide"
            role="dialog"
            aria-modal="true"
            aria-labelledby="ent-mcp-modal-title"
          >
            <div className="modal-dialog__head">
              <h3 id="ent-mcp-modal-title" className="modal-dialog__title">
                {te.mcpModalTitle}
              </h3>
              <button
                type="button"
                className="btn btn--ghost btn--icon-sm"
                onClick={() => setMcpModalOpen(false)}
                aria-label={t.admin.close}
              >
                <X size={16} strokeWidth={1.75} aria-hidden="true" />
              </button>
            </div>
            <form onSubmit={(e) => void handleRegisterMcpServer(e)}>
              <div className="modal-dialog__body">
                <div className="admin-form-grid">
                  <div className="params-group">
                    <label htmlFor="mcp-name" className="params-label">
                      {te.mcpFieldName} *
                    </label>
                    <input
                      id="mcp-name"
                      type="text"
                      className="input mono"
                      value={mcpName}
                      onChange={(e) => setMcpName(e.target.value)}
                      placeholder={te.mcpFieldNamePlaceholder}
                      required
                    />
                  </div>
                  <div className="params-group">
                    <label htmlFor="mcp-transport" className="params-label">
                      {te.mcpFieldTransport}
                    </label>
                    <select
                      id="mcp-transport"
                      className="select"
                      value={mcpTransport}
                      onChange={(e) =>
                        setMcpTransport(e.target.value as 'streamable_http' | 'stdio')
                      }
                    >
                      <option value="streamable_http">streamable_http</option>
                      <option value="stdio">stdio</option>
                    </select>
                  </div>
                </div>

                {mcpTransport === 'streamable_http' ? (
                  <>
                    <div className="admin-form-grid">
                      <div className="params-group">
                        <label htmlFor="mcp-url" className="params-label">
                          {te.mcpFieldUrl} *
                        </label>
                        <input
                          id="mcp-url"
                          type="url"
                          className="input mono"
                          value={mcpUrl}
                          onChange={(e) => setMcpUrl(e.target.value)}
                          placeholder={te.mcpFieldUrlPlaceholder}
                          required
                        />
                      </div>
                      <div className="params-group">
                        <label htmlFor="mcp-auth-mode" className="params-label">
                          {te.mcpFieldAuthMode}
                        </label>
                        <select
                          id="mcp-auth-mode"
                          className="select"
                          value={mcpAuthMode}
                          onChange={(e) => setMcpAuthMode(e.target.value as MCPAuthMode)}
                        >
                          {MCP_AUTH_MODES.map((m) => (
                            <option key={m} value={m}>
                              {m}
                            </option>
                          ))}
                        </select>
                      </div>
                    </div>

                    {mcpAuthMode === 'bearer' && (
                      <div className="params-group">
                        <label htmlFor="mcp-auth-token" className="params-label">
                          {te.mcpFieldAuthToken}
                        </label>
                        <input
                          id="mcp-auth-token"
                          type="password"
                          className="input mono"
                          value={mcpAuthToken}
                          onChange={(e) => setMcpAuthToken(e.target.value)}
                          autoComplete="off"
                        />
                      </div>
                    )}

                    {mcpAuthMode === 'oauth2_client_credentials' && (
                      <div className="admin-form-grid">
                        <div className="params-group">
                          <label htmlFor="mcp-token-url" className="params-label">
                            {te.mcpFieldTokenUrl}
                          </label>
                          <input
                            id="mcp-token-url"
                            type="url"
                            className="input mono"
                            value={mcpTokenUrl}
                            onChange={(e) => setMcpTokenUrl(e.target.value)}
                            placeholder="https://idp.example.com/oauth2/token"
                          />
                        </div>
                        <div className="params-group">
                          <label htmlFor="mcp-client-id" className="params-label">
                            {te.mcpFieldClientId}
                          </label>
                          <input
                            id="mcp-client-id"
                            type="text"
                            className="input mono"
                            value={mcpClientId}
                            onChange={(e) => setMcpClientId(e.target.value)}
                          />
                        </div>
                        <div className="params-group">
                          <label htmlFor="mcp-client-secret" className="params-label">
                            {te.mcpFieldClientSecret}
                          </label>
                          <input
                            id="mcp-client-secret"
                            type="password"
                            className="input mono"
                            value={mcpClientSecret}
                            onChange={(e) => setMcpClientSecret(e.target.value)}
                            autoComplete="off"
                          />
                        </div>
                        <div className="params-group">
                          <label htmlFor="mcp-scopes" className="params-label">
                            {te.mcpFieldScopes}
                          </label>
                          <input
                            id="mcp-scopes"
                            type="text"
                            className="input mono"
                            value={mcpScopes}
                            onChange={(e) => setMcpScopes(e.target.value)}
                            placeholder="mcp:read, mcp:tools"
                          />
                        </div>
                      </div>
                    )}

                    <label className="admin-checkbox-row">
                      <input
                        type="checkbox"
                        checked={mcpAllowPrivate}
                        onChange={(e) => setMcpAllowPrivate(e.target.checked)}
                      />
                      <span>{te.mcpFieldAllowPrivate}</span>
                    </label>
                  </>
                ) : (
                  <div className="admin-form-grid">
                    <div className="params-group">
                      <label htmlFor="mcp-cmd" className="params-label">
                        {te.mcpFieldCommand} *
                      </label>
                      <input
                        id="mcp-cmd"
                        type="text"
                        className="input mono"
                        value={mcpCommand}
                        onChange={(e) => setMcpCommand(e.target.value)}
                        placeholder={te.mcpFieldCommandPlaceholder}
                        required
                      />
                    </div>
                    <div className="params-group">
                      <label htmlFor="mcp-args" className="params-label">
                        {te.mcpFieldArgs}
                      </label>
                      <input
                        id="mcp-args"
                        type="text"
                        className="input mono"
                        value={mcpArgs}
                        onChange={(e) => setMcpArgs(e.target.value)}
                        placeholder={te.mcpFieldArgsPlaceholder}
                      />
                    </div>
                  </div>
                )}

                <label className="admin-checkbox-row">
                  <input
                    type="checkbox"
                    checked={mcpServerEnabled}
                    onChange={(e) => setMcpServerEnabled(e.target.checked)}
                  />
                  <span>{te.mcpFieldEnabled}</span>
                </label>
              </div>
              <div className="modal-dialog__foot">
                <button
                  type="button"
                  className="btn"
                  onClick={() => setMcpModalOpen(false)}
                >
                  {t.admin.cancel}
                </button>
                <button
                  type="submit"
                  className="btn btn--primary"
                  disabled={
                    submitting ||
                    !mcpName.trim() ||
                    (mcpTransport === 'streamable_http' ? !mcpUrl.trim() : !mcpCommand.trim())
                  }
                >
                  {t.admin.save}
                </button>
              </div>
            </form>
          </div>
        </div>
      )}

      {/* ================================================================== */}
      {/* Modal: Register A2A Agent                                          */}
      {/* ================================================================== */}
      {agentModalOpen && (
        <div
          className="overlay-scrim"
          onClick={(e) => {
            if (e.target === e.currentTarget) setAgentModalOpen(false);
          }}
        >
          <div
            className="modal-dialog modal-dialog--wide"
            role="dialog"
            aria-modal="true"
            aria-labelledby="ent-agent-modal-title"
          >
            <div className="modal-dialog__head">
              <h3 id="ent-agent-modal-title" className="modal-dialog__title">
                {te.agentsModalTitle}
              </h3>
              <button
                type="button"
                className="btn btn--ghost btn--icon-sm"
                onClick={() => setAgentModalOpen(false)}
                aria-label={t.admin.close}
              >
                <X size={16} strokeWidth={1.75} aria-hidden="true" />
              </button>
            </div>
            <form onSubmit={(e) => void handleRegisterAgent(e)}>
              <div className="modal-dialog__body">
                <div className="admin-form-grid">
                  <div className="params-group">
                    <label htmlFor="agent-name" className="params-label">
                      {te.agentsFieldName} *
                    </label>
                    <input
                      id="agent-name"
                      type="text"
                      className="input mono"
                      value={agentName}
                      onChange={(e) => setAgentName(e.target.value)}
                      placeholder={te.agentsFieldNamePlaceholder}
                      required
                    />
                  </div>
                  <div className="params-group">
                    <label htmlFor="agent-adapter" className="params-label">
                      {te.agentsFieldAdapter}
                    </label>
                    <select
                      id="agent-adapter"
                      className="select"
                      value={agentAdapter}
                      onChange={(e) => setAgentAdapter(e.target.value as A2AAdapterType)}
                    >
                      {A2A_ADAPTERS.map((ad) => (
                        <option key={ad} value={ad}>
                          {ad}
                        </option>
                      ))}
                    </select>
                  </div>
                </div>

                <div className="params-group">
                  <label htmlFor="agent-endpoint" className="params-label">
                    {te.agentsFieldEndpoint} *
                  </label>
                  <input
                    id="agent-endpoint"
                    type="url"
                    className="input mono"
                    value={agentEndpoint}
                    onChange={(e) => setAgentEndpoint(e.target.value)}
                    placeholder={te.agentsFieldEndpointPlaceholder}
                    required
                  />
                </div>

                <div className="params-group">
                  <label htmlFor="agent-desc" className="params-label">
                    {te.agentsFieldDescription}
                  </label>
                  <input
                    id="agent-desc"
                    type="text"
                    className="input"
                    value={agentDesc}
                    onChange={(e) => setAgentDesc(e.target.value)}
                    placeholder={te.agentsFieldDescriptionPlaceholder}
                  />
                </div>

                <div className="admin-form-grid">
                  <div className="params-group">
                    <label htmlFor="agent-teams" className="params-label">
                      {te.agentsFieldAllowedTeams}
                    </label>
                    <input
                      id="agent-teams"
                      type="text"
                      className="input mono"
                      value={agentTeams}
                      onChange={(e) => setAgentTeams(e.target.value)}
                      placeholder={te.agentsFieldScopePlaceholder}
                    />
                  </div>
                  <div className="params-group">
                    <label htmlFor="agent-keys" className="params-label">
                      {te.agentsFieldAllowedKeys}
                    </label>
                    <input
                      id="agent-keys"
                      type="text"
                      className="input mono"
                      value={agentKeys}
                      onChange={(e) => setAgentKeys(e.target.value)}
                      placeholder={te.agentsFieldScopePlaceholder}
                    />
                  </div>
                </div>

                <div className="params-group">
                  <label htmlFor="agent-orgs" className="params-label">
                    {te.agentsFieldAllowedOrgs}
                  </label>
                  <input
                    id="agent-orgs"
                    type="text"
                    className="input mono"
                    value={agentOrgs}
                    onChange={(e) => setAgentOrgs(e.target.value)}
                    placeholder={te.agentsFieldScopePlaceholder}
                  />
                </div>

                <label className="admin-checkbox-row">
                  <input
                    type="checkbox"
                    checked={agentEnabled}
                    onChange={(e) => setAgentEnabled(e.target.checked)}
                  />
                  <span>{te.agentsFieldEnabled}</span>
                </label>
              </div>
              <div className="modal-dialog__foot">
                <button
                  type="button"
                  className="btn"
                  onClick={() => setAgentModalOpen(false)}
                >
                  {t.admin.cancel}
                </button>
                <button
                  type="submit"
                  className="btn btn--primary"
                  disabled={submitting || !agentName.trim() || !agentEndpoint.trim()}
                >
                  {t.admin.save}
                </button>
              </div>
            </form>
          </div>
        </div>
      )}

      {/* ================================================================== */}
      {/* Shared Confirm Delete Modal                                        */}
      {/* ================================================================== */}
      {confirmDelete && (
        <div
          className="overlay-scrim"
          onClick={(e) => {
            if (e.target === e.currentTarget) setConfirmDelete(null);
          }}
        >
          <div
            className="modal-dialog"
            role="dialog"
            aria-modal="true"
            aria-labelledby="ent-confirm-del-title"
          >
            <div className="modal-dialog__head">
              <h3 id="ent-confirm-del-title" className="modal-dialog__title">
                {t.admin.delete}
              </h3>
              <button
                type="button"
                className="btn btn--ghost btn--icon-sm"
                onClick={() => setConfirmDelete(null)}
                aria-label={t.admin.close}
              >
                <X size={16} strokeWidth={1.75} aria-hidden="true" />
              </button>
            </div>
            <div className="modal-dialog__body">
              <p className="params-hint">{confirmDeleteMessage}</p>
              <div className="admin-confirm-target mono">{confirmDelete.label}</div>
            </div>
            <div className="modal-dialog__foot">
              <button
                type="button"
                className="btn"
                onClick={() => setConfirmDelete(null)}
              >
                {t.admin.cancel}
              </button>
              <button
                type="button"
                className="btn btn--danger"
                disabled={submitting}
                onClick={() => void handleConfirmDeleteExecute()}
              >
                {t.admin.delete}
              </button>
            </div>
          </div>
        </div>
      )}
    </div>
  );
}
