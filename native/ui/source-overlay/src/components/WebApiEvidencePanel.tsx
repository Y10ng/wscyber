import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import type { MouseEvent as ReactMouseEvent } from 'react'
import { useTranslation } from 'react-i18next'
import { Columns3, Image as ImageIcon, Info, Loader2, RefreshCw, Search, Send } from 'lucide-react'
import { fromBinary } from '@bufbuild/protobuf'
import { TrafficFlowSchema, type TrafficFlow } from '@cyber/aop'
import { aopFlowToHttpView, type TrafficHttpView } from '@cyber/traffic'
import { cn } from '@cyber/theme'
import { Button, Switch, Tooltip, TooltipContent, TooltipTrigger } from '@cyber/ui'
import { Panel, PanelGroup, PanelResizeHandle } from 'react-resizable-panels'
import {
  getWebApiEgress,
  getWebApiEvidence,
  listWebApiAuthzCompares,
  listWebApiEgress,
  listWebApiEvidence,
  listWebApiSubsessions,
  webApiEgressImageURL,
  webApiEvidenceImageURL,
  type WebApiAuthzCompare,
  type WebApiEgressDetail,
  type WebApiEgressItem,
  type WebApiEvidence,
  type WebApiEvidenceDetail,
  type WebApiTask,
} from '../api'
import WebApiEvidenceImageDialog from './WebApiEvidenceImageDialog'
import HttpPairBlock, { requestTargetText } from './HttpPairBlock'
import { decodeEvidenceFlow } from './WebApiEvidenceReference'
import { AuthzHintBadge, EvidenceSourceTag, OracleNumber } from './ui-badges'
import type { RepeaterDraft } from '../lib/repeaterStore'
import { repeaterDraftFromFlow } from '../lib/repeaterEncoding'
import { useResizableColumns, type ResizableColumn } from '../hooks/useResizableColumns'
import { formatDateTime } from '../lib/time'

interface Props {
  task: WebApiTask
  /** 定位并选中该 evidence（模式同候选面板的 focusFindingId）；消费后回调清空。 */
  focusEvidenceId?: string | null
  onFocusConsumed?: () => void
  /** 定位并选中该条工具出口记录（wx_…）：切到“工具出口”来源并读取详情；消费后回调清空。 */
  focusEgressId?: string | null
  onEgressFocusConsumed?: () => void
  /** R-RP：把证据的原始请求发送到工作区“重放”（追加标签并切视图）。 */
  onSendToRepeater?: (draft: RepeaterDraft) => void
}

// 把后端持久化的 Flow protobuf 原件解码为 TrafficFlow，再交给共享 HttpPairBlock
// 渲染；原始 body 字节保留可下载，不把替换字符当原件、不重放。
function decodeFlow(base64: string): TrafficFlow {
  const bytes = Uint8Array.from(atob(base64), (char) => char.charCodeAt(0))
  return fromBinary(TrafficFlowSchema, bytes)
}

// 这是经过 TrafficHttpView 文本适配的「展示文本」重建，不是逐字节线上报文。
function viewToRawText(view: TrafficHttpView): string {
  const lines: string[] = []
  lines.push(`${view.request.method} ${requestTargetText(view)} ${view.request.httpVersion}`.trim())
  for (const [key, value] of view.request.headers) lines.push(`${key}: ${value}`)
  if (view.request.body) { lines.push(''); lines.push(view.request.body) }
  if (view.response) {
    lines.push('')
    lines.push(`${view.response.httpVersion} ${view.status} ${view.reason}`.trimEnd())
    for (const [key, value] of view.response.headers) lines.push(`${key}: ${value}`)
    if (view.response.body) { lines.push(''); lines.push(view.response.body) }
  }
  return lines.join('\n')
}

