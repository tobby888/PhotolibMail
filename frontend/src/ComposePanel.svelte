<script>
  import { onMount, onDestroy } from 'svelte'
  import { api, date } from './api.js'

  let { session, onExpired } = $props()

  let directory = $state([])
  let directoryError = $state('')
  let search = $state('')
  let selected = $state([]) // [{ email, name }]
  let manualInput = $state('')
  let subject = $state('')
  let body = $state('')
  let format = $state('text')
  let wrapLayout = $state(true)

  let previewHtml = $state('')
  let previewSubject = $state('')
  let previewLoading = $state(false)

  let batches = $state([])
  let activeBatchDetail = $state(null)
  let detailDialog
  let busy = $state(false)
  let error = $state('')
  let feedback = $state('')
  let pollTimer = null

  let membersWithEmail = $derived(directory.filter(u => u.email && u.email.trim()))
  let filteredMembers = $derived.by(() => {
    const kw = search.trim().toLowerCase()
    if (!kw) return membersWithEmail
    return membersWithEmail.filter(u =>
      (u.displayName || '').toLowerCase().includes(kw) ||
      (u.username || '').toLowerCase().includes(kw) ||
      (u.email || '').toLowerCase().includes(kw),
    )
  })
  let selectedEmails = $derived(new Set(selected.map(r => r.email.toLowerCase())))

  async function loadInitial() {
    try {
      const [users, batchList] = await Promise.all([
        api('/api/v1/directory/users').catch(err => {
          directoryError = err.message
          return []
        }),
        api('/api/v1/compose/batches'),
      ])
      directory = users || []
      batches = batchList || []
    } catch (err) {
      if (err.status === 401) onExpired()
      else error = err.message
    }
  }

  async function refreshBatches() {
    try {
      batches = await api('/api/v1/compose/batches')
      if (activeBatchDetail?.batch?.id && detailDialog?.open) {
        activeBatchDetail = await api(`/api/v1/compose/batches/${activeBatchDetail.batch.id}`)
      }
    } catch (err) {
      if (err.status === 401) onExpired()
    }
  }

  onMount(() => {
    void loadInitial()
    pollTimer = setInterval(() => {
      const hasRunning = batches.some(b => b.status === 'RUNNING') || activeBatchDetail?.batch?.status === 'RUNNING'
      if (hasRunning) void refreshBatches()
    }, 3000)
  })

  onDestroy(() => {
    if (pollTimer) clearInterval(pollTimer)
  })

  function toggleMember(u) {
    const email = (u.email || '').trim()
    if (!email) return
    const key = email.toLowerCase()
    if (selectedEmails.has(key)) {
      selected = selected.filter(r => r.email.toLowerCase() !== key)
    } else {
      selected = [...selected, { email, name: u.displayName || u.username }]
    }
  }

  function selectAllFiltered() {
    const next = [...selected]
    const seen = new Set(next.map(r => r.email.toLowerCase()))
    for (const u of filteredMembers) {
      const email = u.email.trim()
      if (!seen.has(email.toLowerCase())) {
        seen.add(email.toLowerCase())
        next.push({ email, name: u.displayName || u.username })
      }
    }
    selected = next
  }

  function addManualRecipients() {
    const tokens = manualInput.split(/[\r\n,;，；]+/).map(s => s.trim()).filter(Boolean)
    if (!tokens.length) return
    const next = [...selected]
    const seen = new Set(next.map(r => r.email.toLowerCase()))
    const bad = []
    for (const token of tokens) {
      let name = ''
      let email = token
      const m = token.match(/^(.+?)\s*<([^<>\s@]+@[^<>\s@]+)>$/)
      if (m) {
        name = m[1].trim()
        email = m[2].trim()
      }
      if (!/^[^\s@]+@[^\s@]+\.[^\s@]+$/.test(email)) {
        bad.push(token)
        continue
      }
      const key = email.toLowerCase()
      if (!seen.has(key)) {
        seen.add(key)
        next.push({ email, name })
      }
    }
    selected = next
    manualInput = bad.join('\n')
    if (bad.length) error = `以下邮箱格式不正确，未添加：${bad.join('、')}`
    else error = ''
  }

  function removeRecipient(email) {
    const key = email.toLowerCase()
    selected = selected.filter(r => r.email.toLowerCase() !== key)
  }

  async function runPreview() {
    previewLoading = true
    error = ''
    try {
      const res = await api('/api/v1/compose/preview', {
        method: 'POST',
        body: {
          subject: subject || '自定义消息预览',
          body: body || '（请在此输入邮件正文内容）',
          format,
          wrapLayout,
          recipientName: selected[0]?.name || '示例收件人',
        },
      })
      previewSubject = res.subject
      previewHtml = res.html
    } catch (err) {
      if (err.status === 401) onExpired()
      else error = err.message
    } finally {
      previewLoading = false
    }
  }

  async function submitSend(event) {
    event.preventDefault()
    if (busy) return
    if (manualInput.trim()) addManualRecipients()
    if (!selected.length) {
      error = '请至少选择或添加一位收件人'
      return
    }
    if (!subject.trim() || !body.trim()) {
      error = '请填写邮件主题和正文内容'
      return
    }
    if (!confirm(`确定向 ${selected.length} 位收件人独立发送这封邮件吗？（每人收到独立邮件，不会互相泄露邮箱）`)) return
    busy = true
    error = ''
    feedback = ''
    try {
      const batch = await api('/api/v1/compose/send', {
        method: 'POST',
        body: {
          subject,
          body,
          format,
          wrapLayout,
          recipients: selected,
        },
      })
      feedback = `已创建发信批次 #${batch.id}（共 ${batch.totalCount} 位收件人），正在后台按发信服务商策略逐一投递`
      subject = ''
      body = ''
      selected = []
      previewHtml = ''
      await refreshBatches()
    } catch (err) {
      if (err.status === 401) onExpired()
      else error = err.message
    } finally {
      busy = false
    }
  }

  async function openBatchDetail(batch) {
    error = ''
    try {
      activeBatchDetail = await api(`/api/v1/compose/batches/${batch.id}`)
      detailDialog.showModal()
    } catch (err) {
      if (err.status === 401) onExpired()
      else error = err.message
    }
  }

  async function retryBatch(batchId) {
    busy = true
    error = ''
    try {
      const res = await api(`/api/v1/compose/batches/${batchId}/retry`, { method: 'POST' })
      feedback = res.requeued > 0 ? `已将 ${res.requeued} 封失败邮件重新加入发送队列` : '当前批次没有失败的邮件需要重发'
      await refreshBatches()
    } catch (err) {
      if (err.status === 401) onExpired()
      else error = err.message
    } finally {
      busy = false
    }
  }
