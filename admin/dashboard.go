package admin

const dashboardTemplate = `<!DOCTYPE html>
<html lang="en" data-theme="dark">
<head>
    <meta charset="UTF-8">
    <meta name="viewport" content="width=device-width, initial-scale=1.0">
    <title>Ogem Admin Dashboard</title>
    <style>
        :root {
            --bg: #0b0e14;
            --bg-elevated: #121722;
            --bg-subtle: #181f2e;
            --bg-code: #090c11;
            --border: #252f42;
            --border-strong: #34415b;
            --text: #f1f5f9;
            --text-muted: #94a3b8;
            --text-dim: #64748b;
            --accent: #f97316;
            --accent-hover: #ea580c;
            --accent-soft: rgba(249, 115, 22, 0.14);
            --green: #10b981;
            --green-soft: rgba(16, 185, 129, 0.14);
            --amber: #f59e0b;
            --amber-soft: rgba(245, 158, 11, 0.14);
            --red: #ef4444;
            --red-soft: rgba(239, 68, 68, 0.14);
            --blue: #38bdf8;
            --blue-soft: rgba(56, 189, 248, 0.14);
            --purple: #a78bfa;
            --purple-soft: rgba(167, 139, 250, 0.14);
            --shadow: 0 8px 24px rgba(0, 0, 0, 0.28);
            --radius: 10px;
            --radius-sm: 6px;
            --font-sans: -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, Inter, Helvetica, Arial, sans-serif;
            --font-mono: ui-monospace, SFMono-Regular, "SF Mono", Menlo, Monaco, Consolas, monospace;
        }
        html[data-theme="light"] {
            --bg: #f4f6fa;
            --bg-elevated: #ffffff;
            --bg-subtle: #eef2f7;
            --bg-code: #0f172a;
            --border: #dbe2ec;
            --border-strong: #bcc8d9;
            --text: #0f172a;
            --text-muted: #475569;
            --text-dim: #64748b;
            --accent: #ea580c;
            --accent-hover: #c2410c;
            --accent-soft: rgba(234, 88, 12, 0.10);
            --green: #059669;
            --green-soft: rgba(5, 150, 105, 0.11);
            --amber: #d97706;
            --amber-soft: rgba(217, 119, 6, 0.12);
            --red: #dc2626;
            --red-soft: rgba(220, 38, 38, 0.11);
            --blue: #0284c7;
            --blue-soft: rgba(2, 132, 199, 0.11);
            --purple: #7c3aed;
            --purple-soft: rgba(124, 58, 237, 0.11);
            --shadow: 0 4px 16px rgba(15, 23, 42, 0.06);
        }
        * {
            margin: 0;
            padding: 0;
            box-sizing: border-box;
        }
        body {
            font-family: var(--font-sans);
            background: var(--bg);
            color: var(--text);
            line-height: 1.5;
            min-height: 100vh;
            -webkit-font-smoothing: antialiased;
        }
        button, input, select, textarea {
            font: inherit;
            color: inherit;
        }
        .shell {
            max-width: 1380px;
            margin: 0 auto;
            padding: 20px 24px 48px;
        }
        /* Top bar */
        .topbar {
            display: flex;
            flex-wrap: wrap;
            justify-content: space-between;
            align-items: center;
            gap: 16px;
            padding-bottom: 18px;
            border-bottom: 1px solid var(--border);
            margin-bottom: 18px;
        }
        .brand {
            display: flex;
            align-items: center;
            gap: 12px;
        }
        .brand-mark {
            width: 36px;
            height: 36px;
            border-radius: 9px;
            background: linear-gradient(135deg, #f97316, #fb923c);
            display: inline-flex;
            align-items: center;
            justify-content: center;
            color: #fff;
            font-weight: 800;
            font-size: 1rem;
            letter-spacing: -0.02em;
            box-shadow: 0 2px 10px rgba(249, 115, 22, 0.35);
            flex-shrink: 0;
        }
        .brand h1 {
            font-size: 1.25rem;
            font-weight: 700;
            letter-spacing: -0.02em;
            line-height: 1.2;
        }
        .brand-sub {
            font-size: 0.78rem;
            color: var(--text-muted);
            display: flex;
            align-items: center;
            gap: 8px;
            margin-top: 2px;
        }
        .dot-live {
            width: 8px;
            height: 8px;
            border-radius: 50%;
            background: var(--green);
            display: inline-block;
            box-shadow: 0 0 0 3px var(--green-soft);
        }
        .topbar-controls {
            display: flex;
            flex-wrap: wrap;
            align-items: center;
            gap: 10px;
        }
        .auth-box {
            display: flex;
            align-items: center;
            gap: 6px;
            background: var(--bg-elevated);
            border: 1px solid var(--border);
            border-radius: var(--radius-sm);
            padding: 4px 6px 4px 10px;
        }
        .auth-box label {
            font-size: 0.75rem;
            font-weight: 600;
            color: var(--text-muted);
            white-space: nowrap;
        }
        .auth-box input {
            background: transparent;
            border: none;
            outline: none;
            font-family: var(--font-mono);
            font-size: 0.8rem;
            width: 175px;
            color: var(--text);
        }
        .auth-box input::placeholder {
            color: var(--text-dim);
        }
        /* Buttons */
        .btn {
            display: inline-flex;
            align-items: center;
            justify-content: center;
            gap: 6px;
            border: 1px solid var(--border);
            background: var(--bg-elevated);
            color: var(--text);
            padding: 7px 12px;
            border-radius: var(--radius-sm);
            font-size: 0.82rem;
            font-weight: 600;
            cursor: pointer;
            transition: background 0.15s ease, border-color 0.15s ease, transform 0.05s ease;
            white-space: nowrap;
        }
        .btn:hover:not(:disabled) {
            background: var(--bg-subtle);
            border-color: var(--border-strong);
        }
        .btn:active:not(:disabled) {
            transform: translateY(1px);
        }
        .btn:disabled {
            opacity: 0.55;
            cursor: not-allowed;
        }
        .btn-primary {
            background: var(--accent);
            border-color: var(--accent);
            color: #ffffff;
        }
        .btn-primary:hover:not(:disabled) {
            background: var(--accent-hover);
            border-color: var(--accent-hover);
        }
        .btn-danger {
            background: var(--red-soft);
            border-color: rgba(239, 68, 68, 0.35);
            color: var(--red);
        }
        .btn-danger:hover:not(:disabled) {
            background: var(--red);
            border-color: var(--red);
            color: #ffffff;
        }
        .btn-sm {
            padding: 4px 9px;
            font-size: 0.76rem;
        }
        .btn-ghost {
            background: transparent;
            border-color: transparent;
            color: var(--text-muted);
        }
        .btn-ghost:hover:not(:disabled) {
            background: var(--bg-subtle);
            color: var(--text);
        }
        /* Alert banner */
        .notice {
            display: none;
            align-items: center;
            justify-content: space-between;
            gap: 12px;
            padding: 10px 14px;
            border-radius: var(--radius-sm);
            font-size: 0.84rem;
            margin-bottom: 16px;
            border: 1px solid var(--border);
            background: var(--bg-elevated);
        }
        .notice.visible {
            display: flex;
        }
        .notice.warn {
            background: var(--amber-soft);
            border-color: rgba(245, 158, 11, 0.35);
            color: var(--text);
        }
        .notice.error {
            background: var(--red-soft);
            border-color: rgba(239, 68, 68, 0.35);
            color: var(--text);
        }
        .notice.success {
            background: var(--green-soft);
            border-color: rgba(16, 185, 129, 0.35);
            color: var(--text);
        }
        /* Tabs */
        .tabs {
            display: flex;
            flex-wrap: wrap;
            gap: 6px;
            border-bottom: 1px solid var(--border);
            margin-bottom: 22px;
        }
        .tab-btn {
            background: transparent;
            border: none;
            border-bottom: 2px solid transparent;
            padding: 10px 16px;
            font-size: 0.88rem;
            font-weight: 600;
            color: var(--text-muted);
            cursor: pointer;
            display: inline-flex;
            align-items: center;
            gap: 8px;
            margin-bottom: -1px;
            transition: color 0.15s ease, border-color 0.15s ease;
        }
        .tab-btn:hover {
            color: var(--text);
        }
        .tab-btn[aria-selected="true"] {
            color: var(--accent);
            border-bottom-color: var(--accent);
        }
        .tab-pill {
            font-size: 0.72rem;
            font-family: var(--font-mono);
            padding: 1px 7px;
            border-radius: 999px;
            background: var(--bg-subtle);
            color: var(--text-muted);
        }
        .tab-btn[aria-selected="true"] .tab-pill {
            background: var(--accent-soft);
            color: var(--accent);
        }
        .tab-panel {
            display: none;
        }
        .tab-panel.active {
            display: block;
        }
        /* KPI Grid */
        .kpi-grid {
            display: grid;
            grid-template-columns: repeat(auto-fit, minmax(195px, 1fr));
            gap: 14px;
            margin-bottom: 20px;
        }
        .kpi-card {
            background: var(--bg-elevated);
            border: 1px solid var(--border);
            border-radius: var(--radius);
            padding: 16px 18px;
            box-shadow: var(--shadow);
        }
        .kpi-label {
            font-size: 0.75rem;
            font-weight: 600;
            text-transform: uppercase;
            letter-spacing: 0.04em;
            color: var(--text-muted);
            margin-bottom: 6px;
        }
        .kpi-value {
            font-size: 1.65rem;
            font-weight: 700;
            font-variant-numeric: tabular-nums;
            letter-spacing: -0.02em;
            color: var(--text);
        }
        .kpi-value.accent {
            color: var(--accent);
        }
        .kpi-meta {
            font-size: 0.75rem;
            color: var(--text-dim);
            margin-top: 4px;
        }
        /* Panels & Layout */
        .panel {
            background: var(--bg-elevated);
            border: 1px solid var(--border);
            border-radius: var(--radius);
            padding: 20px;
            box-shadow: var(--shadow);
            margin-bottom: 20px;
        }
        .panel-header {
            display: flex;
            flex-wrap: wrap;
            justify-content: space-between;
            align-items: center;
            gap: 12px;
            margin-bottom: 16px;
            padding-bottom: 12px;
            border-bottom: 1px solid var(--border);
        }
        .panel-title {
            font-size: 1rem;
            font-weight: 700;
            letter-spacing: -0.01em;
        }
        .panel-subtitle {
            font-size: 0.8rem;
            color: var(--text-muted);
            margin-top: 2px;
        }
        .panel-actions {
            display: flex;
            flex-wrap: wrap;
            align-items: center;
            gap: 8px;
        }
        .grid-2 {
            display: grid;
            grid-template-columns: repeat(auto-fit, minmax(380px, 1fr));
            gap: 20px;
        }
        /* Badges */
        .badge {
            display: inline-flex;
            align-items: center;
            gap: 4px;
            font-size: 0.72rem;
            font-weight: 600;
            padding: 2px 8px;
            border-radius: 999px;
            white-space: nowrap;
        }
        .badge-green {
            background: var(--green-soft);
            color: var(--green);
        }
        .badge-amber {
            background: var(--amber-soft);
            color: var(--amber);
        }
        .badge-red {
            background: var(--red-soft);
            color: var(--red);
        }
        .badge-blue {
            background: var(--blue-soft);
            color: var(--blue);
        }
        .badge-purple {
            background: var(--purple-soft);
            color: var(--purple);
        }
        .badge-neutral {
            background: var(--bg-subtle);
            color: var(--text-muted);
        }
        /* Tables */
        .table-wrap {
            overflow-x: auto;
        }
        table {
            width: 100%;
            border-collapse: collapse;
            font-size: 0.84rem;
        }
        th {
            text-align: left;
            font-size: 0.73rem;
            font-weight: 600;
            text-transform: uppercase;
            letter-spacing: 0.04em;
            color: var(--text-muted);
            padding: 10px 12px;
            border-bottom: 1px solid var(--border);
            white-space: nowrap;
        }
        td {
            padding: 11px 12px;
            border-bottom: 1px solid var(--border);
            vertical-align: middle;
            font-variant-numeric: tabular-nums;
        }
        tr:last-child td {
            border-bottom: none;
        }
        tbody tr:hover {
            background: var(--bg-subtle);
        }
        .mono {
            font-family: var(--font-mono);
            font-size: 0.8rem;
        }
        .empty-state {
            text-align: center;
            padding: 28px 16px;
            color: var(--text-muted);
            font-size: 0.86rem;
        }
        /* Health meter */
        .health-bar-wrap {
            display: flex;
            align-items: center;
            gap: 8px;
            min-width: 130px;
        }
        .health-bar {
            flex: 1;
            height: 7px;
            border-radius: 999px;
            background: var(--bg-subtle);
            overflow: hidden;
        }
        .health-bar-fill {
            height: 100%;
            border-radius: 999px;
            background: var(--green);
            transition: width 0.2s ease;
        }
        .health-bar-fill.degraded {
            background: var(--amber);
        }
        .health-bar-fill.down {
            background: var(--red);
        }
        /* Forms */
        .form-grid {
            display: grid;
            grid-template-columns: repeat(auto-fit, minmax(190px, 1fr));
            gap: 12px;
            margin-bottom: 14px;
        }
        .field {
            display: flex;
            flex-direction: column;
            gap: 5px;
        }
        .field label {
            font-size: 0.76rem;
            font-weight: 600;
            color: var(--text-muted);
        }
        .field input, .field select, .field textarea {
            background: var(--bg);
            border: 1px solid var(--border);
            border-radius: var(--radius-sm);
            padding: 8px 10px;
            font-size: 0.84rem;
            color: var(--text);
            outline: none;
            transition: border-color 0.15s ease;
        }
        .field input:focus, .field select:focus, .field textarea:focus {
            border-color: var(--accent);
        }
        .field textarea {
            resize: vertical;
            min-height: 88px;
            font-family: var(--font-sans);
        }
        /* Created key one-time reveal */
        .secret-reveal {
            display: none;
            margin-top: 14px;
            padding: 14px 16px;
            border-radius: var(--radius-sm);
            border: 1px solid rgba(16, 185, 129, 0.45);
            background: var(--green-soft);
        }
        .secret-reveal.visible {
            display: block;
        }
        .secret-reveal-head {
            display: flex;
            flex-wrap: wrap;
            justify-content: space-between;
            align-items: center;
            gap: 8px;
            margin-bottom: 8px;
        }
        .secret-reveal-title {
            font-size: 0.84rem;
            font-weight: 700;
            color: var(--green);
        }
        .secret-box {
            background: var(--bg-code);
            color: #e2e8f0;
            font-family: var(--font-mono);
            font-size: 0.82rem;
            padding: 10px 12px;
            border-radius: var(--radius-sm);
            word-break: break-all;
            margin-bottom: 10px;
            user-select: all;
        }
        /* Quick connect snippets */
        .snippet-grid {
            display: grid;
            grid-template-columns: repeat(auto-fit, minmax(340px, 1fr));
            gap: 14px;
        }
        .snippet-card {
            background: var(--bg);
            border: 1px solid var(--border);
            border-radius: var(--radius-sm);
            padding: 14px;
            display: flex;
            flex-direction: column;
            gap: 8px;
        }
        .snippet-head {
            display: flex;
            justify-content: space-between;
            align-items: center;
            gap: 8px;
        }
        .snippet-name {
            font-size: 0.86rem;
            font-weight: 700;
        }
        .snippet-code {
            background: var(--bg-code);
            color: #e2e8f0;
            font-family: var(--font-mono);
            font-size: 0.76rem;
            line-height: 1.55;
            padding: 12px;
            border-radius: var(--radius-sm);
            overflow-x: auto;
            white-space: pre;
            margin: 0;
        }
        /* Filters */
        .filter-bar {
            display: flex;
            flex-wrap: wrap;
            align-items: center;
            gap: 10px;
            margin-bottom: 16px;
        }
        .filter-bar input[type="search"] {
            flex: 1;
            min-width: 210px;
            background: var(--bg);
            border: 1px solid var(--border);
            border-radius: var(--radius-sm);
            padding: 7px 11px;
            font-size: 0.84rem;
            outline: none;
        }
        .filter-bar input[type="search"]:focus {
            border-color: var(--accent);
        }
        .filter-bar select {
            background: var(--bg);
            border: 1px solid var(--border);
            border-radius: var(--radius-sm);
            padding: 7px 10px;
            font-size: 0.82rem;
            outline: none;
        }
        .segmented {
            display: inline-flex;
            border: 1px solid var(--border);
            border-radius: var(--radius-sm);
            overflow: hidden;
        }
        .segmented button {
            background: var(--bg);
            border: none;
            border-right: 1px solid var(--border);
            padding: 6px 11px;
            font-size: 0.78rem;
            font-weight: 600;
            color: var(--text-muted);
            cursor: pointer;
        }
        .segmented button:last-child {
            border-right: none;
        }
        .segmented button.active {
            background: var(--accent-soft);
            color: var(--accent);
        }
        .check-label {
            display: inline-flex;
            align-items: center;
            gap: 6px;
            font-size: 0.8rem;
            color: var(--text-muted);
            cursor: pointer;
            user-select: none;
        }
        /* Playground */
        .attr-grid {
            display: grid;
            grid-template-columns: repeat(auto-fit, minmax(165px, 1fr));
            gap: 10px;
            margin-bottom: 14px;
        }
        .attr-card {
            background: var(--bg);
            border: 1px solid var(--border);
            border-radius: var(--radius-sm);
            padding: 10px 12px;
        }
        .attr-key {
            font-family: var(--font-mono);
            font-size: 0.71rem;
            color: var(--text-muted);
            margin-bottom: 4px;
        }
        .attr-val {
            font-family: var(--font-mono);
            font-size: 0.84rem;
            font-weight: 600;
            color: var(--text);
            word-break: break-word;
        }
        .reply-box {
            background: var(--bg);
            border: 1px solid var(--border);
            border-radius: var(--radius-sm);
            padding: 12px 14px;
            font-size: 0.88rem;
            white-space: pre-wrap;
            margin-bottom: 12px;
            min-height: 44px;
        }
        .code-output {
            background: var(--bg-code);
            color: #e2e8f0;
            font-family: var(--font-mono);
            font-size: 0.76rem;
            line-height: 1.5;
            padding: 14px;
            border-radius: var(--radius-sm);
            overflow-x: auto;
            max-height: 360px;
            white-space: pre;
        }
        .chip-row {
            display: flex;
            flex-wrap: wrap;
            gap: 6px;
            margin-top: 4px;
        }
        .chip {
            border: 1px solid var(--border);
            background: var(--bg-subtle);
            color: var(--text-muted);
            font-family: var(--font-mono);
            font-size: 0.72rem;
            padding: 2px 8px;
            border-radius: 999px;
            cursor: pointer;
        }
        .chip:hover {
            border-color: var(--accent);
            color: var(--accent);
        }
        .status-text {
            font-size: 0.8rem;
            color: var(--text-muted);
        }
        @media (max-width: 720px) {
            .shell {
                padding: 14px 14px 36px;
            }
            .grid-2, .snippet-grid {
                grid-template-columns: 1fr;
            }
            .auth-box input {
                width: 130px;
            }
        }
    </style>
</head>
<body>
    <div class="shell">
        <header class="topbar">
            <div class="brand">
                <span class="brand-mark" aria-hidden="true">OG</span>
                <div>
                    <h1>Ogem Admin Dashboard</h1>
                    <div class="brand-sub">
                        <span class="dot-live" aria-hidden="true"></span>
                        <span>Single-Binary Proxy Console</span>
                        <span class="mono" id="sys-version">{{.SystemStatus.Version}}</span>
                    </div>
                </div>
            </div>
            <div class="topbar-controls">
                <div class="auth-box" title="Held strictly in browser memory for /admin/api/* Authorization headers. Never stored in URLs, cookies, or local storage.">
                    <label for="master-key-input">Master Key</label>
                    <input id="master-key-input" type="password" placeholder="In-memory header key" autocomplete="off" spellcheck="false">
                    <button type="button" class="btn btn-sm" id="btn-apply-master">Connect</button>
                    <button type="button" class="btn btn-sm btn-ghost" id="btn-clear-master">Clear</button>
                </div>
                <button type="button" class="btn" id="btn-refresh-all">Refresh</button>
                <button type="button" class="btn" id="btn-theme-toggle" aria-label="Toggle color theme">Light Mode</button>
            </div>
        </header>

        <div id="global-notice" class="notice" role="status" aria-live="polite">
            <span id="global-notice-text"></span>
            <button type="button" class="btn btn-sm btn-ghost" id="btn-dismiss-notice">Dismiss</button>
        </div>

        <nav class="tabs" role="tablist" aria-label="Dashboard sections">
            <button type="button" class="tab-btn" role="tab" id="tab-overview" aria-controls="panel-overview" aria-selected="true" data-tab="overview">
                Overview
            </button>
            <button type="button" class="tab-btn" role="tab" id="tab-keys" aria-controls="panel-keys" aria-selected="false" data-tab="keys">
                Virtual Keys &amp; Quick Connect
                <span class="tab-pill" id="tab-pill-keys">{{.ActiveKeys}}</span>
            </button>
            <button type="button" class="tab-btn" role="tab" id="tab-providers" aria-controls="panel-providers" aria-selected="false" data-tab="providers">
                137 Providers Explorer
                <span class="tab-pill" id="tab-pill-providers">0</span>
            </button>
            <button type="button" class="tab-btn" role="tab" id="tab-playground" aria-controls="panel-playground" aria-selected="false" data-tab="playground">
                API Playground
            </button>
        </nav>

        <!-- TAB 1: OVERVIEW -->
        <section id="panel-overview" class="tab-panel active" role="tabpanel" aria-labelledby="tab-overview">
            <div class="kpi-grid">
                <div class="kpi-card">
                    <div class="kpi-label">Total Requests</div>
                    <div class="kpi-value accent" id="kpi-total-requests">{{.TotalRequests}}</div>
                    <div class="kpi-meta">Cumulative proxied traffic</div>
                </div>
                <div class="kpi-card">
                    <div class="kpi-label">Active Requests</div>
                    <div class="kpi-value" id="kpi-active-requests">{{.ActiveRequests}}</div>
                    <div class="kpi-meta">In-flight right now</div>
                </div>
                <div class="kpi-card">
                    <div class="kpi-label">Total Tokens</div>
                    <div class="kpi-value" id="kpi-total-tokens">{{.TotalTokens}}</div>
                    <div class="kpi-meta">Prompt + completion tokens</div>
                </div>
                <div class="kpi-card">
                    <div class="kpi-label">Total Cost</div>
                    <div class="kpi-value accent" id="kpi-total-cost">${{printf "%.4f" .TotalCost}}</div>
                    <div class="kpi-meta">Tracked USD spend</div>
                </div>
                <div class="kpi-card">
                    <div class="kpi-label">Active Keys</div>
                    <div class="kpi-value" id="kpi-active-keys">{{.ActiveKeys}}</div>
                    <div class="kpi-meta">Enabled virtual keys</div>
                </div>
                <div class="kpi-card">
                    <div class="kpi-label">Endpoints</div>
                    <div class="kpi-value" id="kpi-endpoint-count">{{.EndpointCount}}</div>
                    <div class="kpi-meta">Configured model endpoints</div>
                </div>
                <div class="kpi-card">
                    <div class="kpi-label">Uptime</div>
                    <div class="kpi-value" id="kpi-uptime">{{.SystemStatus.Uptime}}</div>
                    <div class="kpi-meta">Server runtime</div>
                </div>
                <div class="kpi-card">
                    <div class="kpi-label">Memory</div>
                    <div class="kpi-value" id="kpi-memory">{{.SystemStatus.Memory}}</div>
                    <div class="kpi-meta">Go heap allocation</div>
                </div>
                <div class="kpi-card">
                    <div class="kpi-label">Goroutines</div>
                    <div class="kpi-value" id="kpi-goroutines">{{.SystemStatus.Goroutines}}</div>
                    <div class="kpi-meta">Active runtime routines</div>
                </div>
            </div>

            <div class="panel">
                <div class="panel-header">
                    <div>
                        <h2 class="panel-title">Runtime Control</h2>
                        <div class="panel-subtitle">Hot-reload provider configuration without dropping active proxy traffic.</div>
                    </div>
                    <div class="panel-actions">
                        <span id="reload-status" class="status-text"></span>
                        <button type="button" class="btn btn-primary" id="btn-reload-config">Reload Config</button>
                    </div>
                </div>
                <div style="display:flex;flex-wrap:wrap;gap:14px;align-items:center;justify-content:space-between;">
                    <span class="status-text">Endpoint: <span class="mono">POST /admin/api/reload</span></span>
                    <label class="check-label">
                        <input type="checkbox" id="auto-refresh-toggle">
                        Auto-refresh every 10s
                    </label>
                </div>
            </div>

            <div class="panel">
                <div class="panel-header">
                    <div>
                        <h2 class="panel-title">Account Pool Health</h2>
                        <div class="panel-subtitle">Live healthy vs cooling API key counts per provider region (<span class="mono">/admin/api/accounts</span>).</div>
                    </div>
                    <div class="panel-actions">
                        <span class="badge badge-neutral" id="acct-summary-pools">0 pools</span>
                        <span class="badge badge-green" id="acct-summary-healthy">0 healthy</span>
                        <span class="badge badge-amber" id="acct-summary-cooling">0 cooling</span>
                    </div>
                </div>
                <div class="table-wrap">
                    <table>
                        <thead>
                            <tr>
                                <th>Provider</th>
                                <th>Region</th>
                                <th>Healthy Keys</th>
                                <th>Cooling</th>
                                <th>Total Keys</th>
                                <th>Health</th>
                            </tr>
                        </thead>
                        <tbody id="accounts-tbody">
                            <tr><td colspan="6" class="empty-state">Loading account pool health...</td></tr>
                        </tbody>
                    </table>
                </div>
            </div>
        </section>

        <!-- TAB 2: VIRTUAL KEYS & QUICK CONNECT -->
        <section id="panel-keys" class="tab-panel" role="tabpanel" aria-labelledby="tab-keys">
            <div class="panel">
                <div class="panel-header">
                    <div>
                        <h2 class="panel-title">Create Virtual Key</h2>
                        <div class="panel-subtitle">Issue scoped keys with optional model allow-lists, USD budget caps, and request limits.</div>
                    </div>
                </div>
                <form id="create-key-form">
                    <div class="form-grid">
                        <div class="field">
                            <label for="key-name">Key Name</label>
                            <input id="key-name" type="text" placeholder="e.g. claude-code-dev" autocomplete="off">
                        </div>
                        <div class="field">
                            <label for="key-models">Allowed Models (optional, comma-separated)</label>
                            <input id="key-models" type="text" placeholder="Leave empty for all models" autocomplete="off">
                        </div>
                        <div class="field">
                            <label for="key-budget">Max Budget USD (optional)</label>
                            <input id="key-budget" type="number" min="0" step="0.01" placeholder="Unlimited">
                        </div>
                        <div class="field">
                            <label for="key-max-requests">Max Requests (optional)</label>
                            <input id="key-max-requests" type="number" min="0" step="1" placeholder="Unlimited">
                        </div>
                    </div>
                    <div style="display:flex;flex-wrap:wrap;align-items:center;justify-content:space-between;gap:10px;">
                        <span id="create-key-status" class="status-text"></span>
                        <button type="submit" class="btn btn-primary" id="btn-create-key">Create Virtual Key</button>
                    </div>
                </form>

                <div id="created-key-banner" class="secret-reveal" role="region" aria-label="Newly created virtual key">
                    <div class="secret-reveal-head">
                        <span class="secret-reveal-title">Virtual Key Created — Copy Once Now (Not Shown Again)</span>
                        <button type="button" class="btn btn-sm btn-ghost" id="btn-dismiss-created">Dismiss &amp; Clear</button>
                    </div>
                    <div id="created-key-value" class="secret-box"></div>
                    <div class="panel-actions">
                        <button type="button" class="btn btn-sm btn-primary" id="btn-copy-created">Copy Key</button>
                        <button type="button" class="btn btn-sm" id="btn-use-in-playground">Use in API Playground</button>
                    </div>
                </div>
            </div>

            <div class="panel">
                <div class="panel-header">
                    <div>
                        <h2 class="panel-title">Issued Virtual Keys</h2>
                        <div class="panel-subtitle">Keys are masked server-side; revoking takes effect immediately.</div>
                    </div>
                    <div class="panel-actions">
                        <button type="button" class="btn btn-sm" id="btn-refresh-keys">Refresh Keys</button>
                    </div>
                </div>
                <div class="table-wrap">
                    <table>
                        <thead>
                            <tr>
                                <th>Name / ID</th>
                                <th>Masked Key</th>
                                <th>Models</th>
                                <th>Spend / Budget</th>
                                <th>Requests</th>
                                <th>Created</th>
                                <th>Actions</th>
                            </tr>
                        </thead>
                        <tbody id="keys-tbody">
                            <tr><td colspan="7" class="empty-state">Loading virtual keys...</td></tr>
                        </tbody>
                    </table>
                </div>
            </div>

            <div class="panel">
                <div class="panel-header">
                    <div>
                        <h2 class="panel-title">Quick Connect Client Snippets</h2>
                        <div class="panel-subtitle">1-click copy-paste configs targeting <span class="mono" id="origin-display"></span></div>
                    </div>
                    <div class="panel-actions">
                        <label class="check-label" id="snippet-key-toggle-wrap" style="display:none;">
                            <input type="checkbox" id="snippet-use-created" checked>
                            Fill snippets with newly created key (memory only)
                        </label>
                    </div>
                </div>
                <div class="snippet-grid" id="snippets-container"></div>
            </div>
        </section>

        <!-- TAB 3: 137 PROVIDERS EXPLORER -->
        <section id="panel-providers" class="tab-panel" role="tabpanel" aria-labelledby="tab-providers">
            <div class="panel">
                <div class="panel-header">
                    <div>
                        <h2 class="panel-title">137 Providers Explorer</h2>
                        <div class="panel-subtitle">Search and filter supported upstream providers, Zero Data Retention (ZDR) status, and multi-account pools.</div>
                    </div>
                    <div class="panel-actions">
                        <span class="badge badge-neutral" id="prov-stat-total">0 total</span>
                        <span class="badge badge-green" id="prov-stat-configured">0 configured</span>
                        <span class="badge badge-purple" id="prov-stat-zdr">0 ZDR</span>
                        <span class="badge badge-blue" id="prov-stat-accounts">0 accounts</span>
                    </div>
                </div>

                <div class="filter-bar">
                    <input id="provider-search" type="search" placeholder="Search provider name, type, or category..." autocomplete="off">
                    <div class="segmented" role="group" aria-label="Filter by status">
                        <button type="button" class="active" data-status-filter="all">All</button>
                        <button type="button" data-status-filter="configured">Configured</button>
                        <button type="button" data-status-filter="available">Available</button>
                    </div>
                    <select id="provider-category" aria-label="Filter by category">
                        <option value="">All Categories</option>
                    </select>
                    <select id="provider-sort" aria-label="Sort providers">
                        <option value="configured-first">Configured First</option>
                        <option value="name-asc">Name A–Z</option>
                    </select>
                    <label class="check-label">
                        <input type="checkbox" id="provider-zdr-only">
                        ZDR Only
                    </label>
                </div>

                <div class="table-wrap">
                    <table>
                        <thead>
                            <tr>
                                <th>Provider</th>
                                <th>Type</th>
                                <th>Category</th>
                                <th>Status</th>
                                <th>ZDR</th>
                                <th>Accounts</th>
                            </tr>
                        </thead>
                        <tbody id="providers-tbody">
                            <tr><td colspan="6" class="empty-state">Loading providers catalog...</td></tr>
                        </tbody>
                    </table>
                </div>
            </div>
        </section>

        <!-- TAB 4: API PLAYGROUND -->
        <section id="panel-playground" class="tab-panel" role="tabpanel" aria-labelledby="tab-playground">
            <div class="grid-2">
                <div class="panel">
                    <div class="panel-header">
                        <div>
                            <h2 class="panel-title">API Playground</h2>
                            <div class="panel-subtitle">Send a live prompt and inspect Ogem routing &amp; attribution headers.</div>
                        </div>
                    </div>

                    <div class="form-grid" style="grid-template-columns: 1fr;">
                        <div class="field">
                            <label for="pg-protocol">Endpoint Protocol</label>
                            <select id="pg-protocol">
                                <option value="openai">OpenAI Chat Completions — POST /v1/chat/completions</option>
                                <option value="anthropic">Anthropic Messages — POST /v1/messages</option>
                                <option value="gemini">Gemini GenerateContent — POST /v1beta/models/{model}:generateContent</option>
                            </select>
                            <div class="status-text mono" id="pg-target-url" style="margin-top:4px;"></div>
                        </div>

                        <div class="field">
                            <label for="pg-api-key">API / Virtual Key (sessionStorage only — never localStorage or cookies)</label>
                            <div style="display:flex;gap:8px;">
                                <input id="pg-api-key" type="password" placeholder="Paste virtual key or master key" autocomplete="off" spellcheck="false" style="flex:1;">
                                <button type="button" class="btn btn-sm" id="btn-pg-clear-key">Clear Key</button>
                            </div>
                        </div>

                        <div class="form-grid" style="margin-bottom:0;">
                            <div class="field">
                                <label for="pg-model">Model</label>
                                <input id="pg-model" type="text" value="gpt-4o-mini" autocomplete="off" spellcheck="false">
                                <div class="chip-row">
                                    <button type="button" class="chip" data-pg-model="gpt-4o-mini" data-pg-proto="openai">gpt-4o-mini</button>
                                    <button type="button" class="chip" data-pg-model="claude-sonnet-4-5" data-pg-proto="anthropic">claude-sonnet-4-5</button>
                                    <button type="button" class="chip" data-pg-model="gemini-2.5-flash" data-pg-proto="gemini">gemini-2.5-flash</button>
                                </div>
                            </div>
                            <div class="field">
                                <label for="pg-max-tokens">Max Tokens</label>
                                <input id="pg-max-tokens" type="number" min="1" max="8192" step="1" value="256">
                            </div>
                        </div>

                        <div class="field">
                            <label for="pg-prompt">Prompt</label>
                            <textarea id="pg-prompt">Reply in one short sentence confirming Ogem proxy connectivity.</textarea>
                        </div>
                    </div>

                    <div class="panel-actions" style="justify-content:space-between;">
                        <span id="pg-run-status" class="status-text"></span>
                        <div class="panel-actions">
                            <button type="button" class="btn" id="btn-pg-cancel" disabled>Cancel</button>
                            <button type="button" class="btn btn-primary" id="btn-pg-send">Send Request</button>
                        </div>
                    </div>
                </div>

                <div class="panel">
                    <div class="panel-header">
                        <div>
                            <h2 class="panel-title">Response &amp; Attribution Headers</h2>
                            <div class="panel-subtitle">Real-time routing metadata returned by Ogem.</div>
                        </div>
                        <div class="panel-actions">
                            <span class="badge badge-neutral" id="pg-http-status">Idle</span>
                            <span class="status-text mono" id="pg-client-ms"></span>
                        </div>
                    </div>

                    <div class="attr-grid" id="pg-attr-grid">
                        <div class="attr-card"><div class="attr-key">X-Ogem-Provider</div><div class="attr-val" data-attr="X-Ogem-Provider">—</div></div>
                        <div class="attr-card"><div class="attr-key">X-Ogem-Model</div><div class="attr-val" data-attr="X-Ogem-Model">—</div></div>
                        <div class="attr-card"><div class="attr-key">X-Ogem-Latency-Ms</div><div class="attr-val" data-attr="X-Ogem-Latency-Ms">—</div></div>
                        <div class="attr-card"><div class="attr-key">X-Ogem-Cost-USD</div><div class="attr-val" data-attr="X-Ogem-Cost-USD">—</div></div>
                        <div class="attr-card"><div class="attr-key">X-Ogem-Cache</div><div class="attr-val" data-attr="X-Ogem-Cache">—</div></div>
                        <div class="attr-card"><div class="attr-key">X-Ogem-Hedged</div><div class="attr-val" data-attr="X-Ogem-Hedged">—</div></div>
                    </div>

                    <div style="margin-bottom:6px;font-size:0.75rem;font-weight:600;color:var(--text-muted);text-transform:uppercase;letter-spacing:0.04em;">Assistant Output</div>
                    <div id="pg-reply-text" class="reply-box" style="color:var(--text-dim);">No response yet.</div>

                    <div style="margin-bottom:6px;font-size:0.75rem;font-weight:600;color:var(--text-muted);text-transform:uppercase;letter-spacing:0.04em;">Raw Response Body</div>
                    <pre id="pg-raw-json" class="code-output">{}</pre>
                </div>
            </div>
        </section>
    </div>

    <script>
    (function () {
        'use strict';

        // In-memory state only (Master key is NEVER persisted anywhere).
        var masterKey = '';
        var newlyCreatedKey = '';
        var providersCache = [];
        var providerStatusFilter = 'all';
        var autoRefreshTimer = null;
        var playgroundAbort = null;
        var pendingRevokeId = '';
        var PLAYGROUND_SESSION_KEY = 'ogem_playground_key';
        var ATTRIBUTION_HEADERS = [
            'X-Ogem-Provider',
            'X-Ogem-Model',
            'X-Ogem-Latency-Ms',
            'X-Ogem-Cost-USD',
            'X-Ogem-Cache',
            'X-Ogem-Hedged'
        ];

        function $(id) {
            return document.getElementById(id);
        }

        function el(tag, attrs, children) {
            var node = document.createElement(tag);
            if (attrs) {
                Object.keys(attrs).forEach(function (k) {
                    if (k === 'className') {
                        node.className = attrs[k];
                    } else if (k === 'text') {
                        node.textContent = attrs[k];
                    } else if (k.indexOf('on') === 0 && typeof attrs[k] === 'function') {
                        node.addEventListener(k.slice(2).toLowerCase(), attrs[k]);
                    } else {
                        node.setAttribute(k, attrs[k]);
                    }
                });
            }
            if (children) {
                children.forEach(function (c) {
                    if (c === null || c === undefined) {
                        return;
                    }
                    if (typeof c === 'string') {
                        node.appendChild(document.createTextNode(c));
                    } else {
                        node.appendChild(c);
                    }
                });
            }
            return node;
        }

        function clearNode(node) {
            while (node.firstChild) {
                node.removeChild(node.firstChild);
            }
        }

        function safeOrigin() {
            if (window.location && window.location.origin && window.location.origin !== 'null') {
                return window.location.origin;
            }
            return 'http://localhost:8080';
        }

        function adminHeaders(extra) {
            var headers = Object.assign({}, extra || {});
            if (masterKey) {
                headers['Authorization'] = 'Bearer ' + masterKey;
            }
            return headers;
        }

        function showNotice(message, level) {
            var box = $('global-notice');
            box.className = 'notice visible ' + (level || '');
            $('global-notice-text').textContent = message;
        }

        function hideNotice() {
            var box = $('global-notice');
            box.className = 'notice';
            $('global-notice-text').textContent = '';
        }

        function copyText(text, btn) {
            var orig = btn ? btn.textContent : '';
            function flash(label) {
                if (!btn) {
                    return;
                }
                btn.textContent = label;
                setTimeout(function () {
                    btn.textContent = orig;
                }, 1400);
            }
            if (navigator.clipboard && navigator.clipboard.writeText) {
                navigator.clipboard.writeText(text).then(function () {
                    flash('Copied!');
                }, function () {
                    fallbackCopy(text, flash);
                });
            } else {
                fallbackCopy(text, flash);
            }
        }

        function fallbackCopy(text, done) {
            var ta = document.createElement('textarea');
            ta.value = text;
            ta.setAttribute('readonly', '');
            ta.style.position = 'fixed';
            ta.style.opacity = '0';
            document.body.appendChild(ta);
            ta.select();
            try {
                document.execCommand('copy');
                done('Copied!');
            } catch (e) {
                done('Copy failed');
            }
            document.body.removeChild(ta);
        }

        function formatInt(n) {
            var v = Number(n || 0);
            return isFinite(v) ? v.toLocaleString() : '0';
        }

        function formatUSD(v) {
            var n = Number(v || 0);
            if (!isFinite(n)) {
                return '$0.0000';
            }
            return '$' + n.toFixed(4);
        }

        function formatTime(iso) {
            if (!iso) {
                return '—';
            }
            var d = new Date(iso);
            if (isNaN(d.getTime())) {
                return '—';
            }
            return d.toLocaleString();
        }

        function handleAdminAuthStatus(resp) {
            if (resp.status === 401 || resp.status === 403) {
                showNotice('Admin API authorization required (HTTP ' + resp.status + '). Enter your Master Key in the top bar (in-memory only) and click Connect.', 'warn');
                return false;
            }
            return true;
        }

        // Theme management (DOM attribute only, respects system preference initially)
        function initTheme() {
            var prefersLight = window.matchMedia && window.matchMedia('(prefers-color-scheme: light)').matches;
            applyTheme(prefersLight ? 'light' : 'dark');
            $('btn-theme-toggle').addEventListener('click', function () {
                var current = document.documentElement.getAttribute('data-theme');
                applyTheme(current === 'light' ? 'dark' : 'light');
            });
        }

        function applyTheme(theme) {
            document.documentElement.setAttribute('data-theme', theme);
            $('btn-theme-toggle').textContent = theme === 'light' ? 'Dark Mode' : 'Light Mode';
        }

        // Tab switching
        function activateTab(tabName) {
            var tabs = document.querySelectorAll('.tab-btn');
            var panels = document.querySelectorAll('.tab-panel');
            tabs.forEach(function (t) {
                var active = t.getAttribute('data-tab') === tabName;
                t.setAttribute('aria-selected', active ? 'true' : 'false');
            });
            panels.forEach(function (p) {
                p.classList.toggle('active', p.id === 'panel-' + tabName);
            });
        }

        document.querySelectorAll('.tab-btn').forEach(function (btn) {
            btn.addEventListener('click', function () {
                activateTab(btn.getAttribute('data-tab'));
            });
        });

        // Overview: stats + accounts + reload
        function loadStats() {
            return fetch('/admin/api/stats', { headers: adminHeaders() })
                .then(function (resp) {
                    if (!handleAdminAuthStatus(resp)) {
                        return null;
                    }
                    if (!resp.ok) {
                        throw new Error('HTTP ' + resp.status);
                    }
                    return resp.json();
                })
                .then(function (data) {
                    if (!data) {
                        return;
                    }
                    $('kpi-total-requests').textContent = formatInt(data.total_requests);
                    $('kpi-active-requests').textContent = formatInt(data.active_requests);
                    $('kpi-total-tokens').textContent = formatInt(data.total_tokens);
                    $('kpi-total-cost').textContent = formatUSD(data.total_cost);
                    $('kpi-active-keys').textContent = formatInt(data.active_keys);
                    $('kpi-endpoint-count').textContent = formatInt(data.endpoint_count);
                    $('tab-pill-keys').textContent = formatInt(data.active_keys);
                    if (data.system_status) {
                        $('kpi-uptime').textContent = data.system_status.uptime || '0s';
                        $('kpi-memory').textContent = data.system_status.memory || '0 MB';
                        $('kpi-goroutines').textContent = formatInt(data.system_status.goroutines);
                        if (data.system_status.version) {
                            $('sys-version').textContent = data.system_status.version;
                        }
                    }
                })
                .catch(function (err) {
                    showNotice('Failed to load live stats: ' + err.message, 'error');
                });
        }

        function loadAccounts() {
            return fetch('/admin/api/accounts', { headers: adminHeaders() })
                .then(function (resp) {
                    if (!handleAdminAuthStatus(resp)) {
                        return null;
                    }
                    if (!resp.ok) {
                        throw new Error('HTTP ' + resp.status);
                    }
                    return resp.json();
                })
                .then(function (data) {
                    if (!data) {
                        return;
                    }
                    renderAccounts(Array.isArray(data.accounts) ? data.accounts : []);
                })
                .catch(function (err) {
                    renderAccountsError(err.message);
                });
        }

        function renderAccountsError(msg) {
            var tbody = $('accounts-tbody');
            clearNode(tbody);
            tbody.appendChild(el('tr', null, [
                el('td', { colspan: '6', className: 'empty-state', text: 'Failed to load account pool health: ' + msg })
            ]));
        }

        function renderAccounts(accounts) {
            var tbody = $('accounts-tbody');
            clearNode(tbody);

            var totalHealthy = 0;
            var totalCooling = 0;
            accounts.forEach(function (a) {
                var total = Math.max(0, Number(a.total_keys || 0));
                var healthy = Math.max(0, Math.min(total, Number(a.healthy_keys || 0)));
                totalHealthy += healthy;
                totalCooling += Math.max(0, total - healthy);
            });

            $('acct-summary-pools').textContent = accounts.length + (accounts.length === 1 ? ' pool' : ' pools');
            $('acct-summary-healthy').textContent = totalHealthy + ' healthy';
            $('acct-summary-cooling').textContent = totalCooling + ' cooling';

            if (accounts.length === 0) {
                tbody.appendChild(el('tr', null, [
                    el('td', { colspan: '6', className: 'empty-state', text: 'No account pools reported yet.' })
                ]));
                return;
            }

            accounts.forEach(function (a) {
                var total = Math.max(0, Number(a.total_keys || 0));
                var healthy = Math.max(0, Math.min(total, Number(a.healthy_keys || 0)));
                var cooling = Math.max(0, total - healthy);
                var pct = total > 0 ? Math.round((healthy / total) * 100) : 0;

                var fillClass = 'health-bar-fill';
                var badgeClass = 'badge badge-green';
                var statusLabel = 'Healthy';
                if (total === 0 || healthy === 0) {
                    fillClass += ' down';
                    badgeClass = 'badge badge-red';
                    statusLabel = total === 0 ? 'Empty' : 'Cooling';
                } else if (cooling > 0) {
                    fillClass += ' degraded';
                    badgeClass = 'badge badge-amber';
                    statusLabel = 'Degraded';
                }

                var fill = el('div', { className: fillClass });
                fill.style.width = pct + '%';

                tbody.appendChild(el('tr', null, [
                    el('td', { className: 'mono', text: a.provider || '—' }),
                    el('td', { className: 'mono', text: a.region || 'default' }),
                    el('td', { text: String(healthy) }),
                    el('td', { text: String(cooling) }),
                    el('td', { text: String(total) }),
                    el('td', null, [
                        el('div', { className: 'health-bar-wrap' }, [
                            el('div', { className: 'health-bar' }, [fill]),
                            el('span', { className: badgeClass, text: statusLabel + ' ' + pct + '%' })
                        ])
                    ])
                ]));
            });
        }

        function reloadConfig() {
            var btn = $('btn-reload-config');
            var status = $('reload-status');
            btn.disabled = true;
            status.textContent = 'Reloading...';
            fetch('/admin/api/reload', {
                method: 'POST',
                headers: adminHeaders()
            })
                .then(function (resp) {
                    if (!handleAdminAuthStatus(resp)) {
                        status.textContent = 'Authorization required';
                        return null;
                    }
                    return resp.json().then(function (body) {
                        return { ok: resp.ok, status: resp.status, body: body };
                    });
                })
                .then(function (res) {
                    if (!res) {
                        return;
                    }
                    if (!res.ok) {
                        var errMsg = (res.body && res.body.error && res.body.error.message) || ('HTTP ' + res.status);
                        status.textContent = 'Reload failed: ' + errMsg;
                        showNotice('Config reload failed: ' + errMsg, 'error');
                        return;
                    }
                    var ts = (res.body && res.body.timestamp) || new Date().toISOString();
                    status.textContent = 'Reloaded at ' + ts;
                    showNotice('Configuration reloaded successfully at ' + ts, 'success');
                    refreshAll();
                })
                .catch(function (err) {
                    status.textContent = 'Reload error: ' + err.message;
                })
                .finally(function () {
                    btn.disabled = false;
                });
        }

        // Virtual Keys + Quick Connect
        function loadKeys() {
            return fetch('/admin/api/keys', { headers: adminHeaders() })
                .then(function (resp) {
                    if (!handleAdminAuthStatus(resp)) {
                        return null;
                    }
                    if (!resp.ok) {
                        return resp.json().catch(function () { return {}; }).then(function (b) {
                            throw new Error((b.error && b.error.message) || ('HTTP ' + resp.status));
                        });
                    }
                    return resp.json();
                })
                .then(function (keys) {
                    if (!keys) {
                        return;
                    }
                    renderKeys(Array.isArray(keys) ? keys : []);
                })
                .catch(function (err) {
                    var tbody = $('keys-tbody');
                    clearNode(tbody);
                    tbody.appendChild(el('tr', null, [
                        el('td', { colspan: '7', className: 'empty-state', text: 'Unable to load keys: ' + err.message })
                    ]));
                });
        }

        function renderKeys(keys) {
            var tbody = $('keys-tbody');
            clearNode(tbody);
            $('tab-pill-keys').textContent = formatInt(keys.length);

            if (keys.length === 0) {
                tbody.appendChild(el('tr', null, [
                    el('td', { colspan: '7', className: 'empty-state', text: 'No virtual keys issued yet. Create one above to get started.' })
                ]));
                return;
            }

            keys.forEach(function (k) {
                var modelsNode;
                if (Array.isArray(k.models) && k.models.length > 0) {
                    modelsNode = el('span', { className: 'mono', text: k.models.join(', ') });
                } else {
                    modelsNode = el('span', { className: 'badge badge-neutral', text: 'All models' });
                }

                var budgetText = formatUSD(k.used) + ' / ' + (k.budget !== null && k.budget !== undefined ? formatUSD(k.budget) : 'Unlimited');
                var reqText = formatInt(k.requests || 0) + ' / ' + (k.max_requests !== null && k.max_requests !== undefined ? formatInt(k.max_requests) : 'Unlimited');

                var isConfirming = pendingRevokeId === k.id;
                var revokeBtn = el('button', {
                    type: 'button',
                    className: 'btn btn-sm btn-danger',
                    text: isConfirming ? 'Confirm Revoke' : 'Revoke',
                    onClick: function () {
                        if (pendingRevokeId !== k.id) {
                            pendingRevokeId = k.id;
                            renderKeys(keys);
                            return;
                        }
                        pendingRevokeId = '';
                        revokeKey(k.id);
                    }
                });

                var actionChildren = [revokeBtn];
                if (isConfirming) {
                    actionChildren.push(el('button', {
                        type: 'button',
                        className: 'btn btn-sm btn-ghost',
                        text: 'Cancel',
                        onClick: function () {
                            pendingRevokeId = '';
                            renderKeys(keys);
                        }
                    }));
                }

                var nameCell = el('td', null, [
                    el('div', { style: 'font-weight:600;', text: k.name || 'API Key' }),
                    el('div', { className: 'mono', style: 'color:var(--text-dim);font-size:0.74rem;', text: k.id })
                ]);

                var timeCell = el('td', null, [
                    el('div', { text: formatTime(k.created_at) }),
                    el('div', { className: 'status-text', style: 'font-size:0.74rem;', text: 'Last used: ' + formatTime(k.last_used) })
                ]);

                tbody.appendChild(el('tr', null, [
                    nameCell,
                    el('td', { className: 'mono', text: k.virtual_key || '—' }),
                    el('td', null, [modelsNode]),
                    el('td', { className: 'mono', text: budgetText }),
                    el('td', { className: 'mono', text: reqText }),
                    timeCell,
                    el('td', null, [el('div', { className: 'panel-actions' }, actionChildren)])
                ]));
            });
        }

        function revokeKey(keyID) {
            fetch('/admin/api/keys/delete?key=' + encodeURIComponent(keyID), {
                method: 'DELETE',
                headers: adminHeaders()
            })
                .then(function (resp) {
                    if (!handleAdminAuthStatus(resp)) {
                        return;
                    }
                    if (!resp.ok) {
                        throw new Error('HTTP ' + resp.status);
                    }
                    showNotice('Virtual key ' + keyID + ' revoked.', 'success');
                    loadKeys();
                    loadStats();
                })
                .catch(function (err) {
                    showNotice('Failed to revoke key: ' + err.message, 'error');
                });
        }

        function handleCreateKeySubmit(ev) {
            ev.preventDefault();
            var btn = $('btn-create-key');
            var status = $('create-key-status');
            var payload = {};

            var nameVal = $('key-name').value.trim();
            if (nameVal) {
                payload.name = nameVal;
            }
            var modelsRaw = $('key-models').value.trim();
            if (modelsRaw) {
                var models = modelsRaw.split(',').map(function (s) { return s.trim(); }).filter(Boolean);
                if (models.length > 0) {
                    payload.models = models;
                }
            }
            var budgetRaw = $('key-budget').value.trim();
            if (budgetRaw !== '') {
                var budgetNum = Number(budgetRaw);
                if (!isFinite(budgetNum) || budgetNum < 0) {
                    status.textContent = 'Budget must be a non-negative number.';
                    return;
                }
                payload.budget = budgetNum;
            }
            var maxReqRaw = $('key-max-requests').value.trim();
            if (maxReqRaw !== '') {
                var maxReqNum = parseInt(maxReqRaw, 10);
                if (!isFinite(maxReqNum) || maxReqNum < 0) {
                    status.textContent = 'Max requests must be a non-negative integer.';
                    return;
                }
                payload.max_requests = maxReqNum;
            }

            btn.disabled = true;
            status.textContent = 'Creating key...';

            fetch('/admin/api/keys/create', {
                method: 'POST',
                headers: adminHeaders({ 'Content-Type': 'application/json' }),
                body: JSON.stringify(payload)
            })
                .then(function (resp) {
                    if (!handleAdminAuthStatus(resp)) {
                        status.textContent = 'Authorization required';
                        return null;
                    }
                    if (!resp.ok) {
                        return resp.text().then(function (txt) {
                            throw new Error(txt || ('HTTP ' + resp.status));
                        });
                    }
                    return resp.json();
                })
                .then(function (created) {
                    if (!created) {
                        return;
                    }
                    newlyCreatedKey = created.virtual_key || '';
                    $('created-key-value').textContent = newlyCreatedKey;
                    $('created-key-banner').classList.add('visible');
                    $('snippet-key-toggle-wrap').style.display = newlyCreatedKey ? 'inline-flex' : 'none';
                    $('snippet-use-created').checked = true;
                    $('create-key-form').reset();
                    status.textContent = 'Created key ID ' + (created.id || '');
                    renderSnippets();
                    loadKeys();
                    loadStats();
                })
                .catch(function (err) {
                    status.textContent = 'Create failed: ' + err.message;
                })
                .finally(function () {
                    btn.disabled = false;
                });
        }

        function renderSnippets() {
            var origin = safeOrigin();
            $('origin-display').textContent = origin;

            var useCreated = newlyCreatedKey && $('snippet-use-created').checked;
            var keyToken = useCreated ? newlyCreatedKey : '<YOUR_OGEM_VIRTUAL_KEY>';

            var mcpConfig = JSON.stringify({
                mcpServers: {
                    ogem: {
                        url: origin + '/v1/mcp',
                        headers: {
                            Authorization: 'Bearer ' + keyToken
                        }
                    }
                }
            }, null, 2);

            var items = [
                {
                    name: 'Claude Code',
                    badge: 'Anthropic Messages',
                    code: 'export ANTHROPIC_BASE_URL="' + origin + '"\nexport ANTHROPIC_API_KEY="' + keyToken + '"\nclaude'
                },
                {
                    name: 'Codex / OpenAI / Cursor',
                    badge: 'OpenAI Compatible',
                    code: 'export OPENAI_BASE_URL="' + origin + '/v1"\nexport OPENAI_API_KEY="' + keyToken + '"'
                },
                {
                    name: 'Gemini CLI',
                    badge: 'Gemini Native',
                    code: 'export GOOGLE_GEMINI_BASE_URL="' + origin + '"\nexport GEMINI_API_KEY="' + keyToken + '"\ngemini'
                },
                {
                    name: 'OpenRouter Drop-In',
                    badge: 'OpenRouter API',
                    code: 'export OPENROUTER_BASE_URL="' + origin + '/api/v1"\nexport OPENROUTER_API_KEY="' + keyToken + '"'
                },
                {
                    name: 'MCP Client',
                    badge: 'Model Context Protocol',
                    code: mcpConfig
                }
            ];

            var container = $('snippets-container');
            clearNode(container);
            items.forEach(function (item) {
                var copyBtn = el('button', {
                    type: 'button',
                    className: 'btn btn-sm',
                    text: 'Copy',
                    onClick: function () {
                        copyText(item.code, copyBtn);
                    }
                });
                container.appendChild(el('div', { className: 'snippet-card' }, [
                    el('div', { className: 'snippet-head' }, [
                        el('div', null, [
                            el('span', { className: 'snippet-name', text: item.name }),
                            ' ',
                            el('span', { className: 'badge badge-neutral', text: item.badge })
                        ]),
                        copyBtn
                    ]),
                    el('pre', { className: 'snippet-code', text: item.code })
                ]));
            });
        }

        // Providers Explorer
        function loadProviders() {
            return fetch('/admin/api/providers', { headers: adminHeaders() })
                .then(function (resp) {
                    if (!handleAdminAuthStatus(resp)) {
                        return null;
                    }
                    if (!resp.ok) {
                        throw new Error('HTTP ' + resp.status);
                    }
                    return resp.json();
                })
                .then(function (data) {
                    if (!data) {
                        return;
                    }
                    providersCache = Array.isArray(data.providers) ? data.providers : [];
                    var total = Number(data.total || providersCache.length);
                    var configured = Number(data.configured || 0);
                    var zdrCount = 0;
                    var totalAccounts = 0;
                    var categoriesMap = {};

                    providersCache.forEach(function (p) {
                        if (p.zdr) {
                            zdrCount++;
                        }
                        totalAccounts += Number(p.accounts || 0);
                        if (p.category) {
                            categoriesMap[p.category] = true;
                        }
                    });

                    $('tab-pill-providers').textContent = configured + '/' + total;
                    $('prov-stat-total').textContent = total + ' total';
                    $('prov-stat-configured').textContent = configured + ' configured';
                    $('prov-stat-zdr').textContent = zdrCount + ' ZDR';
                    $('prov-stat-accounts').textContent = totalAccounts + ' accounts';

                    var catSelect = $('provider-category');
                    var selectedCat = catSelect.value;
                    clearNode(catSelect);
                    catSelect.appendChild(el('option', { value: '', text: 'All Categories' }));
                    Object.keys(categoriesMap).sort().forEach(function (c) {
                        catSelect.appendChild(el('option', { value: c, text: c }));
                    });
                    catSelect.value = categoriesMap[selectedCat] ? selectedCat : '';

                    renderProvidersTable();
                })
                .catch(function (err) {
                    var tbody = $('providers-tbody');
                    clearNode(tbody);
                    tbody.appendChild(el('tr', null, [
                        el('td', { colspan: '6', className: 'empty-state', text: 'Failed to load providers catalog: ' + err.message })
                    ]));
                });
        }

        function renderProvidersTable() {
            var tbody = $('providers-tbody');
            clearNode(tbody);

            var query = $('provider-search').value.trim().toLowerCase();
            var cat = $('provider-category').value;
            var zdrOnly = $('provider-zdr-only').checked;
            var sortMode = $('provider-sort').value;

            var filtered = providersCache.filter(function (p) {
                if (providerStatusFilter === 'configured' && !p.configured) {
                    return false;
                }
                if (providerStatusFilter === 'available' && p.configured) {
                    return false;
                }
                if (cat && p.category !== cat) {
                    return false;
                }
                if (zdrOnly && !p.zdr) {
                    return false;
                }
                if (query) {
                    var hay = ((p.name || '') + ' ' + (p.type || '') + ' ' + (p.category || '')).toLowerCase();
                    if (hay.indexOf(query) === -1) {
                        return false;
                    }
                }
                return true;
            });

            if (sortMode === 'configured-first') {
                filtered.sort(function (a, b) {
                    if (a.configured !== b.configured) {
                        return a.configured ? -1 : 1;
                    }
                    return (a.name || '').localeCompare(b.name || '');
                });
            } else {
                filtered.sort(function (a, b) {
                    return (a.name || '').localeCompare(b.name || '');
                });
            }

            if (filtered.length === 0) {
                tbody.appendChild(el('tr', null, [
                    el('td', { colspan: '6', className: 'empty-state', text: providersCache.length === 0 ? 'No providers catalog registered.' : 'No providers match the current filters.' })
                ]));
                return;
            }

            filtered.forEach(function (p) {
                var statusBadge = p.configured
                    ? el('span', { className: 'badge badge-green', text: 'Configured' })
                    : el('span', { className: 'badge badge-neutral', text: 'Available' });
                var zdrBadge = p.zdr
                    ? el('span', { className: 'badge badge-purple', text: 'ZDR' })
                    : el('span', { className: 'status-text', text: '—' });
                var acctNode = p.accounts > 0
                    ? el('span', { className: 'badge badge-blue', text: String(p.accounts) + (p.accounts === 1 ? ' account' : ' accounts') })
                    : el('span', { className: 'status-text', text: '—' });

                tbody.appendChild(el('tr', null, [
                    el('td', { style: 'font-weight:600;', text: p.name || '—' }),
                    el('td', { className: 'mono', text: p.type || '—' }),
                    el('td', null, [el('span', { className: 'badge badge-neutral', text: p.category || 'general' })]),
                    el('td', null, [statusBadge]),
                    el('td', null, [zdrBadge]),
                    el('td', null, [acctNode])
                ]));
            });
        }

        // API Playground (sessionStorage ONLY for caller key)
        function readSessionKey() {
            try {
                return window.sessionStorage ? (window.sessionStorage.getItem(PLAYGROUND_SESSION_KEY) || '') : '';
            } catch (e) {
                return '';
            }
        }

        function writeSessionKey(val) {
            try {
                if (!window.sessionStorage) {
                    return;
                }
                if (val) {
                    window.sessionStorage.setItem(PLAYGROUND_SESSION_KEY, val);
                } else {
                    window.sessionStorage.removeItem(PLAYGROUND_SESSION_KEY);
                }
            } catch (e) {
                // Ignore storage quota / privacy mode errors; input stays in memory.
            }
        }

        function buildPlaygroundTarget(protocol, model) {
            var origin = safeOrigin();
            if (protocol === 'anthropic') {
                return origin + '/v1/messages';
            }
            if (protocol === 'gemini') {
                return origin + '/v1beta/models/' + encodeURIComponent(model || 'gemini-2.5-flash') + ':generateContent';
            }
            return origin + '/v1/chat/completions';
        }

        function updatePlaygroundTargetPreview() {
            var proto = $('pg-protocol').value;
            var model = $('pg-model').value.trim();
            $('pg-target-url').textContent = 'POST ' + buildPlaygroundTarget(proto, model);
        }

        function extractAssistantText(protocol, data) {
            if (!data || typeof data !== 'object') {
                return '';
            }
            if (protocol === 'openai' && Array.isArray(data.choices) && data.choices[0] && data.choices[0].message) {
                var content = data.choices[0].message.content;
                return typeof content === 'string' ? content : JSON.stringify(content);
            }
            if (protocol === 'anthropic' && Array.isArray(data.content)) {
                return data.content
                    .filter(function (part) { return part && part.type === 'text' && typeof part.text === 'string'; })
                    .map(function (part) { return part.text; })
                    .join('\n');
            }
            if (protocol === 'gemini' && Array.isArray(data.candidates) && data.candidates[0] && data.candidates[0].content && Array.isArray(data.candidates[0].content.parts)) {
                return data.candidates[0].content.parts
                    .map(function (part) { return part && typeof part.text === 'string' ? part.text : ''; })
                    .filter(Boolean)
                    .join('\n');
            }
            if (data.error) {
                return typeof data.error === 'string' ? data.error : (data.error.message || JSON.stringify(data.error));
            }
            return '';
        }

        function sendPlaygroundRequest() {
            var proto = $('pg-protocol').value;
            var apiKey = $('pg-api-key').value.trim();
            var model = $('pg-model').value.trim();
            var prompt = $('pg-prompt').value;
            var maxTokens = parseInt($('pg-max-tokens').value, 10) || 256;

            if (!model) {
                $('pg-run-status').textContent = 'Model is required.';
                return;
            }
            if (!prompt.trim()) {
                $('pg-run-status').textContent = 'Prompt is required.';
                return;
            }

            writeSessionKey(apiKey);

            var path;
            var headers = { 'Content-Type': 'application/json' };
            var body;

            if (proto === 'anthropic') {
                path = '/v1/messages';
                headers['anthropic-version'] = '2023-06-01';
                if (apiKey) {
                    headers['x-api-key'] = apiKey;
                }
                body = {
                    model: model,
                    max_tokens: maxTokens,
                    messages: [{ role: 'user', content: prompt }]
                };
            } else if (proto === 'gemini') {
                path = '/v1beta/models/' + encodeURIComponent(model) + ':generateContent';
                if (apiKey) {
                    headers['x-goog-api-key'] = apiKey;
                }
                body = {
                    contents: [{ role: 'user', parts: [{ text: prompt }] }],
                    generationConfig: { maxOutputTokens: maxTokens }
                };
            } else {
                path = '/v1/chat/completions';
                if (apiKey) {
                    headers['Authorization'] = 'Bearer ' + apiKey;
                }
                body = {
                    model: model,
                    max_tokens: maxTokens,
                    messages: [{ role: 'user', content: prompt }]
                };
            }

            if (playgroundAbort) {
                playgroundAbort.abort();
            }
            playgroundAbort = typeof AbortController !== 'undefined' ? new AbortController() : null;

            $('btn-pg-send').disabled = true;
            $('btn-pg-cancel').disabled = !playgroundAbort;
            $('pg-run-status').textContent = 'Sending request...';
            $('pg-http-status').className = 'badge badge-amber';
            $('pg-http-status').textContent = 'Running';
            $('pg-client-ms').textContent = '';

            var started = performance.now();

            fetch(path, {
                method: 'POST',
                headers: headers,
                body: JSON.stringify(body),
                signal: playgroundAbort ? playgroundAbort.signal : undefined
            })
                .then(function (resp) {
                    var elapsedMs = Math.round(performance.now() - started);
                    $('pg-client-ms').textContent = elapsedMs + ' ms';
                    $('pg-http-status').className = resp.ok ? 'badge badge-green' : 'badge badge-red';
                    $('pg-http-status').textContent = 'HTTP ' + resp.status;

                    ATTRIBUTION_HEADERS.forEach(function (hName) {
                        var cell = document.querySelector('[data-attr="' + hName + '"]');
                        if (cell) {
                            var val = resp.headers.get(hName);
                            cell.textContent = val !== null && val !== '' ? val : '—';
                        }
                    });

                    return resp.text().then(function (raw) {
                        var parsed = null;
                        try {
                            parsed = JSON.parse(raw);
                            $('pg-raw-json').textContent = JSON.stringify(parsed, null, 2);
                        } catch (e) {
                            $('pg-raw-json').textContent = raw || '(empty response)';
                        }
                        var extracted = parsed ? extractAssistantText(proto, parsed) : raw;
                        var replyBox = $('pg-reply-text');
                        replyBox.style.color = 'var(--text)';
                        replyBox.textContent = extracted || '(No text output extracted — inspect raw response below)';
                        $('pg-run-status').textContent = resp.ok ? 'Completed' : ('Request returned HTTP ' + resp.status);
                    });
                })
                .catch(function (err) {
                    if (err && err.name === 'AbortError') {
                        $('pg-http-status').className = 'badge badge-neutral';
                        $('pg-http-status').textContent = 'Cancelled';
                        $('pg-run-status').textContent = 'Request cancelled.';
                        return;
                    }
                    $('pg-http-status').className = 'badge badge-red';
                    $('pg-http-status').textContent = 'Error';
                    $('pg-run-status').textContent = 'Network error: ' + err.message;
                    $('pg-reply-text').textContent = 'Request failed: ' + err.message;
                })
                .finally(function () {
                    playgroundAbort = null;
                    $('btn-pg-send').disabled = false;
                    $('btn-pg-cancel').disabled = true;
                });
        }

        function refreshAll() {
            hideNotice();
            loadStats();
            loadAccounts();
            loadKeys();
            loadProviders();
        }

        // Wire events
        $('btn-apply-master').addEventListener('click', function () {
            masterKey = $('master-key-input').value.trim();
            refreshAll();
        });
        $('master-key-input').addEventListener('keydown', function (ev) {
            if (ev.key === 'Enter') {
                ev.preventDefault();
                masterKey = $('master-key-input').value.trim();
                refreshAll();
            }
        });
        $('btn-clear-master').addEventListener('click', function () {
            masterKey = '';
            $('master-key-input').value = '';
            showNotice('In-memory Master Key cleared.', '');
        });
        $('btn-refresh-all').addEventListener('click', refreshAll);
        $('btn-dismiss-notice').addEventListener('click', hideNotice);
        $('btn-reload-config').addEventListener('click', reloadConfig);
        $('btn-refresh-keys').addEventListener('click', loadKeys);
        $('create-key-form').addEventListener('submit', handleCreateKeySubmit);

        $('btn-copy-created').addEventListener('click', function () {
            if (newlyCreatedKey) {
                copyText(newlyCreatedKey, $('btn-copy-created'));
            }
        });
        $('btn-use-in-playground').addEventListener('click', function () {
            if (newlyCreatedKey) {
                $('pg-api-key').value = newlyCreatedKey;
                writeSessionKey(newlyCreatedKey);
                activateTab('playground');
            }
        });
        $('btn-dismiss-created').addEventListener('click', function () {
            newlyCreatedKey = '';
            $('created-key-value').textContent = '';
            $('created-key-banner').classList.remove('visible');
            $('snippet-key-toggle-wrap').style.display = 'none';
            renderSnippets();
        });
        $('snippet-use-created').addEventListener('change', renderSnippets);

        $('provider-search').addEventListener('input', renderProvidersTable);
        $('provider-category').addEventListener('change', renderProvidersTable);
        $('provider-sort').addEventListener('change', renderProvidersTable);
        $('provider-zdr-only').addEventListener('change', renderProvidersTable);
        document.querySelectorAll('[data-status-filter]').forEach(function (btn) {
            btn.addEventListener('click', function () {
                providerStatusFilter = btn.getAttribute('data-status-filter');
                document.querySelectorAll('[data-status-filter]').forEach(function (b) {
                    b.classList.toggle('active', b === btn);
                });
                renderProvidersTable();
            });
        });

        $('auto-refresh-toggle').addEventListener('change', function () {
            if (autoRefreshTimer) {
                clearInterval(autoRefreshTimer);
                autoRefreshTimer = null;
            }
            if ($('auto-refresh-toggle').checked) {
                autoRefreshTimer = setInterval(function () {
                    loadStats();
                    loadAccounts();
                }, 10000);
            }
        });

        $('pg-protocol').addEventListener('change', updatePlaygroundTargetPreview);
        $('pg-model').addEventListener('input', updatePlaygroundTargetPreview);
        $('pg-api-key').addEventListener('input', function () {
            writeSessionKey($('pg-api-key').value.trim());
        });
        $('btn-pg-clear-key').addEventListener('click', function () {
            $('pg-api-key').value = '';
            writeSessionKey('');
            $('pg-run-status').textContent = 'Playground key cleared from memory and sessionStorage.';
        });
        $('btn-pg-send').addEventListener('click', sendPlaygroundRequest);
        $('btn-pg-cancel').addEventListener('click', function () {
            if (playgroundAbort) {
                playgroundAbort.abort();
            }
        });
        document.querySelectorAll('[data-pg-model]').forEach(function (chip) {
            chip.addEventListener('click', function () {
                $('pg-model').value = chip.getAttribute('data-pg-model');
                var proto = chip.getAttribute('data-pg-proto');
                if (proto) {
                    $('pg-protocol').value = proto;
                }
                updatePlaygroundTargetPreview();
            });
        });

        // Boot
        initTheme();
        $('pg-api-key').value = readSessionKey();
        updatePlaygroundTargetPreview();
        renderSnippets();
        refreshAll();
    })();
    </script>
</body>
</html>`
