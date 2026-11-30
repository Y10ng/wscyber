import { useCallback, useEffect, useRef, useState } from 'react'
import { useTranslation } from 'react-i18next'
import {
  Boxes, Building2, ChevronsUpDown, Cpu, FileText, Gauge, KeyRound, LayoutDashboard, ListChecks, LogOut, MessagesSquare, Network,
  PanelLeftClose, PanelLeftOpen, ScrollText, Server, ShieldAlert, ShieldCheck, UsersRound, Webhook,
} from 'lucide-react'
import type { LucideIcon } from 'lucide-react'
import {
  Button, Dialog, DialogContent, DialogTitle, DropdownMenu, DropdownMenuContent, DropdownMenuItem,
  DropdownMenuLabel, DropdownMenuSeparator, DropdownMenuTrigger,
  Select, SelectContent, SelectItem, SelectSeparator, SelectTrigger, SelectValue,
  ThemeToggle, Tooltip, TooltipContent, TooltipTrigger,
} from '@cyber/ui'
import { cn, useTheme } from '@cyber/theme'
import { showToast, useToastMessage } from '../lib/toast'
// 品牌区按设计稿使用蓝底盾牌图标；BrandLogo 组件保留给原生会话页，品牌位置不再出现 “Cyber” 字样。
import LanguageToggle from './LanguageToggle'
import QuickConnect from './QuickConnect'
import ChangePasswordForm from './ChangePasswordForm'
import { PendingApprovalsButton, type PendingItem } from './WebApiPendingApprovals'
import { listWebApiAssets, listWebApiGlobalVulns, listWebApiTaskList, logout, switchTenant, useAuthSession, type AgentView, type MyModelsView } from '../api'
import type { AuthSession } from '../runtime/auth'
import { WorkbenchSlots } from '../runtime/react'
import type { HubServices } from '../runtime/services'
import type { AppPage } from '../App'

function useIsMobile(): boolean {
  const [mobile, setMobile] = useState(() => typeof window !== 'undefined' && window.matchMedia('(max-width: 767px)').matches)
  useEffect(() => {
    const media = window.matchMedia('(max-width: 767px)')
    const apply = () => setMobile(media.matches)
    media.addEventListener('change', apply)
    return () => media.removeEventListener('change', apply)
  }, [])
  return mobile
}

interface NavDef {
  key: AppPage
  icon: LucideIcon
  labelKey: string
  enabled: boolean
  /** 计数来源：tasks = 任务列表 counts.all；assets = 未归档资产数；vulns = 新发现+仍存在；agents = 在线 agent 数；approvals = live 待审批数。 */
  count?: 'tasks' | 'assets' | 'agents' | 'vulns' | 'approvals'
}

// 漏洞 / 报告依赖 webapi capability；未启用时在渲染前过滤（下方 operationsNav）。
// 对话页用 session-kinds 区分任务会话，同样依赖 webapi。
const OPERATIONS_NAV: NavDef[] = [
  { key: 'overview', icon: LayoutDashboard, labelKey: 'shell.navOverview', enabled: true },
  { key: 'tasks', icon: ListChecks, labelKey: 'shell.navTasks', enabled: true, count: 'tasks' },
  { key: 'assets', icon: Boxes, labelKey: 'shell.navAssets', enabled: true, count: 'assets' },
  { key: 'vulns', icon: ShieldAlert, labelKey: 'shell.navVulns', enabled: true, count: 'vulns' },
  // AP1：审批中心（待审批数琥珀徽标）；依赖 webapi，未启用时过滤。
  { key: 'approvals', icon: ShieldCheck, labelKey: 'shell.navApprovals', enabled: true, count: 'approvals' },
  { key: 'reports', icon: FileText, labelKey: 'shell.navReports', enabled: true },
  { key: 'chats', icon: MessagesSquare, labelKey: 'shell.navChats', enabled: true },
]

const CONFIG_NAV: NavDef[] = [
  { key: 'models', icon: Cpu, labelKey: 'shell.navModels', enabled: true },
  { key: 'nodes', icon: Server, labelKey: 'shell.navNodes', enabled: true, count: 'agents' },
  { key: 'proxies', icon: Network, labelKey: 'shell.navProxies', enabled: true },
  { key: 'integrations', icon: Webhook, labelKey: 'shell.navIntegrations', enabled: true },
  { key: 'audit', icon: ScrollText, labelKey: 'shell.navAudit', enabled: true },
  // P7b：用户管理仅系统管理员可见（见下方 configNav 过滤）。
  { key: 'users', icon: UsersRound, labelKey: 'shell.navUsers', enabled: true },
]

