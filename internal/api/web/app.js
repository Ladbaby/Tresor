// Tresor Web UI — Admin Dashboard

const API_BASE = '/api';

// Format display metadata — labels and badge classes used by rule/alias badges.
const FORMAT_LABELS = {
    openai: 'OpenAI',
    openai_responses: 'OpenAI Responses',
    anthropic: 'Anthropic',
    gemini: 'Gemini',
};
const FORMAT_BADGE_CLASS = {
    openai: 'format-openai',
    openai_responses: 'format-openai_responses',
    anthropic: 'format-anthropic',
    gemini: 'format-gemini',
};

// Map an api_formats token to the icon-filename stem in icons/.
// Mirrors the inline mapping used in the format-checkbox section so
// per-format URL rows reuse the same icons.
function formatIconStem(f) {
    if (f === 'openai') return 'openai-completions';
    if (f === 'openai_responses') return 'openai-responses';
    return f;
}

// ---- Theme detection & toggle (persists explicit user choice) ----
(function initTheme() {
    const STORAGE_KEY = 'tresor-theme';
    const media = window.matchMedia('(prefers-color-scheme: dark)');

    // Use the saved preference if present; otherwise follow the OS/browser setting.
    const stored = localStorage.getItem(STORAGE_KEY);
    const theme = stored === 'dark' || stored === 'light'
        ? stored
        : (media.matches ? 'dark' : 'light');
    document.documentElement.setAttribute('data-theme', theme);

    const toggle = document.getElementById('theme-toggle');
    if (toggle) {
        toggle.addEventListener('click', function () {
            const current = document.documentElement.getAttribute('data-theme');
            const next = current === 'dark' ? 'light' : 'dark';
            document.documentElement.setAttribute('data-theme', next);
            localStorage.setItem(STORAGE_KEY, next);
        });
    }

    // Only follow live OS/browser preference changes when the user hasn't
    // explicitly chosen a theme.
    media.addEventListener('change', function (e) {
        if (!localStorage.getItem(STORAGE_KEY)) {
            document.documentElement.setAttribute('data-theme', e.matches ? 'dark' : 'light');
        }
    });
})();

// ---- Tab switching ----
/**
 * Activate a tab by its data-tab ID (e.g. "rules", "settings", "about").
 * Falls back to "downstreams" if the tab is not found.
 * ponytail: also handles SSE lifecycle for the Logs tab — was monkey-patched
 * onto window.activateTab before.
 */
function activateTab(tabId) {
    tabId = tabId || 'downstreams';
    let tabBtn = document.querySelector('.tab[data-tab="' + tabId + '"]');
    if (!tabBtn) tabId = 'downstreams';
    document.querySelectorAll('.tab').forEach(t => t.classList.remove('active'));
    document.querySelectorAll('.tab-content').forEach(tc => tc.classList.remove('active'));
    tabBtn = document.querySelector('.tab[data-tab="' + tabId + '"]');
    tabBtn.classList.add('active');
    document.getElementById('tab-' + tabId).classList.add('active');

    if (tabId === 'logs') {
        if (!logActive) { logActive = true; connectLogStream(); }
    } else if (logActive) {
        logActive = false;
        disconnectLogStream();
    }

    if (tabId === 'dashboard') {
        if (!dashboardActive) {
            dashboardActive = true;
            loadDashboard();
            dashboardRefreshTimer = setInterval(
                () => loadDashboard(undefined, true), 60000);
        }
    } else {
        if (dashboardActive) {
            dashboardActive = false;
            clearInterval(dashboardRefreshTimer);
            dashboardRefreshTimer = null;
        }
    }

    // Allowance readings refresh only while the provider list is on screen: a
    // balance is stale the moment it is read, but nobody is looking at a tab
    // they are not on. The daemon does the poll-side work, so this timer is only
    // a nudge.
    if (tabId === 'downstreams') {
        if (!quotaRefreshTimer) {
            // Read on open: the list is being looked at for the first time, so a
            // cached figure is either missing or describes a key the user has
            // since replaced. The interval is only the keep-fresh nudge after that.
            loadQuotas(true);
            quotaRefreshTimer = setInterval(() => loadQuotas(), 5 * 60 * 1000);
        }
    } else if (quotaRefreshTimer) {
        clearInterval(quotaRefreshTimer);
        quotaRefreshTimer = null;
    }
}

document.querySelectorAll('.tab').forEach(tab => {
    tab.addEventListener('click', () => {
        activateTab(tab.dataset.tab);
    });
});

// ---- Auth state ----
let authEnabled = false;

/**
 * Check whether the server requires authentication, then decide
 * whether to show the login screen or the dashboard.
 * Auth is cookie-based — the browser sends cookies automatically.
 */
async function checkAuth() {
    try {
        const status = await fetch(API_BASE + '/auth/status').then(r => r.json());
        authEnabled = !!status.auth_enabled;
    } catch {
        // If the status endpoint fails, assume no auth (server might be old version)
        authEnabled = false;
    }

    if (!authEnabled) {
        // No auth required — show dashboard immediately
        showDashboardWithDefaultTab();
        return;
    }

    // Auth is enabled: verify the cookie still works by hitting a protected endpoint
    try {
        const resp = await fetch(API_BASE + '/rules', {
            credentials: 'same-origin',
        });
        if (resp.ok) {
            showDashboardWithDefaultTab();
            return;
        }
    } catch {
        // Network error — show login anyway
    }

    // Cookie invalid or missing — show login
    showLogin();
}

function showLogin() {
    document.getElementById('login-view').classList.remove('hidden');
    document.getElementById('dashboard-view').classList.add('hidden');
}

function showDashboard() {
    document.getElementById('login-view').classList.add('hidden');
    document.getElementById('dashboard-view').classList.remove('hidden');
    // Load all tabs' data
    loadRules();
    // Adapters first: the downstream editor renders a selector from this list, and
    // a downstream row can be opened as soon as the list is painted.
    loadAbout().finally(loadDownstreams);
    loadPlugins();
    loadAliasGroups();
    loadSettings();
    initLogs();
    initDashboard();
}

/**
 * Show dashboard and activate the server-configured default tab.
 * Called after auth check or login succeeds.
 */
async function showDashboardWithDefaultTab() {
    showDashboard();
    try {
        const cfg = await api('/config');
        activateTab(cfg.default_tab || 'downstreams');
    } catch {
        activateTab('downstreams');
    }
}

function logout() {
    // Close SSE connection if active
    if (logSSE) { logSSE.close(); logSSE = null; }
    // Notify the backend to invalidate the session (clears the cookie)
    fetch(API_BASE + '/auth/logout', { method: 'POST', credentials: 'same-origin' }).catch(function () { });
    showLogin();
    // Clear the password field
    const pw = document.getElementById('login-password');
    if (pw) pw.value = '';
}

// ---- Login form handler ----
document.getElementById('login-form').addEventListener('submit', async function (e) {
    e.preventDefault();
    const errorEl = document.getElementById('login-error');
    errorEl.classList.add('hidden');
    errorEl.textContent = '';

    const password = document.getElementById('login-password').value;
    try {
        const resp = await fetch(API_BASE + '/auth/login', {
            method: 'POST',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({ password: password }),
            credentials: 'same-origin',
        });
        if (!resp.ok) {
            const errData = await resp.json().catch(() => ({}));
            throw new Error(errData.error || 'Login failed');
        }
        // Server sets the auth cookie via Set-Cookie header (no token in response body)
        showDashboardWithDefaultTab();
    } catch (err) {
        errorEl.textContent = err.message || 'Invalid password';
        errorEl.classList.remove('hidden');
    }
});

// ---- Logout button ----
document.getElementById('btn-logout').addEventListener('click', logout);

// ---- API helpers ----
/**
 * Build headers for fetch() calls. Auth is handled via cookies
 * (sent automatically with credentials: 'same-origin').
 */
function buildAuthHeaders() {
    return { 'Content-Type': 'application/json' };
}

async function api(path, options = {}) {
    const url = API_BASE + path;
    const headers = { ...buildAuthHeaders(), ...options.headers };
    const resp = await fetch(url, {
        headers,
        credentials: 'same-origin',
        ...options,
    });
    if (resp.status === 401 && authEnabled) {
        logout();
        return;
    }
    if (!resp.ok) {
        const err = await resp.json().catch(() => ({ error: resp.statusText }));
        throw new Error(err.error || resp.statusText);
    }
    return resp.json();
}

// ---- Plugin cache (for visual pipeline editor) ----
let cachedPlugins = null;

// ---- Model icon helper ----
// Returns an <img> tag pointing at /api/icons/{modelID}. The daemon looks up
// the model name against its pattern table, lazily fetches the matching SVG
// from a public CDN on first miss, and serves it back. When no pattern
// matches (e.g. custom provider names not in the LobeHub icon catalog) the
// endpoint returns the generic dummy SVG, so the <img> always renders a
// recognizable glyph. The onerror=hide is kept as a safety net for the
// edge case where the daemon itself is unreachable.
function modelIconHTML(modelID) {
    if (!modelID) return '';
    return `<img class="model-icon" src="/api/icons/${encodeURIComponent(modelID)}" alt="" loading="lazy" onerror="this.style.display='none'">`;
}

// iconHTMLFor renders the icon for a downstream (or a provider profile entry).
// A declared icon is the answer, not a hint: it is a CDN slug the recipe chose, so
// it is requested verbatim and never inferred. Falling back to the name is only
// for downstreams that were not installed from a profile, where no slug exists.
//
// This is the single place the rule lives. Every provider glyph in the UI goes
// through it — the sidebar row, the detail header, the model tags, the alias
// cards and the catalog — so adding a provider never needs a code change.
// normalizeCategory keeps the UI total: a category the daemon does not recognise
// still has to be listed somewhere, and dropping the entry would hide a provider
// the user could otherwise install.
function normalizeCategory(value) {
    const v = String(value || '').trim().toLowerCase();
    if (v === 'official') return 'official';
    if (v === 'self-hosted' || v === 'selfhosted' || v === 'self_hosted' || v === 'local') return 'self-hosted';
    return 'other';
}

function iconHTMLFor(item) {
    if (item && item.icon) {
        return `<img class="model-icon" src="/api/icons/${encodeURIComponent(item.icon)}?slug=1" alt="" loading="lazy" onerror="this.style.display='none'">`;
    }
    const name = item && (item.name || item.id);
    return name ? modelIconHTML(name) : '';
}

// Cache hit rate formatted string for a single row, from the rate the server
// computed. `captureOn` controls the "N/A" fallback when payload capture is
// disabled; `rate` is the server's cache_hit_rate (null when the row has no
// cache data).
//
// The row's input token count cannot be used to derive this locally: the
// Dashboard's cache-token setting folds the cached part into input_tokens, so
// a client-side fraction would double-count the cache in the denominator.
function formatCacheCell(captureOn, rate) {
    if (!captureOn) {
        return '<span class="summary-na">N/A</span>';
    }
    if (rate == null) {
        return '0.0%';
    }
    return (rate * 100).toFixed(1) + '%';
}

async function fetchPlugins() {
    // ponytail: derived state per render call. cachedPlugins below mirrors so
    // the pipeline editor can re-find metadata without refetch.
    //
    // Provider-managed packages are excluded: they shape a provider's requests
    // and are selected by the provider itself, so offering them as rule steps
    // would let a rule apply one twice or apply it to the wrong provider.
    try {
        const all = await api('/plugins');
        const managed = await managedPluginIDs();
        cachedPlugins = managed.size ? all.filter(p => !managed.has(p.id)) : all;
    } catch {
        cachedPlugins = [];
    }
    return cachedPlugins;
}

// managedPluginIDs returns the set of plugin ids a provider recipe installed.
// Fetched from the package list, which derives the answer from installed-provider
// provenance, so it cannot drift from what the providers actually need.
async function managedPluginIDs() {
    try {
        const packages = await api('/plugin-packages');
        return new Set(packages.filter(isManagedPackage).map(p => p.id));
    } catch {
        return new Set();
    }
}

let cachedDownstreams = null;
// ponytail: keep the last-known list around as a fallback only (e.g. when the
// aliases tab re-renders immediately after a CRUD). Full reload still happens
// each tab open via loadDownstreams() / loadAliasGroups().
async function fetchDownstreams() {
    try {
        cachedDownstreams = await api('/downstreams');
    } catch {
        cachedDownstreams = cachedDownstreams || [];
    }
    return cachedDownstreams;
}

// populateRuleMatchModels fills the Pattern Model multi-select in the rule
// editor with clickable tags built from every string that could be matched:
// downstream output_model_ids, active alias input_model_ids, regex alias
// patterns, and announced names. The user can also type any free-form model
// ID in the custom input below the tag list.
async function populateRuleMatchModels(containerEl, selectedModels) {
    containerEl.innerHTML = '';
    const sel = selectedModels || [];
    const selSet = new Set(sel);

    const suggestions = new Set();
    const disabledModels = new Set();
    const downstreams = await fetchDownstreams();
    const enabledIds = new Set((downstreams || []).filter(ds => ds.is_enabled !== false).map(ds => ds.id));
    for (const ds of (downstreams || [])) {
        const target = ds.is_enabled === false ? disabledModels : suggestions;
        for (const m of (ds.output_model_ids || [])) {
            if (m) target.add(m);
        }
    }

    try {
        const groups = await api('/aliases');
        for (const g of (groups || [])) {
            const candidates = g.route_mode && g.route_mode !== 'default'
                ? (g.options || [])
                : [(g.options || []).find(option => option.id === g.active_id || option.is_active)].filter(Boolean);
            const eligible = candidates.some(option => enabledIds.has(option.downstream_id));
            const target = eligible ? suggestions : disabledModels;
            if (g.input_model_id) target.add(g.input_model_id);
            if (g.is_regex) {
                for (const n of (g.announced_names || [])) {
                    if (n) target.add(n);
                }
            }
        }
    } catch { /* ignore */ }

    // Preserve hidden selections without offering disabled-only models as choices.
    // Unknown custom model IDs remain visible and editable.
    containerEl._hiddenSelectedModels = sel.filter(s => disabledModels.has(s) && !suggestions.has(s));
    for (const s of sel) {
        if (!disabledModels.has(s)) suggestions.add(s);
    }

    // Sort case-insensitively for stable order.
    const sorted = Array.from(suggestions).sort((a, b) =>
        a.toLowerCase().localeCompare(b.toLowerCase())
    );

    if (sorted.length === 0) {
        containerEl.innerHTML = '<div class="model-multi-empty">No known models available</div>';
        return;
    }

    const wrap = document.createElement('div');
    wrap.className = 'model-tag-wrap';

    sorted.forEach(m => {
        const tag = document.createElement('span');
        tag.className = 'model-tag';
        tag.tabIndex = 0;
        tag.setAttribute('role', 'checkbox');
        tag.setAttribute('aria-checked', selSet.has(m) ? 'true' : 'false');
        if (selSet.has(m)) tag.classList.add('selected');
        tag.dataset.model = m;

        const cb = document.createElement('input');
        cb.type = 'checkbox';
        cb.value = m;
        cb.style.display = 'none';
        cb.checked = selSet.has(m);
        tag.appendChild(cb);

        // Render the provider's model icon (CDN-backed SVG with a generic
        // dummy fallback when no slug matches). The onerror=hide in
        // modelIconHTML is a safety net for the daemon-unreachable edge
        // case, not the normal "no match" path.
        const iconWrap = document.createElement('span');
        iconWrap.className = 'model-tag-model-icon';
        iconWrap.innerHTML = modelIconHTML(m);
        tag.appendChild(iconWrap);

        const icon = document.createElement('span');
        icon.className = 'model-tag-icon';
        icon.textContent = cb.checked ? '☑' : '☐';
        tag.appendChild(icon);

        const name = document.createElement('span');
        name.className = 'model-tag-name';
        name.textContent = m;
        tag.appendChild(name);

        const toggle = () => {
            cb.checked = !cb.checked;
            tag.classList.toggle('selected', cb.checked);
            tag.setAttribute('aria-checked', cb.checked ? 'true' : 'false');
            icon.textContent = cb.checked ? '☑' : '☐';
        };
        tag.addEventListener('click', toggle);
        tag.addEventListener('keydown', event => {
            if (event.key === 'Enter' || event.key === ' ') {
                event.preventDefault();
                toggle();
            }
        });

        wrap.appendChild(tag);
    });

    containerEl.appendChild(wrap);
}

/**
 * Collect selected model IDs from the rule model multi-select + custom input.
 * Returns deduplicated array.
 */
function getSelectedRuleModels(containerEl) {
    const models = [...(containerEl._hiddenSelectedModels || [])];
    containerEl.querySelectorAll('.model-tag.selected').forEach(tag => {
        models.push(tag.dataset.model);
    });
    return models;
}
// ---- Rules ----
async function loadRules() {
    const tbody = document.getElementById('rules-body');
    try {
        // Ensure downstream cache is populated so match badges can resolve
        // friendly names instead of falling back to raw IDs on a race with
        // loadDownstreams() (which also fires from showDashboard()).
        await fetchDownstreams();
        const rules = await api('/rules');
        tbody.innerHTML = rules.length === 0
            ? '<tr><td colspan="7" class="loading">No rules configured</td></tr>'
            : rules.map(r => {
                // Build match badges from the three optional match fields
                const badges = [];
                const inputFmts = r.match_format || [];
                const dsFmts = r.match_downstream_format || [];
                const dsIds = r.match_downstreams || [];

                inputFmts.forEach(f => {
                    badges.push(`<span class="format-badge ${FORMAT_BADGE_CLASS[f] || 'format-unknown'}">in:${esc(FORMAT_LABELS[f] || f)}</span>`);
                });

                dsFmts.forEach(f => {
                    badges.push(`<span class="format-badge ${FORMAT_BADGE_CLASS[f] || 'format-unknown'}">out:${esc(FORMAT_LABELS[f] || f)}</span>`);
                });

                // Downstream ID badges (grey). When an ID doesn't resolve to a
                // known downstream (e.g. it was deleted without a cascade
                // cleanup, or loaded from a stale YAML), flag it as missing so
                // the user can tell the rule has a dangling reference — the
                // engine never matches against unknown IDs anyway.
                dsIds.forEach(id => {
                    const ds = (cachedDownstreams || []).find(d => d.id === id);
                    if (ds) {
                        badges.push(`<span class="badge">ds:${esc(ds.name)}</span>`);
                    } else {
                        badges.push(`<span class="badge badge-missing" title="Provider ${esc(id)} no longer exists — this rule will never match">ds:${esc(id)} (missing)</span>`);
                    }
                });

                const matchCell = badges.length > 0
                    ? badges.join(' ')
                    : '<span class="format-badge format-unknown">any</span>';

                const models = r.pattern_models || [];
                let modelDisplay = '<span style="color:var(--text-muted)">—</span>';
                if (models.length > 0) {
                    const fullList = models.join(', ');
                    modelDisplay = models.length > 2
                        ? `<span title="${esc(fullList)}"><code>${esc(models[0])}</code> <span aria-label="Additional pattern models omitted">...</span></span>`
                        : models.map(m => '<code>' + esc(m) + '</code>').join(' ');
                }

                return `
                <tr>
                    <td><strong>${esc(r.name)}</strong></td>
                    <td><code>${esc(r.pattern_path)}</code></td>
                    <td>${modelDisplay}</td>
                    <td>${matchCell}</td>
                    <td><span class="pipeline-steps">${esc(shortPipeline(r.pipeline_config))}</span></td>
                    <td>
                        <label class="ds-toggle rule-toggle" title="${r.is_enabled ? 'Rule is ON — click to disable' : 'Rule is OFF — click to enable'}">
                            <input type="checkbox" data-action="toggle-rule" data-id="${esc(r.id)}"${r.is_enabled ? ' checked' : ''}>
                            <span class="ds-toggle-track"></span>
                        </label>
                    </td>
                    <td>
                        <button class="btn-small rule-edit-btn" data-action="edit-rule" data-id="${esc(r.id)}">Edit</button>
                        <button class="btn-danger rule-delete-btn" data-action="delete-rule" data-id="${esc(r.id)}">Delete</button>
                    </td>
                </tr>`;
            }).join('');
    } catch (err) {
        tbody.innerHTML = `<tr><td colspan="7" class="loading">Error: ${esc(err.message)}</td></tr>`;
    }
}

/* Visual pipeline editor. */
async function initPipelineEditor(steps) {
    const plugins = await fetchPlugins();
    const container = document.getElementById('pipeline-steps');
    container.innerHTML = '';
    const addBtn = document.getElementById('btn-add-step');
    addBtn.disabled = plugins.length === 0;
    addBtn.title = plugins.length ? '' : 'Install and enable a plugin first';
    addBtn.onclick = () => addPipelineStep(plugins);
    (steps || []).forEach((step, idx) => createStepCard(container, step, plugins, idx));
    if (!steps?.length) container.innerHTML = '<div class="pipeline-empty">No transformers configured</div>';
}
function stepUUID() { return crypto.randomUUID ? crypto.randomUUID() : 'xxxxxxxx-xxxx-4xxx-yxxx-xxxxxxxxxxxx'.replace(/[xy]/g, c => { const r = Math.random()*16|0; return (c==='x'?r:(r&3|8)).toString(16); }); }
function renderSchemaFields(parent, schema, value, path = []) {
    if (!schema || typeof schema !== 'object') return;
    const props = schema.properties || {};
    Object.entries(props).forEach(([key, field]) => {
        const p = [...path, key];
        const val = value && value[key] !== undefined ? value[key] : field.default;
        const required = (schema.required || []).includes(key);
        const label = document.createElement('label'); label.className = 'pipeline-config-field'; label.textContent = (field.title || key) + (required ? ' *' : '');
        if (field.type === 'object' && field.properties) {
            const nested = document.createElement('fieldset'); const legend = document.createElement('legend'); legend.textContent = key; nested.appendChild(legend);
            renderSchemaFields(nested, field, val || {}, p); parent.appendChild(nested); return;
        }
        let input;
        if (field.type === 'array') { input = document.createElement('textarea'); input.rows = 3; input.value = val === undefined ? '' : JSON.stringify(val); input.dataset.jsonArray = 'true'; }
        else if (Array.isArray(field.enum)) { input = document.createElement('select'); const blank = document.createElement('option'); blank.value = ''; blank.textContent = 'Select…'; input.appendChild(blank); field.enum.forEach(opt => { const o=document.createElement('option'); o.value=String(opt); o.textContent=String(opt); input.appendChild(o); }); input.value=val == null ? '' : String(val); }
        else { input = document.createElement('input'); input.type = field.secret === true || field.format === 'password' ? 'password' : (field.type === 'integer' || field.type === 'number' ? 'number' : field.type === 'boolean' ? 'checkbox' : 'text'); if (input.type === 'checkbox') input.checked = !!val; else input.value = val == null ? '' : String(val); }
        if (field.type==='number') input.step='any';
        if(field.minimum!==undefined)input.min=field.minimum;if(field.maximum!==undefined)input.max=field.maximum;if(field.minLength!==undefined)input.minLength=field.minLength;if(field.maxLength!==undefined)input.maxLength=field.maxLength;
        input.dataset.configPath = JSON.stringify(p); input.dataset.configType = field.type || 'string'; input.dataset.required = required ? 'true' : 'false'; input.oninput=()=>delete input.dataset.cleared;
        if(field.enum) input._enum=field.enum;
        label.appendChild(input);
        if (input.type === 'password') { const reveal=document.createElement('button'); reveal.type='button'; reveal.className='btn-small'; reveal.textContent='Reveal'; reveal.onclick=()=>{input.type=input.type==='password'?'text':'password'; reveal.textContent=input.type==='password'?'Reveal':'Hide';}; label.appendChild(reveal); const clear=document.createElement('button'); clear.type='button'; clear.className='btn-small'; clear.textContent='Clear'; clear.onclick=()=>{input.value=''; input.dataset.cleared='true';}; label.appendChild(clear); }
        parent.appendChild(label);
    });
}
function createStepCard(container, step, plugins, idx) {
    const info = plugins.find(p => p.id === step.plugin_id) || {id:step.plugin_id, description:'Unavailable plugin. Existing configuration is preserved.', unavailable:true};
    const card=document.createElement('div'); card.className='pipeline-step-card'; card.dataset.idx=idx; card.dataset.stepId=step.id || stepUUID(); card._originalStep={...step, config:step.config && typeof step.config==='object'?structuredClone(step.config):{}};
    const header=document.createElement('div'); header.className='pipeline-step-header'; const select=document.createElement('select'); select.className='step-plugin-select';
    if(info.unavailable){const o=document.createElement('option');o.value=info.id;o.textContent=info.id+' (unavailable)';select.appendChild(o);}
    plugins.forEach(p=>{const o=document.createElement('option');o.value=p.id;o.textContent=p.id;if(p.id===step.plugin_id)o.selected=true;select.appendChild(o);});
    const remove=document.createElement('button');remove.type='button';remove.className='pipeline-step-remove';remove.textContent='Remove';remove.onclick=()=>{card.remove();reindexSteps();if(!container.querySelector('.pipeline-step-card'))container.innerHTML='<div class="pipeline-empty">No transformers configured</div>';};
    header.append(select); for(const [direction,title] of [[-1,'Move step up'],[1,'Move step down']]){const move=document.createElement('button');move.type='button';move.className='btn-small';move.textContent=direction<0?'↑':'↓';move.title=title;move.setAttribute('aria-label',title);move.onclick=()=>{const sibling=direction<0?card.previousElementSibling:card.nextElementSibling;if(sibling?.classList.contains('pipeline-step-card')){if(direction<0)container.insertBefore(card,sibling);else container.insertBefore(sibling,card);reindexSteps();}};header.appendChild(move);} header.append(remove);card.appendChild(header);const desc=document.createElement('div');desc.className='pipeline-step-description';desc.textContent=info.description||'';card.appendChild(desc);
    const fields=document.createElement('div');fields.className='pipeline-config-fields';card.appendChild(fields);
    function draw(plugin, config) { fields.innerHTML=''; if(!plugin || plugin.unavailable){desc.textContent=plugin?.description||'';return;} desc.textContent=plugin.description||''; if (JSON.stringify(plugin.config_schema || {}).match(/"secret":true|"format":"password"/)) { const warning=document.createElement('p');warning.className='pipeline-secret-warning';warning.textContent='Secrets are stored in plaintext in the database, YAML configuration and exports. Protect these files.';fields.appendChild(warning); } renderSchemaFields(fields,plugin.config_schema,config||{}); }
    draw(info,step.config||{});select.onchange=()=>{const plugin=plugins.find(p=>p.id===select.value);card._originalStep={...card._originalStep,plugin_id:select.value,config:{}};draw(plugin,{});}; container.appendChild(card);
}
function reindexSteps(){document.querySelectorAll('.pipeline-step-card').forEach((card,idx)=>card.dataset.idx=idx);}
function addPipelineStep(plugins){if(!plugins.length)return;const c=document.getElementById('pipeline-steps');c.querySelector('.pipeline-empty')?.remove();createStepCard(c,{id:stepUUID(),plugin_id:plugins[0].id,config:{}},plugins,c.querySelectorAll('.pipeline-step-card').length);}
function serializePipeline(){
    const cards=document.querySelectorAll('.pipeline-step-card'); const steps=[];
    cards.forEach(card=>{const select=card.querySelector('.step-plugin-select'), pluginId=select.value, plugin=(cachedPlugins||[]).find(p=>p.id===pluginId); let config={};
        if(!plugin){config=card._originalStep.config||{};}
        else {
            config=structuredClone(card._originalStep.plugin_id===pluginId ? (card._originalStep.config||{}) : {});
            card.querySelectorAll('[data-config-path]').forEach(input=>{const path=JSON.parse(input.dataset.configPath);let cursor=config;path.slice(0,-1).forEach(k=>{if(!Object.hasOwn(cursor,k)||!cursor[k]||typeof cursor[k]!=='object'||Array.isArray(cursor[k]))Object.defineProperty(cursor,k,{value:{},enumerable:true,writable:true,configurable:true});cursor=cursor[k];});const key=path[path.length-1];let val;
                if(input.dataset.cleared==='true') { delete cursor[key]; return; }
                if(input.type==='checkbox') val=input.checked; else if(input.dataset.jsonArray){if(input.value.trim()===''){if(input.dataset.required==='true')throw new Error(`Required field missing: ${path.join('.')}`);delete cursor[key];return;}try{val=JSON.parse(input.value);if(!Array.isArray(val))throw 0;}catch{throw new Error(`Invalid array JSON for ${path.join('.')}`);}}
                else if(input.value===''){if(input.dataset.required==='true')throw new Error(`Required field missing: ${path.join('.')}`);delete cursor[key];return;}
                else if(input.dataset.configType==='integer'||input.dataset.configType==='number'){val=Number(input.value);if(!Number.isFinite(val)|| (input.dataset.configType==='integer'&&!Number.isInteger(val)))throw new Error(`Invalid number for ${path.join('.')}`);}
                else if(input._enum) val=input._enum.find(v=>String(v)===input.value);
                else val=input.value; Object.defineProperty(cursor,key,{value:val,enumerable:true,writable:true,configurable:true});
            });
        }
        steps.push({id:card.dataset.stepId||stepUUID(),plugin_id:pluginId,config});
    });
    return JSON.stringify(steps);
}
function parsePipeline(configStr){try{const parsed=JSON.parse(configStr||'[]');return Array.isArray(parsed)?parsed:[];}catch{return [];}}

// ---- Rule Modal ----

/**
 * Populate the downstream multi-select in the rule modal.
 * Uses the existing cachedDownstreams to build clickable tags.
 */
function populateRuleMatchDownstreams(containerEl, selectedIds) {
    containerEl.innerHTML = '';
    const dsList = (cachedDownstreams || []).filter(ds => ds.is_enabled !== false);
    const sel = selectedIds || [];
    const disabledIds = new Set((cachedDownstreams || []).filter(ds => ds.is_enabled === false).map(ds => ds.id));
    containerEl._hiddenSelectedDownstreams = sel.filter(id => disabledIds.has(id));

    if (dsList.length === 0) {
        containerEl.innerHTML = '<div class="model-multi-empty">No providers available</div>';
        return;
    }

    const wrap = document.createElement('div');
    wrap.className = 'model-tag-wrap';

    dsList.forEach(d => {
        const tag = document.createElement('span');
        tag.className = 'model-tag';
        if (sel.includes(d.id)) tag.classList.add('selected');
        tag.dataset.id = d.id;

        const cb = document.createElement('input');
        cb.type = 'checkbox';
        cb.value = d.id;
        cb.style.display = 'none';
        cb.checked = sel.includes(d.id);
        tag.appendChild(cb);

        // Render the provider icon (CDN-backed SVG with a generic dummy
        // fallback when no slug matches). The lookup key is the
        // downstream's display name — same convention used by the
        // downstreams sidebar and the alias option card. The onerror=hide
        // in modelIconHTML is a safety net for the daemon-unreachable
        // edge case, not the normal "no match" path.
        const iconWrap = document.createElement('span');
        iconWrap.className = 'model-tag-model-icon';
        iconWrap.innerHTML = iconHTMLFor(d);
        tag.appendChild(iconWrap);

        const icon = document.createElement('span');
        icon.className = 'model-tag-icon';
        icon.textContent = cb.checked ? '☑' : '☐';
        tag.appendChild(icon);

        const name = document.createElement('span');
        name.className = 'model-tag-name';
        name.textContent = d.name;
        tag.appendChild(name);

        tag.addEventListener('click', () => {
            cb.checked = !cb.checked;
            tag.classList.toggle('selected', cb.checked);
            icon.textContent = cb.checked ? '☑' : '☐';
        });

        wrap.appendChild(tag);
    });

    containerEl.appendChild(wrap);
}

/**
 * Collect checked downstream IDs from the multi-select.
 */
function getSelectedMatchDownstreams(containerEl) {
    const ids = [...(containerEl._hiddenSelectedDownstreams || [])];
    containerEl.querySelectorAll('.model-tag.selected').forEach(tag => {
        ids.push(tag.dataset.id);
    });
    return ids;
}

/**
 * Collect checked format values from a checkbox group.
 */
function getCheckedFormats(containerEl) {
    const formats = [];
    containerEl.querySelectorAll('input[type="checkbox"]:checked').forEach(cb => {
        formats.push(cb.value);
    });
    return formats;
}

async function openRuleModal(rule) {
    document.getElementById('rule-modal-title').textContent = rule ? 'Edit Rule' : 'New Rule';
    document.getElementById('rule-id').value = rule ? rule.id : '';
    document.getElementById('rule-name').value = rule ? rule.name : '';
    document.getElementById('rule-path').value = rule ? rule.pattern_path : '*';
    document.getElementById('rule-enabled').checked = rule ? rule.is_enabled : true;

    // Ensure downstreams cache is loaded for the multi-select
    await fetchDownstreams();

    // API responses are canonical and expose only pattern_models.
    const selectedModels = rule ? (rule.pattern_models || []) : [];
    await populateRuleMatchModels(
        document.getElementById('rule-match-models'),
        selectedModels
    );

    // Populate match input format checkboxes
    const inputFmtContainer = document.getElementById('rule-match-input-formats');
    const inputFormats = rule ? (rule.match_format || []) : [];
    inputFmtContainer.querySelectorAll('input[type="checkbox"]').forEach(cb => {
        cb.checked = inputFormats.includes(cb.value);
    });

    // Populate match downstream format checkboxes
    const dsFmtContainer = document.getElementById('rule-match-downstream-formats');
    const dsFormats = rule ? (rule.match_downstream_format || []) : [];
    dsFmtContainer.querySelectorAll('input[type="checkbox"]').forEach(cb => {
        cb.checked = dsFormats.includes(cb.value);
    });

    // Populate match downstreams multi-select
    const dsContainer = document.getElementById('rule-match-downstreams');
    populateRuleMatchDownstreams(dsContainer, rule ? (rule.match_downstreams || []) : []);

    // Initialize visual pipeline editor
    const steps = rule ? parsePipeline(rule.pipeline_config) : [];
    const ignored = new Set(rule?.ignored_pipeline_steps || []);
    const notice = document.getElementById('rule-internal-steps');
    notice.textContent = ignored.size ? 'API format conversion is automatic. Legacy converter steps are ignored and will be removed when you save this rule.' : '';
    notice.hidden = ignored.size === 0;
    await initPipelineEditor(steps.filter((step, index) => !ignored.has(index)));

    document.getElementById('rule-modal').classList.remove('hidden');
}