</script>

{#if !session.configured}
  <p class="notice warning">当前尚未配置可用的发信服务商，暂无法实际外发邮件。请联系管理员在「发信服务商」添加 SMTP 邮箱。</p>
{/if}
{#if error}<p class="notice danger" role="alert">{error}</p>{/if}
{#if feedback}<p class="notice success" role="status">{feedback}</p>{/if}

<div class="split-grid">
  <section class="panel">
    <div class="panel-heading">
      <div>
        <h2>撰写自定义邮件</h2>
        <p class="muted">支持从认证中心成员通讯录勾选或填写外部邮箱，自动套用统一邮件版式并逐人独立投递。</p>
      </div>
    </div>
    <form class="panel-body form-stack" onsubmit={submitSend}>
      <div>
        <div class="toolbar" style="justify-content:space-between;margin-bottom:6px">
          <strong style="font-size:.88rem">收件人（已选 {selected.length} 人）</strong>
          <div class="actions">
            {#if selected.length}
              <button type="button" class="button compact" onclick={() => selected = []}>清空已选</button>
            {/if}
          </div>
        </div>
        {#if selected.length}
          <div class="chip-list" style="margin-bottom:10px">
            {#each selected as rcpt (rcpt.email.toLowerCase())}
              <span class="chip">
                <span>{rcpt.name ? `${rcpt.name} <${rcpt.email}>` : rcpt.email}</span>
                <button type="button" aria-label="移除" onclick={() => removeRecipient(rcpt.email)}>×</button>
              </span>
            {/each}
          </div>
        {/if}

        <div class="form-stack" style="gap:8px">
          <div class="toolbar">
            <input class="toolbar-input" style="flex:1" placeholder="搜索 PhotolibIdp 成员姓名、账号或邮箱…" bind:value={search} />
            <button type="button" class="button compact" onclick={selectAllFiltered} disabled={!filteredMembers.length}>全选当前结果</button>
          </div>
          {#if directoryError}
            <p class="form-hint">通讯录暂不可用（{directoryError}），仍可直接手动输入邮箱。</p>
          {:else}
            <div class="directory-box">
              {#if !filteredMembers.length}
                <span class="form-hint">未找到带邮箱的匹配成员</span>
              {/if}
              {#each filteredMembers as u (u.id)}
                <label class="checkbox-inline" style="font-size:.86rem">
                  <input type="checkbox" checked={selectedEmails.has(u.email.trim().toLowerCase())} onchange={() => toggleMember(u)} />
                  <span><strong>{u.displayName}</strong> <span class="muted">(@{u.username}) · {u.email}</span></span>
                </label>
              {/each}
            </div>
          {/if}

          <div class="toolbar" style="align-items:stretch">
            <textarea rows="2" style="flex:1" bind:value={manualInput} placeholder="手动添加外部邮箱（支持逗号、分号或换行分隔，也支持「姓名 <a@b.com>」）"></textarea>
            <button type="button" class="button" onclick={addManualRecipients}>添加邮箱</button>
          </div>
        </div>
      </div>

      <label>
        邮件主题
        <input bind:value={subject} required maxlength="200" placeholder="例如：本周五摄影部例会与近期拍摄安排" />
      </label>

      <div class="toolbar" style="justify-content:space-between">
        <div class="toolbar">
          <label class="checkbox-inline"><input type="radio" name="fmt" value="text" bind:group={format} /> 纯文本排版</label>
          <label class="checkbox-inline"><input type="radio" name="fmt" value="html" bind:group={format} /> 富文本 HTML（自动安全过滤）</label>
        </div>
        <label class="checkbox-inline"><input type="checkbox" bind:checked={wrapLayout} /> 自动套用公共邮件版式</label>
      </div>

      <label>
        正文内容
        <textarea rows="9" bind:value={body} required placeholder={format === 'text' ? '请输入正文内容，空行自动分段…' : '<p>支持安全 HTML 标签（p, strong, ul, ol, a, table 等）…</p>'}></textarea>
      </label>

      <div class="actions">
        <button type="button" class="button" disabled={previewLoading} onclick={runPreview}>
          {previewLoading ? '生成预览中…' : '预览最终效果'}
        </button>
        <button type="submit" class="button primary" disabled={busy || !session.configured}>
          {busy ? '提交中…' : `发送邮件（${selected.length} 人）`}
        </button>
      </div>
    </form>
  </section>

  <section class="panel">
    <div class="panel-heading">
      <div>
        <h2>发信效果预览</h2>
        <p class="muted">{previewSubject ? `主题：${previewSubject}` : '点击左侧「预览最终效果」查看套用统一版式与品牌图标后的真实邮件样式。'}</p>
      </div>
      <button type="button" class="button compact" disabled={previewLoading} onclick={runPreview}>刷新预览</button>
    </div>
    <div class="panel-body">
      {#if previewHtml}
        <iframe title="自定义邮件预览" class="preview-frame" sandbox="" srcdoc={previewHtml}></iframe>
      {:else}
        <div class="empty">填写主题与正文后点击「预览最终效果」查看渲染结果。</div>
      {/if}
    </div>
  </section>
</div>

<section class="panel">
  <div class="panel-heading">
    <div>
      <h2>自定义发信批次记录</h2>
      <p class="muted">{session.capabilities.admin ? '展示全部管理员与部长的自定义发信批次。' : '展示你发起的自定义发信批次与投递进度。'}</p>
    </div>
    <button type="button" class="button compact" onclick={refreshBatches}>刷新</button>
  </div>
  {#if !batches.length}
    <p class="empty">暂无自定义发信批次记录。</p>
  {/if}
  {#each batches as b (b.id)}
    <div class="row">
      <div class="row-content">
        <div class="row-title">
          <strong>#{b.id} {b.subject}</strong>
          <span class={'status ' + (b.status === 'COMPLETED' ? (b.failedCount > 0 ? 'warn' : 'ok') : 'info')}>
            {b.status === 'RUNNING' ? '发送中' : b.failedCount > 0 ? '已完成（部分失败）' : '全部送达'}
          </span>
          <span class="status">成功 {b.sentCount} / {b.totalCount}{b.failedCount ? ` · 失败 ${b.failedCount}` : ''}</span>
        </div>
        <div class="metadata">
          <span>发起人：{b.senderUserName}</span>
          <span>创建时间：{date(b.createdAt)}</span>
          {#if b.finishedAt}<span>完成时间：{date(b.finishedAt)}</span>{/if}
        </div>
      </div>
      <div class="actions">
        <button class="button compact" onclick={() => openBatchDetail(b)}>查看明细</button>
        {#if b.failedCount > 0}
          <button class="button compact primary" disabled={busy} onclick={() => retryBatch(b.id)}>重发失败项</button>
        {/if}
      </div>
    </div>
  {/each}
</section>

<dialog bind:this={detailDialog}>
  {#if activeBatchDetail}
    <h2>批次 #{activeBatchDetail.batch.id} 投递明细</h2>
    <p class="muted" style="margin-top:4px">{activeBatchDetail.batch.subject}（成功 {activeBatchDetail.batch.sentCount} / 共 {activeBatchDetail.batch.totalCount}）</p>
    <div style="max-height:380px;overflow-y:auto;margin-top:14px;border:1px solid var(--line);border-radius:8px">
      {#each activeBatchDetail.messages as m (m.id)}
        <div class="row" style="padding:10px 14px">
          <div class="row-content">
            <div class="row-title">
              <strong>{m.recipientName ? `${m.recipientName} <${m.recipientEmail}>` : m.recipientEmail}</strong>
              <span class={'status ' + (m.status === 'SENT' ? 'ok' : m.status === 'FAILED' ? 'err' : 'info')}>{m.status}</span>
            </div>
            <div class="metadata">
              {#if m.providerName}<span>渠道：{m.providerName}</span>{/if}
              {#if m.sentAt}<span>送达：{date(m.sentAt)}</span>{/if}
              {#if m.errorMessage}<span style="color:#8e2537">原因：{m.errorMessage}</span>{/if}
            </div>
          </div>
        </div>
      {/each}
    </div>
    <div class="dialog-actions">
      {#if activeBatchDetail.batch.failedCount > 0}
        <button type="button" class="button primary" disabled={busy} onclick={() => retryBatch(activeBatchDetail.batch.id)}>重发全部失败</button>
      {/if}
      <button type="button" class="button" onclick={() => detailDialog.close()}>关闭</button>
    </div>
  {/if}
</dialog>