interface AppSidebarProps {
  open: boolean
  collapsed: boolean
  page: AppPage
  /** 导航高亮用的页面；缺省同 page（任务工作区里 App 传 tasks）。 */
  activePage?: AppPage
  /** 外部数据变化信号（如任务归档）：变化时立即重取导航计数。 */
  countsRevision?: number
  webapiEnabled: boolean
  agents: AgentView[]
  services: HubServices
  /** P6d：自己的模型档（侧栏切换器只切自己的当前档）。 */
  myModels: MyModelsView | null
  switchingMyModel: boolean
  onSwitchMyModel: (profileID: string) => void
  onOpenModels: () => void
  serverURL: string | undefined
  version: string | undefined
  connectionProfiles: Array<{ id: string; title?: string }> | undefined
  pendingApprovalItems: PendingItem[]
  /** 总览“待审批操作”一次性请求：打开侧栏待审批 Popover。 */
  approvalsRequested: boolean
  onApprovalsRequestedConsumed: () => void
  onResolvePending: (item: PendingItem, approve: boolean) => Promise<void>
  onViewSession: (sessionID: string) => void
  onNavigate: (page: AppPage) => void
  onToggleCollapsed: () => void
  onCloseDrawer: () => void
  onOpenUsage: () => void
}

/**
 * 左侧固定菜单（docs/ui-shell.md §1/§2）：240px 展开 / 56px 图标栏；
 * 移动端为抽屉（<768px），由页面页头菜单按钮打开。
 */
