import { useState, useEffect, useLayoutEffect, useCallback, useMemo, useRef } from 'react'
import { useTranslation } from 'react-i18next'
import { AlertTriangle, ArrowLeft, HelpCircle, Loader2 } from 'lucide-react'
import AppSidebar from './components/AppSidebar'
import OverviewPage from './components/OverviewPage'
import TasksPage from './components/TasksPage'
import ChatsPage from './components/ChatsPage'
import VulnsPage from './components/VulnsPage'
import VulnCardPage from './components/VulnCardPage'
import ReportsPage from './components/ReportsPage'
import { Page, PageHeader } from './components/PageFrame'
import ConfigPanel from './components/ConfigPanel'
import AgentPanel from './components/AgentPanel'
import ChatPanel from './components/ChatPanel'
import WebApiTaskDialog from './components/WebApiTaskDialog'
import WebApiEvidencePanel from './components/WebApiEvidencePanel'
import WebApiBoardPanel from './components/WebApiBoardPanel'
import WebApiFindingsPanel from './components/WebApiFindingsPanel'
import WebApiTaskVulnsPanel from './components/WebApiTaskVulnsPanel'
import WebApiTaskBar, { WORKSPACE_VIEWS, type WebApiView } from './components/WebApiTaskBar'
import WebApiWorkspaceFrame from './components/WebApiWorkspaceFrame'
import { useWebApiTaskViewCounts } from './hooks/useWebApiTaskViewCounts'
import WebApiExecutionTimeline, { ExecutionModeTabs } from './components/WebApiExecutionTimeline'
import WebApiActivityTimeline from './components/WebApiActivityTimeline'
import { buildExecutionTimeline } from './lib/execution-timeline'
import type { ExecutionApproval } from './lib/execution-timeline'
import { insertRepeaterDraft, type RepeaterDraft } from './lib/repeaterStore'
import { WebApiVerificationBar } from './components/WebApiVerification'
import { WebApiRetestBar } from './components/WebApiRetest'
import WebApiReportsPanel from './components/WebApiReportsPanel'
import WebApiReportBar from './components/WebApiReportBar'
import WebApiAssetsPanel from './components/WebApiAssetsPanel'
import WebApiUsagePanel from './components/WebApiUsagePanel'
import WebApiUsageDialog from './components/WebApiUsageDialog'
import WebApiRepeaterPanel from './components/WebApiRepeaterPanel'
import IntegrationsPage from './components/IntegrationsPage'
import NetworkProxyPage from './components/NetworkProxyPage'
import AuditPage from './components/AuditPage'
import UsersPage from './components/UsersPage'
import ApprovalsPage from './components/ApprovalsPage'
import JudgeModelCard from './components/JudgeModelCard'
import { assetMentionables } from './components/AssetPanel'
import MentionPicker from './components/MentionPicker'
import { useObservations } from '@/viewer'
import { Button, Tooltip, TooltipContent, TooltipProvider, TooltipTrigger } from '@cyber/ui'
import { ThemeProvider } from '@cyber/theme'
import { activateLLMProfile, APIError, getConfigStatus, getIOAOverview, getStatus, getWebApiReportBySession, getWebApiRetestBySession, getWebApiTask, getWebApiTaskBySession, getWebApiSessionKinds, getWebApiVerificationBySession, listWebApiTaskApprovals, subscribeTenantChanged, switchTenant, useAuthSession } from './api'
import type { IOAMessage, IOANode, LLMProviderView, ServerStatus, WebApiApproval, WebApiReportDetail, WebApiRetestDetail, WebApiTask, WebApiVerificationDetail } from './api'
import type { SCONode } from '@cyber/cstx-easm'
import type { MentionPopupApi } from './viewer'
import { useChatSession } from './hooks/useChatSession'
import { useGuardrailReviews } from './hooks/useGuardrailReviews'
import type { PendingItem } from './components/WebApiPendingApprovals'
import { cachedWebApiBadgeLabel } from './components/SessionList'
import { usePolling } from './hooks/usePolling'
import { isLocalModelAgent, isSessionAgentOnline } from './lib/session-agent'
import type { IOAConsoleTarget } from './lib/ioa-navigation'
import { listSCONodes, subscribeCSTXChanges, syncCSTXArtifacts } from './lib/cstx-runtime'

import { useObservable, WorkbenchSlots } from './runtime/react'
import type { HubServices } from './runtime/services'
import type { CapabilityManifest } from './runtime/capabilities'

export type AppPage = 'overview' | 'tasks' | 'chats' | 'assets' | 'vulns' | 'approvals' | 'reports' | 'models' | 'nodes' | 'proxies' | 'integrations' | 'audit' | 'users'

// 已实现页面：总览/任务/对话/资产/漏洞/报告/集成/审计/模型/节点；URL 里出现未实现的占位入口时归一为总览。
const IMPLEMENTED_PAGES: AppPage[] = ['overview', 'tasks', 'chats', 'assets', 'vulns', 'approvals', 'reports', 'models', 'nodes', 'proxies', 'integrations', 'audit', 'users']
const sidebarCollapsedStorageKey = 'wscyber.sidebar.collapsed'

const EMPTY_SEED = { text: '', nonce: 0 }

// 执行视图审批记录（当前任务的 pending 与全部记录）的空值；任务变化时整体替换。
interface ExecutionApprovalData {
  taskId: string
  pendingCount: number
  pending: WebApiApproval[]
  records: WebApiApproval[]
}
const EMPTY_APPROVAL_DATA: ExecutionApprovalData = { taskId: '', pendingCount: 0, pending: [], records: [] }

// Respect a previously-chosen theme on boot. ThemeProvider's own initializer is
// short-circuited by the `initial` prop (it returns `initial` before ever reading
// storage), so we read the persisted value here and feed it in as the initial —
// otherwise every reload snaps back to the light default.
function getInitialTheme(): 'light' | 'dark' {
  if (typeof window === 'undefined') return 'light'
  const v = window.localStorage.getItem('cyber-theme')
  return v === 'dark' || v === 'light' ? v : 'light'
}

// 移动端侧栏是抽屉，默认关闭；桌面始终显示侧栏（宽度由折叠状态决定）。
function getInitialSidebarOpen() {
  if (typeof window === 'undefined') return true
  return !window.matchMedia('(max-width: 767px)').matches
}

function getInitialPage(): AppPage {
  if (typeof window === 'undefined') return 'overview'
  const value = new URLSearchParams(window.location.search).get('page')
  return IMPLEMENTED_PAGES.includes(value as AppPage) ? value as AppPage : 'overview'
}

function getInitialVulnKey(): string | null {
  if (typeof window === 'undefined') return null
  const params = new URLSearchParams(window.location.search)
  if (params.get('page') !== 'vulns') return null
  return params.get('vuln')
}

function getInitialSidebarCollapsed(): boolean {
  if (typeof window === 'undefined') return false
  return window.localStorage.getItem(sidebarCollapsedStorageKey) === 'true'
}

