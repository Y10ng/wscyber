import { useEffect, useMemo, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { ChevronDown, ChevronRight, Loader2, X } from 'lucide-react'
import {
  Button, Callout, Field, Input, Select, SelectContent, SelectItem, SelectTrigger, SelectValue,
  Sheet, SheetContent, Textarea, ToggleGroup, ToggleGroupItem,
} from '@cyber/ui'
import { cn } from '@cyber/theme'
import { DialogFooterRow, DialogHeaderRow } from './ui-dialog'
import { TestOutcomeBadge, useJudgeSettings } from './ApprovalsShared'
import {
  createApprovalRule, listWebApiAssets, testApprovalRule, updateApprovalRule,
  type ApprovalRule, type ApprovalRuleAction, type ApprovalRuleInput, type ApprovalRuleMatch,
  type ApprovalRuleTool, type GateTestResult, type WebApiAsset,
} from '../api'

const TOOLS: ApprovalRuleTool[] = ['http', 'command', 'write']
const BASE_METHODS = ['GET', 'POST', 'PUT', 'PATCH', 'DELETE']
const ACTION_META: { value: ApprovalRuleAction; dot: string; labelKey: string; descKey: string }[] = [
  { value: 'allow', dot: 'bg-success', labelKey: 'shell.approvalsRuleActionAllow', descKey: 'shell.approvalsSheetActionAllowDesc' },
  { value: 'judge', dot: 'bg-info', labelKey: 'shell.approvalsRuleActionJudge', descKey: 'shell.judgeActionDesc' },
  { value: 'review', dot: 'bg-warning', labelKey: 'shell.approvalsRuleActionReview', descKey: 'shell.approvalsSheetActionReviewDesc' },
  { value: 'deny', dot: 'bg-destructive', labelKey: 'shell.approvalsRuleActionDeny', descKey: 'shell.approvalsSheetActionDenyDesc' },
]

function TagInput({ values, onChange, placeholder, disabled }: {
  values: string[]
  onChange: (values: string[]) => void
  placeholder: string
  disabled?: boolean
}) {
  const { t } = useTranslation('chat')
  const [text, setText] = useState('')
  const add = () => {
    const value = text.trim()
    if (!value) return
    if (!values.includes(value)) onChange([...values, value])
    setText('')
  }
  return (
    <div className="space-y-1.5">
      <div className="flex flex-wrap items-center gap-1.5">
        {values.map((value) => (
          <span key={value} className="inline-flex max-w-full items-center gap-1 rounded border border-border bg-muted/60 px-1.5 py-0.5 font-mono text-[11px] text-foreground">
            <span className="break-all">{value}</span>
            <button
              type="button"
              aria-label={`${t('shell.approvalsSheetTagsPlaceholder')} ${value}`}
              disabled={disabled}
              onClick={() => onChange(values.filter((item) => item !== value))}
              className="shrink-0 rounded text-muted-foreground hover:text-foreground"
            >
              <X className="h-3 w-3" />
            </button>
          </span>
        ))}
      </div>
      <Input
        value={text}
        onChange={(event) => setText(event.target.value)}
        onKeyDown={(event) => {
          if (event.key === 'Enter') { event.preventDefault(); add() }
        }}
        onBlur={add}
        placeholder={placeholder}
        disabled={disabled}
        className="h-9 font-mono text-[12px]"
      />
    </div>
  )
}

interface Props {
  open: boolean
  onOpenChange: (open: boolean) => void
  /** 编辑已有规则。 */
  rule?: ApprovalRule | null
  /** 新建时预填（来自审批的草稿）。 */
  draft?: ApprovalRuleInput | null
  onSaved: (rule: ApprovalRule) => void
}

// AP1 规则编辑抽屉：新建 / 编辑 / 从审批添加共用；含内联“试一试”。
export default function ApprovalRuleSheet({ open, onOpenChange, rule, draft, onSaved }: Props) {
  const { t } = useTranslation('chat')
  const initial = rule || draft || null
  const [name, setName] = useState('')
  const [scope, setScope] = useState<ApprovalRuleInput['scope']>('global')
  const [scopeId, setScopeId] = useState('')
  const [tool, setTool] = useState<ApprovalRuleTool>('http')
  const [action, setAction] = useState<ApprovalRuleAction>('review')
  const [methods, setMethods] = useState<string[]>([])
  const [host, setHost] = useState('')
  const [path, setPath] = useState('')
  const [contains, setContains] = useState<string[]>([])
  const [programs, setPrograms] = useState<string[]>([])
  const [args, setArgs] = useState<string[]>([])
  const [regex, setRegex] = useState('')
  const [note, setNote] = useState('')
  const [advanced, setAdvanced] = useState(false)
  const [customMethod, setCustomMethod] = useState('')
  const [assets, setAssets] = useState<WebApiAsset[]>([])
  const [assetError, setAssetError] = useState('')
  const [saving, setSaving] = useState(false)
  const [saveError, setSaveError] = useState('')
  const [testInput, setTestInput] = useState('')
  const [testing, setTesting] = useState(false)
  const [testResult, setTestResult] = useState<GateTestResult | null>(null)
  const [testError, setTestError] = useState('')
  const [modelRunning, setModelRunning] = useState(false)
  const judgeSettings = useJudgeSettings(open)

  // 每次打开按入参重置（同一抽屉复用于不同规则/草稿）。
  useEffect(() => {
    if (!open) return
    const source = rule || draft
    const match = source?.match || {}
    setName(source?.name || '')
    setScope(source?.scope || 'global')
    setScopeId(source?.scope_id || '')
    setTool(source?.tool || 'http')
    setAction(source?.action || 'review')
    setMethods(match.methods || [])
    setHost(match.host || '')
    setPath(match.path || '')
    setContains(match.contains || [])
    setPrograms(match.programs || [])
    setArgs(match.args_contains || [])
    setRegex(match.regex || '')
    setNote(source?.note || '')
    setAdvanced(!!(match.regex || '').trim())
    setCustomMethod('')
    setTestInput('')
    setTestResult(null)
    setTestError('')
    setModelRunning(false)
    setSaveError('')
    setSaving(false)
    setAssetError('')
    // rule/draft 只在打开时取快照；编辑中的值不回写。
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open])

  useEffect(() => {
    if (!open || scope !== 'asset') return
    let cancelled = false
    listWebApiAssets(false)
      .then((items) => { if (!cancelled) { setAssets(items); setAssetError('') } })
      .catch((err) => { if (!cancelled) setAssetError(err instanceof Error ? err.message : String(err)) })
    return () => { cancelled = true }
  }, [open, scope])

  const buildInput = (): ApprovalRuleInput => {
    let match: ApprovalRuleMatch
    if (tool === 'http') {
      match = { methods, host: host.trim(), path: path.trim(), contains, regex: regex.trim() }
    } else if (tool === 'command') {
      match = { programs, args_contains: args, regex: regex.trim() }
    } else {
      match = { path: path.trim(), regex: regex.trim() }
    }
    return {
      name: name.trim(),
      enabled: rule ? rule.enabled : initial?.enabled !== false,
      scope,
      scope_id: scope === 'global' ? '' : scopeId.trim(),
      tool,
      action,
      match,
      note: note.trim(),
      ...(initial?.source ? { source: initial.source, source_approval_id: initial.source_approval_id || '' } : {}),
    }
  }

  const conditionCount = tool === 'http'
    ? methods.length + (host.trim() ? 1 : 0) + (path.trim() ? 1 : 0) + contains.length + (regex.trim() ? 1 : 0)
    : tool === 'command'
      ? programs.length + args.length + (regex.trim() ? 1 : 0)
      : (path.trim() ? 1 : 0) + (regex.trim() ? 1 : 0)
  const nameOk = name.trim().length > 0
  const scopeOk = scope !== 'task' || scopeId.trim().length > 0
  const canSave = nameOk && scopeOk && conditionCount > 0 && !saving

  const addCustomMethod = () => {
    const value = customMethod.trim().toUpperCase()
    if (!value) return
    if (!methods.includes(value)) setMethods([...methods, value])
    setCustomMethod('')
  }

  const save = async () => {
    if (!canSave) return
    setSaving(true)
    setSaveError('')
    try {
      const saved = rule ? await updateApprovalRule(rule.id, buildInput()) : await createApprovalRule(buildInput())
      onSaved(saved)
      onOpenChange(false)
    } catch (err) {
      setSaveError(err instanceof Error ? err.message : String(err))
    } finally {
      setSaving(false)
    }
  }

  const runTest = async (runModel = false) => {
    if ((runModel ? modelRunning : testing) || !testInput.trim()) return
    if (runModel) setModelRunning(true)
    else setTesting(true)
    setTestError('')
    setTestResult(null)
    try {
      setTestResult(await testApprovalRule({
        tool,
        input: testInput,
        task_id: scope === 'task' ? scopeId.trim() || undefined : undefined,
        draft_rule: nameOk || conditionCount > 0 ? buildInput() : undefined,
        ...(runModel ? { run_model: true } : {}),
      }))
    } catch (err) {
      setTestError(err instanceof Error ? err.message : String(err))
    } finally {
      if (runModel) setModelRunning(false)
      else setTesting(false)
    }
  }

  const modelAvailable = !!judgeSettings?.ready
  const showRunModel = !!testResult && (testResult.outcome === 'judge' || testResult.steps.some((step) => step.layer === 'model'))

  const testPlaceholder = tool === 'http'
    ? t('shell.approvalsSheetTestPlaceholderHttp')
    : tool === 'command' ? t('shell.approvalsSheetTestPlaceholderCommand') : t('shell.approvalsSheetTestPlaceholderWrite')
  const title = rule ? t('shell.approvalsSheetEdit')
    : initial?.source === 'approval' ? t('shell.approvalsSheetFromApproval') : t('shell.approvalsSheetNew')

  return (
    <Sheet open={open} onOpenChange={(next) => { if (!next && !saving) onOpenChange(false) }}>
      <SheetContent side="right" closeLabel={t('webapi.close')} aria-describedby={undefined} className="flex w-[min(560px,100vw)] max-w-none flex-col gap-0 p-0">
        <DialogHeaderRow title={title} description={rule?.source === 'approval' ? t('shell.approvalsRuleFromApproval') : undefined} />
        <div className="min-h-0 flex-1 space-y-4 overflow-auto px-5 py-4">
          <Field label={t('shell.approvalsSheetName')} error={name.trim() ? undefined : t('shell.approvalsSheetNameRequired')}>
            <Input
              value={name}
              onChange={(event) => setName(event.target.value)}
              placeholder={t('shell.approvalsSheetNamePlaceholder')}
              maxLength={80}
              disabled={saving}
              className="h-9"
            />
          </Field>

          <div className="space-y-1.5">
            <span className="block text-[13px] font-medium text-foreground/75">{t('shell.approvalsSheetScope')}</span>
            <div className="space-y-2">
              <ToggleGroup
                value={scope}
                onValueChange={(value) => { setScope(value as ApprovalRuleInput['scope']); if (value !== 'asset' && value !== 'task') setScopeId('') }}
                disabled={saving}
                ariaLabel={t('shell.approvalsSheetScope')}
              >
                <ToggleGroupItem value="global">{t('shell.approvalsRuleScopeGlobal')}</ToggleGroupItem>
                <ToggleGroupItem value="asset">{t('shell.approvalsRuleScopeAsset')}</ToggleGroupItem>
                <ToggleGroupItem value="task">{t('shell.approvalsRuleScopeTask')}</ToggleGroupItem>
              </ToggleGroup>
              {scope === 'asset' && (
                <Select value={scopeId || '__all__'} onValueChange={(value) => setScopeId(value === '__all__' ? '' : value)} disabled={saving}>
                  <SelectTrigger className="h-9 bg-card" aria-label={t('shell.approvalsSheetAsset')}>
                    <SelectValue />
                  </SelectTrigger>
                  <SelectContent>
                    <SelectItem value="__all__">{t('shell.approvalsRuleScopeAssetAll')}</SelectItem>
                    {assets.map((asset) => (
                      <SelectItem key={asset.id} value={asset.id}>{asset.name}</SelectItem>
                    ))}
                  </SelectContent>
                </Select>
              )}
              {scope === 'asset' && assetError && <p className="text-[11px] text-destructive">{assetError}</p>}
              {scope === 'task' && (
                <Field label={t('shell.approvalsSheetTaskID')} hint={t('shell.approvalsSheetTaskIDHint')} error={scopeId.trim() ? undefined : t('shell.approvalsSheetTaskIDRequired')}>
                  <Input
                    value={scopeId}
                    onChange={(event) => setScopeId(event.target.value)}
                    disabled={saving}
                    className="h-9 font-mono text-[12px]"
                  />
                </Field>
              )}
            </div>
          </div>

          <div className="space-y-1.5">
            <span className="block text-[13px] font-medium text-foreground/75">{t('shell.approvalsSheetTool')}</span>
            <ToggleGroup value={tool} onValueChange={(value) => setTool(value as ApprovalRuleTool)} disabled={saving} ariaLabel={t('shell.approvalsSheetTool')}>
              {TOOLS.map((value) => (
                <ToggleGroupItem key={value} value={value}>{t(`shell.approvalsTool${value === 'http' ? 'Http' : value === 'command' ? 'Command' : 'Write'}`)}</ToggleGroupItem>
              ))}
            </ToggleGroup>
          </div>

          <div className="space-y-3 rounded-lg border border-border/70 bg-muted/20 p-3">
            {tool === 'http' && (
              <>
                <Field label={t('shell.approvalsSheetHttpMethods')}>
                  <div className="space-y-2">
                    <div className="flex flex-wrap gap-1.5">
                      {BASE_METHODS.map((method) => {
                        const active = methods.includes(method)
                        return (
                          <button
                            key={method}
                            type="button"
                            aria-pressed={active}
                            disabled={saving}
                            onClick={() => setMethods(active ? methods.filter((item) => item !== method) : [...methods, method])}
                            className={cn(
                              'rounded border px-2 py-0.5 font-mono text-[12px] transition-colors',
                              active
                                ? 'border-primary bg-primary text-primary-foreground'
                                : 'border-border bg-card text-muted-foreground hover:text-foreground',
                            )}
                          >
                            {method}
                          </button>
                        )
                      })}
                    </div>
                    <div className="flex flex-wrap items-center gap-1.5">
                      {methods.filter((method) => !BASE_METHODS.includes(method)).map((method) => (
                        <span key={method} className="inline-flex items-center gap-1 rounded border border-border bg-card px-1.5 py-0.5 font-mono text-[11px]">
                          {method}
                          <button type="button" onClick={() => setMethods(methods.filter((item) => item !== method))} className="text-muted-foreground hover:text-foreground" aria-label={method}>
                            <X className="h-3 w-3" />
                          </button>
                        </span>
                      ))}
                      <Input
                        value={customMethod}
                        onChange={(event) => setCustomMethod(event.target.value)}
                        onKeyDown={(event) => { if (event.key === 'Enter') { event.preventDefault(); addCustomMethod() } }}
                        onBlur={addCustomMethod}
                        placeholder={t('shell.approvalsSheetOtherMethod')}
                        disabled={saving}
                        className="h-7 w-[150px] font-mono text-[11px]"
                      />
                    </div>
                  </div>
                </Field>
                <Field label={t('shell.approvalsSheetHttpHost')} hint={t('shell.approvalsSheetHttpHostHint')}>
                  <Input value={host} onChange={(event) => setHost(event.target.value)} disabled={saving} className="h-9 font-mono text-[12px]" />
                </Field>
                <Field label={t('shell.approvalsSheetHttpPath')} hint={t('shell.approvalsSheetHttpPathHint')}>
                  <Input value={path} onChange={(event) => setPath(event.target.value)} disabled={saving} className="h-9 font-mono text-[12px]" />
                </Field>
                <Field label={t('shell.approvalsSheetContains')} hint={t('shell.approvalsSheetContainsHint')}>
                  <TagInput values={contains} onChange={setContains} placeholder={t('shell.approvalsSheetTagsPlaceholder')} disabled={saving} />
                </Field>
              </>
            )}
            {tool === 'command' && (
              <>
                <Field label={t('shell.approvalsSheetPrograms')} hint={t('shell.approvalsSheetProgramsHint')}>
                  <TagInput values={programs} onChange={setPrograms} placeholder={t('shell.approvalsSheetTagsPlaceholder')} disabled={saving} />
                </Field>
                <Field label={t('shell.approvalsSheetArgs')} hint={t('shell.approvalsSheetArgsHint')}>
                  <TagInput values={args} onChange={setArgs} placeholder={t('shell.approvalsSheetTagsPlaceholder')} disabled={saving} />
                </Field>
              </>
            )}
            {tool === 'write' && (
              <Field label={t('shell.approvalsSheetWritePath')} hint={t('shell.approvalsSheetHttpPathHint')}>
                <Input value={path} onChange={(event) => setPath(event.target.value)} disabled={saving} className="h-9 font-mono text-[12px]" />
              </Field>
            )}

            <div>
              <button
                type="button"
                onClick={() => setAdvanced((current) => !current)}
                className="flex items-center gap-1 text-[12px] font-medium text-foreground/75 hover:text-foreground"
              >
                {advanced ? <ChevronDown className="h-3.5 w-3.5" /> : <ChevronRight className="h-3.5 w-3.5" />}
                {t('shell.approvalsSheetAdvanced')}
              </button>
              {advanced && (
                <div className="mt-1.5 space-y-1">
                  <Input value={regex} onChange={(event) => setRegex(event.target.value)} disabled={saving} className="h-9 font-mono text-[12px]" placeholder="^curl .*" />
                  <p className="text-[11px] text-muted-foreground">{t('shell.approvalsSheetRegexHint')}</p>
                </div>
              )}
            </div>
            {conditionCount === 0 && <p className="text-[11px] text-destructive">{t('shell.approvalsSheetConditionRequired')}</p>}
          </div>

          <div className="space-y-1.5">
            <span className="block text-[13px] font-medium text-foreground/75">{t('shell.approvalsSheetAction')}</span>
            <div className="grid grid-cols-1 gap-2 min-[480px]:grid-cols-2">
              {ACTION_META.map((item) => {
                const active = action === item.value
                return (
                  <button
                    key={item.value}
                    type="button"
                    aria-pressed={active}
                    disabled={saving}
                    onClick={() => setAction(item.value)}
                    className={cn(
                      'flex h-full min-w-0 flex-col items-stretch justify-start rounded-lg border p-2.5 text-left transition-colors',
                      active ? 'border-primary bg-primary/5' : 'border-border bg-card hover:border-primary/40',
                    )}
                  >
                    <span className="flex items-center gap-1.5 text-[13px] font-medium text-foreground">
                      <span aria-hidden className={cn('h-2 w-2 shrink-0 rounded-full', item.dot)} />
                      {t(item.labelKey)}
                    </span>
                    <span className="mt-0.5 block text-[11px] leading-snug text-muted-foreground">{t(item.descKey)}</span>
                  </button>
                )
              })}
            </div>
          </div>

          <Field label={t('shell.approvalsSheetNote')}>
            <Textarea value={note} onChange={(event) => setNote(event.target.value)} rows={2} maxLength={500} disabled={saving} />
          </Field>

          {/* 内联试一试：按当前未保存表单预览判定结果。 */}
          <div className="space-y-2 border-t border-border pt-3">
            <div className="text-[12px] font-semibold text-foreground">{t('shell.approvalsRulesTest')}</div>
            <div className="flex items-center gap-1.5">
              <Input
                value={testInput}
                onChange={(event) => setTestInput(event.target.value)}
                onKeyDown={(event) => { if (event.key === 'Enter') { event.preventDefault(); void runTest() } }}
                placeholder={testPlaceholder}
                disabled={testing}
                className="h-9 min-w-0 flex-1 font-mono text-[12px]"
                aria-label={t('shell.approvalsRulesTest')}
              />
              <Button type="button" variant="outline" size="sm" className="h-9 shrink-0" disabled={testing || !testInput.trim()} onClick={() => { void runTest() }}>
                {testing && <Loader2 className="mr-1.5 h-3.5 w-3.5 animate-spin" />}
                {t('shell.approvalsSheetTest')}
              </Button>
            </div>
            {testError && <Callout tone="destructive">{testError}</Callout>}
            {testResult && (
              <div className="space-y-2">
                <p className="flex min-w-0 flex-wrap items-center gap-1.5 text-[12px]">
                  <TestOutcomeBadge outcome={testResult.outcome} />
                  <span className="min-w-0 break-all text-foreground">{testResult.final_text}</span>
                </p>
                {showRunModel && (
                  <Button
                    type="button"
                    variant="outline"
                    size="sm"
                    className="h-8 text-[12px]"
                    disabled={modelRunning || !modelAvailable}
                    title={!modelAvailable ? (judgeSettings?.ready_reason || undefined) : undefined}
                    onClick={() => { void runTest(true) }}
                  >
                    {modelRunning && <Loader2 className="mr-1.5 h-3.5 w-3.5 animate-spin" />}
                    {t('shell.judgeRunModel')}
                  </Button>
                )}
              </div>
            )}
          </div>

          {saveError && <Callout tone="destructive">{saveError}</Callout>}
        </div>
        <DialogFooterRow>
          <Button type="button" variant="outline" size="sm" className="h-9" disabled={saving} onClick={() => onOpenChange(false)}>
            {t('shell.approvalsCancel')}
          </Button>
          <Button type="button" size="sm" className="h-9" disabled={!canSave} onClick={() => { void save() }}>
            {saving && <Loader2 className="mr-1.5 h-3.5 w-3.5 animate-spin" />}
            {t('shell.approvalsSheetSave')}
          </Button>
        </DialogFooterRow>
      </SheetContent>
    </Sheet>
  )
}
