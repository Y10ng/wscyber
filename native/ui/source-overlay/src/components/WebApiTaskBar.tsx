import { useEffect, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { ArrowLeft, Boxes, Compass, Globe, ShieldAlert, ShieldCheck } from 'lucide-react'
import { Button, Callout, Popover, PopoverContent, PopoverTrigger, Spinner, Switch } from '@cyber/ui'
import { cn } from '@cyber/theme'
import { getWebApiTask, listWebApiProxies, putWebApiTaskAutoVerify, putWebApiTaskEgress, putWebApiTaskScenario, type WebApiProxy, type WebApiScenario, type WebApiTask, type WebApiTaskPolicy } from '../api'
import { formatDateTime } from '../lib/time'
import type { WebApiTaskViewCounts } from '../hooks/useWebApiTaskViewCounts'
import { normalizeWebApiPolicy, useWebApiPolicySummary, WebApiPolicyFields, WebApiPolicySaver } from './WebApiPolicyShared'
import WebApiScenarioPicker, { normalizeWebApiScenario, scenarioDraftOf, type WebApiScenarioDraft } from './WebApiScenarioPicker'
import { egressEffectiveText, normalizeEgressSetting, WebApiEgressField } from './WebApiEgressShared'
import WebApiTaskUsageTotal from './WebApiTaskUsageTotal'

export type WebApiView = 'execution' | 'flow' | 'traffic' | 'repeater' | 'board' | 'findings' | 'vulns' | 'reports' | 'usage'

/** 「工作区」页签下的二级子视图（候选/漏洞/报告/流量/重放/用量），顺序固定。 */
export const WORKSPACE_VIEWS: WebApiView[] = ['findings', 'vulns', 'reports', 'traffic', 'repeater', 'usage']

interface Props {
  task: WebApiTask
  /** 策略保存成功后回写 App 的任务对象（App 持有 activeWebApiTask 状态）。 */
  onPolicySaved: (task: WebApiTask) => void
  /** 场景保存成功后回写 App 的任务对象。 */
  onScenarioSaved: (task: WebApiTask) => void
  /** 任务来自资产时，点击资产标签回到资产详情。 */
  onOpenAsset?: (assetId: string) => void
  /** 返回任务列表（离开任务工作区，由 App 导航并离开会话）。 */
  onBack: () => void
  view: WebApiView
  onViewChange: (view: WebApiView) => void
  /** 上次进入的工作区子视图：点「工作区」页签回到它（默认候选）。 */
  lastWorkspaceView: WebApiView
  /** 顶栏与工作区导航共用的计数（App 单次请求）。 */
  counts: WebApiTaskViewCounts
  /** 本任务 pending 审批数（GET /tasks/{id}/approvals 的 pending_count，App 轮询）。 */
  pendingApprovals?: number
  /** 点击“待审批 N”：切执行视图并定位第一条待审批。 */
  onLocatePending?: () => void
  /** 任务运行中（当前会话有进行中的轮次）：顶栏用量合计按 10s 只读刷新。 */
  running?: boolean
  /** 策略 Popover「管理 →」：跳到审批页规则页签并按本任务筛选。 */
  onManageRules?: (taskID: string) => void
}

// 顶栏 4 个主视图页签：工作区承载流量/候选/报告/用量四个子视图。
const TOP_TABS: { view: WebApiView | 'workspace'; labelKey: string; countKey: 'board' | null }[] = [
  { view: 'flow', labelKey: 'webapi.flow', countKey: null },
  { view: 'execution', labelKey: 'webapi.timeline', countKey: null },
  { view: 'board', labelKey: 'board.tab', countKey: 'board' },
  { view: 'workspace', labelKey: 'webapi.workspaceTab', countKey: null },
]

// 任务工作区顶栏（高 48px）：返回 · 资产标签 · 任务标题 · origin · 策略指示
// …… 右侧 4 个主视图页签；工作区子视图见 WebApiWorkspaceFrame。
export default function WebApiTaskBar({ task, onPolicySaved, onScenarioSaved, onOpenAsset, onBack, view, onViewChange, lastWorkspaceView, counts, pendingApprovals = 0, onLocatePending, running = false, onManageRules }: Props) {
  const { t } = useTranslation('chat')
  const summary = `${task.known_info}\n\n${task.objective}`.trim()
  const policy = normalizeWebApiPolicy(task.policy)
  const summaryView = useWebApiPolicySummary(policy)
  const PolicyIcon = summaryView.icon
  // Popover 打开时重新拉取任务（策略可能在别处被改过），以最新值为编辑基线；
  // saved 是服务端当前值（判断「有改动」的基准），draft 是编辑中的值。
  const [draft, setDraft] = useState<WebApiTaskPolicy>(policy)
  const [saved, setSaved] = useState<WebApiTaskPolicy>(policy)
  const [open, setOpen] = useState(false)
  const [reloadError, setReloadError] = useState('')
  // PX 出口代理：与策略同在一个 Popover，但用独立草稿与保存（不改策略保存行为）。
  const [proxies, setProxies] = useState<WebApiProxy[]>([])
  const [egressDraft, setEgressDraft] = useState(normalizeEgressSetting(task.egress_proxy))
  const [egressSaved, setEgressSaved] = useState(normalizeEgressSetting(task.egress_proxy))
  const [egressEffective, setEgressEffective] = useState(task.egress_effective)
  const [egressSaving, setEgressSaving] = useState(false)
  const [egressError, setEgressError] = useState('')
  // R-AV 自动验证开关：独立保存；成功回写任务，失败恢复原值并就地提示。
  const [autoVerify, setAutoVerify] = useState(task.auto_verify ?? true)
  const [autoVerifySaved, setAutoVerifySaved] = useState(task.auto_verify ?? true)
  const [autoVerifySaving, setAutoVerifySaving] = useState(false)
  const [autoVerifyError, setAutoVerifyError] = useState('')
  // 场景指示：独立 Popover（策略指示左侧）。打开时同样重新拉取任务，以最新值为基线。
  const [scenarioOpen, setScenarioOpen] = useState(false)
  const [scenarioSaved, setScenarioSaved] = useState<WebApiScenario>(normalizeWebApiScenario(task.scenario))
  const [scenarioDraft, setScenarioDraft] = useState<WebApiScenarioDraft>(scenarioDraftOf(task.scenario))
  const [scenarioSaving, setScenarioSaving] = useState(false)
  const [scenarioError, setScenarioError] = useState('')
  const scenarioName = normalizeWebApiScenario(task.scenario).name || t('scenario.pentestName')
  const scenarioChanged = scenarioDraft.scenario !== scenarioSaved.key
    || scenarioDraft.doneCriteria.trim() !== (scenarioSaved.done_criteria ?? '')
  useEffect(() => {
    if (!open) return
    let cancelled = false
    setDraft(policy)
    setSaved(policy)
    setReloadError('')
    setEgressDraft(normalizeEgressSetting(task.egress_proxy))
    setEgressSaved(normalizeEgressSetting(task.egress_proxy))
    setEgressEffective(task.egress_effective)
    setEgressError('')
    setAutoVerify(task.auto_verify ?? true)
    setAutoVerifySaved(task.auto_verify ?? true)
    setAutoVerifyError('')
    getWebApiTask(task.id)
      .then((fresh) => {
        if (cancelled) return
        const freshPolicy = normalizeWebApiPolicy(fresh.policy)
        setDraft(freshPolicy)
        setSaved(freshPolicy)
        setEgressDraft(normalizeEgressSetting(fresh.egress_proxy))
        setEgressSaved(normalizeEgressSetting(fresh.egress_proxy))
        setEgressEffective(fresh.egress_effective)
        setAutoVerify(fresh.auto_verify ?? true)
        setAutoVerifySaved(fresh.auto_verify ?? true)
      })
      .catch((err) => { if (!cancelled) setReloadError(err instanceof Error ? err.message : String(err)) })
    listWebApiProxies()
      .then((list) => { if (!cancelled) setProxies(list.proxies) })
      .catch((err) => { if (!cancelled) setEgressError(err instanceof Error ? err.message : String(err)) })
    return () => { cancelled = true }
    // policy 不进依赖：打开瞬间以上次渲染值为基线，异步再校正，避免闭包旧值。
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open, task.id])

  useEffect(() => {
    if (!scenarioOpen) return
    let cancelled = false
    setScenarioDraft(scenarioDraftOf(task.scenario))
    setScenarioSaved(normalizeWebApiScenario(task.scenario))
    setScenarioError('')
    getWebApiTask(task.id)
      .then((fresh) => {
        if (cancelled) return
        setScenarioDraft(scenarioDraftOf(fresh.scenario))
        setScenarioSaved(normalizeWebApiScenario(fresh.scenario))
      })
      .catch((err) => { if (!cancelled) setScenarioError(err instanceof Error ? err.message : String(err)) })
    return () => { cancelled = true }
    // 与策略同一模式：打开瞬间用当前渲染值，异步再校正。
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [scenarioOpen, task.id])

  const saveScenario = async () => {
    if (scenarioSaving || !scenarioChanged) return
    setScenarioSaving(true)
    setScenarioError('')
    try {
      // 下一次 Run 生效；空完成标准传空串＝恢复场景默认。
      const next = await putWebApiTaskScenario(task.id, {
        scenario: scenarioDraft.scenario,
        done_criteria: scenarioDraft.doneCriteria.trim(),
      })
      setScenarioSaved(next)
      setScenarioDraft(scenarioDraftOf(next))
      setScenarioOpen(false)
      onScenarioSaved({ ...task, scenario: next })
    } catch (err) {
      setScenarioError(err instanceof Error ? err.message : String(err))
    } finally {
      setScenarioSaving(false)
    }
  }

  // 出口设置独立保存：成功回写任务对象并关闭 Popover；失败保留草稿在卡内提示。
  const egressChanged = egressDraft.mode !== egressSaved.mode || egressDraft.proxy_id !== egressSaved.proxy_id
  const egressValid = egressDraft.mode !== 'proxy' || !!egressDraft.proxy_id
  const saveEgress = async () => {
    if (egressSaving || !egressChanged || !egressValid) return
    setEgressSaving(true)
    setEgressError('')
    try {
      const next = await putWebApiTaskEgress(task.id, { mode: egressDraft.mode, proxy_id: egressDraft.proxy_id })
      setEgressSaved(next.egress_proxy)
      setEgressDraft(next.egress_proxy)
      setEgressEffective(next.egress_effective)
      onPolicySaved({ ...task, egress_proxy: next.egress_proxy, egress_effective: next.egress_effective })
      setOpen(false)
    } catch (err) {
      setEgressError(err instanceof Error ? err.message : String(err))
    } finally {
      setEgressSaving(false)
    }
  }

  // 自动验证开关切换即保存：进行中禁用；失败恢复原值，错误留在 Popover 内。
  const toggleAutoVerify = async (next: boolean) => {
    if (autoVerifySaving || next === autoVerifySaved) return
    const previous = autoVerifySaved
    setAutoVerify(next)
    setAutoVerifySaving(true)
    setAutoVerifyError('')
    try {
      const result = await putWebApiTaskAutoVerify(task.id, next)
      setAutoVerifySaved(result.auto_verify)
      setAutoVerify(result.auto_verify)
      onPolicySaved({ ...task, auto_verify: result.auto_verify })
    } catch (err) {
      setAutoVerify(previous)
      setAutoVerifyError(err instanceof Error ? err.message : String(err))
    } finally {
      setAutoVerifySaving(false)
    }
  }

  return (
    <div className="flex shrink-0 flex-col overflow-hidden border-b border-border bg-background sm:h-12 sm:flex-row sm:items-center sm:gap-2 sm:px-3">
      <div className="flex min-w-0 items-center gap-2 px-3 pt-2 sm:flex-1 sm:px-0 sm:pt-0">
      <Button
        type="button"
        variant="ghost"
        size="icon-sm"
        onClick={onBack}
        aria-label={t('shell.backToTasks')}
        title={t('shell.backToTasks')}
        className="shrink-0 text-muted-foreground"
      >
        <ArrowLeft className="h-4 w-4" />
      </Button>
      <div className="flex min-w-0 flex-1 items-center gap-2 overflow-hidden">
        {task.asset && onOpenAsset && (
          <Button
            type="button"
            variant="soft"
            size="xs"
            onClick={() => onOpenAsset(task.asset!.id)}
            title={task.asset.name}
            className="hidden h-6 shrink-0 gap-1 px-1.5 text-[12px] sm:inline-flex"
          >
            <Boxes className="h-3 w-3" />
            <span className="max-w-[8rem] truncate">{task.asset.name.length > 12 ? `${task.asset.name.slice(0, 12)}…` : task.asset.name}</span>
          </Button>
        )}
        <Globe className="h-3.5 w-3.5 shrink-0 text-primary" />
        <span className="min-w-0 flex-1 truncate text-[13px] font-medium text-foreground" title={summary}>{task.objective}</span>
        {/* origin / 场景 / 策略 / token 的文字在 <1440 收起（只留图标），给标题与 4 个页签让位。 */}
        <span className="hidden shrink-0 items-center gap-1 text-muted-foreground min-[1440px]:flex">
          <ShieldCheck className="h-3 w-3 shrink-0" />
          {task.origins.map((origin) => (
            <span key={origin} className="font-mono text-[12px]" title={origin}>{origin}</span>
          ))}
        </span>
        {/* 场景指示：策略指示左侧；点击打开场景与完成标准编辑 Popover。 */}
        <Popover open={scenarioOpen} onOpenChange={setScenarioOpen}>
          <PopoverTrigger asChild>
            <button
              type="button"
              title={t('scenario.title')}
              className="flex shrink-0 items-center gap-1 rounded px-1.5 py-0.5 text-[12px] text-muted-foreground transition-colors hover:bg-muted/40 hover:text-foreground focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-primary/40"
            >
              <Compass className="h-3 w-3 shrink-0" aria-hidden="true" />
              <span className="hidden min-[1440px]:inline">{scenarioName}</span>
            </button>
          </PopoverTrigger>
          <PopoverContent align="end" className="w-[min(22.5rem,calc(100vw-2rem))] rounded-lg border border-border p-0 shadow-md">
            <div className="border-b border-border px-3 py-2.5">
              <p className="text-[14px] font-semibold text-foreground">{t('scenario.title')}</p>
              <p className="mt-0.5 text-[11px] text-muted-foreground">{t('scenario.hint')}</p>
            </div>
            <div className="space-y-3 px-3 py-3">
              <WebApiScenarioPicker value={scenarioDraft} onChange={setScenarioDraft} disabled={scenarioSaving} />
              {scenarioError && <Callout tone="destructive">{scenarioError}</Callout>}
              <div className="flex justify-end">
                <Button type="button" className="h-8 text-[12px]" disabled={scenarioSaving || !scenarioChanged} onClick={() => { void saveScenario() }}>
                  {scenarioSaving && <Spinner className="h-3.5 w-3.5" />}{t('scenario.save')}
                </Button>
              </div>
            </div>
          </PopoverContent>
        </Popover>
        {/* 策略指示：origin 之后；不限制/审批关用琥珀色文字。点击打开编辑 Popover。 */}
        <Popover open={open} onOpenChange={setOpen}>
          <PopoverTrigger asChild>
            <button
              type="button"
              title={summaryView.title}
              className={cn(
                'flex shrink-0 items-center gap-1 rounded px-1.5 py-0.5 text-[12px] transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-primary/40',
                summaryView.warn ? 'text-warning hover:bg-warning/10' : 'text-muted-foreground hover:bg-muted/40 hover:text-foreground',
              )}
            >
              <PolicyIcon className="h-3 w-3 shrink-0" aria-hidden="true" />
              <span className="hidden min-[1440px]:inline">{summaryView.text}</span>
            </button>
          </PopoverTrigger>
          <PopoverContent align="end" className="w-[min(22.5rem,calc(100vw-2rem))] rounded-lg border border-border p-0 shadow-md">
            <div className="border-b border-border px-3 py-2.5">
              <p className="text-[14px] font-semibold text-foreground">{t('webapi.policyTitle')}</p>
              <p className="mt-0.5 text-[11px] text-muted-foreground">
                {draft.updated_at
                  ? t('webapi.policyUpdatedAt', { time: formatDateTime(draft.updated_at) })
                  : t('webapi.policyDefaultSince')}
              </p>
            </div>
            <div className="space-y-3 px-3 py-3">
              {task.unattended && (
                <Callout tone="warning">
                  {t('webapi.policyUnattended')}
                </Callout>
              )}
              {reloadError && <p role="status" className="text-[11px] text-warning">{t('webapi.policyReloadFailed')}：{reloadError}</p>}
              <WebApiPolicyFields
                scope={draft.scope}
                approval={draft.approval}
                onScopeChange={(scope) => setDraft((current) => ({ ...current, scope }))}
                onApprovalChange={(approval) => setDraft((current) => ({ ...current, approval }))}
                compact
              />
              {draft.rule_counts && (
                <div className="flex flex-wrap items-center gap-2 border-t border-border pt-2 text-[11px] text-muted-foreground">
                  <span>
                    {t('webapi.policyRulesCount', {
                      global: draft.rule_counts.global,
                      asset: draft.rule_counts.asset,
                      task: draft.rule_counts.task,
                    })}
                  </span>
                  {onManageRules && (
                    <button
                      type="button"
                      className="rounded text-primary transition-colors hover:underline focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-primary/40"
                      onClick={() => { setOpen(false); onManageRules(task.id) }}
                    >
                      {t('webapi.policyManageRules')}
                    </button>
                  )}
                </div>
              )}
              {/* 出口代理：独立草稿与保存；下方显示后端给出的实际生效值。 */}
              <div className="space-y-1.5 border-t border-border pt-2">
                <WebApiEgressField proxies={proxies} value={egressDraft} onChange={setEgressDraft} compact />
                {egressEffective ? (
                  <p className="text-[11px] text-muted-foreground">
                    {t('webapi.egressEffective', { text: egressEffectiveText(t, egressEffective) })}
                  </p>
                ) : null}
                {egressError && <p role="status" className="min-w-0 break-words text-[11px] text-destructive">{egressError}</p>}
                {egressChanged && (
                  <div className="flex justify-end">
                    <Button type="button" className="h-8 text-[12px]" disabled={egressSaving || !egressValid} onClick={() => { void saveEgress() }}>
                      {egressSaving && <Spinner className="h-3.5 w-3.5" />}{t('webapi.egressSave')}
                    </Button>
                  </div>
                )}
              </div>
              {/* R-AV：研究轮/Goal 结束（含手动停止）后按顺序自动验证候选；失败不自动重试。 */}
              <div className="space-y-1.5 border-t border-border pt-2">
                <div className="flex items-center justify-between gap-3">
                  <span className="text-[13px] text-foreground">{t('webapi.autoVerifyLabel')}</span>
                  <Switch
                    checked={autoVerify}
                    disabled={autoVerifySaving}
                    onCheckedChange={(value) => { void toggleAutoVerify(value) }}
                    aria-label={t('webapi.autoVerifyLabel')}
                  />
                </div>
                <p className="text-[11px] text-muted-foreground">{t('webapi.autoVerifyHint')}</p>
                {autoVerifyError && <p role="status" className="min-w-0 break-words text-[11px] text-destructive">{autoVerifyError}</p>}
              </div>
              {/* 工具出口的边界如实写明：scope 决定终端、浏览器与爬虫经代理的请求是否被拦截。 */}
              <p className="text-[11px] text-muted-foreground">
                {draft.scope === 'unrestricted' ? t('webapi.egressScopeNoteUnrestricted') : t('webapi.egressScopeNoteOrigins')}
              </p>
              {/* 保存仅对之后的调用生效；保存成功即关闭并回写 App 任务状态。 */}
              <WebApiPolicySaver
                taskID={task.id}
                scope={draft.scope}
                approval={draft.approval}
                current={saved}
                onSaved={(next) => {
                  setSaved(next)
                  setDraft(next)
                  setOpen(false)
                  onPolicySaved({ ...task, policy: next })
                }}
              />
            </div>
          </PopoverContent>
        </Popover>
        {/* 待审批徽标：任务级 pending 数（审批记录接口），点击切执行视图并定位第一条。 */}
        {pendingApprovals > 0 && (
          <button
            type="button"
            data-pending-approvals={pendingApprovals}
            aria-label={t('webapi.pendingApprovalsControl', { count: pendingApprovals })}
            title={t('webapi.pendingApprovalsControl', { count: pendingApprovals })}
            onClick={() => {
              if (view !== 'execution') onViewChange('execution')
              onLocatePending?.()
            }}
            className="flex h-5 shrink-0 items-center gap-1 rounded-full bg-warning/15 px-1.5 text-[11px] font-medium text-warning transition-colors hover:bg-warning/25 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-warning/40"
          >
            <ShieldAlert className="h-3 w-3 shrink-0" aria-hidden="true" />
            <span className="whitespace-nowrap">{t('webapi.pendingApprovalsLabel', { count: pendingApprovals })}</span>
          </button>
        )}
        {/* 本任务 token 合计：在视图页签前；点击切「用量」页签。窄屏只留图标。 */}
        <WebApiTaskUsageTotal taskID={task.id} running={running} onOpenUsage={() => onViewChange('usage')} />
      </div>
      </div>
      {/* 视图页签：控制流 / 时间线 / 黑板 / 工作区。≥640 与标题同一行靠右；
          <640 换到第二行、可横向滚动。 */}
      <div role="group" aria-label={t('webapi.taskNav')} className="mx-3 mb-2 mt-1.5 flex shrink-0 items-center gap-0.5 overflow-x-auto rounded-md border border-border/60 p-0.5 sm:m-0 sm:w-auto">
        {TOP_TABS.map((item) => {
          const active = item.view === 'workspace' ? WORKSPACE_VIEWS.includes(view) : view === item.view
          const count = item.countKey ? counts[item.countKey] : null
          return (
            <button
              key={item.view}
              type="button"
              aria-pressed={active}
              onClick={() => onViewChange(item.view === 'workspace' ? lastWorkspaceView : item.view)}
              className={cn(
                'flex h-6 shrink-0 items-center gap-1 rounded px-2 text-[12px] transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-primary/40',
                active ? 'bg-primary/10 font-medium text-primary' : 'text-muted-foreground hover:bg-muted/40 hover:text-foreground',
              )}
            >
              <span>{t(item.labelKey)}</span>
              {count !== null && <span className="font-mono text-[11px] tabular-nums">{count}</span>}
            </button>
          )
        })}
      </div>
    </div>
  )
}
