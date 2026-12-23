<script>
  import { onMount } from 'svelte'
  import { ArrowDown, ArrowUp, Plus, Server } from '@lucide/svelte'
  import { api, date } from './api.js'
  import QuantumLoader from './QuantumLoader.svelte'

  let { session, onChanged, onExpired } = $props()

  let providers = $state([])
  let envFallback = $state(null)
  let encrypting = $state(true)
  let loading = $state(true)
  let pendingAction = $state('')
  let busy = $derived(Boolean(pendingAction))
  let error = $state('')
  let feedback = $state('')

  let dialog
  let testDialog
  let dialogError = $state('')
  let editingId = $state(null)
  let form = $state(emptyForm())
  let testingProvider = $state(null)
  let testTarget = $state('')

  function emptyForm() {
    return {
      name: '',
      host: '',
      port: 465,
      username: '',
      password: '',
      fromAddress: '',
      fromName: '',
      replyTo: '',
      ccText: '',
      security: 'SSL',
      rateLimitPerMin: 0,
      enabled: true,
    }
  }

  async function reload() {
    loading = true
    error = ''
    try {
      const res = await api('/api/v1/providers')
      providers = res.providers || []
      envFallback = res.envFallback || null
      encrypting = Boolean(res.encrypting)
    } catch (err) {
      if (err.status === 401) onExpired()
      else error = err.message
    } finally {
      loading = false
    }
  }

  onMount(() => {
    testTarget = session.user?.email || ''
    void reload()
  })

  function openCreate() {
    dialogError = ''
    editingId = null
    form = emptyForm()
    dialog.showModal()
  }

  function openEdit(p) {
    dialogError = ''
    editingId = p.id
    form = {
      name: p.name,
      host: p.host,
      port: p.port,
      username: p.username,
      password: '',
      fromAddress: p.fromAddress || '',
      fromName: p.fromName || '',
      replyTo: p.replyTo || '',
      ccText: (p.ccAddresses || []).join('\n'),
      security: p.security || 'SSL',
      rateLimitPerMin: p.rateLimitPerMin || 0,
      enabled: Boolean(p.enabled),
    }
    dialog.showModal()
  }

  async function saveProvider(event) {
    event.preventDefault()
    if (busy) return
    pendingAction = 'save'
    dialogError = ''
    error = ''
    feedback = ''
    try {
      const ccAddresses = form.ccText.split(/[\r\n,;]+/).map(s => s.trim()).filter(Boolean)
      const body = {
        name: form.name,
        driver: 'SMTP',
        host: form.host,
        port: Number(form.port),
        username: form.username,
        password: form.password,
        fromAddress: form.fromAddress,
        fromName: form.fromName,
        replyTo: form.replyTo,
        ccAddresses,
        security: form.security,
        rateLimitPerMin: Number(form.rateLimitPerMin) || 0,
        enabled: Boolean(form.enabled),
      }
      if (editingId) {
        await api(`/api/v1/providers/${editingId}`, { method: 'PUT', body })
        feedback = `已更新发信服务商「${form.name}」`
      } else {
        await api('/api/v1/providers', { method: 'POST', body })
        feedback = `已添加发信服务商「${form.name}」`
      }
      dialog.close()
      await reload()
      onChanged?.()
    } catch (err) {
      if (err.status === 401) onExpired()
      else if (dialog.open) dialogError = err.message
      else error = err.message
    } finally {
      pendingAction = ''
    }
  }

  async function move(index, delta) {
    const target = index + delta
    if (busy || target < 0 || target >= providers.length) return
    const copy = [...providers]
    const [item] = copy.splice(index, 1)
    copy.splice(target, 0, item)
    pendingAction = `${delta < 0 ? 'up' : 'down'}:${item.id}`
    error = ''
    try {
      providers = await api('/api/v1/providers/order', {
        method: 'PUT',
        body: { ids: copy.map(p => p.id) },
      })
      feedback = '已更新发信服务商优先级顺序'
      onChanged?.()
    } catch (err) {
      if (err.status === 401) onExpired()
      else error = err.message
    } finally {
      pendingAction = ''
    }
  }

  async function toggleEnabled(p) {
    pendingAction = `toggle:${p.id}`
    error = ''
    try {
      await api(`/api/v1/providers/${p.id}`, {
        method: 'PUT',
        body: {
          name: p.name,
          driver: p.driver,
          host: p.host,
          port: p.port,
          username: p.username,
          password: '',
          fromAddress: p.fromAddress || '',
          fromName: p.fromName || '',
          replyTo: p.replyTo || '',
          ccAddresses: p.ccAddresses || [],
          security: p.security,
          rateLimitPerMin: p.rateLimitPerMin || 0,
          enabled: !p.enabled,
        },
      })
      feedback = `${!p.enabled ? '已启用' : '已停用'}发信服务商「${p.name}」`
      await reload()
      onChanged?.()
    } catch (err) {
      if (err.status === 401) onExpired()
      else error = err.message
    } finally {
      pendingAction = ''
    }
  }

  async function removeProvider(p) {
    if (busy || !confirm(`确定删除发信服务商「${p.name}」吗？`)) return
    pendingAction = `remove:${p.id}`
    error = ''
    try {
      await api(`/api/v1/providers/${p.id}`, { method: 'DELETE' })
      feedback = `已删除发信服务商「${p.name}」`
      await reload()
      onChanged?.()
    } catch (err) {
      if (err.status === 401) onExpired()
      else error = err.message
    } finally {
      pendingAction = ''
    }
  }

  function openTest(p) {
    dialogError = ''
    testingProvider = p
    testTarget = testTarget || session.user?.email || ''
    testDialog.showModal()
  }

  async function runTest(event) {
    event.preventDefault()
    if (busy || !testingProvider) return
    pendingAction = 'test'
    dialogError = ''
    error = ''
    feedback = ''
    try {
      const res = await api(`/api/v1/providers/${testingProvider.id}/test`, {
        method: 'POST',
        body: { to: testTarget.trim() },
      })
      testDialog.close()
      feedback = `测试成功！已通过「${res.providerName}」(${res.fromAddress}) 向 ${res.email} 发送连通性测试邮件`
      await reload()
    } catch (err) {
      if (err.status === 401) onExpired()
      else if (testDialog.open) dialogError = err.message
      else error = err.message
    } finally {
      pendingAction = ''
    }
  }
