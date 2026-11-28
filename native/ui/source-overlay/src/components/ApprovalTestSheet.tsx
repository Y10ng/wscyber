import { useEffect, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { AlertTriangle, Loader2 } from 'lucide-react'
import {
  Button, Callout, Field, Input, Sheet, SheetContent, Textarea, ToggleGroup, ToggleGroupItem,
} from '@cyber/ui'
import { cn } from '@cyber/theme'
import { DialogHeaderRow } from './ui-dialog'
import { TestOutcomeBadge, useJudgeSettings } from './ApprovalsShared'
import { testApprovalRule, type ApprovalRuleTool, type GateStepLayer, type GateTestResult } from '../api'

const TOOLS: ApprovalRuleTool[] = ['http', 'command', 'write']
const LAYER_KEYS: Record<GateStepLayer, string> = {
  scope: 'shell.approvalsTestLayerScope',
  user: 'shell.approvalsTestLayerUser',
  builtin: 'shell.approvalsTestLayerBuiltin',
  level: 'shell.approvalsTestLayerLevel',
  human: 'shell.approvalsTestLayerHuman',
  model: 'shell.approvalsTestLayerModel',
}

function stepDot(result: string, layer: GateStepLayer): string {
  if (layer === 'model') return 'bg-info'
  if (result === 'allow' || result === 'pass') return 'bg-success'
  if (result === 'review' || result === 'pending') return 'bg-warning'
  if (result === 'deny' || result === 'auto_rejected') return 'bg-destructive'
  return 'bg-muted-foreground/50'
}

interface Props {
  open: boolean
  onOpenChange: (open: boolean) => void
  /** 预填任务 ID（任务策略/审批入口可带）。 */
  taskId?: string
}

// AP1 试一试抽屉：按工具/任务/档位即时预览判定路径与逐个调用结果（不执行、不写记录）。
export default function ApprovalTestSheet({ open, onOpenChange, taskId }: Props) {
  const { t } = useTranslation('chat')
  const [tool, setTool] = useState<ApprovalRuleTool>('command')
  const [input, setInput] = useState('')
  const [task, setTask] = useState('')
  const [level, setLevel] = useState('high_risk')
  const [running, setRunning] = useState(false)
  const [result, setResult] = useState<GateTestResult | null>(null)
  const [error, setError] = useState('')
  const [modelRunning, setModelRunning] = useState(false)
  const judgeSettings = useJudgeSettings(open)

  useEffect(() => {
    if (!open) return
    setInput('')
    setTask(taskId || '')
    setLevel('high_risk')
    setResult(null)
    setError('')
    setRunning(false)
    setModelRunning(false)
    // 只在打开时重置；taskId 是打开那一刻的入参。
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open])

  const run = async (runModel = false) => {
    if (running || modelRunning) return
    if (!input.trim()) { setError(t('shell.approvalsTestInputRequired')); return }
    if (runModel) setModelRunning(true)
    else setRunning(true)
    setError('')
    setResult(null)
    try {
      setResult(await testApprovalRule({
        tool,
        input,
        task_id: task.trim() || undefined,
        approval: task.trim() ? undefined : level,
        ...(runModel ? { run_model: true } : {}),
      }))
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err))
    } finally {
      if (runModel) setModelRunning(false)
      else setRunning(false)
    }
  }

  const modelAvailable = !!judgeSettings?.ready
  const showRunModel = !!result && (result.outcome === 'judge' || result.steps.some((step) => step.layer === 'model'))

  const inputPlaceholder = tool === 'http'
    ? t('shell.approvalsTestInputPlaceholderHttp')
    : tool === 'command' ? t('shell.approvalsTestInputPlaceholderCommand') : t('shell.approvalsTestInputPlaceholderWrite')

  return (
    <Sheet open={open} onOpenChange={(next) => { if (!next && !running) onOpenChange(false) }}>
      <SheetContent side="right" closeLabel={t('webapi.close')} aria-describedby={undefined} className="flex w-[min(560px,100vw)] max-w-none flex-col gap-0 p-0">
        <DialogHeaderRow title={t('shell.approvalsTestTitle')} />
        <div className="min-h-0 flex-1 space-y-4 overflow-auto px-5 py-4">
          <div className="space-y-1.5">
            <span className="block text-[13px] font-medium text-foreground/75">{t('shell.approvalsTestTool')}</span>
            <ToggleGroup value={tool} onValueChange={(value) => setTool(value as ApprovalRuleTool)} disabled={running} ariaLabel={t('shell.approvalsTestTool')}>
              {TOOLS.map((value) => (
                <ToggleGroupItem key={value} value={value}>{t(`shell.approvalsTool${value === 'http' ? 'Http' : value === 'command' ? 'Command' : 'Write'}`)}</ToggleGroupItem>
              ))}
            </ToggleGroup>
          </div>

          <Field label={t('shell.approvalsTestInput')}>
            <Textarea
              value={input}
              onChange={(event) => setInput(event.target.value)}
              rows={6}
              placeholder={inputPlaceholder}
              disabled={running}
              className="font-mono text-[12px]"
            />
          </Field>

          <Field label={t('shell.approvalsTestTask')} hint={t('shell.approvalsTestTaskHint')}>
            <Input value={task} onChange={(event) => setTask(event.target.value)} disabled={running} className="h-9 font-mono text-[12px]" />
          </Field>

          <div className="space-y-1.5">
            <span className="block text-[13px] font-medium text-foreground/75">{t('shell.approvalsTestLevel')}</span>
            <div className="flex flex-wrap items-center gap-2">
              <ToggleGroup value={level} onValueChange={setLevel} disabled={running || task.trim().length > 0} ariaLabel={t('shell.approvalsTestLevel')}>
                <ToggleGroupItem value="off">{t('webapi.policyApprovalOff')}</ToggleGroupItem>
                <ToggleGroupItem value="high_risk">{t('webapi.policyApprovalHighRisk')}</ToggleGroupItem>
                <ToggleGroupItem value="all">{t('webapi.policyApprovalAll')}</ToggleGroupItem>
              </ToggleGroup>
              <span className="text-[11px] text-muted-foreground">{t('shell.approvalsTestLevelHint')}</span>
            </div>
          </div>

          <div className="flex justify-end">
            <Button type="button" size="sm" className="h-9" disabled={running || modelRunning || !input.trim()} onClick={() => { void run() }}>
              {running && <Loader2 className="mr-1.5 h-3.5 w-3.5 animate-spin" />}
              {t('shell.approvalsTestRun')}
            </Button>
          </div>

          {error && <Callout tone="destructive">{error}</Callout>}

          {result && (
            <div className="space-y-3 rounded-lg border border-border bg-card p-3">
              <div className="flex min-w-0 flex-wrap items-center gap-2">
                <TestOutcomeBadge outcome={result.outcome} large />
                <span className="min-w-0 break-all text-[13px] text-foreground">{result.final_text}</span>
              </div>
              {result.unattended && (
                <p role="status" className="flex items-start gap-1.5 text-[12px] leading-relaxed text-warning">
                  <AlertTriangle className="mt-0.5 h-3.5 w-3.5 shrink-0" aria-hidden />
                  {t('shell.approvalsTestUnattended')}
                </p>
              )}

              <div className="space-y-1.5">
                <div className="text-[12px] font-semibold text-foreground">{t('shell.approvalsTestPath')}</div>
                <ol className="space-y-1.5">
                  {result.steps.map((step, index) => {
                    const skipped = step.result === 'skipped'
                    return (
                      <li key={`${step.layer}-${index}`} className="flex min-w-0 items-start gap-2">
                        <span aria-hidden className={cn('mt-1 h-1.5 w-1.5 shrink-0 rounded-full', stepDot(step.result, step.layer))} />
                        <div className="min-w-0">
                          <span className={cn('mr-1.5 text-[12px] font-medium', skipped ? 'text-muted-foreground' : 'text-foreground')}>
                            {t(LAYER_KEYS[step.layer] || 'shell.approvalsTestLayerScope')}
                          </span>
                          <span className={cn('break-all text-[12px]', skipped ? 'text-muted-foreground' : 'text-secondary-foreground')}>
                            {step.text}
                          </span>
                        </div>
                      </li>
                    )
                  })}
                </ol>
              </div>

              {result.invocations && result.invocations.length > 0 && (
                <div className="space-y-1.5">
                  <div className="text-[12px] font-semibold text-foreground">{t('shell.approvalsTestInvocations')}</div>
                  <div className="overflow-x-auto">
                    <table className="w-full min-w-[360px] table-fixed border-collapse text-[12px]">
                      <thead>
                        <tr className="border-b border-border text-[11px] text-muted-foreground">
                          <th className="px-2 py-1 text-left font-medium">{t('shell.approvalsTestInvocation')}</th>
                          <th className="w-[86px] px-2 py-1 text-left font-medium">{t('shell.approvalsTestResult')}</th>
                          <th className="w-[150px] px-2 py-1 text-left font-medium">{t('shell.approvalsTestRule')}</th>
                        </tr>
                      </thead>
                      <tbody>
                        {result.invocations.map((invocation, index) => (
                          <tr key={index} className="border-b border-border/60">
                            <td className="min-w-0 px-2 py-1.5">
                              <span className="block break-all font-mono text-[11px] text-foreground">{invocation.text || '—'}</span>
                            </td>
                            <td className="px-2 py-1.5"><TestOutcomeBadge outcome={invocation.outcome} /></td>
                            <td className="min-w-0 px-2 py-1.5">
                              <span className="block truncate text-[11px] text-muted-foreground" title={invocation.rule_name}>{invocation.rule_name || '—'}</span>
                            </td>
                          </tr>
                        ))}
                      </tbody>
                    </table>
                  </div>
                </div>
              )}

              {showRunModel && (
                <div>
                  <Button
                    type="button"
                    variant="outline"
                    size="sm"
                    className="h-9"
                    disabled={modelRunning || !modelAvailable}
                    title={!modelAvailable ? (judgeSettings?.ready_reason || undefined) : undefined}
                    onClick={() => { void run(true) }}
                  >
                    {modelRunning && <Loader2 className="mr-1.5 h-3.5 w-3.5 animate-spin" />}
                    {t('shell.judgeRunModel')}
                  </Button>
                </div>
              )}
            </div>
          )}
        </div>
      </SheetContent>
    </Sheet>
  )
}
