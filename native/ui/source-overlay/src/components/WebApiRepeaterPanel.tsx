import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import type {
  CSSProperties,
  KeyboardEvent as ReactKeyboardEvent,
  PointerEvent as ReactPointerEvent,
  ReactNode,
  TextareaHTMLAttributes,
} from 'react'
import { useTranslation } from 'react-i18next'
import { Binary, Copy, Info, Loader2, Plus, Send, X } from 'lucide-react'
import type { TrafficFlow } from '@cyber/aop'
import {
  Button,
  Input,
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
  Sheet,
  SheetContent,
  Switch,
  Textarea,
  Tooltip,
  TooltipContent,
  TooltipTrigger,
  useConfirm,
} from '@cyber/ui'
import { cn } from '@cyber/theme'
import { DialogHeaderRow } from './ui-dialog'
import {
  getWebApiEvidence,
  RepeaterAPIError,
  sendWebApiRepeater,
  type WebApiEvidence,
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
import {
  base64ToBytes,
  bytesToBase64,
  decodeBytes,
  decodeRequestBytes,
  encodeRequestText,
  normalizeNewlines,
  resolveResponseEncoding,
  RESPONSE_ENCODINGS,
  RESPONSE_ENCODING_NAME,
  REQUEST_ENCODINGS,
  type RequestEncoding,
  type ResponseEncoding,
} from '../lib/repeaterEncoding'
import { formatShortDateTime } from '../lib/time'
import { useScopedSelectAll } from '../hooks/useScopedSelectAll'
import { decodeEvidenceFlow } from './WebApiEvidenceReference'
import './WebApiRepeaterPanel.css'

// 遮蔽只替换这四类敏感头的值；发送始终用原文（native/REPEATER.md §2）。
const SENSITIVE_HEADERS = new Set(['authorization', 'cookie', 'set-cookie', 'proxy-authorization'])
const MASK_TEXT = '••••'

const SPLIT_STORAGE_KEY = 'wscyber.repeater.split'
const SPLIT_MIN = 20
const SPLIT_MAX = 80
const SPLIT_DEFAULT = 50

interface ParsedRequest {
  method: string
  target: string
  version: string
  headers: [string, string][]
  body: string
}

type RequestView = 'raw' | 'pretty' | 'hex'
type ResponseView = 'raw' | 'pretty' | 'render' | 'hex'

/** 最近一次发送结果：内存按 taskId+tabId 缓存完整结果，切视图/切任务回来直接用。 */
interface CachedResult {
  result: WebApiRepeaterResult
  fromEvidence: boolean
  /** 发送时间（重建自证据时用草稿里的时间，缺省用证据完成时间）。 */
  at: string
}

const RESULT_CACHE = new Map<string, CachedResult>()

function resultKey(taskId: string, tabId: string): string {
  return `${taskId}::${tabId}`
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

function contentTypeOf(headers: [string, string][]): string {
  return headers.find(([name]) => name.toLowerCase() === 'content-type')?.[1] || ''
}

/** 正文确实是可解析 JSON（与 formatResponseBody 的 JSON 判定一致）时才着色。 */
function isJsonBody(body: string, contentType: string): boolean {
  const trimmed = body.trim()
  if (!(/json/i.test(contentType) || trimmed.startsWith('{') || trimmed.startsWith('['))) return false
  try {
    JSON.parse(trimmed)
    return true
  } catch {
    return false
  }
}

/** 请求“美化”文本：请求行与头部保持原文逐行，只把正文交给 formatResponseBody。 */
function buildRequestPretty(raw: string): string {
  const normalized = normalizeNewlines(raw)
  const split = normalized.indexOf('\n\n')
  const head = split >= 0 ? normalized.slice(0, split) : normalized
  const body = split >= 0 ? normalized.slice(split + 2) : ''
  return `${head}\n\n${formatResponseBody(body, contentTypeOf(parseRequest(raw).headers))}`
}

const JSON_KEY_CLASS = 'text-sky-700 dark:text-sky-300'
const JSON_STRING_CLASS = 'text-emerald-700 dark:text-emerald-300'

/** 轻量 JSON 逐行着色：键名与字符串值各一色；简单正则，无依赖。 */
function highlightJsonLine(line: string, keyPrefix: string): ReactNode[] {
  const nodes: ReactNode[] = []
  const token = /"(?:\\.|[^"\\])*"/g
  let last = 0
  let index = 0
  let match: RegExpExecArray | null
  while ((match = token.exec(line)) !== null) {
    if (match.index > last) nodes.push(line.slice(last, match.index))
    const rest = line.slice(match.index + match[0].length)
    const isKey = /^\s*:/.test(rest)
    nodes.push(
      <span key={`${keyPrefix}-${index}`} className={isKey ? JSON_KEY_CLASS : JSON_STRING_CLASS}>{match[0]}</span>,
    )
    index += 1
    last = match.index + match[0].length
  }
  if (last < line.length) nodes.push(line.slice(last))
  return nodes
}

