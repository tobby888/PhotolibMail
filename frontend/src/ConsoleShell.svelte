<script>
  import {
    ArrowUpRight, BookUser, Boxes, ChevronRight, History, KeyRound, LayoutTemplate,
    LogOut, MailOpen, Menu, PanelLeft, Paperclip, Server, SquarePen, X,
  } from '@lucide/svelte'
  import PageTransition from './PageTransition.svelte'

  let { session, children, canLeave, logout } = $props()
  let drawer
  let pageTransition
  let collapsed = $state(false)
  let selected = $state('compose')
  let caps = $derived(session.capabilities)
  let user = $derived(session.user)

  // Use one permission-filtered list for both menus and the rendered page.
  let sections = $derived([
    { title: '邮件', items: [
      { id: 'compose', label: '写邮件', icon: SquarePen, allowed: caps.compose },
      { id: 'messages', label: '发信记录', icon: History, allowed: caps.compose || caps.admin },
      { id: 'contacts', label: '通讯录', icon: BookUser, allowed: caps.compose },
      { id: 'templates', label: '模板中心', icon: LayoutTemplate, allowed: caps.templates },
    ] },
    { title: '管理', items: [
      { id: 'providers', label: '发信服务商', icon: Server, allowed: caps.admin },
      { id: 'attachments', label: '附件设置', icon: Paperclip, allowed: caps.admin },
      { id: 'clients', label: '接入应用', icon: Boxes, allowed: caps.admin },
    ] },
  ].map(section => ({ ...section, items: section.items.filter(item => item.allowed) })))
  let pages = $derived(sections.flatMap(section => section.items))
  let active = $derived(pages.find(page => page.id === selected) ?? pages[0])

  function navigate(id) {
    if (id !== active.id) {
      if (!canLeave()) return
      pageTransition.start()
      selected = id
    }
    drawer.close()
    window.scrollTo(0, 0)
  }

  function signOut() {
    if (!canLeave()) return
    drawer.close()
    void logout()
  }
</script>

<svelte:head><title>{active?.label || '控制台'} · PhotolibMail</title></svelte:head>

