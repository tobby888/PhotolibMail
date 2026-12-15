<script>
  import { onMount } from 'svelte'
  import { api } from './api.js'
  import ComposePanel from './ComposePanel.svelte'
  import TemplatesPanel from './TemplatesPanel.svelte'
  import ProvidersPanel from './ProvidersPanel.svelte'
  import ClientsPanel from './ClientsPanel.svelte'
  import MessagesPanel from './MessagesPanel.svelte'
  import AttachmentSettingsPanel from './AttachmentSettingsPanel.svelte'
  import ContactsPanel from './ContactsPanel.svelte'

  let session = $state(null)
  let loading = $state(true)
  let activeTab = $state('compose')
  let loginError = $state('')

  function defaultTabFor(caps) {
    if (caps?.compose) return 'compose'
    if (caps?.templates) return 'templates'
    if (caps?.admin) return 'providers'
    return 'compose'
  }

  async function loadSession() {
    loading = true
    try {
      const data = await api('/api/v1/auth/session')
      session = data
      if (data?.authenticated) {
        const caps = data.capabilities || {}
        const allowed = {
          compose: caps.compose,
          contacts: caps.compose,
          messages: caps.compose || caps.admin,
          templates: caps.templates,
          providers: caps.admin,
          attachments: caps.admin,
          clients: caps.admin,
        }
        if (!allowed[activeTab]) {
          activeTab = defaultTabFor(caps)
        }
      }
    } catch {
      session = { authenticated: false, brandTitle: 'PhotoLib' }
    } finally {
      loading = false
    }
  }

  onMount(() => {
    const hash = window.location.hash || ''
    if (hash.includes('error=forbidden')) {
      loginError = '你的账号在 PhotolibIdp 中尚未被授予 PhotolibMail 的应用访问或发信权限，请联系系统管理员配置。'
    } else if (hash.includes('error=failed')) {
      loginError = '单点登录未完成或已过期，请重新尝试登录。'
    }
    void loadSession()
  })

  async function logout() {
    try {
      await api('/api/v1/auth/logout', { method: 'POST' })
    } finally {
      await loadSession()
    }
  }

  function handleExpired() {
    loginError = '登录会话已过期或权限已变更，请重新通过 PhotolibIdp 登录。'
    session = { ...(session || {}), authenticated: false }
  }
</script>

{#if loading}
  <div class="login">
    <div class="login-card">
      <div class="brand-row">
        <img src="/api/v1/branding/icon" alt="品牌图标" />
        <div class="brand-title">PhotolibMail<small>统一邮件服务</small></div>
      </div>
      <p style="margin-top:16px">正在核验 PhotolibIdp 登录状态…</p>
    </div>
  </div>
{:else if !session?.authenticated}
  <div class="login">
    <div class="login-card">
      <div class="brand-row">
        <img src="/api/v1/branding/icon" alt="品牌图标" />
        <div class="brand-title">
          PhotolibMail
          <small>{session?.brandTitle || 'PhotoLib'} · 统一邮件服务与模板中心</small>
        </div>
      </div>
      <h1>统一邮件工作台</h1>
      <p>登录与权限完全由 PhotolibIdp 统一管理。管理员可维护多发信服务商与全生态邮件模板，获授权的部长与管理员可直接发送自定义消息邮件。</p>
      {#if loginError}
        <p class="notice danger" role="alert">{loginError}</p>
      {/if}
      <div class="actions">
        <a class="button primary" href="/auth/login">使用 PhotolibIdp 单点登录</a>
        {#if session?.photoLibUrl}
          <a class="button" href={session.photoLibUrl}>返回 PhotoLib</a>
        {/if}
      </div>
    </div>
  </div>
{:else}
  <div class="layout">
    <aside class="sidebar">
      <div class="brand-row">
        <img src="/api/v1/branding/icon" alt="品牌图标" />
        <div class="brand-title">
          PhotolibMail
          <small>{session.brandTitle || 'PhotoLib'} 邮件中心</small>
        </div>
      </div>
      <nav aria-label="主导航">
        {#if session.capabilities.compose}
          <button class:active={activeTab === 'compose'} onclick={() => activeTab = 'compose'}>自定义发信</button>
          <button class:active={activeTab === 'messages'} onclick={() => activeTab = 'messages'}>
            {session.capabilities.admin ? '全部发信流水' : '我的发信记录'}
          </button>
          <button class:active={activeTab === 'contacts'} onclick={() => activeTab = 'contacts'}>我的通讯录</button>
        {/if}
        {#if session.capabilities.templates}
          <button class:active={activeTab === 'templates'} onclick={() => activeTab = 'templates'}>模板中心</button>
        {/if}
        {#if session.capabilities.admin}
          <button class:active={activeTab === 'providers'} onclick={() => activeTab = 'providers'}>发信服务商</button>
          <button class:active={activeTab === 'attachments'} onclick={() => activeTab = 'attachments'}>附件与有效期</button>
          <button class:active={activeTab === 'clients'} onclick={() => activeTab = 'clients'}>接入应用</button>
        {/if}
      </nav>
      <div class="sidebar-footer">
        <div>权限托管：PhotolibIdp</div>
        {#if session.idpUrl}<a href={session.idpUrl} target="_blank" rel="noopener">前往 PhotolibIdp 管权限 ↗</a>{/if}
        {#if session.photoLibUrl}<a href={session.photoLibUrl} target="_blank" rel="noopener">前往 PhotoLib 主站 ↗</a>{/if}
      </div>
    </aside>

    <div class="workspace">
      <header class="topbar">
        <div class="toolbar">
          <span class={'status ' + (session.configured ? 'ok' : 'warn')}>
            {session.configured ? `已配置 ${session.providerCount} 个发信通道（首选 ${session.fromAddress}）` : '未配置发信服务商'}
          </span>
          {#if session.ossEnabled}
            <span class="status info">
              OSS 附件已启用 · 有效期 {session.attachmentTtlLabel || '1 天'}
            </span>
          {/if}
        </div>
        <div class="account">
          <span>
            <strong>{session.user.displayName}</strong>
            <span class="muted">(@{session.user.username})</span>
          </span>
          {#if session.user.admin}
            <span class="status info">系统管理员</span>
          {:else}
            {#each session.user.permissions || [] as code}
              <span class="status">{code}</span>
            {/each}
          {/if}
          <button class="button compact" onclick={logout}>退出登录</button>
        </div>
      </header>

      <main class="content">
        {#if activeTab === 'compose' && session.capabilities.compose}
          <ComposePanel {session} onExpired={handleExpired} />
        {:else if activeTab === 'contacts' && session.capabilities.compose}
          <ContactsPanel onExpired={handleExpired} />
        {:else if activeTab === 'messages' && (session.capabilities.compose || session.capabilities.admin)}
          <MessagesPanel {session} onExpired={handleExpired} />
        {:else if activeTab === 'templates' && session.capabilities.templates}
          <TemplatesPanel {session} onExpired={handleExpired} />
        {:else if activeTab === 'providers' && session.capabilities.admin}
          <ProvidersPanel {session} onChanged={loadSession} onExpired={handleExpired} />
        {:else if activeTab === 'attachments' && session.capabilities.admin}
          <AttachmentSettingsPanel onChanged={loadSession} onExpired={handleExpired} />
        {:else if activeTab === 'clients' && session.capabilities.admin}
          <ClientsPanel onExpired={handleExpired} />
        {/if}
      </main>
    </div>
  </div>
{/if}
