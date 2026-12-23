<script>
  import { ArrowRight } from '@lucide/svelte'
  import Butterfly from './Butterfly.svelte'

  let { loading, loginError } = $props()
</script>

<svelte:head><title>登录 · PhotolibMail</title></svelte:head>

<main>
  <div class="sheet">
    <div class="illustration" aria-hidden="true"><Butterfly /></div>
    <section>
      <h1>登录 PhotolibMail</h1>
      {#if loading}
        <p role="status" class="muted">正在检查登录状态…</p>
      {:else}
        {#if loginError}
          <p class="notice danger" role="alert">{loginError}</p>
        {/if}
        <a class="button" href="/auth/login">前往单点登录 <ArrowRight size={17} /></a>
      {/if}
    </section>
  </div>
</main>

<style>
  main {
    --ink: #22221f;
    --muted: #686963;
    --line: #e8e6df;
    --accent: #53663a;
    position: relative;
    isolation: isolate;
    display: grid;
    grid-template-columns: minmax(0, 1fr);
    place-items: center;
    padding: clamp(16px, 4vh, 56px) 4vw;
    min-height: 100dvh;
    background: #faf9f5;
    color: var(--ink);
    font-family: "PingFang SC", "Microsoft YaHei", system-ui, sans-serif;
  }
  main::before {
    content: "";
    position: absolute;
    z-index: -1;
    inset: 0;
    background: url('./assets/autumn.webp') center / cover;
  }
  .sheet {
    display: grid;
    grid-template-columns: 48% minmax(0, 1fr);
    width: min(100%, 1080px);
    min-height: clamp(596px, min(61vw, 91dvh), 676px);
    padding: 18px;
    background: #fffefc;
    border-radius: 28px;
    box-shadow: 0 18px 56px #34271826, 0 2px 6px #3427180d;
    overflow-wrap: anywhere;
  }
  .illustration {
    position: relative;
    isolation: isolate;
    overflow: hidden;
    border-radius: 16px;
    background: #f4f5e9;
  }
  .illustration::before {
    content: "";
    position: absolute;
    inset: 0;
    z-index: -1;
    background: url('./assets/autumn.webp') center / cover;
    filter: grayscale(1);
    mix-blend-mode: multiply;
    opacity: .13;
  }
  section {
    width: min(342px, 84%);
    min-width: 0;
    margin: auto;
    padding: 36px 0;
  }
  h1 {
    font-family: Georgia, "Songti SC", "Noto Serif SC", SimSun, serif;
    font-size: clamp(1.8rem, 2.5vw, 2.2rem);
    font-weight: 650;
    letter-spacing: -.025em;
    line-height: 1.35;
    margin-bottom: 26px;
  }
  section .button {
    width: 100%;
    min-height: 44px;
    border-color: var(--ink);
    background: linear-gradient(#373832, #22231f);
    color: white;
    font-size: 1rem;
    font-weight: 600;
    box-shadow: 0 2px 4px #1818111a;
  }
  section .button:hover { background: #141413; border-color: #141413; }
  @media (max-width: 760px) {
    main { padding: 14px; }
    .sheet { grid-template-columns: minmax(0, 1fr); width: min(100%, 460px); min-height: 0; padding: 10px; border-radius: 22px; }
    .illustration { height: clamp(100px, 18svh, 160px); border-radius: 14px; }
    section { width: min(100% - 28px, 356px); padding: 26px 0 16px; }
    h1 { margin-bottom: 18px; }
  }
</style>
