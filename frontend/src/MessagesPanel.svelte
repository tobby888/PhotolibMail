<script>
  import { onMount } from 'svelte'
  import { ChevronLeft, ChevronRight, MailSearch, RefreshCw, Search } from '@lucide/svelte'
  import { api, date, messageStatusLabels, messageStatusClass, isAwaitingSchedule } from './api.js'
  import QuantumLoader from './QuantumLoader.svelte'

  let { session, onExpired } = $props()

  let items = $state([])
  let total = $state(0)
  let page = $state(1)
  const pageSize = 20
  let status = $state('')
  let sourceApp = $state('')
  let keyword = $state('')
  let loading = $state(true)
  let busyId = $state(null)
  let busy = $derived(busyId !== null)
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
    busyId = m.id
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
      busyId = null
    }
  }

  async function cancelMessage(m) {
    if (busy) return
    const when = isAwaitingSchedule(m) ? `原定 ${date(m.scheduledAt)} 发送的` : '排队中的'
    if (!confirm(`确定取消${when}邮件 #${m.id}（收件人 ${m.recipientEmail}）吗？`)) return
    busyId = m.id
    error = ''
    feedback = ''
    try {
      await api(`/api/v1/messages/${m.id}/cancel`, { method: 'POST' })
      feedback = `邮件 #${m.id} 已取消发送`
    } catch (err) {
      if (err.status === 401) onExpired()
      else error = err.message
    } finally {
      busyId = null
      await reload(page)
    }
  }

  let totalPages = $derived(Math.max(1, Math.ceil(total / pageSize)))
</script>

<header class="page-heading">
  <div>
    <h1>发信记录</h1>
    <p>{session.capabilities.admin ? '所有应用和用户的发信记录' : '我的发信记录'} · 共 {total} 封</p>
  </div>
  <div class="actions">
    <button class="button" onclick={() => reload()} disabled={loading}>
      <QuantumLoader busy={loading && items.length > 0 && !busy} label="正在更新发信记录"><RefreshCw size={16} />刷新</QuantumLoader>
    </button>
  </div>
</header>

{#if error}<p class="notice danger" role="alert">{error}</p>{/if}
{#if feedback}<p class="notice success" role="status">{feedback}</p>{/if}

<section class="panel">
  <form class="panel-heading filters" onsubmit={applyFilter}>
    <input type="search" class="toolbar-input" placeholder="收件人、主题、服务商或报错" aria-label="搜索发信记录" bind:value={keyword} />
    <select class="toolbar-input" aria-label="发信状态" bind:value={status} onchange={applyFilter}>
      <option value="">全部状态</option>
      <option value="SENT">已送达</option>
      <option value="FAILED">失败</option>
      <option value="PENDING">排队 / 定时</option>
      <option value="SENDING">发送中</option>
      <option value="CANCELED">已取消</option>
    </select>
    {#if session.capabilities.admin}
      <select class="toolbar-input" aria-label="发信来源" bind:value={sourceApp} onchange={applyFilter}>
        <option value="">全部来源</option>
        <option value="photolib">PhotoLib</option>
        <option value="deplyt">Deplyt</option>
        <option value="photolib-idp">PhotolibIdp</option>
        <option value="console">控制台</option>
      </select>
    {/if}
    <button type="submit" class="button primary" disabled={loading}><Search size={16} />查询</button>
  </form>

  {#if loading && !items.length}
    <p class="empty"><QuantumLoader label="正在查询发信记录" /></p>
  {:else if !items.length}
    <p class="empty"><MailSearch size={27} /><span>{status || sourceApp || keyword.trim() ? '没有符合条件的发信记录' : '暂无发信记录'}</span></p>
  {/if}

  {#each items as m (m.id)}
    <div class="row">
      <div class="row-content">
        <div class="row-title">
          <strong>{m.subject}</strong>
          <span class={'status ' + messageStatusClass(m.status)} title={m.status}>
            {isAwaitingSchedule(m) ? '定时待发' : messageStatusLabels[m.status] || m.status}
          </span>
        </div>
        <div class="metadata">
          <span>收件人：{m.recipientName ? `${m.recipientName} <${m.recipientEmail}>` : m.recipientEmail}</span>
          {#if m.scheduledAt}<span>计划发送：{date(m.scheduledAt)}</span>{/if}
          {#if m.sentAt}<span>送达：{date(m.sentAt)}</span>{/if}
        </div>
        {#if m.errorMessage}
          <div class="metadata" style:color="var(--danger)">{m.status === 'CANCELED' ? '取消说明' : '失败原因'}：{m.errorMessage}</div>
        {/if}
        <details>
          <summary>#{m.id} · {m.sourceApp} · 创建于 {date(m.createdAt)}</summary>
          <div class="metadata">
            <span>状态：<code>{m.status}</code></span>
            {#if m.templateCode}<span>模板：<code>{m.templateCode}</code></span>{/if}
            {#if m.providerName}<span>发信服务商：{m.providerName}（{m.fromAddress || '—'}）</span>{/if}
            {#if m.senderUserName}<span>操作人：{m.senderUserName}</span>{/if}
          </div>
        </details>
      </div>
      {#if m.status === 'FAILED'}
        <div class="actions">
          <button class="button compact" disabled={busy} onclick={() => retryMessage(m)}>
            <QuantumLoader busy={busyId === m.id} label="正在重发邮件">重发</QuantumLoader>
          </button>
        </div>
      {:else if m.status === 'PENDING'}
        <div class="actions">
          <button class="button compact destructive" disabled={busy} onclick={() => cancelMessage(m)}>
            <QuantumLoader busy={busyId === m.id} label="正在取消发送">取消发送</QuantumLoader>
          </button>
        </div>
      {/if}
    </div>
  {/each}

  {#if total > pageSize}
    <div class="row">
      <span class="muted">第 {page} / {totalPages} 页</span>
      <div class="actions">
        <button class="button compact" disabled={loading || page <= 1} onclick={() => reload(page - 1)}><ChevronLeft size={15} />上一页</button>
        <button class="button compact" disabled={loading || page >= totalPages} onclick={() => reload(page + 1)}>下一页<ChevronRight size={15} /></button>
      </div>
    </div>
  {/if}
</section>

<style>
  .filters { gap: 8px; }
  .filters input { flex: 1 1 235px; min-width: 0; }
  .filters select { min-width: 0; }
  summary { margin-top: 5px; font-size: .82rem; color: var(--muted); overflow-wrap: anywhere; }
  summary:hover { color: var(--ink); }
  @container (max-width: 660px) {
    .filters input { flex-basis: 100%; }
    .filters select { flex: 1 1 90px; }
  }
  @container (max-width: 365px) {
    .filters button { flex-basis: 100%; }
  }
</style>
