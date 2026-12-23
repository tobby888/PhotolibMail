<script module>
  import { quantum } from 'ldrs'

  quantum.register()
</script>

<script>
  import { prefersReducedMotion } from 'svelte/motion'

  let { busy = true, label, size, children } = $props()
</script>

{#if busy}
  <span class="indicator" role="status" aria-label={label}>
    {#if children}
      <!-- Reserve the original button content's width while the particles move. -->
      <span class="placeholder" aria-hidden="true">{@render children()}</span>
    {/if}
    {#if prefersReducedMotion.current}
      <span>{children ? '…' : label + '…'}</span>
    {:else}
      <l-quantum
        size={size ?? (children ? 16 : 30)}
        color={children ? 'currentColor' : 'var(--clay)'}
        aria-hidden="true"
      ></l-quantum>
    {/if}
  </span>
{:else}
  {@render children?.()}
{/if}

<style>
  :global(button:disabled):has(> .indicator) { opacity: .88; }
  .indicator {
    display: inline-grid;
    place-items: center;
    gap: inherit;
  }
  .indicator > * { grid-area: 1 / 1; }
  .placeholder {
    display: inline-flex;
    align-items: center;
    gap: inherit;
    visibility: hidden;
  }
</style>
