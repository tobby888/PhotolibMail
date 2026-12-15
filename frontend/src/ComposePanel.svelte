<script>
  import { onMount, onDestroy } from 'svelte'
  import { api, date } from './api.js'
  import RichTextEditor from './RichTextEditor.svelte'

  let { session, onExpired } = $props()

  let directory = $state([])
  let directoryError = $state('')
  let search = $state('')
  let selected = $state([]) // [{ email, name }]
  let manualInput = $state('')
  let subject = $state('')
  let body = $state('')
  let format = $state('html')
  let wrapLayout = $state(true)
  let richEditor = $state(null)

  let attachmentSetting = $state(null)
  let attachedFiles = $state([]) // [{ attachment, downloadUrl, ttlLabel, expiresAt }]
  let historyAttachments = $state([])
  let uploadingFile = $state(false)
  let draggingOver = $state(false)
  let attachInputEl = $state(null)

  let previewHtml = $state('')
  let previewSubject = $state('')
  let previewLoading = $state(false)

  let batches = $state([])
  let activeBatchDetail = $state(null)
  let detailDialog
  let busy = $state(false)
  let error = $state('')
  let feedback = $state('')
  let pollTimer = null

  let membersWithEmail = $derived(directory.filter(u => u.email && u.email.trim()))
  let filteredMembers = $derived.by(() => {
    const kw = search.trim().toLowerCase()
    if (!kw) return membersWithEmail
    return membersWithEmail.filter(u =>
      (u.displayName || '').toLowerCase().includes(kw) ||
      (u.username || '').toLowerCase().includes(kw) ||
      (u.email || '').toLowerCase().includes(kw),
    )
  })
  let selectedEmails = $derived(new Set(selected.map(r => r.email.toLowerCase())))
  let attachedIdSet = $derived(new Set(attachedFiles.map(item => item.attachment.id)))

  async function loadInitial() {
    try {
      const [users, batchList, settingRes, attList] = await Promise.all([
        api('/api/v1/directory/users').catch(err => {
          directoryError = err.message
          return []
        }),
        api('/api/v1/compose/batches'),
        api('/api/v1/settings/attachments').catch(() => null),
        api('/api/v1/attachments?limit=30').catch(() => []),
      ])
      directory = users || []
      batches = batchList || []
      attachmentSetting = settingRes
      historyAttachments = attList || []
    } catch (err) {
      if (err.status === 401) onExpired()
      else error = err.message
    }
  }

  async function refreshBatches() {
    try {
      batches = await api('/api/v1/compose/batches')
      if (activeBatchDetail?.batch?.id && detailDialog?.open) {
        activeBatchDetail = await api(`/api/v1/compose/batches/${activeBatchDetail.batch.id}`)
      }
    } catch (err) {
      if (err.status === 401) onExpired()
    }
  }

  async function refreshAttachments() {
    try {
      const [settingRes, attList] = await Promise.all([
        api('/api/v1/settings/attachments'),
        api('/api/v1/attachments?limit=30'),
      ])
      attachmentSetting = settingRes
      historyAttachments = attList || []
    } catch (err) {
      if (err.status === 401) onExpired()
    }
  }

  onMount(() => {
    void loadInitial()
    pollTimer = setInterval(() => {
      const hasRunning = batches.some(b => b.status === 'RUNNING') || activeBatchDetail?.batch?.status === 'RUNNING'
      if (hasRunning) void refreshBatches()
    }, 3000)
  })

  onDestroy(() => {
    if (pollTimer) clearInterval(pollTimer)
  })

  function toggleMember(u) {
    const email = (u.email || '').trim()
    if (!email) return
    const key = email.toLowerCase()
    if (selectedEmails.has(key)) {
      selected = selected.filter(r => r.email.toLowerCase() !== key)
    } else {
      selected = [...selected, { email, name: u.displayName || u.username }]
    }
  }

  function selectAllFiltered() {
    const next = [...selected]
    const seen = new Set(next.map(r => r.email.toLowerCase()))
    for (const u of filteredMembers) {
      const email = u.email.trim()
      if (!seen.has(email.toLowerCase())) {
        seen.add(email.toLowerCase())
        next.push({ email, name: u.displayName || u.username })
      }
    }
    selected = next
  }

  function addManualRecipients() {
    const tokens = manualInput.split(/[\r\n,;，；]+/).map(s => s.trim()).filter(Boolean)
    if (!tokens.length) return
    const next = [...selected]
    const seen = new Set(next.map(r => r.email.toLowerCase()))
    const bad = []
    for (const token of tokens) {
      let name = ''
      let email = token
      const m = token.match(/^(.+?)\s*<([^<>\s@]+@[^<>\s@]+)>$/)
      if (m) {
        name = m[1].trim()
        email = m[2].trim()
      }
      if (!/^[^\s@]+@[^\s@]+\.[^\s@]+$/.test(email)) {
        bad.push(token)
        continue
      }
      const key = email.toLowerCase()
      if (!seen.has(key)) {
        seen.add(key)
        next.push({ email, name })
      }
    }
    selected = next
    manualInput = bad.join('\n')
    if (bad.length) error = `以下邮箱格式不正确，未添加：${bad.join('、')}`
    else error = ''
  }

  function removeRecipient(email) {
    const key = email.toLowerCase()
    selected = selected.filter(r => r.email.toLowerCase() !== key)
  }

  function escapeHtmlAttr(str) {
    return String(str)
      .replaceAll('&', '&amp;')
      .replaceAll('"', '&quot;')
      .replaceAll('<', '&lt;')
      .replaceAll('>', '&gt;')
  }

  async function uploadSingleFile(file) {
    if (!attachmentSetting?.ossEnabled) {
      error = '尚未配置阿里云 OSS，无法上传文件。请联系系统管理员配置服务端 OSS 参数。'
      return null
    }
    const maxBytes = (attachmentSetting.maxFileMb || 50) * 1024 * 1024
    if (file.size > maxBytes) {
      error = `文件「${file.name}」超过管理员设置的单文件上限（最大 ${attachmentSetting.maxFileMb} MB）`
      return null
    }
    uploadingFile = true
    error = ''
    try {
      const formData = new FormData()
      formData.append('file', file, file.name)
      const res = await api('/api/v1/attachments', {
        method: 'POST',
        body: formData,
      })
      historyAttachments = [res.attachment, ...historyAttachments.filter(a => a.id !== res.attachment.id)]
      return res
    } catch (err) {
      if (err.status === 401) onExpired()
      else error = err.message
      return null
    } finally {
      uploadingFile = false
    }
  }

  async function uploadImageForEditor(file) {
    const res = await uploadSingleFile(file)
    if (!res) return null
    feedback = `图片「${res.attachment.fileName}」已上传至 OSS 并插入正文（有效期 ${res.ttlLabel}，有效至 ${date(res.expiresAt)}）`
    return {
      downloadUrl: res.downloadUrl,
      fileName: res.attachment.fileName,
      ttlLabel: res.ttlLabel,
      expiresAt: res.expiresAt,
    }
  }

  async function uploadFileAndAttach(file) {
    const res = await uploadSingleFile(file)
    if (!res) return null
    if (!attachedIdSet.has(res.attachment.id)) {
      attachedFiles = [...attachedFiles, res]
    }
    feedback = `文件「${res.attachment.fileName}」已上传到 OSS 并签发限时下载链接（有效期 ${res.ttlLabel}）`
    return res
  }

  async function handleAttachInputChange(event) {
    const files = Array.from(event.currentTarget?.files || [])
    event.currentTarget.value = ''
    for (const f of files) {
      await uploadFileAndAttach(f)
    }
  }

  async function handleDropFiles(event) {
    event.preventDefault()
    draggingOver = false
    const files = Array.from(event.dataTransfer?.files || [])
    for (const f of files) {
      await uploadFileAndAttach(f)
    }
  }

  function removeAttachedFile(id) {
    attachedFiles = attachedFiles.filter(item => item.attachment.id !== id)
  }

  function insertAttachmentLinkIntoBody(item) {
    const url = escapeHtmlAttr(item.downloadUrl)
    const label = escapeHtmlAttr(`${item.attachment.fileName}（限时下载 · 有效期 ${item.ttlLabel}）`)
    if (format === 'html' && richEditor) {
      richEditor.insertHtml(`<p><a href="${url}" target="_blank" rel="noopener noreferrer">${label}</a></p>`)
    } else {
      body = (body ? body + '\n' : '') + `${item.attachment.fileName}（有效期 ${item.ttlLabel}）：${item.downloadUrl}`
    }
    feedback = `已将「${item.attachment.fileName}」的限时下载链接插入正文`
  }

  function insertAttachmentImageIntoBody(item) {
    if (!item.attachment.isImage) return
    const url = escapeHtmlAttr(item.downloadUrl)
    const alt = escapeHtmlAttr(item.attachment.fileName)
    if (format !== 'html') {
      format = 'html'
    }
    if (richEditor) {
      richEditor.insertHtml(`<p><img src="${url}" alt="${alt}" style="max-width:100%;height:auto;border-radius:8px;" /></p>`)
    } else {
      body = (body ? body + '\n' : '') + `<p><img src="${url}" alt="${alt}" style="max-width:100%;height:auto;border-radius:8px;" /></p>`
    }
    feedback = `已将图片「${item.attachment.fileName}」插入富文本正文`
  }

  async function copyUrl(url, fileName, ttlLabel) {
    try {
      if (navigator.clipboard?.writeText) {
        await navigator.clipboard.writeText(url)
        feedback = `已复制「${fileName}」的限时下载链接（有效期 ${ttlLabel}）`
      } else {
        feedback = `下载链接（有效期 ${ttlLabel}）：${url}`
      }
    } catch {
      feedback = `下载链接（有效期 ${ttlLabel}）：${url}`
    }
  }

  async function attachFromHistory(att) {
    if (attachedIdSet.has(att.id)) {
      feedback = `文件「${att.fileName}」已在当前邮件附件列表中`
      return
    }
    uploadingFile = true
    error = ''
    try {
      const res = await api(`/api/v1/attachments/${att.id}/sign`, { method: 'POST' })
      attachedFiles = [...attachedFiles, res]
      historyAttachments = historyAttachments.map(a => a.id === att.id ? res.attachment : a)
      feedback = `已附带「${att.fileName}」并按当前有效期（${res.ttlLabel}）重新签发链接`
    } catch (err) {
      if (err.status === 401) onExpired()
      else error = err.message
    } finally {
      uploadingFile = false
    }
  }

  async function copyFromHistory(att) {
    uploadingFile = true
    error = ''
    try {
      const res = await api(`/api/v1/attachments/${att.id}/sign`, { method: 'POST' })
      historyAttachments = historyAttachments.map(a => a.id === att.id ? res.attachment : a)
      await copyUrl(res.downloadUrl, att.fileName, res.ttlLabel)
    } catch (err) {
      if (err.status === 401) onExpired()
      else error = err.message
    } finally {
      uploadingFile = false
    }
  }

  async function deleteHistoryAttachment(att) {
    if (!confirm(`确定删除文件「${att.fileName}」吗？将同步从阿里云 OSS 删除该对象。`)) return
    error = ''
    try {
      await api(`/api/v1/attachments/${att.id}`, { method: 'DELETE' })
      historyAttachments = historyAttachments.filter(a => a.id !== att.id)
      attachedFiles = attachedFiles.filter(item => item.attachment.id !== att.id)
      feedback = `已删除附件「${att.fileName}」`
    } catch (err) {
      if (err.status === 401) onExpired()
      else error = err.message
    }
  }

  function hasMeaningfulBody(raw, fmt) {
    if (!raw || !raw.trim()) return false
    if (fmt !== 'html') return true
    if (/<img\b/i.test(raw)) return true
    const textOnly = raw.replace(/<[^>]+>/g, '').replace(/&nbsp;/gi, ' ').trim()
    return textOnly.length > 0
  }

  async function runPreview() {
    previewLoading = true
    error = ''
    try {
      const res = await api('/api/v1/compose/preview', {
        method: 'POST',
        body: {
          subject: subject || '自定义消息预览',
          body: hasMeaningfulBody(body, format) ? body : (attachedFiles.length ? '' : '（请在此输入邮件正文内容）'),
          format,
          wrapLayout,
          recipientName: selected[0]?.name || '示例收件人',
          attachmentIds: attachedFiles.map(item => item.attachment.id),
        },
      })
      previewSubject = res.subject
      previewHtml = res.html
    } catch (err) {
      if (err.status === 401) onExpired()
      else error = err.message
    } finally {
      previewLoading = false
    }
  }

  async function submitSend(event) {
    event.preventDefault()
    if (busy) return
    if (manualInput.trim()) addManualRecipients()
    if (!selected.length) {
      error = '请至少选择或添加一位收件人'
      return
    }
    if (!subject.trim()) {
      error = '请填写邮件主题'
      return
    }
    if (!hasMeaningfulBody(body, format) && !attachedFiles.length) {
      error = '请填写邮件正文内容或上传附件'
      return
    }
    const attTip = attachedFiles.length
      ? `（包含 ${attachedFiles.length} 个 OSS 限时附件，有效期 ${attachmentSetting?.ttlLabel || '由管理员配置'}）`
      : ''
    if (!confirm(`确定向 ${selected.length} 位收件人独立发送这封邮件吗？${attTip}（每人收到独立邮件，不会互相泄露邮箱）`)) return
    busy = true
    error = ''
    feedback = ''
    try {
      const batch = await api('/api/v1/compose/send', {
        method: 'POST',
        body: {
          subject,
          body,
          format,
          wrapLayout,
          recipients: selected,
          attachmentIds: attachedFiles.map(item => item.attachment.id),
        },
      })
      feedback = `已创建发信批次 #${batch.id}（共 ${batch.totalCount} 位收件人），正在后台按发信服务商策略逐一投递`
      subject = ''
      body = ''
      selected = []
      attachedFiles = []
      previewHtml = ''
      await Promise.all([refreshBatches(), refreshAttachments()])
    } catch (err) {
      if (err.status === 401) onExpired()
      else error = err.message
    } finally {
      busy = false
    }
  }

  async function openBatchDetail(batch) {
    error = ''
    try {
      activeBatchDetail = await api(`/api/v1/compose/batches/${batch.id}`)
      detailDialog.showModal()
    } catch (err) {
      if (err.status === 401) onExpired()
      else error = err.message
    }
  }

  async function retryBatch(batchId) {
    busy = true
    error = ''
    try {
      const res = await api(`/api/v1/compose/batches/${batchId}/retry`, { method: 'POST' })
      feedback = res.requeued > 0 ? `已将 ${res.requeued} 封失败邮件重新加入发送队列` : '当前批次没有失败的邮件需要重发'
      await refreshBatches()
    } catch (err) {
      if (err.status === 401) onExpired()
      else error = err.message
    } finally {
      busy = false
    }
  }