function editRule(id) {
    api('/rules/' + id).then(rule => openRuleModal(rule)).catch(err => alert(err.message));
}

async function toggleRule(id, enabled) {
    try {
        await api('/rules/' + id, {
            method: 'PUT',
            body: JSON.stringify({ is_enabled: enabled }),
        });
        loadRules();
    } catch (err) {
        alert(err.message);
    }
}

async function deleteRule(id) {
    if (!confirm('Delete this rule?')) return;
    try {
        await api('/rules/' + id, { method: 'DELETE' });
        loadRules();
    } catch (err) {
        alert(err.message);
    }
}

document.getElementById('btn-new-rule').addEventListener('click', async () => {
    await fetchPlugins();
    await fetchDownstreams();
    const mmContainer = document.getElementById('rule-match-models');
    if (mmContainer) mmContainer.innerHTML = '';
    openRuleModal(null);
});

document.getElementById('rule-form').addEventListener('submit', async (e) => {
    e.preventDefault();
    const id = document.getElementById('rule-id').value;

    // Serialize pipeline before collecting the rest of the rule.
    try {
        document.getElementById('rule-pipeline').value = serializePipeline();
    } catch (err) {
        alert('Error: ' + err.message);
        return;
    }

    // Collect match criteria
    const matchFormat = getCheckedFormats(document.getElementById('rule-match-input-formats'));
    const matchDownstreamFormat = getCheckedFormats(document.getElementById('rule-match-downstream-formats'));
    const matchDownstreams = getSelectedMatchDownstreams(document.getElementById('rule-match-downstreams'));
    const patternModels = getSelectedRuleModels(
        document.getElementById('rule-match-models')
    );

    const body = {
        name: document.getElementById('rule-name').value,
        pattern_path: document.getElementById('rule-path').value,
        pattern_models: patternModels,
        match_format: matchFormat,
        match_downstream_format: matchDownstreamFormat,
        match_downstreams: matchDownstreams,
        pipeline_config: document.getElementById('rule-pipeline').value,
        is_enabled: document.getElementById('rule-enabled').checked,
    };
    try {
        if (id) {
            await api('/rules/' + id, {
                method: 'PUT',
                body: JSON.stringify(body),
            });
        } else {
            await api('/rules', {
                method: 'POST',
                body: JSON.stringify(body),
            });
        }
        document.getElementById('rule-modal').classList.add('hidden');
        loadRules();
    } catch (err) {
        alert('Error: ' + err.message);
    }
});

// ---- Providers ----
// Sidebar + detail-pane layout. The right pane is an INLINE EDITOR; every field
// auto-saves on blur or on per-item action.
let _currentDownstreamId = null;

// Provider allowance readings, keyed by downstream id.
//
// A provider that is not in this map reports nothing, and must therefore render
// nothing about its allowance: no chip, no section, no "unavailable" hint. That
// is the whole contract — the daemon omits the entry for a provider that declares
// no quota, has never been read, or has not been read successfully within its
// grace window, and the UI simply has nothing to draw.
let _quotaReadings = {};

/**
 * Fetch every provider's allowance reading.
 *
 * One call for all providers, because they are all on screen at once. Silent on
 * failure: an allowance is a convenience, and a daemon that cannot read one must
 * not produce a banner over the provider list.
 */
async function loadQuotas(readNow) {
    // Opening the tab and loading the list can both ask at once. Sharing the
    // in-flight call keeps one read per open, not two.
    if (readNow && _quotaReadInFlight) return _quotaReadInFlight;
    const run = (async () => {
        try {
            // readNow re-reads every enabled provider; the plain GET only serves
            // what is cached. Opening the provider list uses readNow so the pane
            // has figures immediately instead of filling in on a later poll.
            const res = await api('/quotas', readNow ? { method: 'POST' } : undefined);
            _quotaReadings = (res && res.quotas) || {};
        } catch (err) {
            // Keep whatever is already cached rather than blanking the chips.
            return;
        }
        renderDownstreamSidebar(cachedDownstreams);
        if (_currentDownstream) renderDownstreamQuota();
    })();
    if (readNow) {
        _quotaReadInFlight = run;
        run.finally(() => { _quotaReadInFlight = null; });
    }
    return run;
}

/** The reading for a downstream, or null when it reports nothing. */
function quotaReadingFor(id) {
    const r = _quotaReadings[id];
    if (!r) return null;
    // A reading with neither a balance nor a window is nothing to show.
    if (!r.balance && (!r.windows || r.windows.length === 0)) return null;
    return r;
}

/**
 * The compact balance chip for the provider list.
 *
 * Only a balance gets a chip. A provider that reports windows but no balance has
 * no single figure to show at a glance, and inventing one from "42% used" would
 * be misleading next to an actual currency amount.
 */
function quotaChipHTML(id) {
    const r = quotaReadingFor(id);
    if (!r || !r.balance || !r.balance.text) return '';
    return `<span class="ds-balance-pill${r.stale ? ' stale' : ''}"`
        + `>${esc(r.balance.text)}</span>`;
}

/**
 * The allowance section of the provider detail pane, or '' when there is nothing
 * to show.
 * Returning '' rather than a placeholder is deliberate: a provider that reports
 * no allowance gets no section, no divider and no explanatory text. Someone who
 * has not configured this must never learn it exists.
 */
/**
 * A "Console" link to the provider's account page, or nothing. The URL travels
 * with the installed recipe, so a provider that declares none shows no link —
 * never a dead one.
 */
function consoleLinkHTML(ds) {
    const url = ds && ds.console;
    if (!url) return '';
    return `<a class="quota-console" href="${esc(url)}" target="_blank" rel="noopener noreferrer">Console</a>`;
}

function quotaSectionHTML(ds) {
    const id = typeof ds === 'string' ? ds : (ds && ds.id);
    const r = quotaReadingFor(id);
    if (!r) {
        // A provider may publish a console page without reporting an allowance —
        // OpenRouter only states credits granted and used, so what is left is a
        // subtraction this declaration language does not do. The link is still
        // worth showing, and it is the only thing here, so no card is implied.
        const href = ds && ds.console;
        if (!href) return '';
        return `<div class="detail-section quota-section" data-role="quota-section">
            <div class="quota-label-row">
                <label>Account</label>${consoleLinkHTML(ds)}
            </div>
        </div>`;
    }
    const rows = (r.windows || []).map(w => {
        const meter = typeof w.meter === 'number' ? w.meter : null;
        const warn = meter !== null && meter >= 0.9 ? ' warn' : '';
        const bar = meter === null ? '' : `
                <div class="quota-row-track"><div class="quota-row-fill${warn}" style="width:${Math.round(meter * 100)}%"></div></div>`;
        // A window with no meter (an uncapped counter) still shows its reading,
        // left-aligned where the track would have been.
        return `<div class="quota-row">
                <span class="quota-row-label" title="${esc(w.name || '')}">${esc(w.name || '')}</span>${bar}
                <span class="quota-row-value">${esc(w.text || '')}</span>
            </div>`;
    }).join('');
    const balance = r.balance && r.balance.text
        ? `<div class="quota-balance">${esc(r.balance.text)}</div>` : '';
    return `<div class="detail-section quota-section" data-role="quota-section">
            <div class="quota-label-row">
                <label>Allowance</label>${consoleLinkHTML(ds)}
            </div>
            ${balance}
            ${rows}
        </div>`;
}

/** Re-render just the allowance section, so a poll never rebuilds the editor. */
function renderDownstreamQuota() {
    const host = document.querySelector('[data-role="quota-host"]');
    if (!host || !_currentDownstream) return;
    host.innerHTML = quotaSectionHTML(_currentDownstream);
}

/**
 * Add the allowance editor to the advanced block of a rendered downstream.
 *
 * Editing the declaration is an advanced concern, so it sits with the other
 * wire-shaping knobs. It is always present but collapsed with the block, so
 * someone who never opens Advanced never meets it.
 */
/**
 * Add the allowance row to the advanced block of a rendered downstream.
 *
 * One field: an endpoint. Nothing else is asked for, because asking somebody to
 * author a path expression into a vendor's JSON is not a reasonable request — the
 * daemon reads the reply and finds the figure itself. On blur the endpoint is
 * saved and discovery runs immediately, so the balance appears without any
 * further action.
 *
 * Everything else about an allowance (windows, scale, a currency override) is
 * config-file territory and is deliberately absent here rather than shown
 * read-only: a field nobody can edit is a field nobody should have to look at.
 */
function mountQuotaEditor(ds) {
    const content = document.querySelector('[data-role="advanced-settings"] .detail-advanced-content');
    if (!content || content.querySelector('[data-role="quota-editor"]')) return;
    const q = ds.quota || {};
    content.insertAdjacentHTML('beforeend', `
        <div class="detail-section quota-editor" data-role="quota-editor">
            <label>Balance endpoint
                <span class="help-icon" tabindex="0" role="button" aria-label="Help" aria-describedby="help-popover"
                    data-tooltip="The URL that reports this provider's remaining balance, e.g. /user/balance.">?</span>
            </label>
            <div class="quota-field">
                <input type="text" class="quota-url-input" value="${esc(q.url || '')}" placeholder="/user/balance" autocomplete="off">
            </div>
            <div class="quota-editor-note" data-role="quota-note"></div>
            <div class="quota-candidates" data-role="quota-candidates"></div>
        </div>`);

    // Bound directly rather than through the shared delegated handler: a commit
    // re-renders the section, which would otherwise re-enter it.
    const input = content.querySelector('[data-role="quota-editor"] .quota-url-input');
    input.addEventListener('blur', () => commitQuotaEndpoint(ds.id));
}

/**
 * Save the endpoint and let the daemon find the balance.
 *
 * This is the whole interaction: type an endpoint, tab away. The declaration is
 * discovered, saved and read in one step, so there is no manual refresh to click.
 */
async function commitQuotaEndpoint(id) {
    const editor = document.querySelector('[data-role="quota-editor"]');
    if (!editor || !_currentDownstream) return;
    const host = editor.parentElement;
    if (!host || host.dataset.quotaCommitting === '1') return;
    host.dataset.quotaCommitting = '1';
    try {
        await commitQuotaEndpointLocked(editor, id);
    } finally {
        host.dataset.quotaCommitting = '0';
    }
}

async function commitQuotaEndpointLocked(editor, id) {
    const url = editor.querySelector('.quota-url-input').value.trim();
    const note = editor.querySelector('[data-role="quota-note"]');
    const candidates = editor.querySelector('[data-role="quota-candidates"]');
    const existing = _currentDownstream.quota || {};
    candidates.innerHTML = '';

    if (url === (existing.url || '')) return;

    // Clearing the endpoint removes the declaration, which is how a provider
    // stops reporting a balance at all.
    if (!url) {
        note.textContent = '';
        note.classList.remove('warn');
        await autoSaveDownstreamField(id, { quota: {} });
        _currentDownstream.quota = null;
        delete _quotaReadings[id];
        renderDownstreamSidebar(cachedDownstreams);
        renderDownstreamQuota();
        return;
    }

    // Discover before saving: an endpoint on its own is not a valid declaration
    // (it would read nothing), so the endpoint is sent with the request and the
    // complete declaration is written once a balance has been found.
    note.textContent = 'Reading…';
    note.classList.remove('warn');

    let result;
    try {
        result = await api('/downstreams/' + encodeURIComponent(id) + '/quota/discover', {
            method: 'POST',
            body: JSON.stringify({ endpoint: url }),
        });
    } catch (err) {
        // The endpoint may simply report no balance, which is an ordinary state
        // rather than something to alarm somebody about.
        note.textContent = 'No balance found there. Check the endpoint, or leave it empty.';
        note.classList.add('warn');
        return;
    }

    if (result.adopted) {
        // One clear figure: nothing to choose, so it was saved and read already.
        const fresh = await api('/downstreams/' + encodeURIComponent(id));
        _currentDownstream.quota = fresh.quota || null;
        await loadQuotas();
        renderDownstreamNote();
        return;
    }
    renderQuotaCandidates(id, candidates, note, url, result.candidates || []);
}

/** Clear the editor's note. It carries only a problem worth acting on. */
function renderDownstreamNote() {
    const note = document.querySelector('[data-role="quota-note"]');
    if (!note) return;
    note.textContent = '';
    note.classList.remove('warn');
}

/** Offer the figures discovery found, phrased as what each would show. */
function renderQuotaCandidates(id, container, note, endpoint, candidates) {
    if (!candidates.length) {
        note.textContent = 'No balance found at that endpoint.';
        note.classList.add('warn');
        return;
    }
    note.textContent = 'Which of these is the balance?';
    note.classList.remove('warn');
    container.innerHTML = candidates.map((c, i) => `
        <button type="button" class="quota-candidate" data-index="${i}" data-path="${esc(c.path)}">${esc(c.label)}</button>`).join('');
    container.querySelectorAll('.quota-candidate').forEach(btn => {
        btn.onclick = async () => {
            const chosen = candidates[Number(btn.dataset.index)];
            const base = _currentDownstream.quota || {};
            const quota = Object.assign({}, base, { url: endpoint, balance: btn.dataset.path });
            if (!quota.currency && chosen && chosen.currency) quota.currency = chosen.currency;
            await autoSaveDownstreamField(id, { quota: quota }, (err) => {
                if (err) return;
                _currentDownstream.quota = quota;
            });
            container.innerHTML = '';
            renderDownstreamNote();
            await loadQuotas();
        };
    });
}

async function loadDownstreams() {
    try {
        const ds = await api('/downstreams');
        cachedDownstreams = ds;
        renderDownstreamSidebar(ds);
        if (_currentDownstreamId && ds.some(d => d.id === _currentDownstreamId)) {
            renderDownstreamDetail(ds.find(d => d.id === _currentDownstreamId));
        } else if (ds.length > 0) {
            _currentDownstreamId = ds[0].id;
            renderDownstreamDetail(ds[0]);
            selectSidebarItem(_currentDownstreamId);
        } else {
            _currentDownstreamId = null;
            document.getElementById('downstreams-detail').innerHTML =
                '<div class="downstreams-detail-empty">No providers yet. Click Fetch Providers.</div>';
        }
        // Load readings alongside the list so a chip appears with the row it
        // belongs to rather than a moment later.
        await loadQuotas();
    } catch (err) {
        document.getElementById('downstreams-detail').innerHTML =
            '<div class="downstreams-detail-empty">Error loading providers: ' + esc(err.message) + '</div>';
    }
}

function renderDownstreamSidebar(list) {
    const ul = document.getElementById('downstreams-list');
    if (!ul) return;
    const q = (document.getElementById('downstreams-search').value || '').toLowerCase().trim();
    const filtered = q ? list.filter(d => (d.name || '').toLowerCase().includes(q)) : list;
    if (filtered.length === 0) {
        ul.innerHTML = '<li style="cursor:default;color:var(--text-secondary);justify-content:center;padding:1rem 0.5rem;font-size:0.8rem;">No matches</li>';
        return;
    }
    ul.innerHTML = filtered.map(d => `
        <li data-id="${esc(d.id)}" class="${d.id === _currentDownstreamId ? 'selected' : ''}">
            ${iconHTMLFor(d)}
            <span class="ds-name">${esc(d.name)}</span>
            ${quotaChipHTML(d.id)}
            <span class="ds-on-pill${d.is_enabled === false ? ' off' : ''}">${d.is_enabled === false ? 'OFF' : 'ON'}</span>
        </li>`).join('');
    ul.querySelectorAll('li[data-id]').forEach(li => {
        li.onclick = () => {
            const id = li.dataset.id;
            const ds = list.find(d => d.id === id);
            if (!ds) return;
            selectSidebarItem(id);
            _currentDownstreamId = id;
            renderDownstreamDetail(ds);
        };
    });
}

function selectSidebarItem(id) {
    document.querySelectorAll('#downstreams-list li').forEach(li => {
        li.classList.toggle('selected', li.dataset.id === id);
    });
}

function renderFormatURLInputs(ds) {
    const formats = ds.api_formats || [];
    const urls = ds.format_urls || {};
    if (formats.length === 0) {
        return '<div class="format-urls-empty">Pick API formats above to configure per-format URLs.</div>';
    }
    return formats.map(f => {
        const stem = formatIconStem(f);
        const val = urls[f] || '';
        return `
            <div class="format-url-row">
                <img class="format-icon icon-${esc(f)}" src="icons/${esc(stem)}.svg" alt="" aria-hidden="true">
                <span class="format-url-label">${esc(FORMAT_LABELS[f] || f)}</span>
                <input type="url" class="format-url-input" data-format="${esc(f)}"
                       value="${esc(val)}"
                       placeholder="${esc(ds.base_url || 'https://api.example.com')}"
                       autocomplete="off">
            </div>`;
    }).join('');
}

// Default request path per API format — used only as a placeholder hint when
// the user hasn't set a per-format path. Leaving a path blank means the
// engine appends the client's own request path.
const FORMAT_DEFAULT_PATHS = {
    openai: '/v1/chat/completions',
    openai_responses: '/v1/responses',
    anthropic: '/v1/messages',
    gemini: '/v1beta/models',
};

function renderFormatPathInputs(ds) {
    const formats = ds.api_formats || [];
    const paths = ds.format_paths || {};
    if (formats.length === 0) {
        return '<div class="format-urls-empty">Pick API formats above to configure per-format request paths.</div>';
    }
    return formats.map(f => {
        const stem = formatIconStem(f);
        const val = paths[f] || '';
        return `
            <div class="format-url-row">
                <img class="format-icon icon-${esc(f)}" src="icons/${esc(stem)}.svg" alt="" aria-hidden="true">
                <span class="format-url-label">${esc(FORMAT_LABELS[f] || f)}</span>
                <input type="text" class="format-path-input" data-format="${esc(f)}"
                       value="${esc(val)}"
                       placeholder="${esc(FORMAT_DEFAULT_PATHS[f] || '')}"
                       autocomplete="off">
            </div>`;
    }).join('');
}

// --- Inline OAuth editor ---
// The OAuth recipe lives entirely on the downstream (in ds.auth), so the UI
// edits it in place — no separate provider registry. Each field is a
// data-oauth-field input; on blur/change the full auth block is rebuilt from
// the visible fields and saved.

function oauthFieldRow(field, label, value, placeholder, type) {
    type = type || 'text';
    return `
        <div class="oauth-field-row">
            <label class="oauth-field-label">${esc(label)}</label>
            <input type="${type}" class="oauth-field" data-oauth-field="${esc(field)}"
                   value="${esc(value || '')}" placeholder="${esc(placeholder || '')}" autocomplete="off">
        </div>`;
}

// Dynamic key→value block (extra headers / extra authorize params), styled
// like the extra-headers block. role and prefix distinguish the two blocks.
// A header value may be a bare string (literal) or an object naming a claim to
// copy or a template over host variables. Render whichever form it is, so one
// editor handles both a simple relay and a subscription client.
function headerFormValue(v) {
    if (v && typeof v === 'object') {
        if (v.from_claim) return { form: 'from_claim', value: v.from_claim };
        if (v.template) return { form: 'template', value: v.template };
        if (v.literal != null) return { form: 'literal', value: String(v.literal) };
    }
    return { form: 'literal', value: v == null ? '' : String(v) };
}

function oauthKVBlock(role, prefix, title, addAction, keyPlaceholder, valuePlaceholder, entries) {
    const isHeader = role === 'oauth-headers';
    const rows = Object.entries(entries || {}).map(([k, raw]) => {
        const parsed = isHeader ? headerFormValue(raw) : { form: 'literal', value: raw == null ? '' : String(raw) };
        const form = parsed.form;
        const select = isHeader
            ? `<select class="oauth-${prefix}-form" title="Value form"><option value="literal"${form === 'literal' ? ' selected' : ''}>Literal</option><option value="from_claim"${form === 'from_claim' ? ' selected' : ''}>Claim</option><option value="template"${form === 'template' ? ' selected' : ''}>Template</option></select>`
            : '';
        return `
        <div class="oauth-header-row">
            <input type="text" class="oauth-${prefix}-key" placeholder="${esc(keyPlaceholder)}" value="${esc(k)}" autocomplete="off">
            ${select}
            <input type="text" class="oauth-${prefix}-value" placeholder="${esc(valuePlaceholder)}" value="${esc(parsed.value)}" autocomplete="off">
            <button type="button" class="oauth-${prefix}-remove" data-action="oauth-${prefix}-remove" title="Remove">×</button>
        </div>`;
    }).join('');
    return `
        <div class="oauth-headers-block">
            <div class="oauth-headers-head">
                <label>${esc(title)}</label>
                <button type="button" class="btn-small" data-action="${esc(addAction)}">＋ Add</button>
            </div>
            <div class="oauth-headers-list" data-oauth-role="${esc(role)}">
                ${rows || `<div class="oauth-headers-empty">None</div>`}
            </div>
        </div>`;
}

// Collect key→value rows of one dynamic block into a plain object.
function collectOAuthKV(root, role, prefix) {
    const out = {};
    root.querySelectorAll(`[data-oauth-role="${role}"] .oauth-header-row`).forEach(row => {
        const k = row.querySelector(`.oauth-${prefix}-key`).value.trim();
        const v = row.querySelector(`.oauth-${prefix}-value`).value.trim();
        if (!k) return;
        const formEl = row.querySelector(`.oauth-${prefix}-form`);
        const form = formEl ? formEl.value : 'literal';
        // A literal stays a bare string so hand-written YAML keeps its shape;
        // the other forms are objects because the distinction is meaningful.
        if (form === 'from_claim') out[k] = { from_claim: v };
        else if (form === 'template') out[k] = { template: v };
        else out[k] = v;
    });
    return out;
}

function renderOAuthEditor(auth) {
    const flow = auth.flow || 'auth_code';
    const rows = [];
    rows.push(`
        <div class="oauth-field-row">
            <label class="oauth-field-label">Flow</label>
            <select class="oauth-flow-select" data-oauth-field="flow">
                <option value="auth_code"${flow === 'auth_code' ? ' selected' : ''}>Auth Code + PKCE (loopback)</option>
                <option value="device"${flow === 'device' ? ' selected' : ''}>Device Code (RFC 8628)</option>
            </select>
        </div>`);

    if (flow === 'auth_code') {
        rows.push(oauthFieldRow('discovery_url', 'Discovery URL', auth.discovery_url, 'https://provider/.well-known/openid-configuration', 'url'));
        rows.push(oauthFieldRow('authorization_url', 'Authorization URL', auth.authorization_url, 'https://provider/oauth/authorize', 'url'));
        rows.push(oauthFieldRow('token_url', 'Token URL', auth.token_url, 'https://provider/oauth/token', 'url'));
    } else {
        rows.push(oauthFieldRow('device_auth_url', 'Device Auth URL', auth.device_auth_url, 'https://provider/oauth/device', 'url'));
        rows.push(oauthFieldRow('device_token_url', 'Device Token URL', auth.device_token_url, 'https://provider/oauth/token', 'url'));
        rows.push(oauthFieldRow('device_verify_url', 'Verify URL', auth.device_verify_url, 'https://provider/activate', 'url'));
        rows.push(oauthFieldRow('device_redirect_uri', 'Device Redirect URI', auth.device_redirect_uri, 'optional', 'url'));
        // RFC 8628 standard providers expect form-encoded device requests;
        // ChatGPT's custom endpoints expect JSON (the default).
        const drf = auth.device_request_format || 'json';
        rows.push(`
        <div class="oauth-field-row">
            <label class="oauth-field-label">Device request format</label>
            <select class="oauth-field" data-oauth-field="device_request_format">
                <option value="json"${drf === 'json' ? ' selected' : ''}>JSON (ChatGPT-style)</option>
                <option value="form"${drf === 'form' ? ' selected' : ''}>Form (RFC 8628)</option>
            </select>
        </div>`);
        // Token URL is where the device flow exchanges its authorization code
        // (e.g. ChatGPT/Codex). It is distinct from the device token URL above
        // and is required when the poll returns a code to exchange.
        rows.push(oauthFieldRow('token_url', 'Token URL (code exchange)', auth.token_url, 'https://provider/oauth/token — required to exchange the device code', 'url'));
    }

    rows.push(oauthFieldRow('client_id', 'Client ID', auth.client_id, 'optional for public clients'));
    if (flow === 'auth_code') {
        rows.push(oauthFieldRow('client_secret', 'Client Secret', auth.client_secret, 'confidential clients only — sent as Basic auth on token requests', 'password'));
    }
    rows.push(oauthFieldRow('scopes', 'Scopes', auth.scopes, 'space-separated, optional'));

    if (flow === 'auth_code') {
        // Extra query params appended to the authorize URL (e.g. Codex's
        // codex_cli_simplified_flow=true).
        rows.push(oauthKVBlock('oauth-auth-params', 'auth-param', 'Extra Authorize Params', 'oauth-add-auth-param', 'Param name', 'Value', auth.extra_authorize_params));
    }

    rows.push(`<div class="oauth-policy-fields">
        ${[['request_nonce', 'Request nonce'], ['require_refresh_token', 'Require refresh token'], ['refresh_on_unknown_expiry', 'Refresh on unknown expiry'], ['persist_discovered_endpoints', 'Persist discovered endpoints']].map(([key, label]) => `<label class="checkbox-label oauth-policy-checkbox"><input type="checkbox" data-oauth-policy="${key}"${auth[key] ? ' checked' : ''}> ${label}</label>`).join('')}
        <label class="oauth-field-row"><span class="oauth-field-label">Refresh skew (seconds)</span><input class="oauth-field" type="number" min="0" data-oauth-policy="refresh_skew_secs" value="${Number(auth.refresh_skew_secs || 0)}"></label>
        <label class="oauth-field-row"><span class="oauth-field-label">Default token lifetime (seconds)</span><input class="oauth-field" type="number" min="0" data-oauth-policy="default_token_lifetime_secs" value="${Number(auth.default_token_lifetime_secs || 0)}"></label>
        <label class="oauth-field-row"><span class="oauth-field-label">Allowed endpoint hosts<br>(one per line)</span><textarea class="oauth-field" data-oauth-policy="allowed_endpoint_hosts">${esc((auth.allowed_endpoint_hosts || []).join('\n'))}</textarea></label>
    </div>`);

    return `<details class="detail-advanced oauth-advanced-settings"><summary>Advanced OAuth settings</summary><div class="detail-advanced-content">${rows.join('')}</div></details>`;
}

// Build the complete oauth auth block from the currently-visible OAuth editor
// fields in the detail pane, plus the existing api_key (preserved so a later
// switch back to API-key auth doesn't lose the stored key).
function collectOAuthAuth(root) {
    // Preserve settings hidden by the selected flow, including advanced OAuth policy.
    const auth = Object.assign({}, (_currentDownstream && _currentDownstream.auth) || {}, { type: 'oauth', flow: 'auth_code' });
    root.querySelectorAll('[data-oauth-field]').forEach(el => {
        const key = el.dataset.oauthField;
        if (key === 'flow') { auth.flow = el.value; return; }
        const v = el.value.trim();
        if (v) auth[key] = v;
        else delete auth[key];
    });
    root.querySelectorAll('[data-oauth-policy]').forEach(el => {
        const key = el.dataset.oauthPolicy;
        if (el.type === 'checkbox') auth[key] = el.checked;
        else if (key === 'allowed_endpoint_hosts') auth[key] = el.value.split(/\r?\n/).map(v => v.trim()).filter(Boolean);
        else { const n = Number(el.value); auth[key] = Number.isFinite(n) && n >= 0 ? Math.trunc(n) : 0; }
    });
    if (!auth.flow) auth.flow = 'auth_code';
    // Extra headers
    const headers = collectOAuthKV(root, 'oauth-headers', 'header');
    if (Object.keys(headers).length > 0) auth.extra_headers = headers;
    else delete auth.extra_headers;
    // Extra authorize-URL params (auth_code flow only)
    const authParams = collectOAuthKV(root, 'oauth-auth-params', 'auth-param');
    if (root.querySelector('[data-oauth-role="oauth-auth-params"]')) {
        if (Object.keys(authParams).length > 0) auth.extra_authorize_params = authParams;
        else delete auth.extra_authorize_params;
    }
    // Preserve a previously-saved API key so toggling back to API-key auth
    // does not wipe it.
    if (_currentDownstream && _currentDownstream.auth && _currentDownstream.auth.api_key) {
        auth.api_key = _currentDownstream.auth.api_key;
    }
    return auth;
}


function renderDownstreamDetail(ds) {
    const formats = ds.api_formats || [];
    const advancedOpen = _downstreamAdvancedOpen.get(ds.id) === true;
    const models = ds.output_model_ids || [];
    const auth = ds.auth || { type: 'api_key' };
    const hasKey = !!(auth.api_key && auth.api_key.length > 0);
    const isOAuth = auth.type === 'oauth';
    const oauthState = (window.__oauthStatusCache || {})[ds.id] || null;
    const enabled = ds.is_enabled !== false; // treat a missing field as ON

    document.getElementById('downstreams-detail').innerHTML = `
        <div class="detail-header">
            ${iconHTMLFor(ds)}
            <input type="text" class="detail-edit-name" value="${esc(ds.name)}" placeholder="(unnamed provider)" autocomplete="off">
            <div class="header-actions">
                <label class="ds-toggle" title="${enabled ? 'Provider is ON — click to disable' : 'Provider is OFF — click to enable'}">
                    <input type="checkbox" data-action="toggle-enabled"${enabled ? ' checked' : ''}>
                    <span class="ds-toggle-track"></span>
                </label>
                <button class="detail-header-delete" data-action="delete" title="Delete this provider">🗑</button>
            </div>
        </div>
        <div id="downstream-quota" data-role="quota-host">${quotaSectionHTML(ds)}</div>
        <div class="detail-section">
            <label>API Formats</label>
            <div class="format-checkboxes">
                ${['openai', 'openai_responses', 'anthropic', 'gemini'].map(f => `
                    <label class="format-checkbox"><input type="checkbox" name="format" value="${f}"${formats.includes(f) ? ' checked' : ''}><img class="format-icon icon-${f}" src="icons/${f === 'openai' ? 'openai-completions' : f === 'openai_responses' ? 'openai-responses' : f}.svg" alt="" aria-hidden="true"> ${FORMAT_LABELS[f] || f}</label>
                `).join('')}
            </div>
        </div>
        <div class="detail-section">
            <label>Authentication</label>
            <div class="auth-method-toggle">
                <button type="button" class="auth-method-btn${!isOAuth ? ' active' : ''}" data-action="auth-method" data-method="api_key">API Key</button>
                <button type="button" class="auth-method-btn${isOAuth ? ' active' : ''}" data-action="auth-method" data-method="oauth">OAuth</button>
            </div>
            ${isOAuth
        ? `
            <div class="oauth-panel">
                ${renderOAuthEditor(auth)}
                <div class="oauth-panel-row oauth-actions-row" id="oauth-actions-row">
                    <button type="button" class="btn-small btn-primary" data-action="oauth-connect" ${oauthState && oauthState.status === 'pending' ? 'disabled' : ''}>Connect</button>
                    ${oauthState && (oauthState.connected || oauthState.has_token) ? '<button type="button" class="btn-small" data-action="oauth-disconnect">Disconnect</button>' : ''}
                </div>
                <div class="oauth-status-line" id="oauth-status-line">
                    ${renderOAuthStatusLine(oauthState)}
                </div>
            </div>`
        : `
            <div class="detail-edit-key-wrap">
                <input type="password" class="detail-edit-key" value="" placeholder="${hasKey ? '•••••••••••••••• (saved — type to replace)' : 'sk-…'}" autocomplete="off">
                <button type="button" class="eye-toggle" data-action="toggle-key" title="Reveal / hide the saved key" aria-label="Toggle key visibility">👁</button>
            </div>`}
        </div>
        <div class="detail-section">
            <label>API Host</label>
            <div class="detail-row">
                <input type="url" class="detail-edit-url" value="${esc(ds.base_url || '')}" placeholder="https://api.example.com" autocomplete="off">
            </div>
        </div>
        <details class="detail-advanced" data-role="advanced-settings"${advancedOpen ? ' open' : ''}>
            <summary>Advanced Request Settings</summary>
            <div class="detail-advanced-content">
                <div class="extra-headers-section">
                    ${oauthKVBlock('oauth-headers', 'header', 'Extra Headers', 'oauth-add-header', 'Header name', 'Value', auth.extra_headers)}
                </div>
                <div class="detail-section">
                    <label>Per-format URLs<span class="help-icon" tabindex="0" role="button" aria-label="Help" aria-describedby="help-popover" data-tooltip="Override the base URL for specific API formats. Some providers (e.g. DeepSeek) serve Anthropic requests at a sub-path of their base URL. Leave blank to fall back to the base URL above.">?</span></label>
                    <div class="detail-format-urls">
                        ${renderFormatURLInputs(ds)}
                    </div>
                </div>
                <div class="detail-section">
                    <label>Per-format request paths<span class="help-icon" tabindex="0" role="button" aria-label="Help" aria-describedby="help-popover" data-tooltip="Per-format URL + Path will determine the request's destination. Leave blank to use each API format's default path.">?</span></label>
                    <div class="detail-format-urls">
                        ${renderFormatPathInputs(ds)}
                    </div>
                </div>
            </div>
        </details>
        <div class="detail-section">
            <label class="models-count-label">Models (${models.length})</label>
            <div class="detail-edit-models-actions">
                <button type="button" class="btn-small" data-action="add-model">＋ Add Model</button>
                <button type="button" class="btn-small" data-action="fetch-models">⟳ Fetch Models</button>
            </div>
            ${models.length > 0
                ? '<ul class="detail-models-list">' + models.map(m =>
                    '<li data-model-id="' + esc(m) + '">' + modelIconHTML(m) + '<span class="model-name">' + esc(m) + '</span><button type="button" class="model-id-remove" data-action="remove-model" title="Remove model" aria-label="Remove ' + esc(m) + '">×</button></li>'
                  ).join('') + '</ul>'
                : '<div class="detail-empty-models">No models yet. Click ＋ Add Model or ⟳ Fetch Models.</div>'}
            <div class="detail-edit-add-model-row" data-role="add-model-row" style="display:none;">
                <input type="text" class="add-model-input" placeholder="Type a model ID and press Enter" autocomplete="off">
                <button type="button" class="btn-small btn-primary" data-action="add-model-submit">Add</button>
                <button type="button" class="btn-small" data-action="add-model-cancel">Cancel</button>
            </div>
        </div>`;
    _currentDownstream = ds;
    // ponytail: stale-state guard — after re-render, re-bind the eye reveal flag
    // so the next reveal doesn't get blocked by a leftover `justRevealed` from a
    // prior render.
    _keyRevealed = false;
    if (isOAuth) refreshOAuthStatus(ds.id, { silent: true });
    mountQuotaEditor(ds);
}

