import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import type { KeyboardEvent as ReactKeyboardEvent } from 'react'
import { useTranslation } from 'react-i18next'
import { Binary, Copy, Loader2, Plus, Send, X } from 'lucide-react'
import { Button, Input, Sheet, SheetContent, Switch, Textarea, useConfirm } from '@cyber/ui'
import { cn } from '@cyber/theme'
import { DialogHeaderRow } from './ui-dialog'
import {
  RepeaterAPIError,
  sendWebApiRepeater,
  type WebApiRepeaterError,
  type WebApiRepeaterResult,
  type WebApiTask,
} from '../api'
import {
  newRepeaterTab,
  readRepeaterState,
  REPEATER_CHANGED_EVENT,
  writeRepeaterState,
  type RepeaterState,
  type RepeaterTab,
} from '../lib/repeaterStore'
import './WebApiRepeaterPanel.css'

// 遮蔽只替换这四类敏感头的值；发送始终用原文（native/REPEATER.md §2）。
const SENSITIVE_HEADERS = new Set(['authorization', 'cookie', 'set-cookie', 'proxy-authorization'])
const MASK_TEXT = '••••'

interface ParsedRequest {
  method: string
  target: string
  version: string
  headers: [string, string][]
  body: string
}

type RequestView = 'raw' | 'pretty' | 'hex'
type ResponseView = 'raw' | 'pretty' | 'hex'

function normalizeNewlines(text: string): string {
  return text.replace(/\r\n/g, '\n').replace(/\r/g, '\n')
}

/** 解析 RAW 请求文本；头部无冒号的行忽略（格式化视图无法表达，编辑后回写会丢弃）。 */
function parseRequest(raw: string): ParsedRequest {
  const normalized = normalizeNewlines(raw)
  const split = normalized.indexOf('\n\n')
  const head = split >= 0 ? normalized.slice(0, split) : normalized
  const body = split >= 0 ? normalized.slice(split + 2) : ''
  const lines = head.split('\n')
  const first = lines[0] || ''
  const match = /^(\S+)\s+(\S+)(?:\s+(\S+))?$/.exec(first.trim())
  const headers: [string, string][] = []
  for (const line of lines.slice(1)) {
    if (!line.trim()) continue
    const index = line.indexOf(':')
    if (index <= 0) continue
    headers.push([line.slice(0, index).trim(), line.slice(index + 1).trim()])
  }
  return {
    method: match?.[1] || 'GET',
    target: match?.[2] || '/',
    version: match?.[3] || 'HTTP/1.1',
    headers,
    body,
  }
}

function serializeRequest(parsed: ParsedRequest): string {
  const start = `${parsed.method.trim() || 'GET'} ${parsed.target.trim() || '/'} ${parsed.version.trim() || 'HTTP/1.1'}`
  const headers = parsed.headers
    .filter(([name]) => name.trim() !== '')
    .map(([name, value]) => `${name.trim()}: ${value.trim()}`)
  return `${[start, ...headers].join('\r\n')}\r\n\r\n${parsed.body}`
}

// textarea 会把 CRLF 显示为 LF；把「显示文本位置」映射回原始字符串位置，插入时才能保留原有 CRLF。
function normalizeWithMap(raw: string): { normalized: string; map: number[] } {
  let normalized = ''
  const map = [0]
  for (let index = 0; index < raw.length; index += 1) {
    if (raw[index] === '\r' && raw[index + 1] === '\n') {
      normalized += '\n'
      index += 1
    } else {
      normalized += raw[index]
    }
    map.push(index + 1)
  }
  return { normalized, map }
}

/** 展示用遮蔽：只替换敏感头的值，请求行与正文保持原样。 */
function maskRawText(raw: string): string {
  const normalized = normalizeNewlines(raw)
  const split = normalized.indexOf('\n\n')
  const head = split >= 0 ? normalized.slice(0, split) : normalized
  const rest = split >= 0 ? normalized.slice(split) : ''
  const lines = head.split('\n').map((line, index) => {
    if (index === 0) return line
    const colon = line.indexOf(':')
    if (colon <= 0) return line
    const name = line.slice(0, colon).trim()
    if (!SENSITIVE_HEADERS.has(name.toLowerCase())) return line
    return `${name}: ${MASK_TEXT}`
  })
  return lines.join('\n') + rest
}

function originOf(url: string): string {
  try {
    const parsed = new URL(url)
    if (parsed.protocol !== 'http:' && parsed.protocol !== 'https:') return ''
    return `${parsed.protocol}//${parsed.host}`
  } catch {
    return ''
  }
}

function hostOf(target: string): string {
  try {
    return new URL(target).host
  } catch {
    return ''
  }
}

