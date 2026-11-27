import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { useTranslation } from 'react-i18next'
import type { TFunction } from 'i18next'
import {
  BookOpen,
  Compass,
  FileText,
  ListChecks,
  Loader2,
  LogOut,
  RefreshCw,
  ShieldCheck,
  Sparkles,
  type LucideIcon,
} from 'lucide-react'
import { cn } from '@cyber/theme'
import { Sheet, SheetContent, SheetTitle } from '@cyber/ui'
import { listWebApiActivity, type WebApiActivityItem, type WebApiActivityKind, type WebApiActivityList } from '../api'
import type { ExecutionApproval } from '../lib/execution-timeline'
import { formatClock, formatShortDateTime } from '../lib/time'
import { usePolling } from '../hooks/usePolling'
import { OracleNumber } from './ui-badges'
import { PendingApprovalCard } from './WebApiExecutionTimeline'
import './WebApiActivityTimeline.css'

// ── 任务活动流（UI-A1）────────────────────────────────────────────────────
// 任务会话「时间线」改为业务活动流：探索 / 推理 / 事实 / 候选 / 验证 / 复测 /
// 报告 / 会话结束，按 lane 分组、新的在上。数据来自只读聚合接口
// GET /api/webapi/tasks/{id}/activity（契约 native/ACTIVITY.md）。
// 版式按容器宽度（.activity-timeline 容器查询）：≥880 左列表 + 右详情；
// <880 单列列表，点条目从右侧弹出 Sheet。

interface Props {
  taskId: string
  /** 当前任务研究会话 id（task.initial_session_id）：引用它自身的条目不再显示“打开会话”。 */
  researchSessionId: string
  /** 任务运行中：5s 自动重取第一页。 */
  running: boolean
  /** 待审批（App 的 pendingApprovals 同源）。 */
  approvals: ExecutionApproval[]
  onResolveApproval: (approval: ExecutionApproval, approve: boolean) => Promise<void>
  /** 顶栏“待审批 N”点击信号：递增后滚到第一条待审批卡。 */
  focusPendingTick?: number
  onViewEvidence: (taskId: string, evidenceId: string) => void
  onViewFinding: (findingId: string) => void
  onViewReport: (reportId: string) => void
  /** 子 Agent 条目的 Oracle：切到本任务黑板并选中该 Oracle。 */
  onViewOracle: (oracleId: string) => void
  onOpenSession: (sessionId: string) => void
}

const PAGE_LIMIT = 200
const NARROW_WIDTH = 880
const AUTO_REFRESH_MS = 5000

const LANE_ORDER: Array<'main' | WebApiActivityItem['lane']> = ['main', 'authz', 'authn', 'injection', 'ssrf', 'file', 'logic', 'info_disclosure', 'config', 'other']

const KIND_KEYS: Record<WebApiActivityKind, string> = {
  oracle: 'webapi.activityKindOracle',
  fact: 'webapi.activityKindFact',
  finding: 'webapi.activityKindFinding',
  verification: 'webapi.activityKindVerification',
  retest: 'webapi.activityKindRetest',
  report: 'webapi.activityKindReport',
  reasoning: 'webapi.activityKindReasoning',
  session: 'webapi.activityKindSession',
}

const STATUS_KEYS: Record<string, string> = {
  open: 'webapi.activityStatusOpen',
  in_progress: 'webapi.activityStatusInProgress',
  holds: 'webapi.activityStatusHolds',
  refuted: 'webapi.activityStatusRefuted',
  blocked: 'webapi.activityStatusBlocked',
  dropped: 'webapi.activityStatusDropped',
  confirmed: 'webapi.activityStatusConfirmed',
  inferred: 'webapi.activityStatusInferred',
  retracted: 'webapi.activityStatusRetracted',
  candidate: 'webapi.activityStatusCandidate',
  running: 'webapi.activityStatusRunning',
  supported: 'webapi.activityStatusSupported',
  counterevidence: 'webapi.activityStatusCounterevidence',
  inconclusive: 'webapi.activityStatusInconclusive',
  reproducible: 'webapi.activityStatusReproducible',
  fixed_in_scope: 'webapi.activityStatusFixedInScope',
  drafted: 'webapi.activityStatusDrafted',
  completed: 'webapi.activityStatusCompleted',
  terminated: 'webapi.activityStatusTerminated',
  stopped: 'webapi.activityStatusStopped',
  budget: 'webapi.activityStatusBudget',
  error: 'webapi.activityStatusError',
  canceled: 'webapi.activityStatusCanceled',
  interrupted: 'webapi.activityStatusInterrupted',
}

