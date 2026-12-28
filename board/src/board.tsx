// The ztask board: SVAR's open-source Kanban (columns, cards, drag, editor) over labctl's
// /api/tasks. Only the translation between the two lives here; the board itself is theirs.
import { useEffect, useMemo, useRef, useState, type FC } from 'react'
import { createRoot } from 'react-dom/client'
import { Kanban, Editor, WillowDark, type KanbanCard, type KanbanInstanceApi } from '@svar-ui/react-kanban'
import { Locale } from '@svar-ui/react-core'
import { pt } from '@svar-ui/kanban-locales'
import { pt as corePt } from '@svar-ui/core-locales'
import '@svar-ui/react-kanban/all.css'
import { holdToDrag } from './touch.ts'
import './board.css'

type Column = 'next' | 'now' | 'blocked' | 'done'
type Task = {
  id: string; store: string; project: string; title: string; description: string; priority: string; status: string
  group: Column; plan: string; lastNote: string; decisions: string[]; tags: string[] | null
  updated: string; active: string; auto: boolean; old: boolean; waiting: boolean; rank: number; pos: number
}
type Call = [string, Record<string, unknown>]
type Data = { tasks: Task[]; stores: string[] }

const STATUS: Record<Column, string> = { next: 'planned', now: 'in_progress', blocked: 'blocked', done: 'done' }
const COLUMNS: { id: Column; label: string }[] = [{ id: 'next', label: 'Fila' }, { id: 'now', label: 'Fazendo' }, { id: 'blocked', label: 'Bloqueado' }, { id: 'done', label: 'Feito' }]
const PRIORITIES = [
  { id: 'critical', label: 'crítica', css: 'wx-priority-high' }, { id: 'high', label: 'alta', css: 'wx-priority-high' },
  { id: 'medium', label: 'média', css: 'wx-priority-medium' }, { id: 'low', label: 'baixa', css: 'wx-priority-low' },
]
// what each computer's store is called on the page; others keep their own name
const STORES: Record<string, string> = { work: 'trabalho' }
const storeName = (id: string) => STORES[id] || id
const STORE_KEY = 'ztask-board.store'
const words = { ...corePt, ...pt }
const keyOf = (t: Task) => `${t.store}/${t.id}`
const created = (t: Task) => t.id.startsWith('nova') // made here, its computer has not given it a number yet

// Yours first (`pos`), what never was placed on top of it; done: the latest first.
const order = (a: Task, b: Task) => a.group === 'done' ? b.updated.localeCompare(a.updated)
  : a.pos - b.pos || a.rank - b.rank || b.active.localeCompare(a.active)

const toCard = (t: Task, where: boolean): KanbanCard => ({
  id: keyOf(t), column: t.group, label: t.title, priority: t.priority || null, brief: t.group === 'done' ? '' : t.plan,
  tags: [t.project, ...(where ? [storeName(t.store)] : []), ...(t.waiting ? ['⏳ enviando'] : [])], number: created(t) ? '' : t.id, store: t.store,
  description: t.description, plan: t.plan, lastNote: t.lastNote, decisions: t.decisions.join('\n'), note: '', decision: '',
})

// texts go as lists of lines: a control-pane parameter has no line breaks
const TEXTS = ['title', 'description', 'plan', 'note', 'decision']
const post = (action: string, body: Record<string, unknown>) =>
  panel.api(`action/${action}?tab=tasks`, Object.fromEntries(Object.entries(body).map(([k, v]) => [k, TEXTS.includes(k) ? String(v).split(/\r?\n/) : v])))

const CardFace: FC<{ card: KanbanCard }> = ({ card }) => {
  const priority = PRIORITIES.find(p => p.id === card.priority)
  return <div className="zb-card">
    <div className="zb-title">{card.label || 'nova task'}</div>
    {card.brief && <p>{card.brief}</p>}
    <div className="zb-meta">
      {priority && <span className={`zb-pri zb-${priority.id}`}>{priority.label}</span>}
      {(card.tags || []).map((t: string) => <span key={t}>{t}</span>)}
      <span className="zb-id">{card.number}</span>
    </div>
  </div>
}
const Text: FC<{ value?: string }> = ({ value }) => <div className="zb-text">{value || '—'}</div>

