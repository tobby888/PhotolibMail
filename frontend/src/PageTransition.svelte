<script>
  import { onDestroy } from 'svelte'
  import QuantumLoader from './QuantumLoader.svelte'

  let { children, label, pending = false } = $props()
  const minimumMs = 640
  let phase = $state('idle')
  let busy = $derived(phase === 'loading' || pending)
  let timer

  // Keep the destination mounted so its requests run during the transition.
  export function start() {
    clearTimeout(timer)
    phase = 'loading'
    timer = setTimeout(() => phase = 'ready', minimumMs)
  }

  onDestroy(() => clearTimeout(timer))
</script>

{#if busy}
  <div class="loader">
    <QuantumLoader {label} size={45} />
  </div>
{/if}

<div class:reveal={phase === 'ready' && !busy} aria-busy={busy} hidden={busy}>
  {@render children()}
</div>

<style>
  .loader {
    height: calc(100dvh - var(--topbar-height, 0px));
    display: grid;
    place-items: center;
  }
  @media (prefers-reduced-motion: no-preference) {
    .loader { animation: fade-in 100ms ease-out; }
    .reveal { animation: fade-in 180ms ease-out; }
  }
  @keyframes fade-in {
    from { opacity: 0; }
  }
</style>