{#snippet navigation(mobile)}
  <div class="sidebar">
    <div class="brand">
      <MailOpen size={25} strokeWidth={1.8} />
      <span>PhotolibMail</span>
      {#if mobile}
        <button class="icon-button" aria-label="关闭导航" onclick={() => drawer.close()}><X size={20} /></button>
      {/if}
    </div>
    <nav aria-label="控制台导航">
      {#each sections as section}
        {#if section.items.length}
          <div class="group">
            <h2>{section.title}</h2>
            {#each section.items as item (item.id)}
              <button
                aria-current={active?.id === item.id ? 'page' : undefined}
                aria-label={item.label}
                title={collapsed && !mobile ? item.label : undefined}
                onclick={() => navigate(item.id)}
              >
                <item.icon size={18} /><span>{item.label}</span>
              </button>
            {/each}
          </div>
        {/if}
      {/each}
    </nav>
    <div class="links">
      {#if session.idpUrl}
        <a href={session.idpUrl} target="_blank" rel="noopener" title="前往 PhotolibIdp 管理权限" aria-label="权限管理">
          <KeyRound size={17} /><span>权限管理</span><ArrowUpRight size={15} />
        </a>
      {/if}
      {#if session.photoLibUrl}
        <a href={session.photoLibUrl} target="_blank" rel="noopener" title="前往 PhotoLib 主站" aria-label="前往 PhotoLib 主站">
          <img src="/api/v1/branding/icon" alt="" width="17" height="17" /><span>{session.brandTitle || 'PhotoLib'} 主站</span><ArrowUpRight size={15} />
        </a>
      {/if}
    </div>
    <div class="landscape" aria-hidden="true"></div>
    <div class="account">
      <span class="avatar" aria-hidden="true">{Array.from(user.displayName || user.username)[0]}</span>
      <div class="identity" title={'@' + user.username + ' · ' + (user.permissions || []).join(' / ')}>
        <strong>{user.displayName || user.username}</strong>
        <span>{user.admin ? '系统管理员' : caps.admin ? '邮件管理员' : '@' + user.username}</span>
      </div>
      <button class="icon-button" title="退出登录" aria-label="退出登录" onclick={signOut}><LogOut size={17} /></button>
    </div>
  </div>
{/snippet}

<div class="console">
  <aside class:collapsed>{@render navigation(false)}</aside>
  <dialog class="drawer" aria-label="控制台导航" bind:this={drawer} closedby="any">
    {@render navigation(true)}
  </dialog>
  <div class="workspace">
    <header class="topbar">
      <button class="icon-button desktop-toggle" aria-label={collapsed ? '展开侧栏' : '收起侧栏'} aria-expanded={!collapsed} onclick={() => collapsed = !collapsed}>
        <PanelLeft size={19} />
      </button>
      <button class="icon-button mobile-toggle" aria-label="打开导航" onclick={() => drawer.showModal()}><Menu size={21} /></button>
      <span class="breadcrumb">控制台 <ChevronRight size={14} /></span>
      <span class="mobile-brand">PhotolibMail</span>
      <span class="current">{active?.label}</span>
      <div class="services">
        <span class="channel" class:unconfigured={!session.configured} title={session.fromAddress}>
          {session.configured ? session.providerCount + ' 个发信通道' : '未配置发信通道'}
        </span>
        {#if session.ossEnabled}
          <span class="ttl"><Paperclip size={14} />附件有效期 {session.attachmentTtlLabel || '1 天'}</span>
        {/if}
      </div>
    </header>
    <PageTransition bind:this={pageTransition} label={`正在加载${active?.label || '控制台'}`}>
      <main>
        {#if active}
          {@render children(active.id)}
        {:else}
          <p class="notice warning">当前账号暂无可用权限，请联系管理员。</p>
        {/if}
      </main>
    </PageTransition>
  </div>
</div>

<style>
  .console { display: flex; min-height: 100dvh; }
  aside { position: sticky; top: 0; height: 100dvh; width: clamp(216px, 18vw, 248px); flex: none; }
  .sidebar {
    display: flex;
    flex-direction: column;
    height: 100%;
    overflow-y: auto;
    scrollbar-width: thin;
    padding: 0 14px;
    border-right: 1px solid var(--line);
    background: #f2f1eb;
  }
  .brand, .account, .topbar, .services, .services span, .breadcrumb { display: flex; align-items: center; }
  .brand, .mobile-brand { font: bold 1.52rem/1.25 Georgia, serif; letter-spacing: -.045em; white-space: nowrap; }
  .brand { gap: 9px; padding: 26px 10px 8px; }
  .brand :global(> svg) { color: var(--clay); }
  .brand button { margin-left: auto; }
  nav { padding: 32px 0; display: grid; gap: 30px; }
  .group, .links { display: grid; gap: 4px; }
  h2 { padding: 0 12px 5px; font-size: .8rem; font-weight: 500; color: var(--muted); }
  nav button, .links a {
    display: flex;
    align-items: center;
    gap: 12px;
    padding: 10px 12px;
    border: 0;
    border-radius: 9px;
    background: transparent;
    font-size: .96rem;
    text-align: left;
    text-decoration: none;
    color: #45453f;
  }
  nav button:hover, .links a:hover { background: #27231b0a; }
  nav button[aria-current] { color: var(--accent); background: #eeded3; font-weight: 600; }
  .links { margin-top: auto; padding-bottom: 10px; }
  .landscape { background: url('./assets/hills.svg') center bottom / 100% auto no-repeat; aspect-ratio: 260 / 148; flex: none; margin-inline: -14px; }
  .links a { color: var(--muted); padding-block: 8px; font-size: .88rem; }
  .links img { border-radius: 5px; }
  .links a :global(svg:last-child) { margin-left: auto; }
  .account { gap: 10px; padding: 18px 6px; border-top: 1px solid var(--line); }
  .avatar { flex: none; display: grid; place-items: center; width: 35px; height: 35px; border-radius: 50%; background: #e0dbcc; color: #544e3e; }
  .identity { flex: 1; min-width: 0; font-size: .92rem; }
  .identity > * { display: block; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
  .identity span { font-size: .8rem; color: var(--muted); }
  .collapsed { width: 70px; }
  .collapsed :is(.brand span, h2, nav span, .links span, .identity, .avatar, .landscape), .collapsed .links :global(svg:last-child) { display: none; }
  .collapsed :is(.brand, nav button, .links a, .account) { justify-content: center; padding-inline: 0; }
  .collapsed .group + .group { border-top: 1px solid var(--line); padding-top: 14px; margin-top: -15px; }
  .workspace { --topbar-height: 60px; flex: 1; min-width: 0; }
  .topbar { min-height: var(--topbar-height); padding: 0 clamp(18px, 2.7vw, 44px); gap: 12px; font-size: .88rem; border-bottom: 1px solid var(--line); }
  .breadcrumb { color: var(--muted); gap: 12px; padding-left: 18px; border-left: 1px solid var(--line); }
  .services { margin-left: auto; font-size: .83rem; color: var(--muted); gap: 18px; }
  .services span { gap: 7px; }
  .channel::before { content: ""; width: 7px; height: 7px; border-radius: 50%; background: #668458; }
  .channel.unconfigured::before { background: var(--clay); }
  .ttl { padding-left: 18px; border-left: 1px solid var(--line); }
  .mobile-toggle, .mobile-brand { display: none; }
  .drawer { width: min(284px, 88vw); height: 100dvh; max-height: none; border: none; margin: 0; padding: 0; border-radius: 0 14px 14px 0; }
  .drawer .brand { font-size: 1.35rem; padding-inline: 5px; gap: 6px; }
  main { max-width: 1240px; margin: 0 auto; padding: clamp(32px, 3.2vw, 52px) clamp(28px, 5vw, 82px) 64px; container-type: inline-size; }
  @media (max-height: 870px) {
    .brand { padding-top: 20px; }
    nav { padding-block: 22px; gap: 22px; }
    nav button { padding-block: 8px; }
    .account { padding-block: 13px; }
  }
  @media (max-height: 790px) {
    nav { padding-block: 16px; gap: 14px; }
    .group, .links { gap: 2px; }
    .links { padding-bottom: 0; }
    .links a { padding-block: 6px; }
    .landscape { aspect-ratio: 260 / 138; }
  }
  @media (max-height: 730px) and (max-width: 840px), (max-height: 705px) {
    .landscape { display: none; }
    .links { padding-bottom: 12px; }
  }
  @media (max-width: 1140px) {
    main { padding-inline: 28px; }
    .brand { font-size: 1.42rem; padding-inline: 7px; }
  }
  @media (max-width: 840px) {
    aside, .desktop-toggle, .breadcrumb, .current { display: none; }
    .mobile-toggle { display: inline-flex; }
    .mobile-brand { display: block; font-size: 1.32rem; }
    .workspace { --topbar-height: 54px; }
    .topbar { padding-inline: 12px 18px; gap: 8px; }
    main { padding: 24px clamp(14px, 4vw, 28px) 40px; }
  }
  @media (max-width: 580px) {
    .services .ttl { display: none; }
    .services { font-size: .78rem; }
  }
  @media (max-width: 355px) {
    .services { display: none; }
  }
</style>
