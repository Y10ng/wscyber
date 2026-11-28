import { useEffect, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { cn } from '@cyber/theme'
import { formatShortDateTime } from '../lib/time'
import { getWebApiTask, getJudgeSettings, type JudgeSettings } from '../api'
import { cachedWebApiBadgeLabel } from './SessionList'
import type {
  ApprovalRule, ApprovalRuleAction, ApprovalRuleTool, GateDecisionStatus, GateTestOutcome,
} from '../api'

// AP1 审批中心共用的徽标、文案映射与规则条件摘要。

export const RULE_TOOL_KEYS: Record<ApprovalRuleTool, string> = {
  http: 'shell.approvalsToolHttp',
  command: 'shell.approvalsToolCommand',
  write: 'shell.approvalsToolWrite',
}

const TOOL_SHORT_KEYS: Record<string, string> = {
  webapi_http: 'shell.approvalsToolShortHttp',
  bash: 'shell.approvalsToolShortCommand',
  write: 'shell.approvalsToolShortWrite',
}

/** 审批相关界面用的工具短标签（HTTP/终端/写入）；未知工具原样显示。 */
export function approvalToolShort(tool: string, t: (key: string) => string): string {
  const key = TOOL_SHORT_KEYS[tool]
  return key ? t(key) : (tool || '—')
}

/** 当前审批判断模型设置（面板打开时取一次）；失败回退 null（视为未就绪）。 */
export function useJudgeSettings(active: boolean): JudgeSettings | null {
  const [settings, setSettings] = useState<JudgeSettings | null>(null)
  useEffect(() => {
    if (!active) return
    let cancelled = false
    getJudgeSettings()
      .then((value) => { if (!cancelled) setSettings(value) })
      .catch(() => { if (!cancelled) setSettings(null) })
    return () => { cancelled = true }
  }, [active])
  return settings
}

/** 任务名缓存：待审批卡第一行显示任务目标首行（审批记录只有 task_id）。 */export interface ApprovalTaskInfo {
  name: string
  initialSessionId: string
}

const taskInfoCache = new Map<string, ApprovalTaskInfo | null>()
const taskInfoInflight = new Map<string, Promise<ApprovalTaskInfo | null>>()

function firstLine(text: string | undefined | null): string {
  if (!text) return ''
  return text.split('\n').map((part) => part.trim()).find(Boolean) || ''
}

function loadTaskInfo(id: string): Promise<ApprovalTaskInfo | null> {
  if (taskInfoCache.has(id)) return Promise.resolve(taskInfoCache.get(id) ?? null)
  const existing = taskInfoInflight.get(id)
  if (existing) return existing
  const promise = getWebApiTask(id)
    .then((task) => ({
      name: firstLine(task.objective) || firstLine(task.known_info) || task.id,
      initialSessionId: task.initial_session_id || '',
    }))
    .catch(() => null)
    .then((value) => {
      taskInfoCache.set(id, value)
      taskInfoInflight.delete(id)
      return value
    })
  taskInfoInflight.set(id, promise)
  return promise
}

/** 按 task_id 取任务名（模块级缓存，失败回退空）。 */
export function useApprovalTaskInfo(taskIds: string[]): Record<string, ApprovalTaskInfo> {
  const key = [...new Set(taskIds.filter(Boolean))].sort().join(',')
  const [infos, setInfos] = useState<Record<string, ApprovalTaskInfo>>({})
  useEffect(() => {
    let cancelled = false
    const ids = key ? key.split(',') : []
    const snapshot = () => {
      const next: Record<string, ApprovalTaskInfo> = {}
      for (const id of ids) {
        const value = taskInfoCache.get(id)
        if (value) next[id] = value
      }
      return next
    }
    setInfos(snapshot())
    const missing = ids.filter((id) => !taskInfoCache.has(id))
    if (missing.length === 0) return
    void Promise.all(missing.map((id) => taskInfoInflight.get(id) || loadTaskInfo(id)))
      .then(() => { if (!cancelled) setInfos(snapshot()) })
    return () => { cancelled = true }
  }, [key])
  return infos
}

/**
 * 会话类型：子 Agent（parent_session_id 非空）/ 研究（任务初始会话）/
 * 验证·复测·报告（取现有业务徽标前缀）。
 */
export function approvalSessionType(
  record: { parent_session_id?: string; session_id?: string } | null | undefined,
  info: ApprovalTaskInfo | undefined,
  sessionId: string,
  t: (key: string) => string,
): string {
  if (record?.parent_session_id) return t('shell.approvalsSessionSubagent')
  if (record && info?.initialSessionId && record.session_id === info.initialSessionId) {
    return t('shell.approvalsSessionResearch')
  }
  const cached = cachedWebApiBadgeLabel(record?.session_id || sessionId, t)
  if (cached) return cached.split(' · ')[0]
  return ''
}

export const RULE_ACTION_KEYS: Record<ApprovalRuleAction, string> = {
  allow: 'shell.approvalsRuleActionAllow',
  judge: 'shell.approvalsRuleActionJudge',
  review: 'shell.approvalsRuleActionReview',
  deny: 'shell.approvalsRuleActionDeny',
}

const ACTION_TONE: Record<ApprovalRuleAction, string> = {
  allow: 'bg-success/15 text-success',
  judge: 'bg-info/15 text-info',
  review: 'bg-warning/15 text-warning',
  deny: 'bg-destructive/15 text-destructive',
}

export function RuleActionBadge({ action, className }: { action: ApprovalRuleAction; className?: string }) {
  const { t } = useTranslation('chat')
  return (
    <span className={cn('inline-flex items-center whitespace-nowrap rounded px-1.5 py-0.5 text-[11px] font-medium', ACTION_TONE[action] || 'bg-muted text-muted-foreground', className)}>
      {t(RULE_ACTION_KEYS[action] || RULE_ACTION_KEYS.review)}
    </span>
  )
}

// 拦截记录最终结果（=gate-decisions.status）。
export const GATE_STATUS_KEYS: Record<string, string> = {
  pending: 'shell.approvalsStatusPending',
  approved: 'shell.approvalsStatusApproved',
  rejected: 'shell.approvalsStatusRejected',
  rule_allowed: 'shell.approvalsStatusRuleAllowed',
  rule_denied: 'shell.approvalsStatusRuleDenied',
  auto_rejected: 'shell.approvalsStatusAutoRejected',
  expired: 'shell.approvalsStatusExpired',
  canceled: 'shell.approvalsStatusCanceled',
  model_allowed: 'shell.approvalsStatusModelAllowed',
  model_denied: 'shell.approvalsStatusModelDenied',
}

function statusTone(status: string): string {
  if (status === 'pending') return 'bg-warning/15 text-warning'
  if (status === 'approved') return 'bg-success/15 text-success'
  if (status === 'model_allowed' || status === 'rule_allowed') return 'border border-success/40 bg-transparent text-success'
  if (status === 'canceled') return 'bg-muted text-muted-foreground'
  return 'bg-destructive/15 text-destructive'
}

export function GateStatusBadge({ status, className }: { status: GateDecisionStatus | string; className?: string }) {
  const { t } = useTranslation('chat')
  const key = GATE_STATUS_KEYS[status]
  return (
    <span className={cn('inline-flex items-center whitespace-nowrap rounded px-1.5 py-0.5 text-[11px] font-medium', statusTone(status), className)}>
      {key ? t(key) : status}
    </span>
  )
}

export const DECIDED_BY_KEYS: Record<string, string> = {
  user: 'shell.approvalsDecidedByUser',
  user_rule: 'shell.approvalsDecidedByUserRule',
  builtin: 'shell.approvalsDecidedByBuiltin',
  level: 'shell.approvalsDecidedByLevel',
  unattended: 'shell.approvalsDecidedByUnattended',
  system: 'shell.approvalsDecidedBySystem',
  model: 'shell.approvalsDecidedByModel',
}

export function decidedByLabel(decidedBy: string, t: (key: string) => string): string {
  const key = DECIDED_BY_KEYS[decidedBy]
  return key ? t(key) : (decidedBy || '—')
}

/**
 * 审批记录的“决定方”按最终结果推导（decided_by 是触发审批的层，不是谁做的决定）：
 * 人工批准/拒绝 → 人工；超时 → 超时；取消 → 系统；规则命中 → 按 decided_by；
 * 无人值守 → 无人值守；待处理 → 等待人工；模型结果 → 模型。
 */
export function gateDecisionBy(
  item: { status: string; decided_by: string; approval?: { decided_by?: string } | null },
  t: (key: string) => string,
): string {
  switch (item.status) {
    case 'approved':
    case 'rejected':
      // 模型转人工后的人工决定：决定方是人工，触发层在抽屉里单独显示。
      return item.decided_by === 'model' || item.approval?.decided_by === 'user'
        ? t('shell.approvalsDecidedByUser')
        : decidedByLabel(item.decided_by, t)
    case 'expired':
      return t('shell.approvalsDecidedByTimeout')
    case 'canceled':
      return t('shell.approvalsDecidedBySystem')
    case 'auto_rejected':
      return t('shell.approvalsDecidedByUnattended')
    case 'pending':
      return t('shell.approvalsDecidedByWaiting')
    case 'model_allowed':
    case 'model_denied':
      return t('shell.approvalsDecidedByModel')
    default:
      return decidedByLabel(item.decided_by, t)
  }
}

export const TEST_OUTCOME_KEYS: Record<GateTestOutcome, string> = {
  allow: 'shell.approvalsTestOutcomeAllow',
  review: 'shell.approvalsTestOutcomeReview',
  deny: 'shell.approvalsTestOutcomeDeny',
  judge: 'shell.approvalsTestOutcomeJudge',
}

export function TestOutcomeBadge({ outcome, large, className }: { outcome: GateTestOutcome; large?: boolean; className?: string }) {
  const { t } = useTranslation('chat')
  const tone = outcome === 'allow' ? 'bg-success/15 text-success'
    : outcome === 'deny' ? 'bg-destructive/15 text-destructive'
      : outcome === 'judge' ? 'bg-info/15 text-info'
        : 'bg-warning/15 text-warning'
  return (
    <span className={cn(
      'inline-flex items-center whitespace-nowrap rounded font-medium',
      large ? 'px-2 py-0.5 text-[13px]' : 'px-1.5 py-0.5 text-[11px]',
      tone,
      className,
    )}>
      {t(TEST_OUTCOME_KEYS[outcome] || TEST_OUTCOME_KEYS.review)}
    </span>
  )
}

export const JUDGE_STRICTNESS_KEYS: Record<string, string> = {
  lenient: 'shell.judgeStrictLenient',
  standard: 'shell.judgeStrictStandard',
  strict: 'shell.judgeStrictStrict',
}

export function judgeStrictnessLabel(value: string, t: (key: string) => string): string {
  const key = JUDGE_STRICTNESS_KEYS[value]
  return key ? t(key) : (value || '—')
}

const JUDGE_DECISION_KEYS: Record<string, string> = {
  allow: 'shell.judgeDecisionAllow',
  review: 'shell.judgeDecisionReview',
  deny: 'shell.judgeDecisionDeny',
}

/** 模型结论徽标：放行 success / 转人工 warning / 拒绝 destructive / 错误按给出文本。 */
export function JudgeDecisionBadge({ decision, error, large, className }: {
  decision: string
  error?: string
  large?: boolean
  className?: string
}) {
  const { t } = useTranslation('chat')
  const failed = !!error
  const tone = failed || decision === 'deny' ? 'bg-destructive/15 text-destructive'
    : decision === 'allow' ? 'bg-success/15 text-success'
      : 'bg-warning/15 text-warning'
  const label = failed ? error! : t(JUDGE_DECISION_KEYS[decision] || 'shell.judgeDecisionReview')
  return (
    <span className={cn(
      'inline-flex items-center whitespace-nowrap rounded font-medium',
      large ? 'px-2 py-0.5 text-[13px]' : 'px-1.5 py-0.5 text-[11px]',
      tone,
      className,
    )}>
      {label}
    </span>
  )
}

/** 规则条件摘要（表内单行）：如 `DELETE · 127.0.0.1:18080 · /api/items/*`。 */export function ruleMatchSummary(rule: ApprovalRule, t: (key: string, opts?: Record<string, unknown>) => string): string {
  const match = rule.match || {}
  const parts: string[] = []
  const push = (value: string | undefined) => { if (value) parts.push(value) }
  if (rule.tool === 'http') {
    const methods = (match.methods || []).filter(Boolean)
    if (methods.length) push(t('shell.approvalsRuleMethods', { text: methods.join('/') }))
    push(match.host?.trim())
    push(match.path?.trim())
    const contains = (match.contains || []).filter(Boolean)
    if (contains.length) push(t('shell.approvalsRuleContains', { text: contains.join(' & ') }))
  } else if (rule.tool === 'command') {
    const programs = (match.programs || []).filter(Boolean)
    if (programs.length) push(t('shell.approvalsRulePrograms', { text: programs.join(', ') }))
    const args = (match.args_contains || []).filter(Boolean)
    if (args.length) push(t('shell.approvalsRuleArgs', { text: args.join(' & ') }))
  } else {
    push(t('shell.approvalsRulePath', { text: (match.path || '').trim() }))
  }
  if (match.regex?.trim()) push(t('shell.approvalsRuleRegex', { text: match.regex.trim() }))
  return parts.join(' · ') || t('shell.approvalsRuleAny')
}

/** 命中计数与最近命中的相对时间。 */
export function hitsText(rule: ApprovalRule, t: (key: string, opts?: Record<string, unknown>) => string): string {
  if (!rule.hits) return t('shell.approvalsHitsNone')
  return t('shell.approvalsHits', { count: rule.hits, time: formatRelative(rule.last_hit_at, t) })
}

export function formatRelative(iso: string | null | undefined, t: (key: string, opts?: Record<string, unknown>) => string): string {
  if (!iso) return '—'
  const date = new Date(iso)
  if (Number.isNaN(date.getTime())) return '—'
  const diff = Date.now() - date.getTime()
  if (diff < 60_000) return t('shell.approvalsTimeJustNow')
  if (diff < 3_600_000) return t('shell.approvalsTimeMinutesAgo', { count: Math.floor(diff / 60_000) })
  if (diff < 86_400_000) return t('shell.approvalsTimeHoursAgo', { count: Math.floor(diff / 3_600_000) })
  return formatShortDateTime(iso)
}
