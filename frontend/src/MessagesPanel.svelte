<script>
  import { onMount } from 'svelte'
  import { api, date, messageStatusClass, isAwaitingSchedule } from './api.js'

  let { session, onExpired } = $props()

  let items = $state([])
  let total = $state(0)
  let page = $state(1)
  let pageSize = 20
  let status = $state('')
  let sourceApp = $state('')
  let keyword = $state('')
  let loading = $state(true)
  let busy = $state(false)
  let error = $state('')
  let feedback = $state('')

  async function reload(targetPage = page) {
    loading = true
    error = ''
    try {
      const params = new URLSearchParams({ page: String(targetPage), pageSize: String(pageSize) })
      if (status) params.set('status', status)
      if (sourceApp) params.set('sourceApp', sourceApp)
      if (keyword.trim()) params.set('keyword', keyword.trim())
      const res = await api(`/api/v1/messages?${params}`)
      items = res.items || []
      total = res.total || 0
      page = res.page || 1
    } catch (err) {
      if (err.status === 401) onExpired()
      else error = err.message
    } finally {
      loading = false
    }
  }

  onMount(() => { void reload(1) })

  function applyFilter(event) {
    event?.preventDefault()
    void reload(1)
  }

  async function retryMessage(m) {
    if (busy) return
    busy = true
    error = ''
    feedback = ''
    try {
      await api(`/api/v1/messages/${m.id}/retry`, { method: 'POST' })
      feedback = `邮件 #${m.id} 已重新加入发送队列`
      await reload(page)
    } catch (err) {
      if (err.status === 401) onExpired()
      else error = err.message
    } finally {
      busy = false
    }
  }

  async function cancelMessage(m) {
    if (busy) return
    const when = isAwaitingSchedule(m) ? `原定 ${date(m.scheduledAt)} 发送的` : '排队中的'
    if (!confirm(`确定取消${when}邮件 #${m.id}（收件人 ${m.recipientEmail}）吗？`)) return
    busy = true
    error = ''
    feedback = ''
    try {
      await api(`/api/v1/messages/${m.id}/cancel`, { method: 'POST' })
      feedback = `邮件 #${m.id} 已取消发送`
    } catch (err) {
      if (err.status === 401) onExpired()
      else error = err.message
    } finally {
      busy = false
      await reload(page)
    }
  }

  let totalPages = $derived(Math.max(1, Math.ceil(total / pageSize)))
</script>

{#if error}<p class="notice danger" role="alert">{error}</p>{/if}
{#if feedback}<p class="notice success" role="status">{feedback}</p>{/if}

<section class="panel">
  <div class="panel-heading">
    <div>
      <h2>{session.capabilities.admin ? '统一发信流水' : '我的发信记录'}</h2>
      <p class="muted">共 {total} 条记录 · 支持按状态、来源应用与收件人检索。</p>
    </div>
    <form class="toolbar" onsubmit={applyFilter}>
      <select class="toolbar-input" style="min-width:110px" bind:value={status} onchange={applyFilter}>
        <option value="">全部状态</option>
        <option value="SENT">SENT（已送达）</option>
        <option value="FAILED">FAILED（失败）</option>
        <option value="PENDING">PENDING（排队中/定时待发）</option>
        <option value="SENDING">SENDING（发送中）</option>
        <option value="CANCELED">CANCELED（已取消）</option>
      </select>
      {#if session.capabilities.admin}
        <select class="toolbar-input" style="min-width:120px" bind:value={sourceApp} onchange={applyFilter}>
          <option value="">全部来源</option>
          <option value="photolib">photolib</option>
          <option value="deplyt">deplyt</option>
          <option value="photolib-idp">photolib-idp</option>
          <option value="console">console（人工）</option>
        </select>
      {/if}
      <input class="toolbar-input" placeholder="搜索收件人、主题、服务商或报错…" bind:value={keyword} />
      <button type="submit" class="button compact primary">查询</button>
    </form>
  </div>

  {#if loading && !items.length}
    <p class="empty">正在查询发信记录…</p>
  {:else if !items.length}
    <p class="empty">暂无符合条件的发信记录。</p>
  {/if}

  {#each items as m (m.id)}
    <div class="row">
      <div class="row-content">
        <div class="row-title">
          <strong>#{m.id} {m.subject}</strong>
          <span class={'status ' + messageStatusClass(m.status)}>{m.status}</span>
          {#if isAwaitingSchedule(m)}<span class="status info">定时 {date(m.scheduledAt)}</span>{/if}
          <span class="status">{m.sourceApp}</span>
          {#if m.templateCode}<code>{m.templateCode}</code>{/if}
        </div>
        <div class="metadata">
          <span>收件人：{m.recipientName ? `${m.recipientName} <${m.recipientEmail}>` : m.recipientEmail}</span>
          {#if m.providerName}<span>发信服务商：{m.providerName}（{m.fromAddress || '—'}）</span>{/if}
          {#if m.senderUserName}<span>操作人：{m.senderUserName}</span>{/if}
          <span>创建：{date(m.createdAt)}</span>
          {#if m.scheduledAt && !isAwaitingSchedule(m)}<span>计划发送：{date(m.scheduledAt)}</span>{/if}
          {#if m.sentAt}<span>送达：{date(m.sentAt)}</span>{/if}
        </div>
        {#if m.errorMessage}
          <div class="metadata" style="color:#8e2537">{m.status === 'CANCELED' ? '取消说明' : '失败原因'}：{m.errorMessage}</div>
        {/if}
      </div>
      {#if m.status === 'FAILED'}
        <div class="actions">
          <button class="button compact" disabled={busy} onclick={() => retryMessage(m)}>重发</button>
        </div>
      {:else if m.status === 'PENDING'}
        <div class="actions">
          <button class="button compact destructive" disabled={busy} onclick={() => cancelMessage(m)}>取消发送</button>
        </div>
      {/if}
    </div>
  {/each}

  {#if total > pageSize}
    <div class="panel-heading" style="border-top:1px solid var(--line);border-bottom:0">
      <span class="muted">第 {page} / {totalPages} 页</span>
      <div class="actions">
        <button class="button compact" disabled={page <= 1} onclick={() => reload(page - 1)}>上一页</button>
        <button class="button compact" disabled={page >= totalPages} onclick={() => reload(page + 1)}>下一页</button>
      </div>
    </div>
  {/if}
</section>
