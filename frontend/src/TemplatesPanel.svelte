<script>
  import { onMount } from 'svelte'
  import { CodeXml, Eye, RefreshCw, Send } from '@lucide/svelte'
  import { api, date } from './api.js'
  import QuantumLoader from './QuantumLoader.svelte'

  let { session, onExpired } = $props()

  let templates = $state([])
  let activeCode = $state('SHARED_LAYOUT')
  let subject = $state('')
  let html = $state('')
  let previewSubject = $state('')
  let previewHtml = $state('')
  let previewWarnings = $state([])
  let testEmail = $state('')

  let loading = $state(true)
  let pendingAction = $state('')
  let busy = $derived(Boolean(pendingAction))
  let previewing = $state(false)
  let error = $state('')
  let feedback = $state('')

  let current = $derived(templates.find(t => t.code === activeCode) || null)

  async function loadAll(selectCode) {
    loading = true
    error = ''
    try {
      const list = await api('/api/v1/console/templates')
      templates = list || []
      const targetCode = selectCode || activeCode
      const found = templates.find(t => t.code === targetCode) || templates[0]
      if (found) selectTemplate(found)
    } catch (err) {
      if (err.status === 401) onExpired()
      else error = err.message
    } finally {
      loading = false
    }
  }

  function selectTemplate(t) {
    activeCode = t.code
    subject = t.subject || ''
    html = t.html || ''
    feedback = ''
    error = ''
    void runPreview(t.code, t.subject, t.html)
  }

  onMount(() => {
    testEmail = session.user?.email || ''
    void loadAll()
  })

  async function runPreview(codeOverride, subjectOverride, htmlOverride) {
    const code = codeOverride || activeCode
    if (!code) return
    previewing = true
    try {
      const res = await api(`/api/v1/console/templates/${encodeURIComponent(code)}/preview`, {
        method: 'POST',
        body: {
          subject: subjectOverride ?? subject,
          html: htmlOverride ?? html,
        },
      })
      previewSubject = res.subject
      previewHtml = res.html
      previewWarnings = res.warnings || []
    } catch (err) {
      if (err.status === 401) onExpired()
      else error = err.message
    } finally {
      previewing = false
    }
  }

  async function saveTemplate(event) {
    event.preventDefault()
    if (busy || !current) return
    pendingAction = 'save'
    error = ''
    feedback = ''
    try {
      const updated = await api(`/api/v1/console/templates/${encodeURIComponent(current.code)}`, {
        method: 'PUT',
        body: {
          subject: current.isLayout ? '' : subject,
          html,
          version: current.version,
        },
      })
      templates = templates.map(t => t.code === updated.code ? updated : t)
      subject = updated.subject || ''
      html = updated.html || ''
      feedback = `已保存「${updated.name}」（版本 v${updated.version}），所有关联业务发信将立即生效`
      await runPreview(updated.code, updated.subject, updated.html)
    } catch (err) {
      if (err.status === 401) onExpired()
      else error = err.message
    } finally {
      pendingAction = ''
    }
  }

  async function resetTemplate() {
    if (busy || !current || !confirm(`确定将「${current.name}」恢复为系统内置默认模板吗？`)) return
    pendingAction = 'reset'
    error = ''
    feedback = ''
    try {
      const updated = await api(`/api/v1/console/templates/${encodeURIComponent(current.code)}`, { method: 'DELETE' })
      templates = templates.map(t => t.code === updated.code ? updated : t)
      subject = updated.subject || ''
      html = updated.html || ''
      feedback = `已将「${updated.name}」恢复为内置默认模板`
      await runPreview(updated.code, updated.subject, updated.html)
    } catch (err) {
      if (err.status === 401) onExpired()
      else error = err.message
    } finally {
      pendingAction = ''
    }
  }

  async function sendTestMail() {
    if (busy || !current) return
    pendingAction = 'test'
    error = ''
    feedback = ''
    try {
      const res = await api(`/api/v1/console/templates/${encodeURIComponent(current.code)}/test`, {
        method: 'POST',
        body: {
          to: testEmail.trim(),
          subject: current.isLayout ? undefined : subject,
          html,
        },
      })
      feedback = `测试邮件已通过「${res.providerName}」(${res.fromAddress}) 发往 ${res.email}`
    } catch (err) {
      if (err.status === 401) onExpired()
      else error = err.message
    } finally {
      pendingAction = ''
    }
  }

  function insertVar(name) {
    html = `${html}{{${name}}}`
  }
</script>

