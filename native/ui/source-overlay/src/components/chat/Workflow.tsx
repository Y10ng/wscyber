import { useEffect, useLayoutEffect, useMemo, useRef, useState, type ReactNode } from 'react'
import { ArrowDownToLine, ChevronDown, GitBranch, Loader2 } from 'lucide-react'
import { useTranslation } from 'react-i18next'
import { Button, Sheet, SheetContent } from '@cyber/ui'
import type { ViewerTimelineItem } from '@/viewer'
import type { WorkflowNode, WorkflowTurn } from '../../lib/workflow-view'
import { controlFrames, controlSnapshot, type ControlStage } from '../../lib/jev-control-flow'
import { isWorkflowAutomaticScroll, scrollWorkflowKey } from '../../lib/workflow-scroll'
import { ControlPlayback, JEVControlFlow } from './JEVControlFlow'
import { WorkflowNodeContent } from './JEVTimeline'
import { compactControlCardCount, workflowHasResult, workflowToolArgumentsText, workflowToolResultText } from '../../lib/workflow-compact'
import { useScopedSelectAll } from '../../hooks/useScopedSelectAll'
import { WorkflowReview } from './WorkflowReview'
import { DialogFooterRow, DialogHeaderRow } from '../ui-dialog'
import './Workflow.css'

const signature = (node: WorkflowNode) => `${node.state}:${node.related?.[node.related.length - 1]?.event.id || ''}`

