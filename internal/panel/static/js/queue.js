// The page's side of the action queue: every screen starts its actions with enqueue() and
// shows them with track(), so a job keeps its place and its result when the screen is left
// and opened again. The server owns the line; this only reads and draws it.
import { h, api, toast, follow, GENERIC } from './app.js'

const TAB = 'cs.tabOpened', SHOWN = 'cs.shown', START = 'cs.started'

// ordinal(2) is "2nd", ordinal(11) is "11th", ordinal(21) is "21st".
export function ordinal(n) {
  const t = n % 100, s = ['th', 'st', 'nd', 'rd'][t >= 11 && t <= 13 ? 0 : n % 10] || 'th'
  return n + s
}

// enqueue('push', {dryRun: true}) puts an action in line and gives its Summary
// ({id, state, position, ...}); behind another action it also says its place in a toast.
export async function enqueue(name, body) {
  const s = await api.run(name, body)
  if (s && s.position > 0) toast(`${s.label || name}: ${ordinal(s.position + 1)} in line.`)
  return s
}

// screenOf(summary) is the route hash of the screen an action belongs to, for Recent's links.
const SETTINGS_CONFIG = ['set-destination', 'set-machine', 'work-placement']
const DELETE_CONFIG = ['keep-days', 'unkeep', 'keep']
export function screenOf(s) {
  const b = s.body || {}
  switch (s.action) {
    case 'push': return b.scanHistory ? '#/settings' : '#/overview'
    case 'render': case 'backup': case 'open-log': case 'doctor': case 'install': case 'uninstall': case 'machines-forget': return '#/settings'
    case 'import': return b.profileOnly ? '#/settings' : '#/import'
    case 'pull': case 'restore': return '#/import'
    case 'clean': return '#/storage'
    case 'keep': return '#/conversations'
    case 'prune': return b.olderThanDays ? '#/delete' : '#/conversations'
    case 'prune-undo': return '#/delete'
    case 'config':
      if (SETTINGS_CONFIG.includes(b.action)) return '#/settings'
      if (b.action === 'map' || b.action === 'map-folder') return '#/import'
      if (b.action === 'zip-sessions') return '#/storage'
      if (DELETE_CONFIG.includes(b.action)) return '#/delete'
      return '#/settings'
    default: return '#/overview'
  }
}

function keep(key) {
  try { return JSON.parse(sessionStorage.getItem(key)) } catch { return null }
}
function save(key, v) {
  try { sessionStorage.setItem(key, JSON.stringify(v)) } catch { /* a result may then show twice: harmless */ }
}

// syncTab keeps this tab's opening time and the panel's start time (/api/state.started).
// A different start is a restarted panel, whose job ids begin again: what was shown is
// forgotten and the tab counts as opened now. app.js's poll calls it too.
export function syncTab(st) {
  if (!st || !st.now) return
  if (st.started && keep(START) !== st.started) {
    if (keep(START)) sessionStorage.removeItem(SHOWN), sessionStorage.removeItem(TAB)
    save(START, st.started)
  }
  if (!keep(TAB)) save(TAB, st.now)
}

const active = new Set() // ids some track() already follows

// track({owns, button, status, doing, onLine, onProgress, onState, onDone, onRemoved, signal}) draws the jobs
// owns(summary) accepts: it follows the one waiting or running (its place in line, or
// `doing`, in `status`; `button` is busy meanwhile), and the ones that ended since this tab
// opened and were not shown yet, calling onDone(state) once for each. A job taken out of line never reaches onDone; onRemoved(summary) is called for it instead.
export async function track({ owns, button, status, doing, onLine, onProgress, onState, onDone, onRemoved, signal }) {
  let st
  try { st = await api.get('/api/state') } catch { return }
  if (signal && signal.aborted) return
  try { syncTab(st) } catch { /* no storage: the first state's time below */ }
  const opened = keep(TAB) || st.now
  const shown = keep(SHOWN) || []
  const mine = [...(st.queue || []), ...(st.recent || []).filter((s) => Date.parse(s.endedAt) > Date.parse(opened) && !shown.includes(s.id))]
    .filter((s) => owns(s) && s.state !== 'removed' && !active.has(s.id))

  const say = (text, removeId) => {
    if (!status) return
    status.replaceChildren(...[text, removeId && h('button', { type: 'button', class: 'btn ghost sm', onclick: () => remove(removeId) }, 'Remove from line')].filter(Boolean))
    status.hidden = !text
  }
  const busy = (on) => { if (button) on ? button.setAttribute('aria-busy', 'true') : button.removeAttribute('aria-busy') }
  const gone = new Set()
  const remove = async (id) => {
    try { await api.post('/api/jobs/remove?id=' + encodeURIComponent(id)); gone.add(id); say('') } catch (e) { toast(e.plain ? e.message : GENERIC) }
  }
  const draw = (s) => {
    if (s.state === 'waiting') say(`Waiting — ${ordinal(s.position + 1)} in line`, s.id)
    else if (s.state === 'blocked') say(s.wait)
    else say(doing)
  }

  for (const s of mine) {
    active.add(s.id)
    const live = ['waiting', 'blocked', 'running'].includes(s.state)
    if (live) { draw(s); busy(true) }
    follow(s.id, { signal, onLine, onProgress, onState: (e) => { draw({ id: s.id, ...e }); if (onState) onState(e) } }).then((r) => {
      active.delete(s.id)
      if (!r) return // the screen went
      busy(false)
      say('')
      const seen = keep(SHOWN) || []
      if (gone.has(s.id) || r.state === 'removed') { if (onRemoved) onRemoved(s); return } // taken out of line here or in another tab
      if (seen.includes(s.id)) return
      save(SHOWN, [...seen, s.id].slice(-50))
      if (onDone) onDone(r)
    }, (e) => {
      active.delete(s.id)
      busy(false)
      say(e && (e.status === 404 || e.status === 0) ? 'This action was not finished: the panel restarted.' : (e && e.message) || GENERIC)
    })
  }
}
