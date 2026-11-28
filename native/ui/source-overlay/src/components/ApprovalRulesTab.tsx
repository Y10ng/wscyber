import { useCallback, useEffect, useMemo, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { ChevronDown, ChevronRight, Pencil, Plus, Trash2, X } from 'lucide-react'
import {
  Button, Callout, EmptyState, Select, SelectContent, SelectItem, SelectTrigger, SelectValue,
  Spinner, Switch, ToggleGroup, ToggleGroupItem, useConfirm,
} from '@cyber/ui'
import { cn } from '@cyber/theme'
import { FilterPills, TableCard, type FilterPillItem } from './PageFrame'
import ApprovalRuleSheet from './ApprovalRuleSheet'
import ApprovalTestSheet from './ApprovalTestSheet'
import { hitsText, RuleActionBadge, RULE_TOOL_KEYS, ruleMatchSummary } from './ApprovalsShared'
import {
  deleteApprovalRule, getJudgeSettings, listApprovalRules, listWebApiAssets, putJudgeSettings, setApprovalBuiltin, updateApprovalRule,
  type ApprovalBuiltin, type ApprovalRule, type ApprovalRuleInput, type ApprovalRuleScope, type JudgeSettings, type JudgeSettingsInput, type WebApiAsset,
} from '../api'

type ScopeFilter = '' | 'global' | 'asset' | 'task'

const SCOPE_ITEMS: { key: ScopeFilter; labelKey: string }[] = [
  { key: '', labelKey: 'shell.approvalsRuleScopeAll' },
  { key: 'global', labelKey: 'shell.approvalsRuleScopeGlobal' },
  { key: 'asset', labelKey: 'shell.approvalsRuleScopeAsset' },
  { key: 'task', labelKey: 'shell.approvalsRuleScopeTask' },
]

const BUILTIN_GROUP_KEYS: Record<string, string> = {
  http: 'shell.approvalsBuiltinGroupHttp',
  command: 'shell.approvalsBuiltinGroupCommand',
  write: 'shell.approvalsBuiltinGroupWrite',
}

function initialScope(): { scope: ScopeFilter; scopeId: string } {
  if (typeof window === 'undefined') return { scope: '', scopeId: '' }
  const params = new URLSearchParams(window.location.search)
  const value = params.get('scope')
  const scope: ScopeFilter = value === 'global' || value === 'asset' || value === 'task' ? value : ''
  return { scope, scopeId: scope ? (params.get('scope_id') || '') : '' }
}

function replaceScopeParams(scope: ScopeFilter, scopeId: string) {
  if (typeof window === 'undefined') return
  const url = new URL(window.location.href)
  if (scope) url.searchParams.set('scope', scope)
  else url.searchParams.delete('scope')
  if (scope && scopeId) url.searchParams.set('scope_id', scopeId)
  else url.searchParams.delete('scope_id')
  window.history.replaceState({}, '', url)
}

interface Props {
  webapiEnabled: boolean
  onToast: (message: string) => void
  /** “去配置 →”跳到模型页。 */
  onOpenModels?: () => void
}

// 规则页：判定顺序说明、范围筛选、自定义规则表（启停/编辑/删除）与内置规则（启停）。
export default function ApprovalRulesTab({ webapiEnabled, onToast, onOpenModels }: Props) {
  const { t } = useTranslation('chat')
  const confirm = useConfirm()
  const initial = useMemo(initialScope, [])
  const [scope, setScope] = useState<ScopeFilter>(initial.scope)
  const [scopeId, setScopeId] = useState(initial.scopeId)
  const [assets, setAssets] = useState<WebApiAsset[]>([])
  const [rules, setRules] = useState<ApprovalRule[]>([])
  const [builtins, setBuiltins] = useState<ApprovalBuiltin[]>([])
  const [judge, setJudge] = useState<JudgeSettings | null>(null)
  const [judgeLoading, setJudgeLoading] = useState(true)
  const [judgeError, setJudgeError] = useState('')
  const [judgeSaving, setJudgeSaving] = useState(false)
  const [loading, setLoading] = useState(true)
  const [error, setError] = useState('')
  const [rowError, setRowError] = useState<Record<string, string>>({})
  const [builtinError, setBuiltinError] = useState<Record<string, string>>({})
  const [builtinsOpen, setBuiltinsOpen] = useState(true)
  const [sheetOpen, setSheetOpen] = useState(false)
  const [editing, setEditing] = useState<ApprovalRule | null>(null)
  const [testOpen, setTestOpen] = useState(false)

  useEffect(() => {
    if (!webapiEnabled || scope !== 'asset') return
    let cancelled = false
    listWebApiAssets(false)
      .then((items) => { if (!cancelled) setAssets(items) })
      .catch(() => { /* 资产名只用于范围选择；失败不阻塞规则页 */ })
    return () => { cancelled = true }
  }, [webapiEnabled, scope])

  const load = useCallback(async () => {
    if (!webapiEnabled) { setLoading(false); return }
    setLoading(true)
    try {
      const data = await listApprovalRules({
        scope: scope || undefined,
        scope_id: scope && scopeId ? scopeId : undefined,
      })
      setRules(data.items)
      setBuiltins(data.builtins)
      setError('')
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err))
    } finally {
      setLoading(false)
    }
  }, [webapiEnabled, scope, scopeId])

  useEffect(() => { void load() }, [load])

  useEffect(() => {
    if (!webapiEnabled) { setJudgeLoading(false); return }
    let cancelled = false
    getJudgeSettings()
      .then((value) => { if (!cancelled) { setJudge(value); setJudgeError('') } })
      .catch((err) => { if (!cancelled) setJudgeError(err instanceof Error ? err.message : String(err)) })
      .finally(() => { if (!cancelled) setJudgeLoading(false) })
    return () => { cancelled = true }
  }, [webapiEnabled])

  const saveJudge = async (patch: Partial<JudgeSettingsInput>) => {
    if (!judge || judgeSaving) return
    const prev = judge
    const input: JudgeSettingsInput = {
      enabled: patch.enabled ?? judge.enabled,
      source: patch.source ?? judge.source,
      provider: patch.provider ?? judge.provider,
      base_url: patch.base_url ?? judge.base_url,
      model: patch.model ?? judge.model,
      timeout_seconds: patch.timeout_seconds ?? judge.timeout_seconds,
      strictness: patch.strictness ?? judge.strictness,
      on_error: patch.on_error ?? judge.on_error,
    }
    setJudge({ ...judge, ...patch, active: input.enabled && judge.ready })
    setJudgeSaving(true)
    setJudgeError('')
    try {
      setJudge(await putJudgeSettings(input))
    } catch (err) {
      setJudge(prev)
      setJudgeError(err instanceof Error ? err.message : String(err))
    } finally {
      setJudgeSaving(false)
    }
  }

  const judgeSourceText = judge
    ? (judge.source === 'research_model' ? t('shell.judgeSourceResearch') : t('shell.judgeSourceCustom'))
    : ''
  const judgeModelText = judge
    ? (judge.research_model?.model || judge.model || (judge.source === 'custom' ? judge.provider : '—'))
    : ''

  const selectScope = (next: ScopeFilter) => {
    setScope(next)
    setScopeId('')
    setRowError({})
    replaceScopeParams(next, '')
  }
  const selectAsset = (value: string) => {
    const id = value === '__all__' ? '' : value
    setScopeId(id)
    replaceScopeParams('asset', id)
  }
  const clearScopeTag = () => {
    setScope('')
    setScopeId('')
    replaceScopeParams('', '')
  }

  const ruleInput = (rule: ApprovalRule, enabled: boolean): ApprovalRuleInput => ({
    name: rule.name,
    enabled,
    scope: rule.scope,
    scope_id: rule.scope_id,
    tool: rule.tool,
    action: rule.action,
    match: rule.match,
    note: rule.note,
  })

  const toggleRule = async (rule: ApprovalRule, enabled: boolean) => {
    setRules((prev) => prev.map((item) => (item.id === rule.id ? { ...item, enabled } : item)))
    setRowError((prev) => {
      const next = { ...prev }
      delete next[rule.id]
      return next
    })
    try {
      const saved = await updateApprovalRule(rule.id, ruleInput(rule, enabled))
      setRules((prev) => prev.map((item) => (item.id === saved.id ? saved : item)))
    } catch (err) {
      setRules((prev) => prev.map((item) => (item.id === rule.id ? { ...item, enabled: !enabled } : item)))
      setRowError((prev) => ({ ...prev, [rule.id]: err instanceof Error ? err.message : String(err) }))
    }
  }

  const removeRule = async (rule: ApprovalRule) => {
    const ok = await confirm({
      title: t('shell.approvalsRuleDeleteTitle', { name: rule.name }),
      description: t('shell.approvalsRuleDeleteBody'),
      confirmLabel: t('shell.approvalsRuleDelete'),
      cancelLabel: t('shell.approvalsCancel'),
      destructive: true,
    })
    if (!ok) return
    try {
      await deleteApprovalRule(rule.id)
      setRules((prev) => prev.filter((item) => item.id !== rule.id))
      onToast(t('shell.approvalsRuleDeleted'))
    } catch (err) {
      setRowError((prev) => ({ ...prev, [rule.id]: err instanceof Error ? err.message : String(err) }))
    }
  }

  const toggleBuiltin = async (builtin: ApprovalBuiltin, enabled: boolean) => {
    setBuiltins((prev) => prev.map((item) => (item.id === builtin.id ? { ...item, enabled } : item)))
    setBuiltinError((prev) => {
      const next = { ...prev }
      delete next[builtin.id]
      return next
    })
    try {
      const saved = await setApprovalBuiltin(builtin.id, enabled)
      setBuiltins((prev) => prev.map((item) => (item.id === saved.id ? { ...item, ...saved } : item)))
    } catch (err) {
      setBuiltins((prev) => prev.map((item) => (item.id === builtin.id ? { ...item, enabled: !enabled } : item)))
      setBuiltinError((prev) => ({ ...prev, [builtin.id]: err instanceof Error ? err.message : String(err) }))
    }
  }

  const scopeItems: FilterPillItem<ScopeFilter>[] = SCOPE_ITEMS.map((item) => ({ key: item.key, label: t(item.labelKey) }))
  const scopeTag = scopeId
    ? scope === 'task'
      ? t('shell.approvalsRuleScopeTag', { id: scopeId.slice(0, 8) })
      : assets.find((asset) => asset.id === scopeId)?.name || scopeId
    : ''

  const builtinGroups = useMemo(() => {
    const groups = new Map<string, ApprovalBuiltin[]>()
    for (const item of builtins) {
      const list = groups.get(item.tool) || []
      list.push(item)
      groups.set(item.tool, list)
    }
    return [...groups.entries()]
  }, [builtins])

  const openNew = () => { setEditing(null); setSheetOpen(true) }
  const openEdit = (rule: ApprovalRule) => { setEditing(rule); setSheetOpen(true) }

  return (
    <div className="space-y-3">
      <div className="flex flex-wrap items-start gap-3">
        <Callout tone="info" className="min-w-0 flex-1">{t('shell.approvalsRulesOrder')}</Callout>
        <div className="ml-auto flex shrink-0 items-center gap-2">
          <Button type="button" variant="outline" size="sm" className="h-9" onClick={() => setTestOpen(true)}>{t('shell.approvalsRulesTest')}</Button>
          <Button type="button" size="sm" className="h-9" onClick={openNew}>
            <Plus className="mr-1.5 h-3.5 w-3.5" />
            {t('shell.approvalsRulesNew')}
          </Button>
        </div>
      </div>

      {/* AP2 模型判断：可选能力，关时不拦也不置灰。 */}
      <div className="rounded-lg border border-border bg-card px-4 py-3">
        <div className="flex flex-wrap items-center gap-x-4 gap-y-2 min-[1024px]:flex-nowrap">
          <div className="flex shrink-0 items-center gap-2">
            <span className="text-[13px] font-semibold text-foreground">{t('shell.judgeCardTitle')}</span>
            <Switch
              checked={!!judge?.enabled}
              disabled={!judge || judgeLoading || judgeSaving || !judge.ready}
              onCheckedChange={(value) => { void saveJudge({ enabled: value }) }}
              aria-label={t('shell.judgeCardTitle')}
            />
          </div>

          {judge && !judge.ready && (
            <div className="flex min-w-0 items-center gap-1.5">
              <span className="min-w-0 break-words text-[12px] text-warning">{judge.ready_reason || t('shell.judgeStatusNotReady')}</span>
              {onOpenModels && (
                <button
                  type="button"
                  onClick={onOpenModels}
                  className="shrink-0 rounded text-[12px] text-primary transition-colors hover:underline focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-primary/40"
                >
                  {t('shell.judgeGoConfigure')}
                </button>
              )}
            </div>
          )}

          {judge && (
            <>
              <div className="flex shrink-0 items-center gap-2">
                <span className="whitespace-nowrap text-[12px] text-muted-foreground">{t('shell.judgeStrictness')}</span>
                <ToggleGroup
                  value={judge.strictness}
                  onValueChange={(value) => { void saveJudge({ strictness: value as JudgeSettings['strictness'] }) }}
                  disabled={judgeSaving}
                  ariaLabel={t('shell.judgeStrictness')}
                >
                  <ToggleGroupItem value="lenient" className="whitespace-nowrap">{t('shell.judgeStrictLenient')}</ToggleGroupItem>
                  <ToggleGroupItem value="standard" className="whitespace-nowrap">{t('shell.judgeStrictStandard')}</ToggleGroupItem>
                  <ToggleGroupItem value="strict" className="whitespace-nowrap">{t('shell.judgeStrictStrict')}</ToggleGroupItem>
                </ToggleGroup>
              </div>

              <div className="flex shrink-0 items-center gap-2">
                <span className="whitespace-nowrap text-[12px] text-muted-foreground">{t('shell.judgeOnError')}</span>
                <Select
                  value={judge.on_error}
                  onValueChange={(value) => { void saveJudge({ on_error: value as JudgeSettings['on_error'] }) }}
                  disabled={judgeSaving}
                >
                  <SelectTrigger aria-label={t('shell.judgeOnError')} className="h-8 w-[104px] bg-card">
                    <SelectValue />
                  </SelectTrigger>
                  <SelectContent>
                    <SelectItem value="review">{t('shell.judgeOnErrorReview')}</SelectItem>
                    <SelectItem value="deny">{t('shell.judgeOnErrorDeny')}</SelectItem>
                  </SelectContent>
                </Select>
              </div>

              <p className="min-w-0 text-[12px] text-muted-foreground min-[1024px]:ml-auto min-[1024px]:flex-1 min-[1024px]:text-right">
                {t('shell.judgeRulesHint', { source: judgeSourceText, model: judgeModelText })}
              </p>
            </>
          )}

          {judgeLoading && <span className="text-[12px] text-muted-foreground">{t('shell.loading')}</span>}
          {judgeError && <p className="w-full break-all text-[11px] text-destructive">{t('shell.judgeSaveFailed', { error: judgeError })}</p>}
        </div>
      </div>

      <div className="flex flex-wrap items-center gap-3">
        <FilterPills items={scopeItems} value={scope} onChange={selectScope} />
        {scope === 'asset' && (
          <Select value={scopeId || '__all__'} onValueChange={selectAsset}>
            <SelectTrigger aria-label={t('shell.approvalsRuleScopeAsset')} className="h-9 w-[180px] shrink-0 bg-card">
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
        {scopeTag && (
          <span className="inline-flex items-center gap-1 rounded-full border border-border bg-card px-2.5 py-1 text-[12px] text-muted-foreground">
            {scopeTag}
            <button
              type="button"
              onClick={clearScopeTag}
              aria-label={t('shell.approvalsRuleScopeClear')}
              title={t('shell.approvalsRuleScopeClear')}
              className="rounded text-muted-foreground hover:text-foreground"
            >
              <X className="h-3 w-3" />
            </button>
          </span>
        )}
      </div>

      {error && <p role="status" className="text-[12px] text-warning">{t('shell.loadFailed')}：{error}</p>}

      {/* 自定义规则 */}
      <TableCard>
        <div className="flex flex-wrap items-center gap-2 border-b border-border px-4 py-3">
          <h2 className="text-[14px] font-semibold text-foreground">{t('shell.approvalsCustomTitle', { count: rules.length })}</h2>
        </div>
        {loading ? (
          <div className="flex h-32 items-center justify-center gap-2 text-[13px] text-muted-foreground">
            <Spinner className="h-5 w-5" />
            {t('shell.loading')}
          </div>
        ) : rules.length === 0 ? (
          <EmptyState compact title={t('shell.approvalsRuleEmpty')} />
        ) : (
          <div className="overflow-x-auto">
            <table className="w-full min-w-[560px] table-fixed border-collapse text-[13px] sm:min-w-0 min-[1024px]:min-w-[880px] min-[1440px]:min-w-0">
              <colgroup>
                <col className="w-[46px] min-[1024px]:w-[62px]" />
                <col className="w-[26%] min-[1024px]:w-[210px]" />
                <col className="w-[58px] min-[1024px]:w-[92px]" />
                <col />
                <col className="w-[64px] min-[1024px]:w-[96px]" />
                <col className="hidden min-[1024px]:table-cell min-[1024px]:w-[130px]" />
                <col className="hidden min-[1024px]:table-cell min-[1024px]:w-[140px]" />
                <col className="w-[58px] min-[1024px]:w-[8em]" />
              </colgroup>
              <thead>
                <tr className="ws-table-head h-10 border-b border-border text-[12px] font-medium text-muted-foreground">
                  <th className="px-3 text-left font-medium">{t('shell.approvalsRuleColEnabled')}</th>
                  <th className="px-3 text-left font-medium">{t('shell.approvalsRuleColName')}</th>
                  <th className="px-3 text-left font-medium">{t('shell.approvalsRuleColTool')}</th>
                  <th className="px-3 text-left font-medium">{t('shell.approvalsRuleColCondition')}</th>
                  <th className="px-3 text-left font-medium">{t('shell.approvalsRuleColAction')}</th>
                  <th className="hidden px-3 text-left font-medium min-[1024px]:table-cell">{t('shell.approvalsRuleColScope')}</th>
                  <th className="hidden px-3 text-left font-medium min-[1024px]:table-cell">{t('shell.approvalsRuleColHits')}</th>
                  <th className="px-3 text-right font-medium">{t('shell.approvalsRuleColActions')}</th>
                </tr>
              </thead>
              <tbody>
                {rules.map((rule) => (
                  <tr key={rule.id} className="border-b border-border/70 transition-colors hover:bg-muted/30">
                    <td className="px-3 py-2.5">
                      <Switch
                        checked={rule.enabled}
                        onCheckedChange={(value) => { void toggleRule(rule, value) }}
                        aria-label={t('shell.approvalsRuleColEnabled')}
                      />
                    </td>
                    <td className="min-w-0 px-3 py-2.5">
                      <span className="block truncate text-[13px] font-medium text-foreground" title={rule.name}>{rule.name}</span>
                      {(rule.source === 'approval' || rule.note) && (
                        <div className="flex min-w-0 items-center gap-1.5">
                          {rule.source === 'approval' && (
                            <span className="shrink-0 rounded bg-primary/10 px-1 py-0.5 text-[10.5px] text-primary">{t('shell.approvalsRuleFromApproval')}</span>
                          )}
                          {rule.note && <p className="min-w-0 truncate text-[11px] text-muted-foreground" title={rule.note}>{rule.note}</p>}
                        </div>
                      )}
                      {rowError[rule.id] && <p className="break-all text-[11px] text-destructive">{t('shell.approvalsRuleRowFailed', { error: rowError[rule.id] })}</p>}
                    </td>
                    <td className="whitespace-nowrap px-3 py-2.5 text-[12px] text-secondary-foreground">{t(RULE_TOOL_KEYS[rule.tool] || RULE_TOOL_KEYS.http)}</td>
                    <td className="min-w-0 px-3 py-2.5">
                      <span className="block truncate font-mono text-[12px] text-foreground" title={ruleMatchSummary(rule, t)}>{ruleMatchSummary(rule, t)}</span>
                    </td>
                    <td className="px-3 py-2.5"><RuleActionBadge action={rule.action} /></td>
                    <td className="hidden px-3 py-2.5 text-[12px] text-secondary-foreground min-[1024px]:table-cell">
                      <span className="block truncate" title={rule.scope_label}>{rule.scope_label || rule.scope}</span>
                    </td>
                    <td className="hidden whitespace-nowrap px-3 py-2.5 text-[12px] text-muted-foreground min-[1024px]:table-cell">{hitsText(rule, t)}</td>
                    <td className="px-3 py-2.5">
                      <div className="flex items-center justify-end gap-0.5">
                        <Button type="button" variant="ghost" size="icon-xs" aria-label={t('shell.approvalsRuleEdit')} title={t('shell.approvalsRuleEdit')} onClick={() => openEdit(rule)} className="text-muted-foreground">
                          <Pencil className="h-3.5 w-3.5" />
                        </Button>
                        <Button type="button" variant="ghost" size="icon-xs" aria-label={t('shell.approvalsRuleDelete')} title={t('shell.approvalsRuleDelete')} onClick={() => { void removeRule(rule) }} className="text-muted-foreground hover:text-destructive">
                          <Trash2 className="h-3.5 w-3.5" />
                        </Button>
                      </div>
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
      </TableCard>

      {/* 内置规则（按工具分组，可折叠） */}
      <TableCard>
        <button
          type="button"
          onClick={() => setBuiltinsOpen((current) => !current)}
          className="flex w-full items-center gap-2 border-b border-border px-4 py-3 text-left"
        >
          {builtinsOpen ? <ChevronDown className="h-3.5 w-3.5 text-muted-foreground" /> : <ChevronRight className="h-3.5 w-3.5 text-muted-foreground" />}
          <h2 className="text-[14px] font-semibold text-foreground">{t('shell.approvalsBuiltinTitle')}</h2>
          <span className="text-[12px] text-muted-foreground">{builtins.length}</span>
        </button>
        {builtinsOpen && (
          <div>
            <p className="border-b border-border/60 px-4 py-2 text-[11px] text-muted-foreground">
              {t('shell.approvalsBuiltinNote')}
              {judge?.active && <> {t('shell.judgeBuiltinActive')}</>}
            </p>
            {builtinGroups.map(([tool, group]) => (
              <div key={tool}>
                <div className="border-b border-border/60 bg-muted/20 px-4 py-1.5 text-[11px] font-semibold uppercase tracking-wider text-muted-foreground">
                  {t(BUILTIN_GROUP_KEYS[tool] || BUILTIN_GROUP_KEYS.http)}
                </div>
                <table className="w-full table-fixed border-collapse text-[13px]">
                  <tbody>
                    {group.map((builtin) => (
                      <tr key={builtin.id} className="border-b border-border/70 last:border-b-0">
                        <td className="w-[46px] px-3 py-2.5 min-[1024px]:w-[62px]">
                          <Switch
                            checked={builtin.enabled}
                            onCheckedChange={(value) => { void toggleBuiltin(builtin, value) }}
                            aria-label={builtin.name}
                          />
                        </td>
                        <td className="w-[42%] min-w-0 px-3 py-2.5 min-[1280px]:w-[360px]">
                          <span className="line-clamp-2 block whitespace-normal break-words text-[13px] leading-snug text-foreground" title={builtin.name}>{builtin.name}</span>
                          {builtinError[builtin.id] && (
                            <p className="break-all text-[11px] text-destructive">{t('shell.approvalsBuiltinToggleFailed', { error: builtinError[builtin.id] })}</p>
                          )}
                        </td>
                        <td className="w-[96px] px-3 py-2.5 min-[1024px]:w-[160px]">
                          <span className={cn('rounded px-1.5 py-0.5 text-[11px] font-medium', builtin.class === 'hard' ? 'bg-muted text-secondary-foreground' : 'bg-muted/60 text-muted-foreground')}>
                            {t(builtin.class === 'hard' ? 'shell.approvalsBuiltinClassHard' : 'shell.approvalsBuiltinClassSoft')}
                          </span>
                        </td>
                        <td className="min-w-0 px-3 py-2.5">
                          <span className="block text-[12px] text-muted-foreground">{builtin.description}</span>
                        </td>
                      </tr>
                    ))}
                  </tbody>
                </table>
              </div>
            ))}
          </div>
        )}
      </TableCard>

      <ApprovalRuleSheet
        open={sheetOpen}
        onOpenChange={setSheetOpen}
        rule={editing}
        onSaved={() => { onToast(t('shell.approvalsRuleSaved')); void load() }}
      />
      <ApprovalTestSheet open={testOpen} onOpenChange={setTestOpen} taskId={scope === 'task' ? scopeId : undefined} />
    </div>
  )
}
