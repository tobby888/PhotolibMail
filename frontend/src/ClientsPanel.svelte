<script>
  import { onMount } from 'svelte'
  import { Blocks, Plus } from '@lucide/svelte'
  import { api, date } from './api.js'
  import QuantumLoader from './QuantumLoader.svelte'

  let { onExpired } = $props()

  let clients = $state([])
  let loading = $state(true)
  let pendingAction = $state('')
  let busy = $derived(Boolean(pendingAction))
  let error = $state('')
  let feedback = $state('')
  let issuedToken = $state(null)

  let dialog
  let editing = $state(null)
  let name = $state('')
  let clientCode = $state('')
  let description = $state('')
  let allowedText = $state('')
  let enabled = $state(true)
  let dialogError = $state('')

  const presets = [
    { name: 'PhotoLib', code: 'photolib', desc: '摄影部图片工作站（清算单、统计导出、工时邮件）', templates: ['photolib.*'] },
    { name: 'Deplyt', code: 'deplyt', desc: '自动化部署与版本切换通知', templates: ['deplyt.*'] },
    { name: 'PhotolibIdp', code: 'photolib-idp', desc: '统一认证中心（注册邮箱验证码、找回密码链接）', templates: ['idp.*'] },
  ]

  async function reload() {
    loading = true
    error = ''
    try {
      clients = (await api('/api/v1/clients')) || []
    } catch (err) {
      if (err.status === 401) onExpired()
      else error = err.message
    } finally {
      loading = false
    }
  }

  onMount(() => { void reload() })

  function openCreate(preset) {
    dialogError = ''
    editing = null
    name = preset?.name || ''
    clientCode = preset?.code || ''
    description = preset?.desc || ''
    allowedText = (preset?.templates || []).join('\n')
    enabled = true
    dialog.showModal()
  }

  function openEdit(c) {
    dialogError = ''
    editing = c
    name = c.name
    clientCode = c.clientCode
    description = c.description || ''
    allowedText = (c.allowedTemplates || []).join('\n')
    enabled = Boolean(c.enabled)
    dialog.showModal()
  }

  async function save(event) {
    event.preventDefault()
    if (busy) return
    pendingAction = 'save'
    dialogError = ''
    error = ''
    feedback = ''
    try {
      const allowedTemplates = allowedText.split(/[\r\n,]+/).map(s => s.trim()).filter(Boolean)
      if (editing) {
        await api(`/api/v1/clients/${editing.id}`, {
          method: 'PUT',
          body: { name, description, allowedTemplates, enabled },
        })
        feedback = `已更新接入应用「${name}」`
      } else {
        const res = await api('/api/v1/clients', {
          method: 'POST',
          body: { name, clientCode, description, allowedTemplates },
        })
        issuedToken = { name: res.client.name, clientCode: res.client.clientCode, token: res.token }
      }
      dialog.close()
      await reload()
    } catch (err) {
      if (err.status === 401) onExpired()
      else if (dialog.open) dialogError = err.message
      else error = err.message
    } finally {
      pendingAction = ''
    }
  }

  async function rotate(c) {
    if (busy || !confirm(`确定重置「${c.name}」(${c.clientCode}) 的 API Token 吗？旧 Token 将立即失效。`)) return
    pendingAction = `rotate:${c.id}`
    error = ''
    try {
      const res = await api(`/api/v1/clients/${c.id}/rotate`, { method: 'POST' })
      issuedToken = { name: res.client.name, clientCode: res.client.clientCode, token: res.token }
      await reload()
    } catch (err) {
      if (err.status === 401) onExpired()
      else error = err.message
    } finally {
      pendingAction = ''
    }
  }

  async function remove(c) {
    if (busy || !confirm(`确定删除接入应用「${c.name}」吗？`)) return
    pendingAction = `remove:${c.id}`
    error = ''
    try {
      await api(`/api/v1/clients/${c.id}`, { method: 'DELETE' })
      feedback = `已删除接入应用「${c.name}」`
      await reload()
    } catch (err) {
      if (err.status === 401) onExpired()
      else error = err.message
    } finally {
      pendingAction = ''
    }
  }
</script>

<header class="page-heading">
  <div>
    <h1>接入应用</h1>
    <p>为每个应用签发独立的 API 令牌，管理发信和模板调用权限。</p>
  </div>
  <div class="actions">
    <button class="button primary" disabled={busy} onclick={() => openCreate(null)}><Plus size={16} />新建接入应用</button>
  </div>
