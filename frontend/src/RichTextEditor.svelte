<script>
  let {
    value = $bindable(''),
    placeholder = '请输入邮件正文内容…',
    ossEnabled = false,
    uploading = false,
    onUploadImage = null,
    onUploadFile = null,
  } = $props()

  let mode = $state('visual') // 'visual' | 'source'
  let editorEl = $state(null)
  let imageInputEl = $state(null)
  let fileInputEl = $state(null)

  let showLinkBar = $state(false)
  let linkUrl = $state('')
  let linkText = $state('')
  let linkError = $state('')

  let lastSyncedHtml = ''
  let savedRange = null

  const textColors = [
    { label: '默认深色', value: '#182433' },
    { label: '品牌蓝色', value: '#2c5282' },
    { label: '重点红色', value: '#c0392b' },
    { label: '通过绿色', value: '#1e6440' },
    { label: '提示橙色', value: '#b26a00' },
    { label: '次要灰色', value: '#64748b' },
  ]

  $effect(() => {
    const current = value || ''
    if (mode === 'visual' && editorEl && current !== lastSyncedHtml) {
      editorEl.innerHTML = current
      lastSyncedHtml = current
    }
  })

  function captureSelection() {
    if (!editorEl) return
    const sel = window.getSelection()
    if (!sel || sel.rangeCount === 0) return
    const range = sel.getRangeAt(0)
    if (editorEl.contains(range.commonAncestorContainer)) {
      savedRange = range.cloneRange()
    }
  }

  function restoreSelection() {
    if (!editorEl) return
    editorEl.focus()
    if (!savedRange) return
    const sel = window.getSelection()
    if (!sel) return
    sel.removeAllRanges()
    sel.addRange(savedRange)
  }

  function syncFromDom() {
    if (!editorEl) return
    const html = editorEl.innerHTML
    lastSyncedHtml = html
    value = html
  }

  function exec(cmd, arg = null) {
    if (mode !== 'visual' || !editorEl) return
    restoreSelection()
    try {
      document.execCommand(cmd, false, arg)
    } catch {
      // ignore unsupported command
    }
    syncFromDom()
    captureSelection()
  }

  export function insertHtml(htmlSnippet) {
    if (!htmlSnippet) return
    if (mode === 'source' || !editorEl) {
      value = (value ? value + '\n' : '') + htmlSnippet
      return
    }
    restoreSelection()
    let inserted = false
    try {
      inserted = document.execCommand('insertHTML', false, htmlSnippet)
    } catch {
      inserted = false
    }
    if (!inserted) {
      editorEl.insertAdjacentHTML('beforeend', htmlSnippet)
    }
    syncFromDom()
    captureSelection()
  }

  function switchMode(next) {
    if (next === mode) return
    if (next === 'visual') {
      lastSyncedHtml = '\0'
    }
    showLinkBar = false
    mode = next
  }

  function openLinkBar() {
    captureSelection()
    linkError = ''
    const sel = window.getSelection()
    const selectedText = sel && editorEl && sel.rangeCount > 0 && editorEl.contains(sel.getRangeAt(0).commonAncestorContainer)
      ? sel.toString().trim()
      : ''
    linkText = selectedText
    linkUrl = 'https://'
    showLinkBar = !showLinkBar
  }

  function escapeAttr(str) {
    return String(str)
      .replaceAll('&', '&amp;')
      .replaceAll('"', '&quot;')
      .replaceAll('<', '&lt;')
      .replaceAll('>', '&gt;')
  }

  function confirmInsertLink() {
    const rawUrl = linkUrl.trim()
    if (!rawUrl || !/^(https?:\/\/|mailto:)/i.test(rawUrl)) {
      linkError = '请输入以 https://、http:// 或 mailto: 开头的有效链接'
      return
    }
    const label = linkText.trim() || rawUrl
    insertHtml(`<a href="${escapeAttr(rawUrl)}" target="_blank" rel="noopener noreferrer">${escapeAttr(label)}</a>`)
    showLinkBar = false
    linkUrl = ''
    linkText = ''
    linkError = ''
  }

  async function handleImageSelected(event) {
    const file = event.currentTarget?.files?.[0]
    event.currentTarget.value = ''
    if (!file || !onUploadImage) return
    const res = await onUploadImage(file)
    if (res?.downloadUrl) {
      const alt = escapeAttr(res.fileName || file.name)
      const url = escapeAttr(res.downloadUrl)
      insertHtml(`<p><img src="${url}" alt="${alt}" style="max-width:100%;height:auto;border-radius:8px;" /></p>`)
    }
  }

  async function handleFileSelected(event) {
    const file = event.currentTarget?.files?.[0]
    event.currentTarget.value = ''
    if (!file || !onUploadFile) return
    await onUploadFile(file)
  }

  async function handlePaste(event) {
    if (!ossEnabled || !onUploadImage || uploading) return
    const files = event.clipboardData?.files
    if (!files || !files.length) return
    const file = files[0]
    if (!/^image\/(png|jpeg|jpg|gif|webp)$/i.test(file.type || '')) return
    event.preventDefault()
    captureSelection()
    const res = await onUploadImage(file)
    if (res?.downloadUrl) {
      const alt = escapeAttr(res.fileName || file.name || 'image')
      const url = escapeAttr(res.downloadUrl)
      insertHtml(`<p><img src="${url}" alt="${alt}" style="max-width:100%;height:auto;border-radius:8px;" /></p>`)
    }
  }
