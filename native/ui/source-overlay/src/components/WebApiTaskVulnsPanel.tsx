import { useCallback, useEffect, useRef, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { Loader2, RefreshCw } from 'lucide-react'
import { Button, Tooltip, TooltipContent, TooltipTrigger } from '@cyber/ui'
import { listWebApiGlobalVulns, type WebApiGlobalVuln, type WebApiTask } from '../api'
import { formatDateTime } from '../lib/time'
import { DispositionBadge, SeverityBadge, StatusBadge } from './ui-badges'

interface Props {
  task: WebApiTask
  /** 复用全局漏洞页的打开路径（App.openVulnCard）：离开任务工作区进入漏洞卡。 */
  onOpenVuln: (key: string) => void
}

// 任务「漏洞」tab：只列本任务产生并已确认的漏洞（GET /vulns?task_id=）。
// 简化卡片列表；等级按服务端生效等级（人工定级 / AI 初判）显示。
export default function WebApiTaskVulnsPanel({ task, onOpenVuln }: Props) {
  const { t } = useTranslation('chat')
  const [items, setItems] = useState<WebApiGlobalVuln[]>([])
  const [loading, setLoading] = useState(false)
  const [error, setError] = useState('')
  const seq = useRef(0)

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
    void load()
    return () => { seq.current++ }
  }, [load])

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
        <div className="min-h-0 flex-1 overflow-auto">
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
                    onClick={() => onOpenVuln(item.id)}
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
