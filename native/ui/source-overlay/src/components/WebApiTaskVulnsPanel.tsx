import { useCallback, useEffect, useRef, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { ChevronLeft, ChevronRight, ExternalLink, Loader2, RefreshCw } from 'lucide-react'
import { Button, Tooltip, TooltipContent, TooltipTrigger } from '@cyber/ui'
import { listWebApiGlobalVulns, type WebApiGlobalVuln, type WebApiTask } from '../api'
import { formatDateTime } from '../lib/time'
import type { RepeaterDraft } from '../lib/repeaterStore'
import VulnCardPage from './VulnCardPage'
import { DispositionBadge, SeverityBadge, StatusBadge } from './ui-badges'

interface Props {
  task: WebApiTask
  /** 工作区详情头“在全局漏洞页打开”：唯一离开工作区进入漏洞卡的入口。 */
  onOpenGlobalVuln: (key: string) => void
  /** 同一任务内跳转：直接切工作区视图。 */
  onViewEvidence: (taskId: string, evidenceId: string) => void
  onViewEgress: (egressId: string) => void
  onViewFinding: (findingId: string) => void
  onViewRepeater: (draft: RepeaterDraft) => void
  /** 其它任务：沿用全局漏洞卡的解析路径（按 task_id 打开对应任务）。 */
  onOpenTaskFinding: (taskId: string, findingId: string) => void
  onOpenTaskEvidence: (taskId: string, evidenceId: string) => void
  onOpenTaskEgress: (taskId: string, egressId: string) => void
  onOpenTaskRepeater: (taskId: string, draft: RepeaterDraft) => void
  onOpenSession: (sessionId: string) => void
  onOpenAssetVuln: (assetId: string, vulnId: string) => void
  onOpenIntegrations: () => void
}

// 任务「漏洞」tab：只列本任务产生并已确认的漏洞（GET /vulns?task_id=）。
// 列表 → 工作区内详情 → 返回列表，不跳主菜单漏洞页；同任务跳转留在工作区。
export default function WebApiTaskVulnsPanel({
  task,
  onOpenGlobalVuln,
  onViewEvidence,
  onViewEgress,
  onViewFinding,
  onViewRepeater,
  onOpenTaskFinding,
  onOpenTaskEvidence,
  onOpenTaskEgress,
  onOpenTaskRepeater,
  onOpenSession,
  onOpenAssetVuln,
  onOpenIntegrations,
}: Props) {
  const { t } = useTranslation('chat')
  const [items, setItems] = useState<WebApiGlobalVuln[]>([])
  const [loading, setLoading] = useState(false)
  const [error, setError] = useState('')
  const [selectedKey, setSelectedKey] = useState<string | null>(null)
  // 详情头展示的编号/标题：点击列表项时先用列表数据，卡片加载后由回调校正。
  const [detailMeta, setDetailMeta] = useState<{ key: string; code: string; title: string } | null>(null)
  const seq = useRef(0)
  const listRef = useRef<HTMLDivElement | null>(null)
  // 进入详情时记下列表滚动位置，返回时恢复。
  const listScrollRef = useRef(0)

  const load = useCallback(async () => {
    const current = ++seq.current
    setLoading(true)
    setError('')
    try {
      const result = await listWebApiGlobalVulns({ task_id: task.id, limit: 200 })
      if (current !== seq.current) return
      setItems(result.items)
    } catch (err) {
      if (current !== seq.current) return
      setItems([])
      setError(err instanceof Error ? err.message : String(err))
    } finally {
      if (current === seq.current) setLoading(false)
    }
  }, [task.id])

  // 切换任务清空旧列表与选择并使迟到响应失效。
  useEffect(() => {
    setItems([])
    setError('')
    setSelectedKey(null)
    setDetailMeta(null)
    void load()
    return () => { seq.current++ }
  }, [load])

  // 返回列表后恢复滚动位置。
  useEffect(() => {
    if (selectedKey === null && listRef.current) listRef.current.scrollTop = listScrollRef.current
  }, [selectedKey])

  const openItem = (key: string) => {
    if (listRef.current) listScrollRef.current = listRef.current.scrollTop
    const item = items.find((entry) => entry.id === key)
    setDetailMeta(item ? { key: item.id, code: item.code, title: item.title } : null)
    setSelectedKey(key)
  }

  const handleCardLoaded = useCallback((meta: { key: string; code: string; title: string }) => {
    setDetailMeta(meta)
  }, [])

  const backToList = () => {
    setSelectedKey(null)
    setDetailMeta(null)
  }

  const selectedIndex = selectedKey ? items.findIndex((item) => item.id === selectedKey) : -1
  const listMeta = selectedIndex >= 0 ? items[selectedIndex] : null
  const selectedMeta = detailMeta?.key === selectedKey
    ? detailMeta
    : listMeta
      ? { key: listMeta.id, code: listMeta.code, title: listMeta.title }
      : null

  if (selectedKey) {
    const goPrev = () => {
      if (selectedIndex > 0) setSelectedKey(items[selectedIndex - 1].id)
    }
    const goNext = () => {
      if (selectedIndex >= 0 && selectedIndex < items.length - 1) setSelectedKey(items[selectedIndex + 1].id)
    }
    return (
      <div className="workspace-canvas flex min-h-0 min-w-0 flex-1 flex-col overflow-hidden">
        <div className="workspace-card flex min-h-0 min-w-0 flex-1 flex-col overflow-hidden">
          <div className="flex h-10 shrink-0 items-center gap-2 border-b border-border/60 px-3">
            <Button
              type="button"
              variant="ghost"
              size="sm"
              className="h-7 shrink-0 gap-1 px-1.5 text-[12px] text-muted-foreground"
              onClick={backToList}
            >
              <ChevronLeft className="h-3.5 w-3.5" />
              {t('webapi.taskVulnBack')}
            </Button>
            <span className="shrink-0 font-mono text-[11px] text-muted-foreground">{selectedMeta?.code || ''}</span>
            <span className="min-w-0 flex-1 truncate text-[13px] font-medium text-foreground" title={selectedMeta?.title}>
              {selectedMeta?.title || ''}
            </span>
            <div className="flex shrink-0 items-center gap-0.5">
              <Button
                type="button"
                variant="ghost"
                size="icon-xs"
                className="text-muted-foreground"
                disabled={selectedIndex <= 0}
                onClick={goPrev}
                aria-label={t('webapi.taskVulnPrev')}
                title={t('webapi.taskVulnPrev')}
              >
                <ChevronLeft className="h-3.5 w-3.5" />
              </Button>
              <Button
                type="button"
                variant="ghost"
                size="icon-xs"
                className="text-muted-foreground"
                disabled={selectedIndex < 0 || selectedIndex >= items.length - 1}
                onClick={goNext}
                aria-label={t('webapi.taskVulnNext')}
                title={t('webapi.taskVulnNext')}
              >
                <ChevronRight className="h-3.5 w-3.5" />
              </Button>
              <Button
                type="button"
                variant="ghost"
                size="icon-xs"
                className="text-muted-foreground"
                onClick={() => onOpenGlobalVuln(selectedKey)}
                aria-label={t('webapi.taskVulnOpenGlobal')}
                title={t('webapi.taskVulnOpenGlobal')}
              >
                <ExternalLink className="h-3.5 w-3.5" />
              </Button>
            </div>
          </div>
          <div className="flex min-h-0 flex-1 flex-col overflow-hidden">
            <VulnCardPage
              key={selectedKey}
              variant="embedded"
              vulnKey={selectedKey}
              onBack={backToList}
              onSwitch={setSelectedKey}
              onOpenAssetVuln={onOpenAssetVuln}
              onOpenTaskFinding={(taskId, findingId) => {
                if (taskId === task.id) onViewFinding(findingId)
                else onOpenTaskFinding(taskId, findingId)
              }}
              onOpenTaskEvidence={(taskId, evidenceId) => {
                if (taskId === task.id) onViewEvidence(taskId, evidenceId)
                else onOpenTaskEvidence(taskId, evidenceId)
              }}
              onOpenTaskEgress={(taskId, egressId) => {
                if (taskId === task.id) onViewEgress(egressId)
                else onOpenTaskEgress(taskId, egressId)
              }}
              onSendToRepeater={(taskId, draft) => {
                if (taskId === task.id) onViewRepeater(draft)
                else onOpenTaskRepeater(taskId, draft)
              }}
              onOpenSession={onOpenSession}
              onOpenIntegrations={onOpenIntegrations}
              onOpenMenu={() => {}}
              onCardLoaded={handleCardLoaded}
            />
          </div>
        </div>
      </div>
    )
  }

  return (
    <div className="workspace-canvas flex min-h-0 min-w-0 flex-1 flex-col overflow-hidden">
      <div className="workspace-card flex min-h-0 min-w-0 flex-1 flex-col overflow-hidden">
        <div className="flex h-10 shrink-0 items-center justify-between gap-2 border-b border-border/60 px-3">
          <span className="flex min-w-0 items-center gap-2 text-[13px] font-medium text-foreground">
            {t('webapi.vulns')}
            <span className="font-mono text-[11px] tabular-nums text-muted-foreground">{items.length}</span>
          </span>
          <Tooltip>
            <TooltipTrigger asChild>
              <Button type="button" variant="ghost" size="icon-xs" onClick={() => void load()} disabled={loading} aria-label={t('webapi.refresh')} className="text-muted-foreground">
                {loading ? <Loader2 className="h-3.5 w-3.5 animate-spin" /> : <RefreshCw className="h-3.5 w-3.5" />}
              </Button>
            </TooltipTrigger>
            <TooltipContent>{t('webapi.refresh')}</TooltipContent>
          </Tooltip>
        </div>
        <p className="shrink-0 border-b border-border/40 px-3 py-1.5 text-[11px] text-muted-foreground">{t('webapi.taskVulnsHint')}</p>
        <div
          ref={listRef}
          className="min-h-0 flex-1 overflow-auto"
          onScroll={(event) => { listScrollRef.current = event.currentTarget.scrollTop }}
        >
          {loading && items.length === 0 ? (
            <div className="flex h-full items-center justify-center text-muted-foreground"><Loader2 className="h-5 w-5 animate-spin" /></div>
          ) : error ? (
            <div className="px-3 py-4 text-center text-sm text-destructive">{error}</div>
          ) : items.length === 0 ? (
            <div className="px-3 py-4 text-center text-[13px] leading-relaxed text-muted-foreground">{t('webapi.taskVulnsEmpty')}</div>
          ) : (
            <div className="divide-y divide-border/40">
              {items.map((item) => {
                const severity = item.severity_effective
                const aiSeverity = item.severity_source === 'ai'
                const updatedAt = item.last_event?.at || item.last_confirmed_at || item.first_seen_at
                return (
                  <button
                    key={item.id}
                    type="button"
                    onClick={() => openItem(item.id)}
                    className="flex w-full min-w-0 flex-col gap-1 px-3 py-2.5 text-left transition-colors hover:bg-muted/40 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-primary/40"
                  >
                    <span className="flex min-w-0 items-center gap-2">
                      <StatusBadge status={item.status} className="shrink-0" />
                      <span className="shrink-0" title={aiSeverity ? t('webapi.severitySourceAI') : undefined}>
                        {severity ? (
                          aiSeverity
                            ? <SeverityBadge severity={severity} suggested compact />
                            : <SeverityBadge severity={severity} compact />
                        ) : (
                          <SeverityBadge severity="" compact />
                        )}
                      </span>
                      {aiSeverity && severity ? <span className="shrink-0 text-[11px] text-muted-foreground">{t('webapi.severitySourceAI')}</span> : null}
                      <span className="min-w-0 flex-1 truncate text-[13px] font-medium text-foreground" title={item.title}>{item.title}</span>
                    </span>
                    <span className="flex min-w-0 flex-wrap items-center gap-x-2 gap-y-1 text-[11px] text-muted-foreground">
                      <span className="font-mono">{item.code}</span>
                      <DispositionBadge disposition={item.triage?.disposition} />
                      <span className="ml-auto whitespace-nowrap">{formatDateTime(updatedAt)}</span>
                    </span>
                  </button>
                )
              })}
            </div>
          )}
        </div>
      </div>
    </div>
  )
}
