<script>
  import { onMount } from 'svelte'
  import { api, date } from './api.js'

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
  let busy = $state(false)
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
    busy = true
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
      busy = false
    }
  }

  async function resetTemplate() {
    if (busy || !current || !confirm(`确定将「${current.name}」恢复为系统内置默认模板吗？`)) return
    busy = true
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
      busy = false
    }
  }

  async function sendTestMail() {
    if (busy || !current) return
    busy = true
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
      busy = false
    }
  }

  function insertVar(name) {
    html = `${html}{{${name}}}`
  }
</script>

{#if error}<p class="notice danger" role="alert">{error}</p>{/if}
{#if feedback}<p class="notice success" role="status">{feedback}</p>{/if}

<section class="panel">
  <div class="panel-heading">
    <div>
      <h2>统一邮件模板中心</h2>
      <p class="muted">集中管理公共版式及 PhotoLib、Deplyt、PhotolibIdp、自定义消息的全部模板。各服务调用统一发信接口时自动套用此处的生效模板。</p>
    </div>
  </div>
  <div class="tabs-bar">
    {#each templates as t (t.code)}
      <button type="button" class={'tab-btn ' + (activeCode === t.code ? 'active' : '')} onclick={() => selectTemplate(t)}>
        {t.name}{t.customized ? ' · 已自定义' : ''}
      </button>
    {/each}
  </div>

  {#if loading && !current}
    <p class="empty">正在加载模板…</p>
  {:else if current}
    <div class="panel-body">
      <div class="metadata" style="margin-top:0;margin-bottom:14px">
        <span>模板标识：<code>{current.code}</code></span>
        <span class={'status ' + (current.customized ? 'info' : '')}>{current.customized ? `自定义版本 v${current.version}` : '使用内置默认模板'}</span>
        {#if current.updatedAt}<span>上次修改：{current.updatedByName || '管理员'} · {date(current.updatedAt)}</span>{/if}
      </div>
      <p class="muted" style="margin-bottom:14px">{current.description}</p>

      {#if previewWarnings.length}
        <div class="notice warning">
          <strong>占位符校验提示：</strong>{previewWarnings.join('；')}
        </div>
      {/if}

      <div class="split-grid">
        <form class="form-stack" onsubmit={saveTemplate}>
          {#if !current.isLayout}
            <label>
              邮件主题模板
              <input bind:value={subject} required maxlength="200" />
            </label>
          {/if}
          <label>
            {current.isLayout ? '公共版式 HTML（必须且仅包含一个 {{content}} 占位符）' : '内容片段 HTML（推荐使用 <tr><td>…</td></tr> 表格行与行内样式）'}
            <textarea class="editor-textarea" bind:value={html} required></textarea>
          </label>

          <div>
            <span class="form-hint">可用模板变量（点击可追加到 HTML 末尾；带 * 为调用方必填参数）：</span>
            <div class="var-table">
              {#each current.variables as v (v.name)}
                <button type="button" class="var-tag" title={`${v.label}${v.isHtml ? '（HTML 片段）' : ''}`} onclick={() => insertVar(v.name)}>
                  <code>{`{{${v.name}}}`}</code> {v.label}{v.required ? ' *' : ''}
                </button>
              {/each}
            </div>
          </div>

          <div class="actions">
            <button type="button" class="button" disabled={previewing} onclick={() => runPreview()}>
              {previewing ? '预览渲染中…' : '刷新预览'}
            </button>
            <button type="submit" class="button primary" disabled={busy}>
              {busy ? '保存中…' : '保存模板'}
            </button>
            {#if current.customized}
              <button type="button" class="button destructive" disabled={busy} onclick={resetTemplate}>恢复默认</button>
            {/if}
          </div>

          <div class="toolbar" style="padding-top:10px;border-top:1px solid var(--line)">
            <input class="toolbar-input" style="flex:1" placeholder="测试收件邮箱（默认发给自己）" bind:value={testEmail} />
            <button type="button" class="button" disabled={busy || !session.configured} onclick={sendTestMail}>发送示例测试信</button>
          </div>
        </form>

        <div>
          <div class="metadata" style="margin-top:0;margin-bottom:8px">
            <strong>实时预览</strong>
            {#if previewSubject}<span>主题：{previewSubject}</span>{/if}
          </div>
          <iframe title="模板实时预览" class="preview-frame" sandbox="" srcdoc={previewHtml}></iframe>
        </div>
      </div>
    </div>
  {/if}
</section>
