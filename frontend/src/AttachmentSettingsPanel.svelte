<script>
  import { onMount } from 'svelte'
  import { Link2, Paperclip, RefreshCw } from '@lucide/svelte'
  import { api, date } from './api.js'
  import QuantumLoader from './QuantumLoader.svelte'

  let { onChanged, onExpired } = $props()

  let setting = $state(null)
  let attachments = $state([])
  let loading = $state(true)
  let saving = $state(false)
  let operations = $state({})
  let error = $state('')
  let feedback = $state('')

  let ttlMinutes = $state(1440)
  let maxFileMb = $state(50)

  const allPresets = [
    { label: '30 分钟', minutes: 30 },
    { label: '2 小时', minutes: 120 },
    { label: '12 小时', minutes: 720 },
    { label: '24 小时', minutes: 1440 },
    { label: '3 天', minutes: 4320 },
    { label: '7 天', minutes: 10080 },
    { label: '14 天', minutes: 20160 },
    { label: '30 天', minutes: 43200 },
  ]

  let availablePresets = $derived(
    allPresets.filter(p => !setting || p.minutes <= setting.maxTtlMinutes),
  )

  function formatTtlPreview(mins) {
    const n = Number(mins)
    if (!Number.isFinite(n) || n <= 0) return '无效时长'
    if (n % 1440 === 0) return `${n / 1440} 天`
    if (n % 60 === 0) {
      const h = n / 60
      if (h > 24 && h % 24 !== 0) return `${Math.floor(h / 24)} 天 ${h % 24} 小时`
      return `${h} 小时`
    }
    if (n > 60) return `${Math.floor(n / 60)} 小时 ${n % 60} 分钟`
    return `${n} 分钟`
  }

  async function loadAll() {
    loading = true
    error = ''
    try {
      const [cfg, list] = await Promise.all([
        api('/api/v1/settings/attachments'),
        api('/api/v1/attachments?limit=100'),
      ])
      setting = cfg
      ttlMinutes = cfg.ttlMinutes
      maxFileMb = cfg.maxFileMb
      attachments = list || []
    } catch (err) {
      if (err.status === 401) onExpired()
      else error = err.message
    } finally {
      loading = false
    }
  }

  onMount(() => {
    void loadAll()
  })

  async function saveSetting(event) {
    event.preventDefault()
    if (saving) return
    saving = true
    error = ''
    feedback = ''
    try {
      const updated = await api('/api/v1/settings/attachments', {
        method: 'PUT',
        body: {
          ttlMinutes: Number(ttlMinutes),
          maxFileMb: Number(maxFileMb),
        },
      })
      setting = updated
      ttlMinutes = updated.ttlMinutes
      maxFileMb = updated.maxFileMb
      feedback = `已保存：后续上传及重新签发的 OSS 下载链接有效期均为「${updated.ttlLabel}」，单文件上限 ${updated.maxFileMb} MB`
      if (onChanged) await onChanged()
    } catch (err) {
      if (err.status === 401) onExpired()
      else error = err.message
    } finally {
      saving = false
    }
  }

  async function copyResignedLink(item) {
    operations[item.id] = 'sign'
    error = ''
    feedback = ''
    try {
      const res = await api(`/api/v1/attachments/${item.id}/sign`, { method: 'POST' })
      if (navigator.clipboard?.writeText) {
        await navigator.clipboard.writeText(res.downloadUrl)
        feedback = `已按当前有效期（${res.ttlLabel}）重新签发「${item.fileName}」的下载链接并复制到剪贴板`
      } else {
        feedback = `已重新签发下载链接（有效期 ${res.ttlLabel}）：${res.downloadUrl}`
      }
      attachments = attachments.map(a => a.id === item.id ? res.attachment : a)
    } catch (err) {
      if (err.status === 401) onExpired()
      else error = err.message
    } finally {
      delete operations[item.id]
    }
  }

  async function deleteAttachment(item) {
    if (!confirm(`确定删除文件「${item.fileName}」吗？该操作会同步从阿里云 OSS 删除对象，已发出的历史下载链接将立即失效。`)) return
    operations[item.id] = 'delete'
    error = ''
    feedback = ''
    try {
      await api(`/api/v1/attachments/${item.id}`, { method: 'DELETE' })
      attachments = attachments.filter(a => a.id !== item.id)
      feedback = `已删除附件「${item.fileName}」`
    } catch (err) {
      if (err.status === 401) onExpired()
      else error = err.message
    } finally {
      delete operations[item.id]
    }
  }
</script>

<header class="page-heading">
  <div>
    <h1>附件设置</h1>
    <p>统一设置 OSS 附件的大小上限和下载链接有效期。</p>
  </div>
  <div class="actions">
    <button class="button" onclick={loadAll} disabled={loading || saving}>
      <QuantumLoader busy={loading && !!setting} label="正在刷新附件设置"><RefreshCw size={16} />刷新</QuantumLoader>
    </button>
  </div>
</header>

