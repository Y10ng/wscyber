import { useEffect, useState, type FormEvent, type ReactNode } from 'react'
import { useTranslation } from 'react-i18next'
import { Eye, EyeOff, KeyRound, LoaderCircle, LogOut, ShieldCheck, User } from 'lucide-react'
import { Button, Input, TooltipProvider } from '@cyber/ui'
import { APIError, login, logout } from '../api'
import LanguageToggle from './LanguageToggle'
import ChangePasswordForm from './ChangePasswordForm'

import type { AuthService } from '../runtime/auth'
import { useObservable } from '../runtime/react'

export default function AuthGate({ children, auth, ready }: { children: ReactNode; auth: AuthService; ready: boolean }) {
  const { state, session, expired } = useObservable(auth)
  // 产品名以 WScyber 显示（index.html 不在源码覆盖范围内，这里统一设置一次）。
  useEffect(() => {
    document.title = 'WScyber'
  }, [])
  if (state === 'unauthenticated') return <AuthFrame><LoginForm expired={expired} /></AuthFrame>
  // 管理员重置或首次登录：先改口令，成功后才进入应用（TENANCY §6.6）。
  if (state === 'authenticated' && session?.must_change_password) {
    return <AuthFrame><ChangePasswordPage username={session.user.username} /></AuthFrame>
  }
  if (state === 'checking' || !ready) return <AuthLoading />
  return children
}

function AuthFrame({ children }: { children: ReactNode }) {
  return (
    <TooltipProvider delayDuration={300}>
    <div className="aspect-theme-root relative min-h-[100dvh] overflow-hidden bg-background text-foreground">
      <div className="pointer-events-none absolute inset-0" aria-hidden="true">
        <div className="absolute left-1/2 top-[-18rem] h-[34rem] w-[34rem] -translate-x-1/2 rounded-full bg-primary/[0.08] blur-3xl" />
        <div className="absolute bottom-[-16rem] right-[-10rem] h-[30rem] w-[30rem] rounded-full bg-primary/[0.05] blur-3xl" />
        <div className="absolute inset-0 bg-[linear-gradient(hsl(var(--border)/0.22)_1px,transparent_1px),linear-gradient(90deg,hsl(var(--border)/0.22)_1px,transparent_1px)] bg-[size:48px_48px] [mask-image:linear-gradient(to_bottom,black,transparent_72%)]" />
      </div>

      <header className="relative z-10 flex h-14 items-center justify-between px-5 sm:px-8">
        <div className="flex items-center gap-2.5">
          <div className="flex h-7 w-7 items-center justify-center rounded-md bg-primary text-primary-foreground shadow-sm">
            <ShieldCheck className="h-4 w-4" aria-hidden />
          </div>
          <span className="text-sm font-semibold tracking-tight">WScyber</span>
        </div>
        <LanguageToggle />
      </header>

      <main className="relative z-10 flex min-h-[calc(100dvh-3.5rem)] items-center justify-center px-4 pb-14 sm:px-6">
        <section className="relative w-full max-w-[400px] rounded-2xl border border-border/80 bg-card/95 p-6 shadow-elevated backdrop-blur sm:p-8">
          {children}
        </section>
      </main>
    </div>
    </TooltipProvider>
  )
}

function AuthLoading() {
  const { t } = useTranslation('app')
  return (
    <div className="aspect-theme-root flex min-h-[100dvh] items-center justify-center bg-background text-foreground">
      <div className="flex items-center gap-2 font-mono text-xs text-muted-foreground">
        <LoaderCircle className="h-4 w-4 animate-spin text-primary" aria-hidden="true" />
        <span>{t('authChecking')}</span>
      </div>
    </div>
  )
}

function CardHeading({ title, description }: { title: string; description: string }) {
  return (
    <div className="mb-7 flex flex-col items-center text-center">
      <div className="mb-4 flex h-12 w-12 items-center justify-center rounded-lg bg-primary text-primary-foreground shadow-sm">
        <ShieldCheck className="h-7 w-7" aria-hidden />
      </div>
      <h1 className="text-xl font-semibold tracking-tight">{title}</h1>
      <p className="mt-2 max-w-xs text-sm leading-6 text-muted-foreground">{description}</p>
    </div>
  )
}