const LANE_KEYS: Record<string, string> = {
  main: 'webapi.activityLaneMain',
  authz: 'webapi.activityLaneAuthz',
  authn: 'webapi.activityLaneAuthn',
  injection: 'webapi.activityLaneInjection',
  ssrf: 'webapi.activityLaneSsrf',
  file: 'webapi.activityLaneFile',
  logic: 'webapi.activityLaneLogic',
  info_disclosure: 'webapi.activityLaneInfoDisclosure',
  config: 'webapi.activityLaneConfig',
  other: 'webapi.activityLaneOther',
}

function statusLabel(status: string, t: TFunction<'chat'>): string {
  const key = STATUS_KEYS[status]
  return key ? t(key) : status
}

function laneLabel(lane: string, t: TFunction<'chat'>): string {
  const key = LANE_KEYS[lane]
  return key ? t(key) : lane
}

const TONE_ICON: Record<'green' | 'red' | 'amber' | 'muted', string> = {
  green: 'text-emerald-500 dark:text-emerald-400',
  red: 'text-red-500 dark:text-red-400',
  amber: 'text-amber-500 dark:text-amber-400',
  muted: 'text-muted-foreground',
}

const TONE_BADGE: Record<'green' | 'red' | 'amber' | 'muted', string> = {
  green: 'bg-emerald-500/10 text-emerald-600 dark:text-emerald-400',
  red: 'bg-red-500/10 text-red-600 dark:text-red-400',
  amber: 'bg-amber-500/10 text-amber-600 dark:text-amber-400',
  muted: 'bg-muted text-muted-foreground',
}

type StatusTone = 'green' | 'red' | 'amber' | 'muted'

function statusTone(kind: WebApiActivityKind, status: string): StatusTone {
  if (kind === 'verification') {
    if (status === 'supported') return 'green'
    if (status === 'counterevidence') return 'red'
    if (status === 'inconclusive') return 'amber'
    return 'muted'
  }
  if (kind === 'retest') {
    if (status === 'reproducible') return 'red'
    if (status === 'fixed_in_scope') return 'green'
    if (status === 'inconclusive') return 'amber'
    return 'muted'
  }
  return 'muted'
}

const KIND_ICONS: Record<WebApiActivityKind, { Icon: LucideIcon; tone: string }> = {
  oracle: { Icon: Compass, tone: 'text-sky-500 dark:text-sky-400' },
  fact: { Icon: BookOpen, tone: 'text-cyan-500 dark:text-cyan-400' },
  finding: { Icon: ListChecks, tone: 'text-violet-500 dark:text-violet-400' },
  verification: { Icon: ShieldCheck, tone: TONE_ICON.muted },
  retest: { Icon: RefreshCw, tone: TONE_ICON.muted },
  report: { Icon: FileText, tone: 'text-indigo-500 dark:text-indigo-400' },
  reasoning: { Icon: Sparkles, tone: 'text-amber-500 dark:text-amber-400' },
  session: { Icon: LogOut, tone: TONE_ICON.muted },
}

function kindIcon(item: WebApiActivityItem): { Icon: LucideIcon; className: string } {
  const meta = KIND_ICONS[item.kind] ?? KIND_ICONS.session
  if (item.kind === 'verification' || item.kind === 'retest') {
    return { Icon: meta.Icon, className: TONE_ICON[statusTone(item.kind, item.status)] }
  }
  return { Icon: meta.Icon, className: meta.tone }
}