// --- OAuth connect flow ---

let _oauthPollTimers = {};

function renderOAuthStatusLine(st) {
    if (!st) return '';
    if (st.connected) {
        // No "token refreshes in ~X min" hint: tokens are refreshed
        // automatically in the background, so the user never has to act, and
        // the access-token expiry (what expires_at reflects) is not a useful
        // signal to surface. Just confirm the connection is live.
        const flowLabel = st.flow === 'device' ? ' via device code' : '';
        return `<span class="oauth-status ok">Connected${flowLabel}</span>`;
    }
    if (st.status === 'pending') {
        return '<span class="oauth-status pending">Waiting for you to complete the login in the other tab…</span>';
    }
    if (st.status === 'failed') {
        return `<span class="oauth-status error">${esc(st.error || 'Login failed — click Connect to retry')}</span>`;
    }
    if (st.needs_login) {
        return '<span class="oauth-status error">Token expired — click Connect to sign in again</span>';
    }
    return '';
}

// Rebuild just the Connect/Disconnect buttons in the detail pane once the
// oauth status is known. renderDownstreamDetail renders the buttons from a
// cache that is empty on first load (the status fetch is async), so the
// Disconnect button is absent until we patch it in here. Only runs when the
// pane is still showing this downstream.
function updateOAuthActionButtons(id, st) {
    if (!_currentDownstream || _currentDownstream.id !== id) return;
    const row = document.getElementById('oauth-actions-row');
    if (!row) return;
    const connected = !!(st && st.connected);
    const hasToken = !!(st && (st.connected || st.has_token));
    const pending = !!(st && st.status === 'pending');
    const connectBtn = row.querySelector('[data-action="oauth-connect"]');
    if (connectBtn) connectBtn.disabled = pending;
    const existing = row.querySelector('[data-action="oauth-disconnect"]');
    if (hasToken && !existing) {
        const b = document.createElement('button');
        b.type = 'button';
        b.className = 'btn-small';
        b.dataset.action = 'oauth-disconnect';
        b.textContent = 'Disconnect';
        row.appendChild(b);
    } else if (!hasToken && existing) {
        existing.remove();
    }
}

async function refreshOAuthStatus(id, opts) {
    const { silent } = opts || {};
    try {
        const st = await api('/downstreams/' + encodeURIComponent(id) + '/oauth-status');
        window.__oauthStatusCache = window.__oauthStatusCache || {};
        window.__oauthStatusCache[id] = st;
        const line = document.getElementById('oauth-status-line');
        if (line) line.innerHTML = renderOAuthStatusLine(st);
        // Drive the device-code modal if it is open for this downstream.
        const deviceModal = document.getElementById('oauth-device-modal');
        if (deviceModal && !deviceModal.classList.contains('hidden') && deviceModal.dataset.dsId === id) {
            const dstat = deviceModal.querySelector('#oauth-device-status');
            if (dstat) dstat.textContent = st.status === 'failed' ? (st.error || 'Login failed') : 'Waiting for authorization…';
            if (st.connected || st.status === 'failed') {
                if (_oauthPollTimers[id]) { clearInterval(_oauthPollTimers[id]); delete _oauthPollTimers[id]; }
                deviceModal.classList.add('hidden');
                if (st.connected) showToast('OAuth connected');
                if (_currentDownstream && _currentDownstream.id === id) {
                    const full = await api('/downstreams/' + encodeURIComponent(id));
                    Object.assign(_currentDownstream, full);
                    refreshDownstreamDetail();
                }
                return st;
            }
        }
        if (st.status !== 'pending' && _oauthPollTimers[id]) {
            clearInterval(_oauthPollTimers[id]);
            delete _oauthPollTimers[id];
            // Re-render so Connect/Disconnect buttons re-enable and the
            // downstream list refreshes.
            if (_currentDownstream && _currentDownstream.id === id) {
                const full = await api('/downstreams/' + encodeURIComponent(id));
                Object.assign(_currentDownstream, full);
                refreshDownstreamDetail();
                if (!silent && st.connected) showToast('OAuth connected');
            }
        }
        updateOAuthActionButtons(id, st);
        return st;
    } catch (err) {
        if (!silent) showToast('Status check failed: ' + err.message);
        return null;
    }
}

async function startOAuthConnect(id) {
    try {
        const info = await api('/downstreams/' + encodeURIComponent(id) + '/oauth/start', {
            method: 'POST',
            body: JSON.stringify({}),
        });
        if (info.authorize_url) {
            // auth_code flow: open the provider's consent page in a new tab;
            // the provider redirects back to our callback which stores the
            // token. Poll status until it lands.
            window.open(info.authorize_url, '_blank');
            showToast('Complete the login in the opened tab');
        } else if (info.user_code) {
            // device flow: show the code modal and poll until authorized.
            showDeviceLoginModal(info.verification_url, info.user_code, id);
        }
        // In both cases: poll the status endpoint until the login settles.
        if (_oauthPollTimers[id]) clearInterval(_oauthPollTimers[id]);
        _oauthPollTimers[id] = setInterval(() => refreshOAuthStatus(id, { silent: true }), 2000);
        refreshOAuthStatus(id, { silent: true });
    } catch (err) {
        showToast('Connect failed: ' + err.message);
    }
}

function showDeviceLoginModal(verifyUrl, userCode, dsId) {
    const modal = document.getElementById('oauth-device-modal');
    if (!modal) return;
    modal.querySelector('.device-verify-url').textContent = verifyUrl || '';
    modal.querySelector('.device-code').textContent = userCode || '';
    modal.dataset.dsId = dsId;
    modal.classList.remove('hidden');
}

async function disconnectOAuth(id) {
    if (!confirm('Disconnect this provider? It will fall back to API-key auth.')) return;
    try {
        await api('/downstreams/' + encodeURIComponent(id) + '/oauth', { method: 'DELETE' });
        if (_oauthPollTimers[id]) { clearInterval(_oauthPollTimers[id]); delete _oauthPollTimers[id]; }
        const full = await api('/downstreams/' + encodeURIComponent(id));
        if (_currentDownstream && _currentDownstream.id === id) Object.assign(_currentDownstream, full);
        showToast('Disconnected');
        refreshDownstreamDetail();
    } catch (err) {
        showToast('Disconnect failed: ' + err.message);
    }
}

// ponytail: one delegated listener replaces per-render attach. Reads the active
// downstream from `_currentDownstream` and dispatches by [data-action].
let _currentDownstream = null;
let _keyRevealed = false;
const _downstreamAdvancedOpen = new Map();

// Helper: re-render the detail pane keeping the same selection.
function refreshDownstreamDetail() {
    if (_currentDownstream) renderDownstreamDetail(_currentDownstream);
}

(async function setupDownstreamsDelegation() {
    const root = document.getElementById('downstreams-detail');
    if (!root) return;

    root.addEventListener('toggle', (e) => {
        const advanced = e.target;
        if (!_currentDownstream || !advanced.matches('details[data-role="advanced-settings"]')) return;
        _downstreamAdvancedOpen.set(_currentDownstream.id, advanced.open);
    }, true);

    // Auto-save text inputs on blur (delegated; works after any re-render).
    root.addEventListener('blur', async (e) => {
        if (!_currentDownstream) return;
        const t = e.target;
        if (t.classList.contains('detail-edit-name')) {
            const newName = t.value.trim();
            if (!newName) { t.value = _currentDownstream.name; showToast('Name cannot be empty'); return; }
            if (newName === _currentDownstream.name) return;
            const prev = _currentDownstream.name;
            await autoSaveDownstreamField(_currentDownstream.id, { name: newName }, (err) => {
                if (err) { t.value = prev; return; }
                _currentDownstream.name = newName;
                const li = document.querySelector('#downstreams-list li[data-id="' + _currentDownstream.id + '"] .ds-name');
                if (li) li.textContent = newName;
            });
        } else if (t.classList.contains('detail-edit-url')) {
            const newUrl = t.value.trim();
            if (!newUrl) { t.value = _currentDownstream.base_url || ''; showToast('Base URL cannot be empty'); return; }
            if (newUrl === (_currentDownstream.base_url || '')) return;
            const prev = _currentDownstream.base_url || '';
            await autoSaveDownstreamField(_currentDownstream.id, { base_url: newUrl }, (err) => {
                if (err) { t.value = prev; return; }
                _currentDownstream.base_url = newUrl;
                // Keep per-format URL placeholders in sync with the fallback URL,
                // so the hint URL updates immediately when API HOST changes
                // (without requiring a page refresh).
                const fallback = newUrl || 'https://api.example.com';
                root.querySelectorAll('input.format-url-input').forEach(inp => {
                    inp.setAttribute('placeholder', fallback);
                });
            });
        } else if (t.classList.contains('format-url-input')) {
            const format = t.dataset.format;
            const newURL = t.value.trim();
            const currentURL = (_currentDownstream.format_urls || {})[format] || '';
            if (newURL === currentURL) return;
            const prev = currentURL;
            // Build the complete map from all visible inputs so a single
            // blur sends every format's current value (replacing the whole
            // map server-side). Empty inputs are omitted, which the API
            // treats as "remove the key" → engine falls back to base_url.
            const urls = {};
            root.querySelectorAll('.format-url-input').forEach(input => {
                const v = input.value.trim();
                if (v) urls[input.dataset.format] = v;
            });
            await autoSaveDownstreamField(_currentDownstream.id, { format_urls: urls }, (err) => {
                if (err) { t.value = prev; return; }
                _currentDownstream.format_urls = urls;
            });
        } else if (t.classList.contains('format-path-input')) {
            const format = t.dataset.format;
            const newPath = t.value.trim();
            const currentPath = (_currentDownstream.format_paths || {})[format] || '';
            if (newPath === currentPath) return;
            const prev = currentPath;
            const paths = {};
            root.querySelectorAll('.format-path-input').forEach(input => {
                const v = input.value.trim();
                if (v) paths[input.dataset.format] = v;
            });
            await autoSaveDownstreamField(_currentDownstream.id, { format_paths: paths }, (err) => {
                if (err) { t.value = prev; return; }
                _currentDownstream.format_paths = paths;
            });
        } else if (t.classList.contains('detail-edit-key')) {
            // ponytail: empty → no-op. typing replaces the saved key on save.
            if (t.value === '') return;
            if (_currentDownstream.dataset && _currentDownstream.dataset.justRevealed === '1') {
                t.dataset.justRevealed = '';
                return;
            }
            const newKey = t.value;
            const auth = Object.assign({}, _currentDownstream.auth, { type: 'api_key', api_key: newKey });
            await autoSaveDownstreamField(_currentDownstream.id, { auth: auth }, (err) => {
                if (err) { t.value = ''; return; }
                if (_currentDownstream.auth) _currentDownstream.auth.api_key = newKey;
                t.value = '';
                t.type = 'password';
                // Update the placeholder immediately (was only refreshed on
                // full re-render, which made a just-saved key look unsaved).
                t.placeholder = '•••••••••••••••• (saved — type to replace)';
                const eye = root.querySelector('[data-action="toggle-key"]');
                if (eye) { eye.classList.remove('shown'); eye.textContent = '👁'; }
                _keyRevealed = false;
            });
            // A new key points at an account the previous reading knows nothing
            // about, and the save just dropped that reading. Read it back now so
            // the allowance matches the key instead of sitting blank until the
            // next background poll. A failure here is not worth a toast: the
            // provider may legitimately report nothing, which the pane already
            // renders as silence.
            await loadQuotas(true);
        } else if (t.closest('.extra-headers-section')) {
            // Declared headers apply to api_key and OAuth alike, so preserve the
            // existing auth type instead of rewriting it to oauth.
            const auth = Object.assign({}, (_currentDownstream && _currentDownstream.auth) || { type: 'api_key' });
            const headers = collectOAuthKV(root, 'oauth-headers', 'header');
            if (Object.keys(headers).length > 0) auth.extra_headers = headers;
            else delete auth.extra_headers;
            await autoSaveDownstreamField(_currentDownstream.id, { auth: auth }, (err) => {
                if (err) return;
                if (_currentDownstream.auth) Object.assign(_currentDownstream.auth, auth);
            });
        } else if (t.hasAttribute('data-oauth-policy') || t.classList.contains('oauth-field') || t.classList.contains('oauth-auth-param-key') || t.classList.contains('oauth-auth-param-value')) {
            // Any other OAuth recipe field: rebuild the whole auth block and save.
            const auth = collectOAuthAuth(root);
            await autoSaveDownstreamField(_currentDownstream.id, { auth: auth }, (err) => {
                if (err) return;
                if (_currentDownstream.auth) Object.assign(_currentDownstream.auth, auth);
            });
        }
    }, true);

    // Enter on text inputs triggers blur (skip form submit).
    root.addEventListener('keydown', (e) => {
        if (e.key !== 'Enter') return;
        const t = e.target;
        if (t.matches('.detail-edit-name, .detail-edit-url, .detail-edit-key, .format-url-input, .format-path-input, .add-model-input, .oauth-field')) {
            e.preventDefault();
            t.blur();
        }
    });

    // Clicks: format checkboxes, model remove, add-model cancel/submit/btn,
    // fetch-models, header delete, eye toggle.
    root.addEventListener('change', async (e) => {
        if (!_currentDownstream) return;
        const t = e.target;
        if (t.matches('[data-oauth-policy]') && t.type === 'checkbox') {
            const auth = collectOAuthAuth(root);
            await autoSaveDownstreamField(_currentDownstream.id, { auth }, (err) => {
                if (!err) _currentDownstream.auth = auth;
            });
            return;
        }
        if (t.matches('.oauth-flow-select')) {
            // Switching flow swaps the endpoint fields. The required URLs for
            // the new flow are not filled in yet, so don't save (the server
            // would 400 on an incomplete recipe) — just re-render locally and
            // let the per-field blur save once the user completes the fields.
            const auth = collectOAuthAuth(root);
            auth.flow = t.value;
            if (_currentDownstream.auth) Object.assign(_currentDownstream.auth, auth);
            refreshDownstreamDetail();
            selectSidebarItem(_currentDownstream.id);
            return;
        }
        if (t.matches('.format-checkboxes input[type="checkbox"]')) {
            const checked = Array.from(root.querySelectorAll('.format-checkboxes input[type="checkbox"]:checked'), c => c.value);
            await autoSaveDownstreamField(_currentDownstream.id, { api_formats: checked }, (err) => {
                if (err) {
                    const target = _currentDownstream.api_formats || [];
                    root.querySelectorAll('.format-checkboxes input[type="checkbox"]').forEach(c => { c.checked = target.includes(c.value); });
                    return;
                }
                // Re-render the detail pane so the per-format URL rows
                // appear/disappear in sync with the checked formats.
                _currentDownstream.api_formats = checked;
                refreshDownstreamDetail();
                selectSidebarItem(_currentDownstream.id);
            });
        }
    });

    root.addEventListener('click', async (e) => {
        if (!_currentDownstream) return;
        const btn = e.target.closest('[data-action]');
        if (!btn) return;
        const action = btn.dataset.action;
        const id = _currentDownstream.id;

        if (action === 'delete') { deleteDownstream(id); return; }
        if (action === 'toggle-enabled') {
            // The native checkbox already flipped its own checked state;
            // `next` mirrors what the user selected.
            const next = btn.checked;
            _currentDownstream.is_enabled = next;
            autoSaveDownstreamField(id, { is_enabled: next }, () => loadDownstreams());
            return;
        }
        if (action === 'auth-method') {
            const method = btn.dataset.method;
            const currentType = (_currentDownstream.auth && _currentDownstream.auth.type) || 'api_key';
            if (method === currentType) return;
            let auth;
            if (method === 'oauth') {
                // Keep the existing recipe if the user toggled off and back on;
                // otherwise show a fresh skeleton to fill in. Not saved yet —
                // the recipe persists once the required fields blur.
                auth = (_currentDownstream.auth && _currentDownstream.auth.type === 'oauth')
                    ? _currentDownstream.auth : { type: 'oauth', flow: 'auth_code' };
            } else {
                // Show the key input; the stored key (if any) is preserved and
                // only saved when the user actually types and blurs.
                auth = { type: 'api_key', api_key: (_currentDownstream.auth || {}).api_key || '' };
            }
            // Re-render locally only. The server receives complete recipes via
            // per-field blur (oauth) or key edit (api_key), never a bare skeleton.
            _currentDownstream.auth = auth;
            refreshDownstreamDetail();
            selectSidebarItem(id);
            return;
        }
        if (action === 'oauth-connect') {
            startOAuthConnect(id);
            return;
        }
        // Dynamic key→value blocks (extra headers / extra authorize params).
        const oauthKV = {
            'oauth-add-header':       { role: 'oauth-headers',      prefix: 'header',     keyPh: 'Header name' },
            'oauth-add-auth-param':   { role: 'oauth-auth-params',  prefix: 'auth-param', keyPh: 'Param name' },
        };
        if (oauthKV[action]) {
            const { role, prefix, keyPh } = oauthKV[action];
            const list = root.querySelector(`[data-oauth-role="${role}"]`);
            if (list) {
                const empty = list.querySelector('.oauth-headers-empty');
                if (empty) empty.remove();
                const row = document.createElement('div');
                row.className = 'oauth-header-row';
                const formSel = role === 'oauth-headers'
                    ? `<select class="oauth-${prefix}-form" title="Value form"><option value="literal" selected>Literal</option><option value="from_claim">Claim</option><option value="template">Template</option></select>`
                    : '';
                row.innerHTML = `<input type="text" class="oauth-${prefix}-key" placeholder="${esc(keyPh)}" autocomplete="off">${formSel}<input type="text" class="oauth-${prefix}-value" placeholder="Value" autocomplete="off"><button type="button" class="oauth-${prefix}-remove" data-action="oauth-${prefix}-remove" title="Remove">×</button>`;
                list.appendChild(row);
                row.querySelector(`.oauth-${prefix}-key`).focus();
            }
            return;
        }
        if (action === 'oauth-header-remove' || action === 'oauth-auth-param-remove') {
            const role = action === 'oauth-header-remove' ? 'oauth-headers' : 'oauth-auth-params';
            // Both blocks use the .oauth-header-row row class; the button's
            // parent is the row.
            const elRow = btn.parentElement;
            if (elRow) {
                elRow.remove();
                const list = root.querySelector(`[data-oauth-role="${role}"]`);
                if (list && !list.querySelector('div')) {
                    list.innerHTML = '<div class="oauth-headers-empty">None</div>';
                }
            }
            // Save after removal — as which block depends on where the removed
            // row lived. The declared-header block applies to both auth types, so
            // rewriting it through the OAuth builder would flip an api_key relay
            // to OAuth.
            let auth;
            if (action === 'oauth-header-remove') {
                auth = Object.assign({}, (_currentDownstream && _currentDownstream.auth) || { type: 'api_key' });
                const headers = collectOAuthKV(root, 'oauth-headers', 'header');
                if (Object.keys(headers).length > 0) auth.extra_headers = headers;
                else delete auth.extra_headers;
            } else {
                auth = collectOAuthAuth(root);
            }
            await autoSaveDownstreamField(id, { auth: auth }, (err) => {
                if (err) return;
                if (_currentDownstream.auth) Object.assign(_currentDownstream.auth, auth);
            });
            return;
        }
        if (action === 'oauth-disconnect') { disconnectOAuth(id); return; }
        if (action === 'fetch-models') { fetchDownstreamModels(id); return; }
        if (action === 'add-model') {
            const row = root.querySelector('[data-role="add-model-row"]');
            const input = root.querySelector('.add-model-input');
            row.style.display = '';
            input.focus();
            return;
        }
        if (action === 'add-model-cancel') {
            const input = root.querySelector('.add-model-input');
            input.value = '';
            root.querySelector('[data-role="add-model-row"]').style.display = 'none';
            return;
        }
        if (action === 'add-model-submit') {
            const input = root.querySelector('.add-model-input');
            const modelId = input.value.trim();
            if (!modelId) { showToast('Type a model ID first'); return; }
            try {
                const updated = await api('/downstreams/' + encodeURIComponent(id) + '/models', {
                    method: 'POST',
                    body: JSON.stringify({ model_id: modelId }),
                });
                _currentDownstream.output_model_ids = updated.output_model_ids || _currentDownstream.output_model_ids;
                refreshDownstreamDetail();
                selectSidebarItem(id);
                showToast('Added ' + modelId);
                // After the add is committed: offer to disambiguate the model if
                // another provider already lists it.
                await ensureSharedModelAliasGroup(modelId, id);
            } catch (err) {
                showToast('Add failed: ' + err.message);
            }
            return;
        }
        if (action === 'toggle-key') {
            const keyInput = root.querySelector('.detail-edit-key');
            if (_keyRevealed) {
                keyInput.type = 'password';
                btn.classList.remove('shown');
                btn.textContent = '👁';
                keyInput.value = '';
                keyInput.dataset.justRevealed = '';
                _keyRevealed = false;
                return;
            }
            if (!(_currentDownstream.auth && _currentDownstream.auth.api_key)) {
                showToast('No API key set yet — type one to add');
                keyInput.focus();
                return;
            }
            btn.disabled = true;
            const realKey = await revealApiKey(id);
            btn.disabled = false;
            if (!realKey) return;
            keyInput.dataset.justRevealed = '1';
            keyInput.type = 'text';
            keyInput.value = realKey;
            btn.classList.add('shown');
            btn.textContent = '🙈';
            _keyRevealed = true;
            return;
        }
        if (action === 'remove-model') {
            const li = btn.closest('li[data-model-id]');
            const modelId = li && li.dataset.modelId;
            if (!modelId) return;
            try {
                await api('/downstreams/' + encodeURIComponent(id) + '/models/' + encodeURIComponent(modelId), { method: 'DELETE' });
                _currentDownstream.output_model_ids = (_currentDownstream.output_model_ids || []).filter(m => m !== modelId);
                // ponytail: re-render is the simplest path to keep the empty-state
                // markup and the count label in sync with the new array length.
                refreshDownstreamDetail();
                showToast('Removed ' + modelId);
            } catch (err) {
                showToast('Delete failed: ' + err.message);
            }
            return;
        }
    });
})();

/**
 * Patch one or more fields on the downstream and PUT. On success, fires
 * the optional callback (for local-state updates like re-rendering sidebar text).
 */
async function autoSaveDownstreamField(id, patch, cb) {
    try {
        const updated = await api('/downstreams/' + encodeURIComponent(id), {
            method: 'PUT',
            body: JSON.stringify(patch),
        });
        showToast('Saved');
        if (cb) cb(null, updated);
    } catch (err) {
        showToast('Save failed: ' + err.message);
        if (cb) cb(err);
    }
}

async function revealApiKey(id) {
    try {
        const full = await api('/downstreams/' + encodeURIComponent(id) + '?reveal=1');
        return (full.auth && full.auth.api_key) || '';
    } catch (err) {
        showToast('Reveal failed: ' + err.message);
        return '';
    }
}

// ponytail: navigator.clipboard.writeText is universally available in modern
// browsers; the execCommand fallback path adds 20 lines for a vanishing niche.
async function copyText(text, msg) {
    if (!text) return;
    try {
        await navigator.clipboard.writeText(text);
        showToast(msg || 'Copied');
    } catch {
        showToast('Copy failed');
    }
}

let _toastTimer = null;
function showToast(msg) {
    let el = document.getElementById('app-toast');
    if (!el) {
        el = document.createElement('div');
        el.id = 'app-toast';
        el.className = 'toast';
        document.body.appendChild(el);
    }
    el.textContent = msg;
    el.classList.add('visible');
    if (_toastTimer) clearTimeout(_toastTimer);
    _toastTimer = setTimeout(() => el.classList.remove('visible'), 1800);
}

/**
 * Fetch the upstream provider's model list and show the picker popup.
 * Uses POST /api/downstreams/{id}/fetch-models (the ID variant) so the server
 * can use the saved API key server-side. The ID variant has been refactored
 * to NOT auto-append — it returns {"model_ids":[...]} without persisting.
 * The popup's "＋ Add" buttons commit individually via
 * POST /api/downstreams/{id}/models. Closing the popup leaves the DB
 * unchanged for any models the user did not explicitly add.
 */
async function fetchDownstreamModels(id) {
    const btn = document.querySelector('#downstreams-detail [data-action="fetch-models"]');
    const origText = btn ? btn.textContent : '⟳ Fetch Models';
    if (btn) { btn.textContent = 'Fetching…'; btn.disabled = true; }
    try {
        const resp = await api('/downstreams/' + encodeURIComponent(id) + '/fetch-models', {
            method: 'POST',
        });
        const modelIds = resp.model_ids || resp.output_model_ids || [];
        showFetchModelsPopup(id, modelIds);
    } catch (err) {
        let msg = err.message || String(err);
        if (msg.startsWith('fetch failed: ')) {
            msg = msg.substring('fetch failed: '.length);
        }
        showToast('Fetch failed: ' + msg);
    } finally {
        if (btn) { btn.textContent = origText; btn.disabled = false; }
    }
}

/**
 * Show the fetch-models picker. Each "+ Add" commits IMMEDIATELY via
 * POST /api/downstreams/{id}/models and re-renders the detail pane so the
 * new chip appears right away. Closing the popup (× or background) commits
 * nothing further.
 */
function showFetchModelsPopup(dsId, modelIds) {
    const list = document.getElementById('fetch-models-list');
    list.innerHTML = '';

    // Collect existing model IDs from the cached downstream
    const ds = (cachedDownstreams || []).find(d => d.id === dsId);
    const existingIds = new Set(ds ? (ds.output_model_ids || []) : []);

    if (modelIds.length === 0) {
        list.innerHTML = '<div style="padding:1rem;text-align:center;color:var(--text-muted);">No models returned by the provider.</div>';
        document.getElementById('fetch-models-modal').classList.remove('hidden');
        return;
    }

    modelIds.forEach(function (m) {
        const row = document.createElement('div');
        row.className = 'fetch-model-row';

        const name = document.createElement('span');
        name.className = 'fetch-model-name';
        name.innerHTML = modelIconHTML(m) + esc(m);
        row.appendChild(name);

        const addBtn = document.createElement('button');
        addBtn.className = 'fetch-model-add';

        function setAddedUI() {
            addBtn.textContent = 'Added';
            addBtn.classList.add('added');
            addBtn.disabled = true;
        }
        function setNotAddedUI() {
            addBtn.textContent = '+ Add';
            addBtn.classList.remove('added');
            addBtn.disabled = false;
        }

        if (existingIds.has(m)) {
            setAddedUI();
        } else {
            setNotAddedUI();
            addBtn.onclick = async function () {
                addBtn.disabled = true;
                addBtn.textContent = '…';
                try {
                    const updated = await api('/downstreams/' + encodeURIComponent(dsId) + '/models', {
                        method: 'POST',
                        body: JSON.stringify({ model_id: m }),
                    });
                    // Update local cache + ds reference so re-opening the popup
                    // shows the new model as "Added".
                    if (ds && updated && updated.output_model_ids) {
                        ds.output_model_ids = updated.output_model_ids;
                    }
                    const cached = (cachedDownstreams || []).find(d => d.id === dsId);
                    if (cached && updated && updated.output_model_ids) {
                        cached.output_model_ids = updated.output_model_ids;
                    }
                    setAddedUI();
                    // Reflect the new chip in the detail pane if it's still selected.
                    // NOTE: _currentDownstream may be a DIFFERENT object than the
                    // cache entry — loadAliasGroups / fetchDownstreams / etc.
                    // replace cachedDownstreams with fresh arrays at startup, so
                    // _currentDownstream can point at an older copy. Sync it
                    // explicitly from the server response before re-rendering.
                    if (_currentDownstream && _currentDownstream.id === dsId) {
                        _currentDownstream.output_model_ids = (updated && updated.output_model_ids) || (_currentDownstream.output_model_ids || []);
                        renderDownstreamDetail(_currentDownstream);
                        selectSidebarItem(dsId);
                    }
                    // Last, and inside this try: the add already succeeded, and
                    // ensureSharedModelAliasGroup never throws.
                    await ensureSharedModelAliasGroup(m, dsId);
                } catch (err) {
                    setNotAddedUI();
                    showToast('Add failed: ' + err.message);
                }
            };
        }

        row.appendChild(addBtn);
        list.appendChild(row);
    });

    document.getElementById('fetch-models-modal').classList.remove('hidden');
}

// Also close the fetch popup when clicking outside it (handled by .modal background click)

async function deleteDownstream(id) {
    if (!confirm('Delete this provider?')) return;
    try {
        await api('/downstreams/' + id, { method: 'DELETE' });
        loadDownstreams();
    } catch (err) {
        alert(err.message);
    }
}

/**
 * Offer to disambiguate a model ID that several providers list.
 *
 * When two providers claim the same model, which one answers depends on
 * provider creation order (with same-second ties resolved arbitrarily), so the
 * winner is not something the user chose. A non-regex alias group named after
 * the model is resolved before the providers' own model claims, so its active
 * option — visible and switchable in the Aliases tab — decides instead.
 *
 * Two prompts, because there are two ways to become ambiguous:
 *   - No group yet: offer to create one listing every provider.
 *   - Group exists but does not list a provider claiming the model: that
 *     provider would be shadowed with no trace, so offer to add it as an
 *     option. This is the common case when a provider starts offering a model
 *     after the group was built.
 *
 * Called right after a model is added to a provider. It deliberately never
 * throws: the model add has already succeeded by then, and the fetch-models
 * popup's caller would otherwise undo its "Added" state over an unrelated
 * failure. Failures here are a toast.
 */
async function ensureSharedModelAliasGroup(modelId, dsId) {
    try {
        // Cache-bust: the add just changed both lists, and a stale cached GET
        // would report the model as unique (or miss a group made moments ago).
        const bust = '?v=' + Date.now();
        const downstreams = await api('/downstreams' + bust);
        // Every provider that claims the model, not just the others: this
        // provider may itself be the one missing from an existing group.
        const claimants = (downstreams || []).filter(d =>
            (d.output_model_ids || []).includes(modelId));
        if (!claimants.some(d => d.id !== dsId)) return;

        const byId = new Map(claimants.map(d => [d.id, d]));
        const label = d => '"' + d.name + '"' + (d.is_enabled === false ? ' (disabled)' : '');

        const groups = await api('/aliases' + bust);
        const group = (groups || []).find(g => g.input_model_id === modelId);
        // Regex groups are deliberate user structure; the server leaves them
        // alone, so do not offer to edit one.
        if (group && group.is_regex) return;

        let message;
        if (group) {
            const listed = new Set((group.options || []).map(o => o.downstream_id));
            const missing = claimants.filter(d => !listed.has(d.id));
            if (missing.length === 0) return;
            message =
                missing.map(label).join(', ') + ' also provides "' + modelId + '",\n' +
                'but the alias group "' + modelId + '" does not include it yet —\n' +
                'so its copy of the model would never be used.\n\n' +
                'Add it as an option to the group?\n' +
                'The provider that answers today stays active; switch any time in the Aliases tab.';
        } else {
            const others = claimants.filter(d => d.id !== dsId);
            message =
                '"' + modelId + '" is also provided by ' + others.map(label).join(', ') + '.\n\n' +
                'Create an alias group "' + modelId + '" so routing is explicit?\n' +
                'The provider that answers today stays active; switch it any time in the Aliases tab.';
        }
        if (!confirm(message)) return;

        const result = await api('/downstreams/' + encodeURIComponent(dsId) + '/models/alias-group', {
            method: 'POST',
            body: JSON.stringify({ model_id: modelId }),
        });
        if (!result) return;
        if (result.status === 'created') {
            loadAliasGroups();
            showToast('Created alias group ' + modelId);
        } else if (result.status === 'extended') {
            loadAliasGroups();
            showToast('Added to alias group ' + modelId);
        }
    } catch (err) {
        showToast('Alias group not updated: ' + err.message);
    }
}

