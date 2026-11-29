import { useCallback, useEffect, useMemo, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { Check, Copy, KeyRound, Loader2, MoreHorizontal, Plus, UserPlus } from 'lucide-react'
import {
  Button, Callout, Dialog, DialogContent, DropdownMenu, DropdownMenuContent, DropdownMenuItem,
  DropdownMenuSeparator, DropdownMenuTrigger, EmptyState, Field, Input, Sheet, SheetContent,
  Spinner, useConfirm,
} from '@cyber/ui'
import { cn } from '@cyber/theme'
import { FilterPills, Page, PageHeader, TableCard, type FilterPillItem } from './PageFrame'
import { DialogFooterRow, DialogHeaderRow } from './ui-dialog'
import { formatRelative } from './ApprovalsShared'
import { formatDateTime } from '../lib/time'
import {
  createAdminUser, listAdminUsers, refreshAuthSession, resetAdminUserPassword, switchTenant, updateAdminUser,
  type AdminUserItem, type AdminUserRole,
} from '../api'

interface UsersPageProps {
  onOpenMenu: () => void
}

type UserFilter = 'all' | 'admin' | 'user' | 'disabled'
type PasswordMode = 'auto' | 'manual'

const LOGIN_URL = typeof window !== 'undefined' ? window.location.origin : ''

function errorText(err: unknown): string {
  return err instanceof Error ? err.message : String(err)
}

/** 千分位整数（本月 token）。 */
function thousands(value: number): string {
  return String(Math.trunc(value)).replace(/\B(?=(\d{3})+(?!\d))/g, ',')
}

function userInitial(user: AdminUserItem): string {
  const name = (user.display_name || user.username).trim()
  return Array.from(name)[0] ?? '?'
}

function userName(user: AdminUserItem): string {
  return user.display_name || user.username
}

/** 角色徽标：系统管理员 primary、普通用户 muted。 */
function RoleBadge({ role }: { role: AdminUserRole }) {
  const { t } = useTranslation('chat')
  return (
    <span className={cn(
      'ws-st-badge',
      role === 'admin' ? 'bg-primary/10 text-primary' : 'bg-muted text-muted-foreground',
    )}>
      {t(role === 'admin' ? 'users.roleAdmin' : 'users.roleUser')}
    </span>
  )
}

/** 状态：启用 success 点 / 停用 muted 点；待改口令另加 warning 小标。 */
function StatusCell({ user }: { user: AdminUserItem }) {
  const { t } = useTranslation('chat')
  return (
    <span className="flex flex-wrap items-center gap-1.5">
      <span className={cn('ws-st-badge', user.disabled ? 'ws-st-unconfirmed' : 'ws-st-fixed')}>
        <span aria-hidden className="ws-st-dot" />
        {t(user.disabled ? 'users.statusDisabled' : 'users.statusActive')}
      </span>
      {user.must_change_password && (
        <span className="rounded bg-warning/15 px-1.5 text-[10.5px] font-medium leading-4 text-warning">
          {t('users.pendingPassword')}
        </span>
      )}
    </span>
  )
}

/** 复制按钮：剪贴板不可用时静默失败，仍显示“已复制”以外的原文由用户手选。 */
function CopyButton({ value, label }: { value: string; label?: string }) {
  const { t } = useTranslation('chat')
  const [copied, setCopied] = useState(false)
  return (
    <Button
      type="button"
      variant="outline"
      size="sm"
      className="h-8 shrink-0 gap-1.5"
      onClick={() => {
        void navigator.clipboard?.writeText(value).catch(() => {})
        setCopied(true)
        window.setTimeout(() => setCopied(false), 1800)
      }}
    >
      {copied ? <Check className="h-3.5 w-3.5" /> : <Copy className="h-3.5 w-3.5" />}
      {copied ? t('users.copied') : (label ?? t('users.copy'))}
    </Button>
  )
}

/** 临时口令与登录地址（新增结果视图与重置结果对话框共用）。 */
function TempPasswordBody({ temp, displayName, message }: { temp?: string; displayName: string; message?: string }) {
  const { t } = useTranslation('chat')
  return (
    <div className="space-y-4">
      <p className="text-[13px] leading-5 text-muted-foreground">
        {message ?? t('users.createdFor', { name: displayName })}
      </p>
      {temp && (
        <div className="space-y-2">
          <div className="text-[12px] font-medium text-foreground">{t('users.resultTempPassword')}</div>
          <div className="flex flex-wrap items-center gap-2 rounded-md border border-border bg-muted/40 px-3 py-2">
            <code className="min-w-0 flex-1 break-all font-mono text-[18px] font-semibold tracking-wide text-foreground">{temp}</code>
            <CopyButton value={temp} />
          </div>
          <p className="flex items-start gap-1.5 text-[12px] leading-5 text-warning">
            <KeyRound className="mt-0.5 h-3.5 w-3.5 shrink-0" aria-hidden />
            {t('users.tempWarning')}
          </p>
        </div>
      )}
      <div className="space-y-1.5">
        <div className="text-[12px] font-medium text-foreground">{t('users.loginURL')}</div>
        <div className="flex flex-wrap items-center gap-2 rounded-md border border-border bg-muted/40 px-3 py-2">
          <code className="min-w-0 flex-1 break-all font-mono text-[12px] text-secondary-foreground">{LOGIN_URL}</code>
          <CopyButton value={LOGIN_URL} />
        </div>
      </div>
    </div>
  )
}

export default function UsersPage({ onOpenMenu }: UsersPageProps) {
  const { t } = useTranslation('chat')
  const confirm = useConfirm()

  const [items, setItems] = useState<AdminUserItem[]>([])
  const [month, setMonth] = useState('')
  const [loading, setLoading] = useState(true)
  const [loadError, setLoadError] = useState('')
  const [search, setSearch] = useState('')
  const [filter, setFilter] = useState<UserFilter>('all')
  const [actionError, setActionError] = useState('')

  // 新增用户抽屉与结果视图。
  const [createOpen, setCreateOpen] = useState(false)
  const [username, setUsername] = useState('')
  const [displayName, setDisplayName] = useState('')
  const [role, setRole] = useState<AdminUserRole>('user')
  const [passwordMode, setPasswordMode] = useState<PasswordMode>('auto')
  const [password, setPassword] = useState('')
  const [creating, setCreating] = useState(false)
  const [createError, setCreateError] = useState('')
  const [createResult, setCreateResult] = useState<{ displayName: string; temp?: string } | null>(null)

  // 编辑抽屉。
  const [editTarget, setEditTarget] = useState<AdminUserItem | null>(null)
  const [editName, setEditName] = useState('')
  const [editRole, setEditRole] = useState<AdminUserRole>('user')
  const [saving, setSaving] = useState(false)
  const [editError, setEditError] = useState('')

  // 重置口令结果对话框。
  const [resetResult, setResetResult] = useState<{ displayName: string; temp?: string } | null>(null)

  const load = useCallback(async () => {
    setLoading(true)
    setLoadError('')
    try {
      // 同时刷新登录会话里的工作区列表，侧栏“查看”切换器才能看到刚建/改名的用户。
      const [data] = await Promise.all([listAdminUsers(), refreshAuthSession()])
      setItems(data.items)
      setMonth(data.month)
    } catch (err) {
      setLoadError(errorText(err))
    } finally {
      setLoading(false)
    }
  }, [])

  useEffect(() => { void load() }, [load])

  const enabledAdmins = useMemo(
    () => items.filter((item) => item.role === 'admin' && !item.disabled).length,
    [items],
  )

  const filtered = useMemo(() => {
    const needle = search.trim().toLowerCase()
    return items.filter((item) => {
      if (filter === 'admin' && item.role !== 'admin') return false
      if (filter === 'user' && item.role !== 'user') return false
      if (filter === 'disabled' && !item.disabled) return false
      if (needle && !`${item.username} ${item.display_name}`.toLowerCase().includes(needle)) return false
      return true
    })
  }, [items, filter, search])

  const counts = useMemo(() => ({
    all: items.length,
    admin: items.filter((item) => item.role === 'admin').length,
    user: items.filter((item) => item.role === 'user').length,
    disabled: items.filter((item) => item.disabled).length,
  }), [items])

  const resetCreate = () => {
    setUsername('')
    setDisplayName('')
    setRole('user')
    setPasswordMode('auto')
    setPassword('')
    setCreateError('')
    setCreateResult(null)
    setCreating(false)
  }

  const openCreate = () => {
    resetCreate()
    setCreateOpen(true)
  }

  const closeCreate = () => {
    if (creating) return
    setCreateOpen(false)
    resetCreate()
  }

  const submitCreate = async () => {
    if (creating) return
    const name = username.trim()
    if (!name) { setCreateError(t('users.usernameRequired')); return }
    if (!/^[a-z0-9._@-]{2,64}$/.test(name)) { setCreateError(t('users.usernameInvalid')); return }
    const shown = displayName.trim()
    if (!shown) { setCreateError(t('users.displayNameRequired')); return }
    if (passwordMode === 'manual' && (password.length < 8 || password.length > 128)) {
      setCreateError(t('users.passwordInvalid'))
      return
    }
    setCreating(true)
    setCreateError('')
    try {
      const result = await createAdminUser({
        username: name,
        display_name: shown,
        role,
        ...(passwordMode === 'manual' ? { password } : {}),
      })
      setCreateResult({ displayName: result.user.display_name || result.user.username, temp: result.temporary_password })
      await load()
    } catch (err) {
      setCreateError(errorText(err))
    } finally {
      setCreating(false)
    }
  }

  const openEdit = (user: AdminUserItem) => {
    setEditTarget(user)
    setEditName(user.display_name)
    setEditRole(user.role)
    setEditError('')
  }

  const closeEdit = () => {
    if (saving) return
    setEditTarget(null)
    setEditError('')
  }

  const roleLockReason = (user: AdminUserItem): string => {
    if (user.is_self) return t('users.roleLockedSelf')
    if (user.role === 'admin' && !user.disabled && enabledAdmins <= 1) return t('users.roleLockedLastAdmin')
    return ''
  }

  const submitEdit = async () => {
    if (!editTarget || saving) return
    const shown = editName.trim()
    if (!shown) { setEditError(t('users.displayNameRequired')); return }
    const input: { display_name: string; role?: AdminUserRole } = { display_name: shown }
    if (editRole !== editTarget.role) input.role = editRole
    setSaving(true)
    setEditError('')
    try {
      await updateAdminUser(editTarget.id, input)
      setEditTarget(null)
      await load()
    } catch (err) {
      setEditError(errorText(err))
    } finally {
      setSaving(false)
    }
  }

  const resetPassword = async (user: AdminUserItem) => {
    setActionError('')
    const ok = await confirm({
      title: t('users.resetTitle'),
      description: t('users.resetConfirm', { name: userName(user) }),
      confirmLabel: t('users.resetPassword'),
      cancelLabel: t('users.cancel'),
      destructive: true,
    })
    if (!ok) return
    try {
      const result = await resetAdminUserPassword(user.id)
      setResetResult({ displayName: result.user.display_name || result.user.username, temp: result.temporary_password })
      await load()
    } catch (err) {
      setActionError(`${t('users.actionFailed')}：${errorText(err)}`)
    }
  }

  const toggleDisabled = async (user: AdminUserItem) => {
    setActionError('')
    const disable = !user.disabled
    const ok = await confirm({
      title: t(disable ? 'users.disableTitle' : 'users.enableTitle'),
      description: t(disable ? 'users.disableConfirm' : 'users.enableConfirm', { name: userName(user) }),
      confirmLabel: t(disable ? 'users.disableUser' : 'users.enableUser'),
      cancelLabel: t('users.cancel'),
      destructive: disable,
    })
    if (!ok) return
    try {
      await updateAdminUser(user.id, { disabled: disable })
      await load()
    } catch (err) {
      setActionError(`${t('users.actionFailed')}：${errorText(err)}`)
    }
  }

  const enterWorkspace = async (user: AdminUserItem) => {
    setActionError('')
    try {
      await switchTenant(user.workspace_id)
    } catch (err) {
      setActionError(`${t('users.actionFailed')}：${errorText(err)}`)
    }
  }

  const filterItems: FilterPillItem<UserFilter>[] = [
    { key: 'all', label: t('users.filterAll'), count: counts.all },
    { key: 'admin', label: t('users.filterAdmin'), count: counts.admin },
    { key: 'user', label: t('users.filterUser'), count: counts.user },
    { key: 'disabled', label: t('users.filterDisabled'), count: counts.disabled },
  ]

  const rowMenu = (user: AdminUserItem) => (
    <DropdownMenu>
      <DropdownMenuTrigger asChild>
        <Button
          type="button"
          variant="ghost"
          size="icon-sm"
          aria-label={t('users.colActions')}
          className="shrink-0 text-muted-foreground"
        >
          <MoreHorizontal className="h-4 w-4" />
        </Button>
      </DropdownMenuTrigger>
      <DropdownMenuContent align="end" className="w-40">
        <DropdownMenuItem onSelect={() => openEdit(user)}>{t('users.edit')}</DropdownMenuItem>
        <DropdownMenuItem onSelect={() => { void resetPassword(user) }}>{t('users.resetPassword')}</DropdownMenuItem>
        <DropdownMenuItem
          onSelect={() => { void toggleDisabled(user) }}
          className={user.disabled ? undefined : 'text-destructive focus:text-destructive'}
        >
          {t(user.disabled ? 'users.enableUser' : 'users.disableUser')}
        </DropdownMenuItem>
        <DropdownMenuSeparator />
        <DropdownMenuItem onSelect={() => { void enterWorkspace(user) }}>{t('users.enterWorkspace')}</DropdownMenuItem>
      </DropdownMenuContent>
    </DropdownMenu>
  )

  return (
    <div className="flex min-h-0 flex-1 flex-col overflow-hidden">
      <Page contentClassName="space-y-3">
        <PageHeader
          title={t('users.title')}
          onOpenMenu={onOpenMenu}
          menuLabel={t('shell.openMenu')}
          actions={(
            <Button type="button" size="sm" className="h-9 gap-1.5" onClick={openCreate}>
              <UserPlus className="h-4 w-4" />
              {t('users.newUser')}
            </Button>
          )}
        />

        <div className="flex flex-wrap items-center gap-3">
          <FilterPills items={filterItems} value={filter} onChange={setFilter} />
          <Input
            value={search}
            onChange={(event) => setSearch(event.target.value)}
            placeholder={t('users.search')}
            aria-label={t('users.search')}
            className="ml-auto h-9 w-full bg-card sm:w-[240px]"
          />
        </div>

        {(loadError || actionError) && (
          <Callout tone="destructive">{loadError ? `${t('users.loadFailed')}：${loadError}` : actionError}</Callout>
        )}

        <TableCard
          footer={(
            <span className="text-[12px] text-muted-foreground">
              {month ? t('users.monthTokensLabel', { month }) : t('users.colTokens')}
            </span>
          )}
        >
          {loading ? (
            <div className="flex h-40 items-center justify-center gap-2 text-[13px] text-muted-foreground">
              <Spinner className="h-5 w-5" />
              {t('shell.loading')}
            </div>
          ) : filtered.length === 0 ? (
            <EmptyState title={t('users.filterEmpty')} />
          ) : (
            <>
              {/* ≥768px：表格 */}
              <div className="hidden overflow-x-auto md:block">
                <table className="w-full min-w-[1080px] table-fixed border-collapse text-[13px] min-[1440px]:min-w-0">
                  <colgroup>
                    <col />
                    <col className="w-[110px]" />
                    <col className="w-[140px]" />
                    <col className="w-[76px]" />
                    <col className="w-[110px]" />
                    <col className="w-[118px]" />
                    <col className="w-[140px]" />
                    <col className="w-[52px]" />
                  </colgroup>
                  <thead>
                    <tr className="ws-table-head h-10 border-b border-border text-[12px] font-medium text-muted-foreground">
                      <th className="whitespace-nowrap px-3 text-left font-medium">{t('users.colUser')}</th>
                      <th className="whitespace-nowrap px-3 text-left font-medium">{t('users.colRole')}</th>
                      <th className="whitespace-nowrap px-3 text-left font-medium">{t('users.colStatus')}</th>
                      <th className="whitespace-nowrap px-3 text-right font-medium">{t('users.colTasks')}</th>
                      <th className="whitespace-nowrap px-3 text-right font-medium">{t('users.colTokens')}</th>
                      <th className="whitespace-nowrap px-3 text-left font-medium">{t('users.colLastLogin')}</th>
                      <th className="whitespace-nowrap px-3 text-left font-medium">{t('users.colCreated')}</th>
                      <th className="whitespace-nowrap px-3 text-right font-medium">{t('users.colActions')}</th>
                    </tr>
                  </thead>
                  <tbody>
                    {filtered.map((user) => (
                      <tr key={user.id} className={cn('border-b border-border/70 transition-colors hover:bg-muted/40', user.disabled && 'text-muted-foreground')}>
                        <td className="min-w-0 px-3 py-2.5">
                          <div className="flex min-w-0 items-center gap-2.5">
                            <span className="flex h-8 w-8 shrink-0 items-center justify-center rounded-full bg-primary/10 text-[13px] font-semibold text-primary">
                              {userInitial(user)}
                            </span>
                            <div className="min-w-0">
                              <div className="flex min-w-0 items-center gap-1.5">
                                <span className={cn('truncate text-[13px] font-medium', user.disabled ? 'text-muted-foreground' : 'text-foreground')}>{userName(user)}</span>
                                {user.is_self && (
                                  <span className="shrink-0 rounded bg-[var(--brand-soft)] px-1 text-[10.5px] font-medium text-[var(--brand-primary)]">
                                    {t('users.selfBadge')}
                                  </span>
                                )}
                              </div>
                              <div className="truncate text-[11px] leading-4 text-muted-foreground">{user.username}</div>
                            </div>
                          </div>
                        </td>
                        <td className="px-3 py-2.5"><RoleBadge role={user.role} /></td>
                        <td className="px-3 py-2.5"><StatusCell user={user} /></td>
                        <td className="px-3 py-2.5 text-right tabular text-muted-foreground">{thousands(user.task_count)}</td>
                        <td className="px-3 py-2.5 text-right tabular text-muted-foreground">{thousands(user.month_tokens)}</td>
                        <td className="whitespace-nowrap px-3 py-2.5 text-[12px] text-muted-foreground">
                          {user.last_login_at ? formatRelative(user.last_login_at, t) : t('users.neverLoggedIn')}
                        </td>
                        <td className="whitespace-nowrap px-3 py-2.5 text-[12px] text-muted-foreground">{formatDateTime(user.created_at) || '—'}</td>
                        <td className="px-3 py-2.5">
                          <div className="flex justify-end">{rowMenu(user)}</div>
                        </td>
                      </tr>
                    ))}
                  </tbody>
                </table>
              </div>

              {/* <768px：卡片行 */}
              <ul className="divide-y divide-border/70 md:hidden">
                {filtered.map((user) => (
                  <li key={user.id} className="flex items-center gap-3 px-3 py-3">
                    <span className="flex h-9 w-9 shrink-0 items-center justify-center rounded-full bg-primary/10 text-[13px] font-semibold text-primary">
                      {userInitial(user)}
                    </span>
                    <div className="min-w-0 flex-1">
                      <div className="flex min-w-0 flex-wrap items-center gap-1.5">
                        <span className={cn('truncate text-[13px] font-medium', user.disabled ? 'text-muted-foreground' : 'text-foreground')}>{userName(user)}</span>
                        {user.is_self && (
                          <span className="shrink-0 rounded bg-[var(--brand-soft)] px-1 text-[10.5px] font-medium text-[var(--brand-primary)]">
                            {t('users.selfBadge')}
                          </span>
                        )}
                        <RoleBadge role={user.role} />
                      </div>
                      <div className="mt-0.5 flex min-w-0 flex-wrap items-center gap-x-2 gap-y-0.5 text-[11px] text-muted-foreground">
                        <span>{t(user.disabled ? 'users.statusDisabled' : 'users.statusActive')}</span>
                        {user.must_change_password && <span className="text-warning">{t('users.pendingPassword')}</span>}
                        <span className="truncate">
                          {t('users.colLastLogin')}：{user.last_login_at ? formatRelative(user.last_login_at, t) : t('users.neverLoggedIn')}
                        </span>
                      </div>
                    </div>
                    {rowMenu(user)}
                  </li>
                ))}
              </ul>
            </>
          )}
        </TableCard>
      </Page>

      {/* 新增用户抽屉：表单 → 结果视图 */}
      <Sheet open={createOpen} onOpenChange={(next) => { if (!next) closeCreate() }}>
        <SheetContent
          side="right"
          closeLabel={t('webapi.close')}
          aria-describedby={undefined}
          className="flex w-[min(480px,100vw)] max-w-none flex-col gap-0 p-0"
        >
          <DialogHeaderRow title={createResult ? t('users.resultTitle') : t('users.newTitle')} />
          <div className="min-h-0 flex-1 space-y-4 overflow-auto px-5 py-4">
            {createResult ? (
              <TempPasswordBody temp={createResult.temp} displayName={createResult.displayName} />
            ) : (
              <>
                <Field label={t('users.username')} hint={t('users.usernameHint')}>
                  <Input
                    value={username}
                    onChange={(event) => { setUsername(event.target.value); setCreateError('') }}
                    autoComplete="off"
                    spellCheck={false}
                    disabled={creating}
                    className="h-9 font-mono text-[12px]"
                  />
                </Field>
                <Field label={t('users.displayName')}>
                  <Input
                    value={displayName}
                    onChange={(event) => { setDisplayName(event.target.value); setCreateError('') }}
                    disabled={creating}
                    className="h-9"
                  />
                </Field>
                <div className="space-y-1.5">
                  <div className="text-[12px] font-medium text-foreground">{t('users.role')}</div>
                  <div className="grid grid-cols-1 gap-2 sm:grid-cols-2">
                    {(['admin', 'user'] as const).map((value) => {
                      const selected = role === value
                      return (
                        <button
                          key={value}
                          type="button"
                          aria-pressed={selected}
                          disabled={creating}
                          onClick={() => setRole(value)}
                          className={cn(
                            'rounded-lg border p-3 text-left transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-primary/40 disabled:opacity-60',
                            selected ? 'border-primary bg-primary/[0.04]' : 'border-border bg-card hover:border-primary/40',
                          )}
                        >
                          <span className="flex items-center gap-1.5 text-[13px] font-medium text-foreground">
                            <span className={cn('flex h-3.5 w-3.5 items-center justify-center rounded-full border', selected ? 'border-primary' : 'border-muted-foreground/50')}>
                              {selected && <span className="h-1.5 w-1.5 rounded-full bg-primary" />}
                            </span>
                            {t(value === 'admin' ? 'users.roleAdmin' : 'users.roleUser')}
                          </span>
                          <span className="mt-1 block pl-5 text-[11px] leading-4 text-muted-foreground">
                            {t(value === 'admin' ? 'users.roleAdminHint' : 'users.roleUserHint')}
                          </span>
                        </button>
                      )
                    })}
                  </div>
                </div>
                <div className="space-y-1.5">
                  <div className="text-[12px] font-medium text-foreground">{t('users.passwordMode')}</div>
                  <div className="grid grid-cols-1 gap-2 sm:grid-cols-2">
                    {(['auto', 'manual'] as const).map((value) => {
                      const selected = passwordMode === value
                      return (
                        <button
                          key={value}
                          type="button"
                          aria-pressed={selected}
                          disabled={creating}
                          onClick={() => { setPasswordMode(value); setCreateError('') }}
                          className={cn(
                            'rounded-lg border px-3 py-2 text-left text-[13px] transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-primary/40 disabled:opacity-60',
                            selected ? 'border-primary bg-primary/[0.04] font-medium text-foreground' : 'border-border bg-card text-muted-foreground hover:border-primary/40',
                          )}
                        >
                          {t(value === 'auto' ? 'users.passwordAuto' : 'users.passwordManual')}
                        </button>
                      )
                    })}
                  </div>
                  {passwordMode === 'manual' && (
                    <Field label={t('users.passwordLabel')} hint={t('users.passwordHint')}>
                      <Input
                        type="password"
                        value={password}
                        onChange={(event) => { setPassword(event.target.value); setCreateError('') }}
                        autoComplete="new-password"
                        disabled={creating}
                        className="h-9"
                      />
                    </Field>
                  )}
                </div>
                <p className="text-[12px] leading-5 text-muted-foreground">{t('users.createHint')}</p>
                {createError && <Callout tone="destructive">{createError}</Callout>}
              </>
            )}
          </div>
          <DialogFooterRow>
            {createResult ? (
              <Button type="button" size="sm" className="h-9" onClick={closeCreate}>{t('users.done')}</Button>
            ) : (
              <>
                <Button type="button" variant="outline" size="sm" className="h-9" disabled={creating} onClick={closeCreate}>
                  {t('users.cancel')}
                </Button>
                <Button type="button" size="sm" className="h-9" disabled={creating} onClick={() => { void submitCreate() }}>
                  {creating && <Loader2 className="mr-1.5 h-3.5 w-3.5 animate-spin" />}
                  {creating ? t('users.creating') : t('users.create')}
                </Button>
              </>
            )}
          </DialogFooterRow>
        </SheetContent>
      </Sheet>

      {/* 编辑抽屉 */}
      <Sheet open={editTarget !== null} onOpenChange={(next) => { if (!next) closeEdit() }}>
        <SheetContent
          side="right"
          closeLabel={t('webapi.close')}
          aria-describedby={undefined}
          className="flex w-[min(480px,100vw)] max-w-none flex-col gap-0 p-0"
        >
          <DialogHeaderRow
            title={t('users.editTitle')}
            description={editTarget ? `${userName(editTarget)} · ${editTarget.username}` : undefined}
          />
          <div className="min-h-0 flex-1 space-y-4 overflow-auto px-5 py-4">
            <Field label={t('users.displayName')}>
              <Input
                value={editName}
                onChange={(event) => { setEditName(event.target.value); setEditError('') }}
                disabled={saving}
                className="h-9"
              />
            </Field>
            <div className="space-y-1.5">
              <div className="text-[12px] font-medium text-foreground">{t('users.role')}</div>
              {editTarget && roleLockReason(editTarget) && (
                <p className="text-[12px] leading-5 text-muted-foreground">{roleLockReason(editTarget)}</p>
              )}
              <div className="grid grid-cols-1 gap-2 sm:grid-cols-2">
                {(['admin', 'user'] as const).map((value) => {
                  const selected = editRole === value
                  const locked = !!editTarget && !!roleLockReason(editTarget)
                  return (
                    <button
                      key={value}
                      type="button"
                      aria-pressed={selected}
                      disabled={saving || locked}
                      onClick={() => setEditRole(value)}
                      className={cn(
                        'rounded-lg border p-3 text-left transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-primary/40 disabled:opacity-60',
                        selected ? 'border-primary bg-primary/[0.04]' : 'border-border bg-card hover:border-primary/40',
                      )}
                    >
                      <span className="flex items-center gap-1.5 text-[13px] font-medium text-foreground">
                        <span className={cn('flex h-3.5 w-3.5 items-center justify-center rounded-full border', selected ? 'border-primary' : 'border-muted-foreground/50')}>
                          {selected && <span className="h-1.5 w-1.5 rounded-full bg-primary" />}
                        </span>
                        {t(value === 'admin' ? 'users.roleAdmin' : 'users.roleUser')}
                      </span>
                      <span className="mt-1 block pl-5 text-[11px] leading-4 text-muted-foreground">
                        {t(value === 'admin' ? 'users.roleAdminHint' : 'users.roleUserHint')}
                      </span>
                    </button>
                  )
                })}
              </div>
            </div>
            {editError && <Callout tone="destructive">{editError}</Callout>}
          </div>
          <DialogFooterRow>
            <Button type="button" variant="outline" size="sm" className="h-9" disabled={saving} onClick={closeEdit}>
              {t('users.cancel')}
            </Button>
            <Button type="button" size="sm" className="h-9" disabled={saving} onClick={() => { void submitEdit() }}>
              {saving && <Loader2 className="mr-1.5 h-3.5 w-3.5 animate-spin" />}
              {saving ? t('users.saving') : t('users.save')}
            </Button>
          </DialogFooterRow>
        </SheetContent>
      </Sheet>

      {/* 重置口令结果：临时口令只显示这一次 */}
      <Dialog open={resetResult !== null} onOpenChange={(next) => { if (!next) setResetResult(null) }}>
        <DialogContent
          className="w-[min(480px,calc(100vw-2rem))] max-w-none p-0"
          closeLabel={t('webapi.close')}
          aria-describedby={undefined}
        >
          <DialogHeaderRow title={t('users.resetResultTitle')} />
          <div className="max-h-[70vh] overflow-auto px-5 py-4">
            {resetResult && <TempPasswordBody
              temp={resetResult.temp}
              displayName={resetResult.displayName}
              message={t('users.resetFor', { name: resetResult.displayName })}
            />}
          </div>
          <DialogFooterRow>
            <Button type="button" size="sm" className="h-9" onClick={() => setResetResult(null)}>{t('users.done')}</Button>
          </DialogFooterRow>
        </DialogContent>
      </Dialog>
    </div>
  )
}
