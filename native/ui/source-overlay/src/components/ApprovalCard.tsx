import { useEffect, useMemo, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { timestampDate } from '@bufbuild/protobuf/wkt'
import { Check, ChevronDown, ChevronUp, Clock3, ExternalLink, Loader2, MoreHorizontal, X } from 'lucide-react'
import {
  Button, Checkbox, DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuTrigger, Textarea,
} from '@cyber/ui'
import { cn } from '@cyber/theme'
import type { Review } from '../cyber-proto'
import type { WebApiApproval } from '../api'
import type { PendingItem } from './WebApiPendingApprovals'
import { approvalSessionType, useApprovalTaskInfo } from './ApprovalsShared'

// AP1 审批卡：待审批页、侧栏弹层、任务工作区共用。
// 数据来自 App 的 live guardrail Pending；record（审批记录）用于 resolve 带说明与“生成规则”。

export type ApprovalCardAction = 'approve' | 'reject' | 'approve_rule' | 'reject_rule'

/** 关键参数：HTTP 方法+URL，或命令原文（与 WebApiPendingApprovals 同约定）。 */
export function reviewSummary(review: Review): string {
  let value: unknown = ''
  try { value = JSON.parse(new TextDecoder().decode(review.call?.arguments?.data)) } catch {
    try { value = new TextDecoder().decode(review.call?.arguments?.data) } catch { value = '' }
  }
  const record = value && typeof value === 'object' && !Array.isArray(value) ? value as Record<string, unknown> : null
  if (record) {
    const commandKey = ['command', 'cmd', 'script'].find((key) => typeof record[key] === 'string')
    if (commandKey) return record[commandKey] as string
    if (typeof record.url === 'string') {
      const method = typeof record.method === 'string' ? record.method.toUpperCase() : ''
      return `${method ? `${method} ` : ''}${record.url}`
    }
    if (typeof record.path === 'string') return record.path
  }
  if (typeof value === 'string') return value
  return ''
}

function useRemainingTime(expiresAt: number | undefined, active: boolean): { text: string; urgent: boolean } {
  const [now, setNow] = useState(Date.now)
  useEffect(() => {
    if (!active || expiresAt === undefined) return
    const timer = window.setInterval(() => setNow(Date.now()), 1000)
    return () => window.clearInterval(timer)
  }, [expiresAt, active])
  return useMemo(() => {
    if (expiresAt === undefined) return { text: '', urgent: false }
    const remaining = Math.max(0, expiresAt - now)
    const minutes = Math.floor(remaining / 60_000)
    const seconds = Math.floor((remaining % 60_000) / 1000)
    return {
      text: minutes > 0 ? `${minutes}m ${String(seconds).padStart(2, '0')}s` : `${seconds}s`,
      urgent: remaining < 120_000,
    }
  }, [expiresAt, now])
}

interface Props {
  item: PendingItem
  /** 已落库的审批记录；未落库时只提供批准/拒绝（走旧 guardrail resolve）。 */
  record?: WebApiApproval
  variant?: 'full' | 'compact'
  /** 批准/拒绝（可带说明、可要求随后打开规则抽屉）；失败时抛错由卡内显示。 */
  onAction: (action: ApprovalCardAction, note?: string) => Promise<void>
  onOpenSession: () => void
}

export default function ApprovalCard({ item, record, variant = 'full', onAction, onOpenSession }: Props) {
  const { t } = useTranslation('chat')
  const { t: ta } = useTranslation('app')
  const compact = variant === 'compact'
  const [busy, setBusy] = useState<ApprovalCardAction | null>(null)
  const [error, setError] = useState('')
  const [rejectOpen, setRejectOpen] = useState(false)
  const [note, setNote] = useState('')
  const [addDenyRule, setAddDenyRule] = useState(false)
  const [expanded, setExpanded] = useState(false)
  const expiresAt = record?.expires_at
    ? new Date(record.expires_at).getTime()
    : item.review.expiresAt ? timestampDate(item.review.expiresAt).getTime() : undefined
  const remaining = useRemainingTime(expiresAt, busy === null)
  const summary = record?.summary || reviewSummary(item.review)
  const ruleName = record?.rule_name || ''
  const reason = record?.reason || item.review.decision?.reason || ''
  const tool = record?.tool || item.review.call?.name || ''
  const canRule = !!record
  const unavailable = item.unavailable
  const disabled = busy !== null || unavailable
  const longSummary = summary.length > 180 || summary.includes('\n')
  const taskInfos = useApprovalTaskInfo(record?.task_id ? [record.task_id] : [])
  const taskInfo = record?.task_id ? taskInfos[record.task_id] : undefined
  const displayName = taskInfo?.name || item.sessionName
  const sessionType = approvalSessionType(record, taskInfo, item.sessionId, t)

  const run = async (action: ApprovalCardAction, actionNote?: string) => {
    if (disabled) return
    setBusy(action)
    setError('')
    try {
      await onAction(action, actionNote)
      setRejectOpen(false)
      setNote('')
      setAddDenyRule(false)
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err))
    } finally {
      setBusy(null)
    }
  }

  const confirmReject = () => {
    void run(addDenyRule && canRule ? 'reject_rule' : 'reject', canRule ? note.trim() : undefined)
  }

  const rejectButton = (
    <Button
      type="button"
      variant="outline"
      size="sm"
      className={cn('gap-1 text-destructive hover:text-destructive', compact ? 'h-8 px-2.5 text-[12px]' : 'h-8 text-[12px]')}
      disabled={disabled}
      onClick={() => {
        if (compact || !canRule) { void run('reject'); return }
        setRejectOpen((current) => !current)
      }}
    >
      {busy === 'reject' || busy === 'reject_rule'
        ? <Loader2 className="h-3 w-3 animate-spin" aria-hidden />
        : <X className="h-3 w-3" aria-hidden />}
      {t('shell.approvalsRejectShort')}
    </Button>
  )

  return (
    <div className={cn(
      'min-w-0',
      compact ? 'px-3 py-3' : 'rounded-lg border border-border bg-card p-4',
    )}>
      {/* 第一行：工具 · 会话 · 剩余时间 */}
      <div className="flex min-w-0 flex-wrap items-center gap-x-2 gap-y-1">
        <span className="shrink-0 rounded bg-muted px-1.5 py-0.5 font-mono text-[11px] text-muted-foreground">{tool || '—'}</span>
        <button
          type="button"
          onClick={onOpenSession}
          title={t('shell.approvalsOpenSession')}
          className="flex min-w-0 max-w-full items-center gap-1 rounded text-[13px] font-medium text-foreground transition-colors hover:text-primary focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-primary/40"
        >
          <span className="truncate">{displayName}</span>
          <ExternalLink className="h-3 w-3 shrink-0 text-muted-foreground" aria-hidden />
        </button>
        {sessionType && <span className="shrink-0 text-[11px] text-muted-foreground">{sessionType}</span>}
        {remaining.text && (
          <span className={cn('ml-auto flex shrink-0 items-center gap-0.5 text-[11px] tabular', remaining.urgent ? 'text-warning' : 'text-muted-foreground')}>
            <Clock3 className="h-3 w-3" aria-hidden />
            {remaining.text}
          </span>
        )}
      </div>

      {/* 第二行：操作摘要 */}
      <p className={cn(
        'mt-1.5 break-all font-mono text-[13px] text-foreground',
        !compact && !expanded && 'line-clamp-4',
      )} title={summary}>
        {summary || '—'}
      </p>
      {!compact && longSummary && (
        <button
          type="button"
          className="mt-0.5 flex items-center gap-0.5 text-[11px] text-muted-foreground hover:text-foreground"
          onClick={() => setExpanded((current) => !current)}
        >
          {expanded ? <ChevronUp className="h-3 w-3" aria-hidden /> : <ChevronDown className="h-3 w-3" aria-hidden />}
          {t(expanded ? 'shell.approvalsCollapse' : 'shell.approvalsExpand')}
        </button>
      )}

      {/* 第三行：命中规则 / 原因 */}
      <p className="mt-1 break-all text-[12px] text-muted-foreground" title={ruleName || reason}>
        {ruleName ? t('shell.approvalsHit', { name: ruleName }) : reason}
      </p>

      {/* AP2：模型转人工时显示模型理由。 */}
      {record?.model && (
        <p className="mt-1 break-all text-[12px] text-muted-foreground">
          <span className="text-info">{t('shell.judgeModelLabel')}</span>
          {t('shell.judgeModelReason', { reason: record.model.reason || record.model.error || '—' })}
        </p>
      )}

      {unavailable && <p role="status" className="mt-1 text-[11px] text-warning">{ta('guardrailDisconnected')}</p>}
      {error && <p role="alert" className="mt-1 break-all text-[11px] text-destructive">{error}</p>}

      {/* 动作行 */}
      <div className={cn('mt-2 flex flex-wrap items-center justify-end gap-1.5', compact && 'justify-start')}>
        {rejectButton}
        <Button
          type="button"
          variant="outline"
          size="sm"
          className={cn('gap-1', compact ? 'h-8 px-2.5 text-[12px]' : 'h-8 text-[12px]')}
          disabled={disabled}
          onClick={() => { void run('approve') }}
        >
          {busy === 'approve' ? <Loader2 className="h-3 w-3 animate-spin" aria-hidden /> : <Check className="h-3 w-3" aria-hidden />}
          {t('shell.approvalsApprove')}
        </Button>
        {compact ? (
          canRule && (
            <DropdownMenu>
              <DropdownMenuTrigger asChild>
                <Button type="button" variant="ghost" size="icon-sm" aria-label={t('shell.approvalsMore')} disabled={disabled} className="text-muted-foreground">
                  <MoreHorizontal className="h-4 w-4" />
                </Button>
              </DropdownMenuTrigger>
              <DropdownMenuContent align="end">
                <DropdownMenuItem disabled={disabled} onSelect={() => { void run('approve_rule') }}>
                  {t('shell.approvalsApproveWithRule')}
                </DropdownMenuItem>
                <DropdownMenuItem disabled={disabled} onSelect={() => { void run('reject_rule') }}>
                  {t('shell.approvalsRejectWithRule')}
                </DropdownMenuItem>
              </DropdownMenuContent>
            </DropdownMenu>
          )
        ) : (
          canRule && (
            <Button
              type="button"
              size="sm"
              className="h-8 gap-1 text-[12px]"
              disabled={disabled}
              onClick={() => { void run('approve_rule') }}
            >
              {(busy === 'approve_rule' || busy === 'reject_rule') && <Loader2 className="h-3 w-3 animate-spin" aria-hidden />}
              {t('shell.approvalsApproveWithRule')}
            </Button>
          )
        )}
      </div>

      {/* 拒绝展开区（有审批记录时可带说明与拒绝规则） */}
      {rejectOpen && !compact && canRule && (
        <div className="mt-3 space-y-2 border-t border-border/70 pt-3">
          <Textarea
            value={note}
            onChange={(event) => setNote(event.target.value)}
            rows={3}
            maxLength={500}
            placeholder={t('shell.approvalsRejectReason')}
            aria-label={t('shell.approvalsRejectReason')}
            disabled={busy !== null}
          />
          <label className="flex items-center gap-1.5 text-[12px] text-muted-foreground">
            <Checkbox
              checked={addDenyRule}
              onCheckedChange={(checked) => setAddDenyRule(checked === true)}
              disabled={busy !== null}
            />
            {t('shell.approvalsAddDenyRule')}
          </label>
          <div className="flex items-center justify-end gap-1.5">
            <Button type="button" variant="outline" size="sm" className="h-8 text-[12px]" disabled={busy !== null} onClick={() => setRejectOpen(false)}>
              {t('shell.approvalsCancel')}
            </Button>
            <Button type="button" variant="destructive" size="sm" className="h-8 gap-1 text-[12px]" disabled={busy !== null} onClick={confirmReject}>
              {busy !== null && <Loader2 className="h-3 w-3 animate-spin" aria-hidden />}
              {t('shell.approvalsConfirmReject')}
            </Button>
          </div>
        </div>
      )}
    </div>
  )
}