</script>

{#if !session.configured}
  <p class="notice warning">当前尚未配置可用的发信服务商，暂无法实际外发邮件。请联系管理员在「发信服务商」添加 SMTP 邮箱。</p>
{/if}
{#if error}<p class="notice danger" role="alert">{error}</p>{/if}
{#if feedback}<p class="notice success" role="status">{feedback}</p>{/if}

<div class="split-grid">
  <section class="panel">
    <div class="panel-heading">
      <div>
        <h2>撰写自定义邮件</h2>
        <p class="muted">支持富文本可视化排版与阿里云 OSS 限时附件上传，自动套用统一版式并逐人独立投递。</p>
      </div>
    </div>
    <form class="panel-body form-stack" onsubmit={submitSend}>
      <div>
        <div class="toolbar" style="justify-content:space-between;margin-bottom:6px">
          <strong style="font-size:.88rem">收件人（已选 {selected.length} 人）</strong>
          <div class="actions">
            {#if selected.length}
              <button type="button" class="button compact" onclick={() => selected = []}>清空已选</button>
            {/if}
          </div>
        </div>
        {#if selected.length}
          <div class="chip-list" style="margin-bottom:10px">
            {#each selected as rcpt (rcpt.email.toLowerCase())}
              <span class="chip">
                <span>{rcpt.name ? `${rcpt.name} <${rcpt.email}>` : rcpt.email}</span>
                <button type="button" aria-label="移除" onclick={() => removeRecipient(rcpt.email)}>×</button>
              </span>
            {/each}
          </div>
        {/if}

        <div class="form-stack" style="gap:8px">
          <div class="toolbar">
            <input class="toolbar-input" style="flex:1" placeholder="搜索 PhotolibIdp 成员姓名、账号或邮箱…" bind:value={search} />
            <button type="button" class="button compact" onclick={selectAllFiltered} disabled={!filteredMembers.length}>全选当前结果</button>
          </div>
          {#if directoryError}
            <p class="form-hint">通讯录暂不可用（{directoryError}），仍可直接手动输入邮箱。</p>
          {:else}
            <div class="directory-box">
              {#if !filteredMembers.length}
                <span class="form-hint">未找到带邮箱的匹配成员</span>
              {/if}
              {#each filteredMembers as u (u.id)}
                <label class="checkbox-inline" style="font-size:.86rem">
                  <input type="checkbox" checked={selectedEmails.has(u.email.trim().toLowerCase())} onchange={() => toggleMember(u)} />
                  <span><strong>{u.displayName}</strong> <span class="muted">(@{u.username}) · {u.email}</span></span>
                </label>
              {/each}
            </div>
          {/if}

          <div class="toolbar" style="align-items:stretch">
            <textarea rows="2" style="flex:1" bind:value={manualInput} placeholder="手动添加外部邮箱（支持逗号、分号或换行分隔，也支持「姓名 <a@b.com>」）"></textarea>
            <button type="button" class="button" onclick={addManualRecipients}>添加邮箱</button>
          </div>
        </div>
      </div>

      <label>
        邮件主题
        <input bind:value={subject} required maxlength="200" placeholder="例如：本周五摄影部例会与近期拍摄安排" />
      </label>

      <div class="toolbar" style="justify-content:space-between">
        <div class="toolbar">
          <label class="checkbox-inline"><input type="radio" name="fmt" value="html" bind:group={format} /> 富文本编辑（推荐）</label>
          <label class="checkbox-inline"><input type="radio" name="fmt" value="text" bind:group={format} /> 纯文本排版</label>
        </div>
        <label class="checkbox-inline"><input type="checkbox" bind:checked={wrapLayout} /> 自动套用公共邮件版式</label>
      </div>

      <div>
        <div class="toolbar" style="justify-content:space-between;margin-bottom:6px">
          <strong style="font-size:.88rem">正文内容</strong>
          {#if format === 'html'}
            <span class="form-hint">支持标题、加粗、列表、引用、颜色、链接{attachmentSetting?.ossEnabled ? '与直接粘贴/上传 OSS 图片' : ''}</span>
          {/if}
        </div>
        {#if format === 'html'}
          <RichTextEditor
            bind:this={richEditor}
            bind:value={body}
            ossEnabled={Boolean(attachmentSetting?.ossEnabled)}
            uploading={uploadingFile}
            onUploadImage={uploadImageForEditor}
            onUploadFile={uploadFileAndAttach}
            placeholder="请输入邮件正文，可直接选中文字设置格式，或粘贴截图上传到 OSS…"
          />
        {:else}
          <textarea rows="9" bind:value={body} placeholder="请输入纯文本正文内容，空行自动分段…"></textarea>
        {/if}
      </div>

      <div class="oss-box">
        <div class="toolbar" style="justify-content:space-between">
          <div>
            <strong style="font-size:.88rem">OSS 限时下载附件（已附带 {attachedFiles.length} 个）</strong>
            {#if attachmentSetting?.ossEnabled}
              <div class="form-hint" style="margin-top:2px">
                文件存储于私有 OSS，发送时自动生成限时下载卡片；链接有效期由管理员统一设定为 <strong>{attachmentSetting.ttlLabel}</strong>，单文件最大 {attachmentSetting.maxFileMb} MB。
              </div>
            {:else}
              <div class="form-hint" style="margin-top:2px">
                服务端尚未配置阿里云 OSS（<code>OSS_BUCKET</code>），暂无法上传文件；配置并重启后即可使用。
              </div>
            {/if}
          </div>
          {#if attachmentSetting?.ossEnabled}
            <button
              type="button"
              class="button compact"
              disabled={uploadingFile}
              onclick={() => attachInputEl?.click()}
            >
              {uploadingFile ? '上传中…' : '上传文件到 OSS'}
            </button>
          {/if}
        </div>

        {#if attachmentSetting?.ossEnabled}
          <div
            class={'oss-dropzone ' + (draggingOver ? 'drag-over' : '')}
            role="region"
            aria-label="拖拽上传文件区域"
            ondragover={(e) => { e.preventDefault(); draggingOver = true }}
            ondragleave={() => draggingOver = false}
            ondrop={handleDropFiles}
          >
            <span>将文件拖放到此处，或点击上方「上传文件到 OSS」按钮（上传后自动附带到本封邮件，也可将链接插入正文）</span>
          </div>
        {/if}

        <input
          type="file"
          multiple
          style="display:none"
          bind:this={attachInputEl}
          onchange={handleAttachInputChange}
        />

        {#if attachedFiles.length}
          <div class="oss-file-list">
            {#each attachedFiles as item (item.attachment.id)}
              <div class="oss-file-item">
                <div class="oss-file-meta">
                  <strong>{item.attachment.fileName}</strong>
                  <span class="form-hint">
                    {item.attachment.sizeLabel} · 有效期 {item.ttlLabel}（至 {date(item.expiresAt)}）
                  </span>
                </div>
                <div class="actions">
                  {#if item.attachment.isImage}
                    <button type="button" class="button compact" onclick={() => insertAttachmentImageIntoBody(item)}>插入图片</button>
                  {/if}
                  <button type="button" class="button compact" onclick={() => insertAttachmentLinkIntoBody(item)}>插入正文链接</button>
                  <button type="button" class="button compact" onclick={() => copyUrl(item.downloadUrl, item.attachment.fileName, item.ttlLabel)}>复制链接</button>
                  <button type="button" class="button compact" onclick={() => removeAttachedFile(item.attachment.id)}>移出</button>
                </div>
              </div>
            {/each}
          </div>
        {/if}

        {#if historyAttachments.length}
          <details class="oss-history">
            <summary>从已上传的 OSS 文件中选择（最近 {historyAttachments.length} 个）</summary>
            <div class="oss-file-list" style="margin-top:8px">
              {#each historyAttachments as att (att.id)}
                <div class="oss-file-item">
                  <div class="oss-file-meta">
                    <div class="row-title">
                      <strong>{att.fileName}</strong>
                      <span class="status">{att.sizeLabel}</span>
                      <span class={'status ' + (att.expired ? 'warn' : 'ok')}>
                        {att.expired ? '上次链接已过期' : `有效至 ${date(att.expiresAt)}`}
                      </span>
                    </div>
                    <span class="form-hint">上传时间：{date(att.createdAt)}{session.capabilities.admin ? ` · 上传人：${att.uploaderUserName || att.uploaderUserId}` : ''}</span>
                  </div>
                  <div class="actions">
                    {#if attachmentSetting?.ossEnabled}
                      <button
                        type="button"
                        class="button compact"
                        disabled={uploadingFile || attachedIdSet.has(att.id)}
                        onclick={() => attachFromHistory(att)}
                      >
                        {attachedIdSet.has(att.id) ? '已附带' : '附带到本邮件'}
                      </button>
                      <button type="button" class="button compact" disabled={uploadingFile} onclick={() => copyFromHistory(att)}>签发并复制</button>
                    {/if}
                    <button type="button" class="button compact destructive" onclick={() => deleteHistoryAttachment(att)}>删除</button>
                  </div>
                </div>
              {/each}
            </div>
          </details>
        {/if}
      </div>

      <div class="actions">
        <button type="button" class="button" disabled={previewLoading} onclick={runPreview}>
          {previewLoading ? '生成预览中…' : '预览最终效果'}
        </button>
        <button type="submit" class="button primary" disabled={busy || !session.configured}>
          {busy ? '提交中…' : `发送邮件（${selected.length} 人）`}
        </button>
      </div>
    </form>
  </section>

  <section class="panel">
    <div class="panel-heading">
      <div>
        <h2>发信效果预览</h2>
        <p class="muted">{previewSubject ? `主题：${previewSubject}` : '点击左侧「预览最终效果」查看富文本、附件卡片与署名品牌图标的真实邮件样式。'}</p>
      </div>
      <button type="button" class="button compact" disabled={previewLoading} onclick={runPreview}>刷新预览</button>
    </div>
    <div class="panel-body">
      {#if previewHtml}
        <iframe title="自定义邮件预览" class="preview-frame" sandbox="" srcdoc={previewHtml}></iframe>
      {:else}
        <div class="empty">填写主题与正文（或上传 OSS 附件）后点击「预览最终效果」查看渲染结果。</div>
      {/if}
    </div>
  </section>
</div>

<section class="panel">
  <div class="panel-heading">
    <div>
      <h2>自定义发信批次记录</h2>
      <p class="muted">{session.capabilities.admin ? '展示全部管理员与部长的自定义发信批次。' : '展示你发起的自定义发信批次与投递进度。'}</p>
    </div>
    <button type="button" class="button compact" onclick={refreshBatches}>刷新</button>
  </div>
  {#if !batches.length}
    <p class="empty">暂无自定义发信批次记录。</p>
  {/if}
  {#each batches as b (b.id)}
    <div class="row">
      <div class="row-content">
        <div class="row-title">
          <strong>#{b.id} {b.subject}</strong>
          <span class={'status ' + (b.status === 'COMPLETED' ? (b.failedCount > 0 ? 'warn' : 'ok') : 'info')}>
            {b.status === 'RUNNING' ? '发送中' : b.failedCount > 0 ? '已完成（部分失败）' : '全部送达'}
          </span>
          <span class="status">成功 {b.sentCount} / {b.totalCount}{b.failedCount ? ` · 失败 ${b.failedCount}` : ''}</span>
        </div>
        <div class="metadata">
          <span>发起人：{b.senderUserName}</span>
          <span>创建时间：{date(b.createdAt)}</span>
          {#if b.finishedAt}<span>完成时间：{date(b.finishedAt)}</span>{/if}
        </div>
      </div>
      <div class="actions">
        <button class="button compact" onclick={() => openBatchDetail(b)}>查看明细</button>
        {#if b.failedCount > 0}
          <button class="button compact primary" disabled={busy} onclick={() => retryBatch(b.id)}>重发失败项</button>
        {/if}
      </div>
    </div>
  {/each}
</section>

<dialog bind:this={detailDialog}>
  {#if activeBatchDetail}
    <h2>批次 #{activeBatchDetail.batch.id} 投递明细</h2>
    <p class="muted" style="margin-top:4px">{activeBatchDetail.batch.subject}（成功 {activeBatchDetail.batch.sentCount} / 共 {activeBatchDetail.batch.totalCount}）</p>
    <div style="max-height:380px;overflow-y:auto;margin-top:14px;border:1px solid var(--line);border-radius:8px">
      {#each activeBatchDetail.messages as m (m.id)}
        <div class="row" style="padding:10px 14px">
          <div class="row-content">
            <div class="row-title">
              <strong>{m.recipientName ? `${m.recipientName} <${m.recipientEmail}>` : m.recipientEmail}</strong>
              <span class={'status ' + (m.status === 'SENT' ? 'ok' : m.status === 'FAILED' ? 'err' : 'info')}>{m.status}</span>
            </div>
            <div class="metadata">
              {#if m.providerName}<span>渠道：{m.providerName}</span>{/if}
              {#if m.sentAt}<span>送达：{date(m.sentAt)}</span>{/if}
              {#if m.errorMessage}<span style="color:#8e2537">原因：{m.errorMessage}</span>{/if}
            </div>
          </div>
        </div>
      {/each}
    </div>
    <div class="dialog-actions">
      {#if activeBatchDetail.batch.failedCount > 0}
        <button type="button" class="button primary" disabled={busy} onclick={() => retryBatch(activeBatchDetail.batch.id)}>重发全部失败</button>
      {/if}
      <button type="button" class="button" onclick={() => detailDialog.close()}>关闭</button>
    </div>
  {/if}
</dialog>
