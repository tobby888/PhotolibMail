<script>
  import { tick } from 'svelte'
  import {
    Baseline, Bold, ChevronDown, CodeXml, Image, Italic, Link, List, ListOrdered,
    Minus, Paperclip, PenLine, RemoveFormatting, Strikethrough, TextAlignCenter,
    TextAlignEnd, TextAlignStart, TextQuote, Underline,
  } from '@lucide/svelte'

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
  let paletteEl = $state(null)
  let showColors = $state(false)
  let block = $state('p')
  let active = $state({})

  let showLinkBar = $state(false)
  let linkInputEl = $state(null)
  let linkUrl = $state('')
  let linkText = $state('')
  let linkError = $state('')

  let lastSyncedHtml = ''
  let savedRange = null

  const styles = [
    { cmd: 'bold', label: '加粗', icon: Bold },
    { cmd: 'italic', label: '斜体', icon: Italic },
    { cmd: 'underline', label: '下划线', icon: Underline },
    { cmd: 'strikeThrough', label: '删除线', icon: Strikethrough },
  ]
  const lists = [
    { cmd: 'insertUnorderedList', label: '无序列表', icon: List },
    { cmd: 'insertOrderedList', label: '有序列表', icon: ListOrdered },
  ]
  const alignments = [
    { cmd: 'justifyLeft', label: '左对齐', icon: TextAlignStart },
    { cmd: 'justifyCenter', label: '居中对齐', icon: TextAlignCenter },
    { cmd: 'justifyRight', label: '右对齐', icon: TextAlignEnd },
  ]
  const toggles = [...styles, ...lists, ...alignments]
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
      savedRange = null
      active = {}
      block = 'p'
    }
  })

  function keepSelection(event) {
    event.preventDefault()
    captureSelection()
  }

  function dismissPalette(event) {
    if (showColors && !paletteEl?.contains(event.target)) showColors = false
  }

  function captureSelection() {
    if (!editorEl) return
    const sel = window.getSelection()
    if (!sel || sel.rangeCount === 0) return
    const range = sel.getRangeAt(0)
    if (editorEl.contains(range.commonAncestorContainer)) {
      savedRange = range.cloneRange()
      const format = (document.queryCommandValue('formatBlock') || '').toLowerCase()
      block = ['h2', 'h3', 'blockquote'].includes(format) ? format : 'p'
      active = Object.fromEntries(toggles.map(({ cmd }) => [cmd, document.queryCommandState(cmd)]))
    }
  }

  function restoreSelection() {
    if (!editorEl) return
    editorEl.focus()
    if (!savedRange || !editorEl.contains(savedRange.commonAncestorContainer)) return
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
    showColors = false
    mode = next
  }

  function closeLinkBar() {
    showLinkBar = false
    restoreSelection()
  }

  async function openLinkBar() {
    if (showLinkBar) return closeLinkBar()
    captureSelection()
    linkError = ''
    linkText = savedRange?.toString().trim() || ''
    linkUrl = 'https://'
    showLinkBar = true
    await tick()
    linkInputEl?.focus()
  }

  function linkKeydown(event) {
    if (event.isComposing) return
    if (event.key === 'Enter' || event.key === 'Escape') {
      event.preventDefault()
      if (event.key === 'Enter') confirmInsertLink()
      else closeLinkBar()
    }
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

<svelte:window
  onpointerdown={dismissPalette}
  onfocusin={dismissPalette}
  onkeydown={(e) => {
    if (showColors && e.key === 'Escape') {
      showColors = false
      restoreSelection()
    }
  }}
/>

{#snippet tool(Icon, label, action, pressed = undefined)}
  <button
    type="button" class="rte-btn" aria-label={label} title={label}
    aria-pressed={pressed} onmousedown={keepSelection} onclick={action}
  >
    <Icon size={16} />
  </button>
{/snippet}

{#snippet formatButtons(items)}
  {#each items as item (item.cmd)}
    {@render tool(item.icon, item.label, () => exec(item.cmd), !!active[item.cmd])}
  {/each}
{/snippet}

<div class="rte-box">
  <div class="rte-toolbar" role="toolbar" aria-label="富文本格式工具栏">
    {#if mode === 'visual'}
      <div class="rte-group">
        <div class="rte-block">
          <select
            title="段落样式" aria-label="段落样式" value={block}
            onchange={(e) => exec('formatBlock', `<${e.currentTarget.value}>`)}
          >
            <option value="p">正文</option>
            <option value="h2">标题 2</option>
            <option value="h3">标题 3</option>
            <option value="blockquote">引用</option>
          </select>
          <ChevronDown size={13} />
        </div>
      </div>
      <div class="rte-group">
        {@render formatButtons(styles)}
        <div class="rte-palette" bind:this={paletteEl}>
          <button
            type="button" class="rte-btn" title="文字颜色" aria-label="文字颜色"
            aria-expanded={showColors} onmousedown={keepSelection} onclick={() => showColors = !showColors}
          >
            <Baseline size={17} />
          </button>
          {#if showColors}
            <div class="rte-swatches" role="group" aria-label="选择文字颜色">
              {#each textColors as c (c.value)}
                <button
                  type="button" class="rte-color-dot" style:background={c.value}
                  title={c.label} aria-label={c.label} onmousedown={keepSelection}
                  onclick={() => { showColors = false; exec('foreColor', c.value) }}
                ></button>
              {/each}
            </div>
          {/if}
        </div>
      </div>
      <div class="rte-group">
        {@render formatButtons(lists)}
        {@render tool(TextQuote, '引用块', () => exec('formatBlock', '<blockquote>'), block === 'blockquote')}
        {@render tool(Minus, '分割线', () => exec('insertHorizontalRule'))}
      </div>
      <div class="rte-group">
        {@render formatButtons(alignments)}
      </div>
      <div class="rte-group">
        {@render tool(Link, '插入超链接', openLinkBar, showLinkBar)}
        {#if onUploadImage}
          <button
            type="button" class="rte-btn" disabled={!ossEnabled || uploading}
            aria-label={uploading ? '上传中' : '插入图片'}
            title={ossEnabled ? '上传并插入图片，也可以直接粘贴截图' : '尚未配置 OSS，暂无法上传图片'}
            onmousedown={keepSelection} onclick={() => { captureSelection(); imageInputEl?.click() }}
          >
            <Image size={16} />
          </button>
        {/if}
        {#if onUploadFile}
          <button
            type="button" class="rte-btn" disabled={!ossEnabled || uploading}
            aria-label={uploading ? '上传中' : '添加附件'}
            title={ossEnabled ? '上传文件并添加为限时附件' : '尚未配置 OSS，暂无法上传文件'}
            onmousedown={keepSelection} onclick={() => { captureSelection(); fileInputEl?.click() }}
          >
            <Paperclip size={16} />
          </button>
        {/if}
        {@render tool(RemoveFormatting, '清除选中文字格式', () => exec('removeFormat'))}
      </div>
      <button class="rte-btn rte-mode" type="button" title="切换到 HTML 源码" aria-label="切换到 HTML 源码" onclick={() => switchMode('source')}>
        <CodeXml size={16} /><span>HTML</span>
      </button>
    {:else}
      <span class="form-hint">发送和预览时会自动过滤不安全的 HTML。</span>
      <button class="rte-btn rte-mode" type="button" title="切换到可视化编辑" onclick={() => switchMode('visual')}>
        <PenLine size={15} />可视化
      </button>
    {/if}
  </div>

  {#if showLinkBar && mode === 'visual'}
    <div class="rte-link-bar">
      <input type="text" class="toolbar-input" aria-label="链接文字" placeholder="链接文字（选填）" bind:value={linkText} onkeydown={linkKeydown} />
      <input type="url" class="toolbar-input" aria-label="链接地址" placeholder="https://example.com" bind:this={linkInputEl} bind:value={linkUrl} onkeydown={linkKeydown} />
      <button type="button" class="button compact primary" onclick={confirmInsertLink}>插入链接</button>
      <button type="button" class="button compact" onclick={closeLinkBar}>取消</button>
      {#if linkError}<span class="form-hint" role="alert">{linkError}</span>{/if}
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
      aria-label="HTML 源码"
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

<style>
  .rte-box {
    container-type: inline-size;
    min-width: 0;
    background: var(--paper);
  }
  .rte-toolbar, .rte-group, .rte-link-bar {
    display: flex;
    align-items: center;
    flex-wrap: wrap;
  }
  .rte-toolbar, .rte-link-bar {
    gap: 5px 7px;
    padding: 8px 14px;
    border-bottom: 1px solid var(--line);
  }
  .rte-toolbar {
    color: var(--ink);
    --tool-size: 30px;
  }
  .rte-group + .rte-group {
    padding-left: 7px;
    position: relative;
  }
  .rte-group + .rte-group::before {
    content: '';
    position: absolute;
    left: 0;
    width: 1px;
    height: 17px;
    background: var(--line);
  }
  .rte-btn, .rte-block select {
    color: inherit;
    font: inherit;
    font-size: .87rem;
    border: 0;
    background: transparent;
    border-radius: 6px;
    padding: 0;
    height: var(--tool-size);
    cursor: pointer;
  }
  .rte-btn {
    display: flex;
    justify-content: center;
    align-items: center;
    gap: 5px;
    width: var(--tool-size);
  }
  .rte-btn:hover:not(:disabled), .rte-block select:hover {
    background: var(--subtle);
  }
  .rte-btn[aria-pressed="true"], .rte-btn[aria-expanded="true"] {
    color: var(--accent);
    background: color-mix(in srgb, var(--accent) 10%, var(--paper));
  }
  .rte-block {
    display: flex;
    position: relative;
    align-items: center;
  }
  .rte-block select {
    width: 76px;
    padding: 0 21px 0 7px;
    appearance: none;
  }
  .rte-block :global(svg) { position: absolute; right: 5px; pointer-events: none; }
  .rte-mode {
    margin-left: auto;
    width: auto;
    padding: 0 7px;
    color: var(--muted);
    font-size: .83rem;
    font-weight: 500;
  }
  .rte-palette { position: relative; }
  .rte-swatches {
    position: absolute;
    z-index: 2;
    right: 0;
    top: calc(100% + 5px);
    display: flex;
    gap: 4px;
    padding: 8px;
    background: var(--paper);
    border: 1px solid var(--line);
    border-radius: 10px;
    box-shadow: 0 4px 18px #35241314;
  }
  .rte-color-dot {
    width: 21px;
    height: 21px;
    border: 2px solid var(--paper);
    padding: 0;
    border-radius: 50%;
  }
  .rte-color-dot:hover { box-shadow: 0 0 0 1px var(--muted); }
  .rte-link-bar { background: var(--subtle); }
  .rte-link-bar input { flex: 1 1 160px; min-width: 0; }
  .rte-link-bar [role="alert"] { color: var(--danger); width: 100%; }
  .rte-editor, textarea.rte-source {
    min-height: 240px;
    max-height: 460px;
    overflow: auto;
    padding: 16px 20px;
    line-height: 1.8;
    overflow-wrap: anywhere;
    color: var(--ink);
    outline-offset: -2px;
  }
  .rte-editor:empty::before {
    content: attr(data-placeholder);
    color: var(--muted);
    pointer-events: none;
  }
  .rte-editor :global(h2) { font-size: 1.18rem; margin: 12px 0 6px; }
  .rte-editor :global(h3) { font-size: 1.02rem; margin: 10px 0 4px; }
  .rte-editor :global(p) { margin: 0 0 8px; }
  .rte-editor :global(blockquote) {
    margin: 10px 0;
    padding: 8px 12px;
    border-left: 3px solid var(--accent);
    background: var(--subtle);
    color: var(--muted);
  }
  .rte-editor :global(ul), .rte-editor :global(ol) { margin: 6px 0 10px; padding-left: 22px; }
  .rte-editor :global(hr) { margin: 14px 0; border: 0; border-top: 1px solid var(--line); }
  .rte-editor :global(img) { max-width: 100%; height: auto; border-radius: 8px; }
  textarea.rte-source {
    display: block;
    width: 100%;
    border: 0;
    border-radius: 0;
    font: .88rem/1.6 ui-monospace, "SFMono-Regular", Consolas, monospace;
    resize: vertical;
  }
  @container (max-width: 735px) {
    .rte-toolbar { padding-inline: 8px; column-gap: 4px; --tool-size: 28px; }
    .rte-group + .rte-group { padding-left: 4px; }
    .rte-mode span { display: none; }
  }
  @container (max-width: 640px) {
    .rte-toolbar { --tool-size: 34px; }
    .rte-mode span { display: inline; }
    .rte-editor, textarea.rte-source { padding: 13px 14px; }
  }
</style>
