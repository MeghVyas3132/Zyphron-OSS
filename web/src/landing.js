// The hero's signalling panel: a release judged the way the agent does it
// (internal/release/analysis.go), with its default policy, sped up.
const policy = { steps: [5, 25, 50, 100], minRequests: 100, minSamples: 50, maxErrorRate: 0.01, errorFactor: 2 }
const RATE = 420 // simulated requests a second
const HOLD = 2.4 // seconds a step lasts at least
const still = matchMedia('(prefers-reduced-motion: reduce)')

const $ = (id) => document.getElementById(id)
const svg = $('sim-track')
const NS = 'http://www.w3.org/2000/svg'
const TOP = 60, LOW = 180

const s = {
  live: 41, last: 41, release: null, // { id, bad, step, since, requests, errors }
  weight: 0, stable: { requests: 0, errors: 0 }, cars: [], paused: false, visible: true, debt: 0, retiring: 0,
}
let g = {}

function el(name, attrs, parent = svg) {
  const n = document.createElementNS(NS, name)
  for (const [k, v] of Object.entries(attrs)) n.setAttribute(k, v)
  parent.append(n)
  return n
}

// Everything sits on the 40px tiles, so the track lines up with the panel.
function draw() {
  const w = svg.clientWidth
  const plate = $('plate-live').getBoundingClientRect().left - svg.getBoundingClientRect().left
  const fork = Math.round(Math.max(plate * 0.22, 40) / 40) * 40
  const low = fork + Math.min(120, Math.round((plate - fork) / 80) * 40)
  svg.replaceChildren()
  svg.setAttribute('viewBox', `0 0 ${w} 240`)
  el('path', { class: 'bed', d: `M${fork} ${TOP}L${low} ${LOW}H${plate}` })
  el('path', { class: 'bed', d: `M0 ${TOP}H${plate}` })
  g = {
    w, plate, fork, low, run: Math.hypot(low - fork, LOW - TOP),
    main: el('path', { class: 'lamps', d: `M6 ${TOP}H${fork}` }),
    ahead: el('path', { class: 'lamps', d: `M${fork + 14} ${TOP}H${plate}` }),
    branch: el('path', { class: 'lamps', d: `M${fork + 8} ${TOP + 8 * (LOW - TOP) / (low - fork)}L${low} ${LOW}H${plate}` }),
    cars: el('g', {}),
  }
  const room = plate - low
  svg.toggleAttribute('data-tight', room < 260)
  g.marks = policy.steps.map((p, i) => {
    const t = el('text', { class: 'mark-step', x: room < 260 ? low + room / 2 : low + room * (i + 0.5) / policy.steps.length, y: LOW + 34, 'text-anchor': 'middle' })
    t.textContent = p + '%'
    return t
  })
  const from = el('text', { x: Math.max(20, parseFloat(getComputedStyle(document.querySelector('.hero-text')).paddingLeft)), y: TOP - 18 })
  from.textContent = 'Your visitors'
  light()
}

function light() {
  g.main.dataset.mode = 'lit'
  g.ahead.dataset.mode = s.weight >= 100 ? 'off' : 'lit'
  g.branch.dataset.mode = s.weight > 0 ? 'lit' : s.release ? 'wait' : 'off'
  g.marks.forEach((m, i) => m.toggleAttribute('data-on', !!s.release && i === s.release.step))
  $('live-share').textContent = `${100 - s.weight}% of visitors`
}

const lines = []
function write(id, text, mode = '') {
  lines.unshift([id, text, mode])
  lines.length = Math.min(lines.length, 4)
  $('register').replaceChildren(...lines.map(([a, b, m]) => {
    const tr = document.createElement('tr')
    tr.dataset.mode = m
    for (const t of [a, b]) tr.insertCell().textContent = t
    return tr
  }))
}

const pct = (f) => (f * 100).toFixed(1) + '%'

function plate(mode, name, text) {
  $('plate-new').dataset.mode = mode
  $('new-name').textContent = name
  $('new-share').textContent = text
}

function busy(on) {
  $('send-bad').disabled = $('send-good').disabled = on
}

function send(bad) {
  if (s.release) return
  clearTimeout(s.retiring)
  const n = ++s.last
  const id = `v${n}`
  s.release = { id, n, bad, step: -1, since: 0, requests: 0, errors: 0 }
  busy(true)
  plate('', id, 'Checking its health')
  write(id, `Release started over v${s.live}`)
  light()
  if (s.paused) pause(false)
}

function advance() {
  const r = s.release
  r.step++
  r.since = r.requests = r.errors = 0
  s.stable = { requests: 0, errors: 0 }
  s.weight = policy.steps[r.step]
  plate('', r.id, `${s.weight}% of visitors`)
  light()
}

