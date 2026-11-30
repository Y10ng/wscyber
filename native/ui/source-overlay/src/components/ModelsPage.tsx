import { useCallback, useEffect, useMemo, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { Loader2, Pencil, Plus, Trash2, Zap } from 'lucide-react'
import {
  Button, Callout, Collapsible, Dialog, DialogContent, Field, Input, Select, SelectContent,
  SelectItem, SelectTrigger, SelectValue, Sheet, SheetContent, Spinner, Switch,
} from '@cyber/ui'
import { cn } from '@cyber/theme'
import {
  createMyModel, deleteMyModel, getMyModel, getMyModels, listModelUsers, setMyActiveModel,
  setPlatformModelPolicy, testMyModel, updateMyModel,
  type ModelUserItem, type ModelUserList, type MyModelInput, type MyModelProfile, type MyModelStatus,
  type MyModelTestResult, type MyModelsView, type ServerStatus,
} from '../api'
import { Page, PageHeader, FilterPills, type FilterPillItem } from './PageFrame'
import { DialogFooterRow, DialogHeaderRow } from './ui-dialog'
import ConfigPanel from './ConfigPanel'
import JudgeModelCard from './JudgeModelCard'
import { showToast } from '../lib/toast'
import { usePolling } from '../hooks/usePolling'

interface Props {
  onOpenMenu: () => void
  isAdmin: boolean
  status: ServerStatus | null
  capabilities?: readonly string[]
  /** 自己的模型/开关变化后通知 App 刷新侧栏与 hook 缓存。 */
  onChanged: () => void
  onOpenRules: () => void
}

type TabKey = 'mine' | 'platform' | 'users'

interface ModelDraft {
  name: string
  provider: 'openai' | 'anthropic'
  base_url: string
  api_key: string
  model: string
  proxy: string
  timeout?: number
  max_tokens?: number
  context_window?: number
  images: boolean
}

function blankDraft(): ModelDraft {
  return {
    name: '', provider: 'openai', base_url: '', api_key: '', model: '',
    proxy: '', timeout: undefined, max_tokens: undefined, context_window: undefined, images: false,
  }
}

function draftOf(profile: MyModelProfile): ModelDraft {
  return {
    name: profile.name,
    provider: profile.provider === 'anthropic' ? 'anthropic' : 'openai',
    base_url: profile.base_url,
    api_key: '',
    model: profile.model,
    proxy: profile.proxy || '',
    timeout: profile.timeout > 0 ? profile.timeout : undefined,
    max_tokens: profile.max_tokens > 0 ? profile.max_tokens : undefined,
    context_window: profile.context_window > 0 ? profile.context_window : undefined,
    images: profile.images === true,
  }
}

function positiveInteger(value: string): number | undefined {
  const n = Number(value)
  return Number.isSafeInteger(n) && n > 0 ? n : undefined
}

function SourceBadge({ source }: { source: string }) {
  const { t } = useTranslation('chat')
  const label = source === 'own'
    ? t('shell.myModelSourceOwn')
    : source === 'platform' ? t('shell.myModelSourcePlatform') : t('shell.myModelSourceNone')
  return (
    <span
      className={cn(
        'shrink-0 rounded px-1.5 py-0.5 text-[10.5px] font-medium',
        source === 'own'
          ? 'bg-[var(--brand-soft)] text-[var(--brand-primary)]'
          : source === 'platform'
            ? 'bg-warning/15 text-warning'
            : 'bg-muted text-muted-foreground',
      )}
    >
      {label}
    </span>
  )
}

function TestResultLine({ result, error }: { result?: MyModelTestResult; error?: string }) {
  const { t } = useTranslation('chat')
  if (error) return <span className="text-[11px] text-destructive">{t('shell.myModelTestFailed', { error })}</span>
  if (!result) return null
  return result.ok
    ? <span className="text-[11px] text-success">{t('shell.myModelTestOk', { ms: result.latency_ms ?? 0 })}</span>
    : <span className="text-[11px] text-destructive">{t('shell.myModelTestFailed', { error: result.error || '—' })}</span>
}

/**
 * P6d：我的模型（对所有用户可见）。三个页签：我的模型 / 平台默认（管理员）/
 * 用户配置情况（管理员）。档的增删改测切都只操作自己的；平台默认沿用原模型页。
 */
export default function ModelsPage({ onOpenMenu, isAdmin, status, capabilities = [], onChanged, onOpenRules }: Props) {
  const { t } = useTranslation('chat')
  const [tab, setTab] = useState<TabKey>('mine')
  const [view, setView] = useState<MyModelsView | null>(null)
  const [modelStatus, setModelStatus] = useState<MyModelStatus | null>(null)
  const [loading, setLoading] = useState(true)
  const [loadError, setLoadError] = useState('')

  const [drawerOpen, setDrawerOpen] = useState(false)
  const [editing, setEditing] = useState<MyModelProfile | null>(null)
  const [draft, setDraft] = useState<ModelDraft>(blankDraft)
  const [saving, setSaving] = useState(false)
  const [testingDrawer, setTestingDrawer] = useState(false)
  const [drawerError, setDrawerError] = useState('')
  const [drawerTest, setDrawerTest] = useState<MyModelTestResult | null>(null)
  const [drawerTestError, setDrawerTestError] = useState('')

  const [switchingID, setSwitchingID] = useState('')
  const [rowTests, setRowTests] = useState<Record<string, { testing?: boolean; result?: MyModelTestResult; error?: string }>>({})

  const [deleteTarget, setDeleteTarget] = useState<MyModelProfile | null>(null)
  const [deleting, setDeleting] = useState(false)
  const [deleteError, setDeleteError] = useState('')

  const [savingPolicy, setSavingPolicy] = useState(false)
  const [policyError, setPolicyError] = useState('')
  const [users, setUsers] = useState<ModelUserList | null>(null)
  const [usersLoading, setUsersLoading] = useState(false)
  const [usersError, setUsersError] = useState('')

  const load = useCallback(async () => {
    setLoading(true)
    setLoadError('')
    try {
      const [models, state] = await Promise.all([getMyModels(), getMyModel()])
      setView(models)
      setModelStatus(state)
    } catch (err) {
      setLoadError(err instanceof Error ? err.message : String(err))
    } finally {
      setLoading(false)
    }
  }, [])

  useEffect(() => { void load() }, [load])

  // 节点就绪状态由 Hub 异步刷新：我的模型页停留时低频重取，配置保存后也能转“就绪”。
  const refreshStatus = useCallback(async () => {
    try { setModelStatus(await getMyModel()) } catch { /* 保留现有展示 */ }
  }, [])
  usePolling(() => { void refreshStatus() }, 3000, tab === 'mine')

  const loadUsers = useCallback(async () => {
    setUsersLoading(true)
    setUsersError('')
    try {
      setUsers(await listModelUsers())
    } catch (err) {
      setUsersError(err instanceof Error ? err.message : String(err))
    } finally {
      setUsersLoading(false)
    }
  }, [])

  useEffect(() => {
    if (tab === 'users' && isAdmin) void loadUsers()
  }, [tab, isAdmin, loadUsers])

  const openNew = () => {
    setEditing(null)
    setDraft(blankDraft())
    setDrawerError('')
    setDrawerTest(null)
    setDrawerTestError('')
    setDrawerOpen(true)
  }

  const openEdit = (profile: MyModelProfile) => {
    setEditing(profile)
    setDraft(draftOf(profile))
    setDrawerError('')
    setDrawerTest(null)
    setDrawerTestError('')
    setDrawerOpen(true)
  }

  // 后端测试接口只测已存档的档；测试按钮先保存（新建或更新）再测。
  const persist = useCallback(async (): Promise<MyModelProfile | null> => {
    setSaving(true)
    setDrawerError('')
    try {
      const input: MyModelInput = {
        name: draft.name.trim(),
        provider: draft.provider,
        base_url: draft.base_url.trim(),
        model: draft.model.trim(),
        proxy: draft.proxy.trim(),
      }
      if (draft.api_key.trim() !== '') input.api_key = draft.api_key.trim()
      if (draft.timeout !== undefined) input.timeout = draft.timeout
      if (draft.max_tokens !== undefined) input.max_tokens = draft.max_tokens
      if (draft.context_window !== undefined) input.context_window = draft.context_window
      if (draft.images) input.images = true
      const saved = editing ? await updateMyModel(editing.id, input) : await createMyModel(input)
      setEditing(saved)
      setDraft((current) => ({ ...draftOf(saved), provider: current.provider, api_key: '' }))
      await load()
      onChanged()
      return saved
    } catch (err) {
      setDrawerError(err instanceof Error ? err.message : String(err))
      return null
    } finally {
      setSaving(false)
    }
  }, [draft, editing, load, onChanged])

  const save = async () => {
    if (saving || testingDrawer) return
    const saved = await persist()
    if (saved) setDrawerOpen(false)
  }

  const testDraft = async () => {
    if (saving || testingDrawer) return
    setTestingDrawer(true)
    setDrawerTest(null)
    setDrawerTestError('')
    try {
      const saved = await persist()
      if (!saved) return
      const result = await testMyModel(saved.id)
      setDrawerTest(result)
      setRowTests((current) => ({ ...current, [saved.id]: { result } }))
    } catch (err) {
      setDrawerTestError(err instanceof Error ? err.message : String(err))
    } finally {
      setTestingDrawer(false)
    }
  }

  const activate = async (profile: MyModelProfile) => {
    if (switchingID || view?.active_profile_id === profile.id) return
    setSwitchingID(profile.id)
    try {
      const next = await setMyActiveModel(profile.id)
      setModelStatus(next)
      await load()
      onChanged()
      showToast(t('shell.myModelSwitchedNextTurn'))
    } catch (err) {
      showToast(err instanceof Error ? err.message : String(err))
    } finally {
      setSwitchingID('')
    }
  }

  const testRow = async (profile: MyModelProfile) => {
    setRowTests((current) => ({ ...current, [profile.id]: { testing: true } }))
    try {
      const result = await testMyModel(profile.id)
      setRowTests((current) => ({ ...current, [profile.id]: { result } }))
    } catch (err) {
      setRowTests((current) => ({ ...current, [profile.id]: { error: err instanceof Error ? err.message : String(err) } }))
    }
  }

  const remove = async () => {
    if (!deleteTarget || deleting) return
    const wasActive = view?.active_profile_id === deleteTarget.id
    setDeleting(true)
    setDeleteError('')
    try {
      const next = await deleteMyModel(deleteTarget.id)
      setView(next)
      setDeleteTarget(null)
      await load()
      onChanged()
      if (wasActive && next.active_profile_id === '') showToast(t('shell.myModelDeleteCurrentHint'))
    } catch (err) {
      setDeleteError(err instanceof Error ? err.message : String(err))
    } finally {
      setDeleting(false)
    }
  }

  const togglePolicy = async (allow: boolean) => {
    setSavingPolicy(true)
    setPolicyError('')
    try {
      const res = await setPlatformModelPolicy(allow)
      setView((current) => current ? { ...current, platform: { ...current.platform, ...res.platform } } : current)
      onChanged()
    } catch (err) {
      setPolicyError(err instanceof Error ? err.message : String(err))
    } finally {
      setSavingPolicy(false)
    }
  }

  const source = view?.source || modelStatus?.source || 'none'
  const effective = view?.effective || modelStatus?.effective || null
  const node = modelStatus?.node
  const items = view?.items ?? []
  const tabItems = useMemo<FilterPillItem<TabKey>[]>(() => {
    const list: FilterPillItem<TabKey>[] = [{ key: 'mine', label: t('shell.myModelTabMine') }]
    if (isAdmin) {
      list.push({ key: 'platform', label: t('shell.myModelTabPlatform') })
      list.push({ key: 'users', label: t('shell.myModelTabUsers') })
    }
    return list
  }, [isAdmin, t])

  const userStatus = (user: ModelUserItem): { label: string; cls: string } => {
    if (!user.configured) return { label: t('shell.myModelStatusNone'), cls: 'text-muted-foreground' }
    if (!user.node_running) return { label: t('shell.myModelStatusNotRunning'), cls: 'text-warning' }
    return { label: t('shell.myModelStatusOk'), cls: 'text-success' }
  }

  return (
    <Page contentClassName="space-y-4">
      <PageHeader title={t('shell.modelsTitle')} onOpenMenu={onOpenMenu} menuLabel={t('shell.openMenu')} />
      <p className="text-[12px] text-muted-foreground">{t('shell.modelsHelp')}</p>

      {isAdmin && <FilterPills items={tabItems} value={tab} onChange={setTab} />}

      {loadError && (
        <div className="rounded-lg border border-border bg-card p-4">
          <Callout tone="destructive">{loadError}</Callout>
          <Button type="button" variant="outline" size="sm" className="mt-3 h-8" onClick={() => void load()}>{t('webapi.usageRetry')}</Button>
        </div>
      )}

      {tab === 'mine' && (
        loading && !view ? (
          <div className="flex h-40 items-center justify-center gap-2 text-[13px] text-muted-foreground">
            <Spinner className="h-5 w-5" />
            {t('shell.loading')}
          </div>
        ) : (
          <div className="space-y-4">
            <div className="rounded-lg border border-border bg-card p-4">
              <div className="flex flex-wrap items-center gap-x-3 gap-y-2">
                <span className="text-[12px] text-muted-foreground">{t('shell.myModelCurrent')}</span>
                {effective ? (
                  <span className="min-w-0 text-[14px] font-medium text-foreground">
                    {effective.name}
                    <span className="text-muted-foreground"> · {effective.model}</span>
                  </span>
                ) : (
                  <span className="text-[14px] text-muted-foreground">—</span>
                )}
                <SourceBadge source={source} />
                <span className="ml-auto flex items-center gap-1.5 text-[12px]">
                  <span className="text-muted-foreground">{t('shell.myModelNodeStatus')}</span>
                  <span className={cn('inline-flex items-center gap-1.5 font-medium', node?.ready ? 'text-success' : 'text-warning')}>
                    <span aria-hidden className={cn('h-1.5 w-1.5 rounded-full', node?.ready ? 'bg-success' : 'bg-warning')} />
                    {node?.ready ? t('shell.myModelNodeReady') : t('shell.myModelNodeStatusNotReady')}
                  </span>
                </span>
              </div>
              {node?.config_error && <p className="mt-2 text-[12px] text-destructive">{node.config_error}</p>}
              {source === 'none' && <Callout tone="warning" className="mt-3">{t('shell.myModelEmpty')}</Callout>}
            </div>

            <div className="rounded-lg border border-border bg-card">
              <div className="flex flex-wrap items-center gap-2 border-b border-border px-4 py-3">
                <h2 className="text-[14px] font-semibold text-foreground">{t('shell.myModelTabMine')}</h2>
                <span className="text-[12px] text-muted-foreground">{items.length}</span>
                <div className="ml-auto">
                  <Button type="button" size="sm" className="h-9" onClick={openNew}>
                    <Plus className="mr-1.5 h-3.5 w-3.5" />
                    {t('shell.myModelAdd')}
                  </Button>
                </div>
              </div>
              {items.length === 0 ? (
                <p className="px-4 py-6 text-[13px] text-muted-foreground">{t('shell.myModelNoModelsYet')}</p>
              ) : (
                <ul className="divide-y divide-border/70">
                  {items.map((profile) => {
                    const row = rowTests[profile.id]
                    return (
                      <li key={profile.id} className="flex flex-col gap-2 px-4 py-3 sm:flex-row sm:items-center">
                        <label className="flex min-w-0 flex-1 items-start gap-2.5">
                          <input
                            type="radio"
                            name="my-model-active"
                            checked={profile.id === view?.active_profile_id}
                            onChange={() => { void activate(profile) }}
                            disabled={!!switchingID}
                            className="mt-1 h-4 w-4 shrink-0 accent-[var(--brand-primary)]"
                            aria-label={t('shell.myModelSetActive')}
                          />
                          <span className="min-w-0">
                            <span className="flex min-w-0 flex-wrap items-center gap-1.5">
                              <span className="truncate text-[13px] font-medium text-foreground" title={profile.name}>{profile.name}</span>
                              {profile.id === view?.active_profile_id && (
                                <span className="shrink-0 rounded bg-[var(--brand-soft)] px-1.5 text-[10.5px] font-medium text-[var(--brand-primary)]">
                                  {t('shell.myModelActiveBadge')}
                                </span>
                              )}
                              {switchingID === profile.id && <Loader2 className="h-3 w-3 animate-spin text-muted-foreground" />}
                            </span>
                            <span className="block truncate font-mono text-[12px] text-muted-foreground" title={profile.base_url}>{profile.base_url}</span>
                            <span className="block truncate text-[12px] text-secondary-foreground">
                              {t('shell.myModelModel')} <span className="font-mono">{profile.model}</span>
                              <span className="text-muted-foreground"> · {profile.api_key_set ? t('shell.myModelKeySaved') : t('shell.myModelKeyMissing')}</span>
                            </span>
                          </span>
                        </label>
                        <div className="flex flex-wrap items-center gap-1.5 sm:justify-end">
                          <TestResultLine result={row?.result} error={row?.error} />
                          <Button type="button" variant="outline" size="sm" className="h-8" disabled={row?.testing} onClick={() => { void testRow(profile) }}>
                            {row?.testing ? <Loader2 className="mr-1.5 h-3.5 w-3.5 animate-spin" /> : <Zap className="mr-1.5 h-3.5 w-3.5" />}
                            {t('shell.myModelTest')}
                          </Button>
                          <Button type="button" variant="outline" size="sm" className="h-8" onClick={() => openEdit(profile)}>
                            <Pencil className="mr-1.5 h-3.5 w-3.5" />
                            {t('shell.myModelEdit')}
                          </Button>
                          <Button
                            type="button"
                            variant="ghost"
                            size="icon-sm"
                            className="text-muted-foreground hover:text-destructive"
                            aria-label={t('shell.myModelDelete')}
                            onClick={() => { setDeleteError(''); setDeleteTarget(profile) }}
                          >
                            <Trash2 className="h-4 w-4" />
                          </Button>
                        </div>
                      </li>
                    )
                  })}
                </ul>
              )}
            </div>
          </div>
        )
      )}

      {tab === 'platform' && isAdmin && (
        <div className="space-y-4">
          <div className="rounded-lg border border-border bg-card p-4">
            <label className="flex items-center gap-2.5">
              <Switch
                checked={view?.platform.allow_users ?? false}
                onCheckedChange={(checked) => { void togglePolicy(checked) }}
                disabled={savingPolicy || loading}
              />
              <span className="text-[13px] font-medium text-foreground">{t('shell.platformModelAllowLabel')}</span>
              {savingPolicy && <Loader2 className="h-3.5 w-3.5 animate-spin text-muted-foreground" />}
            </label>
            <p className="mt-1.5 text-[12px] leading-relaxed text-muted-foreground">{t('shell.platformModelAllowHint')}</p>
            {policyError && <Callout tone="destructive" className="mt-3">{policyError}</Callout>}
          </div>
          <ConfigPanel
            variant="page"
            open
            status={status}
            capabilities={capabilities}
            initialSection="llm"
            onClose={() => {}}
            onSaved={onChanged}
          />
          <JudgeModelCard onOpenRules={onOpenRules} />
        </div>
      )}

      {tab === 'users' && isAdmin && (
        <div className="overflow-x-auto rounded-lg border border-border bg-card">
          {usersError && <Callout tone="destructive" className="m-3">{usersError}</Callout>}
          {usersLoading ? (
            <div className="flex h-32 items-center justify-center gap-2 text-[13px] text-muted-foreground">
              <Spinner className="h-5 w-5" />
              {t('shell.loading')}
            </div>
          ) : (
            <table className="w-full min-w-[680px] border-separate border-spacing-0 text-left">
              <thead>
                <tr>
                  {[t('shell.myModelUsersUser'), t('shell.myModelUsersRole'), t('shell.myModelUsersProfiles'), t('shell.myModelUsersEffective'), t('shell.myModelUsersNode'), t('shell.myModelUsersStatus')].map((label) => (
                    <th key={label} scope="col" className="border-b border-border px-3 py-2 text-[12px] font-semibold text-[var(--text-secondary)]">{label}</th>
                  ))}
                </tr>
              </thead>
              <tbody>
                {(users?.items ?? []).map((user) => {
                  const state = userStatus(user)
                  return (
                    <tr key={user.user_id} className="h-[38px]">
                      <td className="border-b border-border/40 px-3">
                        <span className="block truncate text-[13px] text-foreground">{user.display_name || user.username}</span>
                        <span className="block truncate text-[11px] text-muted-foreground">{user.username}</span>
                      </td>
                      <td className="border-b border-border/40 px-3 text-[12px] text-secondary-foreground">{user.role === 'admin' ? t('users.roleAdmin') : t('users.roleUser')}</td>
                      <td className="border-b border-border/40 px-3 font-mono text-[12px] tabular-nums text-foreground">{user.profiles}</td>
                      <td className="border-b border-border/40 px-3">
                        <span className="flex min-w-0 flex-wrap items-center gap-1.5">
                          <SourceBadge source={user.source} />
                          {user.effective
                            ? <span className="min-w-0 truncate font-mono text-[12px] text-foreground">{user.effective.model}</span>
                            : <span className="text-[12px] text-muted-foreground">—</span>}
                        </span>
                      </td>
                      <td className="border-b border-border/40 px-3 text-[12px]">
                        <span className={cn(user.node_running ? 'text-success' : 'text-muted-foreground')}>
                          {user.node_running ? t('shell.myModelNodeRunningYes') : t('shell.myModelNodeRunningNo')}
                        </span>
                      </td>
                      <td className="border-b border-border/40 px-3 text-[12px]">
                        <span className={state.cls}>{state.label}</span>
                      </td>
                    </tr>
                  )
                })}
              </tbody>
            </table>
          )}
        </div>
      )}

      {/* 添加 / 编辑抽屉：照网络代理页的 Sheet 结构。 */}
      <Sheet open={drawerOpen} onOpenChange={(next) => { if (!next && !saving && !testingDrawer) setDrawerOpen(false) }}>
        <SheetContent side="right" closeLabel={t('webapi.close')} aria-describedby={undefined} className="flex w-[min(560px,100vw)] max-w-none flex-col gap-0 p-0">
          <DialogHeaderRow title={editing ? t('shell.myModelEditTitle') : t('shell.myModelAdd')} />
          <div className="min-h-0 flex-1 space-y-3 overflow-auto px-5 py-4">
            <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
              <Field label={t('shell.myModelName')} className="sm:col-span-2">
                <Input value={draft.name} onChange={(event) => setDraft({ ...draft, name: event.target.value })} disabled={saving} className="h-9" />
              </Field>
              <Field label={t('shell.myModelProvider')}>
                <Select value={draft.provider} onValueChange={(value) => setDraft({ ...draft, provider: value as ModelDraft['provider'] })} disabled={saving}>
                  <SelectTrigger className="h-9 bg-card" aria-label={t('shell.myModelProvider')}>
                    <SelectValue />
                  </SelectTrigger>
                  <SelectContent>
                    <SelectItem value="openai">{t('shell.myModelProviderOpenai')}</SelectItem>
                    <SelectItem value="anthropic">{t('shell.myModelProviderAnthropic')}</SelectItem>
                  </SelectContent>
                </Select>
              </Field>
              <Field label={t('shell.myModelModel')}>
                <Input value={draft.model} onChange={(event) => setDraft({ ...draft, model: event.target.value })} disabled={saving} className="h-9 font-mono text-[12px]" />
              </Field>
              <Field label={t('shell.myModelBaseUrl')} className="sm:col-span-2">
                <Input value={draft.base_url} onChange={(event) => setDraft({ ...draft, base_url: event.target.value })} disabled={saving} className="h-9 font-mono text-[12px]" placeholder="https://api.openai.com/v1" />
              </Field>
              <Field label={t('shell.myModelApiKey')} className="sm:col-span-2">
                <Input
                  type="password"
                  autoComplete="new-password"
                  value={draft.api_key}
                  onChange={(event) => setDraft({ ...draft, api_key: event.target.value })}
                  placeholder={editing?.api_key_set ? t('shell.myModelApiKeyKeep') : undefined}
                  disabled={saving}
                  className="h-9"
                />
              </Field>
            </div>

            <Collapsible title={t('shell.myModelAdvanced')} className="rounded-lg border border-border/70">
              <div className="grid grid-cols-1 gap-3 pt-2 sm:grid-cols-2">
                <Field label={t('shell.myModelProxy')}>
                  <Input value={draft.proxy} onChange={(event) => setDraft({ ...draft, proxy: event.target.value })} disabled={saving} className="h-9 font-mono text-[12px]" placeholder="http://127.0.0.1:7890" />
                </Field>
                <Field label={t('shell.myModelTimeout')}>
                  <Input type="number" min={1} value={draft.timeout ?? ''} onChange={(event) => setDraft({ ...draft, timeout: positiveInteger(event.target.value) })} disabled={saving} className="h-9" />
                </Field>
                <Field label={t('shell.myModelMaxTokens')}>
                  <Input type="number" min={1} value={draft.max_tokens ?? ''} onChange={(event) => setDraft({ ...draft, max_tokens: positiveInteger(event.target.value) })} disabled={saving} className="h-9" />
                </Field>
                <Field label={t('shell.myModelContextWindow')}>
                  <Input type="number" min={1} value={draft.context_window ?? ''} onChange={(event) => setDraft({ ...draft, context_window: positiveInteger(event.target.value) })} disabled={saving} className="h-9" />
                </Field>
                <label className="flex items-center gap-2 text-[13px] text-muted-foreground sm:col-span-2">
                  <Switch checked={draft.images} onCheckedChange={(checked) => setDraft({ ...draft, images: checked })} disabled={saving} />
                  {t('shell.myModelImages')}
                </label>
              </div>
            </Collapsible>

            {drawerTest && <TestResultLine result={drawerTest} />}
            {drawerTestError && <TestResultLine error={drawerTestError} />}
            {drawerError && <Callout tone="destructive">{drawerError}</Callout>}
          </div>
          <DialogFooterRow>
            <Button type="button" variant="outline" size="sm" className="h-9" disabled={saving || testingDrawer} onClick={() => setDrawerOpen(false)}>
              {t('shell.cancel')}
            </Button>
            <Button type="button" variant="outline" size="sm" className="h-9" disabled={saving || testingDrawer} onClick={() => { void testDraft() }}>
              {testingDrawer ? <Loader2 className="mr-1.5 h-3.5 w-3.5 animate-spin" /> : <Zap className="mr-1.5 h-3.5 w-3.5" />}
              {t('shell.myModelTest')}
            </Button>
            <Button type="button" size="sm" className="h-9" disabled={saving || testingDrawer} onClick={() => { void save() }}>
              {(saving && !testingDrawer) && <Loader2 className="mr-1.5 h-3.5 w-3.5 animate-spin" />}
              {t('shell.myModelSave')}
            </Button>
          </DialogFooterRow>
        </SheetContent>
      </Sheet>

      {/* 删除确认 */}
      <Dialog open={deleteTarget !== null} onOpenChange={(next) => { if (!next && !deleting) setDeleteTarget(null) }}>
        <DialogContent className="w-[min(440px,calc(100vw-2rem))] max-w-none p-0" aria-describedby={undefined}>
          <DialogHeaderRow title={t('shell.myModelDeleteTitle', { name: deleteTarget?.name ?? '' })} />
          <div className="space-y-3 px-5 py-4">
            <p className="text-[13px] text-muted-foreground">{t('shell.myModelDeleteBody')}</p>
            {deleteError && <Callout tone="destructive">{deleteError}</Callout>}
          </div>
          <DialogFooterRow>
            <Button type="button" variant="outline" size="sm" className="h-9" disabled={deleting} onClick={() => setDeleteTarget(null)}>
              {t('shell.cancel')}
            </Button>
            <Button type="button" variant="destructive" size="sm" className="h-9" disabled={deleting} onClick={() => { void remove() }}>
              {deleting && <Loader2 className="mr-1.5 h-3.5 w-3.5 animate-spin" />}
              {t('shell.myModelDelete')}
            </Button>
          </DialogFooterRow>
        </DialogContent>
      </Dialog>
    </Page>
  )
}