const SEVERITY_STYLE: Record<string, { className: string; labelKey: string }> = {
  critical: { className: 'bg-red-500/10 text-red-600 dark:text-red-400', labelKey: 'shell.triageSeverityCritical' },
  high: { className: 'bg-red-500/10 text-red-600 dark:text-red-400', labelKey: 'shell.triageSeverityHigh' },
  medium: { className: 'bg-amber-500/10 text-amber-600 dark:text-amber-400', labelKey: 'shell.triageSeverityMedium' },
  low: { className: 'bg-blue-500/10 text-blue-600 dark:text-blue-400', labelKey: 'shell.triageSeverityLow' },
  info: { className: 'bg-slate-500/10 text-slate-600 dark:text-slate-400', labelKey: 'shell.triageSeverityInfo' },
}

function formatElapsed(from: string, to: string): string {
  const start = new Date(from).getTime()
  const end = new Date(to).getTime()
  if (Number.isNaN(start) || Number.isNaN(end) || end < start) return ''
  const ms = end - start
  if (ms < 60_000) return `${Math.max(1, Math.round(ms / 1000))}s`
  const minutes = Math.floor(ms / 60_000)
  const seconds = Math.round((ms % 60_000) / 1000)
  return seconds > 0 ? `${minutes}m ${seconds}s` : `${minutes}m`
}

type FirstPageState = {
  items: WebApiActivityItem[]
  counts: WebApiActivityList['counts'] | null
  hasMore: boolean
  nextCursor: string | null
}

const EMPTY_FIRST_PAGE: FirstPageState = { items: [], counts: null, hasMore: false, nextCursor: null }