function LoginForm({ expired }: { expired: boolean }) {
  const { t } = useTranslation('app')
  const [username, setUsername] = useState('')
  const [password, setPassword] = useState('')
  const [showPassword, setShowPassword] = useState(false)
  const [submitting, setSubmitting] = useState(false)
  const [error, setError] = useState('')

  async function handleSubmit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault()
    if (!username.trim() || !password) {
      setError(t('loginFieldsRequired'))
      return
    }
    setSubmitting(true)
    setError('')
    try {
      await login(username.trim(), password)
    } catch (err) {
      // 后端 message 可直接显示（401 用户名或口令错误 / 403 停用或归档 / 429 含重试时间）。
      setError(err instanceof APIError ? err.message : t('loginUnavailable'))
    } finally {
      setSubmitting(false)
    }
  }

  const clearError = () => { if (error) setError('') }

  return (
    <>
      <CardHeading title={t('loginTitle')} description={t('loginDescription')} />
      {expired && <p className="mb-4 rounded-md bg-muted/60 px-3 py-2 text-center text-xs text-muted-foreground">{t('loginExpired')}</p>}
      <form onSubmit={handleSubmit} className="space-y-4">
        <div className="space-y-2">
          <label htmlFor="login-username" className="text-sm font-medium">{t('loginUsernameLabel')}</label>
          <div className="relative">
            <User className="pointer-events-none absolute left-3 top-1/2 h-4 w-4 -translate-y-1/2 text-muted-foreground" aria-hidden="true" />
            <Input
              id="login-username"
              type="text"
              value={username}
              onChange={(event) => { setUsername(event.target.value); clearError() }}
              autoComplete="username"
              autoFocus
              spellCheck={false}
              placeholder={t('loginUsernamePlaceholder')}
              aria-invalid={!!error}
              className="h-11 pl-10"
            />
          </div>
        </div>
        <div className="space-y-2">
          <label htmlFor="login-password" className="text-sm font-medium">{t('loginPasswordLabel')}</label>
          <div className="relative">
            <KeyRound className="pointer-events-none absolute left-3 top-1/2 h-4 w-4 -translate-y-1/2 text-muted-foreground" aria-hidden="true" />
            <Input
              id="login-password"
              type={showPassword ? 'text' : 'password'}
              value={password}
              onChange={(event) => { setPassword(event.target.value); clearError() }}
              autoComplete="current-password"
              spellCheck={false}
              placeholder={t('loginPasswordPlaceholder')}
              aria-invalid={!!error}
              className="h-11 pl-10 pr-10"
            />
            <button
              type="button"
              onClick={() => setShowPassword((visible) => !visible)}
              className="absolute right-2 top-1/2 flex h-8 w-8 -translate-y-1/2 items-center justify-center rounded-md text-muted-foreground transition-colors hover:bg-muted hover:text-foreground"
              aria-label={showPassword ? t('loginHidePassword') : t('loginShowPassword')}
            >
              {showPassword ? <EyeOff className="h-4 w-4" /> : <Eye className="h-4 w-4" />}
            </button>
          </div>
        </div>

        {error && <p role="alert" className="text-[13px] leading-5 text-destructive">{error}</p>}

        <Button type="submit" className="h-11 w-full" disabled={submitting}>
          {submitting && <LoaderCircle className="mr-2 h-4 w-4 animate-spin" aria-hidden="true" />}
          {submitting ? t('loginSubmitting') : t('loginSubmit')}
        </Button>
      </form>
    </>
  )
}

function ChangePasswordPage({ username }: { username: string }) {
  const { t } = useTranslation('app')
  return (
    <>
      <div className="absolute right-4 top-4">
        <Button type="button" variant="ghost" size="sm" onClick={() => { void logout() }} className="h-8 gap-1.5 px-2 text-xs text-muted-foreground">
          <LogOut className="h-3.5 w-3.5" aria-hidden="true" />
          {t('logout')}
        </Button>
      </div>
      <CardHeading title={t('changePasswordTitle')} description={t('changePasswordDescription')} />
      <ChangePasswordForm username={username} onSuccess={() => { /* check() 已刷新会话，AuthGate 自动进入应用 */ }} autoFocus />
    </>
  )
}