{#if error}<p class="notice danger" role="alert">{error}</p>{/if}
{#if feedback}<p class="notice success" role="status">{feedback}</p>{/if}

<section class="panel">
  <div class="panel-heading">
    <h2>上传与下载</h2>
    {#if setting}
      <span class={'status ' + (setting.ossEnabled ? 'ok' : 'warn')}>
        {setting.ossEnabled ? '私有 OSS 已启用' : 'OSS 未配置'}
      </span>
    {/if}
  </div>

  {#if loading && !setting}
    <p class="empty"><QuantumLoader label="正在读取附件配置和文件" /></p>
  {:else if setting}
    <form class="panel-body form-stack" onsubmit={saveSetting}>
      {#if !setting.ossEnabled}
        <p class="notice warning" style:margin="0">
          上传暂不可用。可先保存设置，在服务端 <code>.env</code> 中补齐
          <code>OSS_BUCKET</code>、<code>OSS_REGION</code> 等配置并重启服务后生效。
        </p>
      {/if}

      <div>
        <div class="metadata current">
          <span>当前有效期 {setting.ttlLabel} · 单文件上限 {setting.maxFileMb} MB</span>
          {#if setting.ossEnabled}
            <span>{setting.cdnEnabled ? `CDN Type-A 鉴权（${setting.cdnDomain}）` : 'OSS V4 预签名直连'}</span>
          {/if}
        </div>
        <div class="actions" role="group" aria-label="快速选择下载链接有效期">
          {#each availablePresets as p (p.minutes)}
            <button
              type="button"
              class="button compact"
              class:primary={Number(ttlMinutes) === p.minutes}
              aria-pressed={Number(ttlMinutes) === p.minutes}
              onclick={() => ttlMinutes = p.minutes}
            >
              {p.label}
            </button>
          {/each}
        </div>
      </div>

      <div class="form-row-2">
        <label>
          下载链接有效期（分钟）
          <input
            type="number"
            min={setting.minTtlMinutes}
            max={setting.maxTtlMinutes}
            required
            bind:value={ttlMinutes}
          />
          <span class="form-hint">
            {formatTtlPreview(ttlMinutes)} · 可设为 {setting.minTtlMinutes} 分钟至 {formatTtlPreview(setting.maxTtlMinutes)}
          </span>
        </label>

        <label>
          单文件上传上限（MB）
          <input
            type="number"
            min={setting.minFileMb}
            max={setting.maxAllowedFileMb}
            required
            bind:value={maxFileMb}
          />
          <span class="form-hint">
            可设为 {setting.minFileMb}–{setting.maxAllowedFileMb} MB，须小于 Caddy 的 <code>request_body max_size</code>
          </span>
        </label>
      </div>

      <div class="toolbar save-row">
        <span class="form-hint">
          {#if setting.updatedAt}
            上次修改：{setting.updatedByName || '管理员'} · {date(setting.updatedAt)}
          {:else}
            当前使用默认配置
          {/if}
        </span>
        <button type="submit" class="button primary" disabled={saving || loading}>
          <QuantumLoader busy={saving} label="正在保存设置">保存设置</QuantumLoader>
        </button>
      </div>
    </form>
  {/if}
</section>

<section class="panel" hidden={loading && !setting}>
  <div class="panel-heading">
    <div>
      <h2>最近上传的附件</h2>
      <p class="metadata">重签链接时使用当前有效期。删除附件会同时清除 OSS 中的文件。</p>
    </div>
    <span class="status">{attachments.length} 个文件</span>
  </div>
  {#if !attachments.length}
    <p class="empty"><Paperclip size={27} /><span>还没有上传附件</span></p>
  {/if}
  {#each attachments as item (item.id)}
    <div class="row">
      <div class="row-content">
        <div class="row-title">
          <strong>{item.fileName}</strong>
          <span class="status">{item.sizeLabel}</span>
          {#if item.isImage}<span class="status info">图片</span>{/if}
          <span class={'status ' + (item.expired ? 'warn' : 'ok')}>
            {item.expired ? '最近链接已过期' : `有效至 ${date(item.expiresAt)}`}
          </span>
        </div>
        <div class="metadata">
          <span>上传人：{item.uploaderUserName || item.uploaderUserId}</span>
          <span>上传时间：{date(item.createdAt)}</span>
          <span>签发时长：{item.ttlLabel}</span>
          <span class="mono">{item.objectKey}</span>
        </div>
      </div>
      <div class="actions">
        {#if setting?.ossEnabled}
          <button
            type="button"
            class="button compact"
            disabled={!!operations[item.id]}
            onclick={() => copyResignedLink(item)}
          >
            <QuantumLoader busy={operations[item.id] === 'sign'} label="正在签发链接"><Link2 size={15} />重签并复制链接</QuantumLoader>
          </button>
        {/if}
        <button
          type="button"
          class="button compact destructive"
          disabled={!!operations[item.id]}
          onclick={() => deleteAttachment(item)}
        >
          <QuantumLoader busy={operations[item.id] === 'delete'} label="正在删除附件">删除</QuantumLoader>
        </button>
      </div>
    </div>
  {/each}
</section>

<style>
  .current { margin: 0 0 12px; }
  .save-row { justify-content: space-between; border-top: 1px solid var(--line); padding-top: 16px; }
</style>