function decodeBase64Text(value: string): string {
  return decodeBytes(base64ToBytes(value.trim()), 'utf-8')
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
  return decodeBytes(bytes, 'utf-8')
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

/** 用证据详情重建响应展示：能从 Flow/元数据得到的字段；elapsed 取不到置 0 并由调用方不显示。 */
function resultFromEvidence(metadata: WebApiEvidence, flow: TrafficFlow): WebApiRepeaterResult {
  const response = flow.response
  const body = response?.body ?? new Uint8Array()
  return {
    evidence_id: metadata.evidence_id,
    status: metadata.status || 'unknown',
    reason: metadata.reason || '',
    sent: metadata.sent,
    http_status: response?.statusCode ?? null,
    reason_phrase: response?.reasonPhrase || '',
    elapsed_ms: 0,
    request_bytes: 0,
    request_body_bytes: 0,
    response_bytes: body.length,
    capture_truncated: metadata.capture_truncated,
    response_headers: response ? response.headers.map((header) => ({ name: header.name, value: header.value })) : [],
    body_base64: bytesToBase64(body),
    tls_warning: metadata.tls_warning ?? null,
    egress_proxy: metadata.egress_proxy ?? null,
    destructive: false,
    destructive_reason: '',
    content_length_recomputed: false,
    tab: '',
    source: 'repeater',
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

interface ViewOption<T extends string> {
  key: T
  label: string
  title?: string
  disabled?: boolean
}

function ViewToggle<T extends string>({ value, options, onChange, label }: {
  value: T
  options: ViewOption<T>[]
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
          aria-disabled={option.disabled || undefined}
          title={option.title}
          onClick={() => { if (!option.disabled) onChange(option.key) }}
          className={cn(
            VIEW_BUTTON,
            value === option.key ? 'bg-primary/10 font-medium text-primary' : 'text-muted-foreground hover:bg-muted/40 hover:text-foreground',
            option.disabled && 'cursor-not-allowed opacity-40 hover:bg-transparent',
          )}
        >
          {option.label}
        </button>
      ))}
    </div>
  )
}

const LINE_HEIGHT = 18

/** 可编辑 textarea + 左侧行号栏：同字体/行高，随 textarea scrollTop 同步，横向滚动不影响行号。 */
function LineNumberedTextarea({
  value,
  textareaRef,
  className,
  onScroll,
  ...rest
}: {
  value: string
  textareaRef?: (node: HTMLTextAreaElement | null) => void
} & Omit<TextareaHTMLAttributes<HTMLTextAreaElement>, 'value'>) {
  const [scrollTop, setScrollTop] = useState(0)
  const lineCount = useMemo(() => value.split('\n').length, [value])
  const digits = Math.max(2, String(lineCount).length)
  return (
    <div className="repeater-editor flex min-h-0 min-w-0 flex-1 overflow-hidden">
      <div
        aria-hidden
        className="repeater-gutter shrink-0 select-none overflow-hidden border-r border-border/40 bg-muted/20 py-2 pl-3 pr-2 text-right"
      >
        <div style={{ transform: `translateY(${-scrollTop}px)` }}>
          {Array.from({ length: lineCount }, (_, index) => (
            <div
              key={index}
              style={{ width: `${digits}ch`, height: LINE_HEIGHT, lineHeight: `${LINE_HEIGHT}px` }}
              className="text-[10.5px] tabular-nums text-muted-foreground opacity-65"
            >
              {index + 1}
            </div>
          ))}
        </div>
      </div>
      <Textarea
        ref={textareaRef}
        value={value}
        wrap="off"
        onScroll={(event) => {
          setScrollTop(event.currentTarget.scrollTop)
          onScroll?.(event)
        }}
        className={cn('repeater-raw min-h-0 flex-1 resize-none rounded-none border-0 bg-transparent px-3 py-2 focus-visible:ring-0', className)}
        {...rest}
      />
    </div>
  )
}