document.getElementById('btn-add-downstream').addEventListener('click', () => createNewDownstream());
document.getElementById('downstreams-search').addEventListener('input', () => {
    // Re-render the sidebar using the cached list, filtered by the search box.
    if (cachedDownstreams) renderDownstreamSidebar(cachedDownstreams);
});

/**
 * Create a new empty downstream in the DB, switch to it in the detail pane,
 * and let the user fill in the fields inline.
 */
async function createNewDownstream() {
    try {
        // Backend rejects empty name/base_url, so seed placeholders the user must replace
        // before blur-save can run.
        const ds = await api('/downstreams', {
            method: 'POST',
            body: JSON.stringify({
                name: 'New Provider',
                base_url: 'https://',
                auth: { type: 'api_key', api_key: '' },
                api_formats: [],
                output_model_ids: [],
                format_urls: {},
                format_paths: {},
            }),
        });
        // Refresh the list and switch the selection to the new one.
        const list = await api('/downstreams');
        cachedDownstreams = list;
        _currentDownstreamId = ds.id;
        renderDownstreamSidebar(list);
        selectSidebarItem(ds.id);
        renderDownstreamDetail(ds);
        // Focus the name input and select all so the user can type to replace.
        const nameInput = document.querySelector('.detail-edit-name');
        if (nameInput) { nameInput.focus(); nameInput.select(); }
    } catch (err) {
        showToast('Create failed: ' + err.message);
    }
}

// ---- Plugins ----
async function loadPlugins() {
    const tbody = document.getElementById('package-management-body');
    try {
        const plugins = (await api('/plugins')).slice().sort((a, b) => a.id.localeCompare(b.id));
        const packages = await api('/plugin-packages');
        renderPackageManagement(packages);
        cachedPlugins = plugins;
    } catch (err) {
        tbody.innerHTML = `<tr><td colspan="4" class="loading">Unable to load plugins: ${esc(err.message)}</td></tr>`;
    }
}

function renderPackageManagement(packages) {
    const body = document.getElementById('package-management-body'); if (!body) return;
    body.replaceChildren();

    // A package that a provider recipe installed belongs to that provider, not to
    // a rule. Splitting it out keeps the rule plugin list to what the user can
    // actually add to a pipeline. Both tables are built by the same row renderer:
    // the columns and their behaviour are identical, only the source differs.
    const userPackages = packages.filter(p => !isManagedPackage(p));
    const managedPackages = packages.filter(isManagedPackage);
    renderManagedPackages(managedPackages);

    if (!userPackages.length) {
        const row = document.createElement('tr'); const cell = document.createElement('td');
        cell.colSpan = 4; cell.className = 'loading';
        cell.textContent = managedPackages.length
            ? 'No user-installed plugins. The provider-managed ones are listed below.'
            : 'No plugins installed.';
        row.appendChild(cell); body.appendChild(row);
    }
    for (const p of userPackages) body.appendChild(packageRow(p, { managed: false }));
}

// packageRow builds one plugin row. managed rows are owned by a provider, so their
// enabled state and deletion belong to that provider — the switch and the delete
// button are shown in the same place but inert, with the reason in the tooltip.
function packageRow(p, opts) {
    const managed = !!(opts && opts.managed);
    const row = document.createElement('tr');

    const identity = document.createElement('td');
    const name = document.createElement('strong'); name.textContent = `${p.id}@${p.version}`;
    identity.appendChild(name);
    if (managed && (p.managed_by || []).length) {
        const via = document.createElement('div'); via.className = 'package-managed-by';
        via.textContent = 'via ' + p.managed_by.join(', ');
        identity.appendChild(via);
    }
    row.appendChild(identity);

    const description = document.createElement('td');
    description.textContent = p.description || 'No description';
    if (!p.compatible || !p.executable) {
        const unavailable = document.createElement('div'); unavailable.className = 'package-unavailable';
        unavailable.textContent = 'Unavailable'; description.appendChild(unavailable);
    }
    row.appendChild(description);

    const enabledCell = document.createElement('td');
    const toggle = document.createElement('label'); toggle.className = 'ds-toggle rule-toggle';
    const checkbox = document.createElement('input'); checkbox.type = 'checkbox';
    checkbox.checked = managed ? !!p.active : !!p.active;
    checkbox.setAttribute('aria-label', `Enable ${p.id}@${p.version}`);
    const track = document.createElement('span'); track.className = 'ds-toggle-track';
    if (managed) {
        checkbox.disabled = true;
        toggle.classList.add('is-managed');
        toggle.title = 'Enabled by the provider that installed it. Remove the provider to remove the plugin.';
    } else {
        toggle.title = p.active ? 'Plugin is enabled — click to disable' : 'Plugin is disabled — click to enable';
        checkbox.addEventListener('change', async () => {
            checkbox.disabled = true;
            try { await api('/plugin-packages/enabled', {method:'POST', body:JSON.stringify({id:p.id, version:p.version, enabled:checkbox.checked})}); await loadPlugins(); }
            catch (error) { checkbox.checked = !checkbox.checked; document.getElementById('package-management-status').textContent = 'Could not update plugin.'; checkbox.disabled = false; }
        });
    }
    toggle.append(checkbox, track); enabledCell.appendChild(toggle); row.appendChild(enabledCell);

    const actions = document.createElement('td');
    const remove = document.createElement('button'); remove.type = 'button'; remove.className = 'btn-danger'; remove.textContent = 'Delete';
    if (managed) {
        remove.disabled = true;
        remove.title = 'Installed by a provider. Removing the provider removes the plugin.';
    } else {
        remove.addEventListener('click', async () => {
            if (!confirm(`Delete ${p.id}@${p.version}?`)) return;
            remove.disabled = true;
            try { await api('/plugin-packages/delete', {method:'POST', body:JSON.stringify({id:p.id, version:p.version})}); document.getElementById('package-management-status').textContent = 'Plugin deleted.'; await loadPlugins(); }
            catch (error) { document.getElementById('package-management-status').textContent = 'Could not delete plugin.'; remove.disabled = false; }
        });
    }
    actions.appendChild(remove); row.appendChild(actions);
    return row;
}

// isManagedPackage reports whether a provider recipe installed this package.
function isManagedPackage(p) {
    return !!(p && Array.isArray(p.managed_by) && p.managed_by.length > 0);
}

// renderManagedPackages fills the collapsible "Tresor managed plugins" block. It is
// hidden entirely when nothing is managed, so a user who never installed a provider
// never sees an empty section.
function renderManagedPackages(packages) {
    const block = document.getElementById('tresor-managed-plugins');
    const body = document.getElementById('managed-packages-body');
    const count = document.getElementById('tresor-managed-count');
    if (!block || !body) return;
    block.hidden = packages.length === 0;
    if (count) count.textContent = packages.length ? ` (${packages.length})` : '';
    body.replaceChildren();
    if (!packages.length) return;
    for (const p of packages) body.appendChild(packageRow(p, { managed: true }));
}

document.querySelectorAll('.package-source-btn').forEach(button => button.addEventListener('click', () => {
    const isFile = button.dataset.source === 'file';
    document.querySelectorAll('.package-source-btn').forEach(tab => { const selected = tab === button; tab.classList.toggle('active', selected); tab.setAttribute('aria-selected', String(selected)); });
    const filePanel = document.getElementById('package-file-panel');
    const urlPanel = document.getElementById('package-url-panel');
    filePanel.hidden = !isFile; filePanel.classList.toggle('hidden', !isFile);
    urlPanel.hidden = isFile; urlPanel.classList.toggle('hidden', isFile);
}));
document.getElementById('package-remote-form').addEventListener('submit', async event => {
    event.preventDefault(); const form = event.currentTarget; const button = form.querySelector('button');
    const input = {url:document.getElementById('package-url').value.trim()};
    const status = document.getElementById('package-management-status');
    if (!confirm('Install code only from a source you trust.\nDo you want to proceed?\n' + input.url)) return;
    button.disabled = true; status.textContent = 'Downloading and installing...';
    try { await api('/plugin-packages/install-remote', {method:'POST',body:JSON.stringify(input)}); status.textContent = 'Installed.'; await loadPlugins(); } catch(error) { status.textContent = error.message; } finally { button.disabled = false; }
});

// Local bundles use the same raw JSON envelope emitted by `plugin pack`.
// Never parse/re-encode it here: duplicate-key detection belongs to StrictJSON.
const pluginDropZone = document.getElementById('plugin-drop-zone');
const pluginBundleFile = document.getElementById('plugin-bundle-file');
const pluginBundleChoose = document.getElementById('plugin-bundle-choose');
let pluginInstallBusy = false;
async function installLocalBundle(files) {
    if (pluginInstallBusy) return;
    const status = document.getElementById('package-management-status');
    if (files.length !== 1) { status.textContent = 'Choose exactly one plugin JSON bundle.'; return; }
    const file = files[0];
    if (!file.name.toLowerCase().endsWith('.json')) { status.textContent = 'Choose a .json bundle produced by plugin pack, not a ZIP or source file.'; return; }
    if (!file.size || file.size > 8 * 1024 * 1024) { status.textContent = 'Bundle must be non-empty and no larger than 8 MiB.'; return; }
    if (!confirm(`Install code from ${file.name} only if you trust its source. Installation enables it for rules and authorizes its declared capabilities. Configure parameters separately in each rule step.`)) return;
    pluginInstallBusy = true; pluginBundleChoose.disabled = true; pluginDropZone.setAttribute('aria-busy', 'true');
    status.textContent = 'Installing local bundle...';
    try {
        await api('/plugin-packages/install', { method: 'POST', body: await file.text() });
        status.textContent = 'Installed.';
        await loadPlugins();
    } catch (error) { status.textContent = error.message; }
    finally { pluginInstallBusy = false; pluginBundleChoose.disabled = false; pluginDropZone.removeAttribute('aria-busy'); pluginBundleFile.value = ''; }
}
pluginBundleChoose.addEventListener('click', () => pluginBundleFile.click());
pluginBundleFile.addEventListener('change', async () => {
    try { await installLocalBundle(Array.from(pluginBundleFile.files)); }
    finally { pluginBundleFile.value = ''; }
});
let pluginDragDepth = 0;
pluginDropZone.addEventListener('dragenter', event => { event.preventDefault(); pluginDragDepth++; pluginDropZone.classList.add('drag-over'); });
pluginDropZone.addEventListener('dragover', event => { event.preventDefault(); event.dataTransfer.dropEffect = pluginInstallBusy ? 'none' : 'copy'; });
pluginDropZone.addEventListener('dragleave', event => { event.preventDefault(); if (--pluginDragDepth <= 0) { pluginDragDepth = 0; pluginDropZone.classList.remove('drag-over'); } });
pluginDropZone.addEventListener('drop', event => {
    event.preventDefault(); pluginDragDepth = 0; pluginDropZone.classList.remove('drag-over');
    installLocalBundle(Array.from(event.dataTransfer.files));
});
// Prevent accidental file navigation outside the explicit drop target.
document.addEventListener('dragover', event => { if (event.dataTransfer.types.includes('Files')) event.preventDefault(); });
document.addEventListener('drop', event => { if (event.dataTransfer.types.includes('Files')) event.preventDefault(); });

// ---- Modal close handlers ----
function onModalHidden(modal) {
    if (!modal) return;
    if (modal.id === 'fetch-models-modal') {
        // After closing the fetch-models popup, refresh any open alias
        // modals so their model pickers reflect the freshly-added model
        // IDs. Without this, the alias user has to reload the page.
        loadDownstreamsForAliasSelect().then(refreshOpenAliasModals);
    } else if (modal.id === 'oauth-device-modal') {
        // User dismissed the device-code modal — stop polling this login.
        const dsId = modal.dataset.dsId;
        if (dsId && _oauthPollTimers[dsId]) {
            clearInterval(_oauthPollTimers[dsId]);
            delete _oauthPollTimers[dsId];
        }
    } else if (modal.id === 'alias-modal' || modal.id === 'new-group-modal') {
        // Drop tracking entries for this modal so we don't refresh a
        // closed dialog. Collect first to avoid mutating-while-iterating.
        const toRemove = [];
        for (const state of _openAliasModals) {
            if (state.modalId === modal.id) toRemove.push(state);
        }
        for (const state of toRemove) _openAliasModals.delete(state);
    }
}

document.querySelectorAll('.modal .close').forEach(btn => {
    btn.addEventListener('click', () => {
        const modal = btn.closest('.modal');
        cleanupModal(modal);
        onModalHidden(modal);
        modal.classList.add('hidden');
    });
});

// Close modal on background click
document.querySelectorAll('.modal').forEach(m => {
    m.addEventListener('click', (e) => {
        if (e.target === m) {
            cleanupModal(m);
            onModalHidden(m);
            m.classList.add('hidden');
        }
    });
});

/**
 * Clean up dynamic event listeners attached when opening a modal.
 * ponytail: cleanupModal kept for forward-compat — currently no modal sets
 * modal._fetchListeners; this returns nothing in the present code.
 */
function cleanupModal(modal) {
    const l = modal._fetchListeners;
    if (!l) return;
    if (l.url && l.handler) l.url.removeEventListener('input', l.handler);
    if (l.key && l.handler) l.key.removeEventListener('input', l.handler);
    delete modal._fetchListeners;
}

