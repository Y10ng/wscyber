import { useCallback, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { Page, PageHeader, FilterPills, type FilterPillItem } from './PageFrame'
import ApprovalsPendingTab from './ApprovalsPendingTab'
import ApprovalsLogTab from './ApprovalsLogTab'
import ApprovalsRulesTab from './ApprovalRulesTab'
import type { PendingItem } from './WebApiPendingApprovals'

export type ApprovalsTab = 'pending' | 'log' | 'rules'

function initialTab(): ApprovalsTab {
  if (typeof window === 'undefined') return 'pending'
  const value = new URLSearchParams(window.location.search).get('tab')
  return value === 'log' || value === 'rules' ? value : 'pending'
}

interface Props {
  webapiEnabled: boolean
  pendingItems: PendingItem[]
  onResolvePending: (item: PendingItem, approve: boolean) => Promise<void>
  onOpenSession: (sessionId: string) => void
  onOpenTask: (taskId: string) => void
  onOpenMenu: () => void
  /** 规则页“去配置 →”跳到模型页。 */
  onOpenModels?: () => void
}

// 审批中心（AP1）：待审批 / 审批记录 / 规则。页签写 URL（tab，刷新保持）。
export default function ApprovalsPage({
  webapiEnabled, pendingItems, onResolvePending, onOpenSession, onOpenTask, onOpenMenu, onOpenModels,
}: Props) {
  const { t } = useTranslation('chat')
  const [tab, setTab] = useState<ApprovalsTab>(initialTab)
  const [toast, setToast] = useState('')
  const [toastTimer, setToastTimer] = useState<number | null>(null)

  const showToast = useCallback((message: string) => {
    setToast(message)
    setToastTimer((current) => {
      if (current !== null) window.clearTimeout(current)
      return window.setTimeout(() => setToast(''), 2800)
    })
  }, [])

  const selectTab = (next: ApprovalsTab) => {
    const url = new URL(window.location.href)
    url.searchParams.set('page', 'approvals')
    url.searchParams.set('tab', next)
    window.history.replaceState({}, '', url)
    setTab(next)
  }

  const tabItems: FilterPillItem<ApprovalsTab>[] = [
    { key: 'pending', label: t('shell.approvalsTabPending'), count: pendingItems.length },
    { key: 'log', label: t('shell.approvalsTabLog') },
    { key: 'rules', label: t('shell.approvalsTabRules') },
  ]

  return (
    <div className="flex min-h-0 flex-1 flex-col overflow-hidden">
      <Page>
        <PageHeader title={t('shell.navApprovals')} onOpenMenu={onOpenMenu} menuLabel={t('shell.openMenu')}>
          <FilterPills items={tabItems} value={tab} onChange={selectTab} />
        </PageHeader>

        {tab === 'pending' && (
          <ApprovalsPendingTab
            items={pendingItems}
            onResolvePending={onResolvePending}
            onOpenSession={onOpenSession}
            onViewRules={() => selectTab('rules')}
            onToast={showToast}
          />
        )}
        {tab === 'log' && (
          <ApprovalsLogTab
            webapiEnabled={webapiEnabled}
            onOpenTask={onOpenTask}
            onOpenSession={onOpenSession}
            onToast={showToast}
          />
        )}
        {tab === 'rules' && (
          <ApprovalsRulesTab webapiEnabled={webapiEnabled} onToast={showToast} onOpenModels={onOpenModels} />
        )}
      </Page>

      {toast && (
        <div role="status" className="fixed bottom-5 right-5 z-50 rounded-md border border-border bg-card px-3 py-2 text-[12px] text-foreground shadow-lg">
          {toast}
        </div>
      )}
    </div>
  )
}
