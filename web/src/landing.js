// The night plays once, then the visitor can move through it.
const night = document.getElementById('night'), scrub = document.getElementById('scrub')
const clock = document.getElementById('clock'), again = document.getElementById('again')
const entries = [...night.querySelectorAll('.log li')]
// The axis is not even: a night is long and the two minutes that matter are
// short, so each entry gets the same room.
const minutes = entries.map((li) => { const [h, m] = li.querySelector('time').textContent.split(':'); return ((+h + 2) % 24) * 60 + +m })
const still = matchMedia('(prefers-reduced-motion: reduce)')
let playing = 0

function show(at) {
  const x = Math.min(at / 200, 4.999), i = Math.floor(x)
  const next = minutes[i + 1] ?? minutes[i] + 30
  const t = Math.floor(minutes[i] + (next - minutes[i]) * (x - i)) - 120 + 1440
  clock.value = `${String(Math.floor(t / 60) % 24).padStart(2, '0')}:${String(t % 60).padStart(2, '0')}`
  night.style.setProperty('--at', at / 1000)
  scrub.setAttribute('aria-valuetext', `${clock.value}, ${entries[i].querySelector('h3').textContent}`)
  entries.forEach((li, n) => { li.dataset.when = n < i ? 'past' : n === i ? 'now' : 'later' })
}
function play() {
  cancelAnimationFrame(playing)
  const from = performance.now()
  const step = (now) => {
    const at = Math.min(1000, Math.max(0, now - from) / 13)
    scrub.value = at
    show(at)
    if (at < 1000) playing = requestAnimationFrame(step)
  }
  playing = requestAnimationFrame(step)
}
scrub.hidden = again.hidden = false
night.dataset.live = ''
scrub.addEventListener('input', () => { cancelAnimationFrame(playing); show(+scrub.value) })
scrub.addEventListener('pointerdown', () => cancelAnimationFrame(playing))
again.addEventListener('click', play)
if (still.matches) show(1000)
else {
  show(0)
  const seen = new IntersectionObserver(([e]) => { if (e.isIntersecting) { seen.disconnect(); play() } }, { threshold: 0.2 })
  seen.observe(night.querySelector('.ribbon'))
}