// ---- Utility ----
function esc(s) {
    if (s == null) return '';
    // ponytail: 5 chars of escape-mapping is enough; newlines never carry data.
    return String(s).replace(/[&<>"']/g, c => ({'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;'}[c]));
}

// ---- Help Tooltip Texts ----
const tooltipTexts = {
    'alias.regex_badge': "This group uses a regex pattern — matches any incoming model name the regex accepts. (e.g., claude-opus.* matches both claude-opus-4-7 and claude-opus-4-8)",
    'inspect.llm_order_anthropic': "Display order follows the Anthropic cache prefix hierarchy (tools → system → messages), which is the order the model actually consumes the prompt. The raw JSON key order may differ. See https://platform.claude.com/docs/en/agents-and-tools/tool-use/tool-use-with-prompt-caching",
    'inspect.llm_order_chat_completions': "Display order follows the LLM's prompt-processing order (tools → system → messages). Chat Completions itself doesn't document an order — we follow the convention used by major chat templates (e.g. Llama 3, Qwen): the system-role message is hoisted out of `messages[]` into a system block, tools are injected at the top of that block, and the remaining messages render in array order. The raw JSON key order may differ.",
    'inspect.llm_order_gemini': "Display order follows Google's request-example convention (systemInstruction → tools → contents). Gemini itself does not document an explicit cache hierarchy, but the official request examples (e.g. the function_calling.sh shell snippet on https://ai.google.dev/api/generate-content) consistently use this top-level key order. The raw JSON key order may differ.",
    'inspect.llm_order_responses': "Display order follows the OpenAI Responses server-injected prefix (tools → instructions → input[]), which is the order the model actually consumes the prompt. The raw JSON key order may differ. See https://openai.com/index/unrolling-the-codex-agent-loop/",
};

function makeHelpIcon(tooltip) {
    const icon = document.createElement('span');
    icon.className = 'help-icon';
    icon.tabIndex = 0;
    icon.setAttribute('role', 'button');
    icon.setAttribute('aria-label', 'Help');
    icon.setAttribute('aria-describedby', 'help-popover');
    icon.dataset.tooltip = tooltip;
    icon.textContent = '?';
    return icon;
}

(function setupHelpPopover() {
    const popover = document.createElement('div');
    popover.id = 'help-popover';
    popover.setAttribute('role', 'tooltip');
    document.body.appendChild(popover);

    let activeIcon = null;
    let pinned = false;

    function place(icon) {
        const r = icon.getBoundingClientRect();
        popover.textContent = icon.dataset.tooltip;
        popover.classList.remove('anchor-right', 'anchor-above');
        popover.style.top = '0px';
        popover.style.left = '0px';

        requestAnimationFrame(() => {
            const pr = popover.getBoundingClientRect();
            let top = r.bottom + window.scrollY + 6;
            let left = r.left + window.scrollX;

            if (r.left + pr.width > window.innerWidth - 8) {
                left = r.right + window.scrollX - pr.width;
                popover.classList.add('anchor-right');
            }
            if (r.bottom + pr.height > window.innerHeight - 8) {
                top = r.top + window.scrollY - pr.height - 6;
                left = r.left + window.scrollX + r.width / 2 - pr.width / 2;
                popover.classList.add('anchor-above');
            }
            popover.style.top = top + 'px';
            popover.style.left = left + 'px';
        });
    }

    function show(icon) {
        activeIcon = icon;
        place(icon);
        popover.classList.add('visible');
    }
    function hide() {
        if (pinned) return;
        activeIcon = null;
        popover.classList.remove('visible');
    }

    document.addEventListener('mouseenter', e => {
        const icon = e.target.closest && e.target.closest('.help-icon');
        if (icon) { pinned = false; show(icon); }
    }, true);
    document.addEventListener('mouseleave', e => {
        const icon = e.target.closest && e.target.closest('.help-icon');
        if (icon) hide();
    }, true);
    document.addEventListener('focusin', e => {
        const icon = e.target.closest && e.target.closest('.help-icon');
        if (icon) { pinned = false; show(icon); }
    });
    document.addEventListener('focusout', e => {
        const icon = e.target.closest && e.target.closest('.help-icon');
        if (icon) hide();
    });
    document.addEventListener('click', e => {
        const icon = e.target.closest && e.target.closest('.help-icon');
        if (icon) {
            e.preventDefault();
            if (pinned && activeIcon === icon) {
                pinned = false; hide();
            } else {
                pinned = true; show(icon);
            }
            return;
        }
        if (pinned) { pinned = false; hide(); }
    });
    document.addEventListener('keydown', e => {
        if (e.key === 'Escape' && (pinned || popover.classList.contains('visible'))) {
            pinned = false;
            hide();
            if (activeIcon) activeIcon.focus();
        }
    });
    window.addEventListener('scroll', () => { if (!pinned) hide(); }, true);
    window.addEventListener('resize', hide);
})();

// Event delegation for rule table buttons (replaces inline onclick)
document.getElementById('rules-body').addEventListener('click', function (e) {
    const el = e.target.closest('[data-action]');
    if (!el) return;
    const action = el.dataset.action;
    const id = el.dataset.id;
    if (action === 'edit-rule') editRule(id);
    else if (action === 'toggle-rule') toggleRule(id, el.checked);
    else if (action === 'delete-rule') deleteRule(id);
});

// Downstream row edit/delete is now wired directly in renderDownstreamDetail()
// (see above). The old #downstreams-body table delegate is gone with the
// table layout — the new layout puts the actions in the detail pane.

function shortPipeline(config) {
    try {
        const steps = JSON.parse(config || '[]');
        if (!steps.length) return '(no pipeline)';
        return steps.map(s => s.plugin_id).join(' → ');
    } catch {
        return '(invalid)';
    }
}

// ---- Aliases ----

/**
 * Fetch the downstream list used by alias-tab <select>s.
 *
 * Always hits the API — alias modals must reflect the latest
 * output_model_ids added via the Providers tab's "Fetch Models" popup
 * (e.g. a freshly added model should appear in the tag picker the next
 * time the alias option modal is opened).
 */
async function loadDownstreamsForAliasSelect() {
    try {
        cachedDownstreams = await api('/downstreams');
    } catch {
        cachedDownstreams = cachedDownstreams || [];
    }
    return cachedDownstreams;
}

/**
 * Track currently-open alias modals so external actions (e.g. closing the
 * fetch-models popup after adding new models) can refresh their pickers.
 * Each entry: { modalId, downstreamId, outputContainerId, excludeModels }
 * (excludeModels is captured at open time and re-applied on refresh).
 */
const _openAliasModals = new Set();

/**
 * Refresh any open alias modals: re-populate the downstream <select> and
 * model tag picker so newly-added models (e.g. just added via the
 * Providers tab's "Fetch Models" popup) appear immediately.
 */
function refreshOpenAliasModals() {
    for (const state of _openAliasModals) {
        const modal = document.getElementById(state.modalId);
        if (!modal || modal.classList.contains('hidden')) {
            _openAliasModals.delete(state);
            continue;
        }
        const selectEl = modal.querySelector('select[id$="-downstream"]');
        if (selectEl) {
            populateDownstreamSelect(selectEl);
            // Preserve the user's current selection if still valid
            if (state.downstreamId && Array.from(selectEl.options).some(o => o.value === state.downstreamId)) {
                selectEl.value = state.downstreamId;
            } else {
                state.downstreamId = selectEl.value || null;
            }
        }
        const outputContainer = modal.querySelector('.model-multi-select');
        if (outputContainer && state.downstreamId) {
            populateOutputModelSelect(outputContainer, state.downstreamId, state.excludeModels);
        }
    }
}

// Populate downstream <select> elements from cache
function populateDownstreamSelect(selectEl) {
    const ds = cachedDownstreams || [];
    selectEl.innerHTML = '<option value="">— Select —</option>' +
        ds.map(d => `<option value="${esc(d.id)}">${esc(d.name)}</option>`).join('');
}

/**
 * Load and render alias groups from the API.
 */
let closeAliasRouteMenu = null;
let aliasRouteMenuId = 0;

/**
 * Build a lightweight select — a button plus a listbox — styled like the alias
 * routing picker. Used wherever a plain <select> would look out of place next to
 * the rest of the UI: the alias routing mode and the catalog's Type field.
 *
 * A native <select> is deliberately not used: its popup is drawn by the OS and
 * cannot be themed, so beside a styled trigger it reads as a different widget.
 *
 * options  [{value, label}]
 * onPick   called with the chosen value. The trigger is not updated here, because
 *          callers re-render from their own state, and a component that guessed
 *          would show a value the server never accepted.
 */
function createDropdown(options, current, onPick, ariaLabel) {
    const picker = document.createElement('div');
    picker.className = 'alias-route-picker';
    const trigger = document.createElement('button');
    trigger.type = 'button';
    trigger.className = 'alias-route-trigger';
    const currentLabel = (options.find(o => o.value === current) || options[0] || {}).label || '';
    trigger.textContent = currentLabel;
    trigger.setAttribute('aria-label', ariaLabel ? `${ariaLabel}: ${currentLabel}` : currentLabel);
    trigger.setAttribute('aria-haspopup', 'listbox');
    trigger.setAttribute('aria-expanded', 'false');

    const menu = document.createElement('div');
    menu.className = 'alias-route-menu';
    menu.id = `dropdown-menu-${++aliasRouteMenuId}`;
    menu.hidden = true;
    menu.setAttribute('role', 'listbox');
    if (ariaLabel) menu.setAttribute('aria-label', ariaLabel);
    trigger.setAttribute('aria-controls', menu.id);

    const items = options.map(({ value, label }) => {
        const option = document.createElement('div');
        option.className = 'alias-route-option';
        option.tabIndex = -1;
        option.setAttribute('role', 'option');
        option.setAttribute('aria-selected', String(value === current));
        option.textContent = label;
        option.onclick = () => pick(value);
        menu.appendChild(option);
        return option;
    });

    const dismiss = (restoreFocus = false) => {
        menu.hidden = true;
        trigger.setAttribute('aria-expanded', 'false');
        document.removeEventListener('pointerdown', outside);
        window.removeEventListener('resize', dismissOnResize);
        window.removeEventListener('scroll', dismissOnScroll, true);
        if (closeAliasRouteMenu === dismiss) closeAliasRouteMenu = null;
        if (restoreFocus && trigger.isConnected) trigger.focus();
    };
    const outside = event => { if (!picker.contains(event.target)) dismiss(); };
    const dismissOnResize = () => dismiss();
    const dismissOnScroll = event => { if (!menu.contains(event.target)) dismiss(); };
    const open = () => {
        if (closeAliasRouteMenu) closeAliasRouteMenu();
        menu.hidden = false;
        trigger.setAttribute('aria-expanded', 'true');
        const rect = trigger.getBoundingClientRect();
        menu.style.left = `${Math.max(8, Math.min(rect.left, window.innerWidth - menu.offsetWidth - 8))}px`;
        menu.style.top = `${rect.bottom + menu.offsetHeight + 12 > window.innerHeight ? Math.max(8, rect.top - menu.offsetHeight - 6) : rect.bottom + 6}px`;
        closeAliasRouteMenu = dismiss;
        document.addEventListener('pointerdown', outside);
        window.addEventListener('resize', dismissOnResize);
        window.addEventListener('scroll', dismissOnScroll, true);
        const index = options.findIndex(o => o.value === current);
        (items[index] || items[0])?.focus();
    };
    // Show the choice immediately, then let onPick persist it. A dropdown that
    // keeps displaying the old value until some later re-render is indistinguishable
    // from one that ignored the click. If onPick fails the label reverts, so the
    // control never claims a value the server rejected.
    const setLabel = value => {
        const option = options.find(o => o.value === value);
        trigger.textContent = option ? option.label : '';
        trigger.setAttribute('aria-label', ariaLabel ? `${ariaLabel}: ${trigger.textContent}` : trigger.textContent);
        items.forEach((item, i) => item.setAttribute('aria-selected', String(options[i].value === value)));
    };
    const pick = async value => {
        dismiss(true);
        if (value === current) return;
        const previous = current;
        current = value;
        setLabel(value);
        try {
            await onPick(value);
        } catch {
            current = previous;
            setLabel(previous);
        }
    };

    trigger.onclick = () => { if (menu.hidden) open(); else dismiss(true); };
    picker.onkeydown = event => {
        if (event.key === 'Escape') { if (!menu.hidden) { event.preventDefault(); dismiss(true); } return; }
        if (event.key === 'Tab') { dismiss(true); return; }
        if (['ArrowDown', 'ArrowUp', 'Home', 'End'].includes(event.key)) {
            event.preventDefault();
            if (menu.hidden) { open(); if (!['Home', 'End'].includes(event.key)) return; }
            const index = items.indexOf(document.activeElement);
            const next = event.key === 'Home' ? 0 : event.key === 'End' ? items.length - 1
                : (index + (event.key === 'ArrowDown' ? 1 : -1) + items.length) % items.length;
            items[next].focus();
        } else if (!menu.hidden && ['Enter', ' '].includes(event.key)) {
            const index = items.indexOf(document.activeElement);
            if (index >= 0) { event.preventDefault(); pick(options[index].value); }
        }
    };
    picker.onfocusout = event => { if (!picker.contains(event.relatedTarget)) dismiss(); };
    picker.append(trigger, menu);
    return picker;
}

async function loadAliasGroups() {
    if (closeAliasRouteMenu) closeAliasRouteMenu();
    const container = document.getElementById('alias-groups-container');
    try {
        // Refresh downstream cache for labels
        cachedDownstreams = await api('/downstreams');

        const groups = await api('/aliases');
        container.innerHTML = '';

        if (groups.length === 0) {
            container.innerHTML = `
                <div class="alias-empty-state">
                    <div class="empty-icon">🔀</div>
                    <p>No alias groups configured</p>
                    <p class="empty-hint">Create a new group to map input models to output models.</p>
                </div>`;
            return;
        }

        groups.forEach(g => renderAliasGroup(container, g));

        // Attach drag-and-drop handlers to all rendered cards
        const cards = container.querySelectorAll('.alias-group-card');
        cards.forEach(function (card) {
            setupDraggable(card, container);
        });
    } catch (err) {
        container.innerHTML = `<div class="alias-empty-state"><p>Error: ${esc(err.message)}</p></div>`;
    }
}

/**
 * Render a single alias group card.
 */
function renderAliasGroup(container, group) {
    const card = document.createElement('div');
    card.className = 'alias-group-card';
    card.dataset.inputModel = group.input_model_id;

    // Header row (drag handle)
    const header = document.createElement('div');
    header.className = 'alias-group-header';
    header.draggable = true;

    const title = document.createElement('div');
    title.className = 'alias-group-title';
    const isRegexGroup = group.is_regex;
    // For regex groups, the pattern itself often names the brand (e.g. "claude.*"),
    // so we still pass the full pattern through the same /api/icons endpoint —
    // the server's pattern table resolves the brand from the leading segment.
    title.innerHTML = modelIconHTML(group.input_model_id) + esc(group.input_model_id) +
        (isRegexGroup ? '<span class="badge" style="background:#0969da;color:white;margin-left:0.4rem;font-size:0.7rem;border:0;">regex</span>' : '');
    if (isRegexGroup) {
        title.appendChild(makeHelpIcon(tooltipTexts['alias.regex_badge']));
    }

    const actions = document.createElement('div');
    actions.className = 'alias-group-actions';

    const modeWrap = document.createElement('div');
    modeWrap.className = 'alias-route-mode-control';
    const modeLabel = document.createElement('span');
    modeLabel.textContent = 'Routing';
    const routeMode = group.route_mode || 'default';
    const modes = [['default', 'Default'], ['load_balance', 'Load Balance'], ['fallback', 'Fallback']];
    const modeError = document.createElement('span');
    modeError.className = 'alias-route-mode-error';
    modeError.setAttribute('role', 'alert');
    modeError.setAttribute('aria-live', 'polite');
    let saving = false;
    const picker = createDropdown(
        modes.map(([value, label]) => ({ value, label })),
        routeMode,
        value => saveMode(value),
        `Routing mode for ${group.input_model_id}`);
    picker.setAttribute('aria-disabled', String(saving));
    const saveMode = async value => {
        if (saving) return;
        if (value === routeMode) return;
        saving = true;
        picker.setAttribute('aria-disabled', 'true');
        picker.setAttribute('aria-busy', 'true');
        modeError.textContent = '';
        try {
            await api('/aliases/group/' + encodeURIComponent(group.input_model_id), {
                method: 'PUT', body: JSON.stringify({ route_mode: value }),
            });
            const hadFocus = document.activeElement === picker.querySelector('.alias-route-trigger');
            await loadAliasGroups();
            if (hadFocus && (document.activeElement === document.body || document.activeElement === picker)) {
                const replacement = Array.from(container.querySelectorAll('.alias-group-card'))
                    .find(item => item.dataset.inputModel === group.input_model_id);
                replacement?.querySelector('.alias-route-trigger')?.focus();
            }
        } catch (err) {
            modeError.textContent = err.message || String(err);
            showToast('Could not save routing mode: ' + modeError.textContent);
        } finally {
            saving = false;
            picker.removeAttribute('aria-disabled');
            picker.removeAttribute('aria-busy');
        }
    };
    modeWrap.append(modeLabel, picker);
    actions.appendChild(modeWrap);
    actions.appendChild(modeError);
    group._routeModeError = modeError;

    const addBtnWrap = document.createElement('span');
    addBtnWrap.style.cssText = 'display:inline-flex;align-items:center;gap:0.3rem;';

    // Add option button in header area
    const addBtn = document.createElement('button');
    addBtn.className = 'btn-small';
    addBtn.textContent = '+ Option';
    addBtn.onclick = () => openAliasOptionModal(group.input_model_id);
    addBtnWrap.appendChild(addBtn);
    actions.appendChild(addBtnWrap);

    // Delete group button
    const deleteGroupBtn = document.createElement('button');
    deleteGroupBtn.className = 'btn-danger btn-small';
    deleteGroupBtn.textContent = 'Delete Group';
    deleteGroupBtn.onclick = () => deleteAliasGroup(group.input_model_id);
    actions.appendChild(deleteGroupBtn);

    header.appendChild(title);
    header.appendChild(actions);
    card.appendChild(header);

    // Announced-names editor (regex groups only). These are the concrete
    // model IDs surfaced in /v1/models. Each name must match the regex and
    // must not collide with any existing downstream or alias model ID —
    // validation is enforced server-side; we surface the error message below.
    //
    // UX mirrors the Providers tab's "Add Model" flow: a header row with
    // the label and an "＋ Add" toggle, a chip list (or empty hint), and a
    // hidden inline row [input | Add | Cancel] that appears when toggled.
    if (isRegexGroup) {
        const announced = document.createElement('div');
        announced.className = 'alias-announced-names';

        // Header row: label on the left, "+ Add" button on the right (only
        // when there are no names yet — once names exist the chips have
        // per-chip "×" buttons).
        const headerRow = document.createElement('div');
        headerRow.className = 'alias-announced-header';

        const label = document.createElement('div');
        label.className = 'alias-announced-label';
        label.textContent = '(Optional) Announced names';
        label.appendChild(makeHelpIcon(
            'The regex pattern will not appear in LLM Apps\' "Fetch Available Models" results (i.e., /v1/models results). Instead, you can specify concrete model IDs here that will appear in available models. (e.g., regex pattern "claude-sonnet.*" is not discoverable, but its announced names "claude-sonnet-4-6" and "claude-sonnet-5" are discoverable.)  Each name must match the regex pattern above, and must not collide with existing provider model IDs or other aliases.'
        ));
        headerRow.appendChild(label);

        const addToggle = document.createElement('button');
        addToggle.type = 'button';
        addToggle.className = 'btn-small alias-announced-add-toggle';
        addToggle.textContent = '＋ Add Name';

        // `names` is the local working copy; `originalNames` is the last
        // server-confirmed value. On save failure we roll `names` back to
        // `originalNames` so the rejected entry doesn't linger in the UI.
        const names = Array.isArray(group.announced_names) ? group.announced_names.slice() : [];
        const originalNames = names.slice();

        const renderChips = () => {
            chips.innerHTML = '';
            names.forEach((n, idx) => {
                const chip = document.createElement('span');
                chip.className = 'alias-announced-chip';
                const text = document.createElement('span');
                text.className = 'alias-announced-chip-text';
                text.textContent = n;
                chip.appendChild(text);
                const rm = document.createElement('button');
                rm.type = 'button';
                rm.className = 'alias-announced-chip-remove';
                rm.textContent = '×';
                rm.title = 'Remove';
                rm.onclick = (e) => {
                    e.stopPropagation();
                    names.splice(idx, 1);
                    renderChips();
                    saveAnnouncedNames(group, names, errEl, originalNames);
                };
                chip.appendChild(rm);
                chips.appendChild(chip);
            });
        };

        const chips = document.createElement('div');
        chips.className = 'alias-announced-chips';

        const inputRow = document.createElement('div');
        inputRow.className = 'alias-announced-input-row';
        inputRow.style.display = 'none';

        const input = document.createElement('input');
        input.type = 'text';
        input.className = 'alias-announced-input';
        input.placeholder = 'Type an announced name';
        input.autocomplete = 'off';

        const submit = () => {
            const v = input.value.trim();
            if (!v) return;
            if (names.includes(v)) {
                input.value = '';
                return;
            }
            names.push(v);
            input.value = '';
            inputRow.style.display = 'none';
            renderChips();
            saveAnnouncedNames(group, names, errEl, originalNames);
        };

        const addBtn = document.createElement('button');
        addBtn.type = 'button';
        addBtn.className = 'btn-small btn-primary';
        addBtn.textContent = 'Add';
        addBtn.onclick = submit;

        const cancelBtn = document.createElement('button');
        cancelBtn.type = 'button';
        cancelBtn.className = 'btn-small';
        cancelBtn.textContent = 'Cancel';
        cancelBtn.onclick = () => {
            input.value = '';
            inputRow.style.display = 'none';
            errEl.textContent = '';
        };

        input.addEventListener('keydown', (e) => {
            if (e.key === 'Enter') { e.preventDefault(); submit(); }
            if (e.key === 'Escape') { e.preventDefault(); cancelBtn.click(); }
        });

        addToggle.onclick = () => {
            errEl.textContent = '';
            inputRow.style.display = '';
            input.focus();
        };

        inputRow.appendChild(input);
        inputRow.appendChild(addBtn);
        inputRow.appendChild(cancelBtn);

        // The "+ Add Name" toggle lives in the header row alongside the
        // label — always visible. Clicking it reveals the inline input
        // row. Once names exist, individual chips have their own × buttons
        // for removal.
        headerRow.appendChild(addToggle);

        announced.appendChild(headerRow);
        announced.appendChild(chips);
        announced.appendChild(inputRow);

        const errEl = document.createElement('div');
        errEl.className = 'alias-announced-error';
        announced.appendChild(errEl);

        renderChips();
        // Inline input row stays hidden until the user clicks "+ Add Name".
        inputRow.style.display = 'none';
        card.appendChild(announced);
    }

    // Options grid
    const grid = document.createElement('div');
    grid.className = 'alias-options-grid';

    group.options.forEach((opt, optionIndex) => {
        const isDefaultMode = routeMode === 'default';
        const btn = document.createElement('div');
        btn.className = 'alias-option-btn' + (isDefaultMode && opt.is_active ? ' active' : '');
        if (!isDefaultMode) btn.classList.add('alias-option-priority-row');
        btn.dataset.aliasId = opt.id;

        if (!isDefaultMode) {
            const priority = document.createElement('span');
            priority.className = 'alias-option-priority';
            priority.textContent = String(optionIndex + 1);
            priority.setAttribute('aria-label', `Priority ${optionIndex + 1}`);
            btn.appendChild(priority);
        }

        // Output model line (top, larger) with model icon
        const modelLabel = document.createElement('div');
        modelLabel.className = 'option-model';
        modelLabel.innerHTML = modelIconHTML(opt.output_model_id) + esc(opt.output_model_id);
        btn.appendChild(modelLabel);

        // Downstream brand icon + name (bottom line, smaller). The icon is
        // resolved through the same /api/icons endpoint used elsewhere; when
        // no CDN slug matches, the endpoint returns the generic dummy icon
        // (internal/api/icons.go) so this slot is never blank.
        const dsLabel = document.createElement('div');
        dsLabel.className = 'option-downstream';
        const dsName = opt.downstream_name || opt.downstream_id;
        dsLabel.innerHTML = iconHTMLFor({ icon: opt.downstream_icon, name: dsName }) + esc(dsName);
        btn.appendChild(dsLabel);

        // Remove button (top-right corner)
        const removeBtn = document.createElement('button');
        removeBtn.className = 'option-remove';
        removeBtn.textContent = '×';
        removeBtn.title = `Delete this option`;
        removeBtn.onclick = (e) => {
            e.stopPropagation();
            deleteAlias(opt.id, group.input_model_id);
        };
        btn.appendChild(removeBtn);

        if (!isDefaultMode) {
            const controls = document.createElement('span');
            controls.className = 'alias-option-priority-controls';
            for (const [direction, label, disabled] of [
                ['up', 'Move up', optionIndex === 0],
                ['down', 'Move down', optionIndex === group.options.length - 1],
            ]) {
                const move = document.createElement('button');
                move.type = 'button';
                move.className = 'btn-small alias-option-move';
                move.textContent = direction === 'up' ? '↑' : '↓';
                move.setAttribute('aria-label', `${label} ${opt.output_model_id}`);
                move.disabled = disabled;
                move.onclick = async (event) => {
                    event.stopPropagation();
                    grid.querySelectorAll('.alias-option-move').forEach(control => { control.disabled = true; });
                    const order = group.options.map(option => option.id);
                    const next = optionIndex + (direction === 'up' ? -1 : 1);
                    [order[optionIndex], order[next]] = [order[next], order[optionIndex]];
                    await saveAliasGroupOptions(group.input_model_id, { option_order: order }, modeError);
                };
                controls.appendChild(move);
            }
            btn.appendChild(controls);
        }

        // Only Default mode supports hot-switch activation.
        if (isDefaultMode && !opt.is_active) {
            btn.onclick = () => activateAlias(opt.id);
        }

        grid.appendChild(btn);
    });

    card.appendChild(grid);
    container.appendChild(card);
}

async function saveAliasGroupOptions(inputModelId, patch, errorEl) {
    if (errorEl) errorEl.textContent = '';
    try {
        await api('/aliases/group/' + encodeURIComponent(inputModelId), {
            method: 'PUT', body: JSON.stringify(patch),
        });
        await loadAliasGroups();
    } catch (err) {
        if (errorEl) errorEl.textContent = err.message || String(err);
        showToast('Could not save alias group: ' + (err.message || String(err)));
        // Restore the canonical server state after rejected writes.
        await loadAliasGroups();
    }
}

/**
 * Hot-switch: activate a specific alias option.
 */
async function activateAlias(id) {
    try {
        await api('/aliases/' + id + '/activate', { method: 'PUT' });
        loadAliasGroups();
    } catch (err) {
        alert('Error activating alias: ' + err.message);
    }
}

/**
 * Delete an alias option.
 */
async function deleteAlias(id, inputModelId) {
    if (!confirm('Delete this alias option?')) return;
    try {
        await api('/aliases/' + id, { method: 'DELETE' });
        loadAliasGroups();
    } catch (err) {
        alert('Error: ' + err.message);
    }
}

/**
 * Delete an entire alias group (all options for a given input model).
 */
async function deleteAliasGroup(inputModelId) {
    if (!confirm('Delete this entire alias group ("' + inputModelId + '") and all its options?\nThis cannot be undone.')) return;
    try {
        await api('/aliases/group/' + encodeURIComponent(inputModelId), { method: 'DELETE' });
        loadAliasGroups();
    } catch (err) {
        alert('Error: ' + err.message);
    }
}

/**
 * Save the announced-names list for a regex alias group. Sends a PUT to the
 * group's first option with the new list (the store propagates it to all
 * siblings). On validation failure, the local `names` array is reverted to
 * `originalNames` (the last server-confirmed value) and re-rendered so the
 * rejected entry doesn't linger in the UI until refresh.
 */
async function saveAnnouncedNames(group, names, errEl, originalNames) {
    errEl.textContent = '';
    if (!group.options || group.options.length === 0) {
        errEl.textContent = 'Add at least one option before setting announced names.';
        return;
    }
    const target = group.options[0];
    const payload = {
        input_model_id: group.input_model_id,
        downstream_id: target.downstream_id,
        output_model_id: target.output_model_id,
        is_regex: true,
        group_order: target.group_order,
        announced_names: names,
    };
    if ((group.route_mode || 'default') === 'default') payload.is_active = target.is_active;
    try {
        await api('/aliases/' + target.id, {
            method: 'PUT',
            body: JSON.stringify(payload),
        });
        loadAliasGroups();
    } catch (err) {
        // Roll back the local list to the last server-confirmed value.
        if (Array.isArray(originalNames)) {
            names.length = 0;
            for (const n of originalNames) names.push(n);
            // Re-render in place so the user sees the chip disappear.
            const chipsContainer = errEl.parentNode.querySelector('.alias-announced-chips');
            if (chipsContainer) {
                chipsContainer.innerHTML = '';
                names.forEach((n) => {
                    const chip = document.createElement('span');
                    chip.className = 'alias-announced-chip';
                    chip.appendChild(document.createElement('span')).textContent = n;
                    chipsContainer.appendChild(chip);
                });
            }
        }
        errEl.textContent = err.message || String(err);
    }
}

/**
 * Set up HTML5 drag-and-drop on an alias group card.
 * Drag handle is the header area (avoids conflicts with buttons and option buttons).
 */
function setupDraggable(card, container) {
    const header = card.querySelector('.alias-group-header');
    if (!header) return;

    header.addEventListener('dragstart', function (e) {
        e.dataTransfer.effectAllowed = 'move';
        e.dataTransfer.setData('text/plain', card.dataset.inputModel);
        card.classList.add('dragging');
    });

    header.addEventListener('dragend', function () {
        card.classList.remove('dragging');
        // Clean up all drag-over states
        container.querySelectorAll('.alias-group-card.drag-over').forEach(function (c) {
            c.classList.remove('drag-over');
        });
    });

    // Drop handlers go on the card (so the whole card surface accepts drops)
    card.addEventListener('dragover', function (e) {
        e.preventDefault(); // Allow drop
        e.dataTransfer.dropEffect = 'move';
        if (card !== document.querySelector('.alias-group-card.dragging')) {
            card.classList.add('drag-over');
        }
    });

    card.addEventListener('dragleave', function () {
        card.classList.remove('drag-over');
    });

    card.addEventListener('drop', function (e) {
        e.preventDefault();
        card.classList.remove('drag-over');

        const draggedId = e.dataTransfer.getData('text/plain');
        if (draggedId === card.dataset.inputModel) return;

        // Determine new order from DOM
        const draggedCard = container.querySelector('.alias-group-card[data-input-model="' + escapedAttr(draggedId) + '"]');
        if (!draggedCard) return;

        // Dragged card takes drop target's position; drop target shifts toward dragged's original position.
        const cards = Array.from(container.querySelectorAll('.alias-group-card'));
        const draggedIdx = cards.indexOf(draggedCard);
        const dropIdx = cards.indexOf(card);

        if (draggedIdx < 0 || dropIdx < 0) return;

        // Remove dragged card
        container.removeChild(draggedCard);

        // Insert dragged card at drop target's position
        if (draggedIdx < dropIdx) {
            // Forward drag: A->C. After removal, card shifted to dropIdx-1.
            // insert before card's nextSibling (or append if last) to place dragged
            // at card's original position, pushing card down.
            // Ex: A,B,C drag A to C -> remove A -> [B,C] -> insertBefore(A, C.nextSibling=null) -> appendChild(A) -> [B,C,A]
            if (card.nextSibling) {
                container.insertBefore(draggedCard, card.nextSibling);
            } else {
                container.appendChild(draggedCard);
            }
        } else {
            // Backward drag: C->A. After removal, card stays at dropIdx.
            // insert before card to place dragged at card's position, pushing card down.
            // Ex: A,B,C drag C to A -> remove C -> [A,B] -> insertBefore(C,A) -> [C,A,B]
            container.insertBefore(draggedCard, card);
        }

        // Collect new order from DOM and send to server
        const newCards = Array.from(container.querySelectorAll('.alias-group-card'));
        const order = newCards.map(function (c) { return c.dataset.inputModel; });
        reorderAliasGroups(order);
    });
}

/**
 * Escape a value for use in an attribute selector.
 */
function escapedAttr(val) {
    return val.replace(/"/g, '\\"');
}

/**
 * Send the new group ordering to the server.
 */
async function reorderAliasGroups(order) {
    try {
        await api('/aliases/reorder', {
            method: 'POST',
            body: JSON.stringify({ order: order })
        });
        loadAliasGroups();
    } catch (err) {
        alert('Error reordering groups: ' + err.message);
        loadAliasGroups(); // Re-render to restore original order
    }
}

/**
 * Build a tag-based multi-select UI for output model IDs.
 * Populated from the given downstream's known output_model_ids.
 * If no models are known, shows a hint and reveals the custom text input.
 */
function populateOutputModelSelect(containerEl, downstreamId, excludeModels) {
    containerEl.innerHTML = '';
    const ds = (cachedDownstreams || []).find(d => d.id === downstreamId);
    let models = ds ? (ds.output_model_ids || []) : [];

    // Filter out models already in the alias group
    if (excludeModels && excludeModels.length > 0) {
        const ex = excludeModels.map(m => m.toLowerCase());
        models = models.filter(m => !ex.includes(m.toLowerCase()));
    }

    // Hide custom input by default
    const customInput = containerEl.closest('label').querySelector('.custom-model-input');

    if (models.length === 0) {
        containerEl.innerHTML = '<div class="model-multi-empty">No known models — type one below or fetch from provider</div>';
        if (customInput) customInput.style.display = '';
        return;
    }

    if (customInput) customInput.style.display = 'none';

    // Wrap tags in a flex container for wrapping
    const wrap = document.createElement('div');
    wrap.className = 'model-tag-wrap';

    models.forEach(m => {
        const tag = document.createElement('span');
        tag.className = 'model-tag';
        tag.dataset.model = m;

        const cb = document.createElement('input');
        cb.type = 'checkbox';
        cb.value = m;
        cb.style.display = 'none';
        tag.appendChild(cb);

        // Render the provider's model icon (CDN-backed SVG with a generic
        // dummy fallback when no slug matches). The onerror=hide in
        // modelIconHTML is a safety net for the daemon-unreachable edge
        // case, not the normal "no match" path.
        const iconWrap = document.createElement('span');
        iconWrap.className = 'model-tag-model-icon';
        iconWrap.innerHTML = modelIconHTML(m);
        tag.appendChild(iconWrap);

        const checkGlyph = document.createElement('span');
        checkGlyph.className = 'model-tag-icon';
        checkGlyph.textContent = '☐';
        tag.appendChild(checkGlyph);

        const name = document.createElement('span');
        name.className = 'model-tag-name';
        name.textContent = m;
        tag.appendChild(name);

        tag.addEventListener('click', () => {
            cb.checked = !cb.checked;
            tag.classList.toggle('selected', cb.checked);
            checkGlyph.textContent = cb.checked ? '☑' : '☐';
        });

        wrap.appendChild(tag);
    });

    containerEl.appendChild(wrap);
}

/**
 * Collect selected output model IDs from the tag-based multi-select + custom input.
 */
function getSelectedOutputModels(containerEl, customInputEl) {
    const models = [];
    containerEl.querySelectorAll('.model-tag.selected').forEach(tag => {
        models.push(tag.dataset.model);
    });
    // Include custom text if provided
    if (customInputEl && customInputEl.value.trim()) {
        models.push(customInputEl.value.trim());
    }
    return models;
}

/**
 * Open the "Add Alias Option" modal for a given group.
 */
async function openAliasOptionModal(inputModelId) {
    document.getElementById('alias-input-model').value = inputModelId;
    document.getElementById('alias-group-label').textContent = inputModelId;

    await loadDownstreamsForAliasSelect();
    populateDownstreamSelect(document.getElementById('alias-downstream'));

    // Clear output model select and custom input
    const outputContainer = document.getElementById('alias-output-models');
    outputContainer.innerHTML = '';
    const customInput = document.getElementById('alias-output-model-custom');
    customInput.value = '';
    customInput.style.display = 'none';

    // Fetch alias groups to determine which models are already in this group
    let excludeModels = [];
    try {
        const groups = await api('/aliases');
        const group = groups.find(function (g) { return g.input_model_id === inputModelId; });
        if (group) {
            excludeModels = group.options.map(function (o) { return o.output_model_id; });
        }
    } catch {
        // If fetch fails, show all models (no exclusions)
    }

    // Wire up downstream change handler to populate models
    const downstreamSelect = document.getElementById('alias-downstream');
    const aliasModalState = {
        modalId: 'alias-modal',
        downstreamId: downstreamSelect.value || null,
        excludeModels: excludeModels,
    };
    _openAliasModals.add(aliasModalState);
    downstreamSelect.onchange = () => {
        aliasModalState.downstreamId = downstreamSelect.value || null;
        populateOutputModelSelect(outputContainer, downstreamSelect.value, excludeModels);
    };

    // If a downstream is already selected (pre-populated), populate immediately
    if (downstreamSelect.value) {
        populateOutputModelSelect(outputContainer, downstreamSelect.value, excludeModels);
    }

    document.getElementById('alias-modal').classList.remove('hidden');
}

// Alias option form submit — creates one alias per selected output model
document.getElementById('alias-form').addEventListener('submit', async (e) => {
    e.preventDefault();
    const inputModelId = document.getElementById('alias-input-model').value;
    const downstreamId = document.getElementById('alias-downstream').value;
    const models = getSelectedOutputModels(
        document.getElementById('alias-output-models'),
        document.getElementById('alias-output-model-custom')
    );

    if (!downstreamId || models.length === 0) {
        alert('Select a provider and at least one output model.');
        return;
    }

    try {
        // Sequential inserts to avoid SQLite "database is locked" errors
        // when multiple POSTs race for the DB write lock.
        for (let i = 0; i < models.length; i++) {
            await api('/aliases', {
                method: 'POST',
                body: JSON.stringify({
                    input_model_id: inputModelId,
                    downstream_id: downstreamId,
                    output_model_id: models[i],
                    is_active: false,
                }),
            });
        }
        document.getElementById('alias-modal').classList.add('hidden');
        loadAliasGroups();
    } catch (err) {
        alert('Error: ' + err.message);
    }
});

// New alias group button
document.getElementById('btn-new-alias-group').addEventListener('click', async () => {
    await loadDownstreamsForAliasSelect();
    populateDownstreamSelect(document.getElementById('new-group-downstream'));

    // Clear output model select and custom input
    const outputContainer = document.getElementById('new-group-output-models');
    outputContainer.innerHTML = '';
    const customInput = document.getElementById('new-group-output-model-custom');
    customInput.value = '';
    customInput.style.display = 'none';

    // Wire up downstream change handler to populate models
    const downstreamSelect = document.getElementById('new-group-downstream');
    const newGroupState = {
        modalId: 'new-group-modal',
        downstreamId: downstreamSelect.value || null,
        excludeModels: [],
    };
    _openAliasModals.add(newGroupState);
    downstreamSelect.onchange = () => {
        newGroupState.downstreamId = downstreamSelect.value || null;
        populateOutputModelSelect(outputContainer, downstreamSelect.value);
    };

    // Reset fields
    document.getElementById('new-group-input-model').value = '';
    document.getElementById('new-group-is-regex').checked = false;

    document.getElementById('new-group-modal').classList.remove('hidden');
});

// New alias group form submit — creates one alias per selected output model
// The first created option is set active (brand-new group has no existing active).
document.getElementById('new-group-form').addEventListener('submit', async (e) => {
    e.preventDefault();
    const inputModelId = document.getElementById('new-group-input-model').value.trim();
    const downstreamId = document.getElementById('new-group-downstream').value;
    const models = getSelectedOutputModels(
        document.getElementById('new-group-output-models'),
        document.getElementById('new-group-output-model-custom')
    );

    if (!inputModelId || !downstreamId || models.length === 0) {
        alert('Input model ID, provider, and at least one output model are required.');
        return;
    }

    try {
        const isRegex = document.getElementById('new-group-is-regex').checked;
        const existingGroups = await api('/aliases');
        const existingGroup = existingGroups.find(group => group.input_model_id === inputModelId);
        const isDefaultMode = !existingGroup || (existingGroup.route_mode || 'default') === 'default';
        // Keep default-mode first-option activation behavior; non-default groups
        // intentionally omit the field so creation cannot imply activation.
        for (let i = 0; i < models.length; i++) {
            await api('/aliases', {
                method: 'POST',
                body: JSON.stringify({
                    input_model_id: inputModelId,
                    downstream_id: downstreamId,
                    output_model_id: models[i],
                    ...(isDefaultMode ? { is_active: i === 0 } : {}),
                    is_regex: isRegex,
                }),
            });
        }
        document.getElementById('new-group-modal').classList.add('hidden');
        loadAliasGroups();
    } catch (err) {
        alert('Error: ' + err.message);
    }
});

// ---- Settings ----

const proxyModeHelpTexts = {
    auto: 'Auto-detect: Windows system proxy → env vars → direct',
    env: 'Use HTTP_PROXY/HTTPS_PROXY environment variables only',
    windows: 'Windows system proxy first, then env vars as fallback',
    none: 'Connect directly — no proxy used',
};

// bind_addr as last reported by the daemon (refreshed on every loadSettings).
let serverBindAddr = '';
// Set when a settings save in this page session changed bind_addr. Cleared
// only on a fresh page load — restarting Tresor implies the user reloads
// the UI, at which point the new address is already active.
let bindAddrNeedsRestart = false;

function updateBindAddrRestartNote() {
    const el = document.getElementById('bind-addr-restart-note');
    if (!el) return;
    if (bindAddrNeedsRestart) {
        el.textContent = '⚠️ Bind address changed — please restart Tresor to apply this change.';
        el.style.color = '#e6a23c';
    } else {
        el.textContent = '';
        el.style.color = '';
    }
}

async function loadSettings() {
    const statusEl = document.getElementById('settings-status');
    try {
        const cfg = await api('/config');
        const bindAddrEl = document.getElementById('setting-bind-addr');
        if (bindAddrEl) {
            bindAddrEl.value = cfg.bind_addr || '';
            serverBindAddr = cfg.bind_addr || '';
        }
        document.getElementById('proxy-mode').value = cfg.proxy_mode || 'auto';
        const helpText = proxyModeHelpTexts[cfg.proxy_mode] || '';
        document.getElementById('proxy-mode-help').textContent = helpText;

        // Render proxy API keys list
        renderProxyAPIKeys(cfg.proxy_api_keys || []);

        // Show clear-password checkbox if a password is currently set
        if (cfg.admin_password_set) {
            document.getElementById('clear-password-row').style.display = '';
        } else {
            document.getElementById('clear-password-row').style.display = 'none';
        }
        // Clear password input fields on load
        document.getElementById('admin-password').value = '';
        document.getElementById('admin-password-confirm').value = '';
        document.getElementById('clear-password').checked = false;

        // Populate default tab selector
        const defaultTabEl = document.getElementById('default-tab');
        if (defaultTabEl) {
            defaultTabEl.value = cfg.default_tab || 'downstreams';
        }
        // Populate log level selector
        const logLevelEl = document.getElementById('setting-log-level');
        if (logLevelEl) {
            logLevelEl.value = cfg.log_level || 'info';
        }
        // Populate the payload-capture checkbox
        const captureEl = document.getElementById('setting-capture-payloads');
        if (captureEl) {
            captureEl.checked = !!cfg.capture_payloads;
            capturePayloadsEnabled = captureEl.checked;
        }
        // Populate the retry-on-empty checkbox
        const retryEl = document.getElementById('setting-retry-on-empty');
        if (retryEl) {
            retryEl.checked = !!cfg.retry_on_empty;
        }
        // Populate the dashboard cache-token checkbox. Counting the cache-hit
        // part is the daemon's default, so a missing field reads as on.
        const dashCacheEl = document.getElementById('setting-dashboard-include-cache-tokens');
        if (dashCacheEl) {
            dashCacheEl.checked = cfg.dashboard_include_cache_tokens !== false;
        }
    } catch (err) {
        statusEl.textContent = 'Failed to load settings: ' + err.message;
        statusEl.className = 'settings-status error';
    }
}

/**
 * Render the proxy API keys editor in the Settings tab.
 */
function renderProxyAPIKeys(keys) {
    const container = document.getElementById('proxy-api-keys-container');
    container.innerHTML = '';
    if (keys.length === 0) {
        container.innerHTML = '<div class="api-key-empty">No API keys configured — all traffic is allowed.</div>';
        return;
    }
    keys.forEach(function (key) {
        addProxyKeyRow(container, key);
    });
}

/**
 * Add a single API key input row with a remove button.
 */
function addProxyKeyRow(container, value) {
    const row = document.createElement('div');
    row.className = 'api-key-row';

    const input = document.createElement('input');
    input.type = 'text';
    input.className = 'api-key-input';
    input.placeholder = 'API key';
    input.value = value;

    const removeBtn = document.createElement('button');
    removeBtn.className = 'api-key-remove';
    removeBtn.textContent = '×';
    removeBtn.title = 'Remove key';
    removeBtn.onclick = function () {
        row.remove();
        // Autosave the key list now that a key was removed, otherwise the
        // server would keep a stale key until some other edit triggered a save.
        saveProxyKeysFromEditor();
    };

    row.appendChild(input);
    row.appendChild(removeBtn);
    container.appendChild(row);
}

// "Add API Key" button
document.getElementById('btn-add-proxy-key').addEventListener('click', function () {
    const container = document.getElementById('proxy-api-keys-container');
    // Remove empty-state message if present
    const empty = container.querySelector('.api-key-empty');
    if (empty) empty.remove();
    addProxyKeyRow(container, '');
    container.querySelector('.api-key-input:last-of-type').focus();
});

// ---- Settings: per-field auto-save (blur/change), like the Providers tab.
// Each control saves only its own field; the backend merges partial bodies so
// untouched settings are preserved. A transient status line confirms each save.

function settingsStatus(msg, kind) {
    const statusEl = document.getElementById('settings-status');
    if (!statusEl) return;
    statusEl.textContent = msg;
    statusEl.className = 'settings-status' + (kind ? ' ' + kind : '');
}

async function saveConfigField(body, okMsg) {
    try {
        const cfg = await api('/config', { method: 'PUT', body: JSON.stringify(body) });
        settingsStatus(okMsg || 'Saved.', 'success');
        // Keep the daemon-reported bind_addr in sync.
        const bindAddrEl = document.getElementById('setting-bind-addr');
        if (bindAddrEl && body.bind_addr !== undefined) {
            serverBindAddr = cfg.bind_addr || bindAddrEl.value.trim();
        }
    } catch (err) {
        settingsStatus('Failed to save: ' + err.message, 'error');
        throw err;
    }
}

// Bind address — saves on blur. Triggers the restart reminder when it changes.
document.getElementById('setting-bind-addr').addEventListener('blur', async function () {
    const addr = this.value.trim();
    if (!addr || addr === serverBindAddr) return;
    const prev = this.value;
    try {
        await saveConfigField({ bind_addr: addr });
        bindAddrNeedsRestart = true;
        updateBindAddrRestartNote();
    } catch (err) {
        this.value = prev;
        bindAddrNeedsRestart = false;
        updateBindAddrRestartNote();
    }
});

// Proxy mode — saves on change.
document.getElementById('proxy-mode').addEventListener('change', function () {
    document.getElementById('proxy-mode-help').textContent = proxyModeHelpTexts[this.value] || '';
    settingsStatus('Saving proxy mode…');
    saveConfigField({ proxy_mode: this.value });
});

// Proxy API keys — re-collect and save whenever a key row is added, edited,
// or removed. The editor re-renders rows dynamically, so we hook the add
// button and the key inputs' blur events.
function saveProxyKeysFromEditor() {
    const inputs = document.querySelectorAll('#proxy-api-keys-container .api-key-input');
    const keys = [];
    inputs.forEach(function (input) {
        const v = input.value.trim();
        if (v) keys.push(v);
    });
    settingsStatus('Saving API keys…');
    saveConfigField({ proxy_api_keys: keys });
}

// Wire key-input blur on rows as they are created (delegated via the container
// since rows are appended dynamically).
(function () {
    const container = document.getElementById('proxy-api-keys-container');
    container.addEventListener('focusout', function (e) {
        if (e.target.classList.contains('api-key-input')) saveProxyKeysFromEditor();
    });
})();

// Default tab — saves on change.
document.getElementById('default-tab').addEventListener('change', function () {
    settingsStatus('Saving default tab…');
    saveConfigField({ default_tab: this.value });
});

// Log level — saves on change.
document.getElementById('setting-log-level').addEventListener('change', function () {
    settingsStatus('Saving log level…');
    saveConfigField({ log_level: this.value });
});

// Payload capture — saves on change.
document.getElementById('setting-capture-payloads').addEventListener('change', function () {
    settingsStatus('Saving payload capture…');
    saveConfigField({ capture_payloads: this.checked }).then(function () {
        capturePayloadsEnabled = document.getElementById('setting-capture-payloads').checked;
    });
});

// Retry on empty — saves on change.
document.getElementById('setting-retry-on-empty').addEventListener('change', function () {
    settingsStatus('Saving retry setting…');
    saveConfigField({ retry_on_empty: this.checked });
});

// Dashboard cache-token counts — saves on change. The daemon re-adds its
// totals from the stored columns, so a silent re-fetch repaints the Dashboard
// with the new definition instead of waiting for the next 60s poll.
document.getElementById('setting-dashboard-include-cache-tokens').addEventListener('change', function () {
    settingsStatus('Saving token display setting…');
    saveConfigField({ dashboard_include_cache_tokens: this.checked }).then(function () {
        if (dashboardActive) loadDashboard(undefined, true);
    });
});

// Admin password — the only control that still needs an explicit action,
// because clearing/changing the password has security consequences and a
// confirm step. We keep a small "Apply Password" button scoped to this group.
(function () {
    const btn = document.getElementById('btn-apply-password');
    if (!btn) return;
    btn.addEventListener('click', async function () {
        const newPassword = document.getElementById('admin-password').value;
        const confirmPassword = document.getElementById('admin-password-confirm').value;
        const clearPassword = document.getElementById('clear-password').checked;
        const pw = clearPassword ? '' : newPassword;
        if (!clearPassword && newPassword && newPassword !== confirmPassword) {
            settingsStatus('Passwords do not match.', 'error');
            return;
        }
        if (!pw && !clearPassword) {
            settingsStatus('Enter a password or check "Clear password".', 'error');
            return;
        }
        settingsStatus('Saving password…');
        try {
            await saveConfigField({ admin_password: pw });
            document.getElementById('admin-password').value = '';
            document.getElementById('admin-password-confirm').value = '';
            document.getElementById('clear-password').checked = false;
            if (pw) {
                settingsStatus('Password changed. Logging out — please sign in with your new password.', 'success');
                setTimeout(function () { logout(); }, 1500);
                return;
            }
            settingsStatus('Password cleared.', 'success');
        } catch (err) {
            settingsStatus('Failed to save password: ' + err.message, 'error');
        }
    });
})();

// ---- Logs ----

let logSSE = null;          // current EventSource connection
let logEntries = [];        // in-memory log entries (mirrors server buffer)
let logActive = false;      // whether the Logs tab is currently visible
let logPaused = false;      // whether log rendering is paused

function initLogs() {
    // Load recent entries from the REST API (for initial render)
    fetchLogs();
    setupLogInspect();
    setupInspectViewToggle();
}

// Delegated click handler for clickable log rows. initLogs runs once.
function setupLogInspect() {
    const container = document.getElementById('logs-stream');
    if (!container) return;
    container.addEventListener('click', function (ev) {
        const row = ev.target.closest('.log-entry.clickable');
        if (!row) return;
        const id = parseInt(row.dataset.id, 10);
        if (!isNaN(id)) openLogInspect(id);
    });
}

/**
 * Open the inspector modal for the given log id. Fetches
 * /api/logs/{id}/inspect and renders the captured raw request and
 * response bodies. Body rendering rules:
 *   - application/json (request or response): pretty-print with 2-space indent
 *   - text/event-stream: render verbatim, preserving the `data: ...\n\n` framing
 *   - anything else: render as plain text inside a <pre>
 * Truncation and missing-capture states are surfaced as banners.
 */
// State for the inspector modal. The view toggle re-renders from
// currentInspectData without re-fetching, so flipping between Raw and
// Parsed is instant and never hits the network.
let currentInspectData = null;
let currentInspectPath = '';
let currentInspectView = 'raw'; // 'raw' | 'parsed'
// Single global toggle: when true, text/thinking/tool_result text bodies
// in the Parsed view are rendered as markdown via marked+DOMPurify instead
// of as plain textContent. Default to true, since it is most user-friendly
let currentInspectMarkdown = true;

async function openLogInspect(id) {
    const modal = document.getElementById('log-inspect-modal');
    const metaEl = document.getElementById('log-inspect-meta');
    const statusEl = document.getElementById('log-inspect-status');
    const bodyEl = document.getElementById('log-inspect-body');
    if (!modal || !metaEl || !statusEl || !bodyEl) return;

    // Reset state for the new entry
    currentInspectData = null;
    currentInspectView = 'parsed';
    currentInspectMarkdown = true;
    setActiveInspectView('parsed');
    metaEl.innerHTML = '';
    statusEl.className = 'inspect-status';
    statusEl.style.display = 'none';
    bodyEl.innerHTML = '<div class="inspect-empty">Loading\u2026</div>';
    modal.classList.remove('hidden');
    let data;
    try {
        const resp = await fetch(API_BASE + '/logs/' + id + '/inspect', { credentials: 'same-origin' });
        if (resp.status === 404) {
            bodyEl.innerHTML = '';
            statusEl.textContent = 'No captured payload for this request. Either the inspector was disabled when the request came in, or the entry has aged out of the in-memory cache (most recent 100 only).';
            statusEl.className = 'inspect-status error';
            statusEl.style.display = 'block';
            return;
        }
        if (!resp.ok) {
            const text = await resp.text();
            throw new Error('HTTP ' + resp.status + ': ' + text);
        }
        data = await resp.json();
    } catch (err) {
        bodyEl.innerHTML = '';
        statusEl.textContent = 'Failed to fetch captured payload: ' + err.message;
        statusEl.className = 'inspect-status error';
        statusEl.style.display = 'block';
        return;
    }

    // Header meta
    metaEl.innerHTML = renderInspectMeta(data);
    currentInspectData = data;
    currentInspectPath = data.path || '';
    renderInspectBody();
}

function setupInspectViewToggle() {
    const raw = document.getElementById('inspect-view-raw');
    const parsed = document.getElementById('inspect-view-parsed');
    if (!raw || !parsed) return;
    raw.addEventListener('click', function () {
        setActiveInspectView('raw');
        currentInspectView = 'raw';
        renderInspectBody();
    });
    parsed.addEventListener('click', function () {
        setActiveInspectView('parsed');
        currentInspectView = 'parsed';
        renderInspectBody();
    });
}

function setActiveInspectView(view) {
    const raw = document.getElementById('inspect-view-raw');
    const parsed = document.getElementById('inspect-view-parsed');
    if (!raw || !parsed) return;
    if (view === 'raw') {
        raw.classList.add('active'); raw.setAttribute('aria-selected', 'true');
        parsed.classList.remove('active'); parsed.setAttribute('aria-selected', 'false');
    } else {
        parsed.classList.add('active'); parsed.setAttribute('aria-selected', 'true');
        raw.classList.remove('active'); raw.setAttribute('aria-selected', 'false');
    }
}

// Map the backend's inspect-API format string (as recorded by the
// engine and returned in /api/logs/{id}/inspect) to the internal
// format token used by the renderer's normaliser switch.
//   'openai'           -> 'chat_completions'
//   'openai_responses' -> 'responses'
//   'anthropic'        -> 'anthropic'
//   'gemini'           -> 'gemini'
// Unknown / empty values return null so the caller falls back to the
// existing path/body-shape detection.
function backendFormatToInternal(s) {
    if (s === 'openai') return 'chat_completions';
    if (s === 'openai_responses') return 'responses';
    if (s === 'anthropic' || s === 'gemini') return s;
    return null;
}

function renderInspectBody() {
    const bodyEl = document.getElementById('log-inspect-body');
    if (!bodyEl || !currentInspectData) return;
    bodyEl.innerHTML = '';
    if (currentInspectView === 'parsed') {
        bodyEl.appendChild(buildInspectMarkdownToggle());
        // The backend tells us the request format the client used and
        // the downstream format the wire bytes are in. Use those for
        // parsing each side independently — important when an
        // auto-translator rewrote the body between formats.
        const reqFmt = backendFormatToInternal(currentInspectData.request_format);
        const respFmt = backendFormatToInternal(currentInspectData.downstream_format);
        bodyEl.appendChild(renderInspectSectionParsed('Request (parsed)', currentInspectData.request, currentInspectPath, 'request', reqFmt));
        bodyEl.appendChild(renderInspectSectionParsed('Response (parsed)', currentInspectData.response, currentInspectPath, 'response', respFmt, currentInspectData));
    } else {
        bodyEl.appendChild(renderInspectSection('Raw client request (before plugins)', currentInspectData.request));
        bodyEl.appendChild(renderInspectSection(currentInspectData.task_id || currentInspectData.execution_id ? 'Raw client response' : 'Raw provider response (before plugins)', currentInspectData.response));
    }
    appendInspectFlow(bodyEl);
}

function appendInspectFlow(bodyEl) {
    const data = currentInspectData;
    if (!data) return;
    const events = Array.isArray(data.flow) ? data.flow : [];
    // Round blocks merge the request/response/tool_result events of one
    // generation; error events get their own block. Tool calls, client
    // projections, stored replays, and recovered checkpoints are not
    // shown.
    const rounds = new Map();
    const errors = [];
    events.forEach(function (event) {
        if (event.kind === 'error') { errors.push(event); return; }
        if (event.kind !== 'generation_request' && event.kind !== 'generation_response' && event.kind !== 'tool_result') return;
        const key = event.generation || 0;
        if (!rounds.has(key)) rounds.set(key, []);
        rounds.get(key).push(event);
    });
    if (!rounds.size && !errors.length && !data.flow_truncated) return;
    const section = document.createElement('section');
    section.className = 'inspect-flow';
    const heading = document.createElement('h4');
    heading.textContent = 'Integration details';
    section.appendChild(heading);
    rounds.forEach(function (roundEvents, generation) {
        const detail = document.createElement('details');
        detail.className = 'inspect-flow-event';
        const summary = document.createElement('summary');
        summary.textContent = 'Round ' + generation;
        detail.appendChild(summary);
        const roundErrors = roundEvents.filter(e => e.error).map(e => e.error);
        if (roundErrors.length) {
            const info = document.createElement('div');
            info.className = 'inspect-flow-context';
            info.textContent = roundErrors.join(' · ');
            detail.appendChild(info);
        }
        detail.addEventListener('toggle', function () {
            if (!detail.open || detail.dataset.rendered) return;
            detail.dataset.rendered = 'true';
            if (currentInspectView === 'parsed') {
                detail.appendChild(renderFlowRound(roundEvents));
            } else {
                roundEvents.forEach(function (event) {
                    const body = {body: event.body || '', content_type: event.content_type || 'application/json', truncated: event.truncated};
                    if (event.kind === 'tool_result') {
                        detail.appendChild(renderInspectSection('Tool result', body));
                    } else {
                        detail.appendChild(renderInspectSection(event.kind === 'generation_request' ? 'Request' : 'Response', body));
                    }
                });
            }
        });
        section.appendChild(detail);
    });
    errors.forEach(function (event) {
        const detail = document.createElement('details');
        detail.className = 'inspect-flow-event';
        const summary = document.createElement('summary');
        summary.textContent = 'Request failed';
        detail.appendChild(summary);
        if (event.error) {
            const info = document.createElement('div');
            info.className = 'inspect-flow-context';
            info.textContent = event.error;
            detail.appendChild(info);
        }
        detail.addEventListener('toggle', function () {
            if (!detail.open || detail.dataset.rendered) return;
            detail.dataset.rendered = 'true';
            const body = {body: event.body || '', content_type: event.content_type || 'application/json', truncated: event.truncated};
            detail.appendChild(renderInspectSection('Payload', body));
        });
        section.appendChild(detail);
    });
    if (data.flow_truncated) {
        const notice = document.createElement('div');
        notice.className = 'inspect-status';
        notice.textContent = 'Flow capture limit reached. Some payloads or later events were omitted; execution was not interrupted.';
        section.appendChild(notice);
    }
    bodyEl.appendChild(section);
}

// Render a whole managed-integration round in the parsed style. Request
// and Response get their usual parsed sections; all tool_result events
// cluster into one section: a single "Tool result" h4 above a single
// card with one TOOL role header holding every labelled TOOL RESULT
// block — mirroring how multi-tool turns render in message history.
// JSON envelopes with a "payload" key show only the payload contents,
// exactly like a history tool_result block shows the tool's output
// rather than the transport envelope.
function renderFlowRound(roundEvents) {
    const frag = document.createDocumentFragment();

    // Collect runs of consecutive tool_result events so they cluster
    // under one header + one card; everything else renders inline.
    let i = 0;
    while (i < roundEvents.length) {
        const event = roundEvents[i];
        if (event.kind === 'tool_result') {
            let j = i;
            while (j < roundEvents.length && roundEvents[j].kind === 'tool_result') j++;
            frag.appendChild(renderFlowToolResults(roundEvents.slice(i, j)));
            i = j;
            continue;
        }
        const body = {body: event.body || '', content_type: event.content_type || 'application/json', truncated: event.truncated};
        const title = event.kind === 'generation_request' ? 'Request' : 'Response';
        frag.appendChild(renderInspectSectionParsed(title, body, currentInspectPath, event.kind === 'generation_request' ? 'request' : 'response', 'chat_completions'));
        i++;
    }

    const wrap = document.createElement('div');
    wrap.appendChild(frag);
    return wrap;
}

function renderFlowToolResults(events) {
    const section = document.createElement('div');
    section.className = 'inspect-section';

    const header = document.createElement('div');
    header.className = 'inspect-section-header';
    const h4 = document.createElement('h4');
    h4.textContent = 'Tool result';
    header.appendChild(h4);
    section.appendChild(header);

    const card = document.createElement('div');
    card.className = 'inspect-msg inspect-flow-toolresult-msg';
    const roleHeader = document.createElement('div');
    roleHeader.className = 'inspect-msg-header inspect-msg-role-tool';
    roleHeader.textContent = 'tool';
    card.appendChild(roleHeader);

    const cardBody = document.createElement('div');
    cardBody.className = 'inspect-msg-body';
    events.forEach(function (e) { cardBody.appendChild(renderFlowToolResultContent(e)); });
    card.appendChild(cardBody);
    section.appendChild(card);
    return section;
}

// Extract + render just the tool output of a flow tool_result event as
// a labelled TOOL RESULT block. JSON envelopes with a "payload" key
// show only the payload contents, like history tool_result blocks do.
function renderFlowToolResultContent(event) {
    let content = event.body || '';
    const ct = (event.content_type || '').toLowerCase();
    if (ct.indexOf('json') !== -1) {
        try {
            const parsed = JSON.parse(content);
            if (parsed && typeof parsed === 'object' && !Array.isArray(parsed) && Object.prototype.hasOwnProperty.call(parsed, 'payload')) {
                content = (typeof parsed.payload === 'string') ? parsed.payload : JSON.stringify(parsed.payload, null, 2);
            } else {
                content = JSON.stringify(parsed, null, 2);
            }
        } catch (e) { /* keep raw string */ }
    }
    return renderContentBlock({ type: 'tool_result', is_error: false, content: content });
}

// Build the small "Render as Markdown" checkbox that sits at the top of
// the Parsed view. When toggled, re-renders the body in place so the
// current view (already loaded payloads) is just re-painted; no
// re-fetch. The flag is global for the current modal — flipping it
// affects every text/thinking/tool_result block on both Request and
// Response.
function buildInspectMarkdownToggle() {
    const wrap = document.createElement('label');
    wrap.className = 'inspect-md-toggle';
    wrap.title = 'Render text/thinking/tool result bodies as Markdown (bold, code, lists, etc.). DOMPurify sanitizes the output.';

    const cb = document.createElement('input');
    cb.type = 'checkbox';
    cb.id = 'inspect-md-toggle-cb';
    cb.checked = !!currentInspectMarkdown;
    cb.addEventListener('change', function () {
        currentInspectMarkdown = cb.checked;
        // Re-paint only the parsed children, not the toggle itself, so
        // the checkbox doesn't flicker out from under the user.
        const bodyEl = document.getElementById('log-inspect-body');
        if (!bodyEl) return;
        // Remove everything after the toggle and re-render.
        while (bodyEl.children.length > 1) bodyEl.removeChild(bodyEl.lastChild);
        const reqFmt = backendFormatToInternal(currentInspectData.request_format);
        const respFmt = backendFormatToInternal(currentInspectData.downstream_format);
        bodyEl.appendChild(renderInspectSectionParsed('Request (parsed)', currentInspectData.request, currentInspectPath, 'request', reqFmt));
        bodyEl.appendChild(renderInspectSectionParsed('Response (parsed)', currentInspectData.response, currentInspectPath, 'response', respFmt, currentInspectData));
        appendInspectFlow(bodyEl);
    });

    const span = document.createElement('span');
    span.className = 'inspect-md-toggle-label';
    span.textContent = 'Render text blocks as Markdown';

    wrap.appendChild(cb);
    wrap.appendChild(span);
    return wrap;
}

function renderInspectMeta(d) {
    // Downstream: prefer the human-readable name when present, fall back
    // to the ID. The engine populates downstream_name at capture time
    // (see engine.recordAndCapture).
    const downstream = d.downstream_name || d.downstream_id || '';
    const rows = [
        ['Method', d.method || ''],
        ['Path', d.path || ''],
        ['Status', d.status != null ? String(d.status) : ''],
        ['Model', d.model || ''],
        ['Resolved model', d.resolved_model || ''],
        ['Provider', downstream],
        ['Client IP', d.client_ip || ''],
        ['Captured at', d.timestamp || ''],
    ];
    return rows
        .filter(function (r) { return r[1] && r[1] !== ''; })
        .map(function (r) {
            return '<div class="meta-key">' + esc(r[0]) + '</div>' +
                '<div class="meta-val">' + esc(r[1]) + '</div>';
        }).join('');
}

function renderInspectSection(title, body) {
    const wrap = document.createElement('div');
    wrap.className = 'inspect-section';

    const header = document.createElement('div');
    header.className = 'inspect-section-header';

    const titleEl = document.createElement('h4');
    titleEl.textContent = title;
    header.appendChild(titleEl);

    const badges = document.createElement('div');
    badges.className = 'badges';
    if (body && body.content_type) {
        const ct = document.createElement('span');
        ct.className = 'badge-ct';
        ct.textContent = body.content_type;
        badges.appendChild(ct);
    }
    if (body && body.truncated) {
        const tr = document.createElement('span');
        tr.className = 'badge-truncated';
        tr.textContent = 'truncated';
        badges.appendChild(tr);
    }
    const copyBtn = document.createElement('button');
    copyBtn.type = 'button';
    copyBtn.className = 'copy-btn';
    copyBtn.textContent = 'Copy';
    copyBtn.onclick = function () {
        const text = body && typeof body.body === 'string' ? body.body : '';
        if (!text) return;
        if (navigator.clipboard && navigator.clipboard.writeText) {
            navigator.clipboard.writeText(text).then(function () {
                copyBtn.textContent = 'Copied';
                copyBtn.classList.add('copied');
                setTimeout(function () {
                    copyBtn.textContent = 'Copy';
                    copyBtn.classList.remove('copied');
                }, 1200);
            }, function () {
                copyBtn.textContent = 'Copy failed';
                setTimeout(function () { copyBtn.textContent = 'Copy'; }, 1200);
            });
        } else {
            // Fallback for browsers without async clipboard
            const ta = document.createElement('textarea');
            ta.value = text;
            document.body.appendChild(ta);
            ta.select();
            try { document.execCommand('copy'); copyBtn.textContent = 'Copied'; } catch (e) { copyBtn.textContent = 'Copy failed'; }
            document.body.removeChild(ta);
            setTimeout(function () { copyBtn.textContent = 'Copy'; }, 1200);
        }
    };
    badges.appendChild(copyBtn);
    header.appendChild(badges);
    wrap.appendChild(header);

    if (!body || !body.body) {
        const empty = document.createElement('div');
        empty.className = 'inspect-empty';
        empty.textContent = '(no body captured)';
        wrap.appendChild(empty);
        return wrap;
    }

    const pre = document.createElement('pre');
    pre.className = 'inspect-pre';
    const ct = (body.content_type || '').toLowerCase();
    if (ct.indexOf('application/json') !== -1) {
        pre.classList.add('json');
        // Step 1: if Content-Type: application/json, parse the body and pretty-print
        pre.textContent = prettyPrintJSON(body.body);
    } else if (ct.indexOf('text/event-stream') !== -1) {
        // SSE: keep verbatim, monospace without wrapping so data: lines align
        pre.classList.add('sse');
        pre.textContent = body.body;
    } else {
        // Step 2: non-JSON / non-SSE — render as <pre> text
        pre.textContent = body.body;
    }
    wrap.appendChild(pre);
    return wrap;
}

function prettyPrintJSON(s) {
    try {
        return JSON.stringify(JSON.parse(s), null, 2);
    } catch (e) {
        // Not valid JSON — return raw. The server already stored the wire
        // bytes; if they aren't valid JSON, that's what the operator needs
        // to see.
        return s;
    }
}

/**
 * Build a parsed-section element. Reconstructs a streaming response into
 * one human-readable view (text + thinking + tool_use blocks) without
 * the wall of `data: {...}` lines that the Raw view produces.
 *
 * Falls back to the raw view when the body doesn't parse as JSON, when
 * it isn't a recognised format, or when reassembly produces nothing
 * (e.g. a non-streaming OpenAI Responses JSON body — still pretty-
 * printed but reported in the parsed tab as a single shape).
 */
function renderInspectSectionParsed(title, body, path, kind, formatOverride, responseMetadata) {
    const wrap = document.createElement('div');
    wrap.className = 'inspect-section';

    const header = document.createElement('div');
    header.className = 'inspect-section-header';
    const h4 = document.createElement('h4');
    h4.textContent = title;
    header.appendChild(h4);
    // No copy button on the parsed view: the parsed body isn't a single
    // string of plain text the user would copy (it's a tree of message
    // blocks, usage stats, etc.). The raw view keeps its copy button
    // for users who want to paste the wire bytes somewhere.
    wrap.appendChild(header);

    if (!body || !body.body) {
        const empty = document.createElement('div');
        empty.className = 'inspect-empty';
        empty.textContent = '(no body captured)';
        wrap.appendChild(empty);
        return wrap;
    }

    const contentType = (body.content_type || '').toLowerCase();
    let isStreaming = contentType.indexOf('text/event-stream') !== -1;
    // Some servers lie about the content-type when streaming — they send
    // `application/json` while the body is still SSE. Detect by shape:
    // a body that begins with `data: ` and contains a blank line is SSE.
    if (!isStreaming && body.body && /^\s*data:\s/m.test(body.body) &&
        body.body.indexOf('\n\n') !== -1) {
        isStreaming = true;
    }

    let parsedView = null;
    let parseError = null;
    try {
        parsedView = buildParsedView(body.body, path, kind, isStreaming, formatOverride);
    } catch (e) {
        parseError = e && e.message ? e.message : String(e);
        if (e && e.stack) console.error('[inspect] parser threw: ' + title + ' error=' + parseError);
    }

    if (parsedView && parsedView.sections && parsedView.sections.length) {
        // Request side: render in document order so the tools[] array
        // lands at the same index it occupies in the raw body. The
        // section walker handles system/tools/messages/unknown-key
        // dispatch.
        // Pass the detected format through so the renderer can attach
        // a tooltip explaining that, for Anthropic and OpenAI Responses
        // APIs, the section order is the LLM's prompt-cache processing
        // order — not the raw JSON key order.
        wrap.appendChild(renderParsedSections(parsedView.sections, parsedView.format, kind === 'response' ? responseMetadata : null));
        return wrap;
    }
    if (parsedView && parsedView.messages && parsedView.messages.length) {
        // Response side (and streaming fallback): flat message list
        // with a possible usage footer.
        wrap.appendChild(renderParsedMessages(parsedView, kind === 'response' ? responseMetadata : null));
        return wrap;
    }
    if (isStreaming && parsedView && parsedView.complete === false) {
        // Mid-stream snapshot: render what we have, plus a note that the
        // final response may differ.
        const warn = document.createElement('div');
        warn.className = 'inspect-fallback';
        warn.textContent = 'Stream incomplete — showing partial reconstruction.';
        wrap.appendChild(warn);
        if (parsedView.messages && parsedView.messages.length) {
            wrap.appendChild(renderParsedMessages(parsedView, kind === 'response' ? responseMetadata : null));
        } else {
            wrap.appendChild(buildRawFallback(body));
            renderResponseMetadataFooter(wrap, kind === 'response' ? responseMetadata : null);
        }
        return wrap;
    }
    if (parseError || !parsedView) {
        const note = document.createElement('div');
        note.className = 'inspect-fallback';
        note.textContent = 'Parser unavailable for this body'
            + (parseError ? (': ' + parseError) : '')
            + '. Showing raw.';
        wrap.appendChild(note);
        wrap.appendChild(buildRawFallback(body));
        renderResponseMetadataFooter(wrap, kind === 'response' ? responseMetadata : null);
        return wrap;
    }
    // Reached the empty-messages path: the parser ran without error but
    // couldn't reconstruct any visible content. This happens when the
    // reassembler produced a snapshot with all-empty text fields, or the
    // body shape isn't one we recognise. Show the raw view so the
    // operator isn't stranded.
    const note = document.createElement('div');
    note.className = 'inspect-fallback';
    note.textContent = 'No parsed content reconstructed. Showing raw.';
    wrap.appendChild(note);
    wrap.appendChild(buildRawFallback(body));
    renderResponseMetadataFooter(wrap, kind === 'response' ? responseMetadata : null);
    return wrap;
}

/**
 * Reconstruct a parsed view of a request or response body.
 * For a streaming body, run it through the SSE reassembler; for a
 * non-streaming JSON body, normalise once via the format-specific helpers.
 * Returns { messages: [...], usage?: {...}, complete: bool, format?: string }
 *
 * `formatOverride` (optional) is the format string the backend reported
 * for this body (one of the internal tokens: 'chat_completions',
 * 'responses', 'anthropic', 'gemini'). When provided, it bypasses the
 * path/body-shape detection — essential for the response body when an
 * auto-translator has rewritten it into a different format than the
 * client's URL path would suggest.
 */
function buildParsedView(rawBody, path, kind, isStreaming, formatOverride) {
    // Streaming path: let the SSE reassembler walk the body first. The
    // reassembler's own per-event format detection (it locks onto
    // 'anthropic' the moment it sees message_start, etc.) is the most
    // reliable format source for SSE — strictly better than sniffing the
    // first data line, which can be a non-prototypical shape (e.g. an
    // Anthropic message_start event whose `message` block has no
    // `messages[]`/`system`/`content[]` discriminator). The
    // path/formatOverride hints only matter when the SSE body has zero
    // recognisable events (in which case we fall back to them).
    if (isStreaming) {
        const r = new SSEReassembler();
        r.feed(rawBody);
        const snapshot = r.reconstruct();
        const detectedFormat = r._format || formatOverride
            || ((typeof detectRequestFormat === 'function')
                ? detectRequestFormat(path, (function () { try { return JSON.parse(firstSseDataLine(rawBody) || 'null'); } catch (e) { return {}; } })())
                : null);
        if (!detectedFormat) {
            return { messages: [], complete: false, format: null };
        }
        // `complete` reflects whether the stream carried a wire-level
        // terminal marker. A complete-but-empty snapshot is still
        // complete: the inspector must not flash "Stream incomplete"
        // for a refusal-only Anthropic response or a Gemini stream that
        // reported `usageMetadata` but no candidate text.
        const streamComplete = r.complete === true;
        const norm = (kind === 'response')
            ? normalizeResponse(snapshot, path, detectedFormat)
            : null;
        if (norm) return { messages: [norm], usage: norm.usage || null, complete: true, format: detectedFormat };
        // For requests, snapshots from the reassembler don't apply — fall
        // through to the non-streaming parser. Honour the wire-level
        // terminal marker so a complete request stream doesn't flash
        // the incomplete warning either.
        return { messages: [], complete: streamComplete, format: detectedFormat };
    }

    // Non-streaming path: use the override or the body/path detector.
    const format = formatOverride || ((typeof detectRequestFormat === 'function')
        ? detectRequestFormat(path, (function () { try { return JSON.parse(rawBody); } catch (e) { return {}; } })())
        : null);

    if (!format) {
        return { messages: [], complete: false, format: null };
    }

    let parsed;
    try { parsed = JSON.parse(rawBody); }
    catch (e) { return { messages: [], complete: false, format: format, error: 'JSON parse failed' }; }

    if (kind === 'request') {
        const sections = buildRequestSections(parsed, format, path);
        // Legacy callers (and streaming code) still expect a `messages`
        // array. The renderer uses `sections` directly when present and
        // falls back to `messages` otherwise. Synthesise `messages` here
        // so any future caller that only knows the old shape still works.
        const messages = [];
        for (const sec of sections) {
            if (sec.type === 'system') {
                for (const blk of (sec.content || [])) {
                    messages.push({ role: 'system', content: [blk] });
                }
            } else if (sec.type === 'messages') {
                for (const m of (sec.messages || [])) messages.push(m);
            }
        }
        return { messages: messages, sections: sections, complete: true, format: format };
    }

    // response
    const resp = normalizeResponse(parsed, path, format);
    if (!resp) return { messages: [], complete: true, format: format };
    return { messages: [resp], usage: resp.usage || null, complete: true, format: format };
}

// Walk the top-level keys of a parsed request body, emitting a flat
// list of sections the inspector can render in place.
//
// For every format Tresor recognises, the canonical sections are
// emitted in the LLM's processing order rather than raw JSON key
// order:
//
//   - Anthropic Messages:    tools → system → messages
//     (cache prefix hierarchy, per the Anthropic docs:
//     https://platform.claude.com/docs/en/agents-and-tools/tool-use/tool-use-with-prompt-caching)
//
//   - OpenAI Chat Completions: tools → system → messages
//     (OpenAI itself does not document the order — the Chat
//     Completions API is older and the spec doesn't pin a cache
//     hierarchy. We follow the order used by the major chat templates
//     shipped with llama.cpp: the system-role message (which Chat
//     Completions carries inside `messages[]`) is hoisted into a
//     system block, tools are injected at the top of that block (or
//     into a synthetic first user message), and the remaining
//     messages render in raw array order. See e.g.
//     meta-llama-Llama-3.1-8B-Instruct.jinja and Qwen3.5-4B.jinja in
//     llama.cpp/models/templates/, both of which emit "system..." as
//     the first prompt block with tools prepended, then iterate the
//     remaining messages.)
//
//   - OpenAI Responses:      tools → instructions → input[]
//     (server-controlled prefix described at
//     https://openai.com/index/unrolling-the-codex-agent-loop/. The
//     prompt-caching cookbook §4.3 also confirms "Tools ... get
//     injected before developer instructions".)
//
//   - Gemini:                systemInstruction → tools → contents
//     (Google does not publish an explicit cache hierarchy, but the
//     request examples in the official docs (notably the
//     `function_calling.sh` shell snippet on
//     https://ai.google.dev/api/generate-content) consistently order
//     the top-level keys as system_instruction → tools → contents,
//     and the caching guide
//     https://ai.google.dev/gemini-api/docs/caching recommends
//     "putting large and common contents at the beginning of your
//     prompt" for implicit cache hits.)
//
// After the canonical sections are emitted, any remaining top-level
// keys (operational controls like generationConfig, safetySettings,
// temperature, top_p, etc.) are rendered as JSON below the canonical
// blocks so the operator still sees them, just not in the way of the
// LLM-relevant content.
//
// Keys we know how to render:
//   - system / system_instruction: becomes a 'system' section
//   - tools: becomes a 'tools' section
//   - messages / input / contents: becomes a 'messages' section
//   - model, stream, max_tokens, metadata, thinking, output_config, ...
//     are skipped (they're already in the meta header or are
//     operational controls the inspector doesn't need to show again)
//   - anything else: pretty-printed as JSON under its own label
function buildRequestSections(parsed, format, path) {
    const sections = [];
    if (!parsed || typeof parsed !== 'object') return sections;

    // We still call normalizeRequest because it gives us the
    // format-specific flat shapes (system blocks, normalised message
    // list, etc.) without us duplicating the per-format logic.
    // Pass `format` through so the inspector can use the
    // backend-reported request format instead of the path-based guess.
    const req = (typeof normalizeRequest === 'function')
        ? normalizeRequest(parsed, path, format)
        : null;

    // Pre-extract the bits the renderers need so we don't re-parse
    // the body inside the loop.
    const sysBlocks = req ? (Array.isArray(req.system) ? req.system
        : (typeof req.system === 'string' ? [{ type: 'text', text: req.system }] : null)) : null;
    const messages = (req && Array.isArray(req.messages)) ? req.messages : null;
    const tools = extractTools(parsed, format);

    // Detect the request-side message key per format. Different formats
    // store the user/assistant turns under different field names.
    const messageKey = (format === 'gemini') ? 'contents'
        : (format === 'responses') ? 'input'
        : 'messages';

    // Detect the system-prompt field. The Gemini format splits system
    // out into system_instruction / systemInstruction; the others use
    // `system` (string or list).
    const systemKey = (format === 'gemini')
        ? (parsed.system_instruction ? 'system_instruction' : (parsed.systemInstruction ? 'systemInstruction' : null))
        : 'system';

    // Keys we hide from the inspector — they're either redundant with
    // the meta header or are operational controls that don't add
    // value when shown in line with the messages.
    const HIDDEN = {
        model: 1, id: 1, stream: 1, max_tokens: 1, temperature: 1, top_p: 1,
        top_k: 1, stop: 1, metadata: 1, output_config: 1, thinking: 1,
        // Format-specific operational fields
        anthropic_version: 1, metadata_user_id: 1, safety_identifier: 1,
    };

    // Track which canonical keys we've already emitted so the
    // generic fall-through walker below doesn't double-print them.
    const emitted = {};

    if (format === 'anthropic' || format === 'chat_completions') {
        // For both Anthropic Messages and OpenAI Chat Completions,
        // the canonical LLM order is tools → system → messages. For
        // Chat Completions, normalizeRequest has already lifted the
        // system-role message out of `messages[]` into req.system, so
        // we treat it the same as Anthropic's top-level `system`
        // field. Tools come first because the Anthropic cache prefix
        // hierarchy is `tools → system → messages` and the major chat
        // templates (Llama 3, Qwen) also inject tools at the top of
        // the rendered system block.
        if (tools.length) {
            sections.push({ type: 'tools', tools: tools });
            emitted['tools'] = true;
        }
        if (sysBlocks && sysBlocks.length) {
            sections.push({ type: 'system', content: sysBlocks });
            if (systemKey) emitted[systemKey] = true;
        }
        if (messages && messages.length) {
            sections.push({ type: 'messages', messages: messages });
            emitted[messageKey] = true;
        }
    } else if (format === 'responses') {
        // OpenAI Responses cache prefix hierarchy: tools → instructions
        // → input[]. The server-controlled prefix (system message,
        // tools, instructions) comes before the user-controlled input
        // array; tools in particular are injected before developer
        // instructions so any change to them busts the cache.
        if (tools.length) {
            sections.push({ type: 'tools', tools: tools });
            emitted['tools'] = true;
        }
        if (sysBlocks && sysBlocks.length) {
            // sysBlocks is populated from body.instructions by
            // normalizeResponsesRequest — we surface it under the
            // `system` section type the renderer already understands,
            // but mark the *original* JSON key as covered so the
            // generic walk below doesn't double-print it.
            sections.push({ type: 'system', content: sysBlocks });
            emitted['instructions'] = true;
        }
        if (messages && messages.length) {
            sections.push({ type: 'messages', messages: messages });
            emitted[messageKey] = true;
        }
    } else if (format === 'gemini') {
        // Google does not document an explicit prompt-cache hierarchy
        // for the Gemini API, but the official docs use systemInstruction
        // → tools → contents in their request examples (see e.g. the
        // `function_calling.sh` shell snippet on
        // https://ai.google.dev/api/generate-content#function_calling),
        // and the caching guide at
        // https://ai.google.dev/gemini-api/docs/caching recommends
        // "putting large and common contents at the beginning of your
        // prompt" for implicit cache hits, so we honour that convention
        // by placing systemInstruction first. systemKey may be either
        // `system_instruction` (snake_case) or `systemInstruction`
        // (camelCase) depending on the client SDK; null means there
        // was no systemInstruction in the body.
        //
        // NB: A snake_case `system_instruction` body will not surface
        // a system section here because normalizeGeminiRequest only
        // reads `body.systemInstruction` (camelCase). Fixing that
        // belongs in sse-reassembler.js, not here.
        if (sysBlocks && sysBlocks.length && systemKey) {
            sections.push({ type: 'system', content: sysBlocks });
            emitted[systemKey] = true;
        }
        if (tools.length) {
            sections.push({ type: 'tools', tools: tools });
            emitted['tools'] = true;
        }
        if (messages && messages.length) {
            sections.push({ type: 'messages', messages: messages });
            emitted[messageKey] = true;
        }
    }

    // After the canonical sections are emitted, render any remaining
    // top-level keys (operational controls like generationConfig,
    // safetySettings, temperature, etc.) as JSON so they're still
    // visible — just not in front of the LLM-relevant content. We also
    // fall back to this path entirely if the format wasn't recognised
    // above, so an unknown body still renders sensibly.
    const keys = Object.keys(parsed);
    for (const k of keys) {
        if (Object.prototype.hasOwnProperty.call(HIDDEN, k)) continue;
        if (emitted[k]) continue;
        const v = parsed[k];
        if (v == null) continue;
        if (typeof v === 'string' || typeof v === 'number' || typeof v === 'boolean') {
            sections.push({ type: 'json', label: k, value: v });
        } else if (Array.isArray(v) && v.every(x => x == null || typeof x === 'string' || typeof x === 'number' || typeof x === 'boolean')) {
            // Trivial array of scalars — render compactly without
            // wrapping in JSON braces.
            sections.push({ type: 'json', label: k, value: v });
        } else {
            sections.push({ type: 'json', label: k, value: v });
        }
    }

    // If nothing matched (e.g. the format normaliser didn't recognise
    // the body), synthesise a single raw section so the caller still
    // has something to show.
    if (!sections.length) {
        sections.push({ type: 'json', label: 'body', value: parsed });
    }

    return sections;
}

// Pull the available-tool definitions out of a request body, normalised
// into a common {name, description, schema, raw} shape regardless of
// which of the four supported formats the client spoke. Returns an
// empty list when the body has no tools array or the format is
// unknown. The returned order matches the wire order so the inspector
// can render the tools section in the same position the operator would
// see them in the raw body.
//
// Formats handled:
//   - anthropic:      tools: [{name, description, input_schema}, ...]
//   - chat_completions / responses:
//                     tools: [{type:'function', function:{name, description, parameters}}, ...]
//                     (also accepts the bare-function shape {name, description, parameters})
//   - gemini:         tools: [{function_declarations: [{name, description, parameters}, ...]}, ...]
//                     (falls back to {name} per group when no declarations)
function extractTools(body, format) {
    const out = [];
    if (!body || typeof body !== 'object') return out;
    if (format === 'anthropic') {
        const tools = body.tools;
        if (Array.isArray(tools)) {
            for (const t of tools) {
                if (!t || typeof t !== 'object') continue;
                out.push({
                    name: t.name || t.type || '',
                    description: typeof t.description === 'string' ? t.description : '',
                    schema: (t.input_schema && typeof t.input_schema === 'object') ? t.input_schema : {},
                    raw: t,
                });
            }
        }
    } else if (format === 'chat_completions' || format === 'responses') {
        const tools = body.tools;
        if (Array.isArray(tools)) {
            for (const t of tools) {
                if (!t || typeof t !== 'object') continue;
                // OpenAI Chat: {type:'function', function:{...}}.
                // Some clients emit the bare function: {name, description, parameters}.
                const fn = (t.function && typeof t.function === 'object') ? t.function : t;
                const schema = (fn.parameters && typeof fn.parameters === 'object')
                    ? fn.parameters
                    : (fn.input_schema && typeof fn.input_schema === 'object' ? fn.input_schema : {});
                out.push({
                    name: fn.name || fn.type || t.name || t.type || '',
                    description: typeof fn.description === 'string' ? fn.description : '',
                    schema: schema,
                    raw: t,
                });
            }
        }
    } else if (format === 'gemini') {
        const tools = body.tools;
        if (Array.isArray(tools)) {
            for (const tool of tools) {
                if (!tool || typeof tool !== 'object') continue;
                const decls = tool.function_declarations || tool.functionDeclarations;
                if (Array.isArray(decls)) {
                    for (const d of decls) {
                        if (!d || typeof d !== 'object') continue;
                        out.push({
                            name: d.name || '',
                            description: typeof d.description === 'string' ? d.description : '',
                            schema: (d.parameters && typeof d.parameters === 'object') ? d.parameters : {},
                            raw: d,
                        });
                    }
                } else {
                    out.push({
                        name: tool.name || tool.type || '',
                        description: '',
                        schema: {},
                        raw: tool,
                    });
                }
            }
        }
    }
    return out;
}

function firstSseDataLine(s) {
    // Pull the first event's first non-empty data: line so format detection
    // can run on a single sample, which is enough to identify the four
    // supported protocols.
    const lines = s.split(/\r?\n/);
    for (let i = 0; i < lines.length; i++) {
        const line = lines[i];
        if (line.indexOf('data:') !== 0) continue;
        let rest = line.slice(5);
        if (rest.charAt(0) === ' ') rest = rest.slice(1);
        if (rest && rest !== '[DONE]') return rest;
    }
    return null;
}

function buildRawFallback(body) {
    const pre = document.createElement('pre');
    pre.className = 'inspect-pre';
    const ct = (body.content_type || '').toLowerCase();
    if (ct.indexOf('application/json') !== -1) {
        pre.classList.add('json');
        pre.textContent = prettyPrintJSON(body.body);
    } else if (ct.indexOf('text/event-stream') !== -1) {
        pre.classList.add('sse');
        pre.textContent = body.body;
    } else {
        pre.textContent = body.body;
    }
    return pre;
}

function renderParsedMessages(view, responseMetadata) {
    const out = document.createElement('div');
    out.className = 'inspect-parsed';
    appendMessagesGrouped(out, view.messages);
    renderUsageFooter(out, view.usage, responseMetadata);
    return out;
}

// Consecutive tool-result messages (OpenAI Chat role:"tool" turns) are
// grouped into a single card with one TOOL header — same convention as
// Anthropic's tool_result blocks living inside the user turn. Shared by
// the flat message list and the request-section walker so history views
// group consistently everywhere.
function appendMessagesGrouped(out, messages) {
    let i = 0;
    while (i < messages.length) {
        const m = messages[i];
        if (isToolResultMessage(m)) {
            let j = i;
            while (j < messages.length && isToolResultMessage(messages[j])) j++;
            out.appendChild(renderGroupedToolResults(messages.slice(i, j)));
            i = j;
        } else {
            out.appendChild(renderOneMessage(m));
            i++;
        }
    }
}

function isToolResultMessage(m) {
    if (!m) return false;
    const role = (m.role || '').toLowerCase();
    if (role !== 'tool' && role !== 'function') return false;
    // Only group messages that render as pure tool results (no extra
    // text blocks); anything else keeps its own card.
    const blocks = normaliseContentBlocks(m.content).concat(normaliseToolCalls(m.tool_calls));
    if (role === 'tool' && m.tool_call_id) {
        return !blocks.some(function (b) { return b.type !== 'text'; });
    }
    return blocks.length > 0 && blocks.every(function (b) { return b.type === 'tool_result'; });
}

// Render a run of tool-result messages as one .inspect-msg card: single
// TOOL header on top, then each message's content blocks (labelled
// TOOL RESULT boxes) stacked inside the same body.
function renderGroupedToolResults(msgs) {
    const wrap = document.createElement('div');
    wrap.className = 'inspect-msg inspect-flow-toolresult-msg';

    const header = document.createElement('div');
    header.className = 'inspect-msg-header inspect-msg-role-tool';
    header.textContent = 'tool';
    wrap.appendChild(header);

    const body = document.createElement('div');
    body.className = 'inspect-msg-body';
    for (const m of msgs) {
        const rendered = renderOneMessage(m);
        // Strip the per-message wrapper (role header + body) and keep
        // just the content blocks so they share one TOOL card.
        const msgBody = rendered.querySelector('.inspect-msg-body');
        if (msgBody) {
            while (msgBody.firstChild) body.appendChild(msgBody.firstChild);
        }
    }
    wrap.appendChild(body);
    return wrap;
}

function renderUsageFooter(out, usage, metadata) {
    const parts = [];
    // Token counts normally come from the response body (view.usage). A
    // streaming body often carries no usage block, so fall back to the usage
    // the gateway recorded for this request; otherwise the inspector shows
    // only the decode speed and drops the token statistics.
    const u = usage || (metadata && metadata.usage) || {};
    if (u.input_tokens != null) parts.push('<strong>' + esc(u.input_tokens) + '</strong> in');
    if (u.output_tokens != null) parts.push('<strong>' + esc(u.output_tokens) + '</strong> out');
    if (u.cache_read_input_tokens != null) parts.push('<strong>' + esc(u.cache_read_input_tokens) + '</strong> cached');
    else if (u.cached_tokens != null) parts.push('<strong>' + esc(u.cached_tokens) + '</strong> cached');
    if (metadata && metadata.usage_scope !== 'task') {
        if (metadata.decode_tokens_per_second != null) parts.push('<strong>' + esc(Number(metadata.decode_tokens_per_second).toFixed(1)) + '</strong> token/s decode');
        else parts.push('N/A token/s decode');
    }
    if (!parts.length) return;
    const d = document.createElement('div');
    d.className = 'inspect-usage';

    d.innerHTML = parts.join(' · ');
    out.appendChild(d);
}

function renderResponseMetadataFooter(out, metadata) {
    if (!metadata || typeof metadata !== 'object') return;
    renderUsageFooter(out, null, metadata);
}

function renderOneMessage(m) {
    const wrap = document.createElement('div');
    const role = (m.role || 'user').toLowerCase();
    wrap.className = 'inspect-msg';

    const header = document.createElement('div');
    header.className = 'inspect-msg-header inspect-msg-role-' + role;
    header.textContent = role;
    wrap.appendChild(header);

    const body = document.createElement('div');
    body.className = 'inspect-msg-body';

    // Content can be: string, array of blocks, array of OpenAI-style
    // chat parts, image parts, etc. Normalise to a list of content blocks
    // we can render. An assistant turn that made tool calls carries them
    // in a sibling tool_calls array (content is often empty), so fold
    // those in as tool_use blocks to render through the same path.
    let blocks = normaliseContentBlocks(m.content).concat(normaliseToolCalls(m.tool_calls));
    // OpenAI Chat tool results arrive as role:"tool" messages with a plain
    // string content and a tool_call_id sibling. Render them through the
    // tool_result block path so they get the same labelled header as
    // Anthropic tool_result blocks, instead of a bare text block.
    if (role === 'tool' && m.tool_call_id && blocks.length && !blocks.some(b => b.type === 'tool_result')) {
        blocks = [{
            type: 'tool_result',
            is_error: false,
            content: (typeof m.content === 'string') ? m.content : blocks.map(b => b.type === 'text' ? b.text : '').filter(Boolean).join('\n'),
        }];
    }
    if (!blocks.length) {
        const raw = m.raw;
        if (raw) {
            const pre = document.createElement('pre');
            pre.className = 'inspect-block-tool-args';
            pre.textContent = JSON.stringify(raw, null, 2);
            body.appendChild(pre);
        } else {
            body.textContent = '(empty)';
        }
    } else {
        for (const block of blocks) body.appendChild(renderContentBlock(block));
    }
    wrap.appendChild(body);
    return wrap;
}

// normaliseContentBlocks lives in content-normalise.js (loaded as a
// <script> before this file via index.html) so it can be unit-tested
// under Node without dragging in the DOM-heavy app.js. It's exposed
// as the global `normaliseContentBlocks` and called directly where
// needed.


function renderContentBlock(block) {
    const w = document.createElement('div');
    w.className = 'inspect-block';
    if (block.type === 'text') {
        w.appendChild(renderInspectText(block.text, 'text'));
    } else if (block.type === 'thinking') {
        // Thinking blocks are collapsible: collapsed by default. The
        // header row carries the toggle so the toggle target is the
        // whole label area, not just the bullet triangle.
        const header = document.createElement('button');
        header.type = 'button';
        header.className = 'inspect-block-thinking-header';
        header.setAttribute('aria-expanded', 'false');
        const arrow = document.createElement('span');
        arrow.className = 'inspect-block-thinking-arrow';
        arrow.textContent = '\u25B6'; // ▶ collapsed
        const label = document.createElement('span');
        label.className = 'inspect-block-thinking-label';
        label.textContent = 'Thinking';
        header.appendChild(arrow);
        header.appendChild(label);
        const body = document.createElement('div');
        body.className = 'inspect-block-thinking';
        body.appendChild(renderInspectText(block.thinking || block.text || '', 'thinking'));
        header.addEventListener('click', function () {
            const open = header.getAttribute('aria-expanded') === 'true';
            header.setAttribute('aria-expanded', open ? 'false' : 'true');
            body.classList.toggle('open', !open);
            arrow.textContent = open ? '\u25B6' : '\u25BC';
        });
        w.appendChild(header);
        w.appendChild(body);
    } else if (block.type === 'system_reminder') {
        // Injected-by-client block (Claude Code wraps context in
        // <system-reminder>, local commands in <local-command-caveat>,
        // etc.). Render as a small dimmed callout with a label, body
        // verbatim. Collapsed by default because the wrapped content is
        // often long and the user usually just wants to see the
        // surrounding user turn.
        w.className = 'inspect-block inspect-block-system-reminder';
        const header = document.createElement('button');
        header.type = 'button';
        header.className = 'inspect-block-system-reminder-header';
        header.setAttribute('aria-expanded', 'false');
        const arrow = document.createElement('span');
        arrow.className = 'inspect-block-system-reminder-arrow';
        arrow.textContent = '\u25B6';
        const label = document.createElement('span');
        label.className = 'inspect-block-system-reminder-label';
        label.textContent = block.label || 'Injected';
        const tagBadge = document.createElement('span');
        tagBadge.className = 'inspect-block-system-reminder-tag';
        tagBadge.textContent = '<' + (block.tag || 'injected') + '>';
        header.appendChild(arrow);
        header.appendChild(label);
        header.appendChild(tagBadge);
        const body = document.createElement('div');
        body.className = 'inspect-block-system-reminder-body';
        body.appendChild(renderInspectText(block.text || '', 'system_reminder'));
        header.addEventListener('click', function () {
            const open = header.getAttribute('aria-expanded') === 'true';
            header.setAttribute('aria-expanded', open ? 'false' : 'true');
            body.classList.toggle('open', !open);
            arrow.textContent = open ? '\u25B6' : '\u25BC';
        });
        w.appendChild(header);
        w.appendChild(body);
    } else if (block.type === 'tool_use') {
        const name = document.createElement('div');
        name.className = 'inspect-block-tool-name';
        name.textContent = block.name ? ('Tool call: ' + block.name) : 'Tool call';
        const args = document.createElement('pre');
        args.className = 'inspect-block-tool-args';
        const input = block.input;
        args.textContent = (input && typeof input === 'object')
            ? JSON.stringify(input, null, 2)
            : (typeof input === 'string' ? input : '');
        w.appendChild(name); w.appendChild(args);
    } else if (block.type === 'tool_result') {
        // Anthropic tool_result block: a labelled body. The body is
        // either a string (most bash/file outputs) or an array of
        // blocks (when a tool returned images, e.g. a screenshot from
        // a headless browser).
        w.className = 'inspect-block inspect-block-tool-result'
            + (block.is_error ? ' inspect-block-tool-result-error' : '');
        const header = document.createElement('div');
        header.className = 'inspect-block-tool-result-header';
        const label = document.createElement('span');
        label.className = 'inspect-block-tool-result-label';
        label.textContent = block.is_error ? 'Tool result (error)' : 'Tool result';
        header.appendChild(label);
        w.appendChild(header);
        const body = document.createElement('div');
        body.className = 'inspect-block-tool-result-body';
        // Empty results get a quiet "(empty)" marker so the operator
        // can tell the tool returned nothing from a missing block.
        if (block.content == null || block.content === '') {
            body.textContent = '(empty result)';
            body.classList.add('inspect-block-tool-result-empty');
        } else if (typeof block.content === 'string') {
            body.appendChild(renderInspectText(block.content, 'tool_result'));
        } else if (Array.isArray(block.content)) {
            for (const c of block.content) {
                if (c == null) continue;
                if (typeof c === 'string') {
                    body.appendChild(renderInspectText(c, 'tool_result'));
                    // Note: was a <pre> for monospace alignment, but markdown rendering
                    // expects block-flow elements. renderInspectText returns a <div>; we
                    // rely on .inspect-md styling to keep readability.
                } else if (typeof c === 'object') {
                    if (c.type === 'text' || c.text != null) {
                        body.appendChild(renderInspectText(c.text || '', 'tool_result'));
                    } else if (c.type === 'image' || c.type === 'input_image' || c.type === 'image_url') {
                        const imgWrap = document.createElement('div');
                        imgWrap.className = 'inspect-block-tool-result-image';
                        const url = (c.image_url && c.image_url.url) || c.url || c.source_url;
                        if (url) {
                            const img = document.createElement('img');
                            img.src = url;
                            img.alt = '(tool result image)';
                            imgWrap.appendChild(img);
                        } else {
                            imgWrap.textContent = '(image — no url)';
                        }
                        body.appendChild(imgWrap);
                    } else {
                        const pre = document.createElement('pre');
                        pre.className = 'inspect-block-tool-result-pre';
                        pre.textContent = JSON.stringify(c, null, 2);
                        body.appendChild(pre);
                    }
                }
            }
        } else {
            // Object content (rare). Dump as JSON for visibility.
            const pre = document.createElement('pre');
            pre.className = 'inspect-block-tool-result-pre';
            pre.textContent = JSON.stringify(block.content, null, 2);
            body.appendChild(pre);
        }
        w.appendChild(body);
    } else if (block.type === 'image') {
        const img = document.createElement('div');
        img.className = 'inspect-block-image';
        if (block.url) {
            const i = document.createElement('img');
            i.src = block.url;
            i.alt = '(image)';
            img.appendChild(i);
        } else {
            img.textContent = '(image)';
        }
        w.appendChild(img);
    } else {
        // raw / unknown
        const pre = document.createElement('pre');
        pre.className = 'inspect-block-tool-args';
        pre.textContent = JSON.stringify(block.value || block, null, 2);
        w.appendChild(pre);
    }
    return w;
}

// Render the 'Available Tools' section. Each tool is collapsed by
// default (name + short description only); clicking the header expands
// it to reveal the full description (run through the markdown pipeline
// when the toggle is on) and the input_schema pretty-printed as JSON.
//
// Long descriptions get truncated in the collapsed state to keep the
// inspector scannable. We pick a single-line cut and append an ellipsis
// so the operator can see at a glance how meaty each tool's docs are.
function renderToolsSection(tools) {
    const wrap = document.createElement('div');
    wrap.className = 'inspect-tools';

    if (!tools || !tools.length) {
        const empty = document.createElement('div');
        empty.className = 'inspect-tools-empty';
        empty.textContent = '(no tools)';
        wrap.appendChild(empty);
        return wrap;
    }

    const summary = document.createElement('div');
    summary.className = 'inspect-tools-summary';
    summary.textContent = 'Available Tools (' + tools.length + ')';
    wrap.appendChild(summary);

    const list = document.createElement('div');
    list.className = 'inspect-tools-list';
    for (const t of tools) list.appendChild(renderToolCard(t));
    wrap.appendChild(list);

    return wrap;
}

function renderToolCard(tool) {
    const card = document.createElement('div');
    card.className = 'inspect-tool';

    const header = document.createElement('button');
    header.type = 'button';
    header.className = 'inspect-tool-header';
    header.setAttribute('aria-expanded', 'false');

    const arrow = document.createElement('span');
    arrow.className = 'inspect-tool-arrow';
    arrow.textContent = '▶'; // collapsed

    const name = document.createElement('span');
    name.className = 'inspect-tool-name';
    name.textContent = tool.name || '(unnamed)';

    const desc = document.createElement('span');
    desc.className = 'inspect-tool-desc';
    desc.textContent = shortDescription(tool.description);

    header.appendChild(arrow);
    header.appendChild(name);
    header.appendChild(desc);
    card.appendChild(header);

    const body = document.createElement('div');
    body.className = 'inspect-tool-body';

    if (tool.description) {
        // The full description often comes from a tool author and
        // contains markdown (headings, code fences, lists). Pipe it
        // through renderInspectText so the markdown toggle on the
        // inspector header controls formatting here too.
        const descWrap = document.createElement('div');
        descWrap.className = 'inspect-tool-desc-full';
        descWrap.appendChild(renderInspectText(tool.description, 'tool_description'));
        body.appendChild(descWrap);
    }

    if (tool.schema && Object.keys(tool.schema).length) {
        const schemaHeader = document.createElement('div');
        schemaHeader.className = 'inspect-tool-schema-header';
        schemaHeader.textContent = 'Input schema';
        body.appendChild(schemaHeader);

        const pre = document.createElement('pre');
        pre.className = 'inspect-tool-schema';
        pre.textContent = JSON.stringify(tool.schema, null, 2);
        body.appendChild(pre);
    }

    header.addEventListener('click', function () {
        const open = header.getAttribute('aria-expanded') === 'true';
        header.setAttribute('aria-expanded', open ? 'false' : 'true');
        body.classList.toggle('open', !open);
        arrow.textContent = open ? '▶' : '▼';
    });
    card.appendChild(body);

    return card;
}

// Compact one-line description for the collapsed card header. Tries
// the first sentence (split on '. ' or newline), then falls back to a
// character-based truncation. The full text is always preserved in
// the expanded view, so this is just a UI hint.
function shortDescription(desc) {
    if (!desc) return '';
    const s = String(desc).replace(/\s+/g, ' ').trim();
    if (!s) return '';
    if (s.length <= 120) return s;
    // Prefer a sentence boundary if it falls in the first 200 chars.
    const sentenceEnd = s.search(/[.!?]\s/);
    if (sentenceEnd > 30 && sentenceEnd < 200) {
        return s.slice(0, sentenceEnd + 1) + ' …';
    }
    return s.slice(0, 117) + '…';
}

// Walk a list of parsed-body sections in their original document
// order, rendering each through the matching dispatch. The request
// side now returns a section list (buildParsedView) so the tools[]
// array lands at its actual JSON index instead of being hoisted
// below the message list.
//
// section shapes:
//   { type: 'system',      content: [block, ...] }     // existing system block(s)
//   { type: 'tools',       tools: [{name, description, schema, raw}, ...] }
//   { type: 'messages',    messages: [...] }            // existing message list (incl. usage)
//   { type: 'usage',       usage: {...} }              // token-usage footer (messages carries its own)
//   { type: 'json',        value: <unknown object> }   // pretty-printed JSON for unhandled top-level keys
//   { type: 'skip' }                                    // placeholder, no output (e.g. model)
function renderParsedSections(sections, format, responseMetadata) {
    const out = document.createElement('div');
    out.className = 'inspect-parsed';
    // For Anthropic and OpenAI Responses APIs, the canonical sections
    // (tools / system / instructions / messages / input) are emitted in
    // the LLM's prompt-cache processing order, NOT the raw JSON key
    // order. Surface a small banner with a tooltip so operators
    // understand why the parsed view may not mirror the raw bytes.
    const orderTooltipKey = (format === 'anthropic') ? 'inspect.llm_order_anthropic'
        : (format === 'chat_completions') ? 'inspect.llm_order_chat_completions'
        : (format === 'gemini') ? 'inspect.llm_order_gemini'
        : (format === 'responses') ? 'inspect.llm_order_responses'
        : null;
    if (orderTooltipKey) {
        const note = document.createElement('div');
        note.className = 'inspect-order-note';
        const label = document.createElement('span');
        label.textContent = 'Display order: LLM processing order';
        note.appendChild(label);
        note.appendChild(makeHelpIcon(tooltipTexts[orderTooltipKey]));
        out.appendChild(note);
    }
    for (const sec of sections) {
        if (!sec || sec.type === 'skip') continue;
        if (sec.type === 'system') {
            // One or more system turns — render each as its own
            // .inspect-msg (consistent with the old behaviour where
            // an Anthropic request with two system blocks became two
            // system messages).
            for (const blk of (sec.content || [])) {
                out.appendChild(renderOneMessage({ role: 'system', content: [blk] }));
            }
        } else if (sec.type === 'tools') {
            out.appendChild(renderToolsSection(sec.tools || []));
        } else if (sec.type === 'messages') {
            appendMessagesGrouped(out, sec.messages || []);
            renderUsageFooter(out, sec.usage, responseMetadata);
            responseMetadata = null;
        } else if (sec.type === 'json') {
            const wrap = document.createElement('div');
            wrap.className = 'inspect-section-json';
            if (sec.label) {
                const h = document.createElement('div');
                h.className = 'inspect-section-json-label';
                h.textContent = sec.label;
                wrap.appendChild(h);
            }
            const pre = document.createElement('pre');
            pre.className = 'inspect-pre json';
            pre.textContent = prettyPrintJSON(JSON.stringify(sec.value));
            wrap.appendChild(pre);
            out.appendChild(wrap);
        }
    }
    renderResponseMetadataFooter(out, responseMetadata);
    return out;
}

// Render a free-text body. Default is plain textContent (preserves
// the historical behaviour where the operator sees the exact bytes the
// client sent). When the markdown toggle is on, pipe the text through
// marked -> DOMPurify so the operator sees the formatted result while
// staying safe against XSS in untrusted LLM output. CSS targets the
// returned element via `.inspect-md` for spacing overrides.
function renderInspectText(text, kind) {
    const s = text == null ? '' : String(text);
    if (!currentInspectMarkdown || kind === 'tool_result') {
        // Tool result bodies are operational output (file contents, shell
        // output, JSON dumps). Always render as plain monospace text —
        // skip the markdown pipeline even when the operator has markdown
        // rendering enabled, so the block reads the same as the matching
        // tool_use args block and never mangles literal # / * / _ chars.
        const pre = document.createElement('pre');
        pre.className = 'inspect-block-tool-result-pre';
        pre.textContent = s;
        return pre;
    }
    const wrap = document.createElement('div');
    wrap.className = 'inspect-md inspect-md-' + (kind || 'text');
    try {
        // marked v12 exposes marked.parse(); DOMPurify strips scripts,
        // on* handlers, and javascript:/data: URLs.
        const rawHtml = (window.marked && typeof window.marked.parse === 'function')
            ? window.marked.parse(s, { gfm: true, breaks: true })
            : null;
        const safe = (window.DOMPurify && typeof window.DOMPurify.sanitize === 'function')
            ? DOMPurify.sanitize(rawHtml != null ? rawHtml : esc(s), {
                USE_PROFILES: { html: true },
                ADD_ATTR: ['target', 'rel'],
            })
            : esc(s);
        wrap.innerHTML = safe;
        // Force links to open in a new tab so the inspector stays open.
        // DOMPurify strips href=javascript: but doesn't add rel/target.
        wrap.querySelectorAll('a').forEach(function (a) {
            a.setAttribute('target', '_blank');
            a.setAttribute('rel', 'noopener noreferrer');
        });
        return wrap;
    } catch (e) {
        // Library missing or threw — fall back to plain text so the
        // operator still sees the body.
        const pre = document.createElement('div');
        pre.className = 'inspect-text-plain';
        pre.textContent = s;
        return pre;
    }
}

/**
 * Fetch recent log entries via REST API (used for initial load).
 */
async function fetchLogs() {
    try {
        logEntries = await api('/logs');
        renderLogStream(logEntries);
    } catch (err) {
        // If the endpoint doesn't exist (old server) or auth fails, skip logs
    }
}

/**
 * Connect to the SSE log stream. Called when the Logs tab becomes active.
 * ponytail: EventSource auto-reconnects; only reconnect manually when the
 * browser has given up (CLOSED) so we can rebuild ordering.
 */
function connectLogStream() {
    if (logSSE) return; // already connected

    const badge = document.getElementById('log-status-badge');
    const url = API_BASE + '/logs/stream';

    try { logSSE = new EventSource(url); }
    catch {
        if (badge) { badge.textContent = '✗ Offline'; badge.style.background = 'var(--color-danger)'; }
        return;
    }

    if (badge) { badge.textContent = '● Live'; badge.style.background = 'var(--color-success)'; }

    logPaused = false;
    const pauseBtn = document.getElementById('btn-pause-logs');
    if (pauseBtn) pauseBtn.textContent = '⏸ Pause';

    logSSE.addEventListener('log', function (e) {
        let entry;
        try { entry = JSON.parse(e.data); } catch { return; }
        if (logEntries.some(e2 => e2.id === entry.id)) return;
        // Insert newest-first by id: SSE replay batches arrive newest-first,
        // so a blind unshift would reverse the batch (oldest ends up on top).
        let idx = logEntries.findIndex(e2 => e2.id < entry.id);
        if (idx === -1) idx = logEntries.length;
        logEntries.splice(idx, 0, entry);
        if (logEntries.length > 500) logEntries.pop(); // drop oldest
        if (logPaused) return; // paused: array-only insert (unchanged behavior)
        insertLogEntry(entry, idx, true);
    });

    logSSE.addEventListener('config', function (e) {
        let cfg;
        try { cfg = JSON.parse(e.data); } catch { return; }
        const indicator = document.getElementById('log-level-indicator');
        if (cfg.level && indicator) {
            indicator.textContent = 'Level: ' + cfg.level.charAt(0).toUpperCase() + cfg.level.slice(1);
            const colors = { debug: '#4a5568', info: '#1a5ab8', warn: '#d49e00', error: '#c53030' };
            indicator.style.background = colors[cfg.level] || colors.info;
            indicator.style.display = '';
        }
    });

    logSSE.addEventListener('error', function () {
        if (!logSSE) return;
        if (logSSE.readyState === EventSource.CLOSED) {
            logSSE.close();
            logSSE = null;
            fetchLogs();
            connectLogStream();
            return;
        }
        if (badge) { badge.textContent = '⟳ Reconnecting'; badge.style.background = '#d49e00'; }
    });
}

/**
 * Disconnect the SSE log stream. Called when the Logs tab becomes inactive.
 */
function disconnectLogStream() {
    if (logSSE) {
        logSSE.close();
        logSSE = null;
    }
    logPaused = false;
    const badge = document.getElementById('log-status-badge');
    if (badge) { badge.textContent = '◝ Disconnected'; badge.style.background = '#6c757d'; }
    const pauseBtn = document.getElementById('btn-pause-logs');
    if (pauseBtn) pauseBtn.textContent = '⏸ Pause';
}

/**
 * Render the full log stream from an array of entries (newest first).
 */
function renderLogStream(entries) {
    const container = document.getElementById('logs-stream');
    if (!container) return;
    container.innerHTML = '';
    entries.forEach(function (entry) {
        const div = buildLogEntry(entry, false);
        container.appendChild(div);
    });
}

/**
 * Highlight quoted identifiers in a debug log message so the same model/alias
 * distinctions used in request lines apply to system messages too.
 *
 * Debug messages use printf-style %q quoting: `model "X"`, `alias "Y"`, etc.
 * We tokenize the message by alternating plain text and "quoted" runs, then
 * assign a class based on the preceding keyword (model/alias/downstream).
 */
function highlightDebugMessage(message) {
    if (!message) return '';
    let out = '';
    let i = 0;
    let lastKeyword = '';
    while (i < message.length) {
        const ch = message[i];
        if (ch === '"') {
            // Find closing quote (no escaping in these messages)
            let j = i + 1;
            while (j < message.length && message[j] !== '"') j++;
            const value = message.slice(i + 1, j);
            const cls = debugClassForKeyword(lastKeyword);
            out += cls
                ? '<span class="' + cls + '">' + esc(value) + '</span>'
                : esc(value);
            i = j + 1;
            lastKeyword = '';
        } else {
            // Accumulate plain text up to the next quote, capturing the last
            // word before the quote so we can classify the quoted value.
            let j = i;
            while (j < message.length && message[j] !== '"') j++;
            const segment = message.slice(i, j);
            out += esc(segment);
            const wordMatch = segment.match(/(\w+)\s*$/);
            if (wordMatch) lastKeyword = wordMatch[1].toLowerCase();
            i = j;
        }
    }
    return out;
}

function debugClassForKeyword(keyword) {
    if (keyword === 'model') return 'log-model-input';
    if (keyword === 'alias') return 'log-alias';
    // Debug messages quote the target endpoint as `provider "X"`. Older log
    // lines captured before the rename still say `downstream "X"`.
    if (keyword === 'provider' || keyword === 'downstream') return 'log-downstream';
    return '';
}

/**
 * Build a log entry DOM element (a <div> with timestamp, level badge, message).
 */
function buildLogEntry(entry, isNew) {
    const div = document.createElement('div');
    div.className = 'log-entry';
    div.dataset.id = entry.id;
    if (isNew) div.classList.add('new');
    // When the inspector is enabled, every log row is clickable. We do
    // this via a delegated click handler on the container (see
    // setupLogInspect) rather than per-row listeners, so streaming SSE
    // updates do not pile up listeners.
    if (capturePayloadsEnabled && entry.id !== undefined && entry.level !== 'debug') {
        // Only request-level entries (not debug system messages) get the
        // clickable class. Debug entries are router/rule/pipeline trace
        // messages, not full request/response captures — clicking them
        // would just open the modal with "not captured" noise.
        div.classList.add('clickable');
        div.title = 'Click to inspect raw request and response';
    }

    // Timestamp
    const timeSpan = document.createElement('span');
    timeSpan.className = 'log-time';
    timeSpan.textContent = formatTime(entry.timestamp);
    div.appendChild(timeSpan);

    // Level badge
    const levelBadge = document.createElement('span');
    const level = entry.level || 'info';
    levelBadge.className = 'log-level log-level-' + level;
    levelBadge.textContent = level;
    div.appendChild(levelBadge);

    // Message body
    const msgDiv = document.createElement('div');
    msgDiv.className = 'log-msg';

    if (entry.level === 'debug') {
        div.classList.add('log-debug');
        msgDiv.innerHTML = '&#9670; ' + highlightDebugMessage(entry.message || '');
    } else {
        div.classList.add('log-request');

        const parts = [];

        // Method + Path
        if (entry.method || entry.path) {
            parts.push('<span class="log-method-path">' + esc((entry.method || '') + ' ' + (entry.path || '')).trim() + '</span>');
        }

        // Model chain: input-model -> resolved-model
        if (entry.model) {
            let modelPart = '<span class="log-model-input">' + esc(entry.model) + '</span>';
            if (entry.resolved_model && entry.resolved_model !== entry.model) {
                modelPart += ' <span class="log-arrow">&rarr;</span> <span class="log-model-resolved">' + esc(entry.resolved_model) + '</span>';
            }
            parts.push(modelPart);
        }

        // Downstream
        if (entry.downstream_name) {
            parts.push('<span class="log-downstream">' + esc(entry.downstream_name) + '</span>');
        } else if (entry.downstream_id) {
            parts.push('<span class="log-downstream">' + esc(entry.downstream_id) + '</span>');
        }

        // Alias group
        if (entry.alias_group) {
            parts.push('via <span class="log-alias">' + esc(entry.alias_group) + '</span>');
        }

        // Status code with color class
        let statusClass = 'log-status-ok';
        if (entry.status >= 500) {
            statusClass = 'log-status-error';
            div.classList.add('log-error');
        } else if (entry.status >= 400) {
            statusClass = 'log-status-warn';
            div.classList.add('log-warn');
        }
        parts.push('<span class="' + statusClass + '">' + entry.status + '</span>');

        // Duration
        const dur = formatDuration(entry.duration);
        if (dur && dur !== '') {
            parts.push(dur);
        }

        // Error
        if (entry.error) {
            parts.push('<span style="color:var(--danger-hover);">ERR: ' + esc(entry.error) + '</span>');
        }

        // Cache hit rate (only when the inspector / capture_payloads is
        // enabled). The engine emits a sparse `usage` block on the wire
        // that mirrors the same shape the inspect view passes to
        // normalizeUsage — so we compute the rate via the shared helper
        // (window.cacheRateFromUsage) rather than a duplicate formula.
        // That keeps the Logs tab and the inspect view's footer in
        // lockstep: changing how cache is computed only requires
        // changing one helper.
        //   - inspector off, entry has no usage → hide suffix line.
        //   - inspector on, no usage block → "cache N/A".
        //   - inspector on, usage present → "cache X%".
        if (capturePayloadsEnabled) {
            const rate = window.cacheRateFromUsage(entry.usage);
            if (typeof rate === 'number' && !isNaN(rate)) {
                const pct = Math.round(rate * 100);
                parts.push('<span class="log-cache">cache ' + pct + '%</span>');
            } else {
                parts.push('<span class="log-cache log-cache-na">cache N/A</span>');
            }
        }

        msgDiv.innerHTML = parts.join(' ');
    }

    div.appendChild(msgDiv);
    return div;
}

/**
 * Insert a log entry into the stream at position idx (newest first).
 * Assumes logEntries is already updated and mirrors the DOM.
 */
function insertLogEntry(entry, idx, isNew) {
    const container = document.getElementById('logs-stream');
    if (!container) return;

    const div = buildLogEntry(entry, isNew);
    if (idx < container.children.length) container.insertBefore(div, container.children[idx]);
    else container.appendChild(div);

    while (container.children.length > 500) container.removeChild(container.lastChild);

    if (isNew) setTimeout(() => div.classList.remove('new'), 600);
}

/**
 * Clear all log entries from the stream and memory.
 */
window.clearLogEntries = function () {
    const container = document.getElementById('logs-stream');
    if (container) container.innerHTML = '';
    logEntries = [];
};

/**
 * Filter log entries by search text.
 */
function applyLogFilter(query) {
    const container = document.getElementById('logs-stream');
    if (!container) return;
    const q = query.toLowerCase();

    container.querySelectorAll('.log-entry').forEach(function (div) {
        const id = parseInt(div.dataset.id, 10);
        const entry = logEntries.find(function (e) { return e.id === id; });
        if (!entry) { div.style.display = 'none'; return; }

        const text = [entry.model, entry.resolved_model, entry.path, entry.downstream_name,
            entry.downstream_id, entry.error, entry.alias_group, entry.method,
            String(entry.status), entry.message, entry.level].join(' ').toLowerCase();
        div.style.display = (q === '' || text.indexOf(q) !== -1) ? '' : 'none';
    });
}

/**
 * Log filter input handler.
 */
document.getElementById('log-filter-input').addEventListener('input', function () {
    applyLogFilter(this.value);
});

/**
 * Toggle pause/resume of log rendering.
 * Keeps the SSE connection alive — only stops rendering new rows.
 */
window.toggleLogPause = function () {
    logPaused = !logPaused;
    const btn = document.getElementById('btn-pause-logs');
    const badge = document.getElementById('log-status-badge');
    if (btn) {
        btn.textContent = logPaused ? '▶ Resume' : '⏸ Pause';
    }
    if (badge) {
        if (logPaused) {
            badge.textContent = '⏸ Paused';
            badge.style.background = '#d49e00';
        } else if (logSSE && logSSE.readyState === EventSource.OPEN) {
            badge.textContent = '● Live';
            badge.style.background = 'var(--color-success)';
        } else {
            badge.textContent = '✗ Offline';
            badge.style.background = 'var(--color-danger)';
        }
    }
    // When resuming, send a visual cue
    if (!logPaused && badge) {
        badge.style.transition = 'color 0.3s';
        badge.textContent = '● Live';
        setTimeout(function () { badge.style.transition = ''; }, 300);
    }
};

/**
 * Format a timestamp to a readable time string.
 * ponytail: ISO timestamps already contain HH:MM:SS at slice 11..19; numeric
 * timestamps still need the padStart dance.
 */
function formatTime(ts) {
    if (!ts) return '—';
    const d = new Date(ts);
    if (isNaN(d.getTime())) return String(ts);
    return d.toLocaleTimeString('en-US', { hour12: false });
}

/**
 * Format a duration in milliseconds to a readable string.
 */
function formatDuration(ms) {
    if (ms == null || ms === 0) return '';
    if (ms < 1000) return Math.round(ms) + 'ms';
    if (ms < 60000) return (ms / 1000).toFixed(1) + 's';
    const mins = Math.floor(ms / 60000);
    const secs = ((ms % 60000) / 1000).toFixed(1);
    return mins + 'm' + secs + 's';
}

// ---- Dashboard ----
let dashboardCurrentRange = 'last_7_days';
let dashboardInitialized = false;
let dashboardActive = false;
let dashboardRefreshTimer = null;
// Refreshes allowance readings, but only while the providers tab is open.
let quotaRefreshTimer = null;
// The read triggered by opening the provider list, while it is still running.
let _quotaReadInFlight = null;

function initDashboard() {
    if (dashboardInitialized) return;
    dashboardInitialized = true;

    // Default the highlighted preset to "last_7_days" on first load.
    document.querySelectorAll('#dashboard-range-selector .range-preset').forEach(btn => {
        btn.classList.toggle('active', btn.dataset.range === dashboardCurrentRange);
    });

    // Range preset buttons (delegated so we don't re-bind after re-render).
    document.getElementById('dashboard-range-selector').addEventListener('click', function (e) {
        const btn = e.target.closest('.range-preset');
        if (!btn) return;
        document.querySelectorAll('#dashboard-range-selector .range-preset').forEach(b => b.classList.remove('active'));
        btn.classList.add('active');
        dashboardCurrentRange = btn.dataset.range;
        loadDashboard(dashboardCurrentRange);
    });

    // Custom date range apply button.
    const apply = document.getElementById('range-apply');
    if (apply) {
        apply.addEventListener('click', function () {
            const from = document.getElementById('range-from').value;
            const to = document.getElementById('range-to').value;
            if (!from || !to) {
                showToast('Please select both From and To dates');
                return;
            }
            if (from > to) {
                showToast('From date must be before To date');
                return;
            }
            // De-activate any preset; the active style signals "custom range".
            document.querySelectorAll('#dashboard-range-selector .range-preset').forEach(b => b.classList.remove('active'));
            dashboardCurrentRange = 'custom';
            loadDashboard('custom');
        });
    }
}

async function loadDashboard(range, silent) {
    if (range) dashboardCurrentRange = range;
    let url = '/stats';
    if (dashboardCurrentRange === 'custom') {
        const from = document.getElementById('range-from').value;
        const to = document.getElementById('range-to').value;
        if (!from || !to) {
            showToast('Please select both From and To dates');
            return;
        }
        url += '?range=custom&from=' + encodeURIComponent(from) + '&to=' + encodeURIComponent(to);
    } else {
        url += '?range=' + encodeURIComponent(dashboardCurrentRange);
    }

    // Reset to a "loading" state before fetch so the user sees feedback.
    // Silent (periodic) refreshes skip this so the numbers can animate in
    // place instead of flashing to "—".
    if (!silent) setDashboardLoading();

    try {
        const data = await api(url);
        renderDashboardSummary(data.total || {}, data.capture_payloads, data.models || [], data.providers || [], data.ips || []);
        renderDashboardSeries(data.series || []);
        renderDashboardModels(data.models || [], data.capture_payloads);
        renderDashboardProviders(data.providers || [], data.capture_payloads);
        renderDashboardIPs(data.ips || [], data.capture_payloads);
    } catch (err) {
        renderDashboardError(err.message || String(err));
    }
}

function setDashboardLoading() {
    document.getElementById('dash-total-tokens').textContent = '—';
    document.getElementById('dash-total-tokens-detail').textContent = '';
    document.getElementById('dash-cache-rate').textContent = 'N/A';
    document.getElementById('dash-cache-rate').classList.add('summary-na');
    document.getElementById('dash-cache-rate-detail').textContent = '';
    document.getElementById('dash-requests').textContent = '—';
    document.getElementById('dash-top-provider').textContent = '—';
    document.getElementById('dash-top-provider').classList.add('summary-na');
    document.getElementById('dash-top-provider-detail').textContent = '';
    document.getElementById('dash-top-model').textContent = '—';
    document.getElementById('dash-top-model').classList.add('summary-na');
    document.getElementById('dash-top-model-detail').textContent = '';
    document.getElementById('dash-top-ip').textContent = '—';
    document.getElementById('dash-top-ip').classList.add('summary-na');
    document.getElementById('dash-top-ip-detail').textContent = '';
    document.getElementById('dash-token-chart').innerHTML = '<div class="chart-empty">Loading…</div>';
    document.getElementById('dash-models-body').innerHTML =
        '<tr><td colspan="8" class="loading">Loading…</td></tr>';
    document.getElementById('dash-providers-body').innerHTML =
        '<tr><td colspan="8" class="loading">Loading…</td></tr>';
    document.getElementById('dash-ips-body').innerHTML =
        '<tr><td colspan="7" class="loading">Loading…</td></tr>';
}

function renderDashboardError(msg) {
    document.getElementById('dash-total-tokens').textContent = '—';
    document.getElementById('dash-cache-rate').textContent = '—';
    document.getElementById('dash-requests').textContent = '—';
    document.getElementById('dash-top-provider').textContent = '—';
    document.getElementById('dash-top-model').textContent = '—';
    document.getElementById('dash-top-ip').textContent = '—';
    document.getElementById('dash-token-chart').innerHTML =
        '<div class="chart-empty">Error: ' + esc(msg) + '</div>';
    document.getElementById('dash-models-body').innerHTML =
        '<tr><td colspan="8" class="loading">Error: ' + esc(msg) + '</td></tr>';
    document.getElementById('dash-providers-body').innerHTML =
        '<tr><td colspan="8" class="loading">Error: ' + esc(msg) + '</td></tr>';
    document.getElementById('dash-ips-body').innerHTML =
        '<tr><td colspan="7" class="loading">Error: ' + esc(msg) + '</td></tr>';
}

function renderDashboardSummary(total, captureOn, models, providers, ips) {
    const totalIn = total.input_tokens || 0;
    const totalOut = total.output_tokens || 0;
    const totalTok = totalIn + totalOut;

    const totalEl = document.getElementById('dash-total-tokens');
    totalEl.classList.remove('summary-na');
    tweenNumber(totalEl, totalTok, v => fmtNum(Math.round(v)));

    const detailEl = document.getElementById('dash-total-tokens-detail');
    if (totalTok > 0) {
        detailEl.textContent = 'in: ' + fmtNum(totalIn) + '  ·  out: ' + fmtNum(totalOut);
    } else {
        detailEl.textContent = captureOn ? 'No data in this range' : 'Enable Capture Payloads in Settings';
    }

    const cacheEl = document.getElementById('dash-cache-rate');
    const cacheDetailEl = document.getElementById('dash-cache-rate-detail');
    cacheEl.classList.remove('summary-na');
    if (!captureOn) {
        cacheEl.textContent = 'N/A';
        cacheEl._prevNum = null;
        cacheEl.classList.add('summary-na');
        cacheDetailEl.textContent = 'Enable Capture Payloads in Settings to track';
    } else if (total.cache_hit_rate == null) {
        cacheEl.textContent = '—';
        cacheEl._prevNum = null;
        cacheEl.classList.add('summary-na');
        cacheDetailEl.textContent = 'No cache data in this range';
    } else {
        const pct = (total.cache_hit_rate * 100);
        tweenNumber(cacheEl, pct, v => v.toFixed(1) + '%');
        cacheDetailEl.textContent = pct >= 50 ? 'Cache is helping' : 'Cache hits are low';
    }

    const reqEl = document.getElementById('dash-requests');
    tweenNumber(reqEl, total.requests || 0, v => fmtNum(Math.round(v)));

    // Top Provider card — mirror of Top Model: first row of the per-downstream
    // aggregate. Icon resolves using the human-friendly Name (same convention
    // as the Providers tab — auto-generated UUID ids like "23695a12" don't
    // pattern-match in the icon table, but names like "Anthropic" or
    // "Minimax" do via the first-segment fallback). Falls back to the ID
    // only if the Name is empty.
    const topProvEl = document.getElementById('dash-top-provider');
    const topProvDetailEl = document.getElementById('dash-top-provider-detail');
    topProvEl.classList.remove('summary-na', 'summary-long');
    if (providers && providers.length > 0) {
        const top = providers[0];
        const provLabel = top.name || top.downstream_id || '—';
        topProvEl.innerHTML = iconHTMLFor({ icon: top.icon, name: provLabel }) +
            '<span class="summary-icon-name">' + esc(provLabel) + '</span>';
        const topTotal = (top.input_tokens || 0) + (top.output_tokens || 0);
        topProvDetailEl.textContent = fmtNum(topTotal) + ' tokens · ' +
            fmtNum(top.request_count || 0) + ' reqs';
        flashCard(topProvEl, provLabel);
    } else {
        topProvEl.innerHTML = '<span>—</span>';
        topProvEl.classList.add('summary-na');
        topProvDetailEl.textContent = '';
    }

    // Top Model card.
    const topEl = document.getElementById('dash-top-model');
    const topDetailEl = document.getElementById('dash-top-model-detail');
    topEl.classList.remove('summary-na', 'summary-long');
    if (models && models.length > 0) {
        const top = models[0];
        const topName = top.model || top.downstream_id || '—';
        topEl.innerHTML = modelIconHTML(topName) +
            '<span class="summary-icon-name">' + esc(topName) + '</span>';
        const topTotal = (top.input_tokens || 0) + (top.output_tokens || 0);
        topDetailEl.textContent = fmtNum(topTotal) + ' tokens · ' +
            fmtNum(top.request_count || 0) + ' reqs';
        flashCard(topEl, topName);
    } else {
        topEl.innerHTML = '<span>—</span>';
        topEl.classList.add('summary-na');
        topDetailEl.textContent = '';
    }

    // Top IP card — first row of the per-client-IP aggregate. No icon: an IP
    // doesn't resolve to a provider/model name, so show the raw address.
    const topIpEl = document.getElementById('dash-top-ip');
    const topIpDetailEl = document.getElementById('dash-top-ip-detail');
    topIpEl.classList.remove('summary-na');
    if (ips && ips.length > 0) {
        const top = ips[0];
        const ipLabel = top.client_ip || '—';
        topIpEl.textContent = ipLabel;
        if (ipLabel.length > 15) {
            topIpEl.classList.add('summary-long');
        }
        const topIpTotal = (top.input_tokens || 0) + (top.output_tokens || 0);
        topIpDetailEl.textContent = fmtNum(topIpTotal) + ' tokens · ' +
            fmtNum(top.request_count || 0) + ' reqs';
        flashCard(topIpEl, ipLabel);
    } else {
        topIpEl.textContent = '—';
        topIpEl.classList.add('summary-na');
        topIpDetailEl.textContent = '';
    }
}

function renderDashboardSeries(series) {
    const container = document.getElementById('dash-token-chart');
    if (!series || series.length === 0) {
        container.innerHTML = '<div class="chart-empty">No data for selected range</div>';
        return;
    }

    // Compute max so we can scale bars.
    let maxTotal = 0;
    for (const p of series) {
        const t = (p.input_tokens || 0) + (p.output_tokens || 0);
        if (t > maxTotal) maxTotal = t;
    }
    if (maxTotal === 0) {
        container.innerHTML = '<div class="chart-empty">No token data in selected range</div>';
        return;
    }

    // Thin out long ranges so we don't render too many bars.
    let shown = series;
    if (series.length > 30) {
        const step = Math.ceil(series.length / 30);
        shown = series.filter((_, i) => i % step === 0 || i === series.length - 1);
    }

    let html = '';
    for (const p of shown) {
        const total = (p.input_tokens || 0) + (p.output_tokens || 0);
        const pct = Math.max((total / maxTotal) * 100, 0.5).toFixed(2);
        const label = formatBucketLabel(p.bucket);
        html += '<div class="chart-bar-row">' +
            '<span class="chart-bar-label">' + esc(label) + '</span>' +
            '<div class="chart-bar-track"><div class="chart-bar-fill" style="width:' + pct + '%"></div></div>' +
            '<span class="chart-bar-value">' + esc(fmtNum(total)) + '</span>' +
            '</div>';
    }
    container.innerHTML = html;
}

function fmtDecodeSpeed(value) {
    return value == null ? '<span class="summary-na">—</span>' : esc(Number(value).toFixed(1));
}

function renderDashboardModels(models, captureOn) {
    const tbody = document.getElementById('dash-models-body');
    if (!models || models.length === 0) {
        tbody.innerHTML = '<tr><td colspan="8" class="loading">No data for selected range</td></tr>';
        return;
    }

    const grandTotal = models.reduce((s, m) => s + (m.input_tokens || 0) + (m.output_tokens || 0), 0);

    let html = '';
    for (const m of models) {
        const inTok = m.input_tokens || 0;
        const outTok = m.output_tokens || 0;
        const mTotal = inTok + outTok;
        const pct = grandTotal > 0 ? (mTotal / grandTotal * 100) : 0;

        const cacheCell = formatCacheCell(captureOn, m.cache_hit_rate);

        const modelName = m.model || m.downstream_id || '—';

        html += '<tr>' +
            '<td><div class="model-cell">' + modelIconHTML(modelName) +
                esc(modelName) + 
            '</div></td>' +
            '<td class="num">' + esc(fmtNum(mTotal)) + '</td>' +
            '<td class="num">' + esc(fmtNum(inTok)) + '</td>' +
            '<td class="num">' + esc(fmtNum(outTok)) + '</td>' +
            '<td class="num">' + fmtDecodeSpeed(m.decode_tokens_per_second) + '</td>' +
            '<td class="num">' + cacheCell + '</td>' +
            '<td class="num">' + esc(fmtNum(m.request_count || 0)) + '</td>' +
            '<td class="num">' + pct.toFixed(1) + '%' + '</td>' +
            '</tr>';
    }
    tbody.innerHTML = html;
}

function renderDashboardProviders(providers, captureOn) {
    const tbody = document.getElementById('dash-providers-body');
    if (!providers || providers.length === 0) {
        tbody.innerHTML = '<tr><td colspan="8" class="loading">No data for selected range</td></tr>';
        return;
    }

    // Per-provider share of the total token volume for the selected range.
    // Used to scale the distribution bars so the biggest provider fills
    // the cell and smaller ones show as proportional slivers.
    const grandTotal = providers.reduce((s, p) => s + (p.input_tokens || 0) + (p.output_tokens || 0), 0);

    let html = '';
    for (const p of providers) {
        const inTok = p.input_tokens || 0;
        const outTok = p.output_tokens || 0;
        const pTotal = inTok + outTok;
        const pct = grandTotal > 0 ? (pTotal / grandTotal * 100) : 0;

        const cacheCell = formatCacheCell(captureOn, p.cache_hit_rate);

        // Display the human-friendly Name, falling back to downstream_id
        // for orphaned rows (defensive only). Icon resolves via the Name
        // — same convention as the Providers tab. Auto-generated UUID
        // ids ("23695a12") don't pattern-match in the icon table, but
        // names like "Anthropic" / "Minimax" do via the first-segment
        // fallback in the icon resolver.
        const provLabel = p.name || p.downstream_id || '—';

        html += '<tr>' +
            '<td><div class="model-cell">' + iconHTMLFor({ icon: p.icon, name: provLabel }) +
                esc(provLabel) +
            '</div></td>' +
            '<td class="num">' + esc(fmtNum(pTotal)) + '</td>' +
            '<td class="num">' + esc(fmtNum(inTok)) + '</td>' +
            '<td class="num">' + esc(fmtNum(outTok)) + '</td>' +
            '<td class="num">' + fmtDecodeSpeed(p.decode_tokens_per_second) + '</td>' +
            '<td class="num">' + cacheCell + '</td>' +
            '<td class="num">' + esc(fmtNum(p.request_count || 0)) + '</td>' +
            '<td class="num">' + pct.toFixed(1) + '%' + '</td>' +
            '</tr>';
    }
    tbody.innerHTML = html;
}

function renderDashboardIPs(ips, captureOn) {
    const tbody = document.getElementById('dash-ips-body');
    if (!ips || ips.length === 0) {
        tbody.innerHTML = '<tr><td colspan="7" class="loading">No data for selected range</td></tr>';
        return;
    }

    // Per-IP share of the total token volume for the selected range, used to
    // scale the distribution bars. Mirrors renderDashboardProviders except
    // the label cell is the raw client IP (no provider icon to resolve).
    const grandTotal = ips.reduce((s, p) => s + (p.input_tokens || 0) + (p.output_tokens || 0), 0);

    let html = '';
    for (const p of ips) {
        const inTok = p.input_tokens || 0;
        const outTok = p.output_tokens || 0;
        const pTotal = inTok + outTok;
        const pct = grandTotal > 0 ? (pTotal / grandTotal * 100) : 0;

        const cacheCell = formatCacheCell(captureOn, p.cache_hit_rate);

        const ipLabel = p.client_ip || '—';

        html += '<tr>' +
            '<td><div class="model-cell">' + esc(ipLabel) + '</div></td>' +
            '<td class="num">' + esc(fmtNum(pTotal)) + '</td>' +
            '<td class="num">' + esc(fmtNum(inTok)) + '</td>' +
            '<td class="num">' + esc(fmtNum(outTok)) + '</td>' +
            '<td class="num">' + cacheCell + '</td>' +
            '<td class="num">' + esc(fmtNum(p.request_count || 0)) + '</td>' +
            '<td class="num">' + pct.toFixed(1) + '%' + '</td>' +
            '</tr>';
    }
    tbody.innerHTML = html;
}

function formatBucketLabel(bucket) {
    if (!bucket) return '';
    // ISO8601 hour: "YYYY-MM-DDTHH:00:00Z" → "MM-DD HH:00"
    if (bucket.length >= 16 && bucket[10] === 'T') {
        return bucket.substring(5, 16).replace('T', ' ');
    }
    // Date: "YYYY-MM-DD" → "MM-DD"
    if (bucket.length >= 10) {
        return bucket.substring(5, 10);
    }
    return bucket;
}

function fmtNum(n) {
    if (n == null) return '0';
    n = Number(n);
    if (!isFinite(n) || n === 0) return '0';
    const abs = Math.abs(n);
    if (abs >= 1e9) return (n / 1e9).toFixed(2) + 'B';
    if (abs >= 1e6) return (n / 1e6).toFixed(2) + 'M';
    if (abs >= 1e3) return (n / 1e3).toFixed(1) + 'K';
    return String(n);
}

// Tween the displayed number in `el` from its previous value to `to`.
// `format` maps a raw number to its display string (reuse fmtNum / a pct fmt).
// The previous value is persisted on the element (el._prevNum) across refreshes
// so a periodic reload animates from the last shown value, not from 0.
function tweenNumber(el, to, format) {
    const from = (el._prevNum != null) ? el._prevNum : 0;
    el._prevNum = to;
    if (from === to) { el.textContent = format(to); return; }
    const dur = 600; // matches logFlash 0.6s
    const start = performance.now();
    function step(now) {
        const t = Math.min((now - start) / dur, 1);
        const eased = 1 - Math.pow(1 - t, 3); // ease-out cubic
        el.textContent = format(from + (to - from) * eased);
        if (t < 1) requestAnimationFrame(step);
    }
    requestAnimationFrame(step);
}

// Flash a summary card when its label changes between refreshes.
function flashCard(el, label) {
    if (el._prevLabel === label) return;
    el._prevLabel = label;
    const card = el.closest('.summary-card');
    if (!card) return;
    card.classList.remove('flash');
    // Force reflow so re-adding the class restarts the animation.
    void card.offsetWidth;
    card.classList.add('flash');
    setTimeout(() => card.classList.remove('flash'), 600);
}

// ---- About ----

async function loadAbout() {
    try {
        const data = await fetch(API_BASE + '/version').then(r => r.json());
        document.getElementById('about-version').textContent = data.version || 'unknown';
        document.getElementById('about-build-time').textContent = data.build_time || '—';
    } catch {
        document.getElementById('about-version').textContent = 'unknown';
        document.getElementById('about-build-time').textContent = '—';
    }
}

// ---- Init ----
checkAuth();

// ---- Provider Catalog ----
// Browse installable providers. Clicking one installs it — the profile already
// declares the endpoint, auth shape and models — and opens it, so the provider
// page stays the only place credentials are entered. A recipe that binds a plugin
// is executable code, so that part is asked about first.
let _catalogEntries = [];
let _catalogError = '';
// The region each entry was last set to, kept so re-rendering the list — after an
// install, a refresh, or another entry's install — does not quietly reset a choice
// already made. Keyed by profile id.
let _catalogRegions = {};
// The catalog filter. Kept outside the render so reopening the popup or
// installing something does not silently drop what the user typed.
let _catalogSearch = '';

async function openProviderCatalog() {
    const modal = document.getElementById('provider-catalog-modal');
    modal.classList.remove('hidden');
    await loadProviderCatalog();
}

async function loadProviderCatalog() {
    const listEl = document.getElementById('provider-catalog-list');
    const search = document.getElementById('provider-catalog-search');
    if (search) {
        search.value = _catalogSearch;
        // Filtering is local: the catalog is a few dozen entries already in memory,
        // so a request per keystroke would only add latency.
        search.oninput = () => { _catalogSearch = search.value; renderProviderCatalog(); };
    }
    listEl.innerHTML = '<div class="text-muted" style="padding:0.75rem;">Loading catalog…</div>';
    try {
        const data = await api('/provider-catalog');
        _catalogEntries = data.entries || [];
        _catalogError = data.error || '';
        renderProviderCatalog();
    } catch (err) {
        listEl.innerHTML = '<div class="text-muted" style="padding:0.75rem;">Could not load the catalog: ' + esc(err.message) + '</div>';
    }
}

function renderProviderCatalog() {
    const listEl = document.getElementById('provider-catalog-list');
    if (_catalogEntries.length === 0) {
        // An empty list must say why: "no providers" and "the fetch failed" look
        // identical otherwise, and only one of them is worth acting on.
        listEl.innerHTML = '<div class="text-muted" style="padding:0.75rem;">' +
            (_catalogError ? 'Could not load the catalog: ' + esc(_catalogError) : 'The catalog is empty.') + '</div>';
        return;
    }
    const query = (_catalogSearch || '').trim().toLowerCase();
    const shown = query
        ? _catalogEntries.filter(e => (e.name || '').toLowerCase().includes(query) ||
                                      (e.id || '').toLowerCase().includes(query))
        : _catalogEntries;
    if (shown.length === 0) {
        listEl.innerHTML = '<div class="text-muted" style="padding:0.75rem;">No provider matches “' +
            esc(_catalogSearch.trim()) + '”.</div>';
        return;
    }
    // Sectioned by who operates the endpoint. The category comes from each recipe,
    // so a new provider lands in the right group without touching this file; a
    // recipe that declares none arrives as "other".
    //
    // Sections are rendered in a fixed order and only when they have matches, so a
    // search narrows the list without leaving empty headings behind.
    const sections = [
        ['official', 'Official'],
        ['self-hosted', 'Self-hosted'],
        ['other', 'Others'],
    ];
    // One row per recipe. The row is not a control: a whole-row button made a
    // mis-click install a provider, and installing is a side effect worth aiming
    // at. Only the Install button installs, and the row does not distinguish
    // installed from installable — the same recipe can be added many times (two
    // accounts, two endpoints), so "already installed" is not a state.
    const rowHTML = e => {
        const regions = e.regions || [];
        // A vendor selling the same API at several endpoints gets a picker rather
        // than near-identical rows; one endpoint has nothing to choose.
        const pickerSlot = regions.length > 1
            ? `<span class="catalog-region-picker" data-region-slot="${esc(e.id)}"></span>`
            : '';
        return `
            <div class="catalog-entry">
                <div class="catalog-row">
                    ${iconHTMLFor(e)}
                    <span class="catalog-row-name">${esc(e.name)}</span>
                    ${pickerSlot}
                    <button type="button" class="btn-primary btn-small catalog-install" data-install="${esc(e.id)}">Install</button>
                </div>
                ${e.available === false && e.reason ? `<div class="catalog-row-reason">${esc(e.reason)}</div>` : ''}
            </div>`;
    };
    listEl.innerHTML = sections.map(([key, title]) => {
        const inSection = shown.filter(e => normalizeCategory(e.category) === key);
        if (inSection.length === 0) return '';
        return `
            <section class="catalog-section" data-category="${esc(key)}">
                <h4 class="catalog-section-title">${esc(title)}<span class="catalog-section-count">${inSection.length}</span></h4>
                ${inSection.map(rowHTML).join('')}
            </section>`;
    }).join('');

    listEl.querySelectorAll('[data-install]').forEach(btn => {
        btn.onclick = () => catalogOpenOrInstall(btn.dataset.install);
    });
    // The Type control is the same component as the alias routing picker, so it is
    // mounted rather than emitted as markup; the remembered choice seeds it.
    listEl.querySelectorAll('[data-region-slot]').forEach(slot => {
        const entry = shown.find(e => e.id === slot.dataset.regionSlot);
        const regions = entry.regions || [];
        const chosen = _catalogRegions[entry.id] || regions[0].id;
        const picker = createDropdown(
            regions.map(r => ({ value: r.id, label: r.name || r.id })),
            chosen,
            value => { _catalogRegions[entry.id] = value; },
            `Endpoint for ${entry.name}`);
        if (entry.available === false) {
            picker.querySelector('.alias-route-trigger').setAttribute('aria-disabled', 'true');
        }
        // Mounted inside the slot rather than replacing it: the slot is the element
        // that stretches the picker to the row's width, and dropping it left the
        // control at its default size.
        slot.appendChild(picker);
    });
}

// catalogIconHTML renders an entry's icon. The recipe names the exact CDN slug, so
// it is requested verbatim (?slug=1) instead of being passed as a model name:
// the pattern table would rewrite e.g. "ai302-color" to "ai-color" and the row
// would fall back to the generic glyph even though the recipe was right.
function catalogIconHTML(entry) {
    if (!entry.icon) return modelIconHTML(entry.name);
    return `<img class="model-icon" src="/api/icons/${encodeURIComponent(entry.icon)}?slug=1" alt="" loading="lazy" onerror="this.style.display='none'">`;
}

// Clicking an entry installs it. Installing the same provider more than once is
// ordinary — two accounts on one provider — so an installed entry adds a copy
// rather than opening one; the name and id are made unique on install.
async function catalogOpenOrInstall(profileID) {
    const entry = _catalogEntries.find(e => e.id === profileID);
    if (!entry || entry.available === false) return;

    if (entry.needs_plugins) {
        const ok = confirm(entry.name + ' needs a plugin.\n\n' +
            'A plugin is executable code that shapes requests for this provider. ' +
            'Install it from the provider catalog?');
        if (!ok) return;
    }

    // An entry with a picker installs at the chosen endpoint; one without sends no
    // region, which means the provider's own endpoints.
    const region = (entry.regions || []).length > 1 ? (_catalogRegions[entry.id] || entry.regions[0].id) : '';

    try {
        const res = await api('/providers/install', {
            method: 'POST',
            // Credentials are not part of installing a provider: the provider page
            // has the same fields, plus everything else about the provider.
            body: JSON.stringify({
                profile_id: entry.id,
                allow_plugins: !!entry.needs_plugins,
                ...(region ? { region } : {}),
            }),
        });
        await loadDownstreams();
        document.getElementById('provider-catalog-modal').classList.add('hidden');
        openCatalogProvider(res.downstream_id);
    } catch (err) {
        alert('Could not install ' + entry.name + ': ' + err.message);
    }
}

// openCatalogProvider reveals the provider this entry produced.
function openCatalogProvider(downstreamID) {
    if (!downstreamID) return;
    _currentDownstreamId = downstreamID;
    const ds = (cachedDownstreams || []).find(d => d.id === downstreamID);
    if (ds) {
        selectSidebarItem(ds.id);
        renderDownstreamDetail(ds);
    }
}

document.addEventListener('DOMContentLoaded', () => {
    const browse = document.getElementById('btn-provider-catalog');
    if (browse) browse.onclick = openProviderCatalog;
    const refresh = document.getElementById('btn-provider-catalog-refresh');
    if (refresh) refresh.onclick = () => loadProviderCatalog(true);
});
