<script>
  import { onMount } from 'svelte'
  import wing from './assets/wing.txt?raw'

  // Split the monospaced artwork along a column so the tips can flex in flight.
  const rows = wing.trimEnd().split(/\r?\n/)
  const base = rows.map(row => row.slice(0, 30)).join('\n')
  const tip = rows.map(row => row.slice(30)).join('\n')
  const body = `°               °
   ·         ·
    ·       ·
     :     :
      :   :
       : :
       @@@
      8@@@8
       @@@
       @@@
       8@8
       x@x
       o8o
        8
        o
        :`

  let path

  // Each entry gives the duration of each wingbeat and the following rest in ms.
  const flights = [
    { beats: [900, 660, 510, 440, 520, 870, 1300], rest: 1500 },
    { beats: [750, 580, 470, 410, 440, 510, 840, 1300], rest: 1000 },
  ]

  function pose(t, stroke, glide) {
    // Fold a little faster than we open. The tips trail the wing on both strokes.
    const closing = stroke < .44
    const u = closing ? stroke / .44 : (1 - stroke) / .56
    const flex = u * u * (3 - 2 * u)
    const lift = 2 * flex * glide - 1
    const fold = 10 + 60 * flex
    const tipLag = (closing ? 56 : -56) * u * (1 - u)

    // The route is independent of how long the butterfly spends at each stop.
    const sweep = 2 * t + .3 * Math.sin(3 * t)
    const climb = 3 * t - .5
    const x = Math.sin(sweep)
    const y = -.8 * Math.sin(climb) + .2 * Math.cos(5 * t)
    const heading = (46 - 14 * Math.cos(climb)) * Math.cos(sweep + .22)
    const size = .74 - .27 * x * x + .04 * Math.cos(t)

    // Fly toward the viewer on the leftward passes. Keep the body closer
    // to the centre as it approaches so only the wingtips cross the frame.
    const approach = Math.max(0, -Math.cos(2 * t - .84)) ** 2
    const pitch = 26 - 13 * Math.cos(climb) + 5 * lift
    const bank = 26 * x + 6 * Math.sin(5 * t)
    return {
      path: `translate(${(22 - 3 * approach) * x}%, ${(21 - 7 * approach) * y + lift}%) scale(${size})`,
      filter: approach
        ? `brightness(${1 - .15 * approach}) drop-shadow(0 ${20 * approach}px 9px rgb(46 53 29 / ${.4 * approach}))`
        : 'none',
      flight: `perspective(180cqw) translateZ(${50 * approach}cqw) rotateZ(${heading}deg) rotateX(${pitch}deg) rotateY(${bank}deg)`,
      wing: `translateY(-50%) rotateY(${-fold}deg)`,
      tip: `rotateY(${tipLag}deg)`,
    }
  }

  function flightFrames() {
    let time = 0
    const frames = [{ time, ...pose(0, 0, 1) }]
    for (const [leg, { beats, rest }] of flights.entries()) {
      for (const [i, duration] of beats.entries()) {
        // Cubic interpolation matches the speed of adjacent beats, with
        // zero velocity on takeoff and landing. All six layers share it.
        const start = i === 0 ? 0 : 2 * duration / (beats[i - 1] + duration)
        const end = i === beats.length - 1 ? 0 : 2 * duration / (duration + beats[i + 1])
        const samples = Math.ceil(duration / 30)
        for (let j = 1; j <= samples; j++) {
          const u = j / samples
          const stroke = u * u * (3 - 2 * u) + u * (1 - u) * ((1 - u) * start - u * end)
          // Taper the remaining distance and bob together. Combined with the
          // final stroke's easing, both velocity and acceleration reach zero.
          const fraction = (i + stroke) / beats.length
          const glide = 1 - fraction ** 5
          const progress = (leg + 1 - (1 - fraction) * glide) / flights.length
          const angle = (progress % 1) * 2 * Math.PI
          frames.push({ time: time + duration * u, ...pose(angle, stroke, glide) })
        }
        time += duration
      }
      // Hold exactly the same position, rotation, scale, wings and tips.
      time += rest
      frames.push({ ...frames.at(-1), time })
    }
    return { frames, duration: time }
  }

  onMount(() => {
    if (!path.animate) return
    const reduced = matchMedia('(prefers-reduced-motion: reduce)')
    const animations = []
    function updateMotion() {
      // Preserve the three-play limit across changes to the motion preference.
      for (const animation of animations) {
        if (reduced.matches && animation.playState === 'running') animation.pause()
        if (!reduced.matches && animation.playState === 'paused') animation.play()
      }
      if (reduced.matches || animations.length) return

      const { frames, duration } = flightFrames()
      const offset = frames.map(frame => frame.time / duration)
      function animate(part, elements, effects = {}) {
        const transform = frames.map(frame => frame[part])
        for (const element of elements) {
          animations.push(element.animate({ offset, transform, ...effects }, { duration, iterations: 3, fill: 'forwards' }))
        }
      }
      animate('path', [path], { filter: frames.map(frame => frame.filter) })
      animate('flight', path.querySelectorAll('.flight'))
      animate('wing', path.querySelectorAll('.wing'))
      animate('tip', path.querySelectorAll('.tip'))
    }
    updateMotion()
    reduced.addEventListener('change', updateMotion)
    return () => {
      reduced.removeEventListener('change', updateMotion)
      for (const animation of animations) animation.cancel()
    }
  })
</script>

<div class="path" bind:this={path}>
  <div class="butterfly">
    <div class="flight">
      {#each ['left', 'right'] as side}
        <div class="wing" class:left={side === 'left'}>
          <span>{base}</span><span class="tip">{tip}</span>
        </div>
      {/each}
      <span class="body">{body}</span>
    </div>
  </div>
</div>

<style>
  .path {
    position: absolute;
    inset: 0;
    container-type: inline-size;
    pointer-events: none;
    user-select: none;
  }
  .butterfly {
    position: absolute;
    width: 94%;
    left: 50%;
    top: 50%;
    transform: translate(-50%, -50%);
    container-type: inline-size;
    color: #899c54;
  }
  .flight {
    position: relative;
    aspect-ratio: 5 / 3;
    transform: scale(.9) perspective(180cqw) rotateZ(-14deg) rotateX(16deg) rotateY(12deg);
    transform-style: preserve-3d;
  }
  .wing, .body {
    position: absolute;
    left: 50%;
    top: 50%;
    white-space: pre;
    font: 500 1.5cqw/.91 "Courier New", monospace;
    text-shadow: 0 0 .45em #98ae668c;
  }
  .wing {
    display: flex;
    transform-style: preserve-3d;
    transform-origin: left center;
    transform: translateY(-50%) rotateY(-14deg);
  }
  .wing span { opacity: .72; }
  .tip { transform-origin: left center; }
  .left { scale: -1 1; }
  .body {
    transform: translate(-50%, -50%);
    font-weight: bold;
    color: #77894d;
  }
  @media (max-width: 760px) {
    .path { inset: 32% -9%; }
    .butterfly { width: min(52%, clamp(108px, 19svh, 170px)); }
  }
</style>
