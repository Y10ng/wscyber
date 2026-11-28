import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { ChevronRight, ShieldAlert } from 'lucide-react'
import { Button, Popover, PopoverContent, PopoverTrigger } from '@cyber/ui'
import type { Review } from '../cyber-proto'
import ApprovalCard, { type ApprovalCardAction } from './ApprovalCard'
import ApprovalRuleSheet from './ApprovalRuleSheet'
import {
  APIError, getApprovalRuleDraft, listWebApiApprovals, resolveApproval,
  type ApprovalRuleInput, type WebApiApproval,
} from '../api'

// B1 顶栏「待审批 N」：替换原生 GuardrailToggle（JEV 全局开关，与本平台
// 任务策略无关、会误导）。N=0 不渲染；N>0 琥珀色。列表数据由 App 的
// useGuardrailReviews 聚合（bySession + unavailable），本组件只做展示与
// 批准/拒绝转发，不自行发请求取 live 列表；审批记录仅用于取 id 与规则草稿。

export interface PendingItem {
  sessionId: string
  review: Review
  sessionName: string
  unavailable: boolean
}

interface Props {
  items: PendingItem[]
  onResolve: (item: PendingItem, approve: boolean) => Promise<void>
  onViewSession: (sessionId: string) => void
  /** 外部（总览待审批卡）一次性请求打开 Popover；消费后由上层清空。 */
  openRequested?: boolean
  onOpenRequestedConsumed?: () => void
  /** 跳到审批页（弹层底部链接）。 */
  onOpenPage?: () => void
}

// 顶栏按钮：琥珀色「盾牌 + 待审批 N」。N=0 不渲染。Popover 列出全部待审批，
// 每条可批准/拒绝或跳到该会话；不可用时（连接断开）显示提示、按钮禁用。
export function PendingApprovalsButton({ items, onResolve, onViewSession, openRequested, onOpenRequestedConsumed, onOpenPage }: Props) {
  const { t } = useTranslation('chat')
  const [open, setOpen] = useState(false)
  const [records, setRecords] = useState<Record<string, WebApiApproval>>({})
  const [resolved, setResolved] = useState<Set<string>>(new Set())
  const [sheetOpen, setSheetOpen] = useState(false)
  const [sheetDraft, setSheetDraft] = useState<ApprovalRuleInput | null>(null)
  const mounted = useRef(true)
  // 外部一次性请求：有可审批项时展开 Popover；无项也消费请求，避免后续误开。
  useEffect(() => {
    if (!openRequested) return
    if (items.length > 0) setOpen(true)
    onOpenRequestedConsumed?.()
  }, [openRequested, items.length, onOpenRequestedConsumed])
  useEffect(() => () => { mounted.current = false }, [])

  const loadRecords = useCallback(async () => {
    if (items.length === 0) return
    try {
      const data = await listWebApiApprovals({ status: 'pending', limit: 200 })
      if (!mounted.current) return
      const next: Record<string, WebApiApproval> = {}
      for (const record of data.items) {
        if (record.operation_id) next[record.operation_id] = record
      }
      setRecords(next)
    } catch {
      /* 取不到记录时仍可批准/拒绝（无说明），不阻塞展示 */
    }
  }, [items.length])

  useEffect(() => {
    void loadRecords()
    const timer = window.setInterval(() => { void loadRecords() }, 10_000)
    return () => window.clearInterval(timer)
  }, [loadRecords])

  const count = items.length
  const visible = useMemo(() => items.filter((item) => {
    const operationId = item.review.operation?.operationId || ''
    return !operationId || !resolved.has(operationId)
  }), [items, resolved])

  if (count === 0) return null

  const actionFor = (item: PendingItem) => async (action: ApprovalCardAction, note?: string) => {
    const operationId = item.review.operation?.operationId || ''
    const record = records[operationId]
    const approve = action === 'approve' || action === 'approve_rule'
    if (!record) {
      if (action === 'approve_rule' || action === 'reject_rule') throw new Error(t('shell.approvalsDraftMissing'))
      await onResolve(item, approve)
      if (operationId) setResolved((current) => new Set(current).add(operationId))
      return
    }
    await resolveApproval(record.id, approve, note)
    if (operationId) setResolved((current) => new Set(current).add(operationId))
    void loadRecords()
    if (action === 'approve_rule' || action === 'reject_rule') {
      try {
        setSheetDraft(await getApprovalRuleDraft(record.id, approve ? 'allow' : 'deny'))
        setSheetOpen(true)
      } catch (err) {
        if (!(err instanceof APIError && err.status === 422)) throw err
        throw new Error(t('shell.approvalsDraftMissing'))
      }
    }
  }

  return (
    <>
      <Popover open={open} onOpenChange={setOpen}>
        <PopoverTrigger asChild>
          <Button
            type="button"
            variant="soft"
            size="xs"
            aria-label={t('webapi.pendingApprovalsControl', { count })}
            data-pending-approvals={count}
            className="h-auto w-full justify-between gap-2 rounded-md border px-2.5 py-2 text-[12px] font-semibold"
            style={{
              background: 'var(--sev-high-bg)',
              color: 'var(--sev-high-text)',
              borderColor: 'var(--sev-high-border)',
            }}
          >
            <span className="flex min-w-0 items-center gap-2">
              <ShieldAlert className="h-4 w-4 shrink-0" aria-hidden="true" />
              <span className="truncate">{t('shell.pendingApprovalsCard')}</span>
            </span>
            <span className="shrink-0 rounded bg-orange-600 px-1.5 py-0.5 text-[10.5px] font-semibold tabular text-white">
              {count}
            </span>
          </Button>
        </PopoverTrigger>
        <PopoverContent align="end" className="w-[min(22.5rem,calc(100vw-2rem))] rounded-lg border border-border p-0 shadow-md">
          <div className="border-b border-border px-3 py-2.5 text-[14px] font-semibold text-foreground">
            {t('webapi.pendingApprovalsTitle', { count })}
          </div>
          <div className="max-h-[60vh] divide-y divide-border overflow-y-auto">
            {visible.map((item) => {
              const operationId = item.review.operation?.operationId || ''
              return (
                <ApprovalCard
                  key={`${item.sessionId}:${operationId}`}
                  item={item}
                  record={records[operationId]}
                  variant="compact"
                  onAction={actionFor(item)}
                  onOpenSession={() => { setOpen(false); onViewSession(item.sessionId) }}
                />
              )
            })}
          </div>
          {onOpenPage && (
            <button
              type="button"
              onClick={() => { setOpen(false); onOpenPage() }}
              className="flex w-full items-center justify-end gap-0.5 border-t border-border px-3 py-2 text-[11px] text-muted-foreground transition-colors hover:bg-muted/40 hover:text-foreground focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-primary/40"
            >
              {t('shell.approvalsOpenPage')}
              <ChevronRight className="h-3 w-3" aria-hidden="true" />
            </button>
          )}
        </PopoverContent>
      </Popover>
      <ApprovalRuleSheet
        open={sheetOpen}
        onOpenChange={setSheetOpen}
        draft={sheetDraft}
        onSaved={() => { /* 侧栏不展示规则表；规则页重新加载即可 */ }}
      />
    </>
  )
}

// 会话名解析：App 传入已解析好的名称（会话标题或业务徽标），此处只做展示。
