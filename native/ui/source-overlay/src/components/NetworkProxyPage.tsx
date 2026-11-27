import { useCallback, useEffect, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { AlertTriangle, Check, Lock, Loader2, Plus, Trash2, X } from 'lucide-react'
import {
  Button, Callout, Checkbox, Dialog, DialogContent, Field, Input, Select, SelectContent, SelectItem,
  SelectTrigger, SelectValue, Sheet, SheetContent, SheetTitle, Spinner, Textarea, Tooltip, TooltipContent, TooltipTrigger,
} from '@cyber/ui'
import { cn } from '@cyber/theme'
import { Page, PageHeader } from './PageFrame'
import { DialogFooterRow, DialogHeaderRow } from './ui-dialog'
import {
  APIError, createWebApiProxy, deleteWebApiProxy, getWebApiEgressSettings, listWebApiProxies,
  putWebApiEgressSettings, testWebApiProxy, updateWebApiProxy,
  type WebApiEgressSettingsView, type WebApiProxy, type WebApiProxyInput, type WebApiProxyTestResult,
  type WebApiProxyTestStage, type WebApiProxyType,
} from '../api'

interface Props {
  onOpenMenu: () => void
}

const PROXY_TYPES: WebApiProxyType[] = ['http', 'https', 'socks4', 'socks4a', 'socks5', 'socks5_tls']
const PROXY_TYPE_LABELS: Record<WebApiProxyType, string> = {
  http: 'HTTP',
  https: 'HTTPS',
  socks4: 'SOCKS4',
  socks4a: 'SOCKS4a',
  socks5: 'SOCKS5',
  socks5_tls: 'SOCKS5 + TLS',
}
const DIRECT_VALUE = '__direct__'

interface ProxyDraft {
  name: string
  type: WebApiProxyType
  host: string
  port: string
  username: string
  password: string
  clearPassword: boolean
  note: string
}

function draftOf(proxy: WebApiProxy | null): ProxyDraft {
  return {
    name: proxy?.name ?? '',
    type: proxy?.type ?? 'socks5',
    host: proxy?.host ?? '',
    port: proxy?.port ? String(proxy.port) : '',
    username: proxy?.username ?? '',
    password: '',
    clearPassword: false,
    note: proxy?.note ?? '',
  }
}

const STAGE_LABEL_KEYS: Record<WebApiProxyTestStage['stage'], string> = {
  proxy_connect: 'shell.proxyStageProxyConnect',
  proxy_auth: 'shell.proxyStageProxyAuth',
  target_connect: 'shell.proxyStageTargetConnect',
  tls: 'shell.proxyStageTls',
  http: 'shell.proxyStageHttp',
}

// 设置 → 网络代理（PX，契约 native/PROXY.md §6）：代理档列表、编辑抽屉（含测试连通）、
// 全局默认。测试连通只在已保存的代理上执行；删除被引用/默认代理由后端 409 阻止。
export default function NetworkProxyPage({ onOpenMenu }: Props) {
  const { t } = useTranslation('chat')
  const [proxies, setProxies] = useState<WebApiProxy[]>([])
  const [settings, setSettings] = useState<WebApiEgressSettingsView | null>(null)
  const [loading, setLoading] = useState(true)
  const [loadError, setLoadError] = useState('')

  const [sheetOpen, setSheetOpen] = useState(false)
  const [editing, setEditing] = useState<WebApiProxy | null>(null)
  const [draft, setDraft] = useState<ProxyDraft>(draftOf(null))
  const [saving, setSaving] = useState(false)
  const [saveError, setSaveError] = useState('')

  const [testURL, setTestURL] = useState('http://inventory.lab.example/')
  const [testing, setTesting] = useState(false)
  const [testResult, setTestResult] = useState<WebApiProxyTestResult | null>(null)
  const [testError, setTestError] = useState('')

  const [deleteTarget, setDeleteTarget] = useState<WebApiProxy | null>(null)
  const [deleting, setDeleting] = useState(false)
  const [deleteError, setDeleteError] = useState('')

  const [savingDefault, setSavingDefault] = useState(false)
  const [defaultError, setDefaultError] = useState('')

  const load = useCallback(async () => {
    setLoading(true)
    setLoadError('')
    try {
      const [list, egress] = await Promise.all([listWebApiProxies(), getWebApiEgressSettings()])
      setProxies(list.proxies)
      setSettings(egress)
    } catch (err) {
      setLoadError(err instanceof Error ? err.message : String(err))
    } finally {
      setLoading(false)
    }
  }, [])

  useEffect(() => { void load() }, [load])

  const patch = (value: Partial<ProxyDraft>) => setDraft((current) => ({ ...current, ...value }))
  const socks4 = draft.type === 'socks4' || draft.type === 'socks4a'

  const openNew = () => {
    setEditing(null)
    setDraft(draftOf(null))
    setSaveError('')
    setTestResult(null)
    setTestError('')
    setSheetOpen(true)
  }

  const openEdit = (proxy: WebApiProxy) => {
    setEditing(proxy)
    setDraft(draftOf(proxy))
    setSaveError('')
    setTestResult(null)
    setTestError('')
    setSheetOpen(true)
  }

  const save = async () => {
    if (saving) return
    const port = Number(draft.port)
    if (!draft.name.trim()) { setSaveError(t('shell.proxyName')); return }
    if (!draft.host.trim()) { setSaveError(t('shell.proxyHost')); return }
    if (!Number.isInteger(port) || port < 1 || port > 65535) { setSaveError(t('shell.proxyPort')); return }
    const input: WebApiProxyInput = {
      name: draft.name.trim(),
      type: draft.type,
      host: draft.host.trim(),
      port,
      note: draft.note.trim(),
    }
    if (!socks4) {
      if (draft.username.trim()) input.username = draft.username.trim()
      if (draft.clearPassword) input.password = ''
      else if (draft.password !== '') input.password = draft.password
    }
    setSaving(true)
    setSaveError('')
    try {
      if (editing) await updateWebApiProxy(editing.id, input)
      else await createWebApiProxy(input)
      setSheetOpen(false)
      await load()
    } catch (err) {
      setSaveError(err instanceof Error ? err.message : String(err))
    } finally {
      setSaving(false)
    }
  }

  const runTest = async () => {
    if (!editing || testing) return
    setTesting(true)
    setTestError('')
    setTestResult(null)
    try {
      setTestResult(await testWebApiProxy(editing.id, testURL.trim()))
    } catch (err) {
      setTestError(err instanceof Error ? err.message : String(err))
    } finally {
      setTesting(false)
    }
  }

  const remove = async () => {
    if (!deleteTarget || deleting) return
    setDeleting(true)
    setDeleteError('')
    try {
      await deleteWebApiProxy(deleteTarget.id)
      setDeleteTarget(null)
      await load()
    } catch (err) {
      if (err instanceof APIError && err.status === 409) {
        const parts: string[] = []
        const refs = err.meta?.references
        if (refs && (refs.assets > 0 || refs.tasks > 0)) {
          parts.push(t('shell.proxyDeleteInUse', { assets: refs.assets, tasks: refs.tasks }))
        }
        if (err.meta?.is_default) parts.push(t('shell.proxyDeleteDefault'))
        setDeleteError(parts.length > 0 ? parts.join('；') : err.message)
      } else {
        setDeleteError(err instanceof Error ? err.message : String(err))
      }
    } finally {
      setDeleting(false)
    }
  }

  const saveDefault = async (value: string) => {
    const nextID = value === DIRECT_VALUE ? null : value
    setSavingDefault(true)
    setDefaultError('')
    try {
      const view = await putWebApiEgressSettings(nextID)
      setSettings(view)
      await load()
    } catch (err) {
      setDefaultError(err instanceof Error ? err.message : String(err))
    } finally {
      setSavingDefault(false)
    }
  }

  const stageLabel = (stage: WebApiProxyTestStage['stage']) => t(STAGE_LABEL_KEYS[stage])
  const failedStage = testResult?.stages.find((stage) => !stage.ok)
  const testSummary = testResult
    ? testResult.ok
      ? t('shell.proxyTestOk', { status: testResult.status_code ?? '—', ms: testResult.total_ms })
      : t('shell.proxyTestFailed', {
        stage: failedStage ? stageLabel(failedStage.stage) : '—',
        reason: failedStage?.reason || '—',
      })
    : ''

  return (
    <Page contentClassName="space-y-4">
      <PageHeader title={t('shell.proxiesTitle')} onOpenMenu={onOpenMenu} menuLabel={t('shell.openMenu')} />
      <p className="text-[12px] text-muted-foreground">{t('shell.proxiesHelp')}</p>

      <div className="flex flex-col gap-4 min-[1280px]:flex-row min-[1280px]:items-start">
        {/* 左：代理列表 */}
        <div className="min-w-0 flex-1 rounded-lg border border-border bg-card">
          <div className="flex flex-wrap items-center gap-2 border-b border-border px-4 py-3">
            <h2 className="text-[14px] font-semibold text-foreground">{t('shell.proxiesCardTitle')}</h2>
            <span className="text-[12px] text-muted-foreground">{proxies.length}</span>
            <div className="ml-auto">
              <Button type="button" size="sm" className="h-9" onClick={openNew}>
                <Plus className="mr-1.5 h-3.5 w-3.5" />
                {t('shell.proxyNew')}
              </Button>
            </div>
          </div>

          {loadError && <p role="alert" className="border-b border-border px-4 py-2 text-[12px] text-destructive">{loadError}</p>}

          {loading ? (
            <div className="flex h-40 items-center justify-center gap-2 text-[13px] text-muted-foreground">
              <Spinner className="h-5 w-5" />
              {t('shell.loading')}
            </div>
          ) : proxies.length === 0 ? (
            <p className="px-4 py-6 text-[13px] text-muted-foreground">{t('shell.proxiesEmpty')}</p>
          ) : (
            <ul className="divide-y divide-border/70">
              {proxies.map((proxy) => {
                const assetsRefs = proxy.references?.assets ?? 0
                const tasksRefs = proxy.references?.tasks ?? 0
                const refsText = [
                  assetsRefs > 0 ? t('shell.proxyRefsAssets', { count: assetsRefs }) : '',
                  tasksRefs > 0 ? t('shell.proxyRefsTasks', { count: tasksRefs }) : '',
                ].filter(Boolean).join(' · ')
                return (
                  <li key={proxy.id}>
                    <div
                      role="button"
                      tabIndex={0}
                      onClick={() => openEdit(proxy)}
                      onKeyDown={(event) => {
                        if (event.key === 'Enter' || event.key === ' ') { event.preventDefault(); openEdit(proxy) }
                      }}
                      className="flex cursor-pointer items-center gap-3 px-4 py-2.5 transition-colors hover:bg-muted/40 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-inset focus-visible:ring-primary/40"
                    >
                      <div className="min-w-0 flex-1">
                        <div className="flex min-w-0 flex-wrap items-center gap-1.5">
                          <span className="truncate text-[13px] font-medium text-foreground" title={proxy.name}>{proxy.name}</span>
                          {proxy.has_password && (
                            <Tooltip>
                              <TooltipTrigger asChild>
                                <Lock className="h-3 w-3 shrink-0 text-muted-foreground" aria-label={t('shell.proxyHasPassword')} />
                              </TooltipTrigger>
                              <TooltipContent>{t('shell.proxyHasPassword')}</TooltipContent>
                            </Tooltip>
                          )}
                          {proxy.is_default && (
                            <span className="ws-st-badge shrink-0 bg-[var(--brand-soft)] px-1.5 text-[10.5px] font-medium text-[var(--brand-primary)]">
                              {t('shell.proxyDefaultBadge')}
                            </span>
                          )}
                        </div>
                        <div className="truncate font-mono text-[12px] text-muted-foreground" title={`${proxy.type} ${proxy.host}:${proxy.port}`}>
                          {proxy.type} {proxy.host}:{proxy.port}
                        </div>
                      </div>
                      {refsText !== '' && (
                        <span className="shrink-0 text-[12px] text-muted-foreground">{refsText}</span>
                      )}
                      <Button
                        type="button"
                        variant="ghost"
                        size="icon-sm"
                        aria-label={t('shell.proxyDelete')}
                        className="shrink-0 text-muted-foreground hover:text-destructive"
                        onClick={(event) => {
                          event.stopPropagation()
                          setDeleteError('')
                          setDeleteTarget(proxy)
                        }}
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

        {/* 右：全局默认 */}
        <aside className="w-full shrink-0 rounded-lg border border-border bg-card min-[1280px]:w-[360px]">
          <div className="border-b border-border px-4 py-3">
            <h2 className="text-[14px] font-semibold text-foreground">{t('shell.proxyDefaultTitle')}</h2>
          </div>
          <div className="space-y-3 p-4">
            <div className="flex flex-wrap items-center gap-2">
              <span className="shrink-0 text-[13px] text-muted-foreground">{t('shell.proxyDefaultLabel')}</span>
              <Select value={settings?.default_proxy_id ?? DIRECT_VALUE} onValueChange={(value) => { void saveDefault(value) }} disabled={loading || savingDefault}>
                <SelectTrigger className="h-9 min-w-0 flex-1 bg-card text-[13px]" aria-label={t('shell.proxyDefaultLabel')}>
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  <SelectItem value={DIRECT_VALUE}>{t('shell.proxyDefaultDirect')}</SelectItem>
                  {proxies.map((proxy) => (
                    <SelectItem key={proxy.id} value={proxy.id}>{proxy.name}</SelectItem>
                  ))}
                </SelectContent>
              </Select>
              {savingDefault && <Loader2 className="h-4 w-4 shrink-0 animate-spin text-muted-foreground" />}
            </div>
            {defaultError && <Callout tone="destructive">{defaultError}</Callout>}
            <div className="space-y-1.5 text-[12px] text-muted-foreground">
              <p>{t('shell.proxyDefaultNote1')}</p>
              <p>{t('shell.proxyDefaultNote2')}</p>
              <p>{t('shell.proxyDefaultNote3')}</p>
            </div>
            {settings?.tool_wrapper?.available === false && (
              <p role="status" className="flex items-start gap-1.5 text-[12px] leading-relaxed text-amber-600 dark:text-amber-400">
                <AlertTriangle className="mt-0.5 h-3.5 w-3.5 shrink-0" aria-hidden />
                {t('shell.proxyToolWrapperMissing')}
              </p>
            )}
          </div>
        </aside>
      </div>

      {/* 新建/编辑抽屉 */}
      <Sheet open={sheetOpen} onOpenChange={(next) => { if (!next && !saving) setSheetOpen(false) }}>
        <SheetContent side="right" closeLabel={t('webapi.close')} aria-describedby={undefined} className="flex w-[min(560px,100vw)] max-w-none flex-col gap-0 p-0">
          <DialogHeaderRow title={editing ? editing.name : t('shell.proxyNew')} />
          <div className="min-h-0 flex-1 space-y-3 overflow-auto px-5 py-4">
            <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
              <Field label={t('shell.proxyName')}>
                <Input value={draft.name} onChange={(event) => patch({ name: event.target.value })} disabled={saving} className="h-9" />
              </Field>
              <Field label={t('shell.proxyType')}>
                <Select value={draft.type} onValueChange={(value) => patch({ type: value as WebApiProxyType })} disabled={saving}>
                  <SelectTrigger className="h-9 bg-card" aria-label={t('shell.proxyType')}>
                    <SelectValue />
                  </SelectTrigger>
                  <SelectContent>
                    {PROXY_TYPES.map((type) => (
                      <SelectItem key={type} value={type}>{PROXY_TYPE_LABELS[type]}</SelectItem>
                    ))}
                  </SelectContent>
                </Select>
              </Field>
              <Field label={t('shell.proxyHost')}>
                <Input value={draft.host} onChange={(event) => patch({ host: event.target.value })} placeholder={t('shell.proxyHostPlaceholder')} disabled={saving} className="h-9 font-mono text-[12px]" />
              </Field>
              <Field label={t('shell.proxyPort')}>
                <Input type="number" min={1} max={65535} value={draft.port} onChange={(event) => patch({ port: event.target.value })} disabled={saving} className="h-9 font-mono text-[12px]" />
              </Field>
              <Field label={t('shell.proxyUsername')} hint={socks4 ? t('shell.proxySocks4NoAuth') : undefined}>
                <Input value={draft.username} onChange={(event) => patch({ username: event.target.value })} disabled={saving || socks4} className="h-9" autoComplete="off" />
              </Field>
              <Field label={t('shell.proxyPassword')}>
                <Input
                  type="password"
                  value={draft.password}
                  onChange={(event) => patch({ password: event.target.value })}
                  placeholder={editing?.has_password && !draft.clearPassword ? t('shell.proxyPasswordKeep') : undefined}
                  disabled={saving || socks4 || draft.clearPassword}
                  className="h-9"
                  autoComplete="new-password"
                />
                {editing?.has_password && (
                  <label className="mt-1.5 flex items-center gap-1.5 text-[12px] text-muted-foreground">
                    <Checkbox checked={draft.clearPassword} onCheckedChange={(checked) => patch({ clearPassword: checked === true })} disabled={saving || socks4} />
                    {t('shell.proxyPasswordClear')}
                  </label>
                )}
              </Field>
              <Field label={t('shell.proxyNote')} className="sm:col-span-2">
                <Textarea value={draft.note} onChange={(event) => patch({ note: event.target.value })} rows={2} disabled={saving} />
              </Field>
            </div>

            {socks4 && <p className="text-[12px] text-muted-foreground">{t('shell.proxySocks4NoAuth')}</p>}
            {saveError && <Callout tone="destructive">{saveError}</Callout>}

            {/* 测试连通：仅已保存的代理可用 */}
            <div className="space-y-2 border-t border-border pt-3">
              <div className="text-[12px] font-semibold text-foreground">{t('shell.proxyTest')}</div>
              {editing ? (
                <>
                  <div className="flex items-center gap-1.5">
                    <Input
                      value={testURL}
                      onChange={(event) => setTestURL(event.target.value)}
                      placeholder={t('shell.proxyTestUrlPlaceholder')}
                      disabled={testing}
                      className="h-9 min-w-0 flex-1 font-mono text-[12px]"
                      aria-label={t('shell.proxyTestUrlPlaceholder')}
                    />
                    <Button type="button" variant="outline" size="sm" className="h-9 shrink-0" disabled={testing || !testURL.trim()} onClick={() => { void runTest() }}>
                      {testing && <Loader2 className="mr-1.5 h-3.5 w-3.5 animate-spin" />}
                      {t('shell.proxyTestRun')}
                    </Button>
                  </div>
                  {testError && <Callout tone="destructive">{testError}</Callout>}
                  {testResult && (
                    <div className="space-y-1.5">
                      <p className={cn('text-[12px] font-medium', testResult.ok ? 'text-success' : 'text-destructive')}>{testSummary}</p>
                      <ul className="space-y-1">
                        {testResult.stages.map((stage) => {
                          const warn = stage.ok && stage.stage === 'tls' && !!stage.reason
                          // 成功阶段的 reason 多为后端内部说明（认证与连目标合并计时等），不展示；
                          // 仅 TLS 警告与失败阶段展示 reason。ms 为 null（proxy_auth 合并计时）时省略。
                          const showReason = !!stage.reason && (!stage.ok || warn)
                          return (
                            <li key={stage.stage} className="flex min-w-0 items-start gap-1.5 text-[12px]">
                              <span className="shrink-0 text-muted-foreground">{stageLabel(stage.stage)}</span>
                              {!stage.ok ? (
                                <X className="mt-0.5 h-3.5 w-3.5 shrink-0 text-red-600 dark:text-red-400" aria-label="failed" />
                              ) : warn ? (
                                <AlertTriangle className="mt-0.5 h-3.5 w-3.5 shrink-0 text-amber-600 dark:text-amber-400" aria-label="warning" />
                              ) : (
                                <Check className="mt-0.5 h-3.5 w-3.5 shrink-0 text-emerald-600 dark:text-emerald-400" aria-label="ok" />
                              )}
                              {stage.ms != null && <span className="shrink-0 font-mono tabular-nums text-muted-foreground">{stage.ms}ms</span>}
                              {showReason && (
                                <span className={cn('min-w-0 break-words text-[12px]', warn ? 'text-amber-600 dark:text-amber-400' : 'text-muted-foreground')}>
                                  {stage.reason}
                                </span>
                              )}
                            </li>
                          )
                        })}
                      </ul>
                    </div>
                  )}
                </>
              ) : (
                <p className="text-[12px] text-muted-foreground">{t('shell.proxyTestHint')}</p>
              )}
            </div>
          </div>

          <DialogFooterRow>
            <Button type="button" variant="outline" size="sm" className="h-9" disabled={saving} onClick={() => setSheetOpen(false)}>
              {t('shell.proxyCancel')}
            </Button>
            <Button type="button" size="sm" className="h-9" disabled={saving} onClick={() => { void save() }}>
              {saving && <Loader2 className="mr-1.5 h-3.5 w-3.5 animate-spin" />}
              {t('shell.proxySave')}
            </Button>
          </DialogFooterRow>
        </SheetContent>
      </Sheet>

      {/* 删除确认：被引用/默认时后端 409，错误显示在对话框内 */}
      <Dialog open={deleteTarget !== null} onOpenChange={(next) => { if (!next && !deleting) setDeleteTarget(null) }}>
        <DialogContent className="w-[min(440px,calc(100vw-2rem))] max-w-none p-0" aria-describedby={undefined}>
          <DialogHeaderRow title={t('shell.proxyDeleteTitle', { name: deleteTarget?.name ?? '' })} />
          <div className="space-y-3 px-5 py-4">
            <p className="text-[13px] text-muted-foreground">{t('shell.proxyDeleteBody')}</p>
            {deleteError && <Callout tone="destructive">{deleteError}</Callout>}
          </div>
          <DialogFooterRow>
            <Button type="button" variant="outline" size="sm" className="h-9" disabled={deleting} onClick={() => setDeleteTarget(null)}>
              {t('shell.proxyCancel')}
            </Button>
            <Button type="button" variant="destructive" size="sm" className="h-9" disabled={deleting} onClick={() => { void remove() }}>
              {deleting && <Loader2 className="mr-1.5 h-3.5 w-3.5 animate-spin" />}
              {t('shell.proxyDelete')}
            </Button>
          </DialogFooterRow>
        </DialogContent>
      </Dialog>
    </Page>
  )
}