</script>

<div class="rte-box">
  <div class="rte-toolbar" role="toolbar" aria-label="富文本格式工具栏">
    {#if mode === 'visual'}
      <div class="rte-group">
        <button type="button" class="rte-btn" title="正文段落" onmousedown={(e) => e.preventDefault()} onclick={() => exec('formatBlock', '<p>')}>正文</button>
        <button type="button" class="rte-btn" title="一级小节标题" onmousedown={(e) => e.preventDefault()} onclick={() => exec('formatBlock', '<h2>')}>H2</button>
        <button type="button" class="rte-btn" title="二级小节标题" onmousedown={(e) => e.preventDefault()} onclick={() => exec('formatBlock', '<h3>')}>H3</button>
      </div>
      <div class="rte-group">
        <button type="button" class="rte-btn" title="加粗" onmousedown={(e) => e.preventDefault()} onclick={() => exec('bold')}><strong>B</strong></button>
        <button type="button" class="rte-btn" title="斜体" onmousedown={(e) => e.preventDefault()} onclick={() => exec('italic')}><em>I</em></button>
        <button type="button" class="rte-btn" title="下划线" onmousedown={(e) => e.preventDefault()} onclick={() => exec('underline')}><u>U</u></button>
        <button type="button" class="rte-btn" title="删除线" onmousedown={(e) => e.preventDefault()} onclick={() => exec('strikeThrough')}><s>S</s></button>
      </div>
      <div class="rte-group">
        <button type="button" class="rte-btn" title="无序列表" onmousedown={(e) => e.preventDefault()} onclick={() => exec('insertUnorderedList')}>• 列表</button>
        <button type="button" class="rte-btn" title="有序列表" onmousedown={(e) => e.preventDefault()} onclick={() => exec('insertOrderedList')}>1. 编号</button>
        <button type="button" class="rte-btn" title="引用块" onmousedown={(e) => e.preventDefault()} onclick={() => exec('formatBlock', '<blockquote>')}>引用</button>
        <button type="button" class="rte-btn" title="分割线" onmousedown={(e) => e.preventDefault()} onclick={() => exec('insertHorizontalRule')}>分割线</button>
      </div>
      <div class="rte-group">
        <button type="button" class="rte-btn" title="左对齐" onmousedown={(e) => e.preventDefault()} onclick={() => exec('justifyLeft')}>左</button>
        <button type="button" class="rte-btn" title="居中对齐" onmousedown={(e) => e.preventDefault()} onclick={() => exec('justifyCenter')}>中</button>
        <button type="button" class="rte-btn" title="右对齐" onmousedown={(e) => e.preventDefault()} onclick={() => exec('justifyRight')}>右</button>
      </div>
      <div class="rte-group rte-colors" aria-label="文字颜色">
        {#each textColors as c (c.value)}
          <button
            type="button"
            class="rte-color-dot"
            style={`background:${c.value}`}
            title={`文字颜色：${c.label}`}
            aria-label={`文字颜色：${c.label}`}
            onmousedown={(e) => e.preventDefault()}
            onclick={() => exec('foreColor', c.value)}
          ></button>
        {/each}
      </div>
      <div class="rte-group">
        <button type="button" class="rte-btn" class:active={showLinkBar} title="插入超链接" onmousedown={(e) => e.preventDefault()} onclick={openLinkBar}>链接</button>
        {#if onUploadImage}
          <button
            type="button"
            class="rte-btn"
            disabled={!ossEnabled || uploading}
            title={ossEnabled ? '上传图片到 OSS 并插入正文（也支持直接 Ctrl+V 粘贴截图）' : '尚未配置阿里云 OSS，暂无法上传图片'}
            onmousedown={(e) => e.preventDefault()}
            onclick={() => { captureSelection(); imageInputEl?.click() }}
          >
            {uploading ? '上传中…' : '插图'}
          </button>
        {/if}
        {#if onUploadFile}
          <button
            type="button"
            class="rte-btn"
            disabled={!ossEnabled || uploading}
            title={ossEnabled ? '上传文件到 OSS 并添加为限时附件' : '尚未配置阿里云 OSS，暂无法上传文件'}
            onmousedown={(e) => e.preventDefault()}
            onclick={() => { captureSelection(); fileInputEl?.click() }}
          >
            传文件
          </button>
        {/if}
        <button type="button" class="rte-btn" title="清除选中文字格式" onmousedown={(e) => e.preventDefault()} onclick={() => exec('removeFormat')}>清格式</button>
      </div>
    {:else}
      <span class="form-hint" style="padding:2px 4px">HTML 源码模式（服务端发送与预览时自动执行安全 XSS 过滤）</span>
    {/if}

    <div class="rte-mode-switch">
      <button type="button" class="rte-btn" class:active={mode === 'visual'} onclick={() => switchMode('visual')}>可视化</button>
      <button type="button" class="rte-btn" class:active={mode === 'source'} onclick={() => switchMode('source')}>HTML 源码</button>
    </div>
  </div>

  {#if showLinkBar && mode === 'visual'}
    <div class="rte-link-bar">
      <input type="text" placeholder="链接文字（选填）" bind:value={linkText} />
      <input type="url" placeholder="https://example.com" bind:value={linkUrl} onkeydown={(e) => { if (e.key === 'Enter') { e.preventDefault(); confirmInsertLink() } }} />
      <button type="button" class="button compact primary" onclick={confirmInsertLink}>插入链接</button>
      <button type="button" class="button compact" onclick={() => { showLinkBar = false; linkError = '' }}>取消</button>
      {#if linkError}<span class="form-hint" style="color:#9b2536;width:100%">{linkError}</span>{/if}
    </div>
  {/if}

  {#if mode === 'visual'}
    <div
      class="rte-editor"
      contenteditable="true"
      role="textbox"
      tabindex="0"
      aria-multiline="true"
      aria-label="富文本正文编辑器"
      data-placeholder={placeholder}
      bind:this={editorEl}
      oninput={syncFromDom}
      onkeyup={captureSelection}
      onmouseup={captureSelection}
      onblur={captureSelection}
      onpaste={handlePaste}
    ></div>
  {:else}
    <textarea
      class="rte-source"
      rows="11"
      bind:value
      placeholder="<p>支持 p、h2、h3、strong、em、ul、ol、blockquote、a、img、table 等安全 HTML 标签…</p>"
    ></textarea>
  {/if}

  <input
    type="file"
    accept="image/png,image/jpeg,image/gif,image/webp"
    style="display:none"
    bind:this={imageInputEl}
    onchange={handleImageSelected}
  />
  <input
    type="file"
    style="display:none"
    bind:this={fileInputEl}
    onchange={handleFileSelected}
  />
</div>