export default function WebApiActivityTimeline({
  taskId,
  researchSessionId,
  running,
  approvals,
  onResolveApproval,
  focusPendingTick = 0,
  onViewEvidence,
  onViewFinding,
  onViewReport,
  onViewOracle,
  onOpenSession,
}: Props) {
  const { t } = useTranslation('chat')
  const [data, setData] = useState<FirstPageState>(EMPTY_FIRST_PAGE)
  const [loading, setLoading] = useState(true)
  const [refreshing, setRefreshing] = useState(false)
  const [loadingMore, setLoadingMore] = useState(false)
  const [error, setError] = useState('')
  const [lane, setLane] = useState<'all' | WebApiActivityItem['lane']>('all')
  const [selectedId, setSelectedId] = useState<string | null>(null)
  const [sheetOpen, setSheetOpen] = useState(false)
  const [width, setWidth] = useState<number | null>(null)
  const [approvalBusy, setApprovalBusy] = useState<{ id: string; action: 'approve' | 'reject' } | null>(null)

  const rootRef = useRef<HTMLDivElement>(null)
  const scrollRef = useRef<HTMLDivElement>(null)
  const pendingRef = useRef<HTMLDivElement>(null)
  const taskIdRef = useRef(taskId)
  const pageSeq = useRef(0)
  const moreSeq = useRef(0)
  /** 已取到第几页：1＝只有首屏；>1 时静默刷新只合并第一页。 */
  const pagesLoadedRef = useRef(1)
  const handledFocusTickRef = useRef(0)
  /** 审批后的补刷新定时器（切任务/卸载时清掉）。 */
  const settleTimerRef = useRef<number | null>(null)
  const dataRef = useRef(data)
  dataRef.current = data

  const narrow = width !== null && width < NARROW_WIDTH

  // 容器宽度：决定宽屏两栏 / 窄屏 Sheet（与 CSS 容器查询同一阈值）。
  // 容器查询用的是内容盒（不含 .workspace-canvas 的左右内边距），这里同样去掉。
  useEffect(() => {
    const el = rootRef.current
    if (!el) return
    const measure = () => {
      const style = getComputedStyle(el)
      const pad = (parseFloat(style.paddingLeft) || 0) + (parseFloat(style.paddingRight) || 0)
      setWidth(Math.max(0, el.clientWidth - pad))
    }
    measure()
    if (typeof ResizeObserver === 'undefined') return
    const observer = new ResizeObserver(measure)
    observer.observe(el)
    return () => observer.disconnect()
  }, [])

  const mergeFirstPage = useCallback((page: WebApiActivityList) => {
    // 后端空任务目前返回 "items": null（Go nil 切片），按契约当作空数组。
    const incoming = page.items ?? []
    const previous = dataRef.current
    // 自动重取只替换第一页；已“加载更多”的后续页按原顺序保留在尾部。
    if (!pagesLoadedRef.current || pagesLoadedRef.current <= 1) {
      setData({ items: incoming, counts: page.counts, hasMore: page.has_more, nextCursor: page.next_cursor })
      return
    }
    const pageIds = new Set(incoming.map((item) => item.id))
    const extras = previous.items.filter((item) => !pageIds.has(item.id))
    setData({
      items: [...incoming, ...extras],
      counts: page.counts,
      hasMore: previous.hasMore,
      nextCursor: previous.nextCursor,
    })
  }, [])

  const loadFirstPage = useCallback(async (silent: boolean) => {
    const seq = ++pageSeq.current
    if (silent) setRefreshing(true)
    else setLoading(true)
    try {
      const page = await listWebApiActivity(taskId, { limit: PAGE_LIMIT })
      if (seq !== pageSeq.current || taskIdRef.current !== taskId) return
      if (silent) mergeFirstPage(page)
      else {
        pagesLoadedRef.current = 1
        setData({ items: page.items ?? [], counts: page.counts, hasMore: page.has_more, nextCursor: page.next_cursor })
      }
      setError('')
    } catch (cause) {
      if (seq !== pageSeq.current || taskIdRef.current !== taskId) return
      setError(cause instanceof Error ? cause.message : String(cause))
    } finally {
      if (seq === pageSeq.current) {
        setLoading(false)
        setRefreshing(false)
      }
    }
  }, [taskId, mergeFirstPage])

  // taskId 变化：清空旧任务数据，回到“全部”，重新取第一页。
  useEffect(() => {
    taskIdRef.current = taskId
    pageSeq.current++
    moreSeq.current++
    pagesLoadedRef.current = 1
    setData(EMPTY_FIRST_PAGE)
    setLane('all')
    setSelectedId(null)
    setSheetOpen(false)
    setError('')
    setLoading(true)
    void loadFirstPage(false)
    return () => {
      pageSeq.current++
      if (settleTimerRef.current) {
        window.clearTimeout(settleTimerRef.current)
        settleTimerRef.current = null
      }
    }
  }, [taskId, loadFirstPage])

  // 运行中每 5s 静默重取第一页（不清空已有，滚动位置不变）。
  usePolling(() => { void loadFirstPage(true) }, AUTO_REFRESH_MS, running)

  const loadMore = useCallback(async () => {
    const cursor = dataRef.current.nextCursor
    if (!cursor || loadingMore) return
    const seq = ++moreSeq.current
    const owner = taskIdRef.current
    setLoadingMore(true)
    try {
      const page = await listWebApiActivity(owner, { limit: PAGE_LIMIT, cursor })
      if (seq !== moreSeq.current || taskIdRef.current !== owner) return
      pagesLoadedRef.current += 1
      setData((previous) => {
        const seen = new Set(previous.items.map((item) => item.id))
        const appended = (page.items ?? []).filter((item) => !seen.has(item.id))
        return { ...previous, items: [...previous.items, ...appended], hasMore: page.has_more, nextCursor: page.next_cursor }
      })
      setError('')
    } catch (cause) {
      if (seq !== moreSeq.current) return
      setError(cause instanceof Error ? cause.message : String(cause))
    } finally {
      if (seq === moreSeq.current) setLoadingMore(false)
    }
  }, [loadingMore])

  const counts = data.counts
  const visible = useMemo(
    () => (lane === 'all' ? data.items : data.items.filter((item) => item.lane === lane)),
    [data.items, lane],
  )

  const groups = useMemo(() => {
    if (lane !== 'all') return []
    return LANE_ORDER
      .map((order) => ({ lane: order, items: data.items.filter((item) => item.lane === order) }))
      .filter((group) => group.items.length > 0)
  }, [data.items, lane])

  const selected = useMemo(() => data.items.find((item) => item.id === selectedId) ?? null, [data.items, selectedId])

  // 宽屏默认选中第一条；切换筛选后若选中项不可见则选当前可见第一条。
  useEffect(() => {
    if (width === null || narrow) return
    if (selectedId && visible.some((item) => item.id === selectedId)) return
    setSelectedId(visible[0]?.id ?? null)
  }, [width, narrow, visible, selectedId])

  // 顶栏“待审批 N”：先切回“全部”，再滚到第一条待审批卡并聚焦。
  // 无待审批时消费掉信号（否则后续每次切 lane 都会因“尚未处理”被拉回“全部”）。
  useEffect(() => {
    if (!focusPendingTick || focusPendingTick === handledFocusTickRef.current) return
    if (lane !== 'all') { setLane('all'); return }
    const el = pendingRef.current?.querySelector<HTMLElement>('[data-approval-state="pending"]')
    if (!el && approvals.length > 0) return
    handledFocusTickRef.current = focusPendingTick
    if (!el) return
    el.scrollIntoView({ block: 'center', behavior: 'smooth' })
    el.focus({ preventScroll: true })
  }, [focusPendingTick, lane, approvals.length])

  const resolveApproval = useCallback(async (approval: ExecutionApproval, approve: boolean) => {
    setApprovalBusy({ id: approval.id, action: approve ? 'approve' : 'reject' })
    try {
      await onResolveApproval(approval, approve)
      // 审批后上游会继续/结束该轮：先静默重取一次；若这次审批让该轮随即结束
      // （running 变 false 后不再轮询），3s 后再补一次，避免末条记录迟迟不出现。
      void loadFirstPage(true)
      if (settleTimerRef.current) window.clearTimeout(settleTimerRef.current)
      settleTimerRef.current = window.setTimeout(() => {
        settleTimerRef.current = null
        void loadFirstPage(true)
      }, 3000)
    } finally {
      setApprovalBusy(null)
    }
  }, [onResolveApproval, loadFirstPage])

  const selectItem = useCallback((item: WebApiActivityItem) => {
    setSelectedId(item.id)
    if (narrow) setSheetOpen(true)
  }, [narrow])

  const renderRows = () => {
    if (lane === 'all') {
      return groups.map((group) => {
        const count = counts?.by_lane[group.lane] ?? group.items.length
        return (
          <div key={group.lane}>
            <div className="px-3 pt-3 pb-1 text-[11px] font-medium text-muted-foreground">
              {laneLabel(group.lane, t)} · {count}
            </div>
            {group.items.map(renderRow)}
          </div>
        )
      })
    }
    return visible.map(renderRow)
  }

  function renderRow(item: WebApiActivityItem) {
    const { Icon, className } = kindIcon(item)
    const isSelected = item.id === selectedId
    const isSession = item.kind === 'session'
    // summary 为空或与标题重复时不占第二行（会话结束行、单行推理条目）。
    const summary = item.summary.trim()
    const showSummary = !isSession && summary !== '' && summary !== item.title.trim()
    const sessionSuffix = isSession && item.refs.finding_number ? ` · ${item.refs.finding_number}` : ''
    return (
      <button
        key={item.id}
        type="button"
        onClick={() => selectItem(item)}
        aria-pressed={isSelected}
        data-activity-id={item.id}
        className={cn(
          'flex w-full items-start gap-2.5 border-b border-border/40 px-3 text-left transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-primary/40 focus-visible:ring-inset',
          isSession ? 'py-1.5' : 'py-2',
          isSelected ? 'bg-primary/10 shadow-[inset_2px_0_0_hsl(var(--primary))]' : 'hover:bg-muted/30',
        )}
      >
        <Icon className={cn('mt-0.5 h-4 w-4 shrink-0', isSession ? 'text-muted-foreground' : className)} aria-hidden="true" />
        <span className="min-w-0 flex-1">
          <span className="flex min-w-0 items-center gap-2">
            <span className={cn('min-w-0 flex-1 truncate', isSession ? 'text-[12px] text-muted-foreground' : 'text-[13px] text-foreground')}>
              {item.title}{sessionSuffix}
            </span>
            <span className={cn('shrink-0 rounded px-1 py-0.5 text-[10.5px]', TONE_BADGE[statusTone(item.kind, item.status)])}>
              {statusLabel(item.status, t)}
            </span>
          </span>
          {showSummary && <span className="mt-0.5 block truncate text-[12px] text-muted-foreground">{summary}</span>}
        </span>
        <span className="shrink-0 font-mono text-[11px] tabular-nums text-muted-foreground">{formatClock(item.at)}</span>
      </button>
    )
  }

  return (
    <div ref={rootRef} className="activity-timeline workspace-canvas flex min-h-0 min-w-0 flex-1 flex-col overflow-hidden">
      <div className="activity-layout">
        <div className="workspace-card flex min-h-0 min-w-0 flex-1 flex-col overflow-hidden">
          {/* 工具条：lane 筛选 chips（横向可滚动）+ 刷新。 */}
          <div className="flex h-9 shrink-0 items-center gap-1 overflow-x-auto border-b border-border/60 px-2">
            <div className="flex min-w-0 flex-1 items-center gap-1">
              <button
                type="button"
                aria-pressed={lane === 'all'}
                onClick={() => setLane('all')}
                className={cn(
                  'h-[26px] shrink-0 whitespace-nowrap rounded-md px-2 text-[12px] transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-primary/40',
                  lane === 'all' ? 'bg-primary/10 text-primary' : 'text-muted-foreground hover:bg-muted/40',
                )}
              >
                {t('webapi.activityAll')} {(counts?.total ?? 0)}
              </button>
              {LANE_ORDER.filter((order) => (counts?.by_lane[order] ?? 0) > 0).map((order) => (
                <button
                  key={order}
                  type="button"
                  aria-pressed={lane === order}
                  onClick={() => setLane(order)}
                  className={cn(
                    'h-[26px] shrink-0 whitespace-nowrap rounded-md px-2 text-[12px] transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-primary/40',
                    lane === order ? 'bg-primary/10 text-primary' : 'text-muted-foreground hover:bg-muted/40',
                  )}
                >
                  {laneLabel(order, t)} {counts?.by_lane[order] ?? 0}
                </button>
              ))}
            </div>
            <button
              type="button"
              onClick={() => { void loadFirstPage(true) }}
              disabled={refreshing || loading}
              aria-label={t('webapi.refresh')}
              title={t('webapi.refresh')}
              className="flex h-6 w-6 shrink-0 items-center justify-center rounded text-muted-foreground transition-colors hover:bg-muted/40 hover:text-foreground disabled:opacity-50"
            >
              {refreshing ? <Loader2 className="h-3.5 w-3.5 animate-spin" /> : <RefreshCw className="h-3.5 w-3.5" />}
            </button>
          </div>

          <div className="flex min-h-0 flex-1 flex-col overflow-hidden">
            {error && (
              <div role="alert" className="flex shrink-0 items-center gap-2 border-b border-border/60 px-3 py-2 text-[12px] text-destructive">
                <span className="min-w-0 truncate">{t('webapi.activityError')}</span>
                <button
                  type="button"
                  onClick={() => { void loadFirstPage(data.items.length === 0) }}
                  className="shrink-0 rounded border border-border/60 px-1.5 py-0.5 text-[11px] text-foreground hover:bg-muted/40"
                >
                  {t('webapi.activityRetry')}
                </button>
              </div>
            )}
            <div ref={scrollRef} className="min-h-0 flex-1 overflow-auto overscroll-contain" data-testid="activity-list">
              {loading && data.items.length === 0 ? (
                <div className="flex h-full items-center justify-center text-muted-foreground">
                  <Loader2 className="h-5 w-5 animate-spin" />
                </div>
              ) : lane === 'all' && approvals.length === 0 && groups.length === 0 ? (
                <div className="flex h-full items-center justify-center px-4 text-center text-sm text-muted-foreground">
                  {t('webapi.activityEmpty')}
                </div>
              ) : lane !== 'all' && visible.length === 0 ? (
                <div className="flex h-full items-center justify-center px-4 text-center text-sm text-muted-foreground">
                  {t('webapi.activityEmpty')}
                </div>
              ) : (
                <>
                  {/* 待审批置顶（只在“全部”筛选下显示）。 */}
                  {lane === 'all' && approvals.length > 0 && (
                    <div ref={pendingRef} className="flex shrink-0 flex-col" data-testid="activity-pending">
                      <div className="px-3 pt-3 pb-1 text-[11px] font-medium text-muted-foreground">
                        {t('webapi.activityPendingApprovals')} · {approvals.length}
                      </div>
                      {approvals.map((approval) => (
                        <PendingApprovalCard
                          key={approval.eventId}
                          approval={approval}
                          onResolve={resolveApproval}
                          busy={approvalBusy?.id === approval.id ? approvalBusy.action : null}
                        />
                      ))}
                    </div>
                  )}
                  {renderRows()}
                  {data.hasMore && (
                    <div className="flex justify-center px-3 py-3">
                      <button
                        type="button"
                        onClick={() => { void loadMore() }}
                        disabled={loadingMore}
                        className="h-7 rounded-md border border-border/60 px-3 text-[12px] text-muted-foreground hover:bg-muted/40 disabled:opacity-50"
                      >
                        {loadingMore ? <Loader2 className="h-3.5 w-3.5 animate-spin" /> : t('webapi.activityLoadMore')}
                      </button>
                    </div>
                  )}
                </>
              )}
            </div>
          </div>
        </div>

        <aside className="activity-detail-side workspace-card min-h-0 min-w-0 flex-col overflow-hidden" aria-label={t('webapi.execSelectEntry')}>
          {selected ? (
            <ActivityDetail
              item={selected}
              taskId={taskId}
              researchSessionId={researchSessionId}
              onViewEvidence={onViewEvidence}
              onViewFinding={onViewFinding}
              onViewReport={onViewReport}
              onViewOracle={onViewOracle}
              onOpenSession={onOpenSession}
            />
          ) : (
            <div className="flex flex-1 items-center justify-center px-4 text-center text-sm text-muted-foreground">{t('webapi.execSelectEntry')}</div>
          )}
        </aside>
      </div>

      {/* <880：点条目后详情从右侧滑出。 */}
      <Sheet open={narrow && sheetOpen} onOpenChange={setSheetOpen}>
        <SheetContent
          side="right"
          closeLabel={t('webapi.close')}
          aria-describedby={undefined}
          className="flex w-[min(560px,100vw)] flex-col gap-0 p-0"
        >
          <SheetTitle className="sr-only">{t('webapi.execSelectEntry')}</SheetTitle>
          {selected && (
            <ActivityDetail
              item={selected}
              taskId={taskId}
              researchSessionId={researchSessionId}
              onViewEvidence={onViewEvidence}
              onViewFinding={onViewFinding}
              onViewReport={onViewReport}
              onViewOracle={onViewOracle}
              onOpenSession={onOpenSession}
            />
          )}
        </SheetContent>
      </Sheet>
    </div>
  )
}

