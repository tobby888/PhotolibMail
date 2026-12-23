<script>
  import { onMount } from 'svelte'
  import { api } from './api.js'
  import Login from './Login.svelte'
  import ConsoleShell from './ConsoleShell.svelte'
  import ComposePanel from './ComposePanel.svelte'
  import TemplatesPanel from './TemplatesPanel.svelte'
  import ProvidersPanel from './ProvidersPanel.svelte'
  import ClientsPanel from './ClientsPanel.svelte'
  import MessagesPanel from './MessagesPanel.svelte'
  import AttachmentSettingsPanel from './AttachmentSettingsPanel.svelte'
  import ContactsPanel from './ContactsPanel.svelte'

  let session = $state(null)
  let loading = $state(true)
  let loginError = $state('')
  let composer = $state()

  async function loadSession() {
    try {
      session = await api('/api/v1/auth/session')
    } catch {
      session = null
    } finally {
      loading = false
    }
  }

  onMount(() => {
    const hash = window.location.hash
    if (hash.includes('error=forbidden')) {
      loginError = '你的账号暂无邮件服务访问权限，请联系管理员在 PhotolibIdp 中授权。'
    } else if (hash.includes('error=failed')) {
      loginError = '单点登录未完成或已过期，请重新登录。'
    }
    void loadSession()
  })

  function canLeave() {
    return !composer?.hasUnsavedChanges() || confirm('这封邮件尚未保存，离开后将丢失修改。确定离开吗？')
  }

  async function logout() {
    if (!canLeave()) return
    try {
      await api('/api/v1/auth/logout', { method: 'POST' })
    } finally {
      loginError = ''
      await loadSession()
    }
  }

  function handleExpired() {
    loginError = '登录会话已过期或权限已变更，请重新登录。'
    session = null
  }
</script>

{#if !session?.authenticated}
  <Login {loading} {loginError} />
{:else}
  <ConsoleShell {session} {canLeave} {logout}>
    {#snippet children(activeTab)}
      {#if activeTab === 'compose'}
        <ComposePanel bind:this={composer} {session} onExpired={handleExpired} />
      {:else if activeTab === 'contacts'}
        <ContactsPanel onExpired={handleExpired} />
      {:else if activeTab === 'messages'}
        <MessagesPanel {session} onExpired={handleExpired} />
      {:else if activeTab === 'templates'}
        <TemplatesPanel {session} onExpired={handleExpired} />
      {:else if activeTab === 'providers'}
        <ProvidersPanel {session} onChanged={loadSession} onExpired={handleExpired} />
      {:else if activeTab === 'attachments'}
        <AttachmentSettingsPanel onChanged={loadSession} onExpired={handleExpired} />
      {:else if activeTab === 'clients'}
        <ClientsPanel onExpired={handleExpired} />
      {/if}
    {/snippet}
  </ConsoleShell>
{/if}
