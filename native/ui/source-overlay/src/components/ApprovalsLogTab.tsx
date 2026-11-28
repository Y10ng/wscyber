import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { Check, Copy, ExternalLink, Loader2, RefreshCw, X } from 'lucide-react'
import {
  Button, EmptyState, Input, Select, SelectContent, SelectItem, SelectTrigger, SelectValue,
  Sheet, SheetContent, Spinner,
} from '@cyber/ui'
import { cn } from '@cyber/theme'
import { FilterPills, TableCard, type FilterPillItem } from './PageFrame'
import { DialogHeaderRow } from './ui-dialog'
import ApprovalRuleSheet from './ApprovalRuleSheet'
import { approvalToolShort, decidedByLabel, gateDecisionBy, GateStatusBadge, JudgeDecisionBadge, judgeStrictnessLabel } from './ApprovalsShared'
import { formatShortDateTimeSeconds } from '../lib/time'
import {
  APIError, getGateDecisionRuleDraft, listGateDecisions,
  type ApprovalRuleInput, type GateDecision,
} from '../api'

const PAGE_LIMIT = 50
const ALL_OPTION = '__all__'

type StatusFilter = '' | 'approved' | 'rejected' | 'rule_denied' | 'auto_rejected' | 'rule_allowed' | 'model_allowed' | 'model_denied' | 'expired' | 'pending'

const STATUS_ITEMS: { key: StatusFilter; labelKey: string }[] = [
  { key: '', labelKey: 'shell.approvalsLogFilterAll' },
  { key: 'approved', labelKey: 'shell.approvalsStatusApproved' },
  { key: 'rejected', labelKey: 'shell.approvalsStatusRejected' },
  { key: 'rule_denied', labelKey: 'shell.approvalsStatusRuleDenied' },
  { key: 'auto_rejected', labelKey: 'shell.approvalsStatusAutoRejected' },
  { key: 'rule_allowed', labelKey: 'shell.approvalsStatusRuleAllowed' },
  { key: 'model_allowed', labelKey: 'shell.approvalsStatusModelAllowed' },
  { key: 'model_denied', labelKey: 'shell.approvalsStatusModelDenied' },
  { key: 'expired', labelKey: 'shell.approvalsStatusExpired' },
  { key: 'pending', labelKey: 'shell.approvalsStatusPending' },
]

const TOOL_ITEMS = ['webapi_http', 'bash', 'write']

interface Props {
  webapiEnabled: boolean
  onOpenTask: (taskId: string) => void
  onOpenSession: (sessionId: string) => void
  onToast: (message: string) => void
}

function initialTaskID(): string {
  if (typeof window === 'undefined') return ''
  const params = new URLSearchParams(window.location.search)
  return params.get('task_id') || ''
}

function replaceTaskParam(taskID: string) {
  if (typeof window === 'undefined') return
  const url = new URL(window.location.href)
  if (taskID) url.searchParams.set('task_id', taskID)
  else url.searchParams.delete('task_id')
  window.history.replaceState({}, '', url)
}