function ActivityDetail({
  item,
  taskId,
  researchSessionId,
  onViewEvidence,
  onViewFinding,
  onViewReport,
  onViewOracle,
  onOpenSession,
}: {
  item: WebApiActivityItem
  taskId: string
  researchSessionId: string
  onViewEvidence: Props['onViewEvidence']
  onViewFinding: Props['onViewFinding']
  onViewReport: Props['onViewReport']
  onViewOracle: Props['onViewOracle']
  onOpenSession: Props['onOpenSession']
}) {
  const { t } = useTranslation('chat')
  const { Icon, className: iconClass } = kindIcon(item)
  const tone = statusTone(item.kind, item.status)
  const severity = item.severity ? SEVERITY_STYLE[item.severity] : null
  const elapsed = item.ended_at ? formatElapsed(item.at, item.ended_at) : ''
  const refs = item.refs
  // 引用当前研究会话自身的条目（推理、事实、Oracle 提出/认领、研究会话结束）点了原地不动，
  // 不显示“打开会话”。子 Agent 条目（session 且已认领 Oracle，或 Oracle 事件出自子会话）
  // 不再尝试打开 Hub 未保存的子会话（必然 session not found），改为“查看探索方向”定位黑板
  // Oracle；其它按条目类型给明确文案。
  const showOpenSession = !!refs.session_id && refs.session_id !== researchSessionId
  const isSubagentSession = showOpenSession && refs.oracle_id !== '' && (item.kind === 'session' || item.kind === 'oracle')
  const hasRefs = refs.evidence_ids.length > 0 || !!refs.finding_id || !!refs.report_id || showOpenSession
  const refButton = 'h-7 rounded-md border border-border/60 px-2 text-[12px] text-foreground hover:bg-muted/40'

  return (
    <div className="flex min-h-0 flex-1 flex-col overflow-y-auto p-4" data-testid="activity-detail">
      <div className="flex items-start gap-2">
        <Icon className={cn('mt-1 h-4 w-4 shrink-0', iconClass)} aria-hidden="true" />
        <h3 className="min-w-0 flex-1 break-words text-[15px] font-semibold text-foreground">{item.title || '—'}</h3>
      </div>

      <div className="mt-2 flex flex-wrap items-center gap-1.5 text-[11px]">
        <span className="rounded bg-muted px-1.5 py-0.5 text-muted-foreground">{t(KIND_KEYS[item.kind] ?? KIND_KEYS.session)}</span>
        <span className={cn('rounded px-1.5 py-0.5', TONE_BADGE[tone])}>{statusLabel(item.status, t)}</span>
        <span className="rounded bg-muted px-1.5 py-0.5 text-muted-foreground">{laneLabel(item.lane, t)}</span>
        {severity && (
          <span className={cn('rounded px-1.5 py-0.5 font-medium', severity.className)}>{t(severity.labelKey)}</span>
        )}
        {item.oracle_number && <OracleNumber number={item.oracle_number} className="text-[11px] text-muted-foreground" />}
      </div>

      <div className="mt-2 flex flex-wrap items-center gap-x-2 text-[11px] text-muted-foreground">
        <span className="tabular-nums">{formatShortDateTime(item.at)}</span>
        {item.ended_at && (
          <>
            <span aria-hidden="true">→</span>
            <span className="tabular-nums">{formatShortDateTime(item.ended_at)}</span>
            {elapsed && <span>· {t('webapi.activityDuration', { time: elapsed })}</span>}
          </>
        )}
      </div>

      <div className="mt-3 min-w-0">
        {item.summary && (
          <p className="whitespace-pre-wrap break-words text-[13px] leading-6 text-foreground">{item.summary}</p>
        )}
        {item.summary_truncated && (
          <p className="mt-1 text-[11px] text-muted-foreground">{t('webapi.activityTruncated')}</p>
        )}
      </div>

      {hasRefs && (
        <div className="mt-4 flex flex-wrap items-center gap-1.5">
          {refs.evidence_ids.map((evidenceId, index) => (
            <button
              key={evidenceId}
              type="button"
              onClick={() => onViewEvidence(taskId, evidenceId)}
              className={refButton}
            >
              {t('webapi.activityEvidence', { n: index + 1 })}
            </button>
          ))}
          {refs.finding_id && (
            <button type="button" onClick={() => onViewFinding(refs.finding_id)} className={refButton}>
              {t('webapi.activityViewFinding')}
              {refs.finding_number ? ` ${refs.finding_number}` : ''}
            </button>
          )}
          {refs.report_id && (
            <button type="button" onClick={() => onViewReport(refs.report_id)} className={refButton}>
              {t('webapi.activityViewReport')}
            </button>
          )}
          {showOpenSession && !isSubagentSession && (
            <button type="button" onClick={() => onOpenSession(refs.session_id)} className={refButton}>
              {item.kind === 'verification'
                ? t('webapi.activityOpenVerificationSession')
                : item.kind === 'retest'
                  ? t('webapi.activityOpenRetestSession')
                  : item.kind === 'report'
                    ? t('webapi.activityOpenReportSession')
                    : t('webapi.activityOpenSession')}
            </button>
          )}
          {isSubagentSession && (
            <button type="button" onClick={() => onViewOracle(refs.oracle_id)} className={refButton}>
              {item.oracle_number
                ? t('webapi.activityOpenOracle', { number: item.oracle_number })
                : t('webapi.activityOpenOracleNoNumber')}
            </button>
          )}
        </div>
      )}
    </div>
  )
}