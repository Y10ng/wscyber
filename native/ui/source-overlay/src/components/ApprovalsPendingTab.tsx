import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { ShieldCheck } from 'lucide-react'
import { Button, EmptyState, Spinner } from '@cyber/ui'
import ApprovalCard, { type ApprovalCardAction } from './ApprovalCard'
import ApprovalRuleSheet from './ApprovalRuleSheet'
import type { PendingItem } from './WebApiPendingApprovals'
import {
  APIError, getApprovalRuleDraft, listWebApiApprovals, resolveApproval,
  type ApprovalRuleInput, type WebApiApproval,
} from '../api'

interface Props {
  items: PendingItem[]
  /** 记录还没落库（或未匹配）时的旧 guardrail resolve（无说明）。 */
  onResolvePending: (item: PendingItem, approve: boolean) => Promise<void>
  onOpenSession: (sessionId: string) => void
  onViewRules: () => void
  onToast: (message: string) => void
}

const POLL_MS = 10_000

// 待审批页：live pending 卡片 + 审批记录（取 resolve id 与草稿）。
// 对不上的 live 项只给批准/拒绝；处理过的先本地隐藏，等 live 事件收敛。
export default function ApprovalsPendingTab({ items, onResolvePending, onOpenSession, onViewRules, onToast }: Props) {
  const { t } = useTranslation('chat')
  const [records, setRecords] = useState<Record<string, WebApiApproval>>({})
  const [resolved, setResolved] = useState<Set<string>>(new Set())
  const [loadingRecords, setLoadingRecords] = useState(true)
  const [recordError, setRecordError] = useState('')
  const [sheetOpen, setSheetOpen] = useState(false)
  const [sheetDraft, setSheetDraft] = useState<ApprovalRuleInput | null>(null)
  const mounted = useRef(true)

  useEffect(() => () => { mounted.current = false }, [])

  const refreshRecords = useCallback(async () => {
    try {
      const data = await listWebApiApprovals({ status: 'pending', limit: 200 })
      if (!mounted.current) return
      const next: Record<string, WebApiApproval> = {}
      for (const record of data.items) {
        if (record.operation_id) next[record.operation_id] = record
      }
      setRecords(next)
      setRecordError('')
    } catch (err) {
      if (mounted.current) setRecordError(err instanceof Error ? err.message : String(err))
    } finally {
      if (mounted.current) setLoadingRecords(false)
    }
  }, [])

  useEffect(() => {
    void refreshRecords()
    const timer = window.setInterval(() => { void refreshRecords() }, POLL_MS)
    return () => window.clearInterval(timer)
  }, [refreshRecords])

  // 处理完成的条目本地立即隐藏；live 列表收敛后自然消失。
  const visible = useMemo(() => items.filter((item) => {
    const operationId = item.review.operation?.operationId || ''
    return !operationId || !resolved.has(operationId)
  }), [items, resolved])

  const actionFor = (item: PendingItem) => async (action: ApprovalCardAction, note?: string) => {
    const operationId = item.review.operation?.operationId || ''
    const record = records[operationId]
    const approve = action === 'approve' || action === 'approve_rule'
    if (!record) {
      if (action === 'approve_rule' || action === 'reject_rule') {
        throw new Error(t('shell.approvalsDraftMissing'))
      }
      await onResolvePending(item, approve)
      if (operationId) setResolved((current) => new Set(current).add(operationId))
      return
    }
    await resolveApproval(record.id, approve, note)
    if (operationId) setResolved((current) => new Set(current).add(operationId))
    void refreshRecords()
    if (action === 'approve_rule' || action === 'reject_rule') {
      try {
        const draft = await getApprovalRuleDraft(record.id, approve ? 'allow' : 'deny')
        setSheetDraft(draft)
        setSheetOpen(true)
      } catch (err) {
        if (err instanceof APIError && err.status === 422) onToast(t('shell.approvalsDraftMissing'))
        else onToast(err instanceof Error ? err.message : String(err))
      }
    }
  }

  if (items.length === 0) {
    return (
      <EmptyState
        icon={ShieldCheck}
        title={t('shell.approvalsPendingEmpty')}
        description={t('shell.approvalsPendingEmptyHint')}
        action={<Button type="button" variant="outline" size="sm" className="h-9" onClick={onViewRules}>{t('shell.approvalsViewRules')}</Button>}
      />
    )
  }

  return (
    <div className="space-y-3">
      {recordError && <p role="status" className="text-[12px] text-warning">{t('shell.loadFailed')}：{recordError}</p>}
      {loadingRecords && visible.length > 0 && (
        <div className="flex items-center gap-2 text-[12px] text-muted-foreground">
          <Spinner className="h-4 w-4" />
          {t('shell.loading')}
        </div>
      )}
      {visible.map((item) => {
        const operationId = item.review.operation?.operationId || ''
        return (
          <ApprovalCard
            key={`${item.sessionId}:${operationId}`}
            item={item}
            record={records[operationId]}
            onAction={actionFor(item)}
            onOpenSession={() => onOpenSession(item.sessionId)}
          />
        )
      })}
      <ApprovalRuleSheet
        open={sheetOpen}
        onOpenChange={setSheetOpen}
        draft={sheetDraft}
        onSaved={() => onToast(t('shell.approvalsRuleSaved'))}
      />
    </div>
  )
}
