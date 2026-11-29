import { Store } from './store'

// P6b：登录改为用户名 + 口令，快照保留 /api/auth/session 的完整载荷，
// 侧栏与页面据此判断角色、当前工作区与可切换工作区（native/TENANCY.md §6.6）。
export type AuthRole = 'admin' | 'user'
export interface AuthUser {
  id: string
  username: string
  display_name: string
  role: AuthRole
  /** P7a：每次登录默认进入的工作区（管理员可能是 default）。 */
  workspace_id?: string
}
export interface AuthTenantOwner {
  id: string
  username: string
  display_name: string
  disabled: boolean
}
export interface AuthTenantRef {
  id: string
  name: string
  /** P7b：工作区主人（旧载荷可能没有）与“是否本人工作区”。 */
  owner_user?: AuthTenantOwner | null
  mine?: boolean
}
export interface AuthTenantOption extends AuthTenantRef {
  archived: boolean
}
export interface AuthSession {
  authenticated: true
  auth_kind: 'password' | 'access_key'
  user: AuthUser
  tenant: AuthTenantRef | null
  tenants: AuthTenantOption[]
  must_change_password: boolean
  expires_at: string | null
}

export type AuthSnapshot = {
  state: 'checking' | 'authenticated' | 'unauthenticated'
  generation: number
  session: AuthSession | null
  /** 因普通 API 401 失效（而不是主动登出）时为 true：登录页提示会话已过期。 */
  expired: boolean
}
export class AuthError extends Error {
  constructor(message: string, readonly status: number) { super(message) }
}

const LOGIN_FAILED = '登录失败，请稍后重试'
const ACTION_FAILED = '操作失败，请稍后重试'

function parseSession(payload: unknown): AuthSession | null {
  const value = payload as Partial<AuthSession> | null
  return value?.authenticated === true && value.user ? value as AuthSession : null
}

async function failureMessage(response: Response, fallback: string): Promise<string> {
  try {
    const body = await response.json() as { message?: unknown; error?: unknown }
    if (typeof body?.message === 'string' && body.message) return body.message
    if (typeof body?.error === 'string' && body.error && body.error !== 'invalid_credentials') return body.error
  } catch { /* 非 JSON 响应使用通用文案 */ }
  return fallback
}

export class AuthService extends Store<AuthSnapshot> {
  private controller?: AbortController
  private stopped = false
  private loggingOut?: Promise<void>
  afterInvalidate: () => Promise<void> = async () => {}
  constructor() { super({ state: 'checking', generation: 0, session: null, expired: false }) }

  private begin(checking = true) {
    if (this.stopped) throw new Error('Authentication service is disposed')
    this.controller?.abort()
    this.controller = new AbortController()
    const generation = this.getSnapshot().generation + 1
    this.set({
      ...this.getSnapshot(),
      state: checking ? 'checking' : this.getSnapshot().state,
      generation,
    })
    return { generation, signal: this.controller.signal }
  }
  async check() {
    await this.loggingOut
    const { generation, signal } = this.begin()
    try {
      const response = await fetch('/api/auth/session', { cache: 'no-store', signal })
      const session = response.ok ? parseSession(await response.json()) : null
      if (this.isCurrent(generation)) {
        this.set({
          ...this.getSnapshot(),
          generation,
          state: session ? 'authenticated' : 'unauthenticated',
          session,
          expired: session ? false : this.getSnapshot().expired,
        })
      }
      return !!session && this.isCurrent(generation)
    } catch {
      if (this.isCurrent(generation)) {
        this.set({ ...this.getSnapshot(), generation, state: 'unauthenticated', session: null })
      }
      return false
    }
  }
  async login(username: string, password: string) {
    await this.loggingOut
    // Re-authentication must revoke the old Hub while the new cookie is pending.
    // Keep the login form mounted for ordinary unauthenticated submissions.
    const { generation, signal } = this.begin(this.getSnapshot().state !== 'unauthenticated')
    try {
      const response = await fetch('/api/auth/login', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ username, password }),
        signal,
      })
      if (!response.ok) throw new AuthError(await failureMessage(response, LOGIN_FAILED), response.status)
      const session = parseSession(await response.json())
      if (!session) throw new AuthError(LOGIN_FAILED, response.status)
      if (this.isCurrent(generation)) {
        this.set({ ...this.getSnapshot(), generation, state: 'authenticated', session, expired: false })
      }
    } catch (error) {
      if (this.isCurrent(generation)) {
        this.set({ ...this.getSnapshot(), generation, state: 'unauthenticated', session: null })
      }
      throw error
    }
  }
  /** 改口令成功后重新读取会话（must_change_password 会清零）。 */
  async changePassword(currentPassword: string, newPassword: string) {
    const response = await fetch('/api/auth/password', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ current_password: currentPassword, new_password: newPassword }),
    })
    if (!response.ok) throw new AuthError(await failureMessage(response, ACTION_FAILED), response.status)
    await this.check()
  }
  /**
   * 只刷新会话快照里的工作区列表（P7b 用户管理建/改用户后同步侧栏切换器），
   * 不进入 checking 状态、不触发登录页/改口令页，也不重建运行树。
   */
  async refreshSession() {
    if (this.getSnapshot().state !== 'authenticated') return
    try {
      const response = await fetch('/api/auth/session', { cache: 'no-store' })
      const session = response.ok ? parseSession(await response.json()) : null
      if (session && this.getSnapshot().state === 'authenticated') {
        this.set({ ...this.getSnapshot(), session })
      }
    } catch { /* 刷新失败保留旧快照；下次页面加载再取 */ }
  }
  /** 管理员切换工作区（""＝全部用户视图）；成功后整页重载，HTTP/Connect/WS 一起换身份。 */
  async switchTenant(tenantId: string) {
    const response = await fetch('/api/auth/tenant', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ tenant_id: tenantId }),
    })
    if (!response.ok) throw new AuthError(await failureMessage(response, ACTION_FAILED), response.status)
    window.location.reload()
  }
  isCurrent = (generation: number) => !this.stopped && this.getSnapshot().generation === generation
  invalidate(generation = this.getSnapshot().generation) {
    if (!this.isCurrent(generation)) return
    const expired = this.getSnapshot().state === 'authenticated'
    this.controller?.abort()
    this.set({ state: 'unauthenticated', generation: generation + 1, session: null, expired })
  }
  logout(): Promise<void> {
    return this.loggingOut ??= (async () => {
      this.invalidate()
      // 主动登出不显示“会话已过期”；invalidated 快照已在 set 之后。
      this.set({ ...this.getSnapshot(), expired: false })
      const cleanup = this.afterInvalidate()
      try { await fetch('/api/auth/logout', { method: 'POST' }) }
      finally { await cleanup }
    })().finally(() => { this.loggingOut = undefined })
  }
  dispose(): Promise<void> {
    this.stopped = true
    this.controller?.abort()
    // A replacement browser must not race an old logout response's Set-Cookie.
    return this.loggingOut?.catch(() => {}) ?? Promise.resolve()
  }
}
