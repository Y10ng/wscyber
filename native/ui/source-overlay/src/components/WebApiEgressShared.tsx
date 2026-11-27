import { useTranslation } from 'react-i18next'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue, ToggleGroup, ToggleGroupItem } from '@cyber/ui'
import { cn } from '@cyber/theme'
import type { WebApiEgressEffective, WebApiEgressSetting, WebApiProxy } from '../api'

// PX：资产/任务「出口代理」三选一（跟随上级/直连/指定代理档）。
// 生效值由后端按 任务→资产→全局 现查，前端只负责显示和保存设置。

export const DEFAULT_EGRESS_SETTING: WebApiEgressSetting = { mode: 'inherit', proxy_id: null }

// 旧后端缺省或形状不完整时按 inherit 渲染；proxy 模式缺 proxy_id 视为无效，回落 inherit。
export function normalizeEgressSetting(value: WebApiEgressSetting | null | undefined): WebApiEgressSetting {
  if (!value) return { ...DEFAULT_EGRESS_SETTING }
  if (value.mode === 'direct') return { mode: 'direct', proxy_id: null }
  if (value.mode === 'proxy' && value.proxy_id) return { mode: 'proxy', proxy_id: value.proxy_id }
  return { ...DEFAULT_EGRESS_SETTING }
}

interface EgressFieldProps {
  proxies: WebApiProxy[]
  value: WebApiEgressSetting
  onChange: (next: WebApiEgressSetting) => void
  disabled?: boolean
  compact?: boolean
}

export function WebApiEgressField({ proxies, value, onChange, disabled, compact }: EgressFieldProps) {
  const { t } = useTranslation('chat')
  const setting = normalizeEgressSetting(value)

  const changeMode = (mode: string) => {
    if (mode === 'proxy') {
      const proxyID = setting.proxy_id && proxies.some((proxy) => proxy.id === setting.proxy_id)
        ? setting.proxy_id
        : proxies[0]?.id ?? null
      onChange({ mode: 'proxy', proxy_id: proxyID })
      return
    }
    onChange({ mode: mode as 'inherit' | 'direct', proxy_id: null })
  }

  return (
    <div className={cn('min-w-0 space-y-2', compact && 'space-y-1.5')}>
      <div className="flex min-w-0 flex-wrap items-center gap-2">
        <span className={cn('shrink-0 text-muted-foreground', compact ? 'text-[12px]' : 'text-[13px]')}>{t('webapi.egressSection')}</span>
        <ToggleGroup value={setting.mode} onValueChange={changeMode} disabled={disabled} ariaLabel={t('webapi.egressSection')} className="shrink-0">
          <ToggleGroupItem value="inherit">{t('webapi.egressInherit')}</ToggleGroupItem>
          <ToggleGroupItem value="direct">{t('webapi.egressDirect')}</ToggleGroupItem>
          <ToggleGroupItem value="proxy">{t('webapi.egressProxy')}</ToggleGroupItem>
        </ToggleGroup>
        {setting.mode === 'proxy' && proxies.length > 0 && (
          <Select
            value={setting.proxy_id ?? undefined}
            onValueChange={(proxyID) => onChange({ mode: 'proxy', proxy_id: proxyID })}
            disabled={disabled}
          >
            <SelectTrigger className={cn('min-w-[140px] flex-1 bg-card', compact ? 'h-8 text-[12px]' : 'h-9 text-[13px]')} aria-label={t('webapi.egressProxy')}>
              <SelectValue placeholder={t('webapi.egressProxy')} />
            </SelectTrigger>
            <SelectContent>
              {proxies.map((proxy) => (
                <SelectItem key={proxy.id} value={proxy.id}>{proxy.name}</SelectItem>
              ))}
            </SelectContent>
          </Select>
        )}
      </div>
      {setting.mode === 'proxy' && proxies.length === 0 && (
        <p className="text-[12px] text-muted-foreground">{t('webapi.egressNoProxy')}</p>
      )}
    </div>
  )
}

// 生效值一行文案：`经「靶场跳板」（socks5） · 来自全局默认` 或 `直连 · 来自任务设置`。
export function egressEffectiveText(
  t: (key: string, options?: Record<string, unknown>) => string,
  effective: WebApiEgressEffective | null | undefined,
): string {
  if (!effective) return ''
  const text = effective.mode === 'proxy' && effective.proxy
    ? t('webapi.egressEffectiveProxy', { name: effective.proxy.name, type: effective.proxy.type })
    : t('webapi.egressEffectiveDirect')
  const sourceKey = effective.source === 'task'
    ? 'webapi.egressSourceTask'
    : effective.source === 'asset'
      ? 'webapi.egressSourceAsset'
      : 'webapi.egressSourceGlobal'
  return `${text} · ${t(sourceKey)}`
}