function Board({ data, ctx }: { data: Data; ctx: PanelCtx }) {
  const [api, setApi] = useState<KanbanInstanceApi | null>(null)
  const [open, setOpen] = useState<KanbanCard | null>(null)
  const [search, setSearch] = useState('')
  const [project, setProject] = useState('')
  const [auto, setAuto] = useState(false)
  const [picked, setPicked] = useState(() => localStorage.getItem(STORE_KEY) || '')
  const [round, setRound] = useState(0) // +1 puts the server's cards back, undoing what the board shows
  const [held, setHeld] = useState(data) // the data on screen: it stays still while a card is open or dragged
  const board = useRef<HTMLDivElement>(null)
  useEffect(() => holdToDrag(board.current!), [])
  const dragging = useRef(false), latest = useRef(data)
  latest.current = data

  const narrow = useMedia('(max-width: 700px)')
  useEffect(() => { if (!open && !dragging.current) setHeld(old => JSON.stringify(old) === JSON.stringify(data) ? old : data) }, [data, open, round])
  useEffect(() => {
    const down = () => { dragging.current = true }, up = () => { dragging.current = false }
    addEventListener('pointerdown', down, true); addEventListener('pointerup', up, true); addEventListener('pointercancel', up, true)
    return () => { removeEventListener('pointerdown', down, true); removeEventListener('pointerup', up, true); removeEventListener('pointercancel', up, true) }
  }, [])

  const store = held.stores.includes(picked) ? picked : '' // '': every computer
  const pickStore = (id: string) => { localStorage.setItem(STORE_KEY, id); setPicked(id); setProject('') }
  const all = useMemo(() => held.tasks.filter(t => !(t.group === 'done' && t.old)).sort(order), [held])
  const shown = useMemo(() => {
    const q = search.trim().toLowerCase()
    return all.filter(t => (auto || !t.auto) && (!store || t.store === store) && (!project || t.project === project) && (!q || `${t.id} ${t.title} ${t.project} ${storeName(t.store)}`.toLowerCase().includes(q)))
  }, [all, auto, store, project, search])
  const cards = useMemo(() => shown.map(t => toCard(t, !store && held.stores.length > 1)), [shown, round])
  const columns = useMemo(() => COLUMNS.map(c => ({ ...c, label: `${c.label} · ${shown.filter(t => t.group === c.id).length}`, addCard: c.id !== 'done', ...(narrow ? { width: Math.min(300, innerWidth - 70) } : {}) })), [shown, narrow])
  const projects = useMemo(() => [...new Set(held.tasks.filter(t => !store || t.store === store).map(t => t.project))].sort(), [held, store])
  const taskOf = (id: unknown) => all.find(t => keyOf(t) === id)

  // what the board's callbacks, registered once, need to see fresh
  const now = useRef({ all, taskOf }); now.current = { all, taskOf }

  const send = async (calls: Call[]) => {
    try { for (const [action, body] of calls) await post(action, body) } catch (e) { ctx.toast(e instanceof Error ? e.message : String(e), true); setRound(n => n + 1) }
    ctx.refresh(['tasks'])
  }

  const init = (a: KanbanInstanceApi) => {
    setApi(a)
    let had = false
    a.getReactiveState().editorData.subscribe((card: KanbanCard | null) => {
      setOpen(card || null)
      if (!card && had) setRound(n => n + 1) // a new card closed without saving goes away
      had = !!card
    })
    // a card its computer does not know yet cannot take orders
    a.intercept('move-card', ({ id }) => { const t = now.current.taskOf(id); return !!t && !created(t) })
    a.on('move-card', ({ id, column }) => {
      const t = now.current.taskOf(id)
      if (!t) return
      const to = (column ?? t.group) as Column
      setTimeout(() => {
        const calls: Call[] = []
        if (to !== t.group) calls.push(['task-save', { store: t.store, id: t.id, status: STATUS[to] }])
        if (to !== 'done') {
          // the whole column, with what the filters hide: the card goes right before its next visible one
          const visible = (a.getState().viewData.columns as { id: string; cards: KanbanCard[] }[]).find(c => c.id === to)?.cards.map(c => String(c.id)) || []
          const keys = now.current.all.filter(x => x.group === to && keyOf(x) !== id && !created(x)).map(keyOf)
          const at = visible.indexOf(String(id)), next = keys.indexOf(visible[at + 1]), previous = keys.indexOf(visible[at - 1])
          keys.splice(next >= 0 ? next : previous >= 0 ? previous + 1 : keys.length, 0, String(id))
          calls.push(['task-order', { column: to, keys }])
        }
        void send(calls)
      })
    })
  }

  const save = ({ changes, values }: any) => {
    const t = taskOf(open?.id), f: Record<string, unknown> = {}
    for (const k of ['priority', 'plan', 'description', 'note', 'decision']) if (changes.includes(k) && values[k]) f[k] = values[k]
    const title = String(values.label || '').trim()
    if (t) {
      if (changes.includes('label') && title) f.title = title
      if (changes.includes('column')) f.status = STATUS[values.column as Column]
      if (Object.keys(f).length) void send([['task-save', { store: t.store, id: t.id, ...f }]])
    } else {
      if (!title || !values.project) { ctx.toast('uma task nova precisa de título e projeto', true); return }
      void send([['task-save', { store: values.store || store || held.stores[0], project: values.project, title, status: STATUS[values.column as Column] || 'planned', priority: values.priority || '', description: values.description || '' }]])
    }
  }
  const close = () => void api?.exec('select-card', { id: null })
  const cancel = async () => {
    const t = taskOf(open?.id)
    close()
    if (t && await ctx.confirm(`Cancelar ${t.id}?`, 'Ela sai do quadro; o histórico fica no ztask.', 'cancelar a task', undefined, true)) void send([['task-save', { store: t.store, id: t.id, status: 'cancelled' }]])
  }

  const task = open && taskOf(open.id), fresh = !!open && !task
  const items = useMemo(() => [
    { key: 'label', comp: 'text', label: 'Título' },
    ...(fresh ? [
      { key: 'project', comp: 'richselect', label: 'Projeto', options: projects.map(id => ({ id, label: id })) },
      ...(!store && held.stores.length > 1 ? [{ key: 'store', comp: 'richselect', label: 'Computador', options: held.stores.map(id => ({ id, label: storeName(id) })) }] : []),
    ] : []),
    { key: 'column', comp: 'richselect', label: 'Coluna', options: COLUMNS },
    { key: 'priority', comp: 'richselect', label: 'Prioridade', options: PRIORITIES },
    ...(fresh ? [] : [
      { key: 'plan', comp: 'textarea', label: 'Próximo passo' },
      { key: 'decision', comp: 'textarea', label: 'Nova decisão (os agentes passam a seguir)' },
      { key: 'note', comp: 'textarea', label: 'Nova nota' },
      { key: 'decisions', comp: Text, label: 'Decisões' },
      { key: 'lastNote', comp: Text, label: 'Última nota' },
    ]),
    { key: 'description', comp: 'textarea', label: 'Descrição' },
  ], [fresh, projects, store, held.stores])
  const bar = useMemo(() => ({ items: [
    { comp: 'button', id: 'close', text: 'Fechar' }, { comp: 'spacer' },
    ...(task && created(task) ? [] : [{ comp: 'button', id: 'save', text: 'Salvar', type: 'primary' }]),
    ...(task && !created(task) && task.group !== 'done' ? [{ comp: 'button', id: 'cancel-task', text: 'Cancelar task', type: 'danger' }] : []),
  ] }), [task?.id, task?.group, fresh])

  return <WillowDark fonts={false}><Locale words={words}>
    <div className="zb">
      <div className="zb-bar">
        {held.stores.length > 1 && <div className="zb-stores" role="group" aria-label="Computador">
          {['', ...held.stores].map(id => <button key={id} type="button" aria-pressed={store === id} onClick={() => pickStore(id)}>{id ? storeName(id) : 'todos'}</button>)}
        </div>}
        <input type="search" placeholder="buscar" aria-label="Buscar" value={search} onChange={e => setSearch(e.target.value)} />
        <select aria-label="Projeto" value={project} onChange={e => setProject(e.target.value)}><option value="">todos os projetos</option>{projects.map(p => <option key={p}>{p}</option>)}</select>
        <button type="button" aria-pressed={auto} onClick={() => setAuto(!auto)}>sem commit</button>
      </div>
      <div className="zb-board" ref={board}><Kanban cards={cards} columns={columns} init={init} cardContent={CardFace} render={{ columnScroll: true, fixedColumnWidth: narrow }} /></div>
      {api && open && <Editor key={String(open.id)} api={api} items={items} topBar={bar} bottomBar={false} autoSave={false} focus={fresh} placement={narrow ? 'fullscreen' : 'sidebar'}
        onSave={save} onAction={({ item, changes }: any) => { if (item.id === 'cancel-task') void cancel(); else if (item.id === 'save' && (!fresh || changes.length)) close() }} />}
    </div>
  </Locale></WillowDark>
}

function useMedia(query: string) {
  const [on, setOn] = useState(() => matchMedia(query).matches)
  useEffect(() => { const m = matchMedia(query), f = () => setOn(m.matches); m.addEventListener('change', f); return () => m.removeEventListener('change', f) }, [query])
  return on
}

panel.widget('ztask-board', (node, _cfg, ctx) => {
  const root = createRoot(node)
  ctx.onDestroy(() => root.unmount())
  return { update: data => { if (data) root.render(<Board data={data as Data} ctx={ctx} />) } }
})
