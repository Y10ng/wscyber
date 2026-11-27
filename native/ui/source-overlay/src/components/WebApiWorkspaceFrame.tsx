import type { ReactNode } from 'react'
import { useTranslation } from 'react-i18next'
import { BarChart3, FileText, Globe, ListChecks, Send, ShieldAlert } from 'lucide-react'
import type { LucideIcon } from 'lucide-react'
import { cn } from '@cyber/theme'
import type { WebApiTaskViewCounts } from '../hooks/useWebApiTaskViewCounts'
import type { WebApiView } from './WebApiTaskBar'

interface Props {
  view: WebApiView
  onViewChange: (v: WebApiView) => void
  counts: WebApiTaskViewCounts
  children: ReactNode
}

interface NavItem {
  view: WebApiView
  labelKey: string
  icon: LucideIcon
  countKey: keyof WebApiTaskViewCounts | null
}

interface NavGroup {
  labelKey: string
  items: NavItem[]
}

// 工作区二级导航：结果（候选/漏洞/报告）· 可观测（流量）· 统计（用量）。
const GROUPS: NavGroup[] = [
  {
    labelKey: 'webapi.workspaceGroupResults',
    items: [
      { view: 'findings', labelKey: 'webapi.findings', icon: ListChecks, countKey: 'findings' },
      { view: 'vulns', labelKey: 'webapi.vulns', icon: ShieldAlert, countKey: null },
      { view: 'reports', labelKey: 'webapi.reports', icon: FileText, countKey: 'reports' },
    ],
  },
  {
    labelKey: 'webapi.workspaceGroupObservables',
    items: [
      { view: 'traffic', labelKey: 'webapi.traffic', icon: Globe, countKey: 'traffic' },
      { view: 'repeater', labelKey: 'webapi.repeater', icon: Send, countKey: null },
    ],
  },
  {
    labelKey: 'webapi.workspaceGroupStats',
    items: [
      { view: 'usage', labelKey: 'webapi.usageView', icon: BarChart3, countKey: null },
    ],
  },
]

/**
 * 任务「工作区」框架：左 188px 二级导航（<1024 收为顶部横向一行），右侧渲染子面板。
 * 子面板自带 workspace-canvas，由 index.css 去重内边距；计数由 App 单次请求传入。
 */
export default function WebApiWorkspaceFrame({ view, onViewChange, counts, children }: Props) {
  const { t } = useTranslation('chat')
  return (
    <div className="workspace-canvas workspace-frame flex min-h-0 min-w-0 flex-1 flex-row max-[1023px]:flex-col">
      <nav
        aria-label={t('webapi.workspaceTab')}
        className="workspace-card workspace-frame-nav flex w-[188px] shrink-0 flex-col gap-0.5 p-2 max-[1023px]:w-full max-[1023px]:flex-row max-[1023px]:items-center max-[1023px]:gap-0.5 max-[1023px]:overflow-x-auto max-[1023px]:p-1.5 max-[639px]:flex-wrap max-[639px]:gap-y-0.5"
      >
        {GROUPS.map((group, groupIndex) => (
          <div
            key={group.labelKey}
            className={cn(
              'flex flex-col gap-0.5 max-[1023px]:contents',
              groupIndex > 0 && 'border-t border-border/60 pt-1 max-[1023px]:border-0 max-[1023px]:pt-0',
            )}
          >
            <p className={cn(
              'px-2 pb-1 text-[11px] font-medium text-muted-foreground max-[1023px]:hidden',
              groupIndex === 0 ? 'pt-0' : 'pt-2',
            )}>
              {t(group.labelKey)}
            </p>
            {group.items.map((item) => {
              const active = view === item.view
              const count = item.countKey ? counts[item.countKey] : null
              const Icon = item.icon
              return (
                <button
                  key={item.view}
                  type="button"
                  aria-current={active ? 'page' : undefined}
                  onClick={() => onViewChange(item.view)}
                  className={cn(
                    'flex h-8 w-full items-center gap-2 rounded-md px-2 text-[13px] transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-primary/40',
                    'max-[1023px]:h-7 max-[1023px]:w-auto max-[1023px]:shrink-0 max-[1023px]:px-2.5',
                    active ? 'bg-primary/10 font-medium text-primary' : 'text-muted-foreground hover:bg-muted/40 hover:text-foreground',
                  )}
                >
                  <Icon className="h-4 w-4 shrink-0" aria-hidden="true" />
                  <span className="min-w-0 truncate">{t(item.labelKey)}</span>
                  {count !== null && (
                    <span className={cn('ml-auto font-mono text-[11px] tabular-nums', active ? 'text-primary' : 'text-muted-foreground')}>
                      {count}
                    </span>
                  )}
                </button>
              )
            })}
          </div>
        ))}
      </nav>
      <div className="workspace-frame-body flex min-h-0 min-w-0 flex-1 flex-col">{children}</div>
    </div>
  )
}
