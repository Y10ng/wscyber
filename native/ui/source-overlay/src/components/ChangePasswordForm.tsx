import { useState, type FormEvent } from 'react'
import { useTranslation } from 'react-i18next'
import { LoaderCircle } from 'lucide-react'
import { Button, Input } from '@cyber/ui'
import { APIError, changePassword } from '../api'

/**
 * 改口令表单（P6b）：首次登录的改口令页与账户菜单里的对话框共用。
 * 规则以后端为准（8–128 字符、不等于用户名）；这里只做两次一致的即时拦截。
 */
export default function ChangePasswordForm({ username, onSuccess, autoFocus = false }: {
  username: string
  onSuccess: () => void
  autoFocus?: boolean
}) {
  const { t } = useTranslation('app')
  const [current, setCurrent] = useState('')
  const [next, setNext] = useState('')
  const [confirm, setConfirm] = useState('')
  const [error, setError] = useState('')
  const [submitting, setSubmitting] = useState(false)

  async function handleSubmit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault()
    setError('')
    if (next !== confirm) {
      setError(t('changePasswordMismatch'))
      return
    }
    if (next.length < 8 || next.length > 128 || next === username) {
      setError(t('changePasswordInvalid'))
      return
    }
    setSubmitting(true)
    try {
      await changePassword(current, next)
      onSuccess()
    } catch (err) {
      setError(err instanceof APIError ? err.message : t('changePasswordFailed'))
    } finally {
      setSubmitting(false)
    }
  }

  const clear = () => { if (error) setError('') }

  return (
    <form onSubmit={handleSubmit} className="space-y-4">
      <div className="space-y-2">
        <label htmlFor="change-password-current" className="text-sm font-medium">{t('changePasswordCurrent')}</label>
        <Input
          id="change-password-current"
          type="password"
          value={current}
          onChange={(event) => { setCurrent(event.target.value); clear() }}
          autoComplete="current-password"
          autoFocus={autoFocus}
          spellCheck={false}
          className="h-11"
        />
      </div>
      <div className="space-y-2">
        <label htmlFor="change-password-next" className="text-sm font-medium">{t('changePasswordNew')}</label>
        <Input
          id="change-password-next"
          type="password"
          value={next}
          onChange={(event) => { setNext(event.target.value); clear() }}
          autoComplete="new-password"
          spellCheck={false}
          className="h-11"
        />
        <p className="text-[12px] leading-5 text-muted-foreground">{t('changePasswordHint')}</p>
      </div>
      <div className="space-y-2">
        <label htmlFor="change-password-confirm" className="text-sm font-medium">{t('changePasswordConfirm')}</label>
        <Input
          id="change-password-confirm"
          type="password"
          value={confirm}
          onChange={(event) => { setConfirm(event.target.value); clear() }}
          autoComplete="new-password"
          spellCheck={false}
          className="h-11"
        />
      </div>

      {error && <p role="alert" className="text-[13px] text-destructive">{error}</p>}

      <Button type="submit" className="h-11 w-full" disabled={submitting}>
        {submitting && <LoaderCircle className="mr-2 h-4 w-4 animate-spin" aria-hidden="true" />}
        {submitting ? t('changePasswordSubmitting') : t('changePasswordSubmit')}
      </Button>
    </form>
  )
}