/** 只读行号文本：每行一个 flex 行，长行自动换行时行号只标逻辑行首。 */
function NumberedRows({ lines, numWidth, render }: {
  lines: string[]
  numWidth: string
  render?: (line: string, index: number) => ReactNode
}) {
  return (
    <>
      {lines.map((line, index) => (
        <div key={index} className="flex items-baseline whitespace-pre-wrap break-normal [overflow-wrap:anywhere]">
          <span
            aria-hidden
            style={{ width: numWidth, marginRight: '1ch' }}
            className="shrink-0 select-none whitespace-nowrap text-[10.5px] tabular-nums text-muted-foreground opacity-65"
          >
            {index + 1}
          </span>
          <span className="min-w-0">{render ? render(line, index) : (line || ' ')}</span>
        </div>
      ))}
    </>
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

function clampSplit(value: number): number {
  return Math.min(SPLIT_MAX, Math.max(SPLIT_MIN, value))
}

function readStoredSplit(): number {
  try {
    const raw = window.localStorage.getItem(SPLIT_STORAGE_KEY)
    const value = raw === null ? Number.NaN : Number(raw)
    if (Number.isFinite(value)) return clampSplit(value)
  } catch { /* 无 localStorage：默认 */ }
  return SPLIT_DEFAULT
}

/** 仅 HTML 响应可渲染：Content-Type 含 html，或正文以 < 开头且含 html/body/doctype。 */
function isRenderableHtml(contentType: string, body: string): boolean {
  if (/html/i.test(contentType)) return true
  const trimmed = body.trim()
  if (!trimmed.startsWith('<')) return false
  return /<html|<body|<!doctype/i.test(trimmed)
}

function renderDocument(body: string): string {
  const meta = '<meta charset="utf-8">'
  if (/<head[^>]*>/i.test(body)) return body.replace(/<head[^>]*>/i, (match) => match + meta)
  if (/<html[^>]*>/i.test(body)) return body.replace(/<html[^>]*>/i, (match) => `${match}<head>${meta}</head>`)
  return `<!doctype html><html><head>${meta}</head><body>${body}</body></html>`
}

interface Props {
  task: WebApiTask
}

/**
 * 工作区「重放」：多标签 RAW/格式化/HEX 编辑 + 发送 + 响应查看 + 解码区。
 * 标签草稿按任务持久化（localStorage）；最近一次响应按 task+tab 存内存，刷新后按证据 id 重建。
 */
export default function WebApiRepeaterPanel({ task }: Props) {
  const { t } = useTranslation('chat')
  const confirm = useConfirm()
  const [state, setState] = useState<RepeaterState>(() => readRepeaterState(task.id))
  const [sentIds, setSentIds] = useState<Set<string>>(() => new Set())
  const [requestView, setRequestView] = useState<RequestView>('raw')
  const [responseView, setResponseView] = useState<ResponseView>('pretty')
  // 请求“美化”是整段可编辑 HTTP 文本；编辑直接回写 RAW（不再二次格式化）。
  const [prettyDraft, setPrettyDraft] = useState('')
  const [masked, setMasked] = useState(false)
  const [sending, setSending] = useState(false)
  const [result, setResult] = useState<WebApiRepeaterResult | null>(null)
  const [resultInfo, setResultInfo] = useState<{ fromEvidence: boolean; at: string } | null>(null)
  const [restoring, setRestoring] = useState(false)
  const [requestError, setRequestError] = useState('')
  const [responseEncoding, setResponseEncoding] = useState<ResponseEncoding>('auto')
  const [decodeOpen, setDecodeOpen] = useState(false)
  const [split, setSplit] = useState<number>(() => readStoredSplit())
  const [stacked, setStacked] = useState(false)
  // RAW 光标位置（textarea 显示坐标为 LF 归一化后的位置）；解码结果插入时使用。
  const rawRef = useRef<HTMLTextAreaElement | null>(null)
  const cursorRef = useRef<{ tabId: string; start: number; end: number } | null>(null)
  const tabRefs = useRef<Map<string, HTMLDivElement>>(new Map())
  const restoreSeq = useRef(0)
  const rootRef = useRef<HTMLDivElement | null>(null)
  const panesRef = useRef<HTMLDivElement | null>(null)
  const responseRawScope = useScopedSelectAll()
  const responsePrettyScope = useScopedSelectAll()
  const responseHexScope = useScopedSelectAll()
  const requestHexScope = useScopedSelectAll()

  useEffect(() => {
    writeRepeaterState(task.id, state)
  }, [task.id, state])

  // 切换/新建标签后把激活标签滚入标签栏可见区。
  useEffect(() => {
    const node = tabRefs.current.get(state.activeId)
    if (node) node.scrollIntoView({ block: 'nearest', inline: 'nearest' })
  }, [state.activeId, state.tabs.length])

  // 容器宽度 < 760 时上下堆叠，分隔条不参与拖动。
  useEffect(() => {
    const node = rootRef.current
    if (!node) return
    const update = () => setStacked(node.clientWidth < 760)
    update()
    const observer = new ResizeObserver(update)
    observer.observe(node)
    return () => observer.disconnect()
  }, [])

  useEffect(() => {
    const handler = (event: Event) => {
      const detail = (event as CustomEvent<{ taskId?: string }>).detail
      if (detail?.taskId && detail.taskId !== task.id) return
      const next = readRepeaterState(task.id)
      // “发送到重放”会带来新请求：丢掉该标签的旧响应，避免张冠李戴。
      RESULT_CACHE.delete(resultKey(task.id, next.activeId))
      setState(next)
      setResult(null)
      setResultInfo(null)
      setRequestView('raw')
    }
    window.addEventListener(REPEATER_CHANGED_EVENT, handler)
    return () => window.removeEventListener(REPEATER_CHANGED_EVENT, handler)
  }, [task.id])

  const activeTab = state.tabs.find((tab) => tab.id === state.activeId) ?? state.tabs[0]
  const displayRaw = masked ? maskRawText(activeTab.raw) : activeTab.raw
  const requestEncoding = activeTab.encoding ?? 'utf-8'

  const updateActive = useCallback((patch: Partial<RepeaterTab>) => {
    setState((previous) => ({
      ...previous,
      tabs: previous.tabs.map((tab) => (tab.id === previous.activeId ? { ...tab, ...patch } : tab)),
    }))
  }, [])

  // 激活标签变化/或它的证据 id 变化时，恢复响应：先内存缓存，刷新后按证据重建。
  const activeEvidenceId = activeTab.last_evidence_id
  const activeSentAt = activeTab.last_sent_at
  useEffect(() => {
    setResponseEncoding('auto')
    const key = resultKey(task.id, activeTab.id)
    const cached = RESULT_CACHE.get(key)
    if (cached) {
      setResult(cached.result)
      setResultInfo({ fromEvidence: cached.fromEvidence, at: cached.at })
      setRestoring(false)
      return
    }
    setResult(null)
    setResultInfo(null)
    if (!activeEvidenceId) {
      setRestoring(false)
      return
    }
    const seq = ++restoreSeq.current
    setRestoring(true)
    getWebApiEvidence(task.id, activeEvidenceId)
      .then((detail) => {
        if (seq !== restoreSeq.current) return
        const flow = decodeEvidenceFlow(detail)
        const rebuilt = resultFromEvidence(detail.metadata, flow)
        const at = activeSentAt || detail.metadata.completed_at || detail.metadata.created_at || ''
        RESULT_CACHE.set(key, { result: rebuilt, fromEvidence: true, at })
        setResult(rebuilt)
        setResultInfo({ fromEvidence: true, at })
      })
      .catch(() => {
        if (seq !== restoreSeq.current) return
        // 证据已不存在（任务被删等）：静默清空标签绑定。
        updateActive({ last_evidence_id: undefined, last_sent_at: undefined })
      })
      .finally(() => {
        if (seq === restoreSeq.current) setRestoring(false)
      })
  }, [task.id, activeTab.id, activeEvidenceId, activeSentAt, updateActive])

  const selectTab = (id: string) => {
    if (id === state.activeId) return
    setState((previous) => ({ ...previous, activeId: id }))
    setRequestView('raw')
  }

  const addTab = () => {
    const tab = newRepeaterTab()
    setState((previous) => ({ tabs: [...previous.tabs, tab], activeId: tab.id }))
    setRequestView('raw')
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
    RESULT_CACHE.delete(resultKey(task.id, id))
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
  }

  const changeRequestView = (next: RequestView) => {
    if (next === 'pretty') setPrettyDraft(buildRequestPretty(activeTab.raw))
    setRequestView(next)
  }

  const handleRawChange = (raw: string) => {
    const target = activeTab.target.trim() ? activeTab.target : inferOrigin(raw)
    updateActive({ raw, target, dirty: true })
  }

  /** 美化视图编辑：整段文本原样回写 RAW，发送时由后端重算 Content-Length。 */
  const handlePrettyChange = (text: string) => {
    setPrettyDraft(text)
    updateActive({ raw: text, dirty: true })
  }

  const changeRequestEncoding = (next: RequestEncoding) => {
    let nextRaw = activeTab.raw
    // 未改动且有原始字节：按新编码重新解码到编辑区（发送未改动仍用原始字节）。
    if (!activeTab.dirty && activeTab.raw_base64) {
      try {
        nextRaw = decodeRequestBytes(base64ToBytes(activeTab.raw_base64), next)
      } catch { /* 原始字节损坏时保持现文本 */ }
    }
    updateActive({ encoding: next, raw: nextRaw })
    if (requestView === 'pretty') setPrettyDraft(buildRequestPretty(nextRaw))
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
      updateActive({ raw: raw.slice(0, rawStart) + text + raw.slice(rawEnd), dirty: true })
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
    const next = prettyDraft + text
    handlePrettyChange(next)
  }

  const handleSend = async () => {
    if (sending) return
    if (!activeTab.raw.trim()) {
      setRequestError(t('webapi.repeaterEmpty'))
      return
    }
    // 未改动且有原始字节：逐字节发送原件；否则按所选编码重编码。
    let rawBase64 = ''
    if (!activeTab.dirty && activeTab.raw_base64) {
      rawBase64 = activeTab.raw_base64
    } else {
      const encoded = encodeRequestText(activeTab.raw, requestEncoding)
      if ('failure' in encoded) {
        setRequestError(t('webapi.repeaterEncodeUnsupported', {
          pos: encoded.failure.pos,
          ch: encoded.failure.ch,
          enc: requestEncoding === 'gbk' ? 'GBK' : 'UTF-8',
        }))
        return
      }
      rawBase64 = bytesToBase64(encoded.bytes)
    }
    setSending(true)
    setRequestError('')
    setResult(null)
    setResultInfo(null)
    setResponseEncoding('auto')
    const key = resultKey(task.id, activeTab.id)
    RESULT_CACHE.delete(key)
    try {
      const target = activeTab.target.trim()
      const response = await sendWebApiRepeater(task.id, {
        target: target ? { url: target } : undefined,
        raw_base64: rawBase64,
        tab: activeTab.id,
        // 遮蔽只影响显示与导出；发送始终原文。
        mask: false,
      })
      applySendResult(normalizeResult(response), key)
    } catch (error) {
      if (error instanceof RepeaterAPIError && (error.httpStatus === 403 || error.httpStatus === 502) && error.body) {
        applySendResult(normalizeResult(error.body), key)
      } else {
        setRequestError(error instanceof Error ? error.message : String(error))
      }
    } finally {
      setSending(false)
    }
  }

  const applySendResult = (next: WebApiRepeaterResult, key: string) => {
    const at = new Date().toISOString()
    setResult(next)
    setResultInfo({ fromEvidence: false, at })
    setSentIds((previous) => new Set(previous).add(activeTab.id))
    if (next.evidence_id) {
      RESULT_CACHE.set(key, { result: next, fromEvidence: false, at })
      updateActive({ last_evidence_id: next.evidence_id, last_sent_at: at })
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
  const contentType = responseHeaders.find((header) => header.name.toLowerCase() === 'content-type')?.value || ''
  const resolvedEncoding = useMemo(
    () => resolveResponseEncoding(responseEncoding, responseBytes, contentType),
    [responseEncoding, responseBytes, contentType],
  )
  const responseBody = useMemo(() => decodeBytes(responseBytes, resolvedEncoding), [responseBytes, resolvedEncoding])
  const canRender = useMemo(() => isRenderableHtml(contentType, responseBody), [contentType, responseBody])
  const prettyResponseBody = useMemo(() => formatResponseBody(responseBody, contentType), [responseBody, contentType])
  const prettyBodyIsJson = useMemo(() => isJsonBody(responseBody, contentType), [responseBody, contentType])
  const statusLine = result?.http_status != null
    ? `HTTP/1.1 ${result.http_status} ${result.reason_phrase || ''}`.trim()
    : ''
  const rawResponseText = result?.http_status != null
    ? [statusLine, ...responseHeaders.map((header) => `${header.name}: ${header.value}`)].join('\r\n') + `\r\n\r\n${responseBody}`
    : ''
  const rawResponseLines = useMemo(() => normalizeNewlines(rawResponseText).split('\n'), [rawResponseText])
  const prettyResponseLines = prettyResponseBody.split('\n')
  const renderDoc = useMemo(() => renderDocument(responseBody), [responseBody])

  // 响应视图为“渲染”但新响应不是 HTML 时退回美化。
  useEffect(() => {
    if (responseView === 'render' && !canRender) setResponseView('pretty')
  }, [responseView, canRender])

  // 响应标题行的紧凑 meta（完整文本放 title）；证书警告/截断提示在正文区顶部。
  const responseMeta = result?.status === 'completed' && result.http_status != null
    ? [
      result.reason_phrase || '',
      resultInfo?.fromEvidence ? '' : `${result.elapsed_ms} ms`,
      `${result.response_bytes} B`,
      result.egress_proxy ? t('webapi.repeaterViaProxy', { name: result.egress_proxy.name }) : '',
      result.destructive ? t('webapi.repeaterDestructive') : '',
    ].filter(Boolean).join(' · ')
    : ''

  const requestHint = requestView === 'pretty'
    ? t('webapi.repeaterPrettyNote')
    : requestView === 'hex'
      ? t('webapi.repeaterHexReadonly')
      : ''

  const requestViewOptions: ViewOption<RequestView>[] = [
    { key: 'raw', label: t('webapi.repeaterViewRaw') },
    { key: 'pretty', label: t('webapi.repeaterViewPretty'), title: t('webapi.repeaterPrettyNote') },
    { key: 'hex', label: t('webapi.repeaterViewHex'), title: t('webapi.repeaterHexReadonly') },
  ]
  const responseViewOptions: ViewOption<ResponseView>[] = [
    { key: 'raw', label: t('webapi.repeaterViewRaw') },
    { key: 'pretty', label: t('webapi.repeaterViewPretty') },
    {
      key: 'render',
      label: t('webapi.repeaterRender'),
      disabled: !canRender,
      title: canRender ? undefined : t('webapi.repeaterRenderOnlyHtml'),
    },
    { key: 'hex', label: t('webapi.repeaterViewHex') },
  ]

  const persistSplit = (value: number) => {
    const clamped = clampSplit(value)
    setSplit(clamped)
    try { window.localStorage.setItem(SPLIT_STORAGE_KEY, String(clamped)) } catch { /* 忽略 */ }
  }

  const startDividerDrag = (event: ReactPointerEvent<HTMLDivElement>) => {
    if (stacked || event.button !== 0) return
    const panes = panesRef.current
    if (!panes || panes.clientWidth === 0) return
    // 不 preventDefault：保留双击恢复 50%。
    event.stopPropagation()
    const handle = event.currentTarget
    const startX = event.clientX
    const startSplit = split
    const width = panes.clientWidth
    const previousCursor = document.body.style.cursor
    const previousUserSelect = document.body.style.userSelect
    document.body.style.cursor = 'col-resize'
    document.body.style.userSelect = 'none'
    handle.dataset.dragging = 'true'
    try { handle.setPointerCapture(event.pointerId) } catch { /* 不支持捕获时仍可拖 */ }
    let latest = startSplit
    let frame = 0

    const flush = () => {
      frame = 0
      setSplit(latest)
    }
    const onPointerMove = (moveEvent: PointerEvent) => {
      latest = clampSplit(startSplit + ((moveEvent.clientX - startX) / width) * 100)
      if (!frame) frame = window.requestAnimationFrame(flush)
    }
    const finish = () => {
      handle.removeEventListener('pointermove', onPointerMove)
      handle.removeEventListener('pointerup', finish)
      handle.removeEventListener('pointercancel', finish)
      if (frame) { window.cancelAnimationFrame(frame); frame = 0 }
      delete handle.dataset.dragging
      document.body.style.cursor = previousCursor
      document.body.style.userSelect = previousUserSelect
      persistSplit(latest)
    }
    handle.addEventListener('pointermove', onPointerMove)
    handle.addEventListener('pointerup', finish)
    handle.addEventListener('pointercancel', finish)
  }

  const onDividerKeyDown = (event: ReactKeyboardEvent<HTMLDivElement>) => {
    if (event.key !== 'ArrowLeft' && event.key !== 'ArrowRight') return
    event.preventDefault()
    persistSplit(split + (event.key === 'ArrowLeft' ? -2 : 2))
  }

  const prettyRowCount = (statusLine ? 1 : 0) + responseHeaders.length + 1 + prettyResponseLines.length
  const rawNumWidth = `${Math.max(2, String(rawResponseLines.length).length)}ch`
  const prettyNumWidth = `${Math.max(2, String(prettyRowCount).length)}ch`
  const responseScopeTabIndex = 0

  return (
    <div ref={rootRef} className="repeater-root workspace-canvas flex min-h-0 min-w-0 flex-1 flex-col gap-2 overflow-hidden">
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

      <div className="repeater-body workspace-card flex min-h-0 min-w-0 flex-1 flex-col overflow-hidden">
        {/* 顶部共享工具条：横跨左右两栏。 */}
        <div className="repeater-toolbar flex shrink-0 flex-wrap items-center gap-2 border-b border-border/60 px-3 py-1.5">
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
          <Input
            value={activeTab.target}
            onChange={(event) => updateActive({ target: event.target.value })}
            placeholder={t('webapi.repeaterTargetPlaceholder')}
            aria-label={t('webapi.repeaterTarget')}
            className="repeater-target-field h-7 min-w-0 flex-1 font-mono text-[12px]"
          />
          <div className="repeater-toolbar-tools flex shrink-0 items-center gap-2">
            <Button type="button" variant="outline" size="sm" className="h-7 shrink-0 gap-1 px-2 text-[12px]" onClick={() => setDecodeOpen(true)}>
              <Binary className="h-3.5 w-3.5" />
              {t('webapi.repeaterDecodeDecode')}
            </Button>
            <label className="flex shrink-0 select-none items-center gap-1.5 text-[12px] text-secondary-foreground" title={t('webapi.repeaterMaskHint')}>
              <Switch checked={masked} onCheckedChange={setMasked} className="scale-75" />
              <span>{t('webapi.repeaterMask')}</span>
            </label>
          </div>
        </div>

        <div
          ref={panesRef}
          className="repeater-panes flex min-h-0 min-w-0 flex-1 overflow-hidden"
          style={{ '--repeater-split': `${split}%` } as CSSProperties}
        >
          <section className="repeater-pane repeater-pane-left flex min-h-0 min-w-0 flex-col overflow-hidden">
            <div className="flex h-9 shrink-0 items-center justify-between gap-2 border-b border-border/60 px-3">
              <div className="flex min-w-0 items-center gap-2">
                <span className="shrink-0 text-[12px] font-medium text-foreground">{t('webapi.repeaterRequest')}</span>
                <Select value={requestEncoding} onValueChange={(value) => changeRequestEncoding(value as RequestEncoding)}>
                  <SelectTrigger aria-label={t('webapi.repeaterEncoding')} className="h-6 w-[96px] shrink-0 px-2 text-[11px]">
                    <SelectValue />
                  </SelectTrigger>
                  <SelectContent>
                    {REQUEST_ENCODINGS.map((encoding) => (
                      <SelectItem key={encoding} value={encoding}>{RESPONSE_ENCODING_NAME[encoding]}</SelectItem>
                    ))}
                  </SelectContent>
                </Select>
              </div>
              <div className="flex min-w-0 items-center gap-1.5">
                {requestHint && (
                  <Tooltip>
                    <TooltipTrigger asChild>
                      <button
                        type="button"
                        aria-label={requestHint}
                        className="flex h-5 w-5 shrink-0 items-center justify-center rounded text-muted-foreground/70 transition-colors hover:text-foreground focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-primary/40"
                      >
                        <Info className="h-3 w-3" />
                      </button>
                    </TooltipTrigger>
                    <TooltipContent className="max-w-[300px] whitespace-normal text-left leading-relaxed">{requestHint}</TooltipContent>
                  </Tooltip>
                )}
                <ViewToggle value={requestView} options={requestViewOptions} onChange={changeRequestView} label={t('webapi.repeaterRequest')} />
              </div>
            </div>
            {requestError && (
              <div role="alert" className="shrink-0 border-b border-border/40 bg-destructive/5 px-3 py-1.5 text-[12px] leading-relaxed text-destructive">{requestError}</div>
            )}

          {requestView === 'raw' && (
            <LineNumberedTextarea
              textareaRef={(node) => { rawRef.current = node }}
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
            />
          )}

          {requestView === 'pretty' && (
            <LineNumberedTextarea
              value={masked ? maskRawText(prettyDraft) : prettyDraft}
              readOnly={masked}
              onChange={(event) => { if (!masked) handlePrettyChange(event.target.value) }}
              onKeyDown={onSendKey}
              spellCheck={false}
              aria-label={t('webapi.repeaterRequest')}
              placeholder={t('webapi.repeaterEmpty')}
            />
          )}

          {requestView === 'hex' && (
            <div
              ref={requestHexScope.ref}
              tabIndex={requestHexScope.tabIndex}
              onMouseEnter={requestHexScope.onMouseEnter}
              onMouseLeave={requestHexScope.onMouseLeave}
              className={cn('repeater-hex m-0 min-h-0 flex-1 overflow-auto p-3', requestHexScope.className)}
            >
              {hexDump(new TextEncoder().encode(displayRaw))}
            </div>
          )}
        </section>

        <div
          role="separator"
          aria-orientation="vertical"
          aria-label={t('webapi.repeaterSplit')}
          aria-valuemin={SPLIT_MIN}
          aria-valuemax={SPLIT_MAX}
          aria-valuenow={Math.round(split)}
          tabIndex={stacked ? -1 : 0}
          title={stacked ? undefined : t('webapi.repeaterSplit')}
          onPointerDown={startDividerDrag}
          onDoubleClick={() => { if (!stacked) persistSplit(SPLIT_DEFAULT) }}
          onKeyDown={onDividerKeyDown}
          className={cn('repeater-divider group', stacked && 'repeater-divider-stacked')}
        >
          <span className="repeater-divider-line" aria-hidden />
        </div>

        <section className="repeater-pane flex min-h-0 min-w-0 flex-1 flex-col overflow-hidden">
          <div className="flex h-9 shrink-0 items-center gap-2 border-b border-border/60 px-3">
            <span className="shrink-0 text-[12px] font-medium text-foreground">{t('webapi.repeaterResponse')}</span>
            {result?.status === 'completed' && result.http_status != null && (
              <span className={cn('shrink-0 font-mono text-[12px] font-semibold tabular-nums', httpStatusTone(result.http_status))}>{result.http_status}</span>
            )}
            {result?.status === 'completed' && (
              <>
                <Select value={responseEncoding} onValueChange={(value) => setResponseEncoding(value as ResponseEncoding)}>
                  <SelectTrigger
                    aria-label={t('webapi.repeaterEncoding')}
                    title={responseEncoding === 'auto'
                      ? t('webapi.repeaterEncodingAutoResolved', { name: RESPONSE_ENCODING_NAME[resolvedEncoding] })
                      : RESPONSE_ENCODING_NAME[resolvedEncoding]}
                    className="h-6 w-[96px] shrink-0 px-2 text-[11px]"
                  >
                    <SelectValue />
                  </SelectTrigger>
                  <SelectContent>
                    {RESPONSE_ENCODINGS.map((encoding) => (
                      <SelectItem key={encoding} value={encoding}>
                        {encoding === 'auto' ? t('webapi.repeaterEncodingAuto') : RESPONSE_ENCODING_NAME[encoding]}
                      </SelectItem>
                    ))}
                  </SelectContent>
                </Select>
                {responseEncoding === 'auto' && (
                  <span className="repeater-auto-encoding shrink-0 text-[11px] text-muted-foreground">
                    {t('webapi.repeaterEncodingAutoResolved', { name: RESPONSE_ENCODING_NAME[resolvedEncoding] })}
                  </span>
                )}
              </>
            )}
            {resultInfo?.fromEvidence && (
              <span className="repeater-from-evidence shrink-0 whitespace-nowrap text-[11px] text-muted-foreground">
                {t('webapi.repeaterFromEvidence', { time: formatShortDateTime(resultInfo.at) || '—' })}
              </span>
            )}
            <div className="min-w-0 flex-1 overflow-hidden" title={responseMeta}>
              {responseMeta ? <span className="block truncate text-[11px] text-muted-foreground">{responseMeta}</span> : null}
            </div>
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
            {restoring && !result ? (
              <div className="flex flex-1 items-center justify-center gap-2 px-4 text-center text-sm text-muted-foreground">
                <Loader2 className="h-4 w-4 animate-spin" />
                {t('webapi.loading')}
              </div>
            ) : !result ? (
              <div className="flex flex-1 items-center justify-center px-4 text-center text-sm text-muted-foreground">{t('webapi.repeaterNoResponse')}</div>
            ) : result.status !== 'completed' ? (
              <div className="m-3 rounded-lg border border-destructive/30 bg-destructive/5 p-3 text-[12px] leading-relaxed">
                <p className="font-medium text-destructive">{repeaterStatusMessage(t, result.status)}</p>
                {result.reason ? <p className="mt-1 break-words text-muted-foreground">{result.reason}</p> : null}
              </div>
            ) : responseView === 'raw' ? (
              <div
                ref={responseRawScope.ref}
                tabIndex={responseScopeTabIndex}
                onMouseEnter={responseRawScope.onMouseEnter}
                onMouseLeave={responseRawScope.onMouseLeave}
                className={cn('repeater-raw m-0 min-h-0 flex-1 overflow-auto px-3 py-2', responseRawScope.className)}
              >
                <NumberedRows lines={rawResponseLines} numWidth={rawNumWidth} />
              </div>
            ) : responseView === 'render' ? (
              <iframe
                title={t('webapi.repeaterResponse')}
                sandbox=""
                srcDoc={renderDoc}
                className="min-h-0 w-full flex-1 border-0 bg-white"
              />
            ) : responseView === 'hex' ? (
              <div
                ref={responseHexScope.ref}
                tabIndex={responseScopeTabIndex}
                onMouseEnter={responseHexScope.onMouseEnter}
                onMouseLeave={responseHexScope.onMouseLeave}
                className={cn('repeater-hex m-0 min-h-0 flex-1 overflow-auto p-3', responseHexScope.className)}
              >
                {hexDump(responseBytes)}
              </div>
            ) : (
              <div
                ref={responsePrettyScope.ref}
                tabIndex={responseScopeTabIndex}
                onMouseEnter={responsePrettyScope.onMouseEnter}
                onMouseLeave={responsePrettyScope.onMouseLeave}
                className={cn('repeater-raw m-0 min-h-0 flex-1 overflow-auto px-3 py-2', responsePrettyScope.className)}
              >
                <div className="whitespace-pre-wrap break-words">
                  {statusLine && (
                    <div className="flex items-baseline">
                      <span aria-hidden style={{ width: prettyNumWidth, marginRight: '1ch' }} className="shrink-0 select-none whitespace-nowrap text-[10.5px] tabular-nums text-muted-foreground opacity-65">1</span>
                      <span className="min-w-0">
                        <span>HTTP/1.1 </span>
                        <span className={result.http_status != null ? httpStatusTone(result.http_status) : undefined}>{result.http_status}</span>
                        {result.reason_phrase ? <span> {result.reason_phrase}</span> : null}
                      </span>
                    </div>
                  )}
                  {responseHeaders.map((header, index) => (
                    <div key={`${index}-${header.name}`} className="flex items-baseline">
                      <span aria-hidden style={{ width: prettyNumWidth, marginRight: '1ch' }} className="shrink-0 select-none whitespace-nowrap text-[10.5px] tabular-nums text-muted-foreground opacity-65">{(statusLine ? 2 : 1) + index}</span>
                      <span className="min-w-0">
                        <span className="font-semibold text-muted-foreground">{header.name}</span>
                        <span className="text-muted-foreground">: </span>
                        <span>{header.value}</span>
                      </span>
                    </div>
                  ))}
                  <div className="flex items-baseline">
                    <span aria-hidden style={{ width: prettyNumWidth, marginRight: '1ch' }} className="shrink-0 select-none whitespace-nowrap text-[10.5px] tabular-nums text-muted-foreground opacity-65">{(statusLine ? 1 : 0) + responseHeaders.length + 1}</span>
                    <span className="min-w-0">{' '}</span>
                  </div>
                  {prettyResponseLines.map((line, index) => (
                    <div key={`body-${index}`} className="flex items-baseline">
                      <span aria-hidden style={{ width: prettyNumWidth, marginRight: '1ch' }} className="shrink-0 select-none whitespace-nowrap text-[10.5px] tabular-nums text-muted-foreground opacity-65">{(statusLine ? 1 : 0) + responseHeaders.length + 2 + index}</span>
                      <span className="min-w-0">{prettyBodyIsJson ? highlightJsonLine(line, `l${index}`) : (line || ' ')}</span>
                    </div>
                  ))}
                </div>
              </div>
            )}
          </div>
        </section>
        </div>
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