export default function AppSidebar({
  open, collapsed, page, activePage, countsRevision = 0, webapiEnabled, agents, services,
  myModels, switchingMyModel, onSwitchMyModel, onOpenModels,
  serverURL, version, connectionProfiles,
  pendingApprovalItems, approvalsRequested, onApprovalsRequestedConsumed, onResolvePending, onViewSession,
  onNavigate, onToggleCollapsed, onCloseDrawer, onOpenUsage,
}: AppSidebarProps) {
  const { t } = useTranslation('chat')
  const { t: ts } = useTranslation('sidebar')
  const { isDark, toggle } = useTheme()
  const authSession = useAuthSession()
  const isAdmin = authSession?.user.role === 'admin'
  const [taskCount, setTaskCount] = useState<number | null>(null)
  const [assetCount, setAssetCount] = useState<number | null>(null)
  const [vulnCounts, setVulnCounts] = useState<{ total: number; new: number } | null>(null)
  const toast = useToastMessage()
  // 移动端是抽屉（不受折叠状态影响），桌面是固定栏（折叠为 56px 图标栏）。
  const mobile = useIsMobile()
  const rail = !mobile && collapsed
  const drawer = mobile && open
  // 视口切到移动端时收起抽屉，避免从桌面宽度缩小后遮罩卡在打开状态。
  useEffect(() => {
    if (mobile) onCloseDrawer()
    // 只在断点变化时触发；抽屉的打开/关闭由页头菜单按钮控制。
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [mobile])

  // 计数：挂载与页面变化时各请求一次；失败不显示数字（不显示假 0）。
  const loadCounts = useCallback(async () => {
    if (!webapiEnabled) return
    const [tasks, assets, vulns] = await Promise.allSettled([
      listWebApiTaskList({ limit: 1 }),
      listWebApiAssets(false),
      listWebApiGlobalVulns({ limit: 1 }),
    ])
    if (tasks.status === 'fulfilled') setTaskCount(tasks.value.counts.all)
    if (assets.status === 'fulfilled') setAssetCount(assets.value.length)
    if (vulns.status === 'fulfilled') {
      const counts = vulns.value.counts
      setVulnCounts({ total: counts.new + counts.present, new: counts.new })
    }
  }, [webapiEnabled])

  useEffect(() => { void loadCounts() }, [loadCounts, page, countsRevision])

  // 从工作区返回时导航计数可能已变化：在离开工作区后由 page 变化触发；同一页内
  // 的刷新（新建任务等）由侧栏本身低频重取兜底。
  useEffect(() => {
    const timer = window.setInterval(() => { void loadCounts() }, 60000)
    return () => window.clearInterval(timer)
  }, [loadCounts])

  const countOf = (source: NavDef['count']): number | null => {
    if (source === 'tasks') return taskCount
    if (source === 'assets') return assetCount
    if (source === 'vulns') return vulnCounts && vulnCounts.total > 0 ? vulnCounts.total : null
    if (source === 'approvals') return pendingApprovalItems.length > 0 ? pendingApprovalItems.length : null
    if (source === 'agents') return agents.length > 0 ? agents.length : null
    return null
  }
  // 漏洞计数在有新发现时用红色圆形徽章（NavGroup 内渲染）。
  // 集成（企业微信推送）与审计依赖 webapi capability；未启用时不显示入口。
  // P6d：普通用户也显示“我的模型”（只看/改自己的档）；节点与用户管理仍仅管理员。
  const configNav = (webapiEnabled ? CONFIG_NAV : CONFIG_NAV.filter(item => item.key !== 'proxies' && item.key !== 'integrations' && item.key !== 'audit' && item.key !== 'users'))
    .filter(item => isAdmin || (item.key !== 'nodes' && item.key !== 'users'))
  // 漏洞 / 报告 / 对话依赖 webapi capability；未启用时不显示入口。
  const operationsNav = webapiEnabled
    ? OPERATIONS_NAV
    : OPERATIONS_NAV.filter(item => item.key !== 'vulns' && item.key !== 'reports' && item.key !== 'chats' && item.key !== 'approvals')

  return (
    <>
      {open && (
        <button
          type="button"
          aria-label={ts('closeSidebarOverlay')}
          onClick={onCloseDrawer}
          className="fixed inset-0 z-30 bg-background/60 backdrop-blur-[1px] md:hidden"
        />
      )}
      <aside
        data-sidebar-collapsed={collapsed ? '' : undefined}
        className={cn(
          'shrink-0 flex-col border-r border-border bg-card transition-[width] duration-200 ease-in-out',
          mobile
            ? (drawer ? 'fixed inset-y-0 left-0 z-40 flex w-60 shadow-elevated' : 'hidden')
            : 'relative flex',
          !mobile && (collapsed ? 'w-14' : 'w-60'),
        )}
      >
        {/* 品牌区：图标方块 + 两行（产品名 / 副标题），折叠为图标栏时只留图标 */}
        <div className={cn('flex shrink-0', rail ? 'flex-col items-center justify-center gap-0.5 py-2' : 'items-center gap-2 px-3 py-2.5')}>
          <div className="flex h-7 w-7 shrink-0 items-center justify-center rounded-md bg-primary text-primary-foreground shadow-sm">
            <ShieldCheck className="h-4 w-4" aria-hidden />
          </div>
          {!rail && (
            <div className="min-w-0 flex-1 truncate">
              <div className="truncate text-[13px] font-semibold leading-tight text-foreground">WScyber</div>
              <div className="truncate text-[10.5px] text-muted-foreground">{t('shell.brandSubtitle')}</div>
            </div>
          )}
          <Tooltip>
            <TooltipTrigger asChild>
              <Button
                type="button"
                variant="ghost"
                size="icon-xs"
                onClick={onToggleCollapsed}
                aria-label={rail ? ts('expandSidebar') : ts('collapseSidebar')}
                className="shrink-0 text-muted-foreground"
              >
                {rail ? <PanelLeftOpen className="h-3.5 w-3.5" /> : <PanelLeftClose className="h-3.5 w-3.5" />}
              </Button>
            </TooltipTrigger>
            <TooltipContent side={rail ? 'right' : 'bottom'}>{rail ? ts('expandSidebar') : ts('collapseSidebar')}</TooltipContent>
          </Tooltip>
        </div>

        {/* 个人工作区（品牌下方、模型选择器上方）：只对管理员显示“查看”切换器；普通用户不显示任何工作区信息。 */}
        <div className={cn('shrink-0', rail ? 'flex justify-center px-2 pt-2' : 'px-2 pt-2')}>
          <WorkspaceSwitcher session={authSession} rail={rail} />
        </div>

        {/* 我的模型切换（整行，带状态圆点）；未配置时显示去配置入口。 */}
        {!rail && (
          <div className="shrink-0 px-2 pt-3">
            <MyModelSwitcher
              models={myModels}
              disabled={switchingMyModel}
              onChange={onSwitchMyModel}
              onOpenModels={onOpenModels}
            />
          </div>
        )}

        <nav aria-label={t('shell.navLabel')} className="min-h-0 flex-1 overflow-y-auto px-2 pb-2">
          <NavGroup title={t('shell.groupOperations')} items={operationsNav} collapsed={rail}
            activePage={activePage ?? page} countOf={countOf} vulnNew={vulnCounts?.new ?? 0} onNavigate={onNavigate} />
          <NavGroup title={t('shell.groupConfig')} items={configNav} collapsed={rail}
            activePage={activePage ?? page} countOf={countOf} vulnNew={vulnCounts?.new ?? 0} onNavigate={onNavigate} />
        </nav>

        {/* 底部：原生工具图标行（弱化）→ 待审批整行警示卡 → 账户区 → 主题 · 中/EN */}
        <div className="mt-auto shrink-0 border-t border-border pt-2">
          <div className={cn('flex gap-0.5 px-2 pb-1 opacity-70', rail ? 'flex-col items-center [&_button]:!w-9 [&_button]:!px-0 [&_button>span]:hidden' : 'flex-row flex-wrap items-center')}>
            <WorkbenchSlots services={services} name="shell.header.actions" />
            {/* P6b：QuickConnect 会取 agent-token（system 能力），仅管理员可见。 */}
            {isAdmin && <QuickConnect serverURL={serverURL} version={version} profiles={connectionProfiles} />}
          </div>
          <div className={cn('px-2 pb-2', rail && 'flex flex-col items-center')}>
            <div className={cn(rail && '[&_button]:w-9 [&_button]:justify-center [&_button]:px-0 [&_button>span]:hidden')}>
              <PendingApprovalsButton items={pendingApprovalItems} onResolve={onResolvePending} onViewSession={onViewSession}
                openRequested={approvalsRequested} onOpenRequestedConsumed={onApprovalsRequestedConsumed}
                onOpenPage={() => onNavigate('approvals')} />
            </div>
          </div>
          <div className={cn('px-2 pb-1', rail && 'flex justify-center')}>
            <AccountMenu session={authSession} rail={rail} onPasswordChanged={() => showToast(t('shell.accountPasswordChanged'))} />
          </div>
          <div className={cn(
            'flex items-center justify-between gap-0.5 px-2 py-1 pb-[max(0.5rem,env(safe-area-inset-bottom))]',
            rail && 'flex-col',
          )}>
            <div data-sidebar-theme-toggle>
              <ThemeToggle isDark={isDark} onToggle={toggle} size="sm" toLightLabel={ts('switchToLight')} toDarkLabel={ts('switchToDark')} />
            </div>
            <LanguageToggle />
            <div className={cn('flex items-center gap-0.5', rail && 'flex-col')}>
              {webapiEnabled && (
                <Tooltip>
                  <TooltipTrigger asChild>
                    <Button type="button" variant="ghost" size="icon-xs" aria-label={t('shell.usage')} onClick={onOpenUsage} className="text-muted-foreground hover:text-foreground">
                      <Gauge className="h-3.5 w-3.5" />
                    </Button>
                  </TooltipTrigger>
                  <TooltipContent>{t('shell.usage')}</TooltipContent>
                </Tooltip>
              )}
            </div>
          </div>
        </div>
        {toast && (
          <div role="status" className="fixed bottom-4 right-4 z-[60] rounded-md border border-border bg-card px-3 py-2 text-[13px] text-foreground shadow-elevated">
            {toast}
          </div>
        )}
      </aside>
    </>
  )
}

function NavGroup({ title, items, collapsed, activePage, countOf, vulnNew, onNavigate }: {
  title: string
  items: NavDef[]
  collapsed: boolean
  activePage: AppPage
  countOf: (source: NavDef['count']) => number | null
  /** 漏洞新发现数：>0 时在总数旁显示红色圆形徽章。 */
  vulnNew: number
  onNavigate: (page: AppPage) => void
}) {
  const { t } = useTranslation('chat')
  const visible = items.filter((item) => item.enabled)
  if (visible.length === 0) return null
  return (
    <div className="pt-2">
      {!collapsed && <div className="px-2 pb-1 pt-3 text-[10.5px] font-semibold uppercase tracking-wider text-muted-foreground">{title}</div>}
      <div className="space-y-0.5">
        {visible.map((item) => {
          const Icon = item.icon
          const active = activePage === item.key
          const count = countOf(item.count)
          const label = t(item.labelKey)
          const button = (
            <button
              type="button"
              aria-current={active ? 'page' : undefined}
              onClick={() => onNavigate(item.key)}
              className={cn(
                'group flex h-8 w-full items-center gap-2.5 rounded-md px-2.5 text-left text-[13px] font-medium transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-primary/40',
                active
                  ? 'bg-[var(--brand-soft)] text-[var(--brand-primary)]'
                  : 'text-secondary-foreground hover:bg-muted/60 hover:text-foreground',
                collapsed && 'justify-center px-0',
              )}
            >
              <Icon className="h-4 w-4 shrink-0" />
              {!collapsed && <span className="min-w-0 flex-1 truncate">{label}</span>}
              {!collapsed && count !== null && item.key === 'approvals' ? (
                <span className="ml-auto shrink-0 rounded bg-warning/15 px-1.5 text-[10.5px] font-semibold leading-4 tabular text-warning" title={t('shell.navApprovals')}>
                  {count}
                </span>
              ) : !collapsed && count !== null && (
                item.count === 'vulns' && vulnNew > 0 ? (
                  <span className="ml-auto flex shrink-0 items-center gap-1">
                    <span className="text-[11px] tabular text-muted-foreground">{count}</span>
                    <span
                      className="rounded-full bg-[var(--st-new-dot)] px-1.5 text-[10.5px] font-semibold leading-4 tabular text-white"
                      title={t('shell.vulnStatusNew')}
                    >{vulnNew}</span>
                  </span>
                ) : (
                  <span className="ml-auto shrink-0 text-[11px] tabular text-muted-foreground">{count}</span>
                )
              )}
            </button>
          )
          return collapsed ? (
            <Tooltip key={item.key}>
              <TooltipTrigger asChild>{button}</TooltipTrigger>
              <TooltipContent side="right">{count !== null ? `${label} · ${count}` : label}</TooltipContent>
            </Tooltip>
          ) : <div key={item.key}>{button}</div>
        })}
      </div>
    </div>
  )
}

/**
 * P6d：侧栏“我的模型”切换器。只用当前用户自己的档（getMyModels），切换走
 * setMyActiveModel；未配置（且未使用平台默认）时显示“未配置模型 · 去配置”。
 */
export function MyModelSwitcher({
  models,
  disabled,
  onChange,
  onOpenModels,
}: {
  models: MyModelsView | null
  disabled: boolean
  onChange: (profileID: string) => void
  onOpenModels: () => void
}) {
  const { t } = useTranslation('chat')
  if (!models) {
    return <span className="block truncate px-1 text-[11px] text-muted-foreground">{t('shell.myModelLoading')}</span>
  }
  const items = models.items
  const active = models.active_profile_id || items.find((item) => item.active)?.id || ''
  if (items.length === 0 || !active) {
    const usingPlatform = items.length === 0 && models.source === 'platform' && !!models.effective
    const label = usingPlatform
      ? `${t('shell.myModelSourcePlatform')} · ${models.effective?.model || models.effective?.name || ''}`
      : t('shell.myModelUnconfiguredShort')
    return (
      <button
        type="button"
        onClick={onOpenModels}
        className="flex h-8 w-full items-center gap-1.5 rounded-md border border-border bg-muted/60 px-2.5 text-xs text-foreground shadow-none transition-colors hover:border-primary/50 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-primary/40"
      >
        <span aria-hidden className={cn('h-2 w-2 shrink-0 rounded-full', usingPlatform ? 'bg-emerald-500' : 'bg-warning')} />
        <span className="min-w-0 flex-1 truncate text-left font-medium">{label}</span>
        <span className="shrink-0 text-[11px] font-medium text-primary">{t('shell.myModelGoConfigure')}</span>
      </button>
    )
  }
  return (
    <Select value={active} onValueChange={onChange} disabled={disabled}>
      <SelectTrigger
        aria-label={t('shell.myModelSwitchLabel')}
        className="h-8 w-full gap-1.5 rounded-md border-border bg-muted/60 px-2.5 text-xs text-foreground shadow-none transition-colors hover:border-primary/50"
      >
        <span aria-hidden className="h-2 w-2 shrink-0 rounded-full bg-emerald-500" />
        <SelectValue placeholder={t('shell.myModelSwitchLabel')} className="min-w-0 flex-1 truncate text-left font-medium" />
      </SelectTrigger>
      <SelectContent align="start">
        {items.map((profile) => (
          <SelectItem key={profile.id} value={profile.id}>
            {profile.name || profile.model || profile.provider}
            {profile.model && profile.name !== profile.model ? ` · ${profile.model}` : ''}
          </SelectItem>
        ))}
      </SelectContent>
    </Select>
  )
}
/**
 * 个人工作区切换器（TENANCY §16）：只对管理员显示。
 * 选项顺序：我的工作区（带“我的”小标）→ 全部用户 → 分隔线 → 其余用户的工作区。
 * 进入他人工作区时触发器底色改 warning，提醒当前不在自己的空间。
 */
function WorkspaceSwitcher({ session, rail }: { session: AuthSession | null; rail: boolean }) {
  const { t } = useTranslation('chat')
  const [error, setError] = useState('')
  const triggerRef = useRef<HTMLButtonElement>(null)
  // 全部用户视图横条里的“切换查看”：聚焦本下拉（App 用窗口事件解耦侧栏）。
  useEffect(() => {
    const focus = () => triggerRef.current?.focus()
    window.addEventListener('wscyber:focus-tenant', focus)
    return () => window.removeEventListener('wscyber:focus-tenant', focus)
  }, [])

  if (!session || session.user.role !== 'admin') return null
  const tenants = session.tenants ?? []
  const myTenant = tenants.find((tenant) => tenant.mine)
    ?? tenants.find((tenant) => tenant.id === session.user.workspace_id)
  const others = tenants.filter((tenant) => tenant.id !== myTenant?.id && tenant.owner_user && !tenant.archived)
  const current = session.tenant
  const viewingOther = !!current && current.mine !== true
  const ownerName = current?.owner_user?.display_name || current?.name || ''
  const triggerLabel = !current
    ? t('workspace.allUsers')
    : current.mine
      ? t('workspace.mine')
      : t('workspace.view', { name: ownerName })

  async function changeTenant(value: string) {
    setError('')
    const target = value === ALL_USERS ? '' : value
    if (target === (session?.tenant?.id ?? '')) return
    try {
      await switchTenant(target)
    } catch (err) {
      setError(err instanceof Error ? err.message : t('shell.tenantSwitchFailed'))
    }
  }

  const labelBody = (owner: { display_name: string; username: string; disabled: boolean }) => (
    <span className="flex min-w-0 flex-col">
      <span className="flex min-w-0 items-center gap-1.5">
        <span className="min-w-0 truncate text-[13px]">{owner.display_name}</span>
        {owner.disabled && (
          <span className="shrink-0 text-[10.5px] text-muted-foreground">{t('workspace.disabled')}</span>
        )}
      </span>
      <span className="truncate text-[11px] leading-4 text-muted-foreground">{owner.username}</span>
    </span>
  )

  return (
    <div>
      <Select value={current?.id ?? ALL_USERS} onValueChange={(value) => { void changeTenant(value) }}>
        <SelectTrigger
          ref={triggerRef}
          aria-label={t('workspace.switchView')}
          className={cn(
            'h-9 w-full gap-2 rounded-md border-border px-2 text-[13px] text-foreground shadow-none transition-colors hover:border-primary/50',
            viewingOther ? 'border-warning/40 bg-warning/10' : 'bg-muted/60',
            rail && 'w-9 justify-center px-0 [&>span]:hidden',
          )}
        >
          <Building2 className={cn('h-4 w-4 shrink-0', viewingOther ? 'text-warning' : 'text-muted-foreground')} aria-hidden="true" />
          <SelectValue className="min-w-0 flex-1 truncate text-left font-medium">{triggerLabel}</SelectValue>
        </SelectTrigger>
        <SelectContent align="start">
          {myTenant && (
            <SelectItem value={myTenant.id}>
              <span className="flex min-w-0 items-center gap-1.5">
                <span className="truncate">{t('workspace.mine')}</span>
                <span className="shrink-0 rounded bg-[var(--brand-soft)] px-1 text-[10.5px] font-medium text-[var(--brand-primary)]">
                  {t('workspace.mineBadge')}
                </span>
              </span>
            </SelectItem>
          )}
          <SelectItem value={ALL_USERS}>{t('workspace.allUsers')}</SelectItem>
          {others.length > 0 && <SelectSeparator className="bg-border" />}
          {others.map((tenant) => (
            <SelectItem key={tenant.id} value={tenant.id}>
              {labelBody(tenant.owner_user!)}
            </SelectItem>
          ))}
        </SelectContent>
      </Select>
      {error && !rail && <p className="mt-1 px-1 text-[11px] leading-4 text-destructive">{error}</p>}
    </div>
  )
}

const ALL_USERS = '*'

/**
 * 账户区（TENANCY §8）：头像 + 显示名 + 角色/工作区；菜单含修改口令与登出。
 * 折叠态只显示头像，tooltip 为显示名。
 */
function AccountMenu({ session, rail, onPasswordChanged }: {
  session: AuthSession | null
  rail: boolean
  onPasswordChanged: () => void
}) {
  const { t } = useTranslation('chat')
  const [dialogOpen, setDialogOpen] = useState(false)
  if (!session) return null
  const displayName = session.user.display_name || session.user.username
  const initial = Array.from(displayName.trim())[0] ?? '?'
  // P7b：普通用户侧栏不显示任何工作区信息，只显示角色。
  const subtitle = session.user.role === 'admin' ? t('shell.accountAdmin') : t('users.roleUser')
  const avatar = (
    <span className="flex h-8 w-8 shrink-0 items-center justify-center rounded-full bg-primary/10 text-[13px] font-semibold text-primary">
      {initial}
    </span>
  )

  return (
    <>
      <DropdownMenu>
        <DropdownMenuTrigger asChild>
          {rail ? (
            <Tooltip>
              <TooltipTrigger asChild>
                <button type="button" aria-label={t('shell.accountMenu')} className="flex h-9 w-9 items-center justify-center rounded-md text-muted-foreground transition-colors hover:bg-muted/60 hover:text-foreground">
                  {avatar}
                </button>
              </TooltipTrigger>
              <TooltipContent side="right">{subtitle ? `${displayName} · ${subtitle}` : displayName}</TooltipContent>
            </Tooltip>
          ) : (
            <button
              type="button"
              className="flex w-full items-center gap-2 rounded-md px-1.5 py-1 text-left transition-colors hover:bg-muted/60 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-primary/40"
            >
              {avatar}
              <span className="min-w-0 flex-1">
                <span className="block truncate text-[13px] font-medium leading-tight text-foreground">{displayName}</span>
                <span className="block truncate text-[11px] leading-4 text-muted-foreground">{subtitle}</span>
              </span>
              <ChevronsUpDown className="h-3.5 w-3.5 shrink-0 text-muted-foreground" aria-hidden="true" />
            </button>
          )}
        </DropdownMenuTrigger>
        <DropdownMenuContent side={rail ? 'right' : 'top'} align={rail ? 'start' : 'start'} className="w-56">
          <DropdownMenuLabel className="font-normal">
            <span className="block truncate text-[13px] font-medium text-foreground">{displayName}</span>
            <span className="block truncate text-[11px] text-muted-foreground">
              {session.user.username}{subtitle ? ` · ${subtitle}` : ''}
            </span>
          </DropdownMenuLabel>
          <DropdownMenuSeparator />
          <DropdownMenuItem onSelect={() => setDialogOpen(true)}>
            <KeyRound className="mr-2 h-4 w-4" aria-hidden="true" />
            {t('shell.accountChangePassword')}
          </DropdownMenuItem>
          <DropdownMenuSeparator />
          <DropdownMenuItem onSelect={() => { void logout() }} className="text-destructive focus:text-destructive">
            <LogOut className="mr-2 h-4 w-4" aria-hidden="true" />
            {t('shell.accountLogout')}
          </DropdownMenuItem>
        </DropdownMenuContent>
      </DropdownMenu>

      <Dialog open={dialogOpen} onOpenChange={setDialogOpen}>
        <DialogContent className="max-w-[420px] gap-0 p-0">
          <div className="border-b border-border px-5 py-4 pr-12">
            <DialogTitle className="text-[16px] font-semibold leading-6">{t('shell.accountChangePassword')}</DialogTitle>
            <p className="mt-0.5 text-[12px] leading-5 text-muted-foreground">{t('shell.accountChangePasswordHint')}</p>
          </div>
          <div className="px-5 py-5">
            <ChangePasswordForm
              username={session.user.username}
              autoFocus
              onSuccess={() => { setDialogOpen(false); onPasswordChanged() }}
            />
          </div>
        </DialogContent>
      </Dialog>
    </>
  )
}