export default function App({ services }: { services: HubServices }) {
  const { t } = useTranslation('app')
  const { t: tc } = useTranslation('chat')
  const authSession = useAuthSession()
  // 全部用户视图＝管理员且未选工作区；主区域顶部细横条只读提示（TENANCY §8）。
  const allTenantsView = authSession?.user.role === 'admin' && authSession.tenant === null
  // P7b：管理员进入他人个人工作区时的提示；普通用户正常在自己的工作区。
  const viewingOtherWorkspace = authSession?.user.role === 'admin' && !!authSession.tenant && authSession.tenant.mine !== true
  const myWorkspace = authSession?.tenants.find((tenant) => tenant.mine)
  const currentWorkspaceOwner = authSession?.tenant?.owner_user?.display_name || authSession?.tenant?.name || ''
  // 写请求的期望工作区与本页不符（其它标签页切换过工作区）：一次性确认提示后刷新。
  const [tenantChanged, setTenantChanged] = useState(false)
  useEffect(() => subscribeTenantChanged(() => setTenantChanged(true)), [])
  const chat = useChatSession()
  const observations = useObservations(chat.aopEvents)
  const guardrailSessions = useMemo(() => {
    const online = new Set(chat.agents.map(agent => agent.hello?.nodeId))
    const ids = chat.sessions.filter(record => online.has(record.session?.nodeId) && record.session?.state !== 'closed')
      .map(record => record.session?.id || '').filter(Boolean)
    if (chat.activeSessionID && !ids.includes(chat.activeSessionID)) ids.push(chat.activeSessionID)
    return ids
  }, [chat.agents, chat.sessions, chat.activeSessionID])
  const guardrails = useGuardrailReviews(guardrailSessions, chat.activeSessionID, chat.aopEvents)
  // 顶栏「待审批 N」：全部会话的 live pending 聚合。会话名取会话标题；demo 等
  // 无标题会话回退到侧栏已解析的业务徽标（任务目标/验证/报告/复测），再回退短 ID。
  const pendingApprovalItems = useMemo<PendingItem[]>(() => {
    const items: PendingItem[] = []
    const nameOf = (sessionId: string) => {
      const record = chat.sessions.find((item) => item.session?.id === sessionId)
      return record?.session?.title?.trim()
        || cachedWebApiBadgeLabel(sessionId, tc)
        || sessionId.slice(0, 8)
    }
    for (const [sessionId, reviews] of Object.entries(guardrails.bySession)) {
      for (const review of reviews) {
        items.push({ sessionId, review, sessionName: nameOf(sessionId), unavailable: guardrails.unavailable[sessionId] === true })
      }
    }
    return items
  }, [guardrails.bySession, guardrails.unavailable, chat.sessions, tc])
  const resolvePendingApproval = useCallback(async (item: PendingItem, approve: boolean) => {
    await guardrails.resolve(item.sessionId, item.review, approve)
  }, [guardrails])
  const [serverStatus, setServerStatus] = useState<ServerStatus | null>(null)
  const [llmProfiles, setLLMProfiles] = useState<LLMProviderView[]>([])
  const [activeLLMProfile, setActiveLLMProfile] = useState('')
  const [switchingLLM, setSwitchingLLM] = useState(false)
  const panelSelection = useObservable(services.panels)
  const activeToolPanel = panelSelection?.id ?? null
  const [sidebarOpen, setSidebarOpen] = useState(getInitialSidebarOpen)
  const [sidebarCollapsed, setSidebarCollapsed] = useState(getInitialSidebarCollapsed)
  const [page, setPage] = useState<AppPage>(getInitialPage)
  // K1 漏洞卡：?page=vulns&vuln=<key>；null 时显示漏洞列表。
  const [vulnCardKey, setVulnCardKey] = useState<string | null>(getInitialVulnKey)
  // 普通对话工作区：由「对话」页打开/新建时置 true，侧栏高亮「对话」、返回回到对话列表。
  // 其它入口（任务、验证/复测/报告、用量/审计跳转）一律置 false（回到任务）。深链
  // /sessions/<id> 没有来源页，按任务工作区处理，不改写会话本身。
  const [chatWorkspace, setChatWorkspace] = useState(false)
  const [taskDialogOpen, setTaskDialogOpen] = useState(false)
  const [usageDialogOpen, setUsageDialogOpen] = useState(false)
  const [focusAssetId, setFocusAssetId] = useState<string | null>(null)
  const [focusVulnId, setFocusVulnId] = useState<string | null>(null)
  // 总览“逾期 N” → 漏洞页：一次性请求，漏洞页消费后清空。
  const [vulnsOverdueRequested, setVulnsOverdueRequested] = useState(false)
  // 总览“待定级” → 漏洞页筛“未定级”：一次性请求。
  const [vulnsUnratedRequested, setVulnsUnratedRequested] = useState(false)
  // 总览“待确认推送” → 集成页筛“待确认”：一次性请求。
  const [integrationsPendingRequested, setIntegrationsPendingRequested] = useState(false)
  // 总览“待审批操作” → 侧栏现有待审批 Popover：一次性请求。
  const [approvalsRequested, setApprovalsRequested] = useState(false)
  const [activeWebApiTask, setActiveWebApiTask] = useState<WebApiTask | null>(null)
  const [workspaceView, setWorkspaceView] = useState<WebApiView>('flow')
  // 上次进入的工作区子视图（工作区页签点击回到它）：默认候选；切会话/任务重置。
  const [lastWorkspaceView, setLastWorkspaceView] = useState<WebApiView>('findings')
  useEffect(() => {
    if (WORKSPACE_VIEWS.includes(workspaceView)) setLastWorkspaceView(workspaceView)
  }, [workspaceView])
  // 任务导航计数失效信号：新建验证/报告成功时 bump，App 感知后重取计数。
  const [webApiCountsRevision, setWebApiCountsRevision] = useState(0)
  const bumpWebApiCountsRevision = useCallback(() => setWebApiCountsRevision((n) => n + 1), [])
  // 计数在 App 单次请求，同时供顶栏页签与工作区导航使用（无激活任务时不发请求）。
  const webApiViewCounts = useWebApiTaskViewCounts(activeWebApiTask?.id ?? '', webApiCountsRevision)
  const [webApiTaskError, setWebApiTaskError] = useState('')
  // 会话业务类型（任务/验证/复测/报告）异步解析中：只显示 Loader2，避免先闪原生
  // ChatPanel 控制流与通用会话标题栏。普通对话在解析链全部 404 后落回 false。
  const [sessionResolving, setSessionResolving] = useState(false)
  // 侧栏导航计数失效信号：任务归档/取消归档成功后 bump，侧栏感知后立即重取。
  const [sidebarCountsRevision, setSidebarCountsRevision] = useState(0)
  const [activeWebApiVerification, setActiveWebApiVerification] = useState<WebApiVerificationDetail | null>(null)
  const [activeWebApiReport, setActiveWebApiReport] = useState<WebApiReportDetail | null>(null)
  const [activeWebApiRetest, setActiveWebApiRetest] = useState<WebApiRetestDetail | null>(null)
  const [focusFindingId, setFocusFindingId] = useState<string | null>(null)
  const [focusReportId, setFocusReportId] = useState<string | null>(null)
  const [focusOracleId, setFocusOracleId] = useState<string | null>(null)
  const [focusEvidenceId, setFocusEvidenceId] = useState<string | null>(null)
  const [focusEgressId, setFocusEgressId] = useState<string | null>(null)
  // 审批记录（R2）：执行视图按当前任务取 pending 判定归属，全部记录补全终态。
  const [executionApprovalData, setExecutionApprovalData] = useState<ExecutionApprovalData>(EMPTY_APPROVAL_DATA)
  // 顶栏“待审批 N”点击：切执行视图并滚动到第一条待审批（信号递增）。
  const [pendingApprovalFocusTick, setPendingApprovalFocusTick] = useState(0)
  const pendingFindingIdRef = useRef<{ sessionID: string; findingID: string } | null>(null)
  const pendingReportIdRef = useRef<{ sessionID: string; reportID: string } | null>(null)
  // 漏洞卡“在流量中查看”：先按 task 解析初始会话，任务加载后切流量视图并定位证据。
  const pendingEvidenceIdRef = useRef<{ sessionID: string; evidenceID: string } | null>(null)
  // 漏洞卡/全局页“在流量中查看出口记录”：按 task 解析初始会话后切流量视图并选中该条出口记录。
  const pendingEgressIdRef = useRef<{ sessionID: string; egressID: string } | null>(null)
  // 漏洞卡关键请求“发送到重放”：按 task 解析初始会话后追加标签并切重放视图。
  const pendingRepeaterRef = useRef<{ sessionID: string; draft: RepeaterDraft } | null>(null)
  const activeSessionIDRef = useRef(chat.activeSessionID)
  activeSessionIDRef.current = chat.activeSessionID
  const extensionRevision = useObservable(services.slots.revision)
  const capabilityState = useObservable(services.capabilities)
  const capabilityManifest = capabilityState.manifest
  useLayoutEffect(() => {
    services.capabilities.setNodes(Object.fromEntries(chat.agents.map(agent => [agent.hello?.nodeId || '',
      agent.hello?.capabilities || []])))
  }, [services, chat.agents])
  const capabilityIDs = capabilityState.advertised
  const effectiveManifest = useMemo<CapabilityManifest | null>(() => capabilityManifest ? {
    ...capabilityManifest, capabilities: capabilityIDs.map(id => capabilityManifest.capabilities.find(item => item.id === id) || { id }),
  } : null, [capabilityManifest, capabilityIDs])
  const scanEnabled = capabilityIDs.includes('scan')
  const webapiEnabled = capabilityIDs.includes('webapi')
  // 会话切换在绘制前标记解析中（layout effect 同步重渲染，首帧就不渲染控制流）。
  useLayoutEffect(() => {
    if (webapiEnabled && chat.activeSessionID) setSessionResolving(true)
    else setSessionResolving(false)
  }, [webapiEnabled, chat.activeSessionID])

  // 选中/刷新已有原生会话后按 session 查询恢复业务 Task；非 Web/API 会话不显示
  // 假流量，也不根据聊天文本/标题猜 TaskID。
  useEffect(() => {
    // 切 session 立刻清旧 Task/验证/报告/复测/视图，渲染再由 initial_session_id / session_id 兜底。
    setActiveWebApiTask(null)
    setActiveWebApiVerification(null)
    setActiveWebApiReport(null)
    setActiveWebApiRetest(null)
    setFocusFindingId(null)
    setFocusReportId(null)
    setFocusEvidenceId(null)
    setFocusEgressId(null)
    setWorkspaceView('flow')
    setLastWorkspaceView('findings')
    setWebApiTaskError('')
    if (!webapiEnabled) return
    const id = chat.activeSessionID
    if (!id) return
    if (pendingFindingIdRef.current && pendingFindingIdRef.current.sessionID !== id) pendingFindingIdRef.current = null
    if (pendingReportIdRef.current && pendingReportIdRef.current.sessionID !== id) pendingReportIdRef.current = null
    if (pendingEvidenceIdRef.current && pendingEvidenceIdRef.current.sessionID !== id) pendingEvidenceIdRef.current = null
    if (pendingEgressIdRef.current && pendingEgressIdRef.current.sessionID !== id) pendingEgressIdRef.current = null
    if (pendingRepeaterRef.current && pendingRepeaterRef.current.sessionID !== id) pendingRepeaterRef.current = null
    let cancelled = false
    // 解析链任一终点落回 false（取消的旧解析不落，由新 effect 继续持有解析态）。
    const settle = () => { if (!cancelled) setSessionResolving(false) }
    // 报告 session：taskForSession 与验证/复测反查都不解析，只能经 reports?session_id= 反查；
    // 只有真实 404 算无报告，网络/服务端错误可见。
    const resolveReport = async () => {
      try {
        const report = await getWebApiReportBySession(id)
        if (cancelled) return
        if (report.session_id === id) setActiveWebApiReport(report)
      } catch (rerr: unknown) {
        if (cancelled) return
        if (!(rerr instanceof APIError) || rerr.status !== 404) {
          setWebApiTaskError(rerr instanceof Error ? rerr.message : String(rerr))
        }
      }
      settle()
    }
    // 复测 session：taskForSession 回父任务 200，验证反查 404 后先试复测再落报告。
    const resolveRetest = async () => {
      try {
        const retest = await getWebApiRetestBySession(id)
        if (cancelled) return
        if (retest.session_id === id) {
          setActiveWebApiRetest(retest)
          setWorkspaceView('flow')
        }
        settle()
      } catch (rterr: unknown) {
        if (cancelled) return
        setActiveWebApiRetest(null)
        setWorkspaceView('flow')
        // 只有真实 404 算无复测；网络/服务端错误可见，不静默吞掉。无复测时再试报告。
        if (!(rterr instanceof APIError) || rterr.status !== 404) {
          setWebApiTaskError(rterr instanceof Error ? rterr.message : String(rterr))
          settle()
          return
        }
        await resolveReport()
      }
    }
    const resolveVerification = async () => {
      try {
        const verification = await getWebApiVerificationBySession(id)
        if (cancelled) return
        if (verification.session_id === id) {
          setActiveWebApiVerification(verification)
          setWorkspaceView('flow')
        }
        settle()
      } catch (verr: unknown) {
        if (cancelled) return
        setActiveWebApiVerification(null)
        setWorkspaceView('flow')
        // 只有真实 404 算无验证；网络/服务端错误可见，不静默吞掉。无验证时再试复测/报告。
        if (!(verr instanceof APIError) || verr.status !== 404) {
          setWebApiTaskError(verr instanceof Error ? verr.message : String(verr))
          settle()
          return
        }
        await resolveRetest()
      }
    }
    getWebApiTaskBySession(id)
      .then((task) => {
        if (cancelled) return
        setWorkspaceView('flow')
        if (task.initial_session_id === id) {
          setActiveWebApiTask(task)
          if (pendingFindingIdRef.current?.sessionID === id) {
            setFocusFindingId(pendingFindingIdRef.current.findingID)
            setWorkspaceView('findings')
            pendingFindingIdRef.current = null
          } else if (pendingReportIdRef.current?.sessionID === id) {
            setFocusReportId(pendingReportIdRef.current.reportID)
            setWorkspaceView('reports')
            pendingReportIdRef.current = null
          } else if (pendingEvidenceIdRef.current?.sessionID === id) {
            setFocusEvidenceId(pendingEvidenceIdRef.current.evidenceID)
            setWorkspaceView('traffic')
            pendingEvidenceIdRef.current = null
          } else if (pendingEgressIdRef.current?.sessionID === id) {
            setFocusEgressId(pendingEgressIdRef.current.egressID)
            setWorkspaceView('traffic')
            pendingEgressIdRef.current = null
          } else if (pendingRepeaterRef.current?.sessionID === id) {
            insertRepeaterDraft(task.id, pendingRepeaterRef.current.draft)
            setWorkspaceView('repeater')
            pendingRepeaterRef.current = null
          }
          settle()
        } else {
          // 验证/复测 session 被后端 taskForSession 回父 Task 200：只读查回该记录显示 Bar，不再等 404。
          void resolveVerification()
        }
      })
      .catch(async (err: unknown) => {
        if (cancelled) return
        // 只有真实 404 才当普通会话/验证/复测/报告会话；其它错误可见，不全 catch 静默隐藏。
        if (err instanceof APIError && err.status !== 404) {
          setWebApiTaskError(err instanceof Error ? err.message : String(err))
          settle()
          return
        }
        if (err instanceof APIError && err.status === 404) {
          // 非任务会话：按验证 session 只读查回固定来源/结果，404 再试复测、再试报告反查。
          await resolveVerification()
          return
        }
        // 网络/超时等非 APIError 不吞掉，保持可见。
        setWebApiTaskError(err instanceof Error ? err.message : String(err))
        settle()
      })
    return () => { cancelled = true }
  }, [webapiEnabled, chat.activeSessionID])

  // 验证 Bar 首次 result 可能为 null：沿原生执行结束变化做只读轮询，直到出现真实判读。
  const refreshActiveVerification = useCallback(async () => {
    const verification = activeWebApiVerification
    if (!verification || verification.session_id !== chat.activeSessionID || verification.result) return
    try {
      const fresh = await getWebApiVerificationBySession(verification.session_id)
      if (fresh.session_id !== chat.activeSessionID) return
      setActiveWebApiVerification((current) =>
        current && current.verification_id === fresh.verification_id ? fresh : current)
    } catch { /* 轮询失败不覆盖已有；下一次再试 */ }
  }, [activeWebApiVerification, chat.activeSessionID])
  usePolling(refreshActiveVerification, 5000,
    webapiEnabled && !!activeWebApiVerification && activeWebApiVerification.session_id === chat.activeSessionID && !activeWebApiVerification.result)

  // 报告 Bar 首次可能尚无草稿：只读轮询详情，直到报告会话写入草稿（has_draft）。
  const refreshActiveReport = useCallback(async () => {
    const report = activeWebApiReport
    if (!report || report.session_id !== chat.activeSessionID || report.has_draft) return
    try {
      const fresh = await getWebApiReportBySession(report.session_id)
      if (fresh.session_id !== chat.activeSessionID) return
      setActiveWebApiReport((current) => current && current.report_id === fresh.report_id ? fresh : current)
    } catch { /* 轮询失败不覆盖已有；下一次再试 */ }
  }, [activeWebApiReport, chat.activeSessionID])
  usePolling(refreshActiveReport, 8000,
    webapiEnabled && !!activeWebApiReport && activeWebApiReport.session_id === chat.activeSessionID && !activeWebApiReport.has_draft)

  // 复测 Bar 首次 result 可能为 null：沿原生执行结束变化做只读轮询，直到出现真实结论。
  const refreshActiveRetest = useCallback(async () => {
    const retest = activeWebApiRetest
    if (!retest || retest.session_id !== chat.activeSessionID || retest.result) return
    try {
      const fresh = await getWebApiRetestBySession(retest.session_id)
      if (fresh.session_id !== chat.activeSessionID) return
      setActiveWebApiRetest((current) =>
        current && current.retest_id === fresh.retest_id ? fresh : current)
    } catch { /* 轮询失败不覆盖已有；下一次再试 */ }
  }, [activeWebApiRetest, chat.activeSessionID])
  usePolling(refreshActiveRetest, 5000,
    webapiEnabled && !!activeWebApiRetest && activeWebApiRetest.session_id === chat.activeSessionID && !activeWebApiRetest.result)
  const openSettings = useCallback((section: 'llm' | 'jev' = 'llm') => services.panels.open('settings', { section }), [services])
  const openIOAConsole = useCallback((target?: IOAConsoleTarget) => services.panels.open('ioa', { target }), [services])

  const refreshStatus = useCallback(async () => {
    const [statusResult, configResult] = await Promise.allSettled([getStatus(), getConfigStatus()])
    if (statusResult.status === 'fulfilled') setServerStatus(statusResult.value)
    if (configResult.status === 'fulfilled') {
      const profiles = configResult.value.llm?.providers ?? []
      setLLMProfiles(profiles)
      setActiveLLMProfile(configResult.value.llm?.activeProfile || profiles[0]?.id || '')
    }
  }, [])

  useEffect(() => {
    refreshStatus()
  }, [refreshStatus])

  // Keep the header (model + agent count + health base) fresh without a reload.
  usePolling(refreshStatus, 30000)

  // 页面导航：离开当前会话、写 URL（?page=）、切页并关闭移动端抽屉。
  // leaveSession 不改 URL，统一由这里 pushState；工作区沿用 /sessions/<id>。
  const navigate = useCallback((next: AppPage) => {
    chat.leaveSession()
    setChatWorkspace(false)
    window.history.pushState({}, '', '/?page=' + next)
    setPage(next)
    setVulnCardKey(null)
    if (window.matchMedia('(max-width: 767px)').matches) setSidebarOpen(false)
  }, [chat])

  // 任务策略「管理 →」：离开会话并打开审批页规则页签，按本任务筛选。
  const openApprovalRulesForTask = useCallback((taskID: string) => {
    chat.leaveSession()
    setChatWorkspace(false)
    window.history.pushState({}, '', '/?page=approvals&tab=rules&scope=task&scope_id=' + encodeURIComponent(taskID))
    setPage('approvals')
    setVulnCardKey(null)
    if (window.matchMedia('(max-width: 767px)').matches) setSidebarOpen(false)
  }, [chat])

  // 模型页「审批 → 规则」：离开会话并打开审批页规则页签（不带任务范围）。
  const openApprovalRules = useCallback(() => {
    chat.leaveSession()
    setChatWorkspace(false)
    window.history.pushState({}, '', '/?page=approvals&tab=rules')
    setPage('approvals')
    setVulnCardKey(null)
    if (window.matchMedia('(max-width: 767px)').matches) setSidebarOpen(false)
  }, [chat])

  // 打开漏洞卡：pushState 带键，浏览器后退回到漏洞列表。
  const openVulnCard = useCallback((key: string) => {
    if (!key) return
    chat.leaveSession()
    window.history.pushState({}, '', '/?page=vulns&vuln=' + encodeURIComponent(key))
    setPage('vulns')
    setVulnCardKey(key)
    if (window.matchMedia('(max-width: 767px)').matches) setSidebarOpen(false)
  }, [chat])

  // 浏览器后退/前进：根路径按 ?page 恢复页面（会话路由由 useChatSession 的监听处理）。
  useEffect(() => {
    const applyPage = () => {
      if (window.location.pathname !== '/') return
      const params = new URLSearchParams(window.location.search)
      const value = params.get('page')
      const nextPage = IMPLEMENTED_PAGES.includes(value as AppPage) ? value as AppPage : 'overview'
      setPage(nextPage)
      setVulnCardKey(nextPage === 'vulns' ? params.get('vuln') : null)
    }
    window.addEventListener('popstate', applyPage)
    return () => window.removeEventListener('popstate', applyPage)
  }, [])

  // 用户手动折叠/展开：持久化到 localStorage。进入/离开会话不改变侧栏状态。
  const toggleSidebarCollapsed = useCallback(() => {
    setSidebarCollapsed((prev) => {
      const next = !prev
      window.localStorage.setItem(sidebarCollapsedStorageKey, String(next))
      return next
    })
  }, [])

  const workspaceActive = !!chat.activeSessionID

  // Sources for the chat composer's "@" picker: CSTX assets, plus IOA
  // nodes/messages. Both refresh when the timeline advances — a finished scan or
  // agent turn often means new assets landed or new IOA traffic was exchanged.
  const [scoNodes, setScoNodes] = useState<SCONode[]>([])
  const [ioaAvailable, setIoaAvailable] = useState(false)
  const ioaEnabled = capabilityManifest?.capabilities.some(item => item.id === 'ioa') || ioaAvailable
  const [ioaNodes, setIoaNodes] = useState<IOANode[]>([])
  const [ioaMessages, setIoaMessages] = useState<IOAMessage[]>([])
  const [composerSeed, setComposerSeed] = useState(EMPTY_SEED)

  const refreshSCONodes = useCallback(async () => {
    if (!scanEnabled) { setScoNodes([]); return }
    try {
      const { items: data } = await listSCONodes()
      setScoNodes(data)
    } catch { /* non-critical */ }
  }, [scanEnabled])

  const refreshIOA = useCallback(async () => {
    try {
      const overview = await getIOAOverview()
      setIoaAvailable(true)
      setIoaNodes(overview.nodes)
      setIoaMessages(overview.messages)
    } catch { setIoaAvailable(false) }
  }, [])

  useEffect(() => {
    if (!scanEnabled) { setScoNodes([]); return }
    void refreshSCONodes()
    const unsubscribe = subscribeCSTXChanges(() => { void refreshSCONodes() })
    return unsubscribe
  }, [refreshSCONodes, scanEnabled])
  // Refresh mentionables when scans finish (timeline changes often signal new results)
  useEffect(() => {
    if (scanEnabled) void syncCSTXArtifacts().catch(() => {})
    void refreshIOA()
  }, [chat.timeline.length, refreshIOA, scanEnabled])

  const mentionables = useMemo(() => assetMentionables(scoNodes), [scoNodes])

  const handleAssetSendToChat = useCallback((text: string) => {
    setComposerSeed({ text, nonce: Date.now() })
  }, [])

  // Always render the picker: even with no assets or IOA traffic yet, the File
  // category (attach) is available inside a live session, so "@" is never a
  // dead key. The picker itself decides which category tabs to show.
  const renderMentionPopup = useCallback(
    (api: MentionPopupApi) => (
      <MentionPicker {...api} nodes={scoNodes} ioaNodes={ioaNodes} ioaMessages={ioaMessages} />
    ),
    [scoNodes, ioaNodes, ioaMessages],
  )

  const model = serverStatus?.llmModel || ''
  const handleSwitchLLM = useCallback(async (profileID: string) => {
    if (!profileID || profileID === activeLLMProfile) return
    setSwitchingLLM(true)
    try {
      const next = await activateLLMProfile(profileID)
      setLLMProfiles(next.llm?.providers ?? [])
      setActiveLLMProfile(next.llm?.activeProfile || profileID)
      await refreshStatus()
    } catch {
      openSettings()
    } finally {
      setSwitchingLLM(false)
    }
  }, [activeLLMProfile, refreshStatus, openSettings])
  const activeSession = chat.activeSessionRecord?.session?.id === chat.activeSessionID ? chat.activeSessionRecord : chat.sessions.find((s) => s.session?.id === chat.activeSessionID) || null
  // The open session's bound agent has dropped off the live roster (its node
  // exited / the hub restarted). The transcript still shows, but a new turn
  // can't be dispatched until it reconnects — surface that in the chat panel.
  const activeAgentOffline = !!activeSession && !isSessionAgentOnline(activeSession, chat.agents)
  const activeNodeIsLocalModel = isLocalModelAgent(chat.agents.find((a) => a.hello?.nodeId === activeSession?.session?.nodeId))

  // On phones the sidebar is an overlay drawer (see SessionList); entering a
  // conversation or terminal should dismiss it so the content isn't left covered.
  // No-op at md+ where the sidebar is a docked rail that shares the row.
  function closeSidebarOnMobile() {
    if (typeof window !== 'undefined' && window.matchMedia('(max-width: 767px)').matches) {
      setSidebarOpen(false)
    }
  }

  function handleOpenTerminal(nodeID: string) {
    services.panels.open('agents', { focusNodeID: nodeID })
    chat.selectNode(nodeID)
    closeSidebarOnMobile()
  }

  function handleSelectSession(id: string) {
    if (activeToolPanel === 'agents') services.panels.close()
    setChatWorkspace(false)
    chat.selectSession(id)
    closeSidebarOnMobile()
  }

  // 对话页：打开普通对话 / 新建普通对话。沿用原生会话流程，只额外记住来源页。
  function handleOpenChat(id: string) {
    if (activeToolPanel === 'agents') services.panels.close()
    setChatWorkspace(true)
    chat.selectSession(id)
    closeSidebarOnMobile()
  }

  function handleNewChat(nodeID: string) {
    if (!nodeID) return
    if (activeToolPanel === 'agents') services.panels.close()
    setChatWorkspace(true)
    chat.createSession(nodeID)
    closeSidebarOnMobile()
  }

  function handleCreateSession(nodeID: string) {
    if (activeToolPanel === 'agents') services.panels.close()
    setChatWorkspace(false)
    chat.createSession(nodeID)
    closeSidebarOnMobile()
  }

  // 资产视图 → 任务：离开资产视图并打开任务初始会话。
  function openTaskSession(sessionID: string) {
    // 服务端刚发起的会话尚未进入本地列表；先拉取，侧栏即时可见并高亮。
    void chat.refreshSessions()
    handleSelectSession(sessionID)
  }

  // 验证/报告/复测会话顶栏的返回：回到其所属任务（S1 session-kinds 的
  // task_session_id → 打开任务初始会话）；取不到归属时回任务页。
  const handleBackToParentTask = useCallback(async () => {
    const id = activeSessionIDRef.current
    if (!id) { navigate('tasks'); return }
    try {
      const items = await getWebApiSessionKinds([id])
      const target = items[id]?.task_session_id
      if (activeSessionIDRef.current !== id) return
      if (target) openTaskSession(target)
      else navigate('tasks')
    } catch {
      navigate('tasks')
    }
  }, [navigate])

  // 从验证 session 返回原候选：定位到父任务 finding，而不是只给侧栏说明。
  async function handleReturnToFinding() {    if (!activeWebApiVerification) return
    const verification = activeWebApiVerification
    try {
      const parent = await getWebApiTask(verification.task_id)
      if (activeSessionIDRef.current !== verification.session_id) return
      pendingFindingIdRef.current = { sessionID: parent.initial_session_id, findingID: verification.finding_id }
      setActiveWebApiVerification(null)
      void chat.selectSession(parent.initial_session_id)
    } catch (err) {
      if (activeSessionIDRef.current === verification.session_id) setWebApiTaskError(err instanceof Error ? err.message : String(err))
    }
  }

  // 从报告 session 返回报告视图：定位到父任务报告并选中该报告，而不是只给侧栏说明。
  async function handleReturnToReport() {
    if (!activeWebApiReport) return
    const report = activeWebApiReport
    try {
      const parent = await getWebApiTask(report.task_id)
      if (activeSessionIDRef.current !== report.session_id) return
      pendingReportIdRef.current = { sessionID: parent.initial_session_id, reportID: report.report_id }
      setActiveWebApiReport(null)
      void chat.selectSession(parent.initial_session_id)
    } catch (err) {
      if (activeSessionIDRef.current === report.session_id) setWebApiTaskError(err instanceof Error ? err.message : String(err))
    }
  }

  // 从复测 session 返回原候选：定位到父任务 finding，而不是只给侧栏说明。
  async function handleReturnToFindingFromRetest() {
    if (!activeWebApiRetest) return
    const retest = activeWebApiRetest
    try {
      const parent = await getWebApiTask(retest.task_id)
      if (activeSessionIDRef.current !== retest.session_id) return
      pendingFindingIdRef.current = { sessionID: parent.initial_session_id, findingID: retest.finding_id }
      setActiveWebApiRetest(null)
      void chat.selectSession(parent.initial_session_id)
    } catch (err) {
      if (activeSessionIDRef.current === retest.session_id) setWebApiTaskError(err instanceof Error ? err.message : String(err))
    }
  }

  useLayoutEffect(() => {
    services.workbench.publish({ chat, serverStatus, capabilityIDs, ioaEnabled, observationCount: observations.length,
      assetCount: scoNodes.length, refreshStatus, refreshAssets: refreshSCONodes, sendToChat: handleAssetSendToChat })
  })
  useLayoutEffect(() => () => { services.workbench.set(null) }, [services])

  // 渲染兜底：即使 effect 尚未执行，也绝不把旧 Task/流量挂到新 session 下。
  const webApiTaskActive = webapiEnabled && !!activeWebApiTask && activeWebApiTask.initial_session_id === chat.activeSessionID
  const webApiVerificationActive = webapiEnabled && !!activeWebApiVerification && activeWebApiVerification.session_id === chat.activeSessionID
  const webApiReportActive = webapiEnabled && !!activeWebApiReport && activeWebApiReport.session_id === chat.activeSessionID
  const webApiRetestActive = webapiEnabled && !!activeWebApiRetest && activeWebApiRetest.session_id === chat.activeSessionID
  // 执行时间线数据：验证/报告/复测/任务会话的「执行」视图都显示（纯函数派生）。
  const executionSessionActive = webApiTaskActive || webApiVerificationActive || webApiReportActive || webApiRetestActive
  // 当前执行视图所属任务：任务会话取 Task；验证/复测/报告会话从各自详情回父任务。
  const executionTaskId = webApiTaskActive && activeWebApiTask
    ? activeWebApiTask.id
    : webApiVerificationActive && activeWebApiVerification
      ? activeWebApiVerification.task_id
      : webApiReportActive && activeWebApiReport
        ? activeWebApiReport.task_id
        : webApiRetestActive && activeWebApiRetest
          ? activeWebApiRetest.task_id
          : null
  const executionTaskIdRef = useRef<string | null>(executionTaskId)
  executionTaskIdRef.current = executionTaskId
  // 审批记录：pending 列表判定 live pending 的任务归属；全部记录补全已决行终态。
  // 只读轮询（10s，页面隐藏暂停），任务切换时同步清空，避免旧任务的行闪入。
  const refreshExecutionApprovals = useCallback(async () => {
    const taskId = executionTaskIdRef.current
    if (!taskId) return
    try {
      const [pending, all] = await Promise.all([
        listWebApiTaskApprovals(taskId, { status: 'pending', limit: 200 }),
        listWebApiTaskApprovals(taskId, { limit: 200 }),
      ])
      if (executionTaskIdRef.current !== taskId) return
      setExecutionApprovalData({ taskId, pendingCount: pending.pending_count, pending: pending.items, records: all.items })
    } catch {
      // 轮询失败保留上一次数据；下一次再试。
    }
  }, [])
  useEffect(() => {
    setExecutionApprovalData(EMPTY_APPROVAL_DATA)
    void refreshExecutionApprovals()
  }, [executionTaskId, refreshExecutionApprovals])
  usePolling(() => { void refreshExecutionApprovals() }, 10000, webapiEnabled && executionTaskId !== null)
  const executionApprovals = executionApprovalData.taskId && executionApprovalData.taskId === executionTaskId
    ? executionApprovalData
    : EMPTY_APPROVAL_DATA
  // 归属判定：审批记录的 operation_id、session_id/review_session_id 命中本任务即保留；
  // 刚落库前的新挂起以当前执行视图会话兜底（记录接口允许短暂滞后，见 POLICY 已知限制）。
  const executionPendingReviews = useMemo(() => {
    const operationIDs = new Set(executionApprovals.pending.map((item) => item.operation_id))
    const sessionIDs = new Set<string>()
    for (const item of executionApprovals.pending) {
      if (item.session_id) sessionIDs.add(item.session_id)
      if (item.review_session_id) sessionIDs.add(item.review_session_id)
      if (item.parent_session_id) sessionIDs.add(item.parent_session_id)
    }
    const activeID = chat.activeSessionID || ''
    return Object.entries(guardrails.bySession).flatMap(([sessionId, reviews]) => reviews.map((review) => (
      review.sessionId === sessionId ? review : { ...review, sessionId }
    ))).filter((review) => {
      if (review.operation?.operationId && operationIDs.has(review.operation.operationId)) return true
      if (review.sessionId && sessionIDs.has(review.sessionId)) return true
      return !!activeID && review.sessionId === activeID
    })
  }, [executionApprovals, guardrails.bySession, chat.activeSessionID])
  const executionData = useMemo(
    () => (executionSessionActive
      ? buildExecutionTimeline(
        chat.aopEvents,
        executionPendingReviews,
        guardrails.unavailable[chat.activeSessionID || ''] !== true,
        executionApprovals.records,
      )
      : null),
    [executionSessionActive, chat.aopEvents, executionPendingReviews, guardrails.unavailable, chat.activeSessionID, executionApprovals.records],
  )
  // 执行视图置顶待审批卡的批准/拒绝：从 live reviews 找回原 Review 走 guardrails.resolve。
  // 子 Agent 的审批挂在父会话的 Pending 列表里（review_session_id），先按该会话找，
  // 再退到全部会话按 operationId 查找。
  const resolveExecutionApproval = useCallback(async (approval: ExecutionApproval, approve: boolean) => {
    const operationId = approval.id
    const primaryId = approval.reviewSessionId || approval.sessionId
    let sessionId = primaryId
    let review = (guardrails.bySession[primaryId] || []).find((item) => item.operation?.operationId === operationId)
    if (!review) {
      for (const [candidateId, reviews] of Object.entries(guardrails.bySession)) {
        const found = reviews.find((item) => item.operation?.operationId === operationId)
        if (found) { sessionId = candidateId; review = found; break }
      }
    }
    if (!review) throw new Error('审批已不在待处理列表，请刷新后查看最新状态。')
    await guardrails.resolve(sessionId, review, approve)
    // 终态立即回读审批记录，徽标计数与已决行不用等到下一次轮询。
    void refreshExecutionApprovals()
  }, [guardrails, refreshExecutionApprovals])
  // 顶栏“待审批 N”：切到执行视图（时间线）并发出定位信号，由时间线滚到第一条待审批。
  const handleLocatePendingApproval = useCallback(() => {
    setWorkspaceView('execution')
    setPendingApprovalFocusTick((tick) => tick + 1)
  }, [])

  // 时间线「在流量中查看」：切换流量视图并定位该 evidence（模式同 focusFindingId）。
  const handleViewEvidence = useCallback((taskId: string, evidenceId: string) => {
    if (!activeWebApiTask || activeWebApiTask.id !== taskId) return
    setFocusEvidenceId(evidenceId)
    setWorkspaceView('traffic')
  }, [activeWebApiTask])

  // 出口记录证据（wx_…）：切换流量视图并交给面板选中该条（面板再切到“工具出口”来源）。
  const handleViewEgress = useCallback((evidenceId: string) => {
    setFocusEgressId(evidenceId)
    setWorkspaceView('traffic')
  }, [])

  // 时间线「查看候选」：切换候选视图并定位该 finding。
  const handleViewFinding = useCallback((findingId: string) => {
    setFocusFindingId(findingId)
    setWorkspaceView('findings')
  }, [])

  // 活动流「查看报告」（UI-A1）：切报告视图并定位该报告。
  const handleViewReport = useCallback((reportId: string) => {
    setFocusReportId(reportId)
    setWorkspaceView('reports')
  }, [])

  // 活动流「查看探索方向」：切黑板视图并定位该 Oracle（子 Agent 会话不打开）。
  const handleViewOracle = useCallback((oracleId: string) => {
    setFocusOracleId(oracleId)
    setWorkspaceView('board')
  }, [])
  const handleOracleFocusConsumed = useCallback(() => setFocusOracleId(null), [])

  // 全局用量 Dialog 点击任务行：关闭 Dialog，按 task_id 解析出任务初始会话后打开该任务。
  const handleOpenUsageTask = useCallback(async (taskID: string) => {
    if (!taskID) return
    setUsageDialogOpen(false)
    try {
      const task = await getWebApiTask(taskID)
      void chat.selectSession(task.initial_session_id)
    } catch (err) {
      setWebApiTaskError(err instanceof Error ? err.message : String(err))
    }
  }, [chat.selectSession])

  // 审计页展开行“打开任务”：按 task_id 解析初始会话后打开（同用量对话框）。
  const handleOpenAuditTask = useCallback(async (taskID: string) => {
    if (!taskID) return
    try {
      const task = await getWebApiTask(taskID)
      void chat.selectSession(task.initial_session_id)
    } catch (err) {
      setWebApiTaskError(err instanceof Error ? err.message : String(err))
    }
  }, [chat.selectSession])

  // 全局漏洞页打开任务候选：按 task_id 解析初始会话，再经 pendingFindingIdRef
  // 在任务工作区切到候选视图并定位（同 handleReturnToFinding）。
  const handleOpenTaskFinding = useCallback(async (taskID: string, findingID: string) => {
    try {
      const task = await getWebApiTask(taskID)
      pendingFindingIdRef.current = { sessionID: task.initial_session_id, findingID }
      void chat.selectSession(task.initial_session_id)
    } catch (err) {
      setWebApiTaskError(err instanceof Error ? err.message : String(err))
    }
  }, [chat.selectSession])

  // 漏洞卡“在流量中查看”：按 task_id 解析初始会话，再经 pendingEvidenceIdRef
  // 在任务工作区切到流量视图并定位该条证据。
  const handleOpenTaskEvidence = useCallback(async (taskID: string, evidenceID: string) => {
    try {
      const task = await getWebApiTask(taskID)
      pendingEvidenceIdRef.current = { sessionID: task.initial_session_id, evidenceID }
      void chat.selectSession(task.initial_session_id)
    } catch (err) {
      setWebApiTaskError(err instanceof Error ? err.message : String(err))
    }
  }, [chat.selectSession])

  // 漏洞卡证据区的出口记录：按 task_id 解析初始会话，再经 pendingEgressIdRef
  // 在任务工作区切到流量视图并选中该条出口记录。
  const handleOpenTaskEgress = useCallback(async (taskID: string, egressID: string) => {
    try {
      const task = await getWebApiTask(taskID)
      pendingEgressIdRef.current = { sessionID: task.initial_session_id, egressID }
      void chat.selectSession(task.initial_session_id)
    } catch (err) {
      setWebApiTaskError(err instanceof Error ? err.message : String(err))
    }
  }, [chat.selectSession])

  // 流量证据“发送到重放”：追加标签并切重放视图（当前任务工作区内直接完成）。
  const handleSendToRepeater = useCallback((draft: RepeaterDraft) => {
    if (!activeWebApiTask) return
    insertRepeaterDraft(activeWebApiTask.id, draft)
    setWorkspaceView('repeater')
  }, [activeWebApiTask])

  // 漏洞卡关键请求“发送到重放”：按 task_id 解析初始会话，任务加载后追加标签并切重放视图。
  const handleOpenTaskRepeater = useCallback(async (taskID: string, draft: RepeaterDraft) => {
    try {
      const task = await getWebApiTask(taskID)
      pendingRepeaterRef.current = { sessionID: task.initial_session_id, draft }
      void chat.selectSession(task.initial_session_id)
    } catch (err) {
      setWebApiTaskError(err instanceof Error ? err.message : String(err))
    }
  }, [chat.selectSession])

  // 全局报告页打开报告：按 task_id 解析初始会话，再经 pendingReportIdRef
  // 在任务工作区切到报告视图并选中该报告（同 handleReturnToReport）。
  const handleOpenTaskReport = useCallback(async (taskID: string, reportID: string) => {
    try {
      const task = await getWebApiTask(taskID)
      pendingReportIdRef.current = { sessionID: task.initial_session_id, reportID }
      void chat.selectSession(task.initial_session_id)
    } catch (err) {
      setWebApiTaskError(err instanceof Error ? err.message : String(err))
    }
  }, [chat.selectSession])

  // 全局漏洞页点资产条目：打开资产页并定位漏洞库中该条（自动展开）。
  const handleOpenAssetVuln = useCallback((assetID: string, vulnID: string) => {
    setFocusAssetId(assetID)
    setFocusVulnId(vulnID)
    navigate('assets')
  }, [navigate])

  // 资产漏洞库打开漏洞卡：记下资产与条目，浏览器后退回资产页时重新选中该资产并停在漏洞库。
  const openVulnFromAsset = useCallback((assetID: string, key: string) => {
    if (assetID) {
      setFocusAssetId(assetID)
      setFocusVulnId(key)
    }
    openVulnCard(key)
  }, [openVulnCard])

  return (
    <ThemeProvider initial={getInitialTheme()} storageKey="cyber-theme" className="aspect-theme-root h-full text-foreground font-sans antialiased">
    <TooltipProvider delayDuration={300}>
      <div className="flex h-[100dvh] overflow-hidden" data-cyber-product={effectiveManifest?.product || 'cyber-harness'} data-cyber-capabilities={effectiveManifest?.capabilities.map(item => item.id).join(',') || 'core'}>
        <AppSidebar
          open={sidebarOpen}
          collapsed={sidebarCollapsed}
          page={page}
          activePage={workspaceActive ? (chatWorkspace ? 'chats' : 'tasks') : page}
          countsRevision={sidebarCountsRevision}
          webapiEnabled={webapiEnabled}
          agents={chat.agents}
          services={services}
          llmProfiles={llmProfiles}
          activeLLMProfile={activeLLMProfile}
          fallbackModel={model}
          switchingLLM={switchingLLM}
          onSwitchLLM={handleSwitchLLM}
          serverURL={serverStatus?.serverUrl}
          version={serverStatus?.version}
          connectionProfiles={effectiveManifest?.profiles}
          pendingApprovalItems={pendingApprovalItems}
          approvalsRequested={approvalsRequested}
          onApprovalsRequestedConsumed={() => setApprovalsRequested(false)}
          onResolvePending={resolvePendingApproval}
          onViewSession={handleSelectSession}
          onNavigate={navigate}
          onToggleCollapsed={toggleSidebarCollapsed}
          onCloseDrawer={() => setSidebarOpen(false)}
          onOpenUsage={() => setUsageDialogOpen(true)}
        />

        <main className={chat.activeSessionID
          ? 'workspace-surface flex min-h-0 min-w-0 flex-1 flex-col overflow-hidden'
          : 'flex min-h-0 min-w-0 flex-1 flex-col overflow-hidden'}>
          {allTenantsView && (
            <div className="flex h-8 shrink-0 items-center gap-2 border-b border-border bg-muted/60 px-3 text-[12px] leading-4 text-muted-foreground">
              <span className="min-w-0 flex-1 truncate">{tc('shell.tenantViewBanner')}</span>
              <button
                type="button"
                onClick={() => {
                  setSidebarOpen(true)
                  window.setTimeout(() => window.dispatchEvent(new Event('wscyber:focus-tenant')), 0)
                }}
                className="shrink-0 font-medium text-[var(--brand-primary)] transition-colors hover:underline focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-primary/40"
              >
                {tc('shell.tenantViewChoose')}
              </button>
            </div>
          )}
          {viewingOtherWorkspace && (
            <div className="flex h-8 shrink-0 items-center gap-2 border-b border-warning/40 bg-warning/10 px-3 text-[12px] leading-4 text-warning">
              <AlertTriangle className="h-3.5 w-3.5 shrink-0" aria-hidden />
              <span className="min-w-0 flex-1 truncate">{tc('workspace.otherBanner', { name: currentWorkspaceOwner })}</span>
              <button
                type="button"
                onClick={() => { if (myWorkspace) void switchTenant(myWorkspace.id) }}
                className="shrink-0 font-medium text-[var(--brand-primary)] transition-colors hover:underline focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-primary/40"
              >
                {tc('workspace.backToMine')}
              </button>
            </div>
          )}
          {chat.activeSessionID ? (
            webapiEnabled && sessionResolving ? (
              <div className="flex flex-1 items-center justify-center">
                <Loader2 className="h-5 w-5 animate-spin text-muted-foreground" />
              </div>
            ) : (
            <>
            {webApiTaskError && (
              <div className="flex shrink-0 items-center gap-2 border-b border-warning/40 bg-warning/10 px-4 py-1.5 text-xs text-warning">
                <AlertTriangle className="h-3.5 w-3.5 shrink-0" />
                <span className="min-w-0 truncate">{tc('webapi.loadTaskFailed')}：{webApiTaskError}</span>
              </div>
            )}
            {webApiTaskActive && activeWebApiTask && (
              <WebApiTaskBar
                task={activeWebApiTask}
                onPolicySaved={setActiveWebApiTask}
                onScenarioSaved={setActiveWebApiTask}
                onOpenAsset={webapiEnabled ? (assetId) => { setFocusAssetId(assetId); navigate('assets') } : undefined}
                onBack={() => navigate('tasks')}
                view={workspaceView}
                onViewChange={setWorkspaceView}
                lastWorkspaceView={lastWorkspaceView}
                counts={webApiViewCounts}
                pendingApprovals={executionApprovals.pendingCount}
                onLocatePending={handleLocatePendingApproval}
                running={chat.busy}
                onManageRules={openApprovalRulesForTask}
              />
            )}
            {webApiVerificationActive && activeWebApiVerification && (
              <WebApiVerificationBar
                verification={activeWebApiVerification}
                onReturnToFinding={handleReturnToFinding}
                onBack={handleBackToParentTask}
                modeTabs={<ExecutionModeTabs view={workspaceView === 'flow' ? 'flow' : 'execution'} onChange={setWorkspaceView} />}
              />
            )}
            {webApiReportActive && activeWebApiReport && (
              <WebApiReportBar
                report={activeWebApiReport}
                onReturnToReport={handleReturnToReport}
                onBack={handleBackToParentTask}
                modeTabs={<ExecutionModeTabs view={workspaceView === 'flow' ? 'flow' : 'execution'} onChange={setWorkspaceView} />}
              />
            )}
            {webApiRetestActive && activeWebApiRetest && (
              <WebApiRetestBar
                retest={activeWebApiRetest}
                onReturnToFinding={handleReturnToFindingFromRetest}
                onBack={handleBackToParentTask}
                modeTabs={<ExecutionModeTabs view={workspaceView === 'flow' ? 'flow' : 'execution'} onChange={setWorkspaceView} />}
              />
            )}
            {!executionSessionActive && (
              <div className="flex h-12 shrink-0 items-center gap-2 border-b border-border bg-background px-3">
                <Button type="button" variant="ghost" size="icon-sm" onClick={() => navigate(chatWorkspace ? 'chats' : 'tasks')} aria-label={tc(chatWorkspace ? 'shell.backToChats' : 'shell.backToTasks')} title={tc(chatWorkspace ? 'shell.backToChats' : 'shell.backToTasks')} className="shrink-0 text-muted-foreground">
                  <ArrowLeft className="h-4 w-4" />
                </Button>
                <span className="min-w-0 truncate text-[13px] font-medium text-foreground">{activeSession?.session?.title || tc('shell.sessionFallback')}</span>
              </div>
            )}
            {/* 视图行：左侧任务导航列已取消，面板独占整行（纯列方向）。 */}
            <div className="webapi-task-row flex min-h-0 min-w-0 flex-1 flex-col overflow-hidden">
            {webApiTaskActive && activeWebApiTask && WORKSPACE_VIEWS.includes(workspaceView) ? (
              /* 工作区：左二级导航 + 当前子面板；黑板/控制流/时间线不在框架内。 */
              <WebApiWorkspaceFrame view={workspaceView} onViewChange={setWorkspaceView} counts={webApiViewCounts}>
                {workspaceView === 'traffic' ? (
                  <WebApiEvidencePanel
                    task={activeWebApiTask}
                    focusEvidenceId={focusEvidenceId}
                    onFocusConsumed={() => setFocusEvidenceId(null)}
                    focusEgressId={focusEgressId}
                    onEgressFocusConsumed={() => setFocusEgressId(null)}
                    onSendToRepeater={handleSendToRepeater}
                  />
                ) : workspaceView === 'repeater' ? (
                  <WebApiRepeaterPanel key={activeWebApiTask.id} task={activeWebApiTask} />
                ) : workspaceView === 'findings' ? (
                  <WebApiFindingsPanel
                    task={activeWebApiTask}
                    onStartVerification={chat.startWebApiVerification}
                    onStartRetest={chat.startWebApiRetest}
                    onViewExecution={chat.selectSession}
                    verificationLaunch={chat.verificationLaunch}
                    onDismissVerificationLaunch={chat.dismissVerificationLaunch}
                    onResetVerificationLaunch={chat.resetVerificationLaunch}
                    retestLaunch={chat.retestLaunch}
                    onDismissRetestLaunch={chat.dismissRetestLaunch}
                    onResetRetestLaunch={chat.resetRetestLaunch}
                    focusFindingId={focusFindingId}
                    onFocusConsumed={() => setFocusFindingId(null)}
                    onVerificationStarted={bumpWebApiCountsRevision}
                    onRetestStarted={bumpWebApiCountsRevision}
                    onViewEgress={handleViewEgress}
                  />
                ) : workspaceView === 'vulns' ? (
                  <WebApiTaskVulnsPanel
                    task={activeWebApiTask}
                    onOpenGlobalVuln={openVulnCard}
                    onViewEvidence={handleViewEvidence}
                    onViewEgress={handleViewEgress}
                    onViewFinding={handleViewFinding}
                    onViewRepeater={handleSendToRepeater}
                    onOpenTaskFinding={handleOpenTaskFinding}
                    onOpenTaskEvidence={handleOpenTaskEvidence}
                    onOpenTaskEgress={handleOpenTaskEgress}
                    onOpenTaskRepeater={handleOpenTaskRepeater}
                    onOpenSession={openTaskSession}
                    onOpenAssetVuln={handleOpenAssetVuln}
                    onOpenIntegrations={() => navigate('integrations')}
                  />
                ) : workspaceView === 'reports' ? (
                  <WebApiReportsPanel
                    task={activeWebApiTask}
                    onStartReport={chat.startWebApiReport}
                    onViewExecution={chat.selectSession}
                    reportLaunch={chat.reportLaunch[activeWebApiTask.id] ?? null}
                    onDismissReportLaunch={() => chat.dismissReportLaunch(activeWebApiTask.id)}
                    onResetReportLaunch={() => chat.resetReportLaunch(activeWebApiTask.id)}
                    onRetryReportLaunch={(items) => chat.startWebApiReport({ taskID: activeWebApiTask.id, items })}
                    focusReportId={focusReportId}
                    onFocusConsumed={() => setFocusReportId(null)}
                    onReportStarted={bumpWebApiCountsRevision}
                  />
                ) : (
                  <WebApiUsagePanel task={activeWebApiTask} onViewExecution={chat.selectSession} />
                )}
              </WebApiWorkspaceFrame>
            ) : webApiTaskActive && activeWebApiTask && workspaceView === 'board' ? (
              <WebApiBoardPanel
                task={activeWebApiTask}
                onViewFinding={handleViewFinding}
                onViewEvidence={(evidenceId) => handleViewEvidence(activeWebApiTask.id, evidenceId)}
                onOpenSession={(sessionID) => { void chat.selectSession(sessionID) }}
                onCountsChanged={bumpWebApiCountsRevision}
                focusOracleId={focusOracleId}
                onFocusConsumed={handleOracleFocusConsumed}
              />
            ) : executionSessionActive && workspaceView === 'flow' ? (
              <ChatPanel
                flowSplit
                resolveExtension={services.slots.resolve}
                extensionRevision={extensionRevision}
                timeline={chat.timeline}
                guardrailUnavailable={guardrails.unavailable[chat.activeSessionID || ''] === true}
                guardrailReviews={guardrails.bySession[chat.activeSessionID || ''] || []}
                onResolveGuardrail={(review, approve) => guardrails.resolve(chat.activeSessionID!, review, approve)}
                aopEvents={chat.aopEvents}
                isThinking={chat.isThinking}
                isBusy={chat.busy}
                canPause={chat.canPause}
                error={chat.error}
                activeSessionID={chat.activeSessionID}
                hasActiveSession={chat.activeSessionID !== null}
                agentOffline={activeAgentOffline}
                agentName={activeSession?.agentName}
                agents={chat.agents.map((a) => ({ nodeID: a.hello?.nodeId || '', name: a.hello?.name || '' }))}
                onCreateSession={handleCreateSession}
                onOpenTerminal={handleOpenTerminal}
                onOpenIOA={openIOAConsole}
                mentionables={mentionables}
                renderMentionPopup={renderMentionPopup}
                injectText={composerSeed}
                onSend={chat.sendMessage}
                ensureSession={chat.ensureSession}
                onPause={chat.cancelMessage}
                onClearError={chat.clearError}
                localModelActive={activeNodeIsLocalModel}
              />
            ) : executionSessionActive && webApiTaskActive && activeWebApiTask ? (
              /* 任务会话「时间线」＝业务活动流（UI-A1）；验证/复测/报告会话仍用执行时间线。 */
              <div className="flex min-h-0 min-w-0 flex-1 flex-col overflow-hidden">
                <WebApiActivityTimeline
                  taskId={activeWebApiTask.id}
                  researchSessionId={activeWebApiTask.initial_session_id}
                  running={chat.busy}
                  approvals={executionData?.pendingApprovals ?? []}
                  onResolveApproval={resolveExecutionApproval}
                  focusPendingTick={pendingApprovalFocusTick}
                  onViewEvidence={handleViewEvidence}
                  onViewFinding={handleViewFinding}
                  onViewReport={handleViewReport}
                  onViewOracle={handleViewOracle}
                  onOpenSession={(sessionID) => { void chat.selectSession(sessionID) }}
                />
                {/* 活动流下方保留原生 composer：与控制流模式同一组件与发送路径。 */}
                <ChatPanel
                  composerOnly
                  resolveExtension={services.slots.resolve}
                  extensionRevision={extensionRevision}
                  timeline={chat.timeline}
                  guardrailUnavailable={guardrails.unavailable[chat.activeSessionID || ''] === true}
                  guardrailReviews={guardrails.bySession[chat.activeSessionID || ''] || []}
                  onResolveGuardrail={(review, approve) => guardrails.resolve(chat.activeSessionID!, review, approve)}
                  aopEvents={chat.aopEvents}
                  isThinking={chat.isThinking}
                  isBusy={chat.busy}
                  canPause={chat.canPause}
                  error={chat.error}
                  activeSessionID={chat.activeSessionID}
                  hasActiveSession={chat.activeSessionID !== null}
                  agentOffline={activeAgentOffline}
                  agentName={activeSession?.agentName}
                  agents={chat.agents.map((a) => ({ nodeID: a.hello?.nodeId || '', name: a.hello?.name || '' }))}
                  onCreateSession={handleCreateSession}
                  onOpenTerminal={handleOpenTerminal}
                  onOpenIOA={openIOAConsole}
                  mentionables={mentionables}
                  renderMentionPopup={renderMentionPopup}
                  injectText={composerSeed}
                  onSend={chat.sendMessage}
                  ensureSession={chat.ensureSession}
                  onPause={chat.cancelMessage}
                  onClearError={chat.clearError}
                  localModelActive={activeNodeIsLocalModel}
                />
              </div>
            ) : executionSessionActive ? (
              <div className="flex min-h-0 min-w-0 flex-1 flex-col overflow-hidden">
                {executionData && executionData.entries.length > 0 ? (
                    <div className="flex min-h-0 min-w-0 flex-1 flex-col overflow-hidden">
                      <WebApiExecutionTimeline
                        data={executionData}
                        taskId={activeWebApiTask?.id}
                        onViewEvidence={handleViewEvidence}
                        onViewFinding={handleViewFinding}
                        onResolveApproval={resolveExecutionApproval}
                        focusPendingTick={pendingApprovalFocusTick}
                      />
                      {/* 时间线视图保留原生 composer：与控制流模式同一组件与发送路径，
                          发送后新事件追加到时间线（executionData 由会话事件驱动）。 */}
                      <ChatPanel
                        composerOnly
                        resolveExtension={services.slots.resolve}
                        extensionRevision={extensionRevision}
                        timeline={chat.timeline}
                        guardrailUnavailable={guardrails.unavailable[chat.activeSessionID || ''] === true}
                        guardrailReviews={guardrails.bySession[chat.activeSessionID || ''] || []}
                        onResolveGuardrail={(review, approve) => guardrails.resolve(chat.activeSessionID!, review, approve)}
                        aopEvents={chat.aopEvents}
                        isThinking={chat.isThinking}
                        isBusy={chat.busy}
                        canPause={chat.canPause}
                        error={chat.error}
                        activeSessionID={chat.activeSessionID}
                        hasActiveSession={chat.activeSessionID !== null}
                        agentOffline={activeAgentOffline}
                        agentName={activeSession?.agentName}
                        agents={chat.agents.map((a) => ({ nodeID: a.hello?.nodeId || '', name: a.hello?.name || '' }))}
                        onCreateSession={handleCreateSession}
                        onOpenTerminal={handleOpenTerminal}
                        onOpenIOA={openIOAConsole}
                        mentionables={mentionables}
                        renderMentionPopup={renderMentionPopup}
                        injectText={composerSeed}
                        onSend={chat.sendMessage}
                        ensureSession={chat.ensureSession}
                        onPause={chat.cancelMessage}
                        onClearError={chat.clearError}
                        localModelActive={activeNodeIsLocalModel}
                      />
                    </div>
                  ) : (
                    <div className="flex flex-1 flex-col overflow-hidden">
                      <div className="flex flex-1 items-center justify-center px-4 text-center text-sm text-muted-foreground">{tc('webapi.execNoEntries')}</div>
                      <ChatPanel
                        composerOnly
                        resolveExtension={services.slots.resolve}
                        extensionRevision={extensionRevision}
                        timeline={chat.timeline}
                        guardrailUnavailable={guardrails.unavailable[chat.activeSessionID || ''] === true}
                        guardrailReviews={guardrails.bySession[chat.activeSessionID || ''] || []}
                        onResolveGuardrail={(review, approve) => guardrails.resolve(chat.activeSessionID!, review, approve)}
                        aopEvents={chat.aopEvents}
                        isThinking={chat.isThinking}
                        isBusy={chat.busy}
                        canPause={chat.canPause}
                        error={chat.error}
                        activeSessionID={chat.activeSessionID}
                        hasActiveSession={chat.activeSessionID !== null}
                        agentOffline={activeAgentOffline}
                        agentName={activeSession?.agentName}
                        agents={chat.agents.map((a) => ({ nodeID: a.hello?.nodeId || '', name: a.hello?.name || '' }))}
                        onCreateSession={handleCreateSession}
                        onOpenTerminal={handleOpenTerminal}
                        onOpenIOA={openIOAConsole}
                        mentionables={mentionables}
                        renderMentionPopup={renderMentionPopup}
                        injectText={composerSeed}
                        onSend={chat.sendMessage}
                        ensureSession={chat.ensureSession}
                        onPause={chat.cancelMessage}
                        onClearError={chat.clearError}
                        localModelActive={activeNodeIsLocalModel}
                      />
                    </div>
                )}
              </div>
            ) : (
            <ChatPanel
              resolveExtension={services.slots.resolve}
              extensionRevision={extensionRevision}
              timeline={chat.timeline}
              guardrailUnavailable={guardrails.unavailable[chat.activeSessionID || ''] === true}
              guardrailReviews={guardrails.bySession[chat.activeSessionID || ''] || []}
              onResolveGuardrail={(review, approve) => guardrails.resolve(chat.activeSessionID!, review, approve)}
              aopEvents={chat.aopEvents}
              isThinking={chat.isThinking}
              isBusy={chat.busy}
              canPause={chat.canPause}
              error={chat.error}
              activeSessionID={chat.activeSessionID}
              hasActiveSession={chat.activeSessionID !== null}
              agentOffline={activeAgentOffline}
              agentName={activeSession?.agentName}
              agents={chat.agents.map((a) => ({ nodeID: a.hello?.nodeId || '', name: a.hello?.name || '' }))}
              onCreateSession={handleCreateSession}
              onOpenTerminal={handleOpenTerminal}
              onOpenIOA={openIOAConsole}
              mentionables={mentionables}
              renderMentionPopup={renderMentionPopup}
              injectText={composerSeed}
              onSend={chat.sendMessage}
              ensureSession={chat.ensureSession}
              onPause={chat.cancelMessage}
              onClearError={chat.clearError}
              localModelActive={activeNodeIsLocalModel}
            />
            )}
            </div>
            </>
            )
          ) : (
            <>
              {page === 'overview' && (
                <OverviewPage
                  onNavigate={navigate}
                  onOpenTask={openTaskSession}
                  onOpenAsset={(assetId) => { setFocusAssetId(assetId); navigate('assets') }}
                  onOpenAssetVuln={handleOpenAssetVuln}
                  onOpenTaskFinding={handleOpenTaskFinding}
                  onOpenVuln={openVulnCard}
                  onOpenUsage={() => setUsageDialogOpen(true)}
                  onOpenVulnsOverdue={() => { setVulnsOverdueRequested(true); navigate('vulns') }}
                  onOpenVulnsUnrated={() => { setVulnsUnratedRequested(true); navigate('vulns') }}
                  onOpenIntegrationsPending={() => { setIntegrationsPendingRequested(true); navigate('integrations') }}
                  onOpenApprovals={() => { setApprovalsRequested(true); setSidebarOpen(true) }}
                  pendingApprovalCount={pendingApprovalItems.length}
                  onNewTask={() => setTaskDialogOpen(true)}
                  noWorkspace={allTenantsView}
                  onOpenMenu={() => setSidebarOpen(true)}
                />
              )}
              {page === 'tasks' && (
                <TasksPage
                  webapiEnabled={webapiEnabled}
                  onOpenTask={openTaskSession}
                  onCreateTask={() => setTaskDialogOpen(true)}
                  noWorkspace={allTenantsView}
                  onOpenAsset={(assetId) => { setFocusAssetId(assetId); navigate('assets') }}
                  onOpenMenu={() => setSidebarOpen(true)}
                  onArchive={async (id, archived) => {
                    await chat.updateSession(id, { archived })
                    setSidebarCountsRevision((n) => n + 1)
                  }}
                  onTaskDeleted={() => setSidebarCountsRevision((n) => n + 1)}
                />
              )}
              {page === 'chats' && (
                <ChatsPage
                  agents={chat.agents}
                  onOpenChat={handleOpenChat}
                  onNewChat={handleNewChat}
                  onOpenMenu={() => setSidebarOpen(true)}
                />
              )}
              {page === 'vulns' && (
                webapiEnabled ? (
                  vulnCardKey ? (
                    <VulnCardPage
                      key={vulnCardKey}
                      vulnKey={vulnCardKey}
                      onBack={() => navigate('vulns')}
                      onSwitch={openVulnCard}
                      onOpenAssetVuln={handleOpenAssetVuln}
                      onOpenTaskFinding={handleOpenTaskFinding}
                      onOpenTaskEvidence={handleOpenTaskEvidence}
                      onOpenTaskEgress={handleOpenTaskEgress}
                      onSendToRepeater={handleOpenTaskRepeater}
                      onOpenSession={openTaskSession}
                      onOpenIntegrations={() => navigate('integrations')}
                      onOpenMenu={() => setSidebarOpen(true)}
                    />
                  ) : (
                    <VulnsPage
                      webapiEnabled={webapiEnabled}
                      onOpenVuln={openVulnCard}
                      onOpenMenu={() => setSidebarOpen(true)}
                      overdueRequested={vulnsOverdueRequested}
                      onOverdueRequestedConsumed={() => setVulnsOverdueRequested(false)}
                      unratedRequested={vulnsUnratedRequested}
                      onUnratedRequestedConsumed={() => setVulnsUnratedRequested(false)}
                    />
                  )
                ) : (
                  <Page>
                    <PageHeader title={tc('shell.navVulns')} onOpenMenu={() => setSidebarOpen(true)} menuLabel={tc('shell.openMenu')} />
                  </Page>
                )
              )}
              {page === 'reports' && (
                webapiEnabled ? (
                  <ReportsPage
                    webapiEnabled={webapiEnabled}
                    onOpenTaskReport={handleOpenTaskReport}
                    onOpenMenu={() => setSidebarOpen(true)}
                  />
                ) : (
                  <Page>
                    <PageHeader title={tc('shell.navReports')} onOpenMenu={() => setSidebarOpen(true)} menuLabel={tc('shell.openMenu')} />
                  </Page>
                )
              )}
              {page === 'assets' && (
                webapiEnabled ? (
                  <WebApiAssetsPanel
                    focusAssetId={focusAssetId}
                    focusVulnId={focusVulnId}
                    onFocusConsumed={() => setFocusAssetId(null)}
                    onFocusVulnConsumed={() => setFocusVulnId(null)}
                    onOpenTask={openTaskSession}
                    onOpenAssetVulnCard={openVulnFromAsset}
                    noWorkspace={allTenantsView}
                    onOpenMenu={() => setSidebarOpen(true)}
                  />
                ) : (
                  <Page>
                    <PageHeader title={tc('shell.navAssets')} onOpenMenu={() => setSidebarOpen(true)} menuLabel={tc('shell.openMenu')} />
                  </Page>
                )
              )}
              {page === 'models' && (
                <Page>
                  <PageHeader title={tc('shell.modelsTitle')} onOpenMenu={() => setSidebarOpen(true)} menuLabel={tc('shell.openMenu')}>
                    <Tooltip>
                      <TooltipTrigger asChild>
                        <button
                          type="button"
                          aria-label={tc('shell.modelsHelp')}
                          className="flex h-5 w-5 items-center justify-center rounded text-muted-foreground/70 transition-colors hover:text-foreground focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-primary/40"
                        >
                          <HelpCircle className="h-3.5 w-3.5" />
                        </button>
                      </TooltipTrigger>
                      <TooltipContent className="max-w-[300px] whitespace-normal text-left leading-relaxed">
                        {tc('shell.modelsHelp')}
                      </TooltipContent>
                    </Tooltip>
                  </PageHeader>
                  {/* 设置面板以页面模式内嵌：同一份内容 JSX，不渲染 Dialog/遮罩。 */}
                  <ConfigPanel
                    variant="page"
                    open
                    status={serverStatus}
                    capabilities={capabilityIDs}
                    initialSection="llm"
                    onClose={() => {}}
                    onSaved={() => { void refreshStatus() }}
                  />
                  <JudgeModelCard onOpenRules={openApprovalRules} />
                </Page>
              )}
              {page === 'nodes' && (
                <Page className="flex flex-col" contentClassName="flex min-h-0 flex-1 flex-col space-y-3">
                  <PageHeader title={tc('shell.nodesTitle')} onOpenMenu={() => setSidebarOpen(true)} menuLabel={tc('shell.openMenu')}>
                    <Tooltip>
                      <TooltipTrigger asChild>
                        <button
                          type="button"
                          aria-label={tc('shell.nodesHelp')}
                          className="flex h-5 w-5 items-center justify-center rounded text-muted-foreground/70 transition-colors hover:text-foreground focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-primary/40"
                        >
                          <HelpCircle className="h-3.5 w-3.5" />
                        </button>
                      </TooltipTrigger>
                      <TooltipContent className="max-w-[300px] whitespace-normal text-left leading-relaxed">
                        {tc('shell.nodesHelp')}
                      </TooltipContent>
                    </Tooltip>
                  </PageHeader>
                  {/* Agent 控制台以页面模式内嵌：同一份内容 JSX，不渲染 ToolDrawer。 */}
                  <AgentPanel variant="page" open agents={chat.agents} onClose={() => {}} />
                </Page>
              )}
              {page === 'proxies' && (
                webapiEnabled ? (
                  <NetworkProxyPage onOpenMenu={() => setSidebarOpen(true)} />
                ) : (
                  <Page>
                    <PageHeader title={tc('shell.proxiesTitle')} onOpenMenu={() => setSidebarOpen(true)} menuLabel={tc('shell.openMenu')} />
                  </Page>
                )
              )}
              {page === 'integrations' && (
                webapiEnabled ? (
                  <IntegrationsPage
                    onOpenSession={openTaskSession}
                    onOpenMenu={() => setSidebarOpen(true)}
                    presetFilter={integrationsPendingRequested ? 'pending_confirm' : null}
                    onPresetConsumed={() => setIntegrationsPendingRequested(false)}
                  />
                ) : (
                  <Page>
                    <PageHeader title={tc('shell.integrationsTitle')} onOpenMenu={() => setSidebarOpen(true)} menuLabel={tc('shell.openMenu')} />
                  </Page>
                )
              )}
              {page === 'approvals' && (
                webapiEnabled ? (
                  <ApprovalsPage
                    webapiEnabled={webapiEnabled}
                    pendingItems={pendingApprovalItems}
                    onResolvePending={resolvePendingApproval}
                    onOpenSession={handleSelectSession}
                    onOpenTask={(taskId) => { void handleOpenAuditTask(taskId) }}
                    onOpenMenu={() => setSidebarOpen(true)}
                    onOpenModels={() => navigate('models')}
                  />
                ) : (
                  <Page>
                    <PageHeader title={tc('shell.navApprovals')} onOpenMenu={() => setSidebarOpen(true)} menuLabel={tc('shell.openMenu')} />
                  </Page>
                )
              )}
              {page === 'audit' && (
                webapiEnabled ? (
                  <AuditPage
                    webapiEnabled={webapiEnabled}
                    onOpenTask={(taskId) => { void handleOpenAuditTask(taskId) }}
                    onOpenAsset={(assetId) => { setFocusAssetId(assetId); navigate('assets') }}
                    onOpenMenu={() => setSidebarOpen(true)}
                  />
                ) : (
                  <Page>
                    <PageHeader title={tc('shell.navAudit')} onOpenMenu={() => setSidebarOpen(true)} menuLabel={tc('shell.openMenu')} />
                  </Page>
                )
              )}
              {page === 'users' && (
                webapiEnabled && authSession?.user.role === 'admin' ? (
                  <UsersPage onOpenMenu={() => setSidebarOpen(true)} />
                ) : (
                  <Page>
                    <PageHeader title={tc('users.title')} onOpenMenu={() => setSidebarOpen(true)} menuLabel={tc('shell.openMenu')} />
                  </Page>
                )
              )}
            </>
          )}
        </main>
      </div>

      <WebApiTaskDialog open={taskDialogOpen} onClose={() => setTaskDialogOpen(false)} onSubmit={chat.startWebApiTask} />

      {webapiEnabled && (
        <WebApiUsageDialog open={usageDialogOpen} onClose={() => setUsageDialogOpen(false)} onOpenTask={handleOpenUsageTask} />
      )}

      {tenantChanged && (
        <div className="fixed inset-0 z-[100] flex items-center justify-center bg-black/50 p-4" role="alertdialog" aria-modal="true" aria-labelledby="tenant-changed-title">
          <div className="w-full max-w-[380px] rounded-lg border border-border bg-card p-5 shadow-elevated">
            <h2 id="tenant-changed-title" className="text-[16px] font-semibold text-foreground">{t('tenantChangedTitle')}</h2>
            <p className="mt-1.5 text-[13px] leading-6 text-muted-foreground">{t('tenantChangedReload')}</p>
            <div className="mt-4 flex justify-end">
              <Button type="button" onClick={() => window.location.reload()}>{t('tenantChangedReloadAction')}</Button>
            </div>
          </div>
        </div>
      )}

      <WorkbenchSlots services={services} name="shell.panels" />
    </TooltipProvider>
    </ThemeProvider>
  )
}