function judge(dt) {
  const r = s.release
  if (!r) return
  r.since += dt
  if (r.step < 0) {
    if (r.since > 1) { advance(); write(r.id, `Answers its health check. ${s.weight}% of visitors to ${r.id}`) }
    return
  }
  const stableRate = s.stable.requests ? s.stable.errors / s.stable.requests : 0
  const limit = Math.max(policy.maxErrorRate, policy.errorFactor * stableRate)
  const rate = r.requests ? r.errors / r.requests : 0
  if (r.since > 0.9 && r.requests >= policy.minSamples && rate > limit) {
    write(r.id, `Rolled back: server errors ${pct(rate)}, limit ${pct(limit)}, over ${Math.round(r.requests)} requests`, 'stop')
    plate('stop', r.id, 'Rolled back')
    end()
    return
  }
  if (r.since < HOLD || r.requests < policy.minRequests) return
  if (r.step === policy.steps.length - 1) {
    write(r.id, `Promoted: server errors ${pct(rate)} over ${Math.round(r.requests)} requests`, 'go')
    plate('go', r.id, 'Promoted')
    s.live = r.n
    end(true)
    return
  }
  advance()
  write(r.id, `${s.weight}% of visitors to ${r.id}: server errors ${pct(rate)}, limit ${pct(limit)}`)
}

function end(promoted) {
  s.release = null
  busy(false)
  const settle = () => {
    s.weight = 0
    $('live-name').textContent = `v${s.live}`
    if (promoted) for (const c of s.cars) c.low && (c.node.remove(), c.gone = true)
    light()
  }
  if (!promoted) settle()
  s.retiring = setTimeout(() => {
    if (promoted) settle()
    plate('empty', 'Next release', 'Nothing here yet')
  }, promoted ? 1800 : 4000)
}

// Counted requests are many; the ones drawn are a few of them.
function traffic(dt) {
  const n = RATE * dt
  const low = n * s.weight / 100
  s.stable.requests += n - low
  s.stable.errors += (n - low) * 0.002
  if (s.release && s.release.step >= 0) {
    s.release.requests += low
    s.release.errors += low * (s.release.bad ? 0.12 : 0.001) * (0.85 + Math.random() * 0.3)
  }
  if (still.matches) return
  s.debt += dt * 7
  while (s.debt > 1) {
    s.debt--
    const goesLow = Math.random() * 100 < s.weight
    const bad = goesLow && s.release?.bad && Math.random() < 0.45
    s.cars.push({ x: -20, low: goesLow, bad, node: el('rect', { class: 'car', width: 22, height: 9, x: -11, y: -4.5, rx: 2 }, g.cars) })
  }
  const speed = Math.max(190, g.w / 5.5)
  for (const c of s.cars) {
    if (c.gone) continue
    c.x += speed * dt
    let x = c.x, y = TOP, turn = 0
    if (c.low && c.x > g.fork) {
      const d = c.x - g.fork
      if (d < g.run) {
        x = g.fork + (g.low - g.fork) * d / g.run
        y = TOP + (LOW - TOP) * d / g.run
        turn = Math.atan2(LOW - TOP, g.low - g.fork) * 180 / Math.PI
      } else {
        x = g.low + d - g.run
        y = LOW
        if (c.bad) c.node.dataset.bad = ''
      }
    }
    if (x > g.plate - 12) {
      c.node.remove()
      c.gone = true
    } else c.node.setAttribute('transform', `translate(${x} ${y}) rotate(${turn})`)
  }
  s.cars = s.cars.filter((c) => !c.gone)
}

let last = 0
function frame(now) {
  const dt = Math.min((now - last) / 1000, 0.05)
  last = now
  if (!s.paused && s.visible) {
    traffic(dt)
    judge(dt)
  }
  requestAnimationFrame(frame)
}

function pause(on) {
  s.paused = on
  $('sim-pause').textContent = on ? 'Resume' : 'Pause'
  $('sim-pause').setAttribute('aria-pressed', on)
}

$('send-bad').addEventListener('click', () => send(true))
$('send-good').addEventListener('click', () => send(false))
$('sim-pause').addEventListener('click', () => pause(!s.paused))
new IntersectionObserver(([e]) => { s.visible = e.isIntersecting }).observe($('sim'))
let drawn = 0
new ResizeObserver(() => {
  if (svg.clientWidth === drawn) return
  drawn = svg.clientWidth
  s.cars = []
  draw()
}).observe(svg)

draw()
write('v41', 'Live. Send a release to see it judged.')
requestAnimationFrame((t) => { last = t; frame(t) })