// 审批记录：拦截记录表（含关联审批终态），游标分页 + 右侧详情抽屉。
export default function ApprovalsLogTab({ webapiEnabled, onOpenTask, onOpenSession, onToast }: Props) {
  const { t } = useTranslation('chat')
  const [status, setStatus] = useState<StatusFilter>('')
  const [tool, setTool] = useState('')
  const [searchInput, setSearchInput] = useState('')
  const [query, setQuery] = useState('')
  const [taskID, setTaskID] = useState(initialTaskID)
  const [items, setItems] = useState<GateDecision[]>([])
  const [hasMore, setHasMore] = useState(false)
  const [loading, setLoading] = useState(true)
  const [loadingMore, setLoadingMore] = useState(false)
  const [error, setError] = useState('')
  const [selected, setSelected] = useState<GateDecision | null>(null)
  const [copied, setCopied] = useState(false)
  const [draft, setDraft] = useState<ApprovalRuleInput | null>(null)
  const [ruleSheetOpen, setRuleSheetOpen] = useState(false)
  const [draftLoading, setDraftLoading] = useState<'allow' | 'deny' | null>(null)
  const [draftError, setDraftError] = useState('')
  const seq = useRef(0)
  const cursorRef = useRef<string | null>(null)

  useEffect(() => {
    const timer = window.setTimeout(() => setQuery(searchInput.trim()), 300)
    return () => window.clearTimeout(timer)
  }, [searchInput])

  const load = useCallback(async (opts: { reset: boolean }) => {
    if (!webapiEnabled) return
    const nextCursor = opts.reset ? undefined : cursorRef.current || undefined
    if (!opts.reset && !nextCursor) return
    const current = ++seq.current
    if (opts.reset) setLoading(true)
    else setLoadingMore(true)
    try {
      const data = await listGateDecisions({
        task_id: taskID || undefined,
        tool: tool || undefined,
        status: status || undefined,
        q: query || undefined,
        limit: PAGE_LIMIT,
        cursor: nextCursor,
      })
      if (current !== seq.current) return
      cursorRef.current = data.next_cursor
      setHasMore(data.has_more)
      setItems((prev) => (opts.reset ? data.items : [...prev, ...data.items]))
      setError('')
    } catch (err) {
      if (current !== seq.current) return
      setError(err instanceof Error ? err.message : String(err))
    } finally {
      if (current === seq.current) {
        setLoading(false)
        setLoadingMore(false)
      }
    }
  }, [webapiEnabled, taskID, tool, status, query])

  useEffect(() => {
    if (!webapiEnabled) { setLoading(false); return }
    cursorRef.current = null
    setSelected(null)
    void load({ reset: true })
  }, [load, webapiEnabled])

  const refresh = () => {
    cursorRef.current = null
    setSelected(null)
    void load({ reset: true })
  }

  const clearTask = () => {
    setTaskID('')
    replaceTaskParam('')
  }

  const statusItems: FilterPillItem<StatusFilter>[] = STATUS_ITEMS.map((item) => ({
    key: item.key,
    label: t(item.labelKey),
  }))
  const filtered = status !== '' || tool !== '' || taskID !== '' || query !== ''

  const openDetail = (item: GateDecision) => {
    setSelected(item)
    setCopied(false)
    setDraftError('')
    setDraft(null)
  }

  const copySummary = async () => {
    if (!selected) return
    try {
      await navigator.clipboard.writeText(selected.summary)
      setCopied(true)
      window.setTimeout(() => setCopied(false), 1500)
    } catch {
      /* 剪贴板不可用时保持原样 */
    }
  }

  const makeRule = async (action: 'allow' | 'deny') => {
    if (!selected || draftLoading) return
    setDraftLoading(action)
    setDraftError('')
    try {
      setDraft(await getGateDecisionRuleDraft(selected.id, action))
      setRuleSheetOpen(true)
    } catch (err) {
      if (err instanceof APIError && err.status === 422) setDraftError(t('shell.approvalsDraftMissing'))
      else setDraftError(err instanceof Error ? err.message : String(err))
    } finally {
      setDraftLoading(null)
    }
  }

  const rowBasis = (item: GateDecision) => item.rule_name || item.reason || '—'
  const taskShort = taskID ? taskID.slice(0, 8) : ''
  const selectedDecisionBy = selected ? gateDecisionBy(selected, t) : ''
  const selectedTrigger = selected
    ? (selected.decided_by === 'model' && (selected.status === 'approved' || selected.status === 'rejected')
        ? t('shell.judgeTriggerModel')
        : decidedByLabel(selected.decided_by, t))
    : ''

  return (
    <div className="space-y-3">
      {/* 筛选行：结果胶囊 + 工具 + 搜索；任务筛选来自 URL。 */}
      <div className="flex flex-wrap items-center gap-3">
        <FilterPills items={statusItems} value={status} onChange={setStatus} />
        <Select value={tool || ALL_OPTION} onValueChange={(value) => setTool(value === ALL_OPTION ? '' : value)}>
          <SelectTrigger aria-label={t('shell.approvalsLogColTool')} className="h-9 w-[130px] shrink-0 bg-card">
            <SelectValue />
          </SelectTrigger>
          <SelectContent>
            <SelectItem value={ALL_OPTION}>{t('shell.approvalsToolAll')}</SelectItem>
            <SelectItem value="webapi_http">{t('shell.approvalsToolHttp')}</SelectItem>
            <SelectItem value="bash">{t('shell.approvalsToolCommand')}</SelectItem>
            <SelectItem value="write">{t('shell.approvalsToolWrite')}</SelectItem>
          </SelectContent>
        </Select>
        {taskID && (
          <span className="inline-flex items-center gap-1 rounded-full border border-border bg-card px-2.5 py-1 text-[12px] text-muted-foreground">
            {t('shell.approvalsLogTaskTag', { id: taskShort })}
            <button
              type="button"
              onClick={clearTask}
              aria-label={t('shell.approvalsLogClearTask')}
              title={t('shell.approvalsLogClearTask')}
              className="rounded text-muted-foreground hover:text-foreground"
            >
              <X className="h-3 w-3" />
            </button>
          </span>
        )}
        <div className="flex w-full flex-wrap items-center gap-2 sm:ml-auto sm:w-auto">
          <Input
            value={searchInput}
            onChange={(event) => setSearchInput(event.target.value)}
            placeholder={t('shell.approvalsLogSearch')}
            aria-label={t('shell.approvalsLogSearch')}
            className="h-9 min-w-0 flex-1 bg-card sm:w-[200px] sm:flex-none"
          />
          <Button type="button" variant="outline" size="sm" className="h-9 shrink-0" onClick={refresh} disabled={loading}>
            <RefreshCw className={cn('mr-1.5 h-3.5 w-3.5', loading && 'animate-spin')} />
            {t('shell.refresh')}
          </Button>
        </div>
      </div>

      {error && <p role="status" className="text-[12px] text-warning">{t('shell.loadFailed')}：{error}</p>}

      <TableCard
        footer={(
          <>
            <span className="text-[12px] text-muted-foreground">{t('shell.approvalsLogShown', { count: items.length })}</span>
            {hasMore && (
              <Button type="button" variant="outline" size="sm" className="ml-auto h-8" disabled={loadingMore} onClick={() => void load({ reset: false })}>
                {loadingMore && <Loader2 className="mr-1.5 h-3.5 w-3.5 animate-spin" />}
                {t('shell.loadMore')}
              </Button>
            )}
          </>
        )}
      >
        {loading ? (
          <div className="flex h-40 items-center justify-center gap-2 text-[13px] text-muted-foreground">
            <Spinner className="h-5 w-5" />
            {t('shell.loading')}
          </div>
        ) : items.length === 0 ? (
          <EmptyState title={filtered ? t('shell.approvalsLogFilterEmpty') : t('shell.approvalsLogEmpty')} />
        ) : (
          <>
            {/* <640：卡片行 */}
            <div className="divide-y divide-border/70 sm:hidden">
              {items.map((item) => (
                <button
                  key={item.id}
                  type="button"
                  onClick={() => openDetail(item)}
                  className="flex w-full min-w-0 flex-col gap-1 px-3 py-2.5 text-left transition-colors hover:bg-muted/40"
                >
                  <span className="flex min-w-0 items-center gap-1.5">
                    <span className="shrink-0 rounded bg-muted px-1.5 py-0.5 font-mono text-[11px] text-muted-foreground" title={item.tool}>{approvalToolShort(item.tool, t)}</span>
                    <GateStatusBadge status={item.status} />
                    <span className="shrink-0 text-[11px] text-muted-foreground">{gateDecisionBy(item, t)}</span>
                    <span className="ml-auto shrink-0 font-mono text-[11px] tabular text-muted-foreground">{formatShortDateTimeSeconds(item.created_at) || '—'}</span>
                  </span>
                  <span className="block break-all font-mono text-[11px] text-foreground">{item.summary || '—'}</span>
                  <span className="block truncate text-[11px] text-muted-foreground">{rowBasis(item)}</span>
                </button>
              ))}
            </div>

            {/* ≥640：表格；768–1023 隐藏决定方 */}
            <div className="hidden overflow-x-auto sm:block">
              <table className="w-full min-w-[960px] table-fixed border-collapse text-[13px] min-[1440px]:min-w-0">
                <colgroup>
                  <col className="w-[132px]" />
                  <col className="w-[72px]" />
                  <col />
                  <col className="w-[110px]" />
                  <col className="hidden w-[96px] min-[1024px]:table-cell" />
                  <col className="w-[220px]" />
                </colgroup>
                <thead>
                  <tr className="ws-table-head h-10 border-b border-border text-[12px] font-medium text-muted-foreground">
                    <th className="whitespace-nowrap px-3 text-left font-medium">{t('shell.approvalsLogColTime')}</th>
                    <th className="whitespace-nowrap px-3 text-left font-medium">{t('shell.approvalsLogColTool')}</th>
                    <th className="whitespace-nowrap px-3 text-left font-medium">{t('shell.approvalsLogColSummary')}</th>
                    <th className="whitespace-nowrap px-3 text-left font-medium">{t('shell.approvalsLogColResult')}</th>
                    <th className="hidden whitespace-nowrap px-3 text-left font-medium min-[1024px]:table-cell">{t('shell.approvalsLogColDecidedBy')}</th>
                    <th className="whitespace-nowrap px-3 text-left font-medium">{t('shell.approvalsLogColBasis')}</th>
                  </tr>
                </thead>
                <tbody>
                  {items.map((item) => (
                    <tr
                      key={item.id}
                      className="cursor-pointer border-b border-border/70 transition-colors hover:bg-muted/40"
                      onClick={() => openDetail(item)}
                    >
                      <td className="whitespace-nowrap px-3 py-2.5 font-mono text-[12px] tabular text-muted-foreground">
                        {formatShortDateTimeSeconds(item.created_at) || '—'}
                      </td>
                      <td className="whitespace-nowrap px-3 py-2.5">
                        <span className="rounded bg-muted px-1.5 py-0.5 font-mono text-[11px] text-muted-foreground" title={item.tool}>{approvalToolShort(item.tool, t)}</span>
                      </td>
                      <td className="min-w-0 px-3 py-2.5">
                        <span className="block truncate font-mono text-[12px] text-foreground" title={item.summary}>{item.summary || '—'}</span>
                      </td>
                      <td className="px-3 py-2.5"><GateStatusBadge status={item.status} /></td>
                      <td className="hidden px-3 py-2.5 text-[12px] text-secondary-foreground min-[1024px]:table-cell">
                        {gateDecisionBy(item, t)}
                      </td>
                      <td className="min-w-0 px-3 py-2.5">
                        <span className="block truncate text-[12px] text-secondary-foreground" title={rowBasis(item)}>{rowBasis(item)}</span>
                      </td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          </>
        )}
      </TableCard>

      {/* 详情抽屉 */}
      <Sheet open={selected !== null} onOpenChange={(next) => { if (!next) setSelected(null) }}>
        <SheetContent side="right" closeLabel={t('webapi.close')} aria-describedby={undefined} className="flex w-[min(560px,100vw)] max-w-none flex-col gap-0 p-0">
          <DialogHeaderRow title={t('shell.approvalsTabLog')} />
          {selected && (
            <>
              <div className="min-h-0 flex-1 space-y-4 overflow-auto px-5 py-4">
                <div className="space-y-1.5">
                  <div className="flex items-center justify-between gap-2">
                    <span className="text-[12px] font-medium text-muted-foreground">{t('shell.approvalsLogSummary')}</span>
                    <Button type="button" variant="ghost" size="xs" className="h-7 gap-1 px-1.5 text-[11px] text-muted-foreground" onClick={() => { void copySummary() }}>
                      {copied ? <Check className="h-3 w-3" /> : <Copy className="h-3 w-3" />}
                      {t(copied ? 'shell.approvalsLogCopied' : 'shell.approvalsLogCopy')}
                    </Button>
                  </div>
                  <pre className="select-text whitespace-pre-wrap break-all rounded-md border border-border/60 bg-[var(--bg-code-light)] px-2 py-1.5 font-mono text-[13px] leading-[1.5] text-foreground">
                    {selected.summary || '—'}
                  </pre>
                </div>

                <dl className="grid grid-cols-[88px_minmax(0,1fr)] gap-x-2 gap-y-1.5 text-[12px]">
                  <dt className="text-muted-foreground">{t('shell.approvalsLogTask')}</dt>
                  <dd className="min-w-0">
                    {selected.task_id ? (
                      <button type="button" className="flex max-w-full items-center gap-1 rounded text-foreground hover:text-primary" onClick={() => onOpenTask(selected.task_id)}>
                        <span className="truncate font-mono text-[11px]" title={selected.task_id}>{selected.task_id}</span>
                        <ExternalLink className="h-3 w-3 shrink-0 text-muted-foreground" />
                      </button>
                    ) : <span className="text-muted-foreground">—</span>}
                  </dd>
                  <dt className="text-muted-foreground">{t('shell.approvalsLogSession')}</dt>
                  <dd className="min-w-0">
                    {selected.session_id ? (
                      <button type="button" className="flex max-w-full items-center gap-1 rounded text-foreground hover:text-primary" onClick={() => onOpenSession(selected.session_id)}>
                        <span className="truncate font-mono text-[11px]" title={selected.session_id}>{selected.session_id}</span>
                        <ExternalLink className="h-3 w-3 shrink-0 text-muted-foreground" />
                      </button>
                    ) : <span className="text-muted-foreground">—</span>}
                  </dd>
                  <dt className="text-muted-foreground">{t('shell.approvalsLogTool')}</dt>
                  <dd className="min-w-0"><span className="font-mono text-[11px] text-foreground">{selected.tool || '—'}</span></dd>
                  <dt className="text-muted-foreground">{t('shell.approvalsLogTime')}</dt>
                  <dd className="min-w-0 text-foreground">{formatShortDateTimeSeconds(selected.created_at) || '—'}</dd>
                  <dt className="text-muted-foreground">{t('shell.approvalsLogExpires')}</dt>
                  <dd className="min-w-0 text-foreground">{selected.approval ? formatShortDateTimeSeconds(selected.approval.expires_at) || '—' : '—'}</dd>
                  <dt className="text-muted-foreground">{t('shell.approvalsLogDecided')}</dt>
                  <dd className="min-w-0 text-foreground">{formatShortDateTimeSeconds(selected.approval?.decided_at) || '—'}</dd>
                  <dt className="text-muted-foreground">{t('shell.approvalsLogDecidedBy')}</dt>
                  <dd className="min-w-0 text-foreground">{selectedDecisionBy}</dd>
                  {selectedTrigger !== selectedDecisionBy && (
                    <>
                      <dt className="text-muted-foreground">{t('shell.approvalsLogTrigger')}</dt>
                      <dd className="min-w-0 text-secondary-foreground">{selectedTrigger}</dd>
                    </>
                  )}
                  {selected.approval?.status_reason && (
                    <>
                      <dt className="text-muted-foreground">{t('shell.approvalsLogStatusReason')}</dt>
                      <dd className="min-w-0 break-words text-secondary-foreground">{selected.approval.status_reason}</dd>
                    </>
                  )}
                </dl>

                <div className="space-y-1.5">
                  <div className="text-[12px] font-medium text-muted-foreground">{t('shell.approvalsLogBasis')}</div>
                  <p className="break-words text-[13px] text-foreground">{selected.rule_name || selected.reason || '—'}</p>
                  {selected.rule_name && selected.reason && selected.reason !== selected.rule_name && (
                    <p className="break-words text-[12px] text-secondary-foreground">{selected.reason}</p>
                  )}
                  {selected.would_be && (
                    <p className="break-words text-[12px] text-warning">{t('shell.approvalsLogWouldBe', { text: selected.would_be })}</p>
                  )}
                </div>

                {selected.model && (
                  <div className="space-y-1.5">
                    <div className="text-[12px] font-medium text-muted-foreground">{t('shell.judgeModelSection')}</div>
                    <div className="flex flex-wrap items-center gap-2">
                      <JudgeDecisionBadge decision={selected.model.decision} error={selected.model.error || undefined} />
                      <span className="min-w-0 break-words text-[13px] text-foreground">{selected.model.reason || '—'}</span>
                    </div>
                    <p className="text-[11px] text-muted-foreground">
                      {t('shell.judgeModelMeta', {
                        provider: selected.model.provider,
                        model: selected.model.model,
                        strictness: judgeStrictnessLabel(selected.model.strictness, t),
                        latency: selected.model.latency_ms,
                      })}
                      {selected.model.cached ? ` · ${t('shell.judgeModelCached')}` : ''}
                    </p>
                    {selected.model.error && (
                      <p className="break-words text-[12px] text-destructive">{t('shell.judgeModelError', { error: selected.model.error })}</p>
                    )}
                  </div>
                )}

                {selected.note && (
                  <div className="space-y-1">
                    <div className="text-[12px] font-medium text-muted-foreground">{t('shell.approvalsLogNote')}</div>
                    <p className="whitespace-pre-wrap break-words text-[13px] text-foreground">{selected.note}</p>
                  </div>
                )}

                {draftError && <p role="alert" className="text-[12px] text-destructive">{draftError}</p>}
              </div>

              <div className="flex shrink-0 flex-wrap items-center justify-end gap-2 border-t border-border px-5 py-3">
                <Button type="button" variant="outline" size="sm" className="h-9" onClick={() => onOpenSession(selected.session_id)} disabled={!selected.session_id}>
                  <ExternalLink className="mr-1.5 h-3.5 w-3.5" />
                  {t('shell.approvalsLogOpenSession')}
                </Button>
                <Button type="button" variant="outline" size="sm" className="h-9" disabled={draftLoading !== null} onClick={() => { void makeRule('deny') }}>
                  {(draftLoading === 'deny' || draftLoading === 'allow') && <Loader2 className="mr-1.5 h-3.5 w-3.5 animate-spin" />}
                  {t('shell.approvalsLogMakeDenyRule')}
                </Button>
                <Button type="button" size="sm" className="h-9" disabled={draftLoading !== null} onClick={() => { void makeRule('allow') }}>
                  {draftLoading === 'allow' && <Loader2 className="mr-1.5 h-3.5 w-3.5 animate-spin" />}
                  {t('shell.approvalsLogMakeAllowRule')}
                </Button>
              </div>
            </>
          )}
        </SheetContent>
      </Sheet>

      <ApprovalRuleSheet
        open={ruleSheetOpen}
        onOpenChange={setRuleSheetOpen}
        draft={draft}
        onSaved={() => onToast(t('shell.approvalsRuleSaved'))}
      />
    </div>
  )
}
