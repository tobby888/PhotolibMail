<script>
  import { onMount, onDestroy } from 'svelte'
  import { api, date, toBeijingInput, fromBeijingInput, messageStatusClass, isAwaitingSchedule } from './api.js'
  import RichTextEditor from './RichTextEditor.svelte'
  import ExcelImportBox from './ExcelImportBox.svelte'

  let { session, onExpired } = $props()

  let directory = $state([])
  let directoryError = $state('')
  let search = $state('')
  let selected = $state([]) // [{ email, name }]
  let quickInput = $state('') // unified input: search members/contacts or type/paste emails
  let suggestOpen = $state(false)
  let suggestIndex = $state(0)
  let browseFilter = $state('all') // all | members | contacts
  let showBrowse = $state(true)
  let showExcel = $state(false)
  let contacts = $state([])
  let contactsLoaded = $state(false)
  let recipientFilter = $state('')
  let editingRecipient = $state(null) // lower-cased email being edited
  let editRcptName = $state('')
  let editRcptEmail = $state('')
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

  let drafts = $state([])
  let currentDraftId = $state(null)
  let currentDraftSavedAt = $state(null)
  let savedSnapshot = $state(emptySnapshot())
  let savingDraft = $state(false)
  let loadingDraftId = $state(null)

  let previewHtml = $state('')
  let previewSubject = $state('')
  let previewLoading = $state(false)

  // Scheduled sending: the server stores the batch and delivers it at this
  // time (Beijing time); the browser does not need to stay open.
  const SCHEDULE_MIN_LEAD_MS = 60 * 1000
  const SCHEDULE_MAX_AHEAD_MS = 30 * 24 * 3600 * 1000
  let scheduleEnabled = $state(false)
  let scheduleAt = $state('') // "YYYY-MM-DDTHH:mm", Beijing time
  let scheduleDate = $derived(scheduleEnabled ? fromBeijingInput(scheduleAt) : null)

  function roundUpTo5Min(ms) {
    const step = 5 * 60 * 1000
    return Math.ceil(ms / step) * step
  }
  function tomorrowAt(hhmm) {
    const day = toBeijingInput(new Date(Date.now() + 24 * 3600 * 1000)).slice(0, 10)
    return `${day}T${hhmm}`
  }
  function toggleSchedule() {
    if (scheduleEnabled && !scheduleAt) {
      scheduleAt = toBeijingInput(new Date(roundUpTo5Min(Date.now() + 3600 * 1000)))
    }
  }
  function scheduleError() {
    if (!scheduleEnabled) return ''
    if (!scheduleDate) return '请选择定时发送的时间'
    const delta = scheduleDate.getTime() - Date.now()
    if (delta < SCHEDULE_MIN_LEAD_MS) return '定时发送时间需晚于当前时间至少 1 分钟'
    if (delta > SCHEDULE_MAX_AHEAD_MS) return '定时发送时间最多只能设置在 30 天以内'
    return ''
  }

  let batches = $state([])
  let activeBatchDetail = $state(null)
  let detailDialog
  let busy = $state(false)
  let error = $state('')
  let feedback = $state('')
  let pollTimer = null

  let selectedEmails = $derived(new Set(selected.map(r => r.email.toLowerCase())))
  let contactEmails = $derived(new Set(contacts.map(c => c.email.toLowerCase())))

  // Members and address-book contacts merged into one pool, de-duplicated by email.
  let candidates = $derived.by(() => {
    const map = new Map()
    for (const u of directory) {
      const email = (u.email || '').trim()
      if (!email) continue
      const key = email.toLowerCase()
      map.set(key, { key, email, name: u.displayName || u.username || '', username: u.username || '', member: true, contact: false })
    }
    for (const c of contacts) {
      const key = c.email.toLowerCase()
      const cur = map.get(key)
      if (cur) map.set(key, { ...cur, contact: true })
      else map.set(key, { key, email: c.email, name: c.name || '', username: '', member: false, contact: true })
    }
    return [...map.values()]
  })
  let candidateByEmail = $derived(new Map(candidates.map(c => [c.key, c])))
  let memberCount = $derived(candidates.filter(c => c.member).length)
  let contactCount = $derived(candidates.filter(c => c.contact).length)

  function candidateMatches(c, kw) {
    return c.name.toLowerCase().includes(kw) || c.email.toLowerCase().includes(kw) || c.username.toLowerCase().includes(kw)
  }
  function candidateSource(c) {
    return c.member ? 'members' : 'contacts'
  }

  let browseList = $derived.by(() => {
    const kw = search.trim().toLowerCase()
    return candidates.filter(c =>
      (browseFilter === 'all' || (browseFilter === 'members' ? c.member : c.contact)) &&
      (!kw || candidateMatches(c, kw)),
    )
  })
  let browseAllSelected = $derived(browseList.length > 0 && browseList.every(c => selectedEmails.has(c.key)))

  // Autocomplete is driven by the text after the last separator in the quick input.
  let quickKeyword = $derived((quickInput.split(/[\r\n,;，；]/).pop() || '').trim().toLowerCase())
  let suggestions = $derived.by(() => {
    const kw = quickKeyword
    if (!kw) return []
    return candidates.filter(c => !selectedEmails.has(c.key) && candidateMatches(c, kw)).slice(0, 8)
  })
  let visibleSelected = $derived.by(() => {
    const kw = recipientFilter.trim().toLowerCase()
    if (!kw) return selected
    return selected.filter(r => (r.name || '').toLowerCase().includes(kw) || r.email.toLowerCase().includes(kw))
  })
  let unsavedSelectedCount = $derived(selected.filter(r => !contactEmails.has(r.email.toLowerCase())).length)
  let attachedIdSet = $derived(new Set(attachedFiles.map(item => item.attachment.id)))

  function draftPayload() {
    return {
      subject,
      body,
      format,
      wrapLayout,
      recipients: selected.map(r => ({ email: r.email, name: r.name || '', source: r.source || '' })),
      attachmentIds: attachedFiles.map(item => item.attachment.id),
    }
  }
  function emptySnapshot() {
    return JSON.stringify({ subject: '', body: '', format: 'html', wrapLayout: true, recipients: [], attachmentIds: [] })
  }
  let currentSnapshot = $derived(JSON.stringify(draftPayload()))
  let hasDraftableContent = $derived(Boolean(subject.trim() || hasMeaningfulBody(body, format) || selected.length || attachedFiles.length))
  let isDirty = $derived(currentSnapshot !== savedSnapshot && hasDraftableContent)
  let draftsEnabled = $derived(Boolean(attachmentSetting?.ossEnabled))

  async function loadInitial() {
    try {
      const [users, batchList, settingRes, attList, contactList, draftList] = await Promise.all([
        api('/api/v1/directory/users').catch(err => {
          directoryError = err.message
          return []
        }),
        api('/api/v1/compose/batches'),
        api('/api/v1/settings/attachments').catch(() => null),
        api('/api/v1/attachments?limit=30').catch(() => []),
        api('/api/v1/contacts').catch(() => null),
        api('/api/v1/drafts').catch(() => []),
      ])
      drafts = draftList || []
      directory = users || []
      if (contactList) {
        contacts = contactList
        contactsLoaded = true
      }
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

  function onBeforeUnload(event) {
    if (isDirty) {
      event.preventDefault()
      event.returnValue = ''
    }
  }

  function onComposeKeydown(event) {
    if ((event.ctrlKey || event.metaKey) && event.key.toLowerCase() === 's') {
      event.preventDefault()
      void saveDraft()
    }
  }

  onMount(() => {
    window.addEventListener('beforeunload', onBeforeUnload)
    void loadInitial()
    pollTimer = setInterval(() => {
      const active = b => b && (b.status === 'RUNNING' || (b.status === 'SCHEDULED' && new Date(b.scheduledAt).getTime() - Date.now() < 60 * 1000))
      if (batches.some(active) || active(activeBatchDetail?.batch)) void refreshBatches()
    }, 3000)
  })

  onDestroy(() => {
    window.removeEventListener('beforeunload', onBeforeUnload)
    if (pollTimer) clearInterval(pollTimer)
  })

  function toggleCandidate(c) {
    if (selectedEmails.has(c.key)) removeRecipient(c.email)
    else addRecipients([c], candidateSource(c))
  }

  function toggleAllBrowse() {
    if (browseAllSelected) {
      const drop = new Set(browseList.map(c => c.key))
      selected = selected.filter(r => !drop.has(r.email.toLowerCase()))
      return
    }
    const bySource = { members: [], contacts: [] }
    for (const c of browseList) bySource[candidateSource(c)].push(c)
    const added = addRecipients(bySource.members, 'members') + addRecipients(bySource.contacts, 'contacts')
    feedback = `已添加 ${added} 位收件人`
  }

  // Parses free text: emails, "姓名 <a@b.com>", or an exact member/contact name.
  function parseRecipientText(text) {
    const tokens = text.split(/[\r\n,;，；]+/).map(t => t.trim()).filter(Boolean)
    const found = []
    const bad = []
    for (const token of tokens) {
      let name = ''
      let email = token
      const m = token.match(/^(.+?)\s*<([^<>\s@]+@[^<>\s@]+)>$/)
      if (m) {
        name = m[1].trim().replace(/^["']|["']$/g, '')
        email = m[2].trim()
      }
      if (/^[^\s@]+@[^\s@]+\.[^\s@]+$/.test(email)) {
        const known = candidateByEmail.get(email.toLowerCase())
        found.push({ email, name: name || known?.name || '', source: known ? candidateSource(known) : 'manual' })
        continue
      }
      const kw = token.toLowerCase()
      const exact = candidates.filter(c => c.name.toLowerCase() === kw || c.username.toLowerCase() === kw)
      if (exact.length === 1) {
        found.push({ email: exact[0].email, name: exact[0].name, source: candidateSource(exact[0]) })
      } else {
        bad.push(token)
      }
    }
    return { found, bad }
  }

  function addParsed(found) {
    let added = 0
    for (const src of ['members', 'contacts', 'manual']) {
      added += addRecipients(found.filter(f => f.source === src), src)
    }
    return added
  }

  function commitQuickInput() {
    if (!quickInput.trim()) return true
    const { found, bad } = parseRecipientText(quickInput)
    addParsed(found)
    quickInput = bad.join('; ')
    suggestOpen = false
    if (bad.length) {
      error = `无法识别为邮箱或唯一的成员/联系人姓名，未添加：${bad.join('、')}`
      return false
    }
    error = ''
    return true
  }

  function pickSuggestion(c) {
    addRecipients([c], candidateSource(c))
    // Drop the keyword being typed, keep anything before the last separator.
    const idx = Math.max(...[',', ';', '，', '；', '\n'].map(sep => quickInput.lastIndexOf(sep)))
    quickInput = idx >= 0 ? quickInput.slice(0, idx + 1) : ''
    suggestIndex = 0
  }

  function onQuickKeydown(event) {
    const open = suggestOpen && suggestions.length > 0
    if (event.key === 'ArrowDown' && open) {
      event.preventDefault()
      suggestIndex = (suggestIndex + 1) % suggestions.length
    } else if (event.key === 'ArrowUp' && open) {
      event.preventDefault()
      suggestIndex = (suggestIndex - 1 + suggestions.length) % suggestions.length
    } else if (event.key === 'Enter') {
      event.preventDefault()
      if (open) pickSuggestion(suggestions[Math.min(suggestIndex, suggestions.length - 1)])
      else commitQuickInput()
    } else if (event.key === 'Escape') {
      suggestOpen = false
    }
  }

  function onQuickInput() {
    suggestOpen = true
    suggestIndex = 0
    // Typing a separator after a complete address commits it immediately.
    if (/[,;，；]\s*$/.test(quickInput)) commitQuickInput()
  }

  function onQuickPaste(event) {
    const text = event.clipboardData?.getData('text') || ''
    if (!/[\r\n,;，；]/.test(text.trim()) && !/@/.test(text)) return
    event.preventDefault()
    const { found, bad } = parseRecipientText(text)
    const added = addParsed(found)
    feedback = `已从粘贴内容添加 ${added} 位收件人`
    if (bad.length) {
      quickInput = bad.join('; ')
      error = `以下内容无法识别，未添加：${bad.join('、')}`
    }
  }

  function removeRecipient(email) {
    const key = email.toLowerCase()
    selected = selected.filter(r => r.email.toLowerCase() !== key)
  }

  // Merges recipients into the selection; returns how many were new.
  function addRecipients(list, source) {
    const next = [...selected]
    const seen = new Set(next.map(r => r.email.toLowerCase()))
    let added = 0
    for (const item of list) {
      const email = (item.email || '').trim()
      if (!email) continue
      const key = email.toLowerCase()
      if (seen.has(key)) continue
      seen.add(key)
      next.push({ email, name: (item.name || '').trim(), source })
      added++
    }
    selected = next
    return added
  }

  async function reloadContacts() {
    try {
      contacts = await api('/api/v1/contacts')
      contactsLoaded = true
    } catch (err) {
      if (err.status === 401) onExpired()
      else error = err.message
    }
  }

  async function saveContacts(list) {
    const res = await api('/api/v1/contacts/batch', { method: 'POST', body: { contacts: list.map(r => ({ name: r.name || '', email: r.email })) } })
    await reloadContacts()
    return res
  }

  async function handleExcelImport(list, { saveToContacts }) {
    const added = addRecipients(list, 'excel')
    let msg = `已从表格添加 ${added} 位收件人${list.length - added ? `（${list.length - added} 位已在列表中）` : ''}`
    if (saveToContacts) {
      try {
        const res = await saveContacts(list)
        msg += `；通讯录新增 ${res.created} 位、更新 ${res.updated} 位`
      } catch (err) {
        if (err.status === 401) { onExpired(); return false }
        error = `收件人已添加，但保存到通讯录失败：${err.message}`
      }
    }
    feedback = msg
    showExcel = false
    return true
  }

  async function saveSelectedToContacts() {
    const list = selected.filter(r => !contactEmails.has(r.email.toLowerCase()))
    if (!list.length) return
    error = ''
    try {
      const res = await saveContacts(list)
      feedback = `已将 ${res.created} 位收件人保存到我的通讯录`
    } catch (err) {
      if (err.status === 401) onExpired()
      else error = err.message
    }
  }

  async function saveOneToContacts(rcpt) {
    error = ''
    try {
      await saveContacts([rcpt])
      feedback = `已将 ${rcpt.name || rcpt.email} 保存到通讯录`
    } catch (err) {
      if (err.status === 401) onExpired()
      else error = err.message
    }
  }

  function startEditRecipient(rcpt) {
    editingRecipient = rcpt.email.toLowerCase()
    editRcptName = rcpt.name || ''
    editRcptEmail = rcpt.email
  }

  function saveEditRecipient() {
    const email = editRcptEmail.trim()
    if (!/^[^\s@]+@[^\s@]+\.[^\s@]+$/.test(email)) {
      error = `邮箱格式不正确：${email}`
      return
    }
    const key = email.toLowerCase()
    if (key !== editingRecipient && selectedEmails.has(key)) {
      error = `收件人列表中已存在 ${email}`
      return
    }
    selected = selected.map(r => r.email.toLowerCase() === editingRecipient ? { ...r, email, name: editRcptName.trim() } : r)
    editingRecipient = null
    error = ''
  }

  function removeVisibleRecipients() {
    const drop = new Set(visibleSelected.map(r => r.email.toLowerCase()))
    if (!drop.size) return
    if (!confirm(`确定移除当前筛选出的 ${drop.size} 位收件人吗？`)) return
    selected = selected.filter(r => !drop.has(r.email.toLowerCase()))
    recipientFilter = ''
  }

  const sourceLabels = { members: '成员', contacts: '通讯录', excel: 'Excel', manual: '手动' }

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

  async function refreshDrafts() {
    try {
      drafts = await api('/api/v1/drafts')
    } catch (err) {
      if (err.status === 401) onExpired()
    }
  }

  async function saveDraft({ asNew = false } = {}) {
    if (savingDraft) return
    if (!draftsEnabled) {
      error = '草稿保存在阿里云 OSS 中，服务端尚未配置 OSS，暂无法保存草稿'
      return
    }
    if (!hasDraftableContent) {
      error = '草稿内容为空：请至少填写主题、正文、收件人或附件中的一项'
      return
    }
    savingDraft = true
    error = ''
    const payload = draftPayload()
    const snapshot = JSON.stringify(payload)
    try {
      const updating = currentDraftId && !asNew
      const meta = await api(updating ? `/api/v1/drafts/${currentDraftId}` : '/api/v1/drafts', {
        method: updating ? 'PUT' : 'POST',
        body: payload,
      })
      currentDraftId = meta.id
      currentDraftSavedAt = meta.updatedAt
      savedSnapshot = snapshot
      drafts = [meta, ...drafts.filter(d => d.id !== meta.id)]
      feedback = `草稿已保存到 OSS（${date(meta.updatedAt)}）`
    } catch (err) {
      if (err.status === 401) onExpired()
      else if (err.status === 404 && currentDraftId && !asNew) {
        // The draft was deleted elsewhere: fall back to creating a new one.
        currentDraftId = null
        savingDraft = false
        return saveDraft({ asNew: true })
      } else error = `保存草稿失败：${err.message}`
    } finally {
      savingDraft = false
    }
  }

  function resetCompose() {
    subject = ''
    body = ''
    format = 'html'
    wrapLayout = true
    selected = []
    attachedFiles = []
    quickInput = ''
    recipientFilter = ''
    previewHtml = ''
    previewSubject = ''
    scheduleEnabled = false
    scheduleAt = ''
    currentDraftId = null
    currentDraftSavedAt = null
    savedSnapshot = emptySnapshot()
  }

  function newCompose() {
    if (isDirty && !confirm('当前邮件有未保存的修改，确定放弃并新建一封空白邮件吗？')) return
    resetCompose()
    error = ''
    feedback = ''
  }

  async function openDraft(d) {
    if (d.id === currentDraftId && !isDirty) return
    const reloading = d.id === currentDraftId
    if (isDirty && !confirm(reloading ? '确定放弃未保存的修改，恢复到草稿上次保存的内容吗？' : '当前邮件有未保存的修改，打开草稿会覆盖这些内容，确定继续吗？')) return
    loadingDraftId = d.id
    error = ''
    feedback = ''
    try {
      const res = await api(`/api/v1/drafts/${d.id}`)
      const c = res.content
      // Re-sign attachments so the links are fresh; skip ones that were deleted.
      const signed = []
      const missing = []
      for (const id of c.attachmentIds || []) {
        try {
          signed.push(await api(`/api/v1/attachments/${id}/sign`, { method: 'POST' }))
        } catch (err) {
          if (err.status === 401) throw err
          missing.push(id)
        }
      }
      subject = c.subject || ''
      format = c.format === 'text' ? 'text' : 'html'
      body = c.body || ''
      wrapLayout = c.wrapLayout !== false
      selected = (c.recipients || []).map(r => ({ email: r.email, name: r.name || '', source: r.source || 'manual' }))
      attachedFiles = signed
      quickInput = ''
      recipientFilter = ''
      previewHtml = ''
      previewSubject = ''
      currentDraftId = res.draft.id
      currentDraftSavedAt = res.draft.updatedAt
      // Missing attachments make the loaded state differ from what was saved.
      savedSnapshot = missing.length ? '' : JSON.stringify(draftPayload())
      feedback = `已打开草稿「${c.subject || '无主题'}」`
      if (missing.length) error = `草稿中有 ${missing.length} 个附件已被删除或无权访问，已从本邮件移除`
    } catch (err) {
      if (err.status === 401) onExpired()
      else if (err.code === 'DRAFT_CONTENT_MISSING') {
        if (confirm(`${err.message}。是否删除这条草稿记录？`)) await deleteDraft(d, { skipConfirm: true })
      } else error = `打开草稿失败：${err.message}`
    } finally {
      loadingDraftId = null
    }
  }

  async function deleteDraft(d, { skipConfirm = false } = {}) {
    if (!skipConfirm && !confirm(`确定删除草稿「${d.subject || '无主题'}」吗？OSS 中的草稿文件会一并删除。`)) return
    error = ''
    try {
      await api(`/api/v1/drafts/${d.id}`, { method: 'DELETE' })
      drafts = drafts.filter(x => x.id !== d.id)
      if (currentDraftId === d.id) {
        currentDraftId = null
        currentDraftSavedAt = null
        savedSnapshot = ''
      }
      feedback = '草稿已删除'
    } catch (err) {
      if (err.status === 401) onExpired()
      else error = `删除草稿失败：${err.message}`
    }
  }

  async function submitSend(event) {
    event.preventDefault()
    if (busy) return
    if (quickInput.trim() && !commitQuickInput()) return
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
    const schedErr = scheduleError()
    if (schedErr) {
      error = schedErr
      return
    }
    const scheduled = scheduleEnabled ? scheduleDate : null
    const question = scheduled
      ? `确定将这封邮件定时于 ${date(scheduled)}（北京时间）发送给 ${selected.length} 位收件人吗？${attTip}\n到时由服务器自动投递，提交后关闭页面也不影响；发送前可在「批次记录」中取消。`
      : `确定向 ${selected.length} 位收件人独立发送这封邮件吗？${attTip}（每人收到独立邮件，不会互相泄露邮箱）`
    if (!confirm(question)) return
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
          recipients: selected.map(r => ({ email: r.email, name: r.name || '' })),
          attachmentIds: attachedFiles.map(item => item.attachment.id),
          scheduledAt: scheduled ? scheduled.toISOString() : '',
        },
      })
      feedback = batch.scheduledAt
        ? `已创建定时发信批次 #${batch.id}（共 ${batch.totalCount} 位收件人），将于 ${date(batch.scheduledAt)} 由服务器自动发送，发送前可在下方批次记录中取消`
        : `已创建发信批次 #${batch.id}（共 ${batch.totalCount} 位收件人），正在后台按发信服务商策略逐一投递`
      const sentDraftId = currentDraftId
      resetCompose()
      if (sentDraftId) {
        try {
          await api(`/api/v1/drafts/${sentDraftId}`, { method: 'DELETE' })
          drafts = drafts.filter(d => d.id !== sentDraftId)
          feedback += '，对应草稿已自动删除'
        } catch {
          feedback += '（对应草稿未能自动删除，可在草稿箱中手动删除）'
        }
      }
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

  async function cancelBatch(b) {
    const question = b.status === 'SCHEDULED'
      ? `确定取消定时发信批次 #${b.id}「${b.subject}」吗？原定 ${date(b.scheduledAt)} 发送的邮件将不再发出。`
      : `确定停止发信批次 #${b.id} 中尚未发出的邮件吗？正在投递和已送达的邮件不受影响。`
    if (!confirm(question)) return
    busy = true
    error = ''
    try {
      const res = await api(`/api/v1/compose/batches/${b.id}/cancel`, { method: 'POST' })
      feedback = `已取消批次 #${b.id} 中 ${res.canceled} 封尚未发送的邮件`
      await refreshBatches()
    } catch (err) {
      if (err.status === 401) onExpired()
      else error = err.message
      await refreshBatches()
    } finally {
      busy = false
    }
  }

  function batchStatusLabel(b) {
    switch (b.status) {
      case 'SCHEDULED': return '定时待发'
      case 'RUNNING': return '发送中'
      case 'CANCELED': return '已取消'
      default:
        if (b.failedCount > 0) return '已完成（部分失败）'
        if (b.canceledCount > 0) return '已完成（部分取消）'
        return '全部送达'
    }
  }

  function batchStatusClass(b) {
    if (b.status === 'CANCELED') return 'warn'
    if (b.status !== 'COMPLETED') return 'info'
    return b.failedCount > 0 || b.canceledCount > 0 ? 'warn' : 'ok'
  }
</script>

<svelte:window onkeydown={onComposeKeydown} />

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
      <div class="actions">
        {#if currentDraftId}
          <span class={'status ' + (isDirty ? 'warn' : 'ok')}>
            {isDirty ? `草稿 #${currentDraftId} 有未保存的修改` : `草稿 #${currentDraftId} · 已保存 ${date(currentDraftSavedAt)}`}
          </span>
        {:else if isDirty}
          <span class="status warn">未保存</span>
        {/if}
        {#if currentDraftId || hasDraftableContent}
          <button type="button" class="button compact" onclick={newCompose}>新建邮件</button>
        {/if}
      </div>
    </div>
    <form class="panel-body form-stack" onsubmit={submitSend}>
      <div>
        <div class="toolbar" style="justify-content:space-between;margin-bottom:6px">
          <strong style="font-size:.88rem">收件人（已选 {selected.length} 人）</strong>
          <div class="actions">
            {#if unsavedSelectedCount}
              <button type="button" class="button compact" onclick={saveSelectedToContacts}>保存 {unsavedSelectedCount} 位到通讯录</button>
            {/if}
            {#if selected.length}
              <button type="button" class="button compact" onclick={() => { if (confirm(`确定清空全部 ${selected.length} 位收件人吗？`)) { selected = []; recipientFilter = '' } }}>清空已选</button>
            {/if}
          </div>
        </div>
        {#if selected.length}
          <div class="recipient-manager">
            {#if selected.length > 8}
              <div class="toolbar">
                <input class="toolbar-input" style="flex:1" placeholder="在已选收件人中搜索…" bind:value={recipientFilter} aria-label="筛选已选收件人" />
                {#if recipientFilter.trim()}
                  <span class="form-hint">{visibleSelected.length} 位匹配</span>
                  <button type="button" class="button compact" disabled={!visibleSelected.length} onclick={removeVisibleRecipients}>移除匹配项</button>
                {/if}
              </div>
            {/if}
            <div class="recipient-list">
              {#each visibleSelected as rcpt (rcpt.email.toLowerCase())}
                <div class="recipient-item">
                  {#if editingRecipient === rcpt.email.toLowerCase()}
                    <input class="toolbar-input compact-input" bind:value={editRcptName} placeholder="姓名（可选）" aria-label="姓名" />
                    <input class="toolbar-input compact-input" style="flex:2" bind:value={editRcptEmail} placeholder="邮箱" aria-label="邮箱"
                      onkeydown={(e) => { if (e.key === 'Enter') { e.preventDefault(); saveEditRecipient() } else if (e.key === 'Escape') editingRecipient = null }} />
                    <div class="actions">
                      <button type="button" class="button compact primary" onclick={saveEditRecipient}>确定</button>
                      <button type="button" class="button compact" onclick={() => editingRecipient = null}>取消</button>
                    </div>
                  {:else}
                    <div class="recipient-meta">
                      <strong>{rcpt.name || '（未填姓名）'}</strong>
                      <span class="muted">{rcpt.email}</span>
                      {#if rcpt.source}<span class="status">{sourceLabels[rcpt.source] || rcpt.source}</span>{/if}
                    </div>
                    <div class="actions">
                      {#if !contactEmails.has(rcpt.email.toLowerCase())}
                        <button type="button" class="button compact" title="保存到我的通讯录" onclick={() => saveOneToContacts(rcpt)}>存入通讯录</button>
                      {/if}
                      <button type="button" class="button compact" onclick={() => startEditRecipient(rcpt)}>编辑</button>
                      <button type="button" class="button compact" aria-label={`移除 ${rcpt.email}`} onclick={() => removeRecipient(rcpt.email)}>移除</button>
                    </div>
                  {/if}
                </div>
              {/each}
              {#if !visibleSelected.length}
                <span class="form-hint">没有匹配的已选收件人</span>
              {/if}
            </div>
          </div>
        {/if}

        <div class="recipient-adders">
          <div class="rcpt-quick">
            <div class="rcpt-input-wrap">
              <input
                class="toolbar-input"
                style="width:100%"
                bind:value={quickInput}
                oninput={onQuickInput}
                onkeydown={onQuickKeydown}
                onpaste={onQuickPaste}
                onfocus={() => suggestOpen = true}
                onblur={() => setTimeout(() => suggestOpen = false, 150)}
                placeholder="搜索成员/通讯录或输入邮箱"
                aria-label="添加收件人"
                role="combobox"
                aria-expanded={suggestOpen && suggestions.length > 0}
                aria-controls="rcpt-suggest"
                autocomplete="off"
              />
              {#if suggestOpen && suggestions.length}
                <div class="suggest-list" id="rcpt-suggest" role="listbox">
                  {#each suggestions as c, i (c.key)}
                    <button
                      type="button"
                      role="option"
                      aria-selected={i === suggestIndex}
                      class={'suggest-item ' + (i === suggestIndex ? 'active' : '')}
                      onmousedown={(e) => { e.preventDefault(); pickSuggestion(c) }}
                    >
                      <strong>{c.name || c.email}</strong>
                      <span class="muted">{c.username ? `@${c.username} · ` : ''}{c.email}</span>
                      {#if c.member}<span class="status info">成员</span>{/if}
                      {#if c.contact}<span class="status">通讯录</span>{/if}
                    </button>
                  {/each}
                </div>
              {/if}
            </div>
            <button type="button" class="button" disabled={!quickInput.trim()} onclick={commitQuickInput}>添加</button>
            <button type="button" class={'button' + (showExcel ? ' primary' : '')} onclick={() => showExcel = !showExcel}>导入 Excel</button>
            <button type="button" class="button" onclick={() => showBrowse = !showBrowse}>{showBrowse ? '收起列表' : '浏览列表'}</button>
          </div>
          <p class="form-hint">以下方式可以混合使用，结果合并到上方列表并自动去重：在输入框搜索成员/通讯录或输入邮箱（逗号、分号分隔，支持「姓名 &lt;邮箱&gt;」和批量粘贴）、在列表中勾选、导入 Excel。</p>

          <div class="recipient-excel" hidden={!showExcel}>
            <div class="toolbar" style="justify-content:space-between">
              <strong style="font-size:.85rem">从 Excel / CSV 导入</strong>
              <button type="button" class="button compact" onclick={() => showExcel = false}>收起</button>
            </div>
            <ExcelImportBox confirmLabel="添加为收件人" showSaveOption onConfirm={handleExcelImport} {onExpired} />
          </div>

          {#if showBrowse}
            <div class="recipient-browse">
              <div class="toolbar">
                <div class="segmented" role="group" aria-label="列表来源">
                  <button type="button" class:active={browseFilter === 'all'} onclick={() => browseFilter = 'all'}>全部 {candidates.length}</button>
                  <button type="button" class:active={browseFilter === 'members'} onclick={() => browseFilter = 'members'}>PhotolibIdp 成员 {memberCount}</button>
                  <button type="button" class:active={browseFilter === 'contacts'} onclick={() => browseFilter = 'contacts'}>我的通讯录 {contactCount}</button>
                </div>
                <input class="toolbar-input" style="flex:1 1 140px;min-width:0" placeholder="筛选姓名、账号或邮箱…" bind:value={search} aria-label="筛选列表" />
                <button type="button" class="button compact" disabled={!browseList.length} onclick={toggleAllBrowse}>
                  {browseAllSelected ? '取消全选' : '全选当前结果'}
                </button>
              </div>
              {#if directoryError}
                <p class="form-hint">PhotolibIdp 成员目录暂不可用（{directoryError}），仍可使用通讯录、Excel 导入或直接输入邮箱。</p>
              {/if}
              {#if !contactsLoaded}
                <p class="form-hint">通讯录加载失败，<button type="button" class="link-button" onclick={reloadContacts}>点击重试</button></p>
              {/if}
              <div class="directory-box">
                {#if !browseList.length}
                  <span class="form-hint">
                    {browseFilter === 'contacts' && !contactCount ? '通讯录为空：可在「我的通讯录」页面添加，或在已选收件人中点「存入通讯录」。' : '没有匹配的成员或联系人'}
                  </span>
                {/if}
                {#each browseList as c (c.key)}
                  <label class="checkbox-inline" style="font-size:.86rem">
                    <input type="checkbox" checked={selectedEmails.has(c.key)} onchange={() => toggleCandidate(c)} />
                    <span>
                      <strong>{c.name || '（未填姓名）'}</strong>
                      <span class="muted">{c.username ? `(@${c.username}) · ` : '· '}{c.email}</span>
                      {#if c.member}<span class="status info">成员</span>{/if}
                      {#if c.contact}<span class="status">通讯录</span>{/if}
                    </span>
                  </label>
                {/each}
              </div>
            </div>
          {/if}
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

      <div class="schedule-box">
        <div class="toolbar" style="justify-content:space-between">
          <label class="checkbox-inline">
            <input type="checkbox" bind:checked={scheduleEnabled} onchange={toggleSchedule} />
            <strong style="font-size:.88rem">定时发送</strong>
          </label>
          {#if scheduleEnabled}
            <div class="actions">
              <button type="button" class="button compact" onclick={() => scheduleAt = toBeijingInput(new Date(roundUpTo5Min(Date.now() + 3600 * 1000)))}>1 小时后</button>
              <button type="button" class="button compact" onclick={() => scheduleAt = tomorrowAt('09:00')}>明天 09:00</button>
              <button type="button" class="button compact" onclick={() => scheduleAt = tomorrowAt('14:00')}>明天 14:00</button>
            </div>
          {/if}
        </div>
        {#if scheduleEnabled}
          <div class="toolbar">
            <input
              type="datetime-local"
              class="toolbar-input"
              bind:value={scheduleAt}
              step="60"
              aria-label="计划发送时间（北京时间）"
            />
            <span class="form-hint">北京时间{scheduleDate && !scheduleError() ? ` · 将于 ${date(scheduleDate)} 发送` : ''}</span>
          </div>
          {#if scheduleAt && scheduleError()}
            <span class="form-hint" style="color:#8e2537">{scheduleError()}</span>
          {/if}
          <span class="form-hint">
            邮件在提交时生成并保存在服务器，到点由服务器自动投递，提交后关闭页面或电脑都不影响；发送前可在「批次记录」中取消。最多可提前 30 天。
            {#if attachedFiles.length}附件下载链接将从计划发送时间起计算有效期（{attachmentSetting?.ttlLabel || '由管理员配置'}）。{/if}
            {#if format === 'html' && /<(img|a)\b/i.test(body)}正文中直接插入的 OSS 图片/链接按插入时签发，请确认其有效期覆盖计划发送时间。{/if}
          </span>
        {:else}
          <span class="form-hint">勾选后可指定发送时间，由服务器按时自动发送。</span>
        {/if}
      </div>

      <div class="actions">
        <button type="button" class="button" disabled={previewLoading} onclick={runPreview}>
          {previewLoading ? '生成预览中…' : '预览最终效果'}
        </button>
        <button
          type="button"
          class="button"
          disabled={savingDraft || !draftsEnabled || !hasDraftableContent}
          title={draftsEnabled ? '保存到阿里云 OSS（Ctrl+S）' : '服务端未配置 OSS，无法保存草稿'}
          onclick={() => saveDraft()}
        >
          {savingDraft ? '保存中…' : currentDraftId ? '保存草稿' : '存为草稿'}
        </button>
        {#if currentDraftId}
          <button type="button" class="button" disabled={savingDraft || !draftsEnabled || !hasDraftableContent} onclick={() => saveDraft({ asNew: true })}>另存为新草稿</button>
        {/if}
        <button type="submit" class="button primary" disabled={busy || !session.configured}>
          {busy ? '提交中…' : scheduleEnabled ? `定时发送（${selected.length} 人）` : `发送邮件（${selected.length} 人）`}
        </button>
      </div>
      {#if !draftsEnabled && attachmentSetting}
        <p class="form-hint">草稿保存在阿里云 OSS 中，服务端配置 OSS 后即可使用草稿功能。</p>
      {/if}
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
      <h2>草稿箱（{drafts.length}）</h2>
      <p class="muted">草稿内容（主题、正文、收件人、附件）保存在阿里云私有 OSS 中，仅自己可见；发送成功后对应草稿会自动删除。</p>
    </div>
    <button type="button" class="button compact" onclick={refreshDrafts}>刷新</button>
  </div>
  {#if !drafts.length}
    <p class="empty">{draftsEnabled ? '暂无草稿。撰写邮件时点击「存为草稿」或按 Ctrl+S 即可保存。' : '服务端尚未配置阿里云 OSS，暂无法使用草稿功能。'}</p>
  {/if}
  {#each drafts as d (d.id)}
    <div class={'row' + (d.id === currentDraftId ? ' row-active' : '')}>
      <div class="row-content">
        <div class="row-title">
          <strong>{d.subject || '（无主题）'}</strong>
          {#if d.id === currentDraftId}<span class="status info">正在编辑</span>{/if}
          <span class="status">{d.recipientCount} 位收件人</span>
          {#if d.attachmentCount}<span class="status">{d.attachmentCount} 个附件</span>{/if}
        </div>
        <div class="metadata">
          <span>最后保存：{date(d.updatedAt)}</span>
          <span>创建：{date(d.createdAt)}</span>
        </div>
      </div>
      <div class="actions">
        {#if d.id === currentDraftId}
          <button type="button" class="button compact" disabled={loadingDraftId !== null || !isDirty} onclick={() => openDraft(d)}>
            {loadingDraftId === d.id ? '载入中…' : isDirty ? '放弃修改并重新载入' : '编辑中'}
          </button>
        {:else}
          <button type="button" class="button compact primary" disabled={loadingDraftId !== null} onclick={() => openDraft(d)}>
            {loadingDraftId === d.id ? '打开中…' : '继续编辑'}
          </button>
        {/if}
        <button type="button" class="button compact destructive" onclick={() => deleteDraft(d)}>删除</button>
      </div>
    </div>
  {/each}
</section>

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
          <span class={'status ' + batchStatusClass(b)}>{batchStatusLabel(b)}</span>
          <span class="status">成功 {b.sentCount} / {b.totalCount}{b.failedCount ? ` · 失败 ${b.failedCount}` : ''}{b.canceledCount ? ` · 已取消 ${b.canceledCount}` : ''}</span>
        </div>
        <div class="metadata">
          <span>发起人：{b.senderUserName}</span>
          <span>创建时间：{date(b.createdAt)}</span>
          {#if b.scheduledAt}<span>计划发送：{date(b.scheduledAt)}</span>{/if}
          {#if b.finishedAt}<span>完成时间：{date(b.finishedAt)}</span>{/if}
        </div>
      </div>
      <div class="actions">
        <button class="button compact" onclick={() => openBatchDetail(b)}>查看明细</button>
        {#if b.status === 'SCHEDULED' || b.status === 'RUNNING'}
          <button class="button compact destructive" disabled={busy} onclick={() => cancelBatch(b)}>{b.status === 'SCHEDULED' ? '取消定时发送' : '停止未发送'}</button>
        {/if}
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
    <p class="muted" style="margin-top:4px">
      {activeBatchDetail.batch.subject}（成功 {activeBatchDetail.batch.sentCount} / 共 {activeBatchDetail.batch.totalCount}{activeBatchDetail.batch.canceledCount ? `，已取消 ${activeBatchDetail.batch.canceledCount}` : ''}）
      {#if activeBatchDetail.batch.scheduledAt}<br />计划发送：{date(activeBatchDetail.batch.scheduledAt)}{/if}
    </p>
    <div style="max-height:380px;overflow-y:auto;margin-top:14px;border:1px solid var(--line);border-radius:8px">
      {#each activeBatchDetail.messages as m (m.id)}
        <div class="row" style="padding:10px 14px">
          <div class="row-content">
            <div class="row-title">
              <strong>{m.recipientName ? `${m.recipientName} <${m.recipientEmail}>` : m.recipientEmail}</strong>
              <span class={'status ' + messageStatusClass(m.status)}>{isAwaitingSchedule(m) ? 'SCHEDULED' : m.status}</span>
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
      {#if activeBatchDetail.batch.status === 'SCHEDULED' || activeBatchDetail.batch.status === 'RUNNING'}
        <button type="button" class="button destructive" disabled={busy} onclick={() => cancelBatch(activeBatchDetail.batch)}>
          {activeBatchDetail.batch.status === 'SCHEDULED' ? '取消定时发送' : '停止未发送'}
        </button>
      {/if}
      {#if activeBatchDetail.batch.failedCount > 0}
        <button type="button" class="button primary" disabled={busy} onclick={() => retryBatch(activeBatchDetail.batch.id)}>重发全部失败</button>
      {/if}
      <button type="button" class="button" onclick={() => detailDialog.close()}>关闭</button>
    </div>
  {/if}
</dialog>
