<script>
  import { FileSpreadsheet } from '@lucide/svelte'
  import { api } from './api.js'
  import QuantumLoader from './QuantumLoader.svelte'

  // onConfirm(list, { saveToContacts }) receives [{ name, email }] the user kept checked.
  let { confirmLabel = '添加选中项', showSaveOption = false, onConfirm, onExpired } = $props()

  let inputEl = $state(null)
  let parsing = $state(false)
  let confirming = $state(false)
  let error = $state('')
  let result = $state(null)
  let fileName = $state('')
  let rows = $state([]) // [{ name, email, row, checked }]
  let saveToContacts = $state(false)

  let checkedCount = $derived(rows.filter(r => r.checked).length)

  async function handleFile(file) {
    if (!file || parsing || confirming) return
    error = ''
    result = null
    rows = []
    fileName = file.name
    if (file.size > 5 * 1024 * 1024) {
      error = '表格文件不能超过 5 MB'
      return
    }
    parsing = true
    try {
      const form = new FormData()
      form.append('file', file, file.name)
      const res = await api('/api/v1/recipients/import', { method: 'POST', body: form })
      result = res
      rows = (res.recipients || []).map(r => ({ ...r, checked: true }))
      if (!rows.length) error = '表格中没有找到有效的邮箱地址'
    } catch (err) {
      if (err.status === 401) onExpired?.()
      else error = err.message
    } finally {
      parsing = false
    }
  }

  function onChange(event) {
    const file = event.currentTarget.files?.[0]
    event.currentTarget.value = ''
    void handleFile(file)
  }

  function onDrop(event) {
    event.preventDefault()
    void handleFile(event.dataTransfer?.files?.[0])
  }

  function setAll(v) {
    rows = rows.map(r => ({ ...r, checked: v }))
  }

  async function confirm() {
    const list = rows.filter(r => r.checked).map(r => ({ name: r.name.trim(), email: r.email.trim() }))
    if (!list.length || confirming) return
    confirming = true
    try {
      const ok = await onConfirm?.(list, { saveToContacts })
      if (ok !== false) reset()
    } finally {
      confirming = false
    }
  }

  function reset() {
    result = null
    rows = []
    fileName = ''
    error = ''
  }
</script>

<div class="import-box">
  <div
    class="oss-dropzone"
    role="region"
    aria-label="拖拽导入表格"
    ondragover={(e) => e.preventDefault()}
    ondrop={onDrop}
  >
    <div class="toolbar" style:justify-content="center">
      <button type="button" class="button compact" disabled={parsing || confirming} onclick={() => inputEl?.click()}>
        <QuantumLoader busy={parsing} label="正在解析表格"><FileSpreadsheet size={16} />选择 Excel / CSV 文件</QuantumLoader>
      </button>
      <span>或将文件拖放到此处</span>
    </div>
    <div class="form-hint" style:margin-top="6px">
      文件上限 5 MB。自动识别姓名和邮箱列，同一格内的多个邮箱用分号分隔。
    </div>
  </div>
  <input type="file" accept=".xlsx,.xlsm,.csv,.txt" hidden bind:this={inputEl} onchange={onChange} />

  {#if error}<p class="form-hint" style:color="var(--danger)" role="alert">{error}</p>{/if}

  {#if result && rows.length}
    <div class="import-summary">
      <span>
        <strong>{fileName}</strong>
        {#if result.sheet}· 工作表「{result.sheet}」{/if}
        · 姓名列：{result.nameColumn || '未识别'} · 邮箱列：{result.emailColumn}
      </span>
      <span class="form-hint">
        识别到 {rows.length} 个邮箱{result.duplicates ? `，已合并重复 ${result.duplicates} 个` : ''}{result.invalid?.length ? `，跳过无效 ${result.invalid.length} 行` : ''}{result.truncated ? '（超出上限，仅读取前 5000 个）' : ''}
      </span>
    </div>
    <div class="directory-box" style="max-height:240px">
      {#each rows as r, i (r.email.toLowerCase())}
        <div class="import-row">
          <input type="checkbox" bind:checked={rows[i].checked} aria-label={`选择 ${r.email}`} />
          <input class="toolbar-input compact-input" bind:value={rows[i].name} placeholder="姓名（可选）" aria-label="姓名" />
          <span class="import-email">{r.email}</span>
          <span class="form-hint">第 {r.row} 行</span>
        </div>
      {/each}
    </div>
    {#if result.invalid?.length}
      <details class="oss-history">
        <summary>查看被跳过的 {result.invalid.length} 行</summary>
        <ul class="form-hint" style="margin:6px 0 0;padding-left:18px">
          {#each result.invalid as bad}
            <li>第 {bad.row} 行：{bad.value}（{bad.reason}）</li>
          {/each}
        </ul>
      </details>
    {/if}
    <div class="toolbar" style="justify-content:space-between">
      <div class="toolbar">
        <button type="button" class="button compact" onclick={() => setAll(true)}>全选</button>
        <button type="button" class="button compact" onclick={() => setAll(false)}>全不选</button>
        {#if showSaveOption}
          <label class="checkbox-inline" style="font-size:.84rem"><input type="checkbox" bind:checked={saveToContacts} /> 同时保存到我的通讯录</label>
        {/if}
      </div>
      <div class="toolbar">
        <button type="button" class="button compact" disabled={confirming} onclick={reset}>取消</button>
        <button type="button" class="button compact primary" disabled={!checkedCount || confirming} onclick={confirm}>
          <QuantumLoader busy={confirming} label="正在导入联系人">{confirmLabel}（{checkedCount}）</QuantumLoader>
        </button>
      </div>
    </div>
  {/if}
</div>