// 详情面板的原始文本：整段可 JSON.parse 时直接缩进；否则把开头的说明文字
// 原样保留，从第一个 { / [ 起尝试解析剩余 JSON。失败则完全原样显示。
function formatJSONText(text: string): { prefix?: string; body: string } {
  const trimmed = text.trim()
  if (!trimmed) return { body: '' }
  try { return { body: JSON.stringify(JSON.parse(trimmed), null, 2) } } catch { /* try prefix */ }
  let searchFrom = 0
  while (searchFrom < trimmed.length) {
    const found = trimmed.slice(searchFrom).search(/[\[{]/)
    if (found < 0) break
    const start = searchFrom + found
    try {
      const prefix = trimmed.slice(0, start).trimEnd()
      return { prefix: prefix || undefined, body: JSON.stringify(JSON.parse(trimmed.slice(start)), null, 2) }
    } catch {
      searchFrom = start + 1
    }
  }
  return { body: text }
}

function DetailCode({ label, text }: { label: string; text: string }) {
  const scoped = useScopedSelectAll()
  if (!text.trim()) return null
  const formatted = formatJSONText(text)
  const codeClass = 'm-0 overflow-auto whitespace-pre-wrap break-words font-mono text-[12px] leading-relaxed'
  return <section className="space-y-1.5">
    <h3 className="text-[11px] font-semibold text-muted-foreground">{label}</h3>
    <div ref={scoped.ref} tabIndex={scoped.tabIndex} onMouseEnter={scoped.onMouseEnter} onMouseLeave={scoped.onMouseLeave}
      className={`${scoped.className} rounded-md border border-border bg-muted/30 p-2.5`}>
      {formatted.prefix && <pre className={`${codeClass} text-muted-foreground`}>{formatted.prefix}</pre>}
      <pre className={`${codeClass} text-foreground`}>{formatted.body}</pre>
    </div>
  </section>
}

export function Workflow({ workflow, renderItem, compact = false, defaultOpen = true, turnIndex, turnTime }: {
  workflow: WorkflowTurn; renderItem: (item: ViewerTimelineItem) => ReactNode
  compact?: boolean; defaultOpen?: boolean; turnIndex?: number; turnTime?: string
}) {
  const { t } = useTranslation('jev')
  const { t: tc } = useTranslation('chat')
  const disclosure = useRef<HTMLDetailsElement>(null)
  const [selected, setSelected] = useState<string>()
  const [detail, setDetail] = useState<{ id: string; stage: ControlStage } | null>(null)
  const [scope, setScope] = useState<'all' | 'foreground' | 'background'>('all'), [expanded, setExpanded] = useState(true)
  const [frameId, setFrameId] = useState<string>(), [animationId, setAnimationId] = useState<string>()
  const [following, setFollowing] = useState(true), [revealVersion, setRevealVersion] = useState(0)
  const focusedBreakpoint = useRef(false)
  const pendingFocus = useRef<string>()
  const [onScreen, setOnScreen] = useState(true)
  const [reducedMotion, setReducedMotion] = useState(() => matchMedia('(prefers-reduced-motion: reduce)').matches)
  const [packets, setPackets] = useState<{ id: string; target: string }[]>([])
  const previous = useRef<Map<string, string>>()
  const visible = useMemo(() => workflow.nodes.filter(node => scope === 'all' || !!node.background === (scope === 'background')), [workflow.nodes, scope])
  const liveNodes = workflow.nodes.filter(node => node.state === 'pending')
  const foreground = visible.filter(node => !node.background), pending = visible.filter(node => node.state === 'pending')
  const recordedCurrent = visible.find(node => node.id === selected) || pending.find(node => node.kind === 'guardrail') || pending.find(node => !node.background) || pending[0]
    || foreground[foreground.length - 1] || visible[visible.length - 1]
  const frames = useMemo(() => controlFrames(visible), [visible])
  const replaying = frameId !== undefined
  const playing = !workflow.live && !liveNodes.length && !replaying && selected === undefined && !reducedMotion && frames.length > 1
  const currentFrame = [...frames].reverse().find(frame => frame.nodeId === recordedCurrent?.id)
  const cursor = replaying || playing ? Math.max(0, frames.findIndex(frame => frame.id === (replaying ? frameId : animationId))) : frames.findIndex(frame => frame.id === currentFrame?.id)
  const frame = frames[cursor]
  const evidence = useMemo(() => replaying ? controlSnapshot(visible, frames, cursor) : visible, [visible, frames, cursor, replaying])
  const snapshot = replaying && selected === undefined ? evidence : visible
  // Automatic loops highlight the complete record. Only an explicit seek filters evidence.
  const current = replaying ? evidence.find(node => node.id === frame?.nodeId) : playing ? visible.find(node => node.id === frame?.nodeId) : recordedCurrent
  const followCurrent = following && !playing && !replaying && (workflow.live || liveNodes.length > 0)
  const failed = workflow.nodes.filter(node => node.state === 'failed').length
  const backgroundCount = workflow.nodes.filter(node => node.background).length
  const detailNode = detail ? workflow.nodes.find(node => node.id === detail.id) : undefined
  const detailIndex = detailNode ? workflow.nodes.indexOf(detailNode) : -1
  const turnState = workflow.live ? 'running' : failed ? 'failed'
    : workflow.nodes.length > 0 && workflow.nodes.every(node => node.state === 'interrupted') ? 'interrupted' : 'completed'
  // 流程图只显示合并后的紧凑卡，标题步骤数与之一致。
  const compactSteps = useMemo(() => compact ? compactControlCardCount(workflow.nodes) : workflow.nodes.length, [compact, workflow.nodes])
  const openDetail = (node: WorkflowNode, stage: ControlStage) => {
    setDetail({ id: node.id, stage })
    if (disclosure.current) disclosure.current.open = true
  }
  const moveDetail = (delta: number) => {
    const next = workflow.nodes[detailIndex + delta]
    if (!next) return
    const stage: ControlStage = next.kind === 'tool' && workflowHasResult(next) ? 'feedback' : 'execution'
    setDetail({ id: next.id, stage })
  }
  const selectNode = (id: string, breakpoint?: string) => {
    focusedBreakpoint.current = true
    setFollowing(false)
    setFrameId(breakpoint || [...frames].reverse().find(frame => frame.nodeId === id)?.id)
    setSelected(id)
    setRevealVersion(value => value + 1)
  }
  const follow = () => {
    focusedBreakpoint.current = false
    setFollowing(true)
    setFrameId(undefined); setSelected(undefined)
    setAnimationId(frames[frames.length - 1]?.id)
    setRevealVersion(value => value + 1)
  }
  const resume = () => {
    if (!focusedBreakpoint.current) return
    focusedBreakpoint.current = false
    setAnimationId(frameId); setFrameId(undefined); setSelected(undefined)
  }
  const detach = () => setFollowing(false)
  useLayoutEffect(() => {
    if (!pendingFocus.current) return
    const card = [...(disclosure.current?.querySelectorAll<HTMLElement>('[data-control-node]') || [])].reverse()
      .find(element => element.dataset.controlNode === pendingFocus.current)
    if (card) { pendingFocus.current = undefined; card.focus({ preventScroll: true }) }
  }, [snapshot, selected, revealVersion])
  useEffect(() => {
    const media = matchMedia('(prefers-reduced-motion: reduce)')
    const change = () => setReducedMotion(media.matches)
    media.addEventListener('change', change)
    const observer = new IntersectionObserver(([entry]) => setOnScreen(entry.isIntersecting))
    if (disclosure.current) observer.observe(disclosure.current)
    return () => { media.removeEventListener('change', change); observer.disconnect() }
  }, [])
  useEffect(() => {
    if (!playing || !expanded || !onScreen || !frames.length) return
    const ended = cursor >= frames.length - 1
    const timer = setTimeout(() => setAnimationId(frames[ended ? 0 : cursor + 1].id), ended ? 1600 : 800)
    return () => clearTimeout(timer)
  }, [playing, frames, cursor, expanded, onScreen])
  useEffect(() => { if (workflow.live && disclosure.current) disclosure.current.open = true }, [workflow.live])
  useEffect(() => {
    const select = (event: Event) => {
      const id = (event as CustomEvent<string>).detail
      const node = workflow.nodes.find(node => node.id === id || node.related?.some(record => record.event.id === id))
      if (!node) return
      pendingFocus.current = node.id
      focusedBreakpoint.current = true
      setFollowing(false)
      setScope('all')
      setFrameId([...controlFrames(workflow.nodes)].reverse().find(frame => frame.nodeId === node.id)?.id)
      setSelected(node.id)
      setRevealVersion(value => value + 1)
      if (disclosure.current) { disclosure.current.open = true; disclosure.current.scrollIntoView({ block: 'center', behavior: 'instant' }) }
    }
    window.addEventListener('cyber-workflow-select', select)
    return () => window.removeEventListener('cyber-workflow-select', select)
  }, [workflow.nodes])
  useEffect(() => {
    const updates = workflow.nodes.filter(node => previous.current && previous.current.get(node.id) !== signature(node))
    previous.current = new Map(workflow.nodes.map(node => [node.id, signature(node)]))
    if (!updates.length) return
    setPackets(updates.map(node => ({ id: `${node.id}:${signature(node)}`, target: node.id })))
  }, [workflow.nodes])
  useEffect(() => {
    if (!packets.length) return
    const timer = setTimeout(() => setPackets([]), 1700)
    return () => clearTimeout(timer)
  }, [packets])
  return <details ref={disclosure} open={defaultOpen || undefined} onToggle={event => setExpanded(event.currentTarget.open)} className="agent-workflow" data-testid="agent-workflow" data-workflow-id={workflow.id} data-compact={compact || undefined}
    data-animating={playing} data-following={following}
    onWheelCapture={event => { if (event.deltaX || event.deltaY) detach() }} onTouchMoveCapture={detach}
    onScrollCapture={event => {
      const element = event.target
      if (element instanceof HTMLElement && element.matches('.control-viewport, .control-reflex-scroll')
        && !isWorkflowAutomaticScroll(element)) detach()
    }}
    onBlurCapture={event => {
      if (!(event.target instanceof HTMLElement) || !event.target.closest('[data-control-node]')) return
      const next = event.relatedTarget instanceof HTMLElement ? event.relatedTarget.closest('[data-control-node]') : null
      if (!next || !event.currentTarget.contains(next)) resume()
    }}
    onKeyDownCapture={event => {
      if (!(event.target instanceof HTMLElement) || event.target.matches('input, textarea, select, [contenteditable=true]')) return
      if (['ArrowUp', 'ArrowDown', 'ArrowLeft', 'ArrowRight', 'PageUp', 'PageDown', 'Home', 'End', ' '].includes(event.key)
        && event.target.closest('.control-viewport, .control-reflex-scroll')) {
        detach()
        if (event.target.matches('.control-viewport, .control-reflex-scroll')) {
          event.preventDefault()
          scrollWorkflowKey(event.target, event.key, event.shiftKey)
        }
      }
    }}
    onPointerDownCapture={event => {
      const element = event.target
      if (!(element instanceof HTMLElement) || !element.matches('.control-viewport, .control-reflex-scroll')) return
      const bounds = element.getBoundingClientRect()
      if (element.scrollHeight > element.clientHeight && event.clientX >= bounds.right - Math.max(12, element.offsetWidth - element.clientWidth)
        || element.scrollWidth > element.clientWidth && event.clientY >= bounds.bottom - Math.max(12, element.offsetHeight - element.clientHeight)) detach()
    }}>
    <summary className="workflow-summary">
      {workflow.live ? <Loader2 className="workflow-summary-icon animate-spin" /> : <GitBranch className="workflow-summary-icon" />}
      {compact && turnIndex
        ? <span className="workflow-turn-title">{tc('webapi.flowTurnTitle', { n: turnIndex, time: turnTime, count: compactSteps })}</span>
        : <><span>{t('workflow.title')}</span><span className="workflow-count">{t('workflow.steps', { count: workflow.nodes.length })}</span></>}
      {!!failed && <span className="workflow-failure">{t('workflow.failures', { count: failed })}</span>}
      <span className="workflow-state">{compact ? tc(`webapi.flowState${turnState.charAt(0).toUpperCase()}${turnState.slice(1)}`)
        : t(workflow.live ? 'workflow.live' : liveNodes.some(node => node.background) ? 'workflow.backgroundLive' : 'workflow.recorded')}</span><ChevronDown className="workflow-chevron" />
    </summary>
    <div className="workflow-toolbar">
      <div className="workflow-scopes" role="group" aria-label={t('workflow.scope')}>
        {(['all', 'foreground', 'background'] as const).filter(value => value === 'all' || (value === 'background' ? backgroundCount > 0 : workflow.nodes.length > backgroundCount)).map(value => <button key={value} type="button" aria-pressed={scope === value}
          onClick={() => { setScope(value); follow() }}>{t(`workflow.${value}`)}<span>{value === 'all' ? workflow.nodes.length : value === 'background' ? backgroundCount : workflow.nodes.length - backgroundCount}</span></button>)}
      </div>
      <button type="button" className="workflow-follow" aria-pressed={following && selected === undefined && !replaying} onClick={follow}><ArrowDownToLine />{t(liveNodes.length ? 'workflow.followLive' : 'workflow.latest')}</button>
    </div>
    <WorkflowReview nodes={visible} onSelect={selectNode} />
    <div className="workflow-visual">
      <JEVControlFlow nodes={snapshot} edges={workflow.edges} current={current} frame={frame}
        moving={playing || !replaying && (current?.state === 'pending' || packets.some(packet => packet.target === current?.id))}
        replaying={replaying} playing={playing} followCurrent={followCurrent} revealVersion={revealVersion}
        onSelect={selectNode} renderItem={renderItem} compact={compact} onOpenDetail={compact ? openDetail : undefined} />
      <ControlPlayback frames={frames} cursor={cursor}
        onSeek={index => { focusedBreakpoint.current = false; detach(); setFrameId(frames[index]?.id); setSelected(undefined); setRevealVersion(value => value + 1) }} onLive={follow} />
    </div>
    {compact && <Sheet open={!!detailNode} onOpenChange={next => { if (!next) setDetail(null) }}>
      <SheetContent side="right" closeLabel={tc('webapi.close') ?? 'Close'} aria-describedby={undefined}
        className="flex w-[min(560px,100vw)] max-w-none flex-col gap-0 p-0">
        {detailNode && detail && <>
          <DialogHeaderRow title={detailNode.literal ? detailNode.label : t(detailNode.label)}
            description={t(`workflow.states.${detailNode.state}`)} />
          <div className="min-h-0 flex-1 overflow-auto px-5 py-4">
            <div className="workflow-node-content">
              {detailNode.kind === 'tool' ? <div className="space-y-4">
                <DetailCode label={tc('webapi.flowArgs')} text={workflowToolArgumentsText(detailNode)} />
                {workflowHasResult(detailNode) && <DetailCode label={tc('webapi.flowResult')} text={workflowToolResultText(detailNode)} />}
              </div> : detailNode.record ? <WorkflowNodeContent node={detailNode} nodes={workflow.nodes} stage={detail.stage} />
                : detailNode.kind === 'response' ? detailNode.item && renderItem(detailNode.item)
                : detailNode.item ? renderItem(detailNode.item) : null}
            </div>
          </div>
          <DialogFooterRow>
            <Button type="button" variant="outline" size="sm" disabled={detailIndex <= 0} onClick={() => moveDetail(-1)}>{tc('webapi.flowPrev')}</Button>
            <Button type="button" variant="outline" size="sm" disabled={detailIndex < 0 || detailIndex >= workflow.nodes.length - 1} onClick={() => moveDetail(1)}>{tc('webapi.flowNext')}</Button>
          </DialogFooterRow>
        </>}
      </SheetContent>
    </Sheet>}
  </details>
}
