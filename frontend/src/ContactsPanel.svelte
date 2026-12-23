<script>
  import { onMount } from 'svelte'
  import { BookUser, Plus, Search, Upload } from '@lucide/svelte'
  import { api, date } from './api.js'
  import ExcelImportBox from './ExcelImportBox.svelte'
  import QuantumLoader from './QuantumLoader.svelte'

  let { onExpired } = $props()

  let contacts = $state([])
  let loading = $state(true)
  let search = $state('')
  let contactDialog
  let dialogError = $state('')
  let editingId = $state(null)
  let editName = $state('')
  let editEmail = $state('')
  let busy = $state(false)
  let removingId = $state(null)
  let error = $state('')
  let feedback = $state('')
  let showImport = $state(false)

  let filtered = $derived.by(() => {
    const kw = search.trim().toLowerCase()
    if (!kw) return contacts
    return contacts.filter(c => c.name.toLowerCase().includes(kw) || c.email.toLowerCase().includes(kw))
  })

  function handleErr(err) {
    if (err.status === 401) onExpired()
    else error = err.message
  }

  async function load() {
    loading = true
    try {
      contacts = await api('/api/v1/contacts')
    } catch (err) {
      handleErr(err)
    } finally {
      loading = false
    }
  }

  onMount(load)

  function startEdit(c) {
    editingId = c?.id ?? null
    editName = c?.name || ''
    editEmail = c?.email || ''
    dialogError = ''
    contactDialog.showModal()
  }

  async function saveContact(event) {
    event.preventDefault()
    if (busy) return
    busy = true
    dialogError = ''
    error = ''
    feedback = ''
    const creating = editingId === null
    try {
      const c = await api(creating ? '/api/v1/contacts' : `/api/v1/contacts/${editingId}`, {
        method: creating ? 'POST' : 'PUT',
        body: { name: editName, email: editEmail },
      })
      contacts = (creating ? [...contacts, c] : contacts.map(x => x.id === c.id ? c : x))
        .sort((a, b) => a.name.localeCompare(b.name, 'zh-CN') || a.email.localeCompare(b.email))
      feedback = `已${creating ? '添加' : '更新'}联系人 ${c.name || c.email}`
      contactDialog.close()
    } catch (err) {
      if (err.status === 401 || !contactDialog.open) handleErr(err)
      else dialogError = err.message
    } finally {
      busy = false
    }
  }

  async function remove(c) {
    if (!confirm(`确定从通讯录删除「${c.name || c.email}」吗？`)) return
    removingId = c.id
    error = ''
    try {
      await api(`/api/v1/contacts/${c.id}`, { method: 'DELETE' })
      contacts = contacts.filter(x => x.id !== c.id)
      feedback = `已删除联系人 ${c.name || c.email}`
    } catch (err) {
      handleErr(err)
    } finally {
      removingId = null
    }
  }

  async function importContacts(list) {
    error = ''
    try {
      const res = await api('/api/v1/contacts/batch', { method: 'POST', body: { contacts: list } })
      feedback = `导入完成：新增 ${res.created} 位，更新姓名 ${res.updated} 位，未变化 ${res.skipped} 位`
      showImport = false
      await load()
      return true
    } catch (err) {
      handleErr(err)
      return false
    }
  }
</script>

<header class="page-heading">
  <div>
    <h1>通讯录</h1>
    <p>这里的联系人仅你可见，写信时可以直接选择。</p>
  </div>
  <div class="actions">
    <button class="button" aria-expanded={showImport} onclick={() => showImport = !showImport}>
      <Upload size={16} />{showImport ? '收起导入' : '从 Excel 导入'}
    </button>
    <button class="button primary" disabled={busy || loading} onclick={() => startEdit()}><Plus size={16} />添加联系人</button>
  </div>
</header>

{#if error}<p class="notice danger" role="alert">{error}</p>{/if}
{#if feedback}<p class="notice success" role="status">{feedback}</p>{/if}

{#if showImport}
  <div class="panel panel-body">
    <ExcelImportBox confirmLabel="保存到通讯录" onConfirm={importContacts} {onExpired} />
  </div>
{/if}

<section class="panel">
  <div class="panel-heading">
    <div class="contact-search">
      <Search size={16} />
      <input type="search" class="toolbar-input" bind:value={search} placeholder="搜索姓名或邮箱" aria-label="搜索通讯录" />
    </div>
    <span class="muted">{search.trim() ? `${filtered.length} / ${contacts.length} 位` : `共 ${contacts.length} 位联系人`}</span>
  </div>
  {#if loading}
    <p class="empty"><QuantumLoader label="正在加载通讯录" /></p>
  {:else if !contacts.length}
    <p class="empty"><BookUser size={27} /><span>还没有联系人，可手动添加或从表格导入。</span></p>
  {:else if !filtered.length}
    <p class="empty">没有匹配的联系人。</p>
  {/if}
  {#each filtered as c (c.id)}
    <div class="row contact">
      <div class="row-content">
        <div class="row-title">
          <strong>{c.name || c.email}</strong>
          {#if c.name}<span class="muted">{c.email}</span>{/if}
        </div>
        <div class="metadata">更新于 {date(c.updatedAt)}</div>
      </div>
      <div class="actions">
        <button class="button compact" disabled={busy} onclick={() => startEdit(c)}>编辑</button>
        <button class="button compact destructive" disabled={busy || removingId !== null} onclick={() => remove(c)}>
          <QuantumLoader busy={removingId === c.id} label="正在删除联系人">删除</QuantumLoader>
        </button>
      </div>
    </div>
  {/each}
</section>

<dialog bind:this={contactDialog} aria-labelledby="contact-title">
  <form onsubmit={saveContact}>
    <h2 id="contact-title">{editingId === null ? '添加联系人' : '编辑联系人'}</h2>
    {#if dialogError}<p class="notice danger" role="alert">{dialogError}</p>{/if}
    <div class="form-stack">
      <label>姓名（可选）<input bind:value={editName} maxlength="100" autocomplete="off" /></label>
      <label>邮箱地址<input type="email" bind:value={editEmail} required placeholder="name@example.com" autocomplete="off" /></label>
    </div>
    <div class="dialog-actions">
      <button type="button" class="button" onclick={() => contactDialog.close()}>取消</button>
      <button type="submit" class="button primary" disabled={busy || !editEmail.trim()}>
        <QuantumLoader {busy} label="正在保存联系人">保存</QuantumLoader>
      </button>
    </div>
  </form>
</dialog>

<style>
  .contact-search { display: flex; align-items: center; position: relative; color: var(--muted); flex: 1; min-width: 140px; max-width: 420px; }
  .contact-search :global(svg) { position: absolute; left: 12px; pointer-events: none; }
  .contact-search input { width: 100%; min-width: 0; padding-left: 36px; color: var(--ink); }
  .contact .row-content { flex-basis: 170px; }
  dialog { max-width: min(440px, calc(100% - 32px)); }
</style>
