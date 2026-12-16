<script>
  import { onMount } from 'svelte'
  import { api, date } from './api.js'

  let { onExpired } = $props()

  let clients = $state([])
  let loading = $state(true)
  let busy = $state(false)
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
    editing = null
    name = preset?.name || ''
    clientCode = preset?.code || ''
    description = preset?.desc || ''
    allowedText = (preset?.templates || []).join('\n')
    enabled = true
    dialog.showModal()
  }

  function openEdit(c) {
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
    busy = true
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
      else error = err.message
    } finally {
      busy = false
    }
  }

  async function rotate(c) {
    if (busy || !confirm(`确定重置「${c.name}」(${c.clientCode}) 的 API Token 吗？旧 Token 将立即失效。`)) return
    busy = true
    error = ''
    try {
      const res = await api(`/api/v1/clients/${c.id}/rotate`, { method: 'POST' })
      issuedToken = { name: res.client.name, clientCode: res.client.clientCode, token: res.token }
      await reload()
    } catch (err) {
      if (err.status === 401) onExpired()
      else error = err.message
    } finally {
      busy = false
    }
  }

  async function remove(c) {
    if (busy || !confirm(`确定删除接入应用「${c.name}」吗？`)) return
    busy = true
    error = ''
    try {
      await api(`/api/v1/clients/${c.id}`, { method: 'DELETE' })
      feedback = `已删除接入应用「${c.name}」`
      await reload()
    } catch (err) {
      if (err.status === 401) onExpired()
      else error = err.message
    } finally {
      busy = false
    }
  }
</script>

{#if error}<p class="notice danger" role="alert">{error}</p>{/if}
{#if feedback}<p class="notice success" role="status">{feedback}</p>{/if}
{#if issuedToken}
  <div class="secret-box" role="status">
    <strong>接入应用「{issuedToken.name}」已生成 API Token（明文仅展示一次，请立即复制到对应服务的 .env）：</strong>
    <div>应用标识：<code>{issuedToken.clientCode}</code></div>
    <div>API Token：<code>{issuedToken.token}</code></div>
    <div><button class="button compact" onclick={() => issuedToken = null}>我已保存</button></div>
  </div>
{/if}

<section class="panel">
  <div class="panel-heading">
    <div>
      <h2>接入应用与发信令牌（API Token）</h2>
      <p class="muted">为 PhotoLib、Deplyt、PhotolibIdp 等业务服务签发独立调用凭证，统一调用 <code>POST /api/v1/send</code> 与模板渲染接口。</p>
    </div>
    <div class="actions">
      <button class="button compact" onclick={() => openCreate({ name: 'PhotoLib', code: 'photolib', desc: '摄影部图片工作站（清算单、统计导出、工时邮件）', templates: ['photolib.*'] })}>+ 快速添加 PhotoLib</button>
      <button class="button compact" onclick={() => openCreate({ name: 'Deplyt', code: 'deplyt', desc: '自动化部署与版本切换通知', templates: ['deplyt.*'] })}>+ 快速添加 Deplyt</button>
      <button class="button compact" onclick={() => openCreate({ name: 'PhotolibIdp', code: 'photolib-idp', desc: '统一认证中心（注册邮箱验证码、找回密码链接）', templates: ['idp.*'] })}>+ 快速添加 PhotolibIdp</button>
      <button class="button primary" onclick={() => openCreate(null)}>+ 新建接入应用</button>
    </div>
  </div>

  {#if loading && !clients.length}
    <p class="empty">正在读取接入应用列表…</p>
  {:else if !clients.length}
    <p class="empty">尚未创建任何接入应用。可点击右上角快速为 PhotoLib 与 Deplyt 签发令牌。</p>
  {/if}

  {#each clients as c (c.id)}
    <div class="row">
      <div class="row-content">
        <div class="row-title">
          <strong>{c.name}</strong>
          <code>{c.clientCode}</code>
          <span class={'status ' + (c.enabled ? 'ok' : 'err')}>{c.enabled ? '启用' : '已停用'}</span>
          <code>Token 前缀: {c.tokenPrefix}…</code>
        </div>
        {#if c.description}<p class="muted" style="margin-top:4px">{c.description}</p>{/if}
        <div class="metadata">
          <span>允许模板：{c.allowedTemplates?.length ? c.allowedTemplates.join('、') : '全部模板'}</span>
          <span>最近调用：{date(c.lastUsedAt)}</span>
          <span>更新于：{date(c.updatedAt)}</span>
        </div>
      </div>
      <div class="actions">
        <button class="button compact" disabled={busy} onclick={() => openEdit(c)}>配置</button>
        <button class="button compact" disabled={busy} onclick={() => rotate(c)}>轮换令牌</button>
        <button class="button compact destructive" disabled={busy} onclick={() => remove(c)}>删除</button>
      </div>
    </div>
  {/each}
</section>

<dialog bind:this={dialog}>
  <form onsubmit={save}>
    <h2>{editing ? `编辑接入应用 · ${editing.name}` : '新建接入应用'}</h2>
    <div class="form-stack">
      <label>应用名称 <input bind:value={name} required maxlength="100" placeholder="例如 PhotoLib 或 Deplyt" /></label>
      <label>应用标识（唯一） <input bind:value={clientCode} disabled={Boolean(editing)} required pattern="[a-z0-9][a-z0-9_.-]{1,63}" placeholder="例如 photolib" /></label>
      <label>说明（可选） <input bind:value={description} maxlength="250" /></label>
      <label>
        允许调用的模板白名单（留空不限，支持前缀通配如 <code>deplyt.*</code>，每行一条）
        <textarea rows="3" bind:value={allowedText} placeholder="deplyt.*"></textarea>
      </label>
      {#if editing}
        <label class="checkbox-inline"><input type="checkbox" bind:checked={enabled} /> 启用该接入应用</label>
      {/if}
    </div>
    <div class="dialog-actions">
      <button type="button" class="button" onclick={() => dialog.close()}>取消</button>
      <button type="submit" class="button primary" disabled={busy}>{editing ? '保存' : '创建并签发令牌'}</button>
    </div>
  </form>
</dialog>
