<script>
  import { onMount } from 'svelte'
  import { api, date } from './api.js'
  import ExcelImportBox from './ExcelImportBox.svelte'

  let { onExpired } = $props()

  let contacts = $state([])
  let loading = $state(true)
  let search = $state('')
  let newName = $state('')
  let newEmail = $state('')
  let editingId = $state(null)
  let editName = $state('')
  let editEmail = $state('')
  let busy = $state(false)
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

  async function addContact(event) {
    event.preventDefault()
    busy = true
    error = ''
    feedback = ''
    try {
      const c = await api('/api/v1/contacts', { method: 'POST', body: { name: newName, email: newEmail } })
      contacts = [...contacts, c].sort((a, b) => a.name.localeCompare(b.name, 'zh-CN') || a.email.localeCompare(b.email))
      feedback = `已添加联系人 ${c.name || c.email}`
      newName = ''
      newEmail = ''
    } catch (err) {
      handleErr(err)
    } finally {
      busy = false
    }
  }

  function startEdit(c) {
    editingId = c.id
    editName = c.name
    editEmail = c.email
  }

  async function saveEdit() {
    busy = true
    error = ''
    try {
      const c = await api(`/api/v1/contacts/${editingId}`, { method: 'PUT', body: { name: editName, email: editEmail } })
      contacts = contacts.map(x => x.id === c.id ? c : x)
      editingId = null
      feedback = `已更新联系人 ${c.name || c.email}`
    } catch (err) {
      handleErr(err)
    } finally {
      busy = false
    }
  }

  async function remove(c) {
    if (!confirm(`确定从通讯录删除「${c.name || c.email}」吗？`)) return
    error = ''
    try {
      await api(`/api/v1/contacts/${c.id}`, { method: 'DELETE' })
      contacts = contacts.filter(x => x.id !== c.id)
      feedback = `已删除联系人 ${c.name || c.email}`
    } catch (err) {
      handleErr(err)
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

{#if error}<p class="notice danger" role="alert">{error}</p>{/if}
{#if feedback}<p class="notice success" role="status">{feedback}</p>{/if}

<section class="panel">
  <div class="panel-heading">
    <div>
      <h2>我的通讯录</h2>
      <p class="muted">保存常用的外部收件人（仅自己可见），撰写邮件时可在收件人栏直接选择。</p>
    </div>
    <button type="button" class="button compact" onclick={() => showImport = !showImport}>
      {showImport ? '收起导入' : '从 Excel 导入'}
    </button>
  </div>
  <div class="panel-body form-stack">
    {#if showImport}
      <ExcelImportBox confirmLabel="保存到通讯录" onConfirm={importContacts} {onExpired} />
    {/if}
    <form class="toolbar" onsubmit={addContact}>
      <input class="toolbar-input" style="flex:1" bind:value={newName} maxlength="100" placeholder="姓名（可选）" aria-label="姓名" />
      <input class="toolbar-input" style="flex:2" type="email" bind:value={newEmail} required placeholder="邮箱地址" aria-label="邮箱地址" />
      <button type="submit" class="button primary" disabled={busy || !newEmail.trim()}>添加联系人</button>
    </form>
  </div>
  <div class="tabs-bar">
    <input class="toolbar-input" style="flex:1" bind:value={search} placeholder="搜索姓名或邮箱…" aria-label="搜索通讯录" />
    <span class="status">{filtered.length} / {contacts.length} 位</span>
  </div>
  {#if loading}
    <p class="empty">正在加载通讯录…</p>
  {:else if !contacts.length}
    <p class="empty">通讯录为空。可在上方手动添加，或从 Excel 批量导入。</p>
  {:else if !filtered.length}
    <p class="empty">没有匹配的联系人。</p>
  {/if}
  {#each filtered as c (c.id)}
    <div class="row">
      {#if editingId === c.id}
        <div class="toolbar" style="flex:1">
          <input class="toolbar-input" style="flex:1" bind:value={editName} maxlength="100" placeholder="姓名" aria-label="姓名" />
          <input class="toolbar-input" style="flex:2" type="email" bind:value={editEmail} placeholder="邮箱" aria-label="邮箱" />
        </div>
        <div class="actions">
          <button type="button" class="button compact primary" disabled={busy || !editEmail.trim()} onclick={saveEdit}>保存</button>
          <button type="button" class="button compact" onclick={() => editingId = null}>取消</button>
        </div>
      {:else}
        <div class="row-content">
          <div class="row-title">
            <strong>{c.name || '（未填写姓名）'}</strong>
            <span class="muted">{c.email}</span>
          </div>
          <div class="metadata"><span>更新于 {date(c.updatedAt)}</span></div>
        </div>
        <div class="actions">
          <button type="button" class="button compact" onclick={() => startEdit(c)}>编辑</button>
          <button type="button" class="button compact destructive" onclick={() => remove(c)}>删除</button>
        </div>
      {/if}
    </div>
  {/each}
</section>