async function writeClipboard(text: string): Promise<boolean> {
  try {
    if (navigator.clipboard?.writeText) {
      await navigator.clipboard.writeText(text)
      return true
    }
  } catch { /* 回落 */ }
  try {
    const textarea = document.createElement('textarea')
    textarea.value = text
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

function downloadBytes(bytes: Uint8Array | undefined, filename: string) {
  if (!bytes?.length) return
  // 复制为普通 ArrayBuffer 再交给 Blob（TS5.9 lib.dom 的 BlobPart 不接受裸 Uint8Array
  // 的 ArrayBufferLike 默认类型），保持原始字节，不用 any/断言掩盖。
  const buffer = new Uint8Array(bytes).buffer
  const blob = new Blob([buffer], { type: 'application/octet-stream' })
  const url = URL.createObjectURL(blob)
  const anchor = document.createElement('a')
  anchor.href = url
  anchor.download = filename
  document.body.appendChild(anchor)
  anchor.click()
  document.body.removeChild(anchor)
  URL.revokeObjectURL(url)
}

const STATUS_LABEL_KEYS: Record<string, string> = {
  claimed: 'webapi.status_claimed',
  completed: 'webapi.status_completed',
  denied: 'webapi.status_denied',
  review_required: 'webapi.status_review_required',
  review_denied: 'webapi.status_review_denied',
  review_expired: 'webapi.status_review_expired',
  review_canceled: 'webapi.status_review_canceled',
  unknown: 'webapi.status_unknown',
  capture_failed: 'webapi.status_capture_failed',
  // PX：代理阶段失败（发生在目标请求发出前，sent=false）。
  proxy_failed: 'webapi.status_proxy_failed',
}

function statusLabel(t: (key: string) => string, status: string): string {
  return t(STATUS_LABEL_KEYS[status] || 'webapi.status_unknown')
}

function statusTone(status: string): string {
  if (status === 'completed') return 'text-emerald-600 dark:text-emerald-400'
  if (status === 'denied' || status === 'capture_failed' || status === 'review_denied' || status === 'proxy_failed') return 'text-red-600 dark:text-red-400'
  if (status === 'review_required') return 'text-amber-600 dark:text-amber-400'
  if (status === 'review_expired' || status === 'review_canceled') return 'text-orange-600 dark:text-orange-400'
  if (status === 'unknown') return 'text-orange-600 dark:text-orange-400'
  if (status === 'claimed') return 'text-blue-600 dark:text-blue-400'
  return 'text-muted-foreground'
}

function methodTone(method: string): string {
  if (method === 'GET') return 'text-emerald-600 dark:text-emerald-400'
  if (method === 'POST') return 'text-blue-600 dark:text-blue-400'
  if (method === 'PUT' || method === 'PATCH') return 'text-amber-600 dark:text-amber-400'
  if (method === 'DELETE') return 'text-red-600 dark:text-red-400'
  return 'text-muted-foreground'
}

// 流量来源标注：session_id 属于子 Agent 会话时，在方法徽标后显示认领的 Oracle。
function SubagentSourceTag({ number }: { number: string }) {
  const { t } = useTranslation('chat')
  return (
    <Tooltip>
      <TooltipTrigger asChild>
        <span className="ws-st-badge shrink-0 bg-slate-100 px-1.5 text-[10.5px] font-medium text-slate-600 dark:bg-slate-800 dark:text-slate-300">
          {t('webapi.subagentTrafficTag')} <OracleNumber number={number} />
        </span>
      </TooltipTrigger>
      <TooltipContent>{t('webapi.subagentTrafficTooltip')}</TooltipContent>
    </Tooltip>
  )
}

// 工具出口来源（B2/M5c）：terminal / browser / katana，未知值原样显示。
const EGRESS_TOOL_LABEL_KEYS: Record<string, string> = {
  terminal: 'webapi.egressToolTerminal',
  browser: 'webapi.egressToolBrowser',
  katana: 'webapi.egressToolKatana',
}

function egressToolLabel(t: (key: string) => string, tool: string): string {
  const key = EGRESS_TOOL_LABEL_KEYS[tool]
  return key ? t(key) : tool
}

// PX：经出口代理发送的标注；title 带代理名称与类型。样式与证据来源徽标一致。
function ViaProxyTag({ proxy }: { proxy: { name: string; type: string } }) {
  const { t } = useTranslation('chat')
  return <EvidenceSourceTag label={t('webapi.viaProxy')} title={t('webapi.viaProxyTitle', { name: proxy.name, type: proxy.type })} />
}

// PX1b：目标证书未通过校验但仍照常发送；琥珀色，title 带类别与 subject。
function TlsWarningTag({ warning }: { warning: { category: string; subject: string } }) {
  const { t } = useTranslation('chat')
  return (
    <span
      className="ws-st-badge shrink-0 bg-amber-100 px-1.5 text-[10.5px] font-medium text-amber-700 dark:bg-amber-950/60 dark:text-amber-300"
      title={`${tlsCategoryLabel(t, warning.category)}${warning.subject ? ` · ${warning.subject}` : ''}`}
    >
      {t('webapi.tlsUnverified')}
    </span>
  )
}

const TLS_CATEGORY_LABEL_KEYS: Record<string, string> = {
  tls_unknown_authority: 'webapi.tlsCatUnknownAuthority',
  tls_expired: 'webapi.tlsCatExpired',
  tls_hostname_mismatch: 'webapi.tlsCatHostnameMismatch',
  tls_other: 'webapi.tlsCatOther',
}

function tlsCategoryLabel(t: (key: string) => string, category: string): string {
  const key = TLS_CATEGORY_LABEL_KEYS[category]
  return key ? t(key) : category
}

function tlsWarningText(t: (key: string, options?: Record<string, unknown>) => string, warning: { category: string; subject: string; issuer: string; not_after: string }): string {
  const base = t('webapi.tlsWarningLine', { category: tlsCategoryLabel(t, warning.category) })
  const extra: string[] = []
  if (warning.subject) extra.push(warning.subject)
  if (warning.issuer) extra.push(`${t('shell.tlsIssuedBy')} ${warning.issuer}`)
  if (warning.not_after) extra.push(`${t('shell.tlsExpiresAt')} ${warning.not_after}`)
  return extra.length > 0 ? `${base} · ${extra.join(' · ')}` : base
}

function EgressToolTag({ tool }: { tool: string }) {
  const { t } = useTranslation('chat')
  return (
    <span className="ws-st-badge shrink-0 bg-slate-100 px-1.5 text-[10.5px] font-medium text-slate-600 dark:bg-slate-800 dark:text-slate-300">
      {egressToolLabel(t, tool)}
    </span>
  )
}

// 身份对比记录里无变体证据时的状态文案（有证据时显示「查看」）。
function authzStatusText(t: (key: string) => string, status: WebApiAuthzCompare['status']): string {
  if (status === 'review_required') return t('webapi.authzStatusReviewRequired')
  if (status === 'error') return t('webapi.authzStatusError')
  if (status === 'unknown') return t('webapi.authzStatusUnknown')
  return status
}

function authzTime(value: string): string {
  const date = new Date(value)
  if (Number.isNaN(date.getTime())) return ''
  const two = (part: number) => (part < 10 ? `0${part}` : String(part))
  return `${two(date.getMonth() + 1)}-${two(date.getDate())} ${two(date.getHours())}:${two(date.getMinutes())}:${two(date.getSeconds())}`
}
function httpStatusTone(code: number): string {
  if (code < 300) return 'text-emerald-600 dark:text-emerald-400'
  if (code < 400) return 'text-blue-600 dark:text-blue-400'
  if (code < 500) return 'text-amber-600 dark:text-amber-400'
  return 'text-red-600 dark:text-red-400'
}

function formatClock(value: string): string {
  const date = new Date(value)
  if (Number.isNaN(date.getTime())) return ''
  return date.toLocaleTimeString(undefined, { hour12: false, hour: '2-digit', minute: '2-digit', second: '2-digit' })
}

// Host/路径拆分：解析失败（畸形 URL）时路径列回退整条 URL，不丢信息。
function splitUrl(url: string): { host: string; path: string } {
  try {
    const parsed = new URL(url)
    return { host: parsed.host, path: `${parsed.pathname}${parsed.search}` || '/' }
  } catch {
    return { host: '', path: url }
  }
}

// 发送到重放的目标 origin；非 http(s)（如 CONNECT tcp://）返回空串，入口不显示。
function httpOrigin(url: string): string {
  try {
    const parsed = new URL(url)
    if (parsed.protocol !== 'http:' && parsed.protocol !== 'https:') return ''
    return `${parsed.protocol}//${parsed.host}`
  } catch {
    return ''
  }
}

// 工具出口的 CONNECT 记录 url 只有 host:port（没有 scheme）：主机列显示整条，
// 路径列显示「—」；带 scheme 的普通请求仍按 splitUrl 拆分。
function splitEgressUrl(url: string): { host: string; path: string } {
  // PX1b 原始 TCP：CONNECT tcp://host:port，Host 列显示主机名，路径列显示 :端口。
  if (/^tcp:\/\//i.test(url)) {
    const match = /^tcp:\/\/(\[[^\]]+\]|[^:/]+)(?::(\d+))?/i.exec(url)
    if (match) return { host: match[1], path: match[2] ? `:${match[2]}` : '' }
    return { host: url.replace(/^tcp:\/\//i, ''), path: '' }
  }
  if (!/^[a-z][a-z0-9+.-]*:\/\//i.test(url)) return { host: url, path: '—' }
  return splitUrl(url)
}

function isRawTcp(item: { method: string; url: string }): boolean {
  return item.method.toUpperCase() === 'CONNECT' && /^tcp:\/\//i.test(item.url)
}

function egressMethodLabel(item: { method: string; url: string }): string {
  return isRawTcp(item) ? 'TCP' : item.method
}

interface ColumnResizeHandleProps {
  columnKey: string
  name: string
  resizing: boolean
  startResize: ReturnType<typeof useResizableColumns>['startResize']
  nudge: ReturnType<typeof useResizableColumns>['nudge']
  autoFit: ReturnType<typeof useResizableColumns>['autoFit']
}

// 表头右缘的拖动分隔线：拖动改宽、双击按内容贴合、方向键 ±16。
function ColumnResizeHandle({ columnKey, name, resizing, startResize, nudge, autoFit }: ColumnResizeHandleProps) {
  const { t } = useTranslation('chat')
  const fitToContent = (event: ReactMouseEvent<HTMLElement>) => {
    const table = event.currentTarget.closest('table')
    if (!table) return
    let contentWidth = 0
    table.querySelectorAll<HTMLElement>(`[data-col="${columnKey}"]`).forEach((element) => {
      contentWidth = Math.max(contentWidth, element.scrollWidth)
    })
    autoFit(columnKey, contentWidth)
  }
  return (
    <div
      role="separator"
      aria-orientation="vertical"
      tabIndex={0}
      aria-label={t('webapi.resizeColumn', { name })}
      onPointerDown={(event) => startResize(columnKey, event)}
      onDoubleClick={fitToContent}
      onClick={(event) => event.stopPropagation()}
      onKeyDown={(event) => {
        if (event.key === 'ArrowLeft') {
          event.preventDefault()
          nudge(columnKey, -16)
        } else if (event.key === 'ArrowRight') {
          event.preventDefault()
          nudge(columnKey, 16)
        }
      }}
      className={cn(
        'absolute -right-1 top-0 z-20 h-full w-2 cursor-col-resize touch-none select-none outline-none',
        'after:absolute after:inset-y-1 after:left-1/2 after:w-px after:-translate-x-1/2 after:bg-transparent hover:after:bg-primary/60 focus-visible:after:bg-primary',
        resizing && 'after:bg-primary',
      )}
    />
  )
}

// 流量表列宽（两表一致）：默认 / 最小宽度；路径列为弹性列，colgroup 不设宽。
const TRAFFIC_COLUMNS: ResizableColumn[] = [
  { key: 'time', defaultWidth: 76, minWidth: 64 },
  { key: 'method', defaultWidth: 200, minWidth: 72 },
  { key: 'host', defaultWidth: 240, minWidth: 80 },
  { key: 'path', defaultWidth: 360, minWidth: 120 },
  { key: 'result', defaultWidth: 110, minWidth: 64 },
]
const HTTP_COLUMNS_STORAGE_KEY = 'wscyber.traffic.columns.http.v1'
const EGRESS_COLUMNS_STORAGE_KEY = 'wscyber.traffic.columns.egress.v1'

type TrafficSegment = 'all' | '2xx' | '3xx' | '4xx' | '5xx' | 'incomplete'
type EgressSegment = 'all' | 'allowed' | 'denied'
// 工具筛选只列出口记录里已知的三类；其它 tool 值仍会出现在“全部”里。
type EgressToolFilter = 'all' | 'terminal' | 'browser' | 'katana'

// 分段归类：未完成 = 非 completed 或无响应（无 http_status 即无响应）。
function segmentOf(item: WebApiEvidence): TrafficSegment {
  if (item.status === 'completed' && item.http_status != null) {
    if (item.http_status < 300) return '2xx'
    if (item.http_status < 400) return '3xx'
    if (item.http_status < 500) return '4xx'
    return '5xx'
  }
  return 'incomplete'
}

export default function WebApiEvidencePanel({ task, focusEvidenceId, onFocusConsumed, focusEgressId, onEgressFocusConsumed, onSendToRepeater }: Props) {
  const { t } = useTranslation('chat')
  const [items, setItems] = useState<WebApiEvidence[]>([])
  const [hasMore, setHasMore] = useState(false)
  const [nextCursor, setNextCursor] = useState<string | null>(null)
  const [loadingList, setLoadingList] = useState(false)
  const [listError, setListError] = useState('')
  const [selectedId, setSelectedId] = useState<string | null>(null)
  const [detail, setDetail] = useState<WebApiEvidenceDetail | null>(null)
  const [flow, setFlow] = useState<TrafficFlow | null>(null)
  const [detailLoading, setDetailLoading] = useState(false)
  const [detailError, setDetailError] = useState('')
  const [copied, setCopied] = useState(false)
  const [copyError, setCopyError] = useState('')
  // 详情区敏感头遮盖：默认开，状态只在本组件内。
  const [masked, setMasked] = useState(true)
  // 取数回调读取最新开关值，避免切换开关时重建回调导致定位/选择副作用。
  const maskedRef = useRef(masked)
  // 筛选条：搜索（前端过滤当前已加载数据）+ 状态分段 + 方法（仅 webapi_http）。
  const [query, setQuery] = useState('')
  const [segment, setSegment] = useState<TrafficSegment>('all')
  const [methodFilter, setMethodFilter] = useState('all')
  // 来源：webapi_http（平台工具记录，默认）与工具出口（终端/浏览器/爬虫经 B2 代理的请求）。
  const [source, setSource] = useState<'http' | 'terminal'>('http')
  // 工具出口来源单独一套列表/详情状态，与 webapi_http 互不覆盖。
  const [egressItems, setEgressItems] = useState<WebApiEgressItem[]>([])
  const [egressHasMore, setEgressHasMore] = useState(false)
  const [egressNextCursor, setEgressNextCursor] = useState<string | null>(null)
  const [egressLoading, setEgressLoading] = useState(false)
  const [egressListError, setEgressListError] = useState('')
  const [egressSegment, setEgressSegment] = useState<EgressSegment>('all')
  const [egressToolFilter, setEgressToolFilter] = useState<EgressToolFilter>('all')
  const [egressSelectedId, setEgressSelectedId] = useState<string | null>(null)
  const [egressDetail, setEgressDetail] = useState<WebApiEgressDetail | null>(null)
  const [egressFlow, setEgressFlow] = useState<TrafficFlow | null>(null)
  const [egressDetailLoading, setEgressDetailLoading] = useState(false)
  const [egressDetailError, setEgressDetailError] = useState('')
  // 子 Agent 来源：进入流量视图时拉一次 /subsessions，把 session_id 映射到 Oracle 编号。
  // 失败或接口不可用时静默不标注，不影响流量主流程。
  const [subagentOracleBySession, setSubagentOracleBySession] = useState<Map<string, string>>(() => new Map())
  const subsessionSeq = useRef(0)
  // 身份对比：进入流量视图时拉一次任务全部记录（变体反查与失败静默）；选中原请求时
  // 另按 evidence_id 拉取该请求的对比记录。两路都用 seq 防止旧响应覆盖新选择。
  const [authzAll, setAuthzAll] = useState<WebApiAuthzCompare[]>([])
  const [authzOriginal, setAuthzOriginal] = useState<WebApiAuthzCompare[]>([])
  const authzAllSeq = useRef(0)
  const authzOriginalSeq = useRef(0)
  // 证据图片预览：两个来源共用一个 Dialog，打开时固定 URL 与下载文件名。
  const [imageDialog, setImageDialog] = useState<{ url: string; filename: string } | null>(null)
  const listSeq = useRef(0)
  const egressListSeq = useRef(0)
  const detailSeq = useRef(0)
  const egressDetailSeq = useRef(0)
  const copySeq = useRef(0)

  const view = useMemo(() => (flow ? aopFlowToHttpView(flow) : null), [flow])
  const egressView = useMemo(() => (egressFlow ? aopFlowToHttpView(egressFlow) : null), [egressFlow])
  const egressRawTCP = egressDetail ? isRawTcp(egressDetail.summary) : false
  // 出口记录的 body 只保留前 4096 字节预览；请求体未达上限才视为完整请求
  // （响应预览被截断不影响重放，重发只需要请求）。CONNECT/tcp 无 HTTP 原文。
  const egressRequestComplete = !egressRawTCP && !!egressView && (egressView.request.body?.length ?? 0) < 4096
  // R-RP “发送到重放”失败提示：不改列表/详情状态，就近显示在工具条。
  const [sendToRepeaterError, setSendToRepeaterError] = useState('')

  // 用原始 Flow 组装重放草稿（未遮盖，保存原始字节与按 Content-Type 自动选择的编码）；
  // 非 http(s) 不发送。
  const sendViewToRepeater = useCallback((flow: TrafficFlow | null, url: string) => {
    if (!flow || !onSendToRepeater) return
    const target = httpOrigin(url)
    if (!target) {
      setSendToRepeaterError(t('webapi.repeaterUnsupportedRecord'))
      return
    }
    setSendToRepeaterError('')
    onSendToRepeater(repeaterDraftFromFlow(flow, target))
  }, [onSendToRepeater, t])

  const sendSelectedToRepeater = async () => {
    const id = detail?.metadata.evidence_id || selectedId
    if (!id || !detail) return
    setSendToRepeaterError('')
    try {
      // 详情可能处于遮盖模式；重放需要原文，单独取一次未遮盖证据。
      const fetched = await getWebApiEvidence(task.id, id)
      sendViewToRepeater(decodeEvidenceFlow(fetched), detail.metadata.url)
    } catch (err) {
      setSendToRepeaterError(err instanceof Error ? err.message : String(err))
    }
  }

  // 列表行直接发送：按需读取该证据完整 Flow（不带 mask=1，保留原文作为待发请求）。
  const sendRowToRepeater = async (item: WebApiEvidence) => {
    setSendToRepeaterError('')
    try {
      const fetched = await getWebApiEvidence(task.id, item.evidence_id)
      sendViewToRepeater(decodeEvidenceFlow(fetched), item.url)
    } catch (err) {
      setSendToRepeaterError(err instanceof Error ? err.message : String(err))
    }
  }

  const sendEgressToRepeater = () => {
    if (!egressDetail) return
    // 只有完整请求才可重放：CONNECT/tcp 无 HTTP 原文；请求体达 4KiB 预览上限时可能被截断。
    if (!egressRequestComplete) {
      setSendToRepeaterError(t('webapi.repeaterUnsupportedRecord'))
      return
    }
    sendViewToRepeater(egressFlow, egressDetail.summary.url)
  }
  // 两个来源各自独立的列宽（localStorage 键不同），互不影响。
  const httpColumns = useResizableColumns(HTTP_COLUMNS_STORAGE_KEY, TRAFFIC_COLUMNS)
  const egressColumns = useResizableColumns(EGRESS_COLUMNS_STORAGE_KEY, TRAFFIC_COLUMNS)
  const activeColumns = source === 'http' ? httpColumns : egressColumns

  const loadList = useCallback(async (cursor?: string) => {
    const seq = ++listSeq.current
    setLoadingList(true)
    setListError('')
    try {
      const result = await listWebApiEvidence(task.id, 100, cursor, { mask: true })
      if (seq !== listSeq.current) return
      setItems((current) => (cursor ? [...current, ...result.items] : result.items))
      setHasMore(result.has_more)
      setNextCursor(result.next_cursor)
    } catch (err) {
      if (seq !== listSeq.current) return
      setListError(err instanceof Error ? err.message : String(err))
    } finally {
      if (seq === listSeq.current) setLoadingList(false)
    }
  }, [task.id])

  const loadEgressList = useCallback(async (cursor?: string) => {
    const seq = ++egressListSeq.current
    setEgressLoading(true)
    setEgressListError('')
    try {
      const result = await listWebApiEgress(task.id, 100, cursor)
      if (seq !== egressListSeq.current) return
      setEgressItems((current) => (cursor ? [...current, ...result.items] : result.items))
      setEgressHasMore(result.has_more)
      setEgressNextCursor(result.next_cursor)
    } catch (err) {
      if (seq !== egressListSeq.current) return
      setEgressListError(err instanceof Error ? err.message : String(err))
    } finally {
      if (seq === egressListSeq.current) setEgressLoading(false)
    }
  }, [task.id])

  // 换任务即清空旧原件与选择（含筛选态），并使 list/detail/copy seq 全失效；卸载同样失效。
  useEffect(() => {
    listSeq.current++
    egressListSeq.current++
    detailSeq.current++
    egressDetailSeq.current++
    copySeq.current++
    authzAllSeq.current++
    authzOriginalSeq.current++
    subsessionSeq.current++
    setItems([])
    setHasMore(false)
    setNextCursor(null)
    setSelectedId(null)
    setDetail(null)
    setFlow(null)
    setDetailError('')
    setCopied(false)
    setCopyError('')
    setQuery('')
    setSegment('all')
    setMethodFilter('all')
    setSource('http')
    setEgressItems([])
    setEgressHasMore(false)
    setEgressNextCursor(null)
    setEgressSelectedId(null)
    setEgressDetail(null)
    setEgressFlow(null)
    setEgressDetailError('')
    setEgressSegment('all')
    setEgressToolFilter('all')
    setAuthzAll([])
    setAuthzOriginal([])
    void loadList()
  }, [loadList])

  useEffect(() => () => {
    listSeq.current++
    egressListSeq.current++
    detailSeq.current++
    egressDetailSeq.current++
    copySeq.current++
    subsessionSeq.current++
    authzAllSeq.current++
    authzOriginalSeq.current++
  }, [])

  // 进入流量视图时读取一次子 Agent 会话（标签只做来源提示；失败静默）。
  useEffect(() => {
    const seq = ++subsessionSeq.current
    setSubagentOracleBySession(new Map())
    listWebApiSubsessions(task.id)
      .then((result) => {
        if (seq !== subsessionSeq.current) return
        const next = new Map<string, string>()
        for (const item of result.items) {
          if (item.oracle?.number) next.set(item.session_id, item.oracle.number)
        }
        setSubagentOracleBySession(next)
      })
      .catch(() => { /* 增量标注，失败不报错 */ })
    return () => { subsessionSeq.current++ }
  }, [task.id])

  // 进入流量视图时拉一次任务全部身份对比记录，只用于变体反查；失败静默不显示。
  useEffect(() => {
    const seq = ++authzAllSeq.current
    setAuthzAll([])
    listWebApiAuthzCompares(task.id)
      .then((result) => {
        if (seq === authzAllSeq.current) setAuthzAll(result.items)
      })
      .catch(() => { /* 增量标注，失败不报错 */ })
    return () => { authzAllSeq.current++ }
  }, [task.id])

  const loadDetail = useCallback(async (evidenceId: string) => {
    const seq = ++detailSeq.current
    copySeq.current++
    setDetailLoading(true)
    setDetailError('')
    setDetail(null)
    setFlow(null)
    setCopied(false)
    setCopyError('')
    try {
      const result = await getWebApiEvidence(task.id, evidenceId, { mask: maskedRef.current })
      if (seq !== detailSeq.current) return
      const decoded = decodeEvidenceFlow(result)
      if (seq !== detailSeq.current) return
      setDetail(result)
      setFlow(decoded)
    } catch (err) {
      if (seq !== detailSeq.current) return
      setDetail(null)
      setFlow(null)
      setDetailError(err instanceof Error ? err.message : String(err))
    } finally {
      if (seq === detailSeq.current) setDetailLoading(false)
    }
  }, [task.id])

  // 切换“遮盖敏感值”后重新取详情：开后端遮盖版（资产口令变占位符），关取原件。
  useEffect(() => {
    if (maskedRef.current === masked) return
    maskedRef.current = masked
    if (source === 'http' && selectedId) void loadDetail(selectedId)
  }, [masked, source, selectedId, loadDetail])

  const select = useCallback((item: WebApiEvidence) => {
    setSelectedId(item.evidence_id)
    void loadDetail(item.evidence_id)
  }, [loadDetail])

  // 身份对比查看：变体/原请求证据可能不在当前已加载列表内，仍按 ID 直接读详情。
  const selectById = useCallback((evidenceId: string) => {
    setSelectedId(evidenceId)
    void loadDetail(evidenceId)
  }, [loadDetail])

  // 选中原请求时，按 evidence_id 拉取该请求的对比记录；失败只隐藏小节，不打断原件查看。
  const detailEvidenceId = detail?.metadata.evidence_id
  const detailSource = detail?.metadata.source
  useEffect(() => {
    if (!detailEvidenceId || detailSource === 'authz_compare') {
      authzOriginalSeq.current++
      setAuthzOriginal([])
      return
    }
    const seq = ++authzOriginalSeq.current
    setAuthzOriginal([])
    listWebApiAuthzCompares(task.id, detailEvidenceId)
      .then((result) => {
        if (seq === authzOriginalSeq.current) setAuthzOriginal(result.items)
      })
      .catch(() => {
        if (seq === authzOriginalSeq.current) setAuthzOriginal([])
      })
    return () => { authzOriginalSeq.current++ }
  }, [task.id, detailEvidenceId, detailSource])

  const authzOriginalSorted = useMemo(
    () => [...authzOriginal].sort((a, b) => b.created_at.localeCompare(a.created_at)),
    [authzOriginal],
  )
  // 变体反查：在已缓存的任务全部记录中按 variant_evidence_id 找原请求；找不到不显示。
  const authzVariant = useMemo(() => {
    if (!detailEvidenceId || detailSource !== 'authz_compare') return null
    return authzAll.find((item) => item.variant_evidence_id === detailEvidenceId) ?? null
  }, [authzAll, detailEvidenceId, detailSource])

  const loadEgressDetail = useCallback(async (flowId: string) => {
    const seq = ++egressDetailSeq.current
    copySeq.current++
    setEgressDetailLoading(true)
    setEgressDetailError('')
    setEgressDetail(null)
    setEgressFlow(null)
    setCopied(false)
    setCopyError('')
    try {
      const result = await getWebApiEgress(task.id, flowId)
      if (seq !== egressDetailSeq.current) return
      // 原始 TCP 记录没有 HTTP Flow 原件（flow_protobuf_base64 为空），不尝试解码。
      const decoded = result.flow_protobuf_base64 ? decodeFlow(result.flow_protobuf_base64) : null
      if (seq !== egressDetailSeq.current) return
      setEgressDetail(result)
      setEgressFlow(decoded)
    } catch (err) {
      if (seq !== egressDetailSeq.current) return
      setEgressDetail(null)
      setEgressFlow(null)
      setEgressDetailError(err instanceof Error ? err.message : String(err))
    } finally {
      if (seq === egressDetailSeq.current) setEgressDetailLoading(false)
    }
  }, [task.id])

  const selectEgress = useCallback((item: WebApiEgressItem) => {
    setEgressSelectedId(item.id)
    void loadEgressDetail(item.id)
  }, [loadEgressDetail])

  // 切换来源：清空选中与详情（两个来源的详情都不保留），筛选回到全部；
  // 切到工具出口时重新拉取最新出口记录，切回 webapi_http 沿用已加载数据（行为不变）。
  const switchSource = useCallback((next: 'http' | 'terminal') => {
    if (next === source) return
    setSource(next)
    detailSeq.current++
    egressDetailSeq.current++
    copySeq.current++
    setSelectedId(null)
    setDetail(null)
    setFlow(null)
    setDetailError('')
    setDetailLoading(false)
    setEgressSelectedId(null)
    setEgressDetail(null)
    setEgressFlow(null)
    setEgressDetailError('')
    setEgressDetailLoading(false)
    setCopied(false)
    setCopyError('')
    setQuery('')
    setSegment('all')
    setMethodFilter('all')
    setEgressSegment('all')
    setEgressToolFilter('all')
    if (next === 'terminal') {
      setEgressItems([])
      setEgressHasMore(false)
      setEgressNextCursor(null)
      void loadEgressList()
    }
  }, [source, loadEgressList])

  // 「在流量中查看」定位：按 evidence_id 直接选中/加载详情，不在首页 100 条内也能到达；
  // 列表分页后仍以 ID 请求详情，找不到时 loadDetail 就地显示错误。404 不冒称已定位。
  useEffect(() => {
    if (!focusEvidenceId) return
    // 定位目标是 webapi_http 证据：若当前在工具出口来源，切回 webapi_http 再选中。
    setSource('http')
    egressDetailSeq.current++
    setEgressSelectedId(null)
    setEgressDetail(null)
    setEgressFlow(null)
    setEgressDetailError('')
    setEgressDetailLoading(false)
    setSelectedId(focusEvidenceId)
    void loadDetail(focusEvidenceId)
    onFocusConsumed?.()
  }, [focusEvidenceId, loadDetail, onFocusConsumed])

  // 出口记录证据定位（wx_…）：切到“工具出口”来源，按 ID 直接读取详情并选中；
  // 不在当前已加载列表内也能到达（与上方 evidence 定位同一思路）。
  useEffect(() => {
    if (!focusEgressId) return
    setSource('terminal')
    detailSeq.current++
    setSelectedId(null)
    setDetail(null)
    setFlow(null)
    setDetailError('')
    setDetailLoading(false)
    setEgressSegment('all')
    setEgressToolFilter('all')
    setEgressSelectedId(focusEgressId)
    void loadEgressDetail(focusEgressId)
    void loadEgressList()
    onEgressFocusConsumed?.()
  }, [focusEgressId, loadEgressDetail, loadEgressList, onEgressFocusConsumed])

  const refresh = useCallback(() => {
    if (source === 'terminal') {
      egressListSeq.current++
      egressDetailSeq.current++
      copySeq.current++
      setEgressItems([])
      setEgressHasMore(false)
      setEgressNextCursor(null)
      setEgressSelectedId(null)
      setEgressDetail(null)
      setEgressFlow(null)
      setEgressDetailError('')
      setCopied(false)
      setCopyError('')
      void loadEgressList()
      return
    }
    listSeq.current++
    detailSeq.current++
    copySeq.current++
    setItems([])
    setHasMore(false)
    setNextCursor(null)
    setSelectedId(null)
    setDetail(null)
    setFlow(null)
    setDetailError('')
    setCopied(false)
    setCopyError('')
    void loadList()
  }, [loadList, loadEgressList, source])

  const copy = useCallback(async () => {
    if (!flow || !detail) return
    const text = viewToRawText(aopFlowToHttpView(flow))
    const seq = ++copySeq.current
    try {
      const ok = await writeClipboard(text)
      if (seq !== copySeq.current) return
      if (ok) {
        setCopied(true)
        setCopyError('')
        setTimeout(() => { if (seq === copySeq.current) setCopied(false) }, 2000)
      } else {
        setCopied(false)
        setCopyError(t('webapi.copyFailed'))
      }
    } catch {
      if (seq === copySeq.current) { setCopied(false); setCopyError(t('webapi.copyFailed')) }
    }
  }, [flow, detail, t])

  const copyEgress = useCallback(async () => {
    if (!egressFlow || !egressDetail) return
    const text = viewToRawText(aopFlowToHttpView(egressFlow))
    const seq = ++copySeq.current
    try {
      const ok = await writeClipboard(text)
      if (seq !== copySeq.current) return
      if (ok) {
        setCopied(true)
        setCopyError('')
        setTimeout(() => { if (seq === copySeq.current) setCopied(false) }, 2000)
      } else {
        setCopied(false)
        setCopyError(t('webapi.copyFailed'))
      }
    } catch {
      if (seq === copySeq.current) { setCopied(false); setCopyError(t('webapi.copyFailed')) }
    }
  }, [egressFlow, egressDetail, t])

  const requestBody = flow?.request?.body
  const responseBody = flow?.response?.body
  const egressRequestBody = egressFlow?.request?.body
  const egressResponseBody = egressFlow?.response?.body

  // 方法下拉：只列当前已加载记录里出现过的方法（大写、字母序），不额外请求。
  const methodOptions = useMemo(() => {
    const methods = new Set<string>()
    for (const item of items) {
      const method = (item.method || '').toUpperCase()
      if (method) methods.add(method)
    }
    return [...methods].sort()
  }, [items])

  // 前端过滤：URL 匹配 + 状态分段 + 方法，只作用于当前已加载数据。
  const queryTrim = query.trim().toLowerCase()
  const filtered = useMemo(() => {
    if (queryTrim === '' && segment === 'all' && methodFilter === 'all') return items
    return items.filter((item) => {
      if (queryTrim !== '' && !item.url.toLowerCase().includes(queryTrim)) return false
      if (segment !== 'all' && segmentOf(item) !== segment) return false
      if (methodFilter !== 'all' && (item.method || '').toUpperCase() !== methodFilter) return false
      return true
    })
  }, [items, queryTrim, segment, methodFilter])

  const segments: { key: TrafficSegment; label: string }[] = [
    { key: 'all', label: t('webapi.trafficFilterAll') },
    { key: '2xx', label: '2xx' },
    { key: '3xx', label: '3xx' },
    { key: '4xx', label: '4xx' },
    { key: '5xx', label: '5xx' },
    { key: 'incomplete', label: t('webapi.trafficIncomplete') },
  ]

  // 工具出口来源：同样只过滤已加载数据，按工具、放行/拒绝分段与 method/url 搜索。
  const egressFiltered = useMemo(() => {
    if (queryTrim === '' && egressSegment === 'all' && egressToolFilter === 'all') return egressItems
    return egressItems.filter((item) => {
      if (queryTrim !== '' && !`${item.method} ${item.url}`.toLowerCase().includes(queryTrim)) return false
      if (egressSegment !== 'all' && item.decision !== egressSegment) return false
      if (egressToolFilter !== 'all' && item.tool !== egressToolFilter) return false
      return true
    })
  }, [egressItems, queryTrim, egressSegment, egressToolFilter])

  const egressSegments: { key: EgressSegment; label: string }[] = [
    { key: 'all', label: t('webapi.trafficFilterAll') },
    { key: 'allowed', label: t('webapi.egressAllowed') },
    { key: 'denied', label: t('webapi.egressDenied') },
  ]

  const egressToolFilters: { key: EgressToolFilter; label: string }[] = [
    { key: 'all', label: t('webapi.trafficFilterAll') },
    { key: 'terminal', label: t('webapi.egressToolTerminal') },
    { key: 'browser', label: t('webapi.egressToolBrowser') },
    { key: 'katana', label: t('webapi.egressToolKatana') },
  ]

  return (
    <div className="workspace-canvas flex min-h-0 min-w-0 flex-1 flex-col overflow-hidden">
      <PanelGroup direction="vertical" className="min-h-0 flex-1">
        {/* 上：筛选条 + 流量表（默认 45% 高，可拖动分割，最小 160px）。 */}
        <Panel defaultSize={45} minSize={15} className="flex min-h-0 flex-col">
          <div className="workspace-card flex min-h-[160px] min-w-0 flex-1 flex-col overflow-hidden">
            <div className="flex min-h-10 shrink-0 flex-wrap items-center gap-2 border-b border-border/60 px-3 py-1">
              <div role="group" aria-label={t('webapi.egressSource')} className="flex shrink-0 items-center gap-0.5 rounded-md border border-border/60 p-0.5">
                <button
                  type="button"
                  aria-pressed={source === 'http'}
                  onClick={() => switchSource('http')}
                  className={cn(
                    'h-6 rounded px-1.5 text-[12px] transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-primary/40',
                    source === 'http' ? 'bg-primary/10 font-medium text-primary' : 'text-muted-foreground hover:bg-muted/40 hover:text-foreground',
                  )}
                >
                  {t('webapi.egressSourceHttp')}
                </button>
                <button
                  type="button"
                  aria-pressed={source === 'terminal'}
                  onClick={() => switchSource('terminal')}
                  className={cn(
                    'h-6 rounded px-1.5 text-[12px] transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-primary/40',
                    source === 'terminal' ? 'bg-primary/10 font-medium text-primary' : 'text-muted-foreground hover:bg-muted/40 hover:text-foreground',
                  )}
                >
                  {t('webapi.egressSourceTerminal')}
                </button>
              </div>
              <div className="relative h-7 w-full min-w-[120px] max-w-[260px]">
                <Search className="pointer-events-none absolute left-2 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-muted-foreground" />
                <input
                  type="text"
                  value={query}
                  onChange={(event) => setQuery(event.target.value)}
                  placeholder={t('webapi.trafficSearchPlaceholder')}
                  aria-label={t('webapi.trafficSearchPlaceholder')}
                  className="h-7 w-full rounded-md border border-border/60 bg-background pl-7 pr-2 text-[13px] text-foreground placeholder:text-muted-foreground focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-primary/40"
                />
              </div>
              {source === 'http' ? (
                <select
                  value={methodFilter}
                  onChange={(event) => setMethodFilter(event.target.value)}
                  aria-label={t('webapi.method')}
                  className="h-7 shrink-0 rounded-md border border-border/60 bg-background px-2 text-[13px] focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-primary/40"
                >
                  <option value="all">{t('webapi.allMethods')}</option>
                  {methodOptions.map((method) => (
                    <option key={method} value={method}>{method}</option>
                  ))}
                </select>
              ) : null}
              {source === 'http' ? (
                <div role="group" aria-label={t('webapi.result')} className="flex shrink-0 items-center gap-0.5 rounded-md border border-border/60 p-0.5">
                  {segments.map((seg) => (
                    <button
                      key={seg.key}
                      type="button"
                      aria-pressed={segment === seg.key}
                      onClick={() => setSegment(seg.key)}
                      className={cn(
                        'h-6 rounded px-1.5 text-[12px] transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-primary/40',
                        segment === seg.key ? 'bg-primary/10 font-medium text-primary' : 'text-muted-foreground hover:bg-muted/40 hover:text-foreground',
                      )}
                    >
                      {seg.label}
                    </button>
                  ))}
                </div>
              ) : (
                <div className="flex shrink-0 flex-wrap items-center gap-2">
                  <div role="group" aria-label={t('webapi.egressToolFilter')} className="flex shrink-0 items-center gap-0.5 rounded-md border border-border/60 p-0.5">
                    {egressToolFilters.map((item) => (
                      <button
                        key={item.key}
                        type="button"
                        aria-pressed={egressToolFilter === item.key}
                        onClick={() => setEgressToolFilter(item.key)}
                        className={cn(
                          'h-6 rounded px-1.5 text-[12px] transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-primary/40',
                          egressToolFilter === item.key ? 'bg-primary/10 font-medium text-primary' : 'text-muted-foreground hover:bg-muted/40 hover:text-foreground',
                        )}
                      >
                        {item.label}
                      </button>
                    ))}
                  </div>
                  <div role="group" aria-label={t('webapi.result')} className="flex shrink-0 items-center gap-0.5 rounded-md border border-border/60 p-0.5">
                    {egressSegments.map((seg) => (
                      <button
                        key={seg.key}
                        type="button"
                        aria-pressed={egressSegment === seg.key}
                        onClick={() => setEgressSegment(seg.key)}
                        className={cn(
                          'h-6 rounded px-1.5 text-[12px] transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-primary/40',
                          egressSegment === seg.key ? 'bg-primary/10 font-medium text-primary' : 'text-muted-foreground hover:bg-muted/40 hover:text-foreground',
                        )}
                      >
                        {seg.label}
                      </button>
                    ))}
                  </div>
                </div>
              )}
              <span className="ml-auto flex shrink-0 items-center gap-1">
                <Tooltip>
                  <TooltipTrigger asChild>
                    <button
                      type="button"
                      aria-label={t('webapi.httpRecordsHint')}
                      className="flex h-6 w-6 items-center justify-center rounded text-muted-foreground transition-colors hover:bg-muted/40 hover:text-foreground"
                    >
                      <Info className="h-3.5 w-3.5" />
                    </button>
                  </TooltipTrigger>
                  <TooltipContent className="max-w-xs">{t('webapi.httpRecordsHint')}</TooltipContent>
                </Tooltip>
                {!activeColumns.isDefault && (
                  <Tooltip>
                    <TooltipTrigger asChild>
                      <button
                        type="button"
                        onClick={activeColumns.reset}
                        aria-label={t('webapi.resetColumnWidths')}
                        className="flex h-6 w-6 items-center justify-center rounded text-muted-foreground transition-colors hover:bg-muted/40 hover:text-foreground"
                      >
                        <Columns3 className="h-3.5 w-3.5" />
                      </button>
                    </TooltipTrigger>
                    <TooltipContent>{t('webapi.resetColumnWidths')}</TooltipContent>
                  </Tooltip>
                )}
                <Tooltip>
                  <TooltipTrigger asChild>
                    <button
                      type="button"
                      onClick={refresh}
                      disabled={source === 'terminal' ? egressLoading : loadingList}
                      aria-label={t('webapi.refresh')}
                      className="flex h-6 w-6 items-center justify-center rounded text-muted-foreground transition-colors hover:bg-muted/40 hover:text-foreground disabled:opacity-50"
                    >
                      {(source === 'terminal' ? egressLoading : loadingList) ? <Loader2 className="h-3.5 w-3.5 animate-spin" /> : <RefreshCw className="h-3.5 w-3.5" />}
                    </button>
                  </TooltipTrigger>
                  <TooltipContent>{t('webapi.refresh')}</TooltipContent>
                </Tooltip>
              </span>
            </div>
            <div className="min-h-0 flex-1 overflow-auto">
              {source === 'http' ? (
                loadingList && items.length === 0 ? (
                  <div className="flex h-full items-center justify-center text-muted-foreground"><Loader2 className="h-5 w-5 animate-spin" /></div>
                ) : listError ? (
                  <div className="px-3 py-4 text-center text-sm text-destructive">{listError}</div>
                ) : items.length === 0 ? (
                  <div className="px-3 py-4 text-center text-sm text-muted-foreground">{t('webapi.evidenceEmpty')}</div>
                ) : filtered.length === 0 ? (
                  <div className="px-3 py-4 text-center text-sm text-muted-foreground">{t('webapi.trafficNoMatch')}</div>
                ) : (
                  <table
                    className="w-full border-separate border-spacing-0 text-left"
                    style={{ tableLayout: 'fixed', width: '100%', minWidth: httpColumns.totalWidth }}
                  >
                    <colgroup>
                      <col style={{ width: httpColumns.widths.time }} />
                      <col style={{ width: httpColumns.widths.method }} />
                      <col style={{ width: httpColumns.widths.host }} />
                      <col />
                      <col style={{ width: httpColumns.widths.result }} />
                    </colgroup>
                    <thead className="sticky top-0 z-10">
                      <tr>
                        <th scope="col" data-col="time" className="relative border-b border-border/60 bg-background px-3 py-1 text-[12px] font-medium text-muted-foreground">
                          {t('webapi.time')}
                          <ColumnResizeHandle columnKey="time" name={t('webapi.time')} resizing={httpColumns.resizingKey === 'time'} startResize={httpColumns.startResize} nudge={httpColumns.nudge} autoFit={httpColumns.autoFit} />
                        </th>
                        <th scope="col" data-col="method" className="relative border-b border-border/60 bg-background px-1 py-1 text-[12px] font-medium text-muted-foreground">
                          {t('webapi.method')}
                          <ColumnResizeHandle columnKey="method" name={t('webapi.method')} resizing={httpColumns.resizingKey === 'method'} startResize={httpColumns.startResize} nudge={httpColumns.nudge} autoFit={httpColumns.autoFit} />
                        </th>
                        <th scope="col" data-col="host" className="relative border-b border-border/60 bg-background px-1 py-1 text-[12px] font-medium text-muted-foreground">
                          {t('webapi.trafficHost')}
                          <ColumnResizeHandle columnKey="host" name={t('webapi.trafficHost')} resizing={httpColumns.resizingKey === 'host'} startResize={httpColumns.startResize} nudge={httpColumns.nudge} autoFit={httpColumns.autoFit} />
                        </th>
                        <th scope="col" data-col="path" className="relative border-b border-border/60 bg-background px-1 py-1 text-[12px] font-medium text-muted-foreground">
                          {t('webapi.trafficPath')}
                          <ColumnResizeHandle columnKey="path" name={t('webapi.trafficPath')} resizing={httpColumns.resizingKey === 'path'} startResize={httpColumns.startResize} nudge={httpColumns.nudge} autoFit={httpColumns.autoFit} />
                        </th>
                        <th scope="col" data-col="result" className="relative border-b border-border/60 bg-background px-3 py-1 text-[12px] font-medium text-muted-foreground">
                          {t('webapi.result')}
                          <ColumnResizeHandle columnKey="result" name={t('webapi.result')} resizing={httpColumns.resizingKey === 'result'} startResize={httpColumns.startResize} nudge={httpColumns.nudge} autoFit={httpColumns.autoFit} />
                        </th>
                      </tr>
                    </thead>
                    <tbody>
                      {filtered.map((item) => {
                        const selected = selectedId === item.evidence_id
                        const { host, path } = splitUrl(item.url)
                        const completed = item.status === 'completed' && item.http_status != null
                        return (
                          <tr
                            key={item.evidence_id}
                            tabIndex={0}
                            onClick={() => select(item)}
                            onKeyDown={(event) => { if (event.key === 'Enter' || event.key === ' ') { event.preventDefault(); select(item) } }}
                            aria-selected={selected}
                            className={cn(
                              'group h-[30px] cursor-pointer transition-colors hover:bg-muted/40 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-inset focus-visible:ring-primary/40',
                              selected && 'bg-primary/10 shadow-[inset_2px_0_0_hsl(var(--primary))]',
                            )}
                          >
                            <td data-col="time" className="border-b border-border/40 px-3 align-middle font-mono text-[12px] tabular-nums text-muted-foreground" title={new Date(item.created_at).toLocaleString()}>
                              {formatClock(item.created_at)}
                            </td>
                            <td data-col="method" className="border-b border-border/40 px-1 align-middle">
                              <span className="flex min-w-0 items-center gap-1.5">
                                <span className={cn('font-mono text-[12px] font-semibold', methodTone(item.method))}>{item.method || '-'}</span>
                                {subagentOracleBySession.has(item.session_id) && (
                                  <SubagentSourceTag number={subagentOracleBySession.get(item.session_id)!} />
                                )}
                                {item.source === 'authz_compare' && (
                                  <EvidenceSourceTag label={t('webapi.sourceAuthzCompare')} title={t('webapi.sourceAuthzCompareHint')} />
                                )}
                                {item.source === 'replay' && (
                                  <EvidenceSourceTag label={t('webapi.sourceReplay')} title={t('webapi.sourceReplayHint')} />
                                )}
                                {item.tls_warning && <TlsWarningTag warning={item.tls_warning} />}
                                {onSendToRepeater ? (
                                  <button
                                    type="button"
                                    aria-label={t('webapi.repeaterSendToRepeater')}
                                    title={t('webapi.repeaterSendToRepeater')}
                                    onClick={(event) => { event.stopPropagation(); void sendRowToRepeater(item) }}
                                    onKeyDown={(event) => event.stopPropagation()}
                                    className="ml-auto flex h-5 w-5 shrink-0 items-center justify-center rounded text-muted-foreground opacity-0 transition-opacity hover:bg-muted/60 hover:text-foreground focus-visible:opacity-100 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-primary/40 group-hover:opacity-100 max-[1023px]:opacity-100"
                                  >
                                    <Send className="h-3 w-3" />
                                  </button>
                                ) : null}
                              </span>
                            </td>
                            <td data-col="host" className="truncate border-b border-border/40 px-1 align-middle font-mono text-[12px] text-foreground" title={host}>
                              {host || '—'}
                            </td>
                            <td data-col="path" className="truncate border-b border-border/40 px-1 align-middle font-mono text-[12px] text-foreground" title={item.url}>
                              {path}
                            </td>
                            <td data-col="result" className="border-b border-border/40 px-3 align-middle text-[12px]">
                              {completed ? (
                                <span className={cn('font-mono text-[12px] tabular-nums', httpStatusTone(item.http_status!))}>{item.http_status}</span>
                              ) : (
                                <span className={cn('text-[12px]', statusTone(item.status))}>{statusLabel(t, item.status)}</span>
                              )}
                            </td>
                          </tr>
                        )
                      })}
                    </tbody>
                  </table>
                )
              ) : (
                egressLoading && egressItems.length === 0 ? (
                  <div className="flex h-full items-center justify-center text-muted-foreground"><Loader2 className="h-5 w-5 animate-spin" /></div>
                ) : egressListError ? (
                  <div className="px-3 py-4 text-center text-sm text-destructive">{egressListError}</div>
                ) : egressItems.length === 0 ? (
                  <div className="px-3 py-4 text-center text-sm text-muted-foreground">{t('webapi.egressEmpty')}</div>
                ) : egressFiltered.length === 0 ? (
                  <div className="px-3 py-4 text-center text-sm text-muted-foreground">{t('webapi.egressEmpty')}</div>
                ) : (
                  <table
                    className="w-full border-separate border-spacing-0 text-left"
                    style={{ tableLayout: 'fixed', width: '100%', minWidth: egressColumns.totalWidth }}
                  >
                    <colgroup>
                      <col style={{ width: egressColumns.widths.time }} />
                      <col style={{ width: egressColumns.widths.method }} />
                      <col style={{ width: egressColumns.widths.host }} />
                      <col />
                      <col style={{ width: egressColumns.widths.result }} />
                    </colgroup>
                    <thead className="sticky top-0 z-10">
                      <tr>
                        <th scope="col" data-col="time" className="relative border-b border-border/60 bg-background px-3 py-1 text-[12px] font-medium text-muted-foreground">
                          {t('webapi.time')}
                          <ColumnResizeHandle columnKey="time" name={t('webapi.time')} resizing={egressColumns.resizingKey === 'time'} startResize={egressColumns.startResize} nudge={egressColumns.nudge} autoFit={egressColumns.autoFit} />
                        </th>
                        <th scope="col" data-col="method" className="relative border-b border-border/60 bg-background px-1 py-1 text-[12px] font-medium text-muted-foreground">
                          {t('webapi.method')}
                          <ColumnResizeHandle columnKey="method" name={t('webapi.method')} resizing={egressColumns.resizingKey === 'method'} startResize={egressColumns.startResize} nudge={egressColumns.nudge} autoFit={egressColumns.autoFit} />
                        </th>
                        <th scope="col" data-col="host" className="relative border-b border-border/60 bg-background px-1 py-1 text-[12px] font-medium text-muted-foreground">
                          {t('webapi.trafficHost')}
                          <ColumnResizeHandle columnKey="host" name={t('webapi.trafficHost')} resizing={egressColumns.resizingKey === 'host'} startResize={egressColumns.startResize} nudge={egressColumns.nudge} autoFit={egressColumns.autoFit} />
                        </th>
                        <th scope="col" data-col="path" className="relative border-b border-border/60 bg-background px-1 py-1 text-[12px] font-medium text-muted-foreground">
                          {t('webapi.trafficPath')}
                          <ColumnResizeHandle columnKey="path" name={t('webapi.trafficPath')} resizing={egressColumns.resizingKey === 'path'} startResize={egressColumns.startResize} nudge={egressColumns.nudge} autoFit={egressColumns.autoFit} />
                        </th>
                        <th scope="col" data-col="result" className="relative border-b border-border/60 bg-background px-3 py-1 text-[12px] font-medium text-muted-foreground">
                          {t('webapi.result')}
                          <ColumnResizeHandle columnKey="result" name={t('webapi.result')} resizing={egressColumns.resizingKey === 'result'} startResize={egressColumns.startResize} nudge={egressColumns.nudge} autoFit={egressColumns.autoFit} />
                        </th>
                      </tr>
                    </thead>
                    <tbody>
                      {egressFiltered.map((item) => {
                        const selected = egressSelectedId === item.id
                        const { host, path } = splitEgressUrl(item.url)
                        return (
                          <tr
                            key={item.id}
                            tabIndex={0}
                            onClick={() => selectEgress(item)}
                            onKeyDown={(event) => { if (event.key === 'Enter' || event.key === ' ') { event.preventDefault(); selectEgress(item) } }}
                            aria-selected={selected}
                            className={cn(
                              'h-[30px] cursor-pointer transition-colors hover:bg-muted/40 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-inset focus-visible:ring-primary/40',
                              selected && 'bg-primary/10 shadow-[inset_2px_0_0_hsl(var(--primary))]',
                            )}
                          >
                            <td data-col="time" className="border-b border-border/40 px-3 align-middle font-mono text-[12px] tabular-nums text-muted-foreground" title={new Date(item.created_at).toLocaleString()}>
                              {formatClock(item.created_at)}
                            </td>
                            <td data-col="method" className="border-b border-border/40 px-1 align-middle">
                              <span className="flex min-w-0 items-center gap-1.5">
                                <span className={cn('font-mono text-[12px] font-semibold', methodTone(egressMethodLabel(item)))}>{egressMethodLabel(item) || '-'}</span>
                                {item.tool ? <EgressToolTag tool={item.tool} /> : null}
                                {subagentOracleBySession.has(item.session_id) && (
                                  <SubagentSourceTag number={subagentOracleBySession.get(item.session_id)!} />
                                )}
                              </span>
                            </td>
                            <td data-col="host" className="truncate border-b border-border/40 px-1 align-middle font-mono text-[12px] text-foreground" title={host}>
                              {host || '—'}
                            </td>
                            <td data-col="path" className="truncate border-b border-border/40 px-1 align-middle font-mono text-[12px] text-foreground" title={item.url}>
                              {path}
                            </td>
                            <td data-col="result" className="border-b border-border/40 px-3 align-middle text-[12px]">
                              {item.decision === 'denied' ? (
                                <span className="text-[12px] font-medium text-destructive">{t('webapi.egressIntercepted')}</span>
                              ) : isRawTcp(item) && item.sent === true ? (
                                <span className="text-[12px] font-medium text-emerald-600 dark:text-emerald-400">{t('webapi.rawTcpConnected')}</span>
                              ) : isRawTcp(item) && item.sent === false ? (
                                <span className="text-[12px] font-medium text-red-600 dark:text-red-400">{t('webapi.rawTcpNotConnected')}</span>
                              ) : item.http_status != null ? (
                                <span className={cn('font-mono text-[12px] tabular-nums', httpStatusTone(item.http_status))}>{item.http_status}</span>
                              ) : (
                                <span className="text-[12px] text-muted-foreground">{t('webapi.egressNoResponse')}</span>
                              )}
                            </td>
                          </tr>
                        )
                      })}
                    </tbody>
                  </table>
                )
              )}
            </div>
            {source === 'http' ? hasMore && (
              <div className="shrink-0 border-t border-border/50 px-3 py-1.5 text-center">
                <Button type="button" variant="ghost" size="xs" onClick={() => void loadList(nextCursor ?? undefined)} disabled={loadingList} className="text-[13px] text-muted-foreground">
                  {loadingList ? <Loader2 className="h-3.5 w-3.5 animate-spin" /> : t('webapi.loadMore')}
                </Button>
              </div>
            ) : egressHasMore && (
              <div className="shrink-0 border-t border-border/50 px-3 py-1.5 text-center">
                <Button type="button" variant="ghost" size="xs" onClick={() => void loadEgressList(egressNextCursor ?? undefined)} disabled={egressLoading} className="text-[13px] text-muted-foreground">
                  {egressLoading ? <Loader2 className="h-3.5 w-3.5 animate-spin" /> : t('webapi.loadMore')}
                </Button>
              </div>
            )}
          </div>
        </Panel>

        <PanelResizeHandle className="relative flex h-3 w-full items-center justify-center bg-transparent transition-colors after:absolute after:inset-x-0 after:inset-y-[-3px] after:content-[''] hover:bg-primary/10 data-[resize-handle-state=drag]:bg-primary/20">
          <span aria-hidden className="h-0.5 w-10 rounded-full bg-border" />
        </PanelResizeHandle>

        {/* 下：请求/响应双栏（共享 HttpPairBlock，请求头全显示、可遮盖敏感值）。 */}
        <Panel minSize={25} className="flex min-h-0 flex-col">
          <div className="workspace-card flex min-h-0 flex-1 flex-col overflow-hidden">
            {source === 'http' ? (
            selectedId == null ? (
              <div className="flex flex-1 items-center justify-center text-sm text-muted-foreground">{t('webapi.selectEvidence')}</div>
            ) : detailLoading ? (
              <div className="flex flex-1 items-center justify-center text-muted-foreground"><Loader2 className="h-5 w-5 animate-spin" /></div>
            ) : detailError ? (
              <div className="flex flex-1 flex-col items-center justify-center gap-2 text-sm text-destructive">
                <span>{t('webapi.evidenceLoadFailed')}</span>
                <span className="text-xs text-muted-foreground">{detailError}</span>
              </div>
            ) : (
              <>
                <div className="flex shrink-0 flex-wrap items-center gap-2 border-b border-border/60 px-3 py-1.5 text-xs">
                  <span className={cn('font-medium', statusTone(detail?.metadata.status || 'unknown'))}>{statusLabel(t, detail?.metadata.status || 'unknown')}</span>
                  {detail?.metadata.http_status != null && <span className="font-mono">{detail.metadata.http_status}</span>}
                  {detail?.metadata.sent === false && <span className="text-muted-foreground">{t('webapi.notSent')}</span>}
                  {detail?.metadata.sent === true && <span className="text-muted-foreground">{t('webapi.sent')}</span>}
                  {detail?.metadata.egress_proxy ? (
                    <span className="text-[12px] text-muted-foreground" title={detail.metadata.egress_proxy.type}>
                      {t('webapi.viaProxy')}「{detail.metadata.egress_proxy.name}」
                    </span>
                  ) : null}
                  {detail?.metadata.reason ? <span className="min-w-0 truncate text-muted-foreground" title={detail.metadata.reason}>{detail.metadata.reason}</span> : null}
                  {detail?.capture.capture_truncated && <span className="text-warning">{t('webapi.captureTruncated')}</span>}
                  <span className="text-muted-foreground">{t('webapi.reconstructionNote')}</span>
                  <span className="ml-auto" />
                  <label className="flex select-none items-center gap-1.5 text-[12px] text-secondary-foreground">
                    <Switch checked={masked} onCheckedChange={setMasked} className="scale-75" />
                    <span>{t('vulnCard.maskSensitive')}</span>
                  </label>
                  {masked && (detail?.masked_secrets ?? 0) > 0 ? (
                    <span className="text-[12px] text-muted-foreground">{t('webapi.maskedSecrets', { count: detail?.masked_secrets ?? 0 })}</span>
                  ) : null}
                  {requestBody?.length ? (
                    <Button type="button" variant="ghost" size="xs" onClick={() => downloadBytes(requestBody, `${detail?.metadata.evidence_id || 'request'}.request.body`)} className="text-muted-foreground">
                      {t('webapi.downloadRequestBody')}
                    </Button>
                  ) : null}
                  {responseBody?.length ? (
                    <Button type="button" variant="ghost" size="xs" onClick={() => downloadBytes(responseBody, `${detail?.metadata.evidence_id || 'response'}.response.body`)} className="text-muted-foreground">
                      {t('webapi.downloadResponseBody')}
                    </Button>
                  ) : null}
                  <Button
                    type="button"
                    variant="ghost"
                    size="xs"
                    className="gap-1 text-muted-foreground"
                    onClick={() => {
                      const id = detail?.metadata.evidence_id || selectedId
                      if (id) setImageDialog({ url: webApiEvidenceImageURL(task.id, id), filename: `evidence-${id}.png` })
                    }}
                  >
                    <ImageIcon className="h-3.5 w-3.5" />
                    {t('webapi.evidenceImage')}
                  </Button>
                  <Button type="button" variant="ghost" size="xs" onClick={copy} className="gap-1 text-muted-foreground">
                    {copied ? t('webapi.copied') : copyError ? t('webapi.copyFailed') : t('webapi.copyDisplay')}
                  </Button>
                  {onSendToRepeater ? (
                    <Button type="button" variant="ghost" size="xs" className="gap-1 text-muted-foreground" disabled={!view} onClick={() => void sendSelectedToRepeater()}>
                      <Send className="h-3.5 w-3.5" />
                      {t('webapi.repeaterSendToRepeater')}
                    </Button>
                  ) : null}
                  {sendToRepeaterError ? <span className="min-w-0 break-words text-[12px] text-destructive">{sendToRepeaterError}</span> : null}
                </div>
                {detail?.metadata.tls_warning ? (
                  <div role="status" className="shrink-0 break-words border-b border-border/60 bg-amber-500/5 px-3 py-1.5 text-[12px] leading-relaxed text-amber-600 dark:text-amber-400">
                    {tlsWarningText(t, detail.metadata.tls_warning)}
                  </div>
                ) : null}
                <div className="flex min-h-0 min-w-0 flex-1 flex-col overflow-hidden p-3 max-[768px]:block max-[768px]:overflow-auto">
                  {authzOriginalSorted.length > 0 && (
                    <section className="mb-3 shrink-0 rounded-lg border border-border bg-card p-3">
                      <div className="mb-1.5 text-[12px] font-medium text-foreground">{t('webapi.authzCompareSection', { count: authzOriginalSorted.length })}</div>
                      <ul className="flex flex-col gap-1">
                        {authzOriginalSorted.map((item) => (
                          <li key={item.id} className="flex min-w-0 flex-wrap items-center gap-x-2 gap-y-1 text-[12px]">
                            <span className="min-w-0 truncate font-medium text-foreground" title={item.label}>{item.label}</span>
                            <AuthzHintBadge hint={item.hint} />
                            {item.http_status != null && <span className={cn('font-mono tabular-nums', httpStatusTone(item.http_status))}>{item.http_status}</span>}
                            <span className="font-mono text-[11px] tabular-nums text-muted-foreground">{authzTime(item.created_at)}</span>
                            {item.variant_evidence_id ? (
                              <button type="button" onClick={() => selectById(item.variant_evidence_id)} className="rounded text-primary hover:underline focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-primary/40">{t('webapi.authzView')}</button>
                            ) : (
                              <span className="text-muted-foreground">{authzStatusText(t, item.status)}</span>
                            )}
                          </li>
                        ))}
                      </ul>
                      <p className="mt-2 text-[11px] leading-4 text-muted-foreground">{t('webapi.authzCompareDisclaimer')}</p>
                    </section>
                  )}
                  {authzVariant && (
                    <section className="mb-3 flex min-w-0 shrink-0 flex-wrap items-center gap-x-2 gap-y-1 rounded-lg border border-border bg-card px-3 py-2 text-[12px]">
                      <span className="min-w-0 truncate text-foreground" title={authzVariant.label}>{t('webapi.authzVariantPrefix', { label: authzVariant.label })}</span>
                      <span aria-hidden className="text-muted-foreground">·</span>
                      <span className="text-muted-foreground">{t('webapi.authzVariantOriginal')}</span>
                      <button type="button" onClick={() => selectById(authzVariant.original_evidence_id)} className="rounded text-primary hover:underline focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-primary/40">{t('webapi.authzView')}</button>
                    </section>
                  )}
                  <div className="min-h-0 min-w-0 flex-1">
                    <HttpPairBlock
                      view={view}
                      loading={false}
                      error=""
                      retry={() => { if (selectedId) void loadDetail(selectedId) }}
                      requestMarks={[]}
                      responseMarks={[]}
                      masked={masked}
                      foldHeaders={false}
                      fillHeight
                    />
                  </div>
                </div>
              </>
            )
            ) : (
            egressSelectedId == null ? (
              <div className="flex flex-1 items-center justify-center text-sm text-muted-foreground">{t('webapi.selectEvidence')}</div>
            ) : egressDetailLoading ? (
              <div className="flex flex-1 items-center justify-center text-muted-foreground"><Loader2 className="h-5 w-5 animate-spin" /></div>
            ) : egressDetailError ? (
              <div className="flex flex-1 flex-col items-center justify-center gap-2 text-sm text-destructive">
                <span>{t('webapi.evidenceLoadFailed')}</span>
                <span className="text-xs text-muted-foreground">{egressDetailError}</span>
              </div>
            ) : (
              <>
                <div className="flex shrink-0 flex-wrap items-center gap-2 border-b border-border/60 px-3 py-1.5 text-xs">
                  {egressDetail?.summary.tool ? <EgressToolTag tool={egressDetail.summary.tool} /> : null}
                  {egressDetail?.summary.egress_proxy ? <ViaProxyTag proxy={egressDetail.summary.egress_proxy} /> : null}
                  {egressDetail?.summary.decision === 'denied' && egressDetail.summary.error ? (
                    <span className="min-w-0 truncate text-destructive" title={egressDetail.summary.error}>{egressDetail.summary.error}</span>
                  ) : null}
                  {egressDetail?.capture.preview_truncated ? (
                    <span className="text-amber-600 dark:text-amber-400">
                      {t('webapi.egressPreviewTruncated', {
                        limit: egressDetail.capture.preview_limit,
                        req: egressDetail.capture.request_bytes,
                        resp: egressDetail.capture.response_bytes,
                      })}
                    </span>
                  ) : null}
                  <span className="ml-auto" />
                  {!egressRawTCP && (
                    <label className="flex select-none items-center gap-1.5 text-[12px] text-secondary-foreground">
                      <Switch checked={masked} onCheckedChange={setMasked} className="scale-75" />
                      <span>{t('vulnCard.maskSensitive')}</span>
                    </label>
                  )}
                  {egressRequestBody?.length ? (
                    <Button type="button" variant="ghost" size="xs" onClick={() => downloadBytes(egressRequestBody, `${egressDetail?.summary.id || 'request'}.request.body`)} className="text-muted-foreground">
                      {t('webapi.downloadRequestBody')}
                    </Button>
                  ) : null}
                  {egressResponseBody?.length ? (
                    <Button type="button" variant="ghost" size="xs" onClick={() => downloadBytes(egressResponseBody, `${egressDetail?.summary.id || 'response'}.response.body`)} className="text-muted-foreground">
                      {t('webapi.downloadResponseBody')}
                    </Button>
                  ) : null}
                  {!egressRawTCP && (
                    <>
                      <Button
                        type="button"
                        variant="ghost"
                        size="xs"
                        className="gap-1 text-muted-foreground"
                        onClick={() => {
                          const id = egressDetail?.summary.id || egressSelectedId
                          if (id) setImageDialog({ url: webApiEgressImageURL(task.id, id), filename: `egress-${id}.png` })
                        }}
                      >
                        <ImageIcon className="h-3.5 w-3.5" />
                        {t('webapi.evidenceImage')}
                      </Button>
                      <Button type="button" variant="ghost" size="xs" onClick={copyEgress} className="gap-1 text-muted-foreground">
                        {copied ? t('webapi.copied') : copyError ? t('webapi.copyFailed') : t('webapi.copyDisplay')}
                      </Button>
                      {onSendToRepeater && egressRequestComplete ? (
                        <Button type="button" variant="ghost" size="xs" className="gap-1 text-muted-foreground" disabled={!egressView} onClick={sendEgressToRepeater}>
                          <Send className="h-3.5 w-3.5" />
                          {t('webapi.repeaterSendToRepeater')}
                        </Button>
                      ) : null}
                      {sendToRepeaterError ? <span className="min-w-0 break-words text-[12px] text-destructive">{sendToRepeaterError}</span> : null}
                    </>
                  )}
                </div>
                <div className="min-h-0 min-w-0 flex-1 overflow-auto p-3">
                  {egressRawTCP ? (
                    <div className="min-w-0">
                      <div className="space-y-1.5 text-[13px]">
                        <div className="flex min-w-0 gap-2">
                          <span className="w-20 shrink-0 text-muted-foreground">{t('webapi.rawTcpTarget')}</span>
                          <span className="min-w-0 break-all font-mono">{egressDetail?.summary.url.replace(/^tcp:\/\//i, '')}</span>
                        </div>
                        <div className="flex min-w-0 gap-2">
                          <span className="w-20 shrink-0 text-muted-foreground">{t('webapi.rawTcpEgress')}</span>
                          <span className="min-w-0 break-words">
                            {egressDetail?.summary.egress_proxy
                              ? t('webapi.egressEffectiveProxy', { name: egressDetail.summary.egress_proxy.name, type: egressDetail.summary.egress_proxy.type })
                              : t('webapi.egressEffectiveDirect')}
                          </span>
                        </div>
                        <div className="flex min-w-0 gap-2">
                          <span className="w-20 shrink-0 text-muted-foreground">{t('webapi.rawTcpBytes')}</span>
                          <span className="min-w-0 font-mono tabular-nums">{egressDetail?.capture.request_bytes ?? 0} B / {egressDetail?.capture.response_bytes ?? 0} B</span>
                        </div>
                        <div className="flex min-w-0 gap-2">
                          <span className="w-20 shrink-0 text-muted-foreground">{t('webapi.rawTcpTime')}</span>
                          <span className="min-w-0">
                            {formatDateTime(egressDetail?.summary.created_at) || '—'}
                            {' → '}
                            {egressDetail?.summary.completed_at ? formatDateTime(egressDetail.summary.completed_at) : t('webapi.rawTcpOngoing')}
                          </span>
                        </div>
                      </div>
                      <p className="mt-3 text-[12px] text-muted-foreground">{t('webapi.rawTcpNoContent')}</p>
                    </div>
                  ) : (
                    <HttpPairBlock
                      view={egressView}
                      loading={false}
                      error=""
                      retry={() => { if (egressSelectedId) void loadEgressDetail(egressSelectedId) }}
                      requestMarks={[]}
                      responseMarks={[]}
                      masked={masked}
                      foldHeaders={false}
                    />
                  )}
                </div>
              </>
            )
            )}
          </div>
        </Panel>
      </PanelGroup>
      <WebApiEvidenceImageDialog
        open={imageDialog !== null}
        onClose={() => setImageDialog(null)}
        url={imageDialog?.url ?? ''}
        filename={imageDialog?.filename ?? ''}
      />
    </div>
  )
}
