<script>
  import { onMount } from 'svelte'
  import { api, date } from './api.js'

  let { onChanged, onExpired } = $props()

  let setting = $state(null)
  let attachments = $state([])
  let loading = $state(true)
  let saving = $state(false)
  let busyId = $state(null)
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
    busyId = item.id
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
      busyId = null
    }
  }

  async function deleteAttachment(item) {
    if (!confirm(`确定删除文件「${item.fileName}」吗？该操作会同步从阿里云 OSS 删除对象，已发出的历史下载链接将立即失效。`)) return
    busyId = item.id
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
      busyId = null
    }
  }
</script>

{#if error}<p class="notice danger" role="alert">{error}</p>{/if}
{#if feedback}<p class="notice success" role="status">{feedback}</p>{/if}

<section class="panel">
  <div class="panel-heading">
    <div>
      <h2>OSS 附件与下载链接有效期设置</h2>
      <p class="muted">所有通过自定义发信上传到阿里云私有 OSS 的文件均签发限时下载链接，有效期与单文件上限统一由系统管理员掌控。</p>
    </div>
    <button type="button" class="button compact" onclick={loadAll} disabled={loading}>刷新</button>
  </div>

  {#if loading && !setting}
    <p class="empty">正在读取 OSS 附件配置…</p>
  {:else if setting}
    <div class="panel-body form-stack">
      <div class="toolbar">
        <span class={'status ' + (setting.ossEnabled ? 'ok' : 'warn')}>
          {setting.ossEnabled ? '阿里云 OSS 已启用（私有 Bucket）' : '尚未配置阿里云 OSS'}
        </span>
        {#if setting.ossEnabled}
          <span class={'status ' + (setting.cdnEnabled ? 'info' : '')}>
            {setting.cdnEnabled ? `CDN Type-A 鉴权（${setting.cdnDomain}）· 上限 30 天` : 'OSS V4 预签名直连 · 上限 7 天'}
          </span>
        {/if}
        <span class="status info">当前生效有效期：{setting.ttlLabel}</span>
        <span class="status">当前单文件上限：{setting.maxFileMb} MB</span>
      </div>

      {#if !setting.ossEnabled}
        <p class="notice warning" style="margin:0">
          当前服务端尚未配置 <code>OSS_BUCKET</code> / <code>OSS_REGION</code> 等环境变量，发信人暂无法上传文件。你仍可提前预设链接有效期，待在 <code>/opt/photolib-mail/.env</code> 中补齐 OSS 配置并重启服务后立即生效。
        </p>
      {/if}

      <form class="form-stack" onsubmit={saveSetting}>
        <div>
          <strong style="font-size:.88rem;display:block;margin-bottom:8px">快速选择下载链接有效期</strong>
          <div class="actions">
            {#each availablePresets as p (p.minutes)}
              <button
                type="button"
                class={'button compact ' + (Number(ttlMinutes) === p.minutes ? 'primary' : '')}
                onclick={() => ttlMinutes = p.minutes}
              >
                {p.label}
              </button>
            {/each}
          </div>
        </div>

        <div class="form-row-2">
          <label>
            自定义链接有效期（分钟）
            <input
              type="number"
              min={setting.minTtlMinutes}
              max={setting.maxTtlMinutes}
              required
              bind:value={ttlMinutes}
            />
            <span class="form-hint">
              约等于 <strong>{formatTtlPreview(ttlMinutes)}</strong>（允许范围：{setting.minTtlMinutes} 分钟 ～ {formatTtlPreview(setting.maxTtlMinutes)}）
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
              允许范围：{setting.minFileMb} ～ {setting.maxAllowedFileMb} MB（请确保 Caddy <code>request_body max_size</code> 大于该值）
            </span>
          </label>
        </div>

        <div class="toolbar" style="justify-content:space-between">
          <span class="form-hint">
            {#if setting.updatedAt}
              上次修改：{setting.updatedByName || '管理员'} · {date(setting.updatedAt)}
            {:else}
              当前使用默认配置（24 小时 / {setting.maxFileMb} MB）
            {/if}
          </span>
          <button type="submit" class="button primary" disabled={saving}>
            {saving ? '保存中…' : '保存有效期设置'}
          </button>
        </div>
      </form>
    </div>
  {/if}
</section>

<section class="panel">
  <div class="panel-heading">
    <div>
      <h2>全部已上传 OSS 文件（{attachments.length}）</h2>
      <p class="muted">删除操作会同步清除阿里云 OSS 中的对象；若收件人反馈链接已过期，可点击「重签并复制链接」按当前有效期重新签发。</p>
    </div>
  </div>
  {#if !attachments.length}
    <p class="empty">暂无已上传的 OSS 附件文件。</p>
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
            disabled={busyId === item.id}
            onclick={() => copyResignedLink(item)}
          >
            重签并复制链接
          </button>
        {/if}
        <button
          type="button"
          class="button compact destructive"
          disabled={busyId === item.id}
          onclick={() => deleteAttachment(item)}
        >
          删除
        </button>
      </div>
    </div>
  {/each}
</section>