<header class="page-heading">
  <div>
    <h1>模板中心</h1>
    <p>编辑公共版式和各应用的邮件模板，保存后立即生效。</p>
  </div>
  {#if current}
    <div class="actions">
      <button type="button" class="button" disabled={previewing || busy} onclick={() => runPreview()}>
        <QuantumLoader busy={previewing && !busy} label="预览中"><RefreshCw size={16} />刷新预览</QuantumLoader>
      </button>
      <button type="submit" form="template-form" class="button primary" disabled={busy}>
        <QuantumLoader busy={pendingAction === 'save'} label="保存中">保存模板</QuantumLoader>
      </button>
    </div>
  {/if}
</header>

{#if error}<p class="notice danger" role="alert">{error}</p>{/if}
{#if feedback}<p class="notice success" role="status">{feedback}</p>{/if}

<section class="panel">
  {#if loading && !current}
    <p class="empty"><QuantumLoader label="正在加载模板" /></p>
  {:else if current}
    <div class="panel-heading">
      <select class="toolbar-input" aria-label="选择邮件模板" value={activeCode} disabled={busy}
        onchange={(e) => selectTemplate(templates[e.currentTarget.selectedIndex])}>
        {#each templates as t (t.code)}
          <option value={t.code}>{t.name}{t.customized ? ' · 已自定义' : ''}</option>
        {/each}
      </select>
      <div class="actions">
        <code>{current.code}</code>
        <span class={'status ' + (current.customized ? 'info' : '')}>{current.customized ? `自定义 v${current.version}` : '内置模板'}</span>
        {#if current.customized || pendingAction === 'reset'}
          <button type="button" class="button compact destructive" disabled={busy} onclick={resetTemplate}>
            <QuantumLoader busy={pendingAction === 'reset'} label="正在恢复默认模板">恢复默认</QuantumLoader>
          </button>
        {/if}
      </div>
    </div>
    <div class="panel-body">
      <p class="muted">{current.description}</p>
      {#if current.updatedAt}<p class="metadata">上次修改：{current.updatedByName || '管理员'} · {date(current.updatedAt)}</p>{/if}

      {#if previewWarnings.length}
        <div class="notice warning">
          <strong>请检查占位符：</strong>{previewWarnings.join('；')}
        </div>
      {/if}

      <div class="split-grid">
        <form id="template-form" class="form-stack" onsubmit={saveTemplate}>
          <h2><CodeXml size={17} />模板编辑</h2>
          {#if !current.isLayout}
            <label>
              邮件主题
              <input bind:value={subject} required maxlength="200" />
            </label>
          {/if}
          <label>
            {current.isLayout ? '公共版式 HTML' : '正文 HTML'}
            <textarea class="editor-textarea" bind:value={html} required spellcheck="false"></textarea>
            <span class="form-hint">
              {current.isLayout ? '必须且仅包含一个 {{content}} 占位符。' : '建议使用表格行 <tr><td>…</td></tr> 和行内样式。'}
            </span>
          </label>

          <details>
            <summary>可用变量（{current.variables?.length || 0}）</summary>
            <span class="form-hint">点击变量追加到 HTML 末尾。带 * 的变量为调用方必填项。</span>
            <div class="var-table">
              {#each current.variables as v (v.name)}
                <button type="button" class="var-tag" title={`${v.label}${v.isHtml ? '（HTML 片段）' : ''}`} onclick={() => insertVar(v.name)}>
                  <code>{`{{${v.name}}}`}</code> {v.label}{v.required ? ' *' : ''}
                </button>
              {/each}
            </div>
          </details>
        </form>

        <div class="form-stack">
          <h2><Eye size={17} />邮件预览</h2>
          {#if previewSubject}<p class="muted">{previewSubject}</p>{/if}
          <iframe title="邮件模板预览" class="preview-frame" sandbox="" srcdoc={previewHtml}></iframe>
          <div class="toolbar">
            <input class="toolbar-input" aria-label="测试收件邮箱" placeholder="测试收件邮箱（默认发给自己）" bind:value={testEmail} />
            <button type="button" class="button" disabled={busy || !session.configured} onclick={sendTestMail}>
              <QuantumLoader busy={pendingAction === 'test'} label="发送中"><Send size={15} />发送测试邮件</QuantumLoader>
            </button>
          </div>
        </div>
      </div>
    </div>
  {:else}
    <p class="empty">暂无可用模板</p>
  {/if}
</section>

<style>
  .panel-heading select { min-width: 0; max-width: 100%; font-weight: 500; }
  .split-grid, .notice { margin-top: 18px; }
  .form-stack { min-width: 0; }
  h2 { display: flex; gap: 8px; align-items: center; font-size: 1rem; }
  p { overflow-wrap: anywhere; }
  summary { color: var(--ink); font-weight: 500; margin-bottom: 6px; }
  .toolbar input { flex: 1 1 175px; min-width: 0; }
</style>