</script>

<header class="page-heading">
  <div>
    <h1>发信服务商</h1>
    <p>按优先级使用已启用的 SMTP 服务商。投递失败或限频时，自动尝试下一家。</p>
  </div>
  <div class="actions">
    <button class="button primary" disabled={busy} onclick={openCreate}><Plus size={16} />添加发信服务商</button>
  </div>
</header>

{#if !encrypting}
  <p class="notice warning">当前未配置 <code>MAIL_ENCRYPTION_KEY</code>，新保存的服务商密码将以明文前缀写入 MySQL。生产环境请务必配置密钥并重新保存密码。</p>
{/if}
{#if error}<p class="notice danger" role="alert">{error}</p>{/if}
{#if feedback}<p class="notice success" role="status">{feedback}</p>{/if}

<section class="panel">
  {#if loading && !providers.length}
    <p class="empty"><QuantumLoader label="正在读取发信服务商配置" /></p>
  {:else if !providers.length}
    <p class="empty"><Server size={27} /><span>尚未在控制台添加 SMTP 发信服务商</span></p>
  {/if}

  {#each providers as p, idx (p.id)}
    <div class="row provider">
      <div class="row-content">
        <div class="row-title">
          <span class="priority" title="发信优先级">#{idx + 1}</span>
          <strong>{p.name}</strong>
          <span class={'status ' + (p.enabled ? 'ok' : '')}>{p.enabled ? '已启用' : '已停用'}</span>
          {#if !p.passwordEncrypted}<span class="status warn">密码明文存储</span>{/if}
          {#if p.rateLimitPerMin > 0}<span class="status">限速 {p.rateLimitPerMin} 封/分</span>{/if}
        </div>
        <div class="metadata">
          <code>{p.host}:{p.port} ({p.security})</code>
          <span>{p.sender}{#if p.fromName}（{p.fromName}）{/if}</span>
          {#if p.username !== p.sender}<span>登录名：{p.username}</span>{/if}
          {#if p.replyTo}<span>回复地址：{p.replyTo}</span>{/if}
          {#if p.ccAddresses?.length}<span>默认抄送：{p.ccAddresses.join('、')}</span>{/if}
        </div>
        <div class="metadata">
          {#if p.passwordEncrypted}<span>密码已用 AES-GCM 加密</span>{/if}
          <span>最近成功：{date(p.lastSuccessAt)}</span>
          {#if p.lastFailureAt}<span>最近失败：{date(p.lastFailureAt)}</span>{/if}
          {#if p.lastError}<span style:color="var(--danger)">最近报错：{p.lastError}</span>{/if}
        </div>
      </div>
      <div class="actions">
        <button class="button compact" title="上移" aria-label={`上移 ${p.name}`} disabled={busy || idx === 0} onclick={() => move(idx, -1)}>
          <QuantumLoader busy={pendingAction === `up:${p.id}`} label="正在上移"><ArrowUp size={15} /></QuantumLoader>
        </button>
        <button class="button compact" title="下移" aria-label={`下移 ${p.name}`} disabled={busy || idx === providers.length - 1} onclick={() => move(idx, 1)}>
          <QuantumLoader busy={pendingAction === `down:${p.id}`} label="正在下移"><ArrowDown size={15} /></QuantumLoader>
        </button>
        <button class="button compact" disabled={busy} onclick={() => openTest(p)}>测试</button>
        <button class="button compact" disabled={busy} onclick={() => toggleEnabled(p)}>
          <QuantumLoader busy={pendingAction === `toggle:${p.id}`} label={p.enabled ? '正在停用' : '正在启用'}>{p.enabled ? '停用' : '启用'}</QuantumLoader>
        </button>
        <button class="button compact" disabled={busy} onclick={() => openEdit(p)}>编辑</button>
        <button class="button compact destructive" disabled={busy} onclick={() => removeProvider(p)}>
          <QuantumLoader busy={pendingAction === `remove:${p.id}`} label="正在删除发信服务商">删除</QuantumLoader>
        </button>
      </div>
    </div>
  {/each}

  {#if envFallback}
    <div class="row fallback">
      <div class="row-content">
        <div class="row-title">
          <strong>备用服务商</strong>
          <span class="status">.env · 只读</span>
          <code>{envFallback.host}:{envFallback.port} ({envFallback.security})</code>
        </div>
        <div class="metadata">
          <span>{envFallback.sender} · 在所有已启用的服务商之后尝试</span>
        </div>
      </div>
    </div>
  {/if}
</section>

<dialog bind:this={dialog} aria-labelledby="provider-title">
  <form onsubmit={saveProvider}>
    <h2 id="provider-title">{editingId ? '编辑发信服务商' : '添加发信服务商'}</h2>
    {#if dialogError}<p class="notice danger" role="alert">{dialogError}</p>{/if}
    <div class="form-stack">
      <label>服务商名称 <input bind:value={form.name} required maxlength="100" placeholder="例如：腾讯企业邮主账号 / 阿里邮件推送" /></label>
      <div class="form-row-2">
        <label>SMTP 服务器地址 <input bind:value={form.host} required placeholder="例如 smtp.exmail.qq.com" /></label>
        <label>端口 <input type="number" min="1" max="65535" bind:value={form.port} required /></label>
      </div>
      <div class="form-row-2">
        <label>
          加密方式
          <select bind:value={form.security}>
            <option value="SSL">SSL / TLS（常用端口 465）</option>
            <option value="STARTTLS">STARTTLS（常用端口 587）</option>
            <option value="NONE">无加密（仅本地测试）</option>
          </select>
        </label>
        <label>单服务商每分钟发信上限（0 为不限） <input type="number" min="0" max="10000" bind:value={form.rateLimitPerMin} /></label>
      </div>
      <div class="form-row-2">
        <label>SMTP 登录名 <input bind:value={form.username} required placeholder="邮箱地址或 apikey" /></label>
        <label>
          {editingId ? '密码 / 授权码（留空保持原密码）' : '密码 / 授权码'}
          <input type="password" bind:value={form.password} required={!editingId} autocomplete="new-password" />
        </label>
      </div>
      <div class="form-row-2">
        <label>发件地址（登录名不是邮箱时必填） <input bind:value={form.fromAddress} placeholder="例如 noreply@example.com" /></label>
        <label>发件人显示名（可选） <input bind:value={form.fromName} placeholder="留空自动使用品牌名称" /></label>
      </div>
      <label>默认回信地址 Reply-To（可选） <input bind:value={form.replyTo} placeholder="例如 admin@example.com" /></label>
      <label>默认抄送地址 Cc（可选，每行一个） <textarea rows="2" bind:value={form.ccText} placeholder="audit@example.com"></textarea></label>
      <label class="checkbox-inline"><input type="checkbox" bind:checked={form.enabled} /> 启用该发信服务商</label>
    </div>
    <div class="dialog-actions">
      <button type="button" class="button" onclick={() => dialog.close()}>取消</button>
      <button type="submit" class="button primary" disabled={busy}>
        <QuantumLoader busy={pendingAction === 'save'} label="保存中">保存</QuantumLoader>
      </button>
    </div>
  </form>
</dialog>

<dialog bind:this={testDialog} aria-labelledby="test-provider-title">
  {#if testingProvider}
    <form onsubmit={runTest}>
      <h2 id="test-provider-title">测试发信 · {testingProvider.name}</h2>
      {#if dialogError}<p class="notice danger" role="alert">{dialogError}</p>{/if}
      <div class="form-stack">
        <p class="muted">仅通过该服务商发送一封测试邮件，失败后不会切换服务商。</p>
        <label>测试收件邮箱 <input type="email" bind:value={testTarget} required placeholder="you@example.com" /></label>
      </div>
      <div class="dialog-actions">
        <button type="button" class="button" onclick={() => testDialog.close()}>取消</button>
        <button type="submit" class="button primary" disabled={busy}>
          <QuantumLoader busy={pendingAction === 'test'} label="发送中">立即发送测试信</QuantumLoader>
        </button>
      </div>
    </form>
  {/if}
</dialog>

<style>
  .provider .row-content { flex-basis: 310px; }
  .priority { color: var(--muted); font-variant-numeric: tabular-nums; }
  .fallback { background: var(--subtle); }
  .empty + .fallback { border-top: 1px solid var(--line); }
</style>
