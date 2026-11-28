import { useEffect, useMemo, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { Loader2 } from 'lucide-react'
import { Button, Callout, Field, Input, Spinner, ToggleGroup, ToggleGroupItem } from '@cyber/ui'
import { cn } from '@cyber/theme'
import { JudgeDecisionBadge } from './ApprovalsShared'
import {
  getJudgeSettings, putJudgeSettings, testJudge,
  type JudgeProvider, type JudgeSettings, type JudgeSettingsInput, type JudgeSource,
  type JudgeTestResult,
} from '../api'

interface Props {
  /** 说明里的“审批 → 规则”跳转。 */
  onOpenRules: () => void
}

const PROVIDERS: JudgeProvider[] = ['jev', 'openai', 'anthropic']

// AP2 模型页：审批判断模型（可选、默认关）；连接未就绪也可保存，由判定时按人工处理。
export default function JudgeModelCard({ onOpenRules }: Props) {
  const { t } = useTranslation('chat')
  const [settings, setSettings] = useState<JudgeSettings | null>(null)
  const [loading, setLoading] = useState(true)
  const [loadError, setLoadError] = useState('')
  const [source, setSource] = useState<JudgeSource>('research_model')
  const [provider, setProvider] = useState<JudgeProvider>('jev')
  const [baseUrl, setBaseUrl] = useState('')
  const [model, setModel] = useState('')
  const [apiKey, setApiKey] = useState('')
  const [apiKeyClear, setApiKeyClear] = useState(false)
  const [timeoutSeconds, setTimeoutSeconds] = useState('20')
  const [testing, setTesting] = useState(false)
  const [testResult, setTestResult] = useState<JudgeTestResult | null>(null)
  const [testError, setTestError] = useState('')
  const [saving, setSaving] = useState(false)
  const [saveError, setSaveError] = useState('')
  const [saved, setSaved] = useState(false)

  useEffect(() => {
    let cancelled = false
    getJudgeSettings()
      .then((value) => {
        if (cancelled) return
        setSettings(value)
        setSource(value.source)
        setProvider(value.provider)
        setBaseUrl(value.base_url)
        setModel(value.model)
        setTimeoutSeconds(String(value.timeout_seconds))
        setLoadError('')
      })
      .catch((err) => { if (!cancelled) setLoadError(err instanceof Error ? err.message : String(err)) })
      .finally(() => { if (!cancelled) setLoading(false) })
    return () => { cancelled = true }
  }, [])

  useEffect(() => {
    if (!saved) return
    const timer = window.setTimeout(() => setSaved(false), 2400)
    return () => window.clearTimeout(timer)
  }, [saved])

  const badge = useMemo(() => {
    if (!settings) return { label: '', tone: '' }
    if (settings.active) return { label: t('shell.judgeStatusActive'), tone: 'bg-success/15 text-success' }
    if (settings.enabled) return { label: t('shell.judgeStatusNotReady'), tone: 'bg-warning/15 text-warning' }
    return { label: t('shell.judgeStatusDisabled'), tone: 'bg-muted text-muted-foreground' }
  }, [settings, t])

  const connectionInput = (): JudgeSettingsInput => ({
    enabled: settings?.enabled ?? false,
    source,
    provider,
    base_url: baseUrl.trim(),
    model: model.trim(),
    timeout_seconds: Number.parseInt(timeoutSeconds, 10) || 0,
    strictness: settings?.strictness ?? 'standard',
    on_error: settings?.on_error ?? 'review',
  })

  const runTest = async () => {
    if (testing) return
    setTesting(true)
    setTestError('')
    setTestResult(null)
    try {
      const body = connectionInput()
      // judge/test 只收连接字段（enabled/on_error 会被严格解码拒绝）。
      setTestResult(await testJudge({
        source: body.source,
        provider: body.provider,
        base_url: body.base_url,
        model: body.model,
        timeout_seconds: body.timeout_seconds,
        strictness: body.strictness,
        ...(apiKey.trim() ? { api_key: apiKey.trim() } : {}),
      }))
    } catch (err) {
      setTestError(err instanceof Error ? err.message : String(err))
    } finally {
      setTesting(false)
    }
  }

  const save = async () => {
    if (saving || !settings) return
    setSaving(true)
    setSaveError('')
    try {
      const body = connectionInput()
      const savedSettings = await putJudgeSettings({
        ...body,
        ...(apiKey.trim() ? { api_key: apiKey.trim() } : {}),
        ...(apiKeyClear ? { api_key_clear: true } : {}),
      })
      setSettings(savedSettings)
      setSource(savedSettings.source)
      setProvider(savedSettings.provider)
      setBaseUrl(savedSettings.base_url)
      setModel(savedSettings.model)
      setTimeoutSeconds(String(savedSettings.timeout_seconds))
      setApiKey('')
      setApiKeyClear(false)
      setSaved(true)
    } catch (err) {
      setSaveError(err instanceof Error ? err.message : String(err))
    } finally {
      setSaving(false)
    }
  }

  const baseUrlPlaceholder = provider === 'jev'
    ? t('shell.judgeBaseUrlPlaceholderJev')
    : provider === 'openai' ? t('shell.judgeBaseUrlPlaceholderOpenai') : t('shell.judgeBaseUrlPlaceholderAnthropic')

  return (
    <div className="mt-4 rounded-lg border border-border bg-card">
      <div className="flex flex-wrap items-center gap-2 border-b border-border px-4 py-3">
        <h2 className="text-[14px] font-semibold text-foreground">{t('shell.judgeTitle')}</h2>
        {settings && (
          <span
            className={cn('rounded px-1.5 py-0.5 text-[11px] font-medium', badge.tone)}
            title={settings.enabled && !settings.ready ? settings.ready_reason : undefined}
          >
            {badge.label}
          </span>
        )}
      </div>

      {loading ? (
        <div className="flex h-32 items-center justify-center gap-2 text-[13px] text-muted-foreground">
          <Spinner className="h-5 w-5" />
          {t('shell.loading')}
        </div>
      ) : (
        <div className="space-y-4 p-4">
          {loadError && <Callout tone="destructive">{t('shell.loadFailed')}：{loadError}</Callout>}
          {settings && (
            <>
              <p className="text-[12px] leading-relaxed text-muted-foreground">
                {t('shell.judgeCardDescBefore')}
                <button
                  type="button"
                  onClick={onOpenRules}
                  className="rounded text-primary transition-colors hover:underline focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-primary/40"
                >
                  {t('shell.judgeCardDescLink')}
                </button>
                {t('shell.judgeCardDescAfter')}
              </p>

              <div className="grid gap-3 min-[768px]:grid-cols-2">
                <div className="min-[768px]:col-span-2">
                  <Field label={t('shell.judgeSource')}>
                    <div className="space-y-2">
                      <ToggleGroup
                        value={source}
                        onValueChange={(value) => setSource(value as JudgeSource)}
                        disabled={saving}
                        ariaLabel={t('shell.judgeSource')}
                      >
                        <ToggleGroupItem value="research_model">{t('shell.judgeSourceResearch')}</ToggleGroupItem>
                        <ToggleGroupItem value="custom">{t('shell.judgeSourceCustom')}</ToggleGroupItem>
                      </ToggleGroup>
                      {source === 'research_model' && (
                        settings.research_model ? (
                          <p className="text-[12px] text-muted-foreground">
                            {t('shell.judgeResearchModel', {
                              provider: settings.research_model.provider,
                              model: settings.research_model.model,
                            })}
                          </p>
                        ) : (
                          <p className="text-[12px] text-warning">{t('shell.judgeResearchMissing')}</p>
                        )
                      )}
                    </div>
                  </Field>
                </div>

                {source === 'custom' && (
                  <>
                    <Field label={t('shell.judgeProvider')}>
                      <ToggleGroup
                        value={provider}
                        onValueChange={(value) => setProvider(value as JudgeProvider)}
                        disabled={saving}
                        ariaLabel={t('shell.judgeProvider')}
                      >
                        {PROVIDERS.map((value) => (
                          <ToggleGroupItem key={value} value={value}>
                            {t(value === 'jev' ? 'shell.judgeProviderJev' : value === 'openai' ? 'shell.judgeProviderOpenai' : 'shell.judgeProviderAnthropic')}
                          </ToggleGroupItem>
                        ))}
                      </ToggleGroup>
                    </Field>

                    <Field label={t('shell.judgeBaseUrl')}>
                      <Input
                        value={baseUrl}
                        onChange={(event) => setBaseUrl(event.target.value)}
                        placeholder={baseUrlPlaceholder}
                        disabled={saving}
                        className="h-9 font-mono text-[12px]"
                      />
                    </Field>

                    <Field label={t('shell.judgeModel')}>
                      <Input
                        value={model}
                        onChange={(event) => setModel(event.target.value)}
                        placeholder={provider === 'jev' ? t('shell.judgeModelPlaceholderJev') : undefined}
                        disabled={saving}
                        className="h-9 font-mono text-[12px]"
                      />
                    </Field>

                    <Field label={t('shell.judgeApiKey')}>
                      <div className="flex items-center gap-1.5">
                        <Input
                          type="password"
                          autoComplete="off"
                          value={apiKey}
                          onChange={(event) => setApiKey(event.target.value)}
                          placeholder={settings.api_key_set && !apiKeyClear ? t('shell.judgeApiKeySaved') : undefined}
                          disabled={saving || apiKeyClear}
                          className="h-9 min-w-0 flex-1"
                        />
                        {settings.api_key_set && (
                          <Button
                            type="button"
                            variant="outline"
                            size="sm"
                            className="h-9 shrink-0"
                            disabled={saving}
                            onClick={() => {
                              if (!apiKeyClear) setApiKey('')
                              setApiKeyClear(!apiKeyClear)
                            }}
                          >
                            {apiKeyClear ? t('shell.judgeApiKeyUndo') : t('shell.judgeApiKeyClear')}
                          </Button>
                        )}
                      </div>
                    </Field>
                  </>
                )}

                <Field label={t('shell.judgeTimeout')}>
                  <Input
                    type="number"
                    min={1}
                    max={120}
                    step={1}
                    value={timeoutSeconds}
                    onChange={(event) => setTimeoutSeconds(event.target.value)}
                    disabled={saving}
                    className="h-9"
                  />
                </Field>
              </div>

              {testResult && (
                <div className="space-y-2 rounded-lg border border-border/70 bg-muted/20 p-3">
                  {!testResult.ready ? (
                    <p className="text-[12px] text-warning">{testResult.ready_reason || t('shell.judgeStatusNotReady')}</p>
                  ) : (
                    testResult.samples.map((sample) => (
                      <div key={sample.input} className="flex min-w-0 flex-wrap items-center gap-x-2 gap-y-1">
                        <code className="shrink-0 font-mono text-[12px] text-foreground">{sample.input}</code>
                        <JudgeDecisionBadge decision={sample.decision} error={sample.error || undefined} />
                        <span className="min-w-0 flex-1 break-words text-[12px] text-secondary-foreground">{sample.reason}</span>
                        {!sample.error && <span className="shrink-0 text-[11px] tabular text-muted-foreground">{sample.latency_ms} ms</span>}
                      </div>
                    ))
                  )}
                </div>
              )}
              {testError && <Callout tone="destructive">{testError}</Callout>}

              <div className="flex flex-wrap items-center justify-end gap-3 border-t border-border pt-3">
                {saveError && <span className="text-[12px] text-destructive">{saveError}</span>}
                <Button type="button" variant="outline" size="sm" className="h-9" disabled={testing || saving} onClick={() => { void runTest() }}>
                  {testing && <Loader2 className="mr-1.5 h-3.5 w-3.5 animate-spin" />}
                  {t('shell.judgeTest')}
                </Button>
                <Button type="button" size="sm" className="h-9" disabled={saving} onClick={() => { void save() }}>
                  {saving && <Spinner className="mr-1.5 h-4 w-4" />}
                  {t('shell.judgeSave')}
                </Button>
              </div>
            </>
          )}
        </div>
      )}

      {saved && (
        <div role="status" className="fixed bottom-5 right-5 z-50 rounded-md border border-border bg-card px-3 py-2 text-[12px] text-foreground shadow-lg">
          {t('shell.judgeSaved')}
        </div>
      )}
    </div>
  )
}