</header>

{#if error}<p class="notice danger" role="alert">{error}</p>{/if}
{#if feedback}<p class="notice success" role="status">{feedback}</p>{/if}
{#if issuedToken}
  <div class="secret-box" role="status">
    <strong>「{issuedToken.name}」的令牌仅显示一次，请立即复制到对应服务的 .env 文件中。</strong>
    <div>应用标识：<code>{issuedToken.clientCode}</code></div>
    <div>API Token：<code style:user-select="all">{issuedToken.token}</code></div>
    <div><button class="button compact" onclick={() => issuedToken = null}>我已保存</button></div>
  </div>
{/if}

<section class="panel">
  <div class="panel-heading">
    <h2>快速添加</h2>
    <div class="actions">
      {#each presets as preset (preset.code)}
        <button class="button compact" aria-label={`快速添加 ${preset.name}`} disabled={busy} onclick={() => openCreate(preset)}>
          <Plus size={14} />{preset.name}
        </button>
      {/each}
    </div>
  </div>

  {#if loading && !clients.length}
    <p class="empty"><QuantumLoader label="正在读取接入应用列表" /></p>
  {:else if !clients.length}
    <p class="empty"><Blocks size={27} /><span>还没有接入应用</span></p>
  {/if}

  {#each clients as c (c.id)}
    <div class="row">
      <div class="row-content">
        <div class="row-title">
          <strong>{c.name}</strong>
          <code>{c.clientCode}</code>
          <span class={'status ' + (c.enabled ? 'ok' : '')}>{c.enabled ? '已启用' : '已停用'}</span>
        </div>
        {#if c.description}<p class="metadata">{c.description}</p>{/if}
        <div class="metadata">
          <span>令牌前缀 <code>{c.tokenPrefix}…</code></span>
          <span>允许模板：{c.allowedTemplates?.length ? c.allowedTemplates.join('、') : '全部模板'}</span>
          <span>最近调用：{date(c.lastUsedAt)}</span>
          <span>更新于：{date(c.updatedAt)}</span>
        </div>
      </div>
      <div class="actions">
        <button class="button compact" disabled={busy} onclick={() => openEdit(c)}>配置</button>
        <button class="button compact" disabled={busy} onclick={() => rotate(c)}>
          <QuantumLoader busy={pendingAction === `rotate:${c.id}`} label="正在轮换令牌">轮换令牌</QuantumLoader>
        </button>
        <button class="button compact destructive" disabled={busy} onclick={() => remove(c)}>
          <QuantumLoader busy={pendingAction === `remove:${c.id}`} label="正在删除接入应用">删除</QuantumLoader>
        </button>
      </div>
    </div>
  {/each}
</section>

<dialog bind:this={dialog} aria-labelledby="client-title">
  <form onsubmit={save}>
    <h2 id="client-title">{editing ? `编辑接入应用 · ${editing.name}` : '新建接入应用'}</h2>
    {#if dialogError}<p class="notice danger" role="alert">{dialogError}</p>{/if}
    <div class="form-stack">
      <label>应用名称 <input bind:value={name} required maxlength="100" placeholder="例如 PhotoLib 或 Deplyt" /></label>
      <label>应用标识（唯一） <input bind:value={clientCode} disabled={Boolean(editing)} required pattern="[a-z0-9][a-z0-9_.-]{1,63}" placeholder="例如 photolib" /></label>
      <label>说明（可选） <input bind:value={description} maxlength="250" /></label>
      <label>
        允许调用的模板
        <textarea rows="3" bind:value={allowedText} placeholder="deplyt.*"></textarea>
        <span class="form-hint">每行一个模板标识，可用前缀匹配（如 <code>deplyt.*</code>）。留空允许调用所有模板。</span>
      </label>
      {#if editing}
        <label class="checkbox-inline"><input type="checkbox" bind:checked={enabled} /> 启用该接入应用</label>
      {/if}
    </div>
    <div class="dialog-actions">
      <button type="button" class="button" onclick={() => dialog.close()}>取消</button>
      <button type="submit" class="button primary" disabled={busy}>
        <QuantumLoader busy={pendingAction === 'save'} label={editing ? '保存中' : '正在创建并签发令牌'}>{editing ? '保存' : '创建并签发令牌'}</QuantumLoader>
      </button>
    </div>
  </form>
</dialog>