function inferOrigin(raw: string): string {
  const first = normalizeNewlines(raw).split('\n')[0]?.trim() || ''
  const match = /^\S+\s+(\S+)/.exec(first)
  if (!match) return ''
  if (!/^https?:\/\//i.test(match[1])) return ''
  return originOf(match[1])
}

function tabSummary(tab: RepeaterTab): { method: string; host: string } {
  const parsed = parseRequest(tab.raw)
  const hostHeader = parsed.headers.find(([name]) => name.toLowerCase() === 'host')?.[1]
  return {
    method: tab.raw.trim() ? parsed.method : '—',
    host: hostHeader || hostOf(tab.target) || '',
  }
}

function bytesToBase64(bytes: Uint8Array): string {
  let binary = ''
  const chunk = 0x8000
  for (let index = 0; index < bytes.length; index += chunk) {
    binary += String.fromCharCode(...bytes.subarray(index, index + chunk))
  }
  return btoa(binary)
}

function base64ToBytes(value: string): Uint8Array {
  const binary = atob(value)
  const bytes = new Uint8Array(binary.length)
  for (let index = 0; index < binary.length; index += 1) bytes[index] = binary.charCodeAt(index)
  return bytes
}

function decodeUtf8(bytes: Uint8Array): string {
  return new TextDecoder('utf-8', { fatal: false }).decode(bytes)
}

function decodeFormPart(value: string): string {
  try {
    return decodeURIComponent(value.replace(/\+/g, ' '))
  } catch {
    return value
  }
}

/**
 * 响应“美化”正文：JSON 缩进、表单每个 k=v 一行（URL 解码）；xml/html 与其它文本
 * 保持原样（由外层 pre-wrap 自动换行）；任何解析失败都回退原文。
 */
function formatResponseBody(body: string, contentType: string): string {
  const lower = contentType.toLowerCase()
  const trimmed = body.trim()
  const jsonLike = trimmed.startsWith('{') || trimmed.startsWith('[')
  if (/json/i.test(lower) || jsonLike) {
    try {
      return JSON.stringify(JSON.parse(trimmed), null, 2)
    } catch {
      return body
    }
  }
  if (lower.includes('application/x-www-form-urlencoded')) {
    return body
      .split('&')
      .filter((part) => part !== '')
      .map((part) => {
        const index = part.indexOf('=')
        if (index < 0) return decodeFormPart(part)
        return `${decodeFormPart(part.slice(0, index))}=${decodeFormPart(part.slice(index + 1))}`
      })
      .join('\n')
  }
  return body
}

function decodeBase64Text(value: string): string {
  return decodeUtf8(base64ToBytes(value.trim()))
}

function encodeUtf8Base64(value: string): string {
  return bytesToBase64(new TextEncoder().encode(value))
}

function hexDump(bytes: Uint8Array): string {
  const lines: string[] = []
  for (let offset = 0; offset < bytes.length; offset += 16) {
    const slice = bytes.subarray(offset, offset + 16)
    const hex = Array.from(slice, (byte) => byte.toString(16).padStart(2, '0')).join(' ')
    const ascii = Array.from(slice, (byte) => (byte >= 0x20 && byte <= 0x7e ? String.fromCharCode(byte) : '.')).join('')
    lines.push(`${offset.toString(16).padStart(8, '0')}  ${hex.padEnd(47, ' ')}  ${ascii}`)
  }
  return lines.length > 0 ? lines.join('\n') : '(empty)'
}

function encodeHexText(value: string): string {
  return Array.from(new TextEncoder().encode(value), (byte) => byte.toString(16).padStart(2, '0')).join('')
}

function decodeHexText(value: string): string {
  const compact = value.replace(/\s+/g, '')
  if (compact.length % 2 !== 0 || /[^0-9a-fA-F]/.test(compact)) throw new Error('invalid hex')
  const bytes = new Uint8Array(compact.length / 2)
  for (let index = 0; index < bytes.length; index += 1) {
    bytes[index] = Number.parseInt(compact.slice(index * 2, index * 2 + 2), 16)
  }
  return decodeUtf8(bytes)
}

const HTML_NAMED: Record<string, string> = { amp: '&', lt: '<', gt: '>', quot: '"', apos: "'", nbsp: '\u00a0' }

function encodeHtmlEntities(value: string): string {
  return value
    .replace(/&/g, '&amp;')
    .replace(/</g, '&lt;')
    .replace(/>/g, '&gt;')
    .replace(/"/g, '&quot;')
    .replace(/'/g, '&#39;')
}

function decodeHtmlEntities(value: string): string {
  return value.replace(/&#(\d+);|&#x([0-9a-fA-F]+);|&([a-zA-Z]+);/g, (match, dec: string, hex: string, name: string) => {
    if (dec) return String.fromCodePoint(Number(dec))
    if (hex) return String.fromCodePoint(Number.parseInt(hex, 16))
    const named = HTML_NAMED[name]
    return named ?? match
  })
}

function encodeUnicodeEscape(value: string): string {
  return value.split('').map((char) => `\\u${char.charCodeAt(0).toString(16).padStart(4, '0')}`).join('')
}

function decodeUnicodeEscape(value: string): string {
  return value.replace(/\\u([0-9a-fA-F]{4})/g, (_match, hex: string) => String.fromCharCode(Number.parseInt(hex, 16)))
}

function decodeBase64UrlText(value: string): string {
  let normalized = value.replace(/-/g, '+').replace(/_/g, '/')
  while (normalized.length % 4 !== 0) normalized += '='
  return decodeBase64Text(normalized)
}

function httpStatusTone(code: number): string {
  if (code < 300) return 'text-emerald-600 dark:text-emerald-400'
  if (code < 400) return 'text-blue-600 dark:text-blue-400'
  if (code < 500) return 'text-amber-600 dark:text-amber-400'
  return 'text-red-600 dark:text-red-400'
}

function repeaterStatusMessage(t: (key: string) => string, status: string): string {
  if (status === 'denied') return t('webapi.repeaterStatusDenied')
  if (status === 'proxy_failed') return t('webapi.repeaterStatusProxyFailed')
  if (status === 'capture_failed') return t('webapi.repeaterStatusCaptureFailed')
  if (status === 'unknown') return t('webapi.repeaterStatusUnknown')
  return status
}

/** 502 与 403 的响应体字段不齐：补默认值后按统一结构展示。 */
function normalizeResult(value: WebApiRepeaterError | WebApiRepeaterResult): WebApiRepeaterResult {
  const source = value as Partial<WebApiRepeaterResult> & WebApiRepeaterError
  return {
    evidence_id: source.evidence_id || '',
    status: source.status || 'unknown',
    reason: source.reason || source.error || '',
    sent: source.sent ?? null,
    http_status: source.http_status ?? null,
    reason_phrase: source.reason_phrase ?? '',
    elapsed_ms: source.elapsed_ms ?? 0,
    request_bytes: source.request_bytes ?? 0,
    request_body_bytes: source.request_body_bytes ?? 0,
    response_bytes: source.response_bytes ?? 0,
    capture_truncated: source.capture_truncated ?? false,
    response_headers: source.response_headers ?? [],
    body_base64: source.body_base64 ?? '',
    tls_warning: source.tls_warning ?? null,
    egress_proxy: source.egress_proxy ?? null,
    destructive: source.destructive ?? false,
    destructive_reason: source.destructive_reason ?? '',
    content_length_recomputed: source.content_length_recomputed ?? false,
    turn_id: source.turn_id,
    tab: source.tab || '',
    source: 'repeater',
    error: source.error,
  }
}

async function copyText(value: string): Promise<boolean> {
  try {
    if (navigator.clipboard?.writeText) {
      await navigator.clipboard.writeText(value)
      return true
    }
  } catch { /* 回落 */ }
  try {
    const textarea = document.createElement('textarea')
    textarea.value = value
    textarea.style.position = 'fixed'
    textarea.style.opacity = '0'
    document.body.appendChild(textarea)
    textarea.select()
    const ok = document.execCommand('copy')
    document.body.removeChild(textarea)
    return ok
  } catch {
    return false
  }
}

const VIEW_BUTTON = 'h-6 rounded px-2 text-[12px] transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-primary/40'

function ViewToggle<T extends string>({ value, options, onChange, label }: {
  value: T
  options: { key: T; label: string }[]
  onChange: (next: T) => void
  label: string
}) {
  return (
    <div role="group" aria-label={label} className="flex shrink-0 items-center gap-0.5 rounded-md border border-border/60 p-0.5">
      {options.map((option) => (
        <button
          key={option.key}
          type="button"
          aria-pressed={value === option.key}
          onClick={() => onChange(option.key)}
          className={cn(VIEW_BUTTON, value === option.key ? 'bg-primary/10 font-medium text-primary' : 'text-muted-foreground hover:bg-muted/40 hover:text-foreground')}
        >
          {option.label}
        </button>
      ))}
    </div>
  )
}

/** 解码面板：Base64 / URL / Hex / HTML 实体 / Unicode 转义、JWT（不验签）、时间戳。 */
function DecodePanel({ onInsert }: { onInsert: (text: string) => void }) {
  const { t } = useTranslation('chat')
  const [kind, setKind] = useState<'base64' | 'url' | 'hex' | 'html' | 'unicode'>('base64')
  const [input, setInput] = useState('')
  const [output, setOutput] = useState('')
  const [error, setError] = useState('')
  const [copied, setCopied] = useState(false)
  const [jwtInput, setJwtInput] = useState('')
  const [jwtHeader, setJwtHeader] = useState('')
  const [jwtPayload, setJwtPayload] = useState('')
  const [jwtError, setJwtError] = useState('')
  const [tsValue, setTsValue] = useState('')
  const [tsUnit, setTsUnit] = useState<'s' | 'ms'>('s')
  const [tsOutput, setTsOutput] = useState('')
  const [tsError, setTsError] = useState('')
  const [localValue, setLocalValue] = useState('')
  const [localOutput, setLocalOutput] = useState('')

  const copy = async () => {
    if (!output) return
    const ok = await copyText(output)
    if (!ok) return
    setCopied(true)
    window.setTimeout(() => setCopied(false), 1500)
  }

  const run = (mode: 'encode' | 'decode') => {
    setError('')
    try {
      let next = ''
      if (kind === 'base64') next = mode === 'encode' ? encodeUtf8Base64(input) : decodeBase64Text(input)
      else if (kind === 'url') next = mode === 'encode' ? encodeURIComponent(input) : decodeURIComponent(input)
      else if (kind === 'hex') next = mode === 'encode' ? encodeHexText(input) : decodeHexText(input)
      else if (kind === 'html') next = mode === 'encode' ? encodeHtmlEntities(input) : decodeHtmlEntities(input)
      else next = mode === 'encode' ? encodeUnicodeEscape(input) : decodeUnicodeEscape(input)
      setOutput(next)
    } catch {
      setOutput('')
      setError(t('webapi.repeaterDecodeFailed'))
    }
  }

  const parseJwt = (value: string) => {
    setJwtInput(value)
    setJwtHeader('')
    setJwtPayload('')
    setJwtError('')
    if (!value.trim()) return
    try {
      const parts = value.trim().split('.')
      if (parts.length < 2) throw new Error('invalid')
      const header = JSON.parse(decodeBase64UrlText(parts[0]))
      const payload = JSON.parse(decodeBase64UrlText(parts[1]))
      setJwtHeader(JSON.stringify(header, null, 2))
      setJwtPayload(JSON.stringify(payload, null, 2))
    } catch {
      setJwtError(t('webapi.repeaterJwtInvalid'))
    }
  }

  const toLocalTime = () => {
    setTsError('')
    setTsOutput('')
    const numeric = Number(tsValue.trim())
    if (!tsValue.trim() || !Number.isFinite(numeric)) {
      setTsError(t('webapi.repeaterTimestampInvalid'))
      return
    }
    const millis = tsUnit === 's' ? numeric * 1000 : numeric
    const date = new Date(millis)
    if (Number.isNaN(date.getTime())) {
      setTsError(t('webapi.repeaterTimestampInvalid'))
      return
    }
    setTsOutput(date.toLocaleString())
  }

  const toTimestamp = () => {
    setLocalOutput('')
    if (!localValue) return
    const date = new Date(localValue)
    if (Number.isNaN(date.getTime())) return
    const millis = date.getTime()
    setLocalOutput(`${t('webapi.repeaterTimestampSeconds')}: ${Math.floor(millis / 1000)}\n${t('webapi.repeaterTimestampMillis')}: ${millis}`)
  }

  return (
    <div className="grid gap-4">
          <section className="grid gap-2">
            <div className="flex flex-wrap items-center gap-2">
              <Textarea
                value={input}
                onChange={(event) => setInput(event.target.value)}
                rows={2}
                aria-label={t('webapi.repeaterDecodeInput')}
                placeholder={t('webapi.repeaterDecodeInput')}
                className="repeater-mono min-h-[60px] flex-1 resize-y"
              />
            </div>
            <div className="flex flex-wrap items-center gap-2">
              <select
                value={kind}
                onChange={(event) => setKind(event.target.value as typeof kind)}
                aria-label={t('webapi.repeaterDecodeType')}
                className="h-7 rounded-md border border-border/60 bg-background px-2 text-[12px] focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-primary/40"
              >
                <option value="base64">Base64</option>
                <option value="url">URL</option>
                <option value="hex">Hex</option>
                <option value="html">HTML</option>
                <option value="unicode">Unicode</option>
              </select>
              <Button type="button" variant="outline" size="xs" onClick={() => run('encode')}>{t('webapi.repeaterDecodeEncode')}</Button>
              <Button type="button" variant="outline" size="xs" onClick={() => run('decode')}>{t('webapi.repeaterDecodeDecode')}</Button>
              {output && (
                <>
                  <Button type="button" variant="ghost" size="xs" className="gap-1 text-muted-foreground" onClick={() => void copy()}>
                    <Copy className="h-3 w-3" />
                    {copied ? t('webapi.repeaterDecodeCopied') : t('webapi.repeaterDecodeCopy')}
                  </Button>
                  <Button type="button" variant="outline" size="xs" onClick={() => onInsert(output)}>
                    {t('webapi.repeaterInsertAtCursor')}
                  </Button>
                </>
              )}
            </div>
            {error ? <p className="text-[12px] text-destructive">{error}</p> : null}
            <Textarea
              value={output}
              readOnly
              rows={2}
              aria-label={t('webapi.repeaterDecodeOutput')}
              placeholder={t('webapi.repeaterDecodeOutput')}
              className="repeater-mono min-h-[60px] resize-y bg-muted/30"
            />
          </section>

          <section className="grid gap-2">
            <div className="text-[12px] font-medium text-foreground">JWT <span className="font-normal text-muted-foreground">（{t('webapi.repeaterJwt')}）</span></div>
            <Textarea
              value={jwtInput}
              onChange={(event) => parseJwt(event.target.value)}
              rows={2}
              aria-label={t('webapi.repeaterJwtInput')}
              placeholder={t('webapi.repeaterJwtInput')}
              className="repeater-mono min-h-[60px] resize-y"
            />
            {jwtError ? <p className="text-[12px] text-destructive">{jwtError}</p> : null}
            {jwtHeader && (
              <div className="grid gap-2 min-[720px]:grid-cols-2">
                <div className="grid gap-1">
                  <div className="text-[11px] text-muted-foreground">{t('webapi.repeaterJwtHeader')}</div>
                  <pre className="repeater-mono m-0 max-h-48 overflow-auto rounded-md border border-border/60 bg-muted/20 p-2 text-[12px]">{jwtHeader}</pre>
                </div>
                <div className="grid gap-1">
                  <div className="text-[11px] text-muted-foreground">{t('webapi.repeaterJwtPayload')}</div>
                  <pre className="repeater-mono m-0 max-h-48 overflow-auto rounded-md border border-border/60 bg-muted/20 p-2 text-[12px]">{jwtPayload}</pre>
                </div>
              </div>
            )}
          </section>

          <section className="grid gap-2">
            <div className="text-[12px] font-medium text-foreground">{t('webapi.repeaterTimestamp')}</div>
            <div className="flex flex-wrap items-center gap-2">
              <Input
                value={tsValue}
                onChange={(event) => setTsValue(event.target.value)}
                inputMode="numeric"
                aria-label={t('webapi.repeaterTimestamp')}
                className="h-7 w-44 font-mono text-[12px]"
              />
              <select
                value={tsUnit}
                onChange={(event) => setTsUnit(event.target.value as 's' | 'ms')}
                aria-label={t('webapi.repeaterTimestamp')}
                className="h-7 rounded-md border border-border/60 bg-background px-2 text-[12px] focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-primary/40"
              >
                <option value="s">{t('webapi.repeaterTimestampSeconds')}</option>
                <option value="ms">{t('webapi.repeaterTimestampMillis')}</option>
              </select>
              <Button type="button" variant="outline" size="xs" onClick={toLocalTime}>{t('webapi.repeaterTimestampToTime')}</Button>
              <span className="repeater-mono min-w-0 text-[12px] text-foreground">{tsOutput || (tsError ? '' : '—')}</span>
              {tsError ? <span className="text-[12px] text-destructive">{tsError}</span> : null}
            </div>
            <div className="flex flex-wrap items-center gap-2">
              <Input
                type="datetime-local"
                value={localValue}
                onChange={(event) => setLocalValue(event.target.value)}
                aria-label={t('webapi.repeaterTimestampLocal')}
                className="h-7 w-56 text-[12px]"
              />
              <Button type="button" variant="outline" size="xs" onClick={toTimestamp}>{t('webapi.repeaterTimestampToValue')}</Button>
              {localOutput && <pre className="repeater-mono m-0 whitespace-pre-wrap text-[12px] text-foreground">{localOutput}</pre>}
            </div>
          </section>
    </div>
  )
}

interface Props {
  task: WebApiTask
}

/**
 * 工作区「重放」：多标签 RAW/格式化/HEX 编辑 + 发送 + 响应查看 + 解码区。
 * 标签草稿按任务持久化（localStorage），响应不持久化。
 */
export default function WebApiRepeaterPanel({ task }: Props) {
  const { t } = useTranslation('chat')
  const confirm = useConfirm()
  const [state, setState] = useState<RepeaterState>(() => readRepeaterState(task.id))
  const [sentIds, setSentIds] = useState<Set<string>>(() => new Set())
  const [requestView, setRequestView] = useState<RequestView>('raw')
  const [responseView, setResponseView] = useState<ResponseView>('pretty')
  const [pretty, setPretty] = useState<ParsedRequest | null>(null)
  const [masked, setMasked] = useState(false)
  const [sending, setSending] = useState(false)
  const [result, setResult] = useState<WebApiRepeaterResult | null>(null)
  const [requestError, setRequestError] = useState('')
  const [renderHtml, setRenderHtml] = useState(false)
  const [decodeOpen, setDecodeOpen] = useState(false)
  // RAW 光标位置（textarea 显示坐标为 LF 归一化后的位置）；解码结果插入时使用。
  const rawRef = useRef<HTMLTextAreaElement | null>(null)
  const cursorRef = useRef<{ tabId: string; start: number; end: number } | null>(null)
  const tabRefs = useRef<Map<string, HTMLDivElement>>(new Map())

  useEffect(() => {
    writeRepeaterState(task.id, state)
  }, [task.id, state])

  // 切换/新建标签后把激活标签滚入标签栏可见区。
  useEffect(() => {
    const node = tabRefs.current.get(state.activeId)
    if (node) node.scrollIntoView({ block: 'nearest', inline: 'nearest' })
  }, [state.activeId, state.tabs.length])

  useEffect(() => {
    const handler = (event: Event) => {
      const detail = (event as CustomEvent<{ taskId?: string }>).detail
      if (detail?.taskId && detail.taskId !== task.id) return
      setState(readRepeaterState(task.id))
      setRequestView('raw')
    }
    window.addEventListener(REPEATER_CHANGED_EVENT, handler)
    return () => window.removeEventListener(REPEATER_CHANGED_EVENT, handler)
  }, [task.id])

  const activeTab = state.tabs.find((tab) => tab.id === state.activeId) ?? state.tabs[0]
  const displayRaw = masked ? maskRawText(activeTab.raw) : activeTab.raw

  const updateActive = useCallback((patch: Partial<RepeaterTab>) => {
    setState((previous) => ({
      ...previous,
      tabs: previous.tabs.map((tab) => (tab.id === previous.activeId ? { ...tab, ...patch } : tab)),
    }))
  }, [])

  const resetResponse = () => {
    setResult(null)
    setRequestError('')
    setRenderHtml(false)
  }

  const selectTab = (id: string) => {
    if (id === state.activeId) return
    setState((previous) => ({ ...previous, activeId: id }))
    setRequestView('raw')
    setPretty(null)
    resetResponse()
  }

  const addTab = () => {
    const tab = newRepeaterTab()
    setState((previous) => ({ tabs: [...previous.tabs, tab], activeId: tab.id }))
    setRequestView('raw')
    setPretty(null)
    resetResponse()
  }

  const closeTab = async (id: string) => {
    const tab = state.tabs.find((item) => item.id === id)
    if (!tab) return
    if (tab.raw.trim() && !sentIds.has(id)) {
      const ok = await confirm({
        title: t('webapi.repeaterCloseTab'),
        description: t('webapi.repeaterConfirmClose'),
        destructive: true,
      })
      if (!ok) return
    }
    setState((previous) => {
      const remaining = previous.tabs.filter((item) => item.id !== id)
      if (remaining.length === 0) {
        const blank = newRepeaterTab()
        return { tabs: [blank], activeId: blank.id }
      }
      return {
        tabs: remaining,
        activeId: previous.activeId === id ? remaining[Math.min(previous.tabs.findIndex((item) => item.id === id), remaining.length - 1)].id : previous.activeId,
      }
    })
    setSentIds((previous) => {
      if (!previous.has(id)) return previous
      const next = new Set(previous)
      next.delete(id)
      return next
    })
    if (state.activeId === id) resetResponse()
  }

  const changeRequestView = (next: RequestView) => {
    if (next === 'pretty') setPretty(parseRequest(activeTab.raw))
    setRequestView(next)
  }

  const handleRawChange = (raw: string) => {
    const target = activeTab.target.trim() ? activeTab.target : inferOrigin(raw)
    updateActive({ raw, target })
  }

  const patchPretty = (patch: Partial<ParsedRequest>) => {
    const next = { ...(pretty ?? parseRequest(activeTab.raw)), ...patch }
    setPretty(next)
    updateActive({ raw: serializeRequest(next) })
  }

  const rememberRawCursor = (element: HTMLTextAreaElement) => {
    cursorRef.current = {
      tabId: state.activeId,
      start: element.selectionStart ?? 0,
      end: element.selectionEnd ?? 0,
    }
  }

  // 解码结果插入：RAW 视图用上次光标位置（无记录则末尾），其它视图追加到正文末尾。
  const insertDecoded = (text: string) => {
    if (!text) return
    if (requestView === 'raw') {
      const cursor = cursorRef.current?.tabId === activeTab.id ? cursorRef.current : null
      const raw = activeTab.raw
      const { normalized, map } = normalizeWithMap(raw)
      const startLf = Math.min(cursor?.start ?? normalized.length, normalized.length)
      const endLf = Math.min(cursor?.end ?? normalized.length, normalized.length)
      const rawStart = map[startLf] ?? raw.length
      const rawEnd = map[endLf] ?? raw.length
      updateActive({ raw: raw.slice(0, rawStart) + text + raw.slice(rawEnd) })
      const nextLf = startLf + text.replace(/\r\n/g, '\n').length
      cursorRef.current = { tabId: activeTab.id, start: nextLf, end: nextLf }
      // 插入后把光标放到插入内容末尾，便于连续插入。
      window.requestAnimationFrame(() => {
        const element = rawRef.current
        if (!element) return
        element.focus()
        element.setSelectionRange(nextLf, nextLf)
      })
      return
    }
    const parsed = pretty ?? parseRequest(activeTab.raw)
    patchPretty({ body: `${parsed.body}${text}` })
  }

  const setHeader = (index: number, field: 0 | 1, value: string) => {
    const headers = (pretty ?? parseRequest(activeTab.raw)).headers.map((header, itemIndex) => {
      if (itemIndex !== index) return header
      return field === 0 ? [value, header[1]] as [string, string] : [header[0], value] as [string, string]
    })
    patchPretty({ headers })
  }

  const removeHeader = (index: number) => {
    const headers = (pretty ?? parseRequest(activeTab.raw)).headers.filter((_header, itemIndex) => itemIndex !== index)
    patchPretty({ headers })
  }

  const addHeader = () => {
    const headers = [...(pretty ?? parseRequest(activeTab.raw)).headers, ['', ''] as [string, string]]
    patchPretty({ headers })
  }

  const handleSend = async () => {
    if (sending) return
    if (!activeTab.raw.trim()) {
      setRequestError(t('webapi.repeaterEmpty'))
      return
    }
    setSending(true)
    setRequestError('')
    setResult(null)
    setRenderHtml(false)
    try {
      const rawBytes = new TextEncoder().encode(activeTab.raw)
      const target = activeTab.target.trim()
      const response = await sendWebApiRepeater(task.id, {
        target: target ? { url: target } : undefined,
        raw_base64: bytesToBase64(rawBytes),
        tab: activeTab.id,
        // 遮蔽只影响显示与导出；发送始终原文。
        mask: false,
      })
      setResult(normalizeResult(response))
      setSentIds((previous) => new Set(previous).add(activeTab.id))
    } catch (error) {
      if (error instanceof RepeaterAPIError && (error.httpStatus === 403 || error.httpStatus === 502) && error.body) {
        setResult(normalizeResult(error.body))
        setSentIds((previous) => new Set(previous).add(activeTab.id))
      } else {
        setRequestError(error instanceof Error ? error.message : String(error))
      }
    } finally {
      setSending(false)
    }
  }

  const onSendKey = (event: ReactKeyboardEvent<HTMLTextAreaElement>) => {
    if ((event.ctrlKey || event.metaKey) && event.key === 'Enter') {
      event.preventDefault()
      void handleSend()
    }
  }

  const responseHeaders = result?.response_headers ?? []
  const responseBytes = useMemo(() => {
    if (!result?.body_base64) return new Uint8Array()
    try {
      return base64ToBytes(result.body_base64)
    } catch {
      return new Uint8Array()
    }
  }, [result?.body_base64])
  const responseBody = useMemo(() => decodeUtf8(responseBytes), [responseBytes])
  const contentType = responseHeaders.find((header) => header.name.toLowerCase() === 'content-type')?.value || ''
  const isHtml = /text\/html|application\/xhtml/i.test(contentType)
  const prettyResponseBody = useMemo(() => formatResponseBody(responseBody, contentType), [responseBody, contentType])
  const statusLine = result?.http_status != null
    ? `HTTP/1.1 ${result.http_status} ${result.reason_phrase || ''}`.trim()
    : ''
  const rawResponseText = result?.http_status != null
    ? [statusLine, ...responseHeaders.map((header) => `${header.name}: ${header.value}`)].join('\r\n') + `\r\n\r\n${responseBody}`
    : ''

  const requestViewOptions: { key: RequestView; label: string }[] = [
    { key: 'raw', label: t('webapi.repeaterViewRaw') },
    { key: 'pretty', label: t('webapi.repeaterViewPretty') },
    { key: 'hex', label: t('webapi.repeaterViewHex') },
  ]
  const responseViewOptions: { key: ResponseView; label: string }[] = [
    { key: 'raw', label: t('webapi.repeaterViewRaw') },
    { key: 'pretty', label: t('webapi.repeaterViewBeautify') },
    { key: 'hex', label: t('webapi.repeaterViewHex') },
  ]

  return (
    <div className="repeater-root workspace-canvas flex min-h-0 min-w-0 flex-1 flex-col gap-2 overflow-hidden">
      <div className="repeater-tabbar flex shrink-0 items-center gap-1">
        <div role="tablist" aria-label={t('webapi.repeater')} className="repeater-tabscroll flex min-w-0 flex-1 items-center gap-1 overflow-x-auto">
        {state.tabs.map((tab, index) => {
          const summary = tabSummary(tab)
          const active = tab.id === state.activeId
          return (
            <div
              key={tab.id}
              ref={(node) => {
                if (node) tabRefs.current.set(tab.id, node)
                else tabRefs.current.delete(tab.id)
              }}
              role="tab"
              aria-selected={active}
              tabIndex={0}
              onClick={() => selectTab(tab.id)}
              onKeyDown={(event) => { if (event.key === 'Enter' || event.key === ' ') { event.preventDefault(); selectTab(tab.id) } }}
              className={cn(
                'repeater-tab group flex h-8 min-w-0 shrink-0 cursor-pointer items-center gap-1.5 rounded-md border px-2 text-[12px] transition-colors max-w-[240px]',
                active ? 'border-primary/40 bg-primary/10 text-primary' : 'border-border/60 bg-background text-muted-foreground hover:bg-muted/40 hover:text-foreground',
              )}
            >
              <span className={cn('font-mono text-[11px] tabular-nums', active ? 'text-primary' : 'text-muted-foreground')}>{index + 1}</span>
              <span className="font-mono text-[11px] font-semibold">{summary.method}</span>
              <span className="min-w-0 truncate" title={summary.host}>{summary.host || '—'}</span>
              <button
                type="button"
                aria-label={t('webapi.repeaterCloseTab')}
                title={t('webapi.repeaterCloseTab')}
                onClick={(event) => { event.stopPropagation(); void closeTab(tab.id) }}
                className="ml-0.5 flex h-4 w-4 shrink-0 items-center justify-center rounded text-muted-foreground hover:bg-muted/60 hover:text-foreground focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-primary/40"
              >
                <X className="h-3 w-3" />
              </button>
            </div>
          )
        })}
        </div>
        <button
          type="button"
          aria-label={t('webapi.repeaterNewTab')}
          title={t('webapi.repeaterNewTab')}
          onClick={addTab}
          className="flex h-8 w-8 shrink-0 items-center justify-center rounded-md border border-dashed border-border/70 text-muted-foreground transition-colors hover:bg-muted/40 hover:text-foreground focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-primary/40"
        >
          <Plus className="h-4 w-4" />
        </button>
      </div>

      <div className="repeater-body workspace-card flex min-h-0 min-w-0 flex-1 overflow-hidden">
        <section className="repeater-pane flex min-h-0 min-w-0 flex-1 flex-col overflow-hidden">
          <div className="repeater-request-toolbar flex shrink-0 flex-wrap items-center gap-2 border-b border-border/60 px-3 py-2">
            <span className="shrink-0 text-[12px] font-medium text-foreground">{t('webapi.repeaterRequest')}</span>
            <label className="repeater-target-field flex min-w-0 flex-1 items-center gap-1.5 max-[639px]:basis-full">
              <span className="shrink-0 text-[12px] text-muted-foreground">{t('webapi.repeaterTarget')}</span>
              <Input
                value={activeTab.target}
                onChange={(event) => updateActive({ target: event.target.value })}
                placeholder={t('webapi.repeaterTargetPlaceholder')}
                aria-label={t('webapi.repeaterTarget')}
                className="h-7 min-w-0 flex-1 font-mono text-[12px]"
              />
            </label>
            <Button
              type="button"
              size="sm"
              className="h-7 shrink-0 gap-1 px-2.5"
              disabled={sending || !activeTab.raw.trim()}
              onClick={() => void handleSend()}
            >
              {sending ? <Loader2 className="h-3.5 w-3.5 animate-spin" /> : <Send className="h-3.5 w-3.5" />}
              {sending ? t('webapi.repeaterSending') : t('webapi.repeaterSend')}
            </Button>
            <ViewToggle value={requestView} options={requestViewOptions} onChange={changeRequestView} label={t('webapi.repeaterRequest')} />
            <label className="flex shrink-0 select-none items-center gap-1.5 text-[12px] text-secondary-foreground" title={t('webapi.repeaterMaskHint')}>
              <Switch checked={masked} onCheckedChange={setMasked} className="scale-75" />
              <span>{t('webapi.repeaterMask')}</span>
            </label>
            <Button type="button" variant="outline" size="sm" className="h-7 shrink-0 gap-1 px-2 text-[12px]" onClick={() => setDecodeOpen(true)}>
              <Binary className="h-3.5 w-3.5" />
              {t('webapi.repeaterDecodeDecode')}
            </Button>
          </div>
          {masked && <div className="shrink-0 border-b border-border/40 bg-muted/20 px-3 py-1 text-[11px] text-muted-foreground">{t('webapi.repeaterMaskHint')}</div>}
          {requestError && (
            <div role="alert" className="shrink-0 border-b border-border/40 bg-destructive/5 px-3 py-1.5 text-[12px] leading-relaxed text-destructive">{requestError}</div>
          )}

          {requestView === 'raw' && (
            <Textarea
              ref={rawRef}
              value={displayRaw}
              readOnly={masked}
              onChange={(event) => {
                if (masked) return
                handleRawChange(event.target.value)
                rememberRawCursor(event.currentTarget)
              }}
              onSelect={(event) => { if (!masked) rememberRawCursor(event.currentTarget) }}
              onClick={(event) => { if (!masked) rememberRawCursor(event.currentTarget) }}
              onMouseUp={(event) => { if (!masked) rememberRawCursor(event.currentTarget) }}
              onKeyUp={(event) => { if (!masked) rememberRawCursor(event.currentTarget) }}
              onKeyDown={onSendKey}
              spellCheck={false}
              aria-label={t('webapi.repeaterRequest')}
              placeholder={t('webapi.repeaterEmpty')}
              className="repeater-raw min-h-0 flex-1 resize-none rounded-none border-0 bg-transparent px-3 py-2 focus-visible:ring-0"
            />
          )}

          {requestView === 'pretty' && (
            <div className="flex min-h-0 flex-1 flex-col overflow-auto p-3">
              <div className="flex shrink-0 flex-wrap items-center gap-2">
                <Input
                  value={(pretty ?? parseRequest(activeTab.raw)).method}
                  readOnly={masked}
                  onChange={(event) => patchPretty({ method: event.target.value })}
                  aria-label={t('webapi.method')}
                  className="h-7 w-[90px] font-mono text-[12px]"
                />
                <Input
                  value={(pretty ?? parseRequest(activeTab.raw)).target}
                  readOnly={masked}
                  onChange={(event) => patchPretty({ target: event.target.value })}
                  aria-label={t('webapi.repeaterPath')}
                  className="h-7 min-w-0 flex-1 font-mono text-[12px]"
                />
                <span className="shrink-0 font-mono text-[12px] text-muted-foreground">HTTP/1.1</span>
              </div>
              <div className="mt-3 shrink-0 overflow-x-auto">
                <table className="w-full border-collapse text-[12px]">
                  <thead>
                    <tr className="text-left text-muted-foreground">
                      <th className="w-[32%] py-1 pr-1 font-medium">{t('webapi.repeaterHeaderName')}</th>
                      <th className="py-1 pr-1 font-medium">{t('webapi.repeaterHeaderValue')}</th>
                      <th className="w-8 py-1" />
                    </tr>
                  </thead>
                  <tbody>
                    {(pretty ?? parseRequest(activeTab.raw)).headers.map(([name, value], index) => {
                      const sensitive = masked && SENSITIVE_HEADERS.has(name.toLowerCase())
                      return (
                        <tr key={`${index}-${name}`}>
                          <td className="py-0.5 pr-1">
                            <Input
                              value={name}
                              readOnly={masked}
                              onChange={(event) => setHeader(index, 0, event.target.value)}
                              className="h-7 font-mono text-[12px]"
                            />
                          </td>
                          <td className="py-0.5 pr-1">
                            <Input
                              value={sensitive ? MASK_TEXT : value}
                              readOnly={masked}
                              onChange={(event) => setHeader(index, 1, event.target.value)}
                              className="h-7 font-mono text-[12px]"
                            />
                          </td>
                          <td className="py-0.5">
                            <button
                              type="button"
                              aria-label={t('webapi.repeaterDeleteHeader')}
                              title={t('webapi.repeaterDeleteHeader')}
                              disabled={masked}
                              onClick={() => removeHeader(index)}
                              className="flex h-6 w-6 items-center justify-center rounded text-muted-foreground hover:bg-muted/40 hover:text-foreground focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-primary/40 disabled:opacity-40"
                            >
                              <X className="h-3.5 w-3.5" />
                            </button>
                          </td>
                        </tr>
                      )
                    })}
                  </tbody>
                </table>
                <Button type="button" variant="ghost" size="xs" className="mt-1 text-muted-foreground" onClick={addHeader} disabled={masked}>
                  <Plus className="h-3 w-3" />
                  {t('webapi.repeaterAddHeader')}
                </Button>
              </div>
              <div className="mt-3 flex min-h-0 flex-1 flex-col gap-1">
                <span className="text-[11px] text-muted-foreground">{t('webapi.repeaterBody')}</span>
                <Textarea
                  value={(pretty ?? parseRequest(activeTab.raw)).body}
                  readOnly={masked}
                  onChange={(event) => patchPretty({ body: event.target.value })}
                  onKeyDown={onSendKey}
                  spellCheck={false}
                  className="repeater-raw min-h-0 flex-1 resize-none"
                />
              </div>
            </div>
          )}

          {requestView === 'hex' && (
            <div className="flex min-h-0 flex-1 flex-col overflow-hidden">
              <div className="shrink-0 border-b border-border/40 px-3 py-1 text-[11px] text-muted-foreground">{t('webapi.repeaterHexReadonly')}</div>
              <pre className="repeater-hex m-0 min-h-0 flex-1 overflow-auto p-3">
                {hexDump(new TextEncoder().encode(displayRaw))}
              </pre>
            </div>
          )}
        </section>

        <div className="repeater-divider" aria-hidden="true" />

        <section className="repeater-pane flex min-h-0 min-w-0 flex-1 flex-col overflow-hidden">
          <div className="flex shrink-0 flex-wrap items-center gap-2 border-b border-border/60 px-3 py-2">
            <span className="shrink-0 text-[12px] font-medium text-foreground">{t('webapi.repeaterResponse')}</span>
            {result?.status === 'completed' && result.http_status != null && (
              <>
                <span className={cn('font-mono text-[12px] font-semibold tabular-nums', httpStatusTone(result.http_status))}>{result.http_status}</span>
                <span className="font-mono text-[11px] tabular-nums text-muted-foreground">{result.elapsed_ms} ms</span>
                <span className="font-mono text-[11px] tabular-nums text-muted-foreground">{result.response_bytes} B</span>
              </>
            )}
            {result?.destructive ? <span className="text-[12px] font-medium text-destructive">{t('webapi.repeaterDestructive')}</span> : null}
            {result?.egress_proxy ? <span className="text-[12px] text-muted-foreground">{t('webapi.repeaterViaProxy', { name: result.egress_proxy.name })}</span> : null}
            {(result?.status === 'completed') && <ViewToggle value={responseView} options={responseViewOptions} onChange={setResponseView} label={t('webapi.repeaterResponse')} />}
          </div>
          {result?.tls_warning ? (
            <div role="status" className="shrink-0 border-b border-border/60 bg-amber-500/5 px-3 py-1.5 text-[12px] leading-relaxed text-amber-600 dark:text-amber-400">
              {t('webapi.repeaterTlsWarning')}
            </div>
          ) : null}
          {result && result.status === 'completed' && result.capture_truncated ? (
            <div className="shrink-0 border-b border-border/60 bg-amber-500/5 px-3 py-1.5 text-[12px] text-amber-600 dark:text-amber-400">
              {t('webapi.repeaterCaptureTruncated', { bytes: result.response_bytes })}
            </div>
          ) : null}

          <div className="flex min-h-0 flex-1 flex-col overflow-hidden">
            {!result ? (
              <div className="flex flex-1 items-center justify-center px-4 text-center text-sm text-muted-foreground">{t('webapi.repeaterNoResponse')}</div>
            ) : result.status !== 'completed' ? (
              <div className="m-3 rounded-lg border border-destructive/30 bg-destructive/5 p-3 text-[12px] leading-relaxed">
                <p className="font-medium text-destructive">{repeaterStatusMessage(t, result.status)}</p>
                {result.reason ? <p className="mt-1 break-words text-muted-foreground">{result.reason}</p> : null}
              </div>
            ) : responseView === 'raw' ? (
              <pre className="repeater-raw m-0 min-h-0 flex-1 overflow-auto px-3 py-2">{rawResponseText}</pre>
            ) : responseView === 'hex' ? (
              <pre className="repeater-hex m-0 min-h-0 flex-1 overflow-auto p-3">{hexDump(responseBytes)}</pre>
            ) : (
              <div className="flex min-h-0 flex-1 flex-col overflow-auto p-3">
                {statusLine && <div className={cn('shrink-0 font-mono text-[12px] font-semibold', result.http_status != null ? httpStatusTone(result.http_status) : '')}>{statusLine}</div>}
                <div className="mt-2 shrink-0 overflow-x-auto">
                  <table className="w-full border-collapse text-[12px]">
                    <tbody>
                      {responseHeaders.map((header, index) => (
                        <tr key={`${index}-${header.name}`}>
                          <td className="w-[32%] border-b border-border/40 py-0.5 pr-2 align-top font-mono text-muted-foreground">{header.name}</td>
                          <td className="break-all border-b border-border/40 py-0.5 font-mono">{header.value}</td>
                        </tr>
                      ))}
                    </tbody>
                  </table>
                </div>
                {isHtml && (
                  <div className="mt-2 flex shrink-0 items-center gap-2">
                    <Button type="button" variant="ghost" size="xs" className="text-muted-foreground" onClick={() => setRenderHtml((value) => !value)}>
                      {renderHtml ? t('webapi.repeaterStopRender') : t('webapi.repeaterRender')}
                    </Button>
                  </div>
                )}
                {renderHtml && isHtml ? (
                  <iframe title={t('webapi.repeaterResponse')} sandbox="" srcDoc={responseBody} className="mt-2 min-h-[240px] w-full flex-1 rounded-md border border-border/60 bg-white" />
                ) : (
                  <pre className="repeater-raw m-0 mt-2 shrink-0 whitespace-pre-wrap break-words text-[12px]">{prettyResponseBody}</pre>
                )}
              </div>
            )}
          </div>
        </section>
      </div>

      <Sheet open={decodeOpen} onOpenChange={setDecodeOpen}>
        <SheetContent
          side="right"
          closeLabel={t('webapi.close')}
          aria-describedby={undefined}
          className="flex w-[min(480px,100vw)] max-w-none flex-col gap-0 p-0 sm:max-w-none"
        >
          <DialogHeaderRow icon={<Binary className="h-4 w-4" />} title={t('webapi.repeaterDecode')} />
          <div className="min-h-0 flex-1 overflow-y-auto px-5 py-4">
            <DecodePanel onInsert={insertDecoded} />
          </div>
        </SheetContent>
      </Sheet>
    </div>
  )
}
